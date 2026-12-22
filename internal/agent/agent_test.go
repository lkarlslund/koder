package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/accesssettings"
	"github.com/lkarlslund/koder/internal/agents"
	"github.com/lkarlslund/koder/internal/assets"
	"github.com/lkarlslund/koder/internal/attachment"
	chatpkg "github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/chatrole"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/debugsrv"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/environment"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/mcp"
	"github.com/lkarlslund/koder/internal/memory"
	"github.com/lkarlslund/koder/internal/modelruntime"
	"github.com/lkarlslund/koder/internal/modeltest"
	"github.com/lkarlslund/koder/internal/permissionprofile"
	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/reference"
	"github.com/lkarlslund/koder/internal/store"
	"github.com/lkarlslund/koder/internal/tools"
	"github.com/lkarlslund/koder/internal/tools/chattool"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func testChatCollection(st *store.Store) store.Collection[domain.Chat] {
	return store.NewCollection(st, store.CollectionSpec[domain.Chat]{
		Namespace: "chats",
		GetID:     func(v domain.Chat) string { return v.ID },
		SetID:     func(v *domain.Chat, id string) { v.ID = id },
		Indexes: []store.IndexSpec[domain.Chat]{
			{Name: "session", Value: func(v domain.Chat) string { return v.SessionID }},
		},
	})
}

func testTimelineCollection(st *store.Store) store.Collection[domain.TimelineItem] {
	return store.NewCollection(st, store.CollectionSpec[domain.TimelineItem]{
		Namespace: "timeline",
		GetID:     func(v domain.TimelineItem) string { return v.ID },
		SetID:     func(v *domain.TimelineItem, id string) { v.ID = id },
		Indexes: []store.IndexSpec[domain.TimelineItem]{
			{Name: "chat", Value: func(v domain.TimelineItem) string { return v.ChatID }},
		},
	})
}

func testGetChat(ctx context.Context, st *store.Store, chatID id.ID) (domain.Chat, error) {
	return testChatCollection(st).Get(ctx, chatID)
}

func testUpdateChat(ctx context.Context, st *store.Store, chatRecord domain.Chat) error {
	return testChatCollection(st).Put(ctx, chatRecord)
}

func testSetChatQueuedInputs(ctx context.Context, st *store.Store, chatID id.ID, items []domain.QueuedInput) error {
	chatRecord, err := testGetChat(ctx, st, chatID)
	if err != nil {
		return err
	}
	chatRecord.QueuedInputs = slices.Clone(items)
	chatRecord.UpdatedAt = time.Now().UTC()
	return testUpdateChat(ctx, st, chatRecord)
}

func testTimelineForChat(ctx context.Context, st *store.Store, chatID id.ID) ([]domain.TimelineItem, error) {
	items, err := testTimelineCollection(st).List(ctx, store.ByIndex[domain.TimelineItem]("chat", string(chatID)))
	if err != nil {
		return nil, err
	}
	slices.SortFunc(items, func(a, b domain.TimelineItem) int {
		switch {
		case a.Seq < b.Seq:
			return -1
		case a.Seq > b.Seq:
			return 1
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		default:
			return 0
		}
	})
	return items, nil
}

func testAppendTimeline(ctx context.Context, st *store.Store, chatID id.ID, content domain.TimelineContent) (domain.TimelineItem, error) {
	items, err := testTimelineForChat(ctx, st, chatID)
	if err != nil {
		return domain.TimelineItem{}, err
	}
	now := time.Now().UTC()
	return testTimelineCollection(st).Insert(ctx, domain.TimelineItem{
		ChatID:    chatID,
		Seq:       int64(len(items) + 1),
		Content:   content,
		CreatedAt: now,
		UpdatedAt: now,
	})
}

func testPutTimelineItem(ctx context.Context, st *store.Store, item domain.TimelineItem) error {
	return testTimelineCollection(st).Put(ctx, item)
}

func testAppendAssistantToolCalls(ctx context.Context, st *store.Store, chatID id.ID, calls []domain.ToolCall, text string, usage domain.Usage) (domain.TimelineItem, error) {
	assistant := domain.AssistantMessage{Text: text}
	for _, call := range calls {
		if err := assistant.AddToolCall(call); err != nil {
			return domain.TimelineItem{}, err
		}
	}
	usage = usage.Normalized()
	if usage.HasAnyTokens() {
		assistant.Usage = &usage
	}
	item, err := testAppendTimeline(ctx, st, chatID, assistant)
	if err != nil {
		return domain.TimelineItem{}, err
	}
	item.Seal(time.Now().UTC())
	if err := testPutTimelineItem(ctx, st, item); err != nil {
		return domain.TimelineItem{}, err
	}
	return item, nil
}

func testAttachToolResult(ctx context.Context, st *store.Store, chatID id.ID, toolCallID string, result domain.ToolResult) (domain.TimelineItem, error) {
	items, err := testTimelineForChat(ctx, st, chatID)
	if err != nil {
		return domain.TimelineItem{}, err
	}
	for idx := len(items) - 1; idx >= 0; idx-- {
		item := items[idx]
		assistant, ok := item.Content.(domain.AssistantMessage)
		if !ok {
			continue
		}
		call := assistant.ToolByID(domain.ToolCallID(toolCallID))
		if call == nil {
			continue
		}
		call.Result = &result
		call.Error = nil
		call.Status = domain.ToolStatusDone
		if result.Status == domain.ToolResultStatusDenied {
			call.Status = domain.ToolStatusDenied
		}
		if call.CompletedAt.IsZero() {
			call.CompletedAt = time.Now().UTC()
		}
		item.Content = assistant
		item.UpdatedAt = time.Now().UTC()
		return item, testPutTimelineItem(ctx, st, item)
	}
	return domain.TimelineItem{}, fmt.Errorf("tool call %q not found", toolCallID)
}

func (e *Engine) handleModelToolCall(ctx context.Context, session domain.Session, chat domain.Chat, req tools.Request) (domain.Event, error) {
	out := make(chan domain.Event, 64)
	_, err := e.handleModelToolCalls(ctx, session, chat, []tools.Request{req}, out)
	close(out)
	var final domain.Event
	for evt := range out {
		if evt.Kind == domain.EventKindToolStart {
			continue
		}
		final = evt
	}
	return final, err
}

func (e *Engine) handleModelToolCalls(ctx context.Context, session domain.Session, chat domain.Chat, calls []tools.Request, out chan<- domain.Event) (bool, error) {
	rt, err := e.Chat(ctx, session, chat)
	if err != nil {
		return false, err
	}
	return rt.RunToolCalls(ctx, calls, out)
}

func (e *Engine) persistAssistantToolCalls(ctx context.Context, chatID, sessionID id.ID, item domain.TimelineItem, calls []tools.Request, text string, usage domain.Usage) (domain.TimelineItem, error) {
	rt, err := e.chatOwner(ctx, sessionID, chatID)
	if err != nil {
		return domain.TimelineItem{}, err
	}
	return rt.AppendAssistantToolRequests(ctx, item, calls, text, domain.ReasoningContent{}, usage, domain.ModelPerformance{})
}

func (e *Engine) executePreparedToolCall(ctx context.Context, chatID, sessionID id.ID, req tools.Request) ([]domain.Event, error) {
	chatRecord, err := testGetChat(ctx, e.store, chatID)
	if err != nil {
		return nil, err
	}
	session, err := modeltest.GetSession(ctx, e.store, sessionID)
	if err != nil {
		return nil, err
	}
	rt, err := e.Chat(ctx, session, chatRecord)
	if err != nil {
		return nil, err
	}
	runtime, err := e.toolsRuntime.ToolRuntime(ctx, rt)
	if err != nil {
		return nil, err
	}
	return rt.RunToolCall(ctx, runtime, req, nil)
}

func testPendingApprovalsForChat(ctx context.Context, st *store.Store, chatID id.ID) ([]chatpkg.Approval, error) {
	chatRecord, err := testGetChat(ctx, st, chatID)
	if err != nil {
		return nil, err
	}
	items, err := testTimelineForChat(ctx, st, chatID)
	if err != nil {
		return nil, err
	}
	var approvals []chatpkg.Approval
	for _, item := range items {
		assistant, ok := item.Content.(domain.AssistantMessage)
		if !ok {
			continue
		}
		for _, call := range assistant.Tools {
			if call.Status != domain.ToolStatusAwaitingApproval {
				continue
			}
			approvals = append(approvals, chatpkg.Approval{
				ID:         chatpkg.SyntheticApprovalID(string(call.ToolCallID)),
				SessionID:  chatRecord.SessionID,
				ChatID:     chatRecord.ID,
				Tool:       call.Tool,
				ToolCallID: string(call.ToolCallID),
				Status:     domain.ApprovalStatusPending,
				CreatedAt:  item.UpdatedAt,
			})
		}
	}
	return approvals, nil
}

func TestParseToolCall(t *testing.T) {
	call, plain := chatpkg.ParseToolCall("I will inspect the repo.\n<koder_tool>\n{\"tool\":\"bash\",\"command\":\"pwd\"}\n</koder_tool>")
	if call == nil {
		t.Fatal("expected tool call")
	}
	if call.Tool != domain.ToolKindBash || call.Args["command"] != "pwd" {
		t.Fatalf("unexpected tool call: %#v", call)
	}
	if plain != "I will inspect the repo." {
		t.Fatalf("unexpected plain text: %q", plain)
	}
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default().WithStateDir(t.TempDir())
	cfg.Tools.Enabled[domain.ToolKindBash] = true
	return cfg
}

func defaultChatForSession(t *testing.T, st *store.Store, sessionID id.ID) domain.Chat {
	t.Helper()
	chat, err := modeltest.DefaultChat(context.Background(), st, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return chat
}

func setSessionProjectRoot(ctx context.Context, st *store.Store, sessionID id.ID, root string) error {
	return modeltest.UpdateSession(ctx, st, sessionID, func(session *domain.Session) {
		session.ProjectRoot = root
	})
}

func setSessionPermissionProfile(ctx context.Context, st *store.Store, sessionID id.ID, profile string) error {
	return modeltest.UpdateSession(ctx, st, sessionID, func(session *domain.Session) {
		session.PermissionProfile = profile
	})
}

func setSessionToolStates(ctx context.Context, st *store.Store, sessionID id.ID, states map[domain.ToolKind]bool) error {
	return modeltest.UpdateSession(ctx, st, sessionID, func(session *domain.Session) {
		session.ToolStates = states
	})
}

func runLivePrompt(t *testing.T, engine *Engine, session domain.Session, chatRecord domain.Chat, text string) []domain.Event {
	return runLivePromptObserve(t, engine, session, chatRecord, text, nil)
}

func runLivePromptObserve(t *testing.T, engine *Engine, session domain.Session, chatRecord domain.Chat, text string, observe func(domain.Event)) []domain.Event {
	t.Helper()
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	updates, unsub := rt.Subscribe()
	defer unsub()
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: text})
	deadline := time.After(5 * time.Second)
	var events []domain.Event
	terminal := false
	for {
		select {
		case update := <-updates:
			if update.Event != nil {
				events = append(events, *update.Event)
				if observe != nil {
					observe(*update.Event)
				}
				switch update.Event.Kind {
				case domain.EventKindMessageDone, domain.EventKindApprovalAsk, domain.EventKindError:
					terminal = true
				}
			}
			if terminal && (!update.Active || update.Status == chatpkg.StatusWaitingApproval || update.Status == chatpkg.StatusErrored) {
				return events
			}
		case <-deadline:
			t.Fatalf("timed out waiting for live prompt; snapshot=%#v", rt.Snapshot())
		}
	}
}

func runLivePromptDefault(t *testing.T, engine *Engine, st *store.Store, session domain.Session, text string) []domain.Event {
	t.Helper()
	return runLivePrompt(t, engine, session, defaultChatForSession(t, st, session.ID), text)
}

func hasStatusEvent(events []domain.Event, text string) bool {
	for _, evt := range events {
		if evt.Kind == domain.EventKindStatus && strings.Contains(evt.Text, text) {
			return true
		}
	}
	return false
}

func collectLiveUpdates(t *testing.T, rt *chatpkg.Chat, updates <-chan chatpkg.Update, terminal func(domain.Event) bool) []domain.Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	var events []domain.Event
	done := false
	for {
		select {
		case update := <-updates:
			if update.Event != nil {
				events = append(events, *update.Event)
				if terminal(*update.Event) {
					done = true
				}
			}
			if done && (!update.Active || update.Status == chatpkg.StatusWaitingApproval || update.Status == chatpkg.StatusErrored) {
				return events
			}
		case <-deadline:
			t.Fatalf("timed out waiting for chat updates; snapshot=%#v", rt.Snapshot())
		}
	}
}

func receiveRequest(t *testing.T, requests <-chan string) string {
	t.Helper()
	select {
	case request := <-requests:
		return request
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for provider request")
		return ""
	}
}

func waitForLiveEvent(t *testing.T, updates <-chan chatpkg.Update, done func(domain.Event) bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case update := <-updates:
			if update.Event != nil && done(*update.Event) {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for live event")
		}
	}
}

func runLiveContinueDefault(t *testing.T, engine *Engine, st *store.Store, session domain.Session, note string) []domain.Event {
	t.Helper()
	chatRecord := defaultChatForSession(t, st, session.ID)
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	updates, unsub := rt.Subscribe()
	defer unsub()
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindContinue, Note: note})
	deadline := time.After(5 * time.Second)
	var events []domain.Event
	terminal := false
	for {
		select {
		case update := <-updates:
			if update.Event != nil {
				events = append(events, *update.Event)
				if update.Event.Kind == domain.EventKindMessageDone || update.Event.Kind == domain.EventKindError {
					terminal = true
				}
			}
			if terminal && (!update.Active || update.Status == chatpkg.StatusErrored) {
				return events
			}
		case <-deadline:
			t.Fatalf("timed out waiting for live continue; snapshot=%#v", rt.Snapshot())
		}
	}
}

func appendUserTimelineItem(t *testing.T, st *store.Store, chatID id.ID, text string) domain.TimelineItem {
	t.Helper()
	return appendUserTimelineItemWithAttachments(t, st, chatID, text, nil)
}

func appendUserTimelineItemWithAttachments(t *testing.T, st *store.Store, chatID id.ID, text string, attachments []domain.Attachment) domain.TimelineItem {
	t.Helper()
	item, err := testAppendTimeline(context.Background(), st, chatID, domain.UserMessage{Text: text, Attachments: attachments})
	if err != nil {
		t.Fatal(err)
	}
	item.Seal(time.Now().UTC())
	if err := testPutTimelineItem(context.Background(), st, item); err != nil {
		t.Fatal(err)
	}
	return item
}

func appendSteerTimelineItem(t *testing.T, st *store.Store, chatID id.ID, text string) domain.TimelineItem {
	t.Helper()
	item, err := testAppendTimeline(context.Background(), st, chatID, domain.UserMessage{
		Text:     text,
		Source:   domain.UserMessageSourceSteer,
		Delivery: domain.QueuedInputDeliveryTurnBoundary,
	})
	if err != nil {
		t.Fatal(err)
	}
	item.Seal(time.Now().UTC())
	if err := testPutTimelineItem(context.Background(), st, item); err != nil {
		t.Fatal(err)
	}
	return item
}

func appendAssistantTimelineItem(t *testing.T, st *store.Store, chatID id.ID, msg domain.AssistantMessage) domain.TimelineItem {
	t.Helper()
	item, err := testAppendTimeline(context.Background(), st, chatID, msg)
	if err != nil {
		t.Fatal(err)
	}
	item.Seal(time.Now().UTC())
	if err := testPutTimelineItem(context.Background(), st, item); err != nil {
		t.Fatal(err)
	}
	return item
}

func appendNoticeTimelineItem(t *testing.T, st *store.Store, chatID id.ID, notice domain.Notice) domain.TimelineItem {
	t.Helper()
	item, err := testAppendTimeline(context.Background(), st, chatID, notice)
	if err != nil {
		t.Fatal(err)
	}
	item.Seal(time.Now().UTC())
	if err := testPutTimelineItem(context.Background(), st, item); err != nil {
		t.Fatal(err)
	}
	return item
}

func appendAssistantToolTimelineItem(t *testing.T, st *store.Store, chatID id.ID, req tools.Request, text string) domain.TimelineItem {
	t.Helper()
	item, err := testAppendAssistantToolCalls(context.Background(), st, chatID, []domain.ToolCall{{
		ToolCallID: domain.ToolCallID(req.ToolCallID),
		Tool:       req.Tool,
		Args:       req.Args,
		Status:     domain.ToolStatusPending,
	}}, text, domain.Usage{})
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func attachToolResultTimelineItem(t *testing.T, st *store.Store, chatID id.ID, req tools.Request, text string, data any) domain.TimelineItem {
	t.Helper()
	item, err := testAttachToolResult(context.Background(), st, chatID, req.ToolCallID, domain.ToolResult{
		Text:   text,
		Data:   data,
		Status: domain.ToolResultStatusOK,
	})
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func compactTestChat(t *testing.T, engine *Engine, session domain.Session, chatRecord domain.Chat, client *provider.Client, trigger, instructions string, out chan<- domain.Event) error {
	t.Helper()
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		return err
	}
	return engine.compactChat(context.Background(), session, rt, client, trigger, instructions, nil, out)
}

func waitForToolStatus(t *testing.T, st *store.Store, chatID id.ID, toolCallID string, want domain.ToolStatus) bool {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if currentToolStatus(t, st, chatID, toolCallID) == want {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func waitForTimelineCondition(t *testing.T, st *store.Store, chatID id.ID, want func([]domain.TimelineItem) bool) []domain.TimelineItem {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var items []domain.TimelineItem
	for time.Now().Before(deadline) {
		var err error
		items, err = testTimelineForChat(context.Background(), st, chatID)
		if err != nil {
			t.Fatal(err)
		}
		if want(items) {
			return items
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for timeline condition; items=%#v", items)
	return nil
}

func waitForChatInactive(t *testing.T, rt *chatpkg.Chat) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, _, active := rt.Status()
		if !active {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for chat to become inactive; snapshot=%#v", rt.Snapshot())
}

func approveOnlyPendingTool(t *testing.T, rt *chatpkg.Chat, updates <-chan chatpkg.Update, st *store.Store, chatID id.ID) []domain.Event {
	t.Helper()
	pending, err := testPendingApprovalsForChat(context.Background(), st, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected one pending approval, got %#v", pending)
	}
	rt.ApproveTool(string(pending[0].ToolCallID))
	return collectLiveUpdates(t, rt, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindMessageDone || evt.Kind == domain.EventKindError
	})
}

func assertToolStatus(t *testing.T, st *store.Store, chatID id.ID, toolCallID string, want domain.ToolStatus) {
	t.Helper()
	got := currentToolStatus(t, st, chatID, toolCallID)
	if got != want {
		t.Fatalf("tool %s status = %s, want %s", toolCallID, got, want)
	}
}

func currentToolStatus(t *testing.T, st *store.Store, chatID id.ID, toolCallID string) domain.ToolStatus {
	t.Helper()
	items, err := testTimelineForChat(context.Background(), st, chatID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		assistant, ok := item.Content.(domain.AssistantMessage)
		if !ok {
			continue
		}
		call := assistant.ToolByID(domain.ToolCallID(toolCallID))
		if call != nil {
			return call.Status
		}
	}
	t.Fatalf("tool %s not found in chat %s", toolCallID, chatID)
	return ""
}

func appendCompactionTimelineItem(t *testing.T, st *store.Store, chatID id.ID, summary string, firstKeptItemID string) domain.TimelineItem {
	t.Helper()
	item, err := testAppendTimeline(context.Background(), st, chatID, domain.Compaction{
		Summary:         summary,
		Status:          "completed",
		FirstKeptItemID: firstKeptItemID,
	})
	if err != nil {
		t.Fatal(err)
	}
	item.Seal(time.Now().UTC())
	if err := testPutTimelineItem(context.Background(), st, item); err != nil {
		t.Fatal(err)
	}
	return item
}

func timelineTranscriptForSession(t *testing.T, st *store.Store, sessionID id.ID) ([]domain.Message, map[id.ID][]domain.Part, error) {
	t.Helper()
	chat, err := modeltest.DefaultChat(context.Background(), st, sessionID)
	if err != nil {
		return nil, nil, err
	}
	return timelineTranscriptForChat(t, st, chat)
}

func timelineTranscriptForChat(t *testing.T, st *store.Store, chat domain.Chat) ([]domain.Message, map[id.ID][]domain.Part, error) {
	t.Helper()
	items, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		return nil, nil, err
	}
	messages := make([]domain.Message, 0, len(items))
	parts := make(map[id.ID][]domain.Part, len(items))
	for _, item := range items {
		msg, itemParts := testTranscriptItem(chat.SessionID, item)
		if msg.ID == "" {
			continue
		}
		messages = append(messages, msg)
		parts[msg.ID] = itemParts
	}
	return messages, parts, nil
}

func testTranscriptItem(sessionID id.ID, item domain.TimelineItem) (domain.Message, []domain.Part) {
	messageID := id.ID(item.ID)
	msg := domain.Message{ID: messageID, SessionID: sessionID, ChatID: item.ChatID, CreatedAt: item.CreatedAt}
	addPart := func(parts *[]domain.Part, kind domain.PartKind, payload domain.PartPayload, offset int64) {
		part := domain.Part{ID: id.ID(fmt.Sprintf("%s-part-%d", messageID, offset)), MessageID: messageID, Kind: kind, Payload: payload, CreatedAt: item.CreatedAt}
		part.Body = part.Text()
		*parts = append(*parts, part)
	}
	var parts []domain.Part
	switch content := item.Content.(type) {
	case domain.UserMessage:
		msg.Role = domain.MessageRoleUser
		msg.Summary = content.Text
		addPart(&parts, domain.PartKindText, domain.TextPayload{Text: content.Text}, 1)
	case domain.AssistantMessage:
		msg.Role = domain.MessageRoleAssistant
		msg.Summary = content.Text
		offset := int64(1)
		if strings.TrimSpace(content.Text) != "" {
			addPart(&parts, domain.PartKindText, domain.TextPayload{Text: content.Text}, offset)
			offset++
		}
		for _, tool := range content.Tools {
			addPart(&parts, domain.PartKindToolCall, domain.ToolCallPayload{Tool: tool.Tool, ToolCallID: string(tool.ToolCallID), Args: tool.Args}, offset)
			offset++
			if tool.Result != nil {
				addPart(&parts, domain.PartKindToolOutput, domain.ToolOutputPayload{Tool: tool.Tool, ToolCallID: string(tool.ToolCallID), Args: tool.Args, Status: tool.Result.Status, Text: tool.Result.Text, Diff: tool.Result.Diff, Result: tool.Result.Data}, offset)
			}
			if tool.Error != nil {
				addPart(&parts, domain.PartKindToolOutput, domain.ToolOutputPayload{Tool: tool.Tool, ToolCallID: string(tool.ToolCallID), Args: tool.Args, Status: domain.ToolResultStatusError, Text: tool.Error.Message, Result: tools.ErrorStoredResult{Message: tool.Error.Message}}, offset)
			}
		}
	case domain.ToolExecution:
		msg.Role = domain.MessageRoleTool
		msg.Summary = string(content.Tool)
		if content.Result != nil {
			addPart(&parts, domain.PartKindToolOutput, domain.ToolOutputPayload{Tool: content.Tool, ToolCallID: string(content.ToolCallID), Args: content.Args, Status: content.Result.Status, Text: content.Result.Text, Diff: content.Result.Diff, Result: content.Result.Data}, 1)
		}
		if content.Error != nil {
			addPart(&parts, domain.PartKindToolOutput, domain.ToolOutputPayload{Tool: content.Tool, ToolCallID: string(content.ToolCallID), Args: content.Args, Status: domain.ToolResultStatusError, Text: content.Error.Message, Result: tools.ErrorStoredResult{Message: content.Error.Message}}, 1)
		}
	case domain.Notice:
		msg.Role = domain.MessageRoleAssistant
		msg.Summary = content.Text
		addPart(&parts, domain.PartKindEventNotice, domain.EventNoticePayload{Text: content.Text, Kind: content.Kind, Severity: content.Level}, 1)
	case domain.Compaction:
		msg.Role = domain.MessageRoleAssistant
		msg.Summary = content.Summary
		addPart(&parts, domain.PartKindCompaction, domain.CompactionPayload{Summary: content.Summary, Status: content.Status, BeforeContextTokens: content.BeforeContextTokens, AfterContextTokens: content.AfterContextTokens}, 1)
	}
	return msg, parts
}

func timelineNoticesForChat(t *testing.T, st *store.Store, chatID id.ID) []domain.Notice {
	t.Helper()
	items, err := testTimelineForChat(context.Background(), st, chatID)
	if err != nil {
		t.Fatal(err)
	}
	var out []domain.Notice
	for _, item := range items {
		if notice, ok := item.Content.(domain.Notice); ok {
			out = append(out, notice)
		}
	}
	return out
}

func TestSystemPromptDoesNotMentionInternalSlashCommands(t *testing.T) {
	prompt := modelruntime.ManagedPrompt(config.Default().ManagedAssetsDir(), "system-prompt.md")
	for _, command := range []string{"/new", "/quit", "/permissions", "/approve", "/deny"} {
		if strings.Contains(prompt, command) {
			t.Fatalf("expected system prompt to exclude internal slash command %q", command)
		}
	}
}

func TestSystemPromptMentionsBrowserMarkdownAndDiagrams(t *testing.T) {
	data, err := assets.DefaultContent("system-prompt.md")
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(data)
	for _, want := range []string{"browser interface", "GitHub-flavored Markdown", "Mermaid diagrams", "Do not wait for the user to ask for a diagram", "inline SVG", "LaTeX math syntax"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("expected system prompt to mention %q", want)
		}
	}
}

func TestSystemPromptGuidesVisibleProgressDuringToolUse(t *testing.T) {
	data, err := assets.DefaultContent("system-prompt.md")
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(data)
	for _, want := range []string{"Progress while using tools", "one short visible progress sentence", "Do not expose hidden reasoning"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("expected system prompt to mention %q", want)
		}
	}
}

func TestSystemPromptHonorsExplicitToolRestrictionsWithoutPlaceholders(t *testing.T) {
	data, err := assets.DefaultContent("system-prompt.md")
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(data)
	for _, want := range []string{"only use this tool/source", "do not repeat the identical call", "hard constraint", "outside the allowed set", "Never make placeholder", "echo ok"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("expected system prompt to mention %q", want)
		}
	}
}

func TestEngineSystemPromptUsesManagedUserAsset(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".koder"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".koder", "system-prompt.md"), []byte("custom system prompt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	engine := New(testConfig(t), nil, nil, nil)
	if got := modelruntime.ManagedPrompt(engine.cfg.ManagedAssetsDir(), "system-prompt.md"); got != "custom system prompt" {
		t.Fatalf("expected managed user system prompt, got %q", got)
	}
}

func TestEngineCompactionPromptUsesManagedUserAsset(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".koder"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".koder", "compaction-prompt.md"), []byte("custom compaction prompt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	engine := New(testConfig(t), nil, nil, nil)
	if got := engine.compactPrompt(); got != "custom compaction prompt" {
		t.Fatalf("expected managed user compaction prompt, got %q", got)
	}
}

func TestFormatEnvironmentPrompt(t *testing.T) {
	got := environment.Format(environment.Snapshot{
		WorkspaceRoot: "/repo",
		Workdir:       "/repo/pkg",
		Platform:      "linux/amd64",
		OS:            "Linux 6.8.0",
		Shell:         "/bin/zsh",
		Git: environment.GitSnapshot{
			Repository: true,
		},
	})
	for _, want := range []string{
		"Runtime environment:",
		"- Workspace root: /repo",
		"- Current working directory: /repo/pkg",
		"- Current date and time: not included; use a tool if the exact system time is needed",
		"- Platform: linux/amd64",
		"- OS: Linux 6.8.0",
		"- Shell: /bin/zsh",
		"- Git repository: yes",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in environment prompt, got %q", want, got)
		}
	}
	for _, forbidden := range []string{"- Git root:", "- Git branch:", "- Git commit:", "- Git upstream:", "- Git status:"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("expected volatile git detail %q to be omitted, got %q", forbidden, got)
		}
	}
}

func TestFormatEnvironmentPromptNonGit(t *testing.T) {
	got := environment.Format(environment.Snapshot{
		WorkspaceRoot: "/repo",
		Workdir:       "/repo",
		Platform:      "linux/amd64",
		OS:            "Linux",
		Shell:         "unknown",
	})
	if !strings.Contains(got, "- Git repository: no") {
		t.Fatalf("expected non-git status, got %q", got)
	}
	if strings.Contains(got, "- Git root:") {
		t.Fatalf("expected git details to be omitted for non-git workspace, got %q", got)
	}
}

func TestRefreshSessionAgentsDoesNotChangeSessionProjectRoot(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Providers["test"] = config.Provider{BaseURL: "http://127.0.0.1:1/v1"}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "model"
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	parent := t.TempDir()
	if err := os.Mkdir(filepath.Join(parent, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	selected := filepath.Join(parent, "altid")
	if err := os.Mkdir(selected, 0o755); err != nil {
		t.Fatal(err)
	}
	session, err := modeltest.CreateSession(ctx, st, "AltID", cfg.Defaults.ProviderID, cfg.Defaults.ModelID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionProjectRoot(ctx, st, session.ID, selected); err != nil {
		t.Fatal(err)
	}
	chatRecord := defaultChatForSession(t, st, session.ID)
	engine := New(cfg, st, nil)
	engine.agents = agents.NewManager(cfg.StateDir(), filepath.Join(t.TempDir(), "AGENTS.md"))
	refreshed, err := engine.refreshSessionAgents(ctx, domain.Session{
		ID:          session.ID,
		ProjectRoot: selected,
	}, chatRecord, nil)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.ProjectRoot != selected {
		t.Fatalf("expected session project root to remain %q, got %q", selected, refreshed.ProjectRoot)
	}
	if refreshed.ProjectChecksum == "" {
		t.Fatal("expected agents refresh to store discovery checksum")
	}
}

func TestGitInfoDetectsRepositoryState(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	runGit(t, repo, "init")
	runGit(t, repo, "config", "user.email", "test@example.com")
	runGit(t, repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "tracked.txt")
	runGit(t, repo, "commit", "-m", "initial")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := environment.GitInfo(repo)
	if !got.Repository {
		t.Fatalf("expected git repository, got %#v", got)
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func TestMaxToolLoopStepsDefaultsToTwenty(t *testing.T) {
	engine := New(testConfig(t), nil, nil, nil)
	if got := engine.MaxToolLoopSteps(); got != 500 {
		t.Fatalf("expected default max tool loop steps 500, got %d", got)
	}
}

func TestMaxToolLoopStepsUsesConfiguredValue(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxToolLoopSteps = 7

	engine := New(cfg, nil, nil, nil)
	if got := engine.MaxToolLoopSteps(); got != 7 {
		t.Fatalf("expected configured max tool loop steps 7, got %d", got)
	}
}

func TestHandleModelToolCallDeniesGloballyDisabledTool(t *testing.T) {
	cfg := testConfig(t)
	cfg.Tools.Enabled[domain.ToolKindFileRead] = false
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "provider", "model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)

	evt, err := engine.handleModelToolCall(context.Background(), session, chat, tools.Request{
		Tool: domain.ToolKindFileRead,
		Args: map[string]string{"path": "README.md"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Kind != domain.EventKindToolResult {
		t.Fatalf("expected tool result event, got %#v", evt)
	}
	if !strings.Contains(evt.Text, "disabled for this session") {
		t.Fatalf("expected disabled tool message, got %#v", evt)
	}
}

func TestGlobalToolDefaultDisablesPersistedSessionToolState(t *testing.T) {
	cfg := testConfig(t)
	cfg.Tools.Enabled[domain.ToolKindBash] = false
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "provider", "model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionToolStates(context.Background(), st, session.ID, map[domain.ToolKind]bool{
		domain.ToolKindBash: true,
	}); err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)

	evt, err := engine.handleModelToolCall(context.Background(), session, chat, tools.Request{
		Tool: domain.ToolKindBash,
		Args: map[string]string{"command": "pwd"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Kind != domain.EventKindToolResult {
		t.Fatalf("expected tool result event, got %#v", evt)
	}
	if !strings.Contains(evt.Text, "disabled for this session") {
		t.Fatalf("expected disabled tool message, got %#v", evt)
	}
}

func TestUpdateChatPersistsThroughEngineControl(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, cfg.Defaults.ModelID, nil)
	if err != nil {
		t.Fatal(err)
	}
	parent := defaultChatForSession(t, st, session.ID)
	parentID := parent.ID
	child, err := modeltest.CreateChat(context.Background(), st, session.ID, "child", chatrole.Execution, &parentID)
	if err != nil {
		t.Fatal(err)
	}
	engine := New(cfg, st, nil)
	owner, err := engine.LoadSession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	control := owner.ChatToolControl(parent.ID)
	archived := true
	status, err := control.UpdateChat(context.Background(), session.ID, parent.ID, child.ID, chattool.UpdateRequest{Archived: &archived, Title: "Renamed child"})
	if err != nil {
		t.Fatal(err)
	}
	if !status.Archived || status.Title != "Renamed child" {
		t.Fatalf("expected archived status, got %#v", status)
	}
	reloaded, err := testGetChat(context.Background(), st, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Archived || reloaded.Title != "Renamed child" {
		t.Fatalf("expected persisted archive flag, got %#v", reloaded)
	}
	archived = false
	status, err = control.UpdateChat(context.Background(), session.ID, parent.ID, child.ID, chattool.UpdateRequest{Archived: &archived})
	if err != nil {
		t.Fatal(err)
	}
	if status.Archived {
		t.Fatalf("expected restored status, got %#v", status)
	}
	reloaded, err = testGetChat(context.Background(), st, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Archived {
		t.Fatalf("expected persisted restored archive flag, got %#v", reloaded)
	}
}

func TestUpdateChatCanMessageOwnedChildAndRejectSibling(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, cfg.Defaults.ModelID, nil)
	if err != nil {
		t.Fatal(err)
	}
	parent := defaultChatForSession(t, st, session.ID)
	parentID := parent.ID
	child, err := modeltest.CreateChat(context.Background(), st, session.ID, "child", chatrole.Execution, &parentID)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := modeltest.CreateChat(context.Background(), st, session.ID, "sibling", chatrole.Execution, nil)
	if err != nil {
		t.Fatal(err)
	}
	engine := New(cfg, st, nil)
	owner, err := engine.LoadSession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	control := owner.ChatToolControl(parent.ID)
	status, err := control.UpdateChat(context.Background(), session.ID, parent.ID, child.ID, chattool.UpdateRequest{Message: "use jadx output", Delivery: chattool.DeliverySteer})
	if err != nil {
		t.Fatal(err)
	}
	if status.ID != child.ID {
		t.Fatalf("expected child status, got %#v", status)
	}
	childRuntime, err := owner.Chat(context.Background(), child.ID)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for {
		for _, item := range childRuntime.Snapshot().Timeline {
			msg, ok := item.Content.(domain.UserMessage)
			if !ok || msg.Text != "use jadx output" {
				continue
			}
			if msg.Source != domain.UserMessageSourceSubchat {
				t.Fatalf("unexpected delivered message: %#v", msg)
			}
			break
		}
		if len(childRuntime.Snapshot().Timeline) > 0 {
			found := false
			for _, item := range childRuntime.Snapshot().Timeline {
				msg, ok := item.Content.(domain.UserMessage)
				found = found || ok && msg.Text == "use jadx output"
			}
			if found {
				break
			}
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for child message, got %#v", childRuntime.Snapshot().Timeline)
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	if _, err := control.UpdateChat(context.Background(), session.ID, parent.ID, sibling.ID, chattool.UpdateRequest{Message: "not yours"}); err == nil || !strings.Contains(err.Error(), "not owned") {
		t.Fatalf("expected ownership error, got %v", err)
	}
	if _, err := control.UpdateChat(context.Background(), session.ID, parent.ID, parent.ID, chattool.UpdateRequest{Message: "message self"}); err == nil || !strings.Contains(err.Error(), "cannot target their own chat") {
		t.Fatalf("expected self-message error, got %v", err)
	}
}

func TestStartChatRejectsArchivedParent(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, cfg.Defaults.ModelID, nil)
	if err != nil {
		t.Fatal(err)
	}
	parent := defaultChatForSession(t, st, session.ID)
	parent.Archived = true
	if err := testUpdateChat(context.Background(), st, parent); err != nil {
		t.Fatal(err)
	}

	engine := New(cfg, st, nil)
	owner, err := engine.LoadSession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = owner.ChatToolControl(parent.ID).StartChat(context.Background(), session.ID, parent.ID, chattool.StartRequest{
		Profile:   chatrole.General,
		Objective: "do work",
	})
	if err == nil || !strings.Contains(err.Error(), "archived chat") {
		t.Fatalf("expected archived parent error, got %v", err)
	}
}

func TestHandleModelToolCallRejectsRoleForbiddenTool(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	chat.WorkflowRole = chatrole.Execution
	if err := testUpdateChat(context.Background(), st, chat); err != nil {
		t.Fatal(err)
	}
	engine := New(cfg, st, nil)

	evt, err := engine.handleModelToolCall(context.Background(), session, chat, tools.Request{
		Tool: domain.ToolKindChatStart,
		Args: map[string]string{"profile": string(chatrole.Execution), "objective": "no"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Kind != domain.EventKindToolResult || !strings.Contains(evt.Text, "not available to execution chats") {
		t.Fatalf("expected role denied tool result, got %#v", evt)
	}
}

func TestHandleModelToolCallPersistsNormalizationFailure(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)

	evt, err := engine.handleModelToolCall(context.Background(), session, chat, tools.Request{
		Tool: domain.ToolKindFileRead,
		Args: map[string]string{
			"path":       "README.md",
			"start_line": "10",
			"end_line":   "5",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Kind != domain.EventKindToolResult {
		t.Fatalf("expected tool result event, got %#v", evt)
	}
	if !strings.Contains(evt.Text, "end_line must be greater than or equal to start_line") {
		t.Fatalf("expected normalization failure text, got %#v", evt)
	}

	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected one stored tool message, got %d", len(messages))
	}
	got := parts[messages[0].ID]
	if len(got) != 1 || got[0].Kind != domain.PartKindToolOutput {
		t.Fatalf("expected one tool output part, got %#v", got)
	}
	if !strings.Contains(got[0].Body, "end_line must be greater than or equal to start_line") {
		t.Fatalf("expected persisted failure body, got %#v", got[0])
	}
}

func TestPersistAssistantToolCallsStoresNarrationAsText(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)

	call := tools.Request{
		Tool:       domain.ToolKindFileRead,
		ToolCallID: "call_1",
		Args:       map[string]string{"path": "README.md"},
	}
	itemSeed := domain.TimelineItem{ID: chatpkg.NewTimelineID(time.Now().UTC()), ChatID: chat.ID, Seq: 1, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	item, err := engine.persistAssistantToolCalls(context.Background(), chat.ID, session.ID, itemSeed, []tools.Request{call}, "Let me inspect that file first.", domain.Usage{TotalTokens: 10})
	if err != nil {
		t.Fatal(err)
	}
	if item.ID == "" {
		t.Fatalf("expected persisted timeline item, got %#v", item)
	}

	items, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("expected one assistant item, got %d", len(items))
	}
	assistant, ok := items[0].Content.(domain.AssistantMessage)
	if !ok {
		t.Fatalf("expected assistant item, got %#v", items[0].Content)
	}
	if len(assistant.Tools) != 1 || assistant.Tools[0].Tool != domain.ToolKindFileRead {
		t.Fatalf("expected tool call child, got %#v", assistant.Tools)
	}
	if !strings.Contains(assistant.Text, "inspect that file") {
		t.Fatalf("expected narration to be stored as text, got %#v", assistant)
	}
	if assistant.Usage == nil || assistant.Usage.TotalTokens != 10 {
		t.Fatalf("expected usage to be stored on assistant item, got %#v", assistant.Usage)
	}
}

func TestProviderToolCallArgumentsAreNormalizedBeforePersistence(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)

	parsed := engine.ParseProviderToolCallsForTranscript([]provider.ToolCall{{
		ID: "call_1",
		Function: provider.FunctionCall{
			Name:      domain.ToolKindFileRead.String(),
			Arguments: `{"path":"README.md","start_line":"150.0000","end_line":"175.0000"}`,
		},
	}}, session.ID)
	if parsed.Err != nil {
		t.Fatal(parsed.Err)
	}
	itemSeed := domain.TimelineItem{ID: chatpkg.NewTimelineID(time.Now().UTC()), ChatID: chat.ID, Seq: 1, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if _, err := engine.persistAssistantToolCalls(context.Background(), chat.ID, session.ID, itemSeed, parsed.Requests, "", domain.Usage{}); err != nil {
		t.Fatal(err)
	}

	items, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("expected one assistant item, got %d", len(items))
	}
	assistant, ok := items[0].Content.(domain.AssistantMessage)
	if !ok || len(assistant.Tools) != 1 {
		t.Fatalf("expected assistant tool call, got %#v", items[0].Content)
	}
	args := assistant.Tools[0].Args
	if args["start_line"] != "150" || args["end_line"] != "175" {
		t.Fatalf("expected persisted normalized line args, got %#v", args)
	}
}

func TestBuildConversationIncludesAssistantNarrationAlongsideToolCalls(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)

	req := tools.Request{
		Tool:       domain.ToolKindFileRead,
		ToolCallID: "call_1",
		Args:       map[string]string{"path": "README.md"},
	}
	appendAssistantToolTimelineItem(t, st, chat.ID, req, "Let me inspect that file first.")

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversation) == 0 {
		t.Fatal("expected conversation entries")
	}
	got := conversation[len(conversation)-1]
	if got.Role != provider.RoleAssistant {
		t.Fatalf("expected assistant conversation entry, got %#v", got)
	}
	if !strings.Contains(got.Content, "inspect that file") {
		t.Fatalf("expected assistant narration in structured assistant message, got %#v", got)
	}
	if len(got.ToolCalls) != 1 || got.ToolCalls[0].ID != "call_1" {
		t.Fatalf("expected structured tool call to remain attached, got %#v", got)
	}
}

func TestBuildConversationResetsAtCompactionBoundary(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "old question")
	appendCompactionTimelineItem(t, st, chat.ID, "summary block", "")
	appendUserTimelineItem(t, st, chat.ID, "new question")

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversation) < 3 {
		t.Fatalf("expected compact summary and later message, got %#v", conversation)
	}
	if conversation[len(conversation)-2].Role != provider.RoleUser {
		t.Fatalf("expected compact summary to be replayed as a user replacement-history anchor, got %#v", conversation[len(conversation)-2])
	}
	if !strings.Contains(conversation[len(conversation)-2].Content, "summary block") {
		t.Fatalf("expected compact summary in context, got %#v", conversation[len(conversation)-2])
	}
	if !strings.Contains(conversation[len(conversation)-2].Content, "replacement history") {
		t.Fatalf("expected compact summary to describe replacement history, got %#v", conversation[len(conversation)-2])
	}
	if strings.Contains(conversation[len(conversation)-1].Content, "old question") || !strings.Contains(conversation[len(conversation)-1].Content, "new question") {
		t.Fatalf("expected only post-compact history, got %#v", conversation[len(conversation)-1])
	}
}

func TestBuildConversationCompactionSummaryPreservesRecentToolCallBoundary(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)

	appendUserTimelineItem(t, st, chat.ID, "old question")
	toolReq := tools.Request{Tool: domain.ToolKindBash, ToolCallID: "call_1", Args: map[string]string{"command": "pwd"}}
	toolItem := appendAssistantToolTimelineItem(t, st, chat.ID, toolReq, "")
	attachToolResultTimelineItem(t, st, chat.ID, toolReq, "/tmp/project", tools.BashStoredResult{Command: "pwd", Output: "/tmp/project"})
	appendCompactionTimelineItem(t, st, chat.ID, "summary block", toolItem.ID)

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	joined := providerMessagesText(conversation)
	if !strings.Contains(joined, "summary block") {
		t.Fatalf("expected compact summary in context, got %#v", conversation)
	}
	for _, stale := range []string{"old question"} {
		if strings.Contains(joined, stale) {
			t.Fatalf("expected compaction summary to replace stale tool boundary %q, got %#v", stale, conversation)
		}
	}
	if !strings.Contains(joined, "/tmp/project") {
		t.Fatalf("expected retained tool output after compaction, got %#v", conversation)
	}
}

func TestBuildConversationAfterCompactionPreservesSavedBoundarySuffix(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)

	appendUserTimelineItem(t, st, chat.ID, "summarize this away")
	toolReq := tools.Request{Tool: domain.ToolKindBash, ToolCallID: "call_1", Args: map[string]string{"command": "pwd"}}
	toolItem := appendAssistantToolTimelineItem(t, st, chat.ID, toolReq, "")
	attachToolResultTimelineItem(t, st, chat.ID, toolReq, "/tmp/project", tools.BashStoredResult{Command: "pwd", Output: "/tmp/project"})
	appendUserTimelineItem(t, st, chat.ID, "keep this question raw")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "keep this answer raw"})
	appendCompactionTimelineItem(t, st, chat.ID, "summary block", toolItem.ID)

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	var rendered strings.Builder
	for _, msg := range conversation {
		rendered.WriteString(msg.Content)
		rendered.WriteString("\n")
	}
	got := rendered.String()
	if strings.Contains(got, "summarize this away") {
		t.Fatalf("expected messages before saved boundary to be removed from replay, got %#v", conversation)
	}
	for _, retained := range []string{"/tmp/project", "keep this question raw", "keep this answer raw"} {
		if !strings.Contains(got, retained) {
			t.Fatalf("expected saved boundary suffix %q after compaction, got %#v", retained, conversation)
		}
	}
}

func TestBuildConversationIncludesSkillPromptContext(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	home := t.TempDir()
	t.Setenv("HOME", home)

	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(repo, ".agents", "skills", "review", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillPath, []byte("---\nname: review\ndescription: Review code carefully\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionProjectRoot(context.Background(), st, session.ID, repo); err != nil {
		t.Fatal(err)
	}
	session.ProjectRoot = repo
	chat := defaultChatForSession(t, st, session.ID)

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversation) < 1 {
		t.Fatalf("expected system prompt, got %#v", conversation)
	}
	if conversation[0].Role != provider.RoleSystem {
		t.Fatalf("expected leading system prompt, got %#v", conversation)
	}
	if !strings.Contains(conversation[0].Content, "$skill-name") || !strings.Contains(conversation[0].Content, "<name>review</name>") {
		t.Fatalf("expected skill prompt context in joined system prompt, got %#v", conversation[0])
	}
}

func TestBuildConversationUsesStructuredToolMessages(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	toolReq := tools.Request{Tool: domain.ToolKindBash, ToolCallID: "call_1", Args: map[string]string{"command": "pwd"}}
	appendAssistantToolTimelineItem(t, st, chat.ID, toolReq, "")
	attachToolResultTimelineItem(t, st, chat.ID, toolReq, "/stale/body", tools.BashStoredResult{
		Command:   "pwd",
		Workdir:   ".",
		TimeoutMS: 1000,
		ExitCode:  0,
		Output:    "/typed/output",
	})

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversation) < 3 {
		t.Fatalf("expected assistant tool call and tool output, got %#v", conversation)
	}
	if len(conversation[len(conversation)-2].ToolCalls) != 1 || conversation[len(conversation)-2].ToolCalls[0].ID != "call_1" {
		t.Fatalf("expected structured assistant tool call, got %#v", conversation[len(conversation)-2])
	}
	if conversation[len(conversation)-1].Role != provider.RoleTool || conversation[len(conversation)-1].ToolCallID != "call_1" || conversation[len(conversation)-1].Content != "/typed/output" {
		t.Fatalf("expected structured tool message, got %#v", conversation[len(conversation)-1])
	}
}

func TestBuildConversationRendersSteerAfterToolResultAsSeparateUserMessage(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	toolReq := tools.Request{Tool: domain.ToolKindBash, ToolCallID: "call_1", Args: map[string]string{"command": "pwd"}}
	appendAssistantToolTimelineItem(t, st, chat.ID, toolReq, "")
	attachToolResultTimelineItem(t, st, chat.ID, toolReq, "/typed/output", tools.BashStoredResult{Command: "pwd", Output: "/typed/output"})
	appendSteerTimelineItem(t, st, chat.ID, "we have pdftotext")

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversation) < 4 {
		t.Fatalf("expected assistant tool call, tool output, and separate steer, got %#v", conversation)
	}
	toolMsg := conversation[len(conversation)-2]
	if toolMsg.Role != provider.RoleTool || toolMsg.ToolCallID != "call_1" {
		t.Fatalf("expected tool result before steer, got %#v", toolMsg)
	}
	if toolMsg.Content != "/typed/output" {
		t.Fatalf("expected plain tool output without steer, got %q", toolMsg.Content)
	}
	steerMsg := conversation[len(conversation)-1]
	if steerMsg.Role != provider.RoleUser {
		t.Fatalf("expected steer as separate user message, got %#v", steerMsg)
	}
	for _, want := range []string{"User steering update:", "<user_input>\nwe have pdftotext\n</user_input>"} {
		if !strings.Contains(steerMsg.Content, want) {
			t.Fatalf("steer message missing %q in %q", want, steerMsg.Content)
		}
	}
}

func TestBuildConversationKeepsStandaloneSteerAsUserMessage(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendSteerTimelineItem(t, st, chat.ID, "use curl")

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversation) < 2 {
		t.Fatalf("expected system plus steer user message, got %#v", conversation)
	}
	last := conversation[len(conversation)-1]
	if last.Role != provider.RoleUser || !strings.Contains(last.Content, "<user_input>\nuse curl\n</user_input>") {
		t.Fatalf("expected standalone steer as user message, got %#v", last)
	}
}

func TestBuildConversationIncludesViewImageToolContentParts(t *testing.T) {
	cfg := testConfig(t)
	workdir := t.TempDir()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "openai", "gpt-5.4", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	imagePath := filepath.Join(workdir, "screen.png")
	writeAgentTestPNG(t, imagePath)
	imageMeta, err := attachment.NewManager(cfg.StateDir()).ImportSessionFile(session.ID, imagePath, "image/png", "view_image")
	if err != nil {
		t.Fatal(err)
	}
	imageMeta.Path, imageMeta.Original = "", ""
	toolReq := tools.Request{Tool: domain.ToolKindViewImage, ToolCallID: "call_image", Args: map[string]string{"path": "screen.png"}}
	appendAssistantToolTimelineItem(t, st, chat.ID, toolReq, "")
	attachToolResultTimelineItem(t, st, chat.ID, toolReq, "Viewed image screen.png", tools.ViewImageStoredResult{
		Path:       "screen.png",
		MIMEType:   "image/png",
		SessionID:  string(session.ID),
		Attachment: &imageMeta,
		Summary:    "Viewed image screen.png",
	})

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversation) < 2 {
		t.Fatalf("expected tool message in conversation, got %#v", conversation)
	}
	msg := conversation[len(conversation)-1]
	if msg.Role != provider.RoleTool || msg.ToolCallID != "call_image" {
		t.Fatalf("expected tool message with tool call id, got %#v", msg)
	}
	if got := len(msg.ContentParts); got != 2 {
		t.Fatalf("expected text and image content parts, got %#v", msg.ContentParts)
	}
	if msg.ContentParts[0].Type != "text" || !strings.Contains(msg.ContentParts[0].Text, "Viewed image screen.png") {
		t.Fatalf("expected leading text content part, got %#v", msg.ContentParts[0])
	}
	if msg.ContentParts[1].Type != "image_url" {
		t.Fatalf("expected trailing image content part, got %#v", msg.ContentParts[1])
	}
	if len(msg.ContentParts[1].Data) == 0 {
		t.Fatalf("expected image bytes in content part, got %#v", msg.ContentParts[1])
	}
}

func TestBuildConversationIncludesMCPImageContent(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "openai", "gpt-5.4", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	photoPath := filepath.Join(t.TempDir(), "contact.png")
	writeAgentTestPNG(t, photoPath)
	photo, err := os.ReadFile(photoPath)
	if err != nil {
		t.Fatal(err)
	}
	toolReq := tools.Request{Tool: domain.ToolKindMCP, ToolCallID: "call_photo", Args: map[string]string{"server": "exchange", "tool": "exchange_contacts"}}
	appendAssistantToolTimelineItem(t, st, chat.ID, toolReq, "")
	attachToolResultTimelineItem(t, st, chat.ID, toolReq, "Contact photo (image/png).", tools.MCPStoredResult{
		ServerID: "exchange",
		ToolName: "exchange_contacts",
		Content: []tools.MCPStoredContentItem{
			{Type: "text", Text: "Contact photo (image/png)."},
			{Type: "image", MIMEType: "image/png", Data: photo, Size: int64(len(photo))},
		},
	})

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	msg := conversation[len(conversation)-1]
	if msg.Role != provider.RoleTool || msg.ToolCallID != "call_photo" || len(msg.ContentParts) != 2 {
		t.Fatalf("MCP photo tool message = %#v", msg)
	}
	if msg.ContentParts[0].Type != "text" || msg.ContentParts[1].Type != "image_url" || len(msg.ContentParts[1].Data) == 0 {
		t.Fatalf("MCP photo content parts = %#v", msg.ContentParts)
	}
}

func writeAgentTestPNG(t *testing.T, path string) {
	t.Helper()
	photo := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	photo.Set(0, 0, color.NRGBA{R: 0xff, G: 0x80, A: 0xff})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, photo); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBuildConversationIncludesImageAndTextAttachments(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "openai", "gpt-5.4", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)

	imageDraft, err := engine.files.ImportClipboardImage([]byte("\x89PNG\r\n\x1a\nfake"))
	if err != nil {
		t.Fatal(err)
	}
	imageMeta, err := engine.files.AdoptDraft(imageDraft, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	textPath := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(textPath, []byte("remember this"), 0o644); err != nil {
		t.Fatal(err)
	}
	textDraft, err := engine.files.ImportFile(textPath)
	if err != nil {
		t.Fatal(err)
	}
	textMeta, err := engine.files.AdoptDraft(textDraft, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	appendUserTimelineItemWithAttachments(t, st, chat.ID, "inspect these", []domain.Attachment{
		{ID: imageMeta.ID, Name: imageMeta.Name, MIME: imageMeta.MIME, Path: imageMeta.Path, Size: imageMeta.Size, Source: imageMeta.Source, Original: imageMeta.Original},
		{ID: textMeta.ID, Name: textMeta.Name, MIME: textMeta.MIME, Path: textMeta.Path, Size: textMeta.Size, Source: textMeta.Source, Original: textMeta.Original},
	})

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversation) < 2 {
		t.Fatalf("expected user message, got %#v", conversation)
	}
	userMsg := conversation[len(conversation)-1]
	if got := len(userMsg.ContentParts); got != 3 {
		t.Fatalf("expected image + text + attached text content parts, got %#v", userMsg.ContentParts)
	}
	if userMsg.ContentParts[0].Type != "image_url" {
		t.Fatalf("expected leading image attachment content part, got %#v", userMsg.ContentParts)
	}
	if userMsg.ContentParts[1].Type != "text" || strings.TrimSpace(userMsg.ContentParts[1].Text) == "" {
		t.Fatalf("expected prompt text after image, got %#v", userMsg.ContentParts[1])
	}
	if userMsg.ContentParts[2].Type != "text" || !strings.Contains(userMsg.ContentParts[2].Text, "remember this") {
		t.Fatalf("expected attached text file content, got %#v", userMsg.ContentParts[2])
	}
}

func TestPreviewNextRequestIncludesUnsentDraftMessage(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "saved prompt")

	req, err := engine.PreviewNextRequest(context.Background(), session, "unsent draft", nil, nil, "Permission mode changed")
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "test-model" {
		t.Fatalf("expected model in preview request, got %#v", req)
	}
	if len(req.Messages) != 4 {
		t.Fatalf("expected system prompt, saved prompt, visible session update, and unsent draft, got %#v", req.Messages)
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role != provider.RoleUser || last.Content != "unsent draft" {
		t.Fatalf("expected unsent draft as final user message, got %#v", last)
	}
	if req.Messages[len(req.Messages)-3].Content != "saved prompt" {
		t.Fatalf("expected stored conversation before draft, got %#v", req.Messages)
	}
	if req.Messages[len(req.Messages)-2].Role != provider.RoleUser || req.Messages[len(req.Messages)-2].Content != "Session update:\nPermission mode changed" {
		t.Fatalf("expected visible session update before draft, got %#v", req.Messages)
	}
	if strings.Contains(req.Messages[0].Content, "Permission mode changed") {
		t.Fatalf("expected session update outside system prompt, got %q", req.Messages[0].Content)
	}
}

func TestPreviewNextRequestUsesSingleLeadingSystemMessage(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(repo, ".agents", "skills", "review", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillPath, []byte("---\nname: review\ndescription: Review code carefully\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.ProjectRoot = repo
	session.AgentsResolved = "Follow repository instructions."

	req, err := engine.PreviewNextRequest(context.Background(), session, "what's in this folder?", nil, nil, "Permission mode changed")
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 3 {
		t.Fatalf("expected one system message, visible session update, and user message, got %#v", req.Messages)
	}
	if req.Messages[0].Role != provider.RoleSystem {
		t.Fatalf("expected leading system message, got %#v", req.Messages)
	}
	if req.Messages[1].Role != provider.RoleUser || req.Messages[1].Content != "Session update:\nPermission mode changed" {
		t.Fatalf("expected visible session update after system message, got %#v", req.Messages)
	}
	if req.Messages[2].Role != provider.RoleUser {
		t.Fatalf("expected trailing user message, got %#v", req.Messages)
	}
	for _, want := range []string{
		"You are koder, a browser-based coding agent with local workspace tools.",
		"Runtime environment:",
		"Current working directory: " + repo,
		"Resolved project AGENTS.md instructions:\nFollow repository instructions.",
		"$skill-name",
	} {
		if !strings.Contains(req.Messages[0].Content, want) {
			t.Fatalf("expected %q in leading system message, got %q", want, req.Messages[0].Content)
		}
	}
	if strings.Contains(req.Messages[0].Content, "Session update:\nPermission mode changed") {
		t.Fatalf("expected session update outside system prompt, got %q", req.Messages[0].Content)
	}
}

func TestRunPromptWithUnsupportedPDFAttachmentFailsBeforeProviderCall(t *testing.T) {
	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: "http://127.0.0.1:1/v1",
			Timeout: 50 * time.Millisecond,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	pdfPath := filepath.Join(t.TempDir(), "doc.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\nfake"), 0o644); err != nil {
		t.Fatal(err)
	}
	draft, err := engine.files.ImportFile(pdfPath)
	if err != nil {
		t.Fatal(err)
	}
	chatRecord := defaultChatForSession(t, st, session.ID)
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	updates, unsub := rt.Subscribe()
	defer unsub()
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "summarize", Attachments: []attachment.Draft{draft}})
	events := collectLiveUpdates(t, rt, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindError
	})
	for _, evt := range events {
		if evt.Kind == domain.EventKindError {
			return
		}
	}
	t.Fatal("expected unsupported pdf attachment to be rejected")
}

func TestPreviewNextRequestIncludesStructuredFileReference(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "README.md"), []byte("hello refs"), 0o644); err != nil {
		t.Fatal(err)
	}
	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.ProjectRoot = workdir

	prompt := "check @README.md"
	refs := []reference.Draft{{
		Kind:    reference.KindFile,
		Path:    "README.md",
		Display: "@README.md",
		Start:   len("check "),
		End:     len(prompt),
	}}
	req, err := engine.PreviewNextRequest(context.Background(), session, prompt, nil, refs, "")
	if err != nil {
		t.Fatal(err)
	}
	userMsg := req.Messages[len(req.Messages)-1]
	if len(userMsg.ContentParts) != 2 {
		t.Fatalf("expected prompt text plus resolved reference, got %#v", userMsg.ContentParts)
	}
	if userMsg.ContentParts[0].Text != "check " {
		t.Fatalf("unexpected leading text part: %#v", userMsg.ContentParts)
	}
	if !strings.Contains(userMsg.ContentParts[1].Text, "Referenced file README.md") || !strings.Contains(userMsg.ContentParts[1].Text, "hello refs") {
		t.Fatalf("expected resolved file reference content, got %#v", userMsg.ContentParts[1])
	}
}

func TestPreviewNextRequestIncludesQwenPresetExtraBody(t *testing.T) {
	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: "http://127.0.0.1:8000/v1",
		},
	}
	cfg.SetModelConfig(config.ModelConfig{
		ProviderID:  "test",
		ModelID:     "Qwen/Qwen3.6-35B-A3B",
		ModelPreset: provider.ModelPresetAuto,
	})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "Qwen/Qwen3.6-35B-A3B", nil)
	if err != nil {
		t.Fatal(err)
	}
	req, err := engine.PreviewNextRequest(context.Background(), session, "continue", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	got, ok := req.ExtraBody["chat_template_kwargs"].(map[string]any)
	if !ok || got["preserve_thinking"] != true || got["enable_thinking"] != false {
		t.Fatalf("expected qwen non-thinking kwargs, got %#v", req.ExtraBody)
	}
	if _, ok := req.ExtraBody["thinking_token_budget"]; ok {
		t.Fatalf("expected qwen preset to omit thinking token budget, got %#v", req.ExtraBody)
	}
}

func TestPreviewNextRequestIncludesExplicitModelSettings(t *testing.T) {
	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: "http://127.0.0.1:8000/v1",
		},
	}
	temperature := 0.6
	topP := 0.8
	cfg.SetModelConfig(config.ModelConfig{
		ProviderID:     "test",
		ModelID:        "Qwen/Qwen3.6-35B-A3B",
		ModelPreset:    provider.ModelPresetAuto,
		Temperature:    &temperature,
		TopP:           &topP,
		ThinkingMode:   "disabled",
		ThinkingBudget: 2048,
	})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "Qwen/Qwen3.6-35B-A3B", nil)
	if err != nil {
		t.Fatal(err)
	}
	req, err := engine.PreviewNextRequest(context.Background(), session, "continue", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if req.ExtraBody["temperature"] != 0.6 || req.ExtraBody["top_p"] != 0.8 {
		t.Fatalf("expected sampling settings in request, got %#v", req.ExtraBody)
	}
	got, ok := req.ExtraBody["chat_template_kwargs"].(map[string]any)
	if !ok || got["enable_thinking"] != false || got["preserve_thinking"] != true {
		t.Fatalf("expected thinking disabled in request, got %#v", req.ExtraBody)
	}
}

func TestPreviewNextRequestHidesGloballyDisabledTools(t *testing.T) {
	cfg := testConfig(t)
	cfg.Tools.Enabled[domain.ToolKindBash] = false
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, cfg.Defaults.ModelID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionToolStates(context.Background(), st, session.ID, map[domain.ToolKind]bool{
		domain.ToolKindBash: true,
	}); err != nil {
		t.Fatal(err)
	}

	req, err := engine.PreviewNextRequest(context.Background(), session, "continue", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, def := range req.Tools {
		if def.Function.Name == domain.ToolKindBash.String() {
			t.Fatalf("expected globally disabled bash to be hidden from request tools: %#v", req.Tools)
		}
	}
}

func TestPreviewNextRequestKeepsStableMCPToolOrder(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test-mcp", Version: "v1.0.0"}, nil)
	server.AddTool(&sdkmcp.Tool{Name: "zeta", Description: "late tool", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, _ *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{}, nil
	})
	server.AddTool(&sdkmcp.Tool{Name: "alpha", Description: "early tool", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, _ *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{}, nil
	})

	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server }, &sdkmcp.StreamableHTTPOptions{JSONResponse: true})
	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()

	manager, err := mcp.NewManager(map[string]config.MCPServer{
		"docs": {URL: httpServer.URL, AlwaysLoad: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := manager.DisconnectServer("docs"); err != nil {
			t.Errorf("disconnect docs server: %v", err)
		}
	}()
	if err := manager.ConnectAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	engine := New(cfg, st, nil, manager)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionToolStates(context.Background(), st, session.ID, map[domain.ToolKind]bool{
		domain.ToolKindMCP: true,
	}); err != nil {
		t.Fatal(err)
	}

	req, err := engine.PreviewNextRequest(context.Background(), session, "continue", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var mcpNames []string
	for _, def := range req.Tools {
		if strings.HasPrefix(def.Function.Name, "_docs_") || def.Function.Name == "alpha" || def.Function.Name == "zeta" {
			mcpNames = append(mcpNames, def.Function.Name)
		}
	}
	if len(mcpNames) != 2 {
		t.Fatalf("expected 2 MCP tool definitions, got %v", mcpNames)
	}
	if !slices.Equal(mcpNames, []string{"alpha", "zeta"}) {
		t.Fatalf("expected MCP tools sorted by name in request, got %v", mcpNames)
	}
}

func TestParseProviderToolCallResolvesExposedMCPName(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test-mcp", Version: "v1.0.0"}, nil)
	server.AddTool(&sdkmcp.Tool{Name: "list_accounts", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, _ *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{}, nil
	})

	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server }, &sdkmcp.StreamableHTTPOptions{JSONResponse: true})
	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()

	manager, err := mcp.NewManager(map[string]config.MCPServer{
		"exchange-mcp": {URL: httpServer.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := manager.DisconnectServer("exchange-mcp"); err != nil {
			t.Errorf("disconnect exchange-mcp server: %v", err)
		}
	}()
	if err := manager.ConnectAll(context.Background()); err != nil {
		t.Fatal(err)
	}

	engine := New(cfg, st, nil, manager)
	parsed := engine.ParseProviderToolCallsForTranscript([]provider.ToolCall{{
		ID: "call_1",
		Function: provider.FunctionCall{
			Name:      "list_accounts",
			Arguments: `{}`,
		},
	}}, "session-1")
	if parsed.Err != nil {
		t.Fatal(parsed.Err)
	}
	if len(parsed.Requests) != 1 {
		t.Fatalf("expected one parsed MCP request, got %#v", parsed.Requests)
	}
	request := parsed.Requests[0]
	if request.Tool != domain.ToolKindMCP || request.Args["server"] != "exchange-mcp" || request.Args["tool"] != "list_accounts" {
		t.Fatalf("unexpected parsed MCP request: %#v", request)
	}
}

func TestBuildConversationPreservesSeparateReasoningForQwenPreset(t *testing.T) {
	cfg := testConfig(t).WithManagedAssetsDir(t.TempDir())
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: "http://127.0.0.1:8000/v1",
		},
	}
	cfg.SetModelConfig(config.ModelConfig{
		ProviderID:  "test",
		ModelID:     "Qwen/Qwen3.6-35B-A3B",
		ModelPreset: provider.ModelPresetQwen36PreserveThinking,
	})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "Qwen/Qwen3.6-35B-A3B", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{
		Reasoning: domain.ReasoningContent{Text: "hidden trace"},
		Text:      "done",
	})

	conversation, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversation) == 0 {
		t.Fatalf("expected assistant message, got %#v", conversation)
	}
	assistant := conversation[len(conversation)-1]
	if assistant.Content != "done" || assistant.ReasoningContent != "hidden trace" {
		t.Fatalf("expected separately preserved reasoning, got %#v", assistant)
	}
}

func TestApproveContinuesModelWithToolOutput(t *testing.T) {
	t.Skip("permission approval profiles were replaced by session access settings")
	t.Parallel()

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		requests = append(requests, string(body))
		callIndex := len(requests)
		switch callIndex {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf hello\"}"}}]}}],"usage":{"total_tokens":1}}`))
		case 2:
			if !strings.Contains(string(body), `"tool_call_id":"call_1"`) {
				t.Fatalf("expected second request to include tool call id, got %s", string(body))
			}
			if !strings.Contains(string(body), `"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf hello\"}"}}]`) {
				t.Fatalf("expected second request to include assistant tool call, got %s", string(body))
			}
			if !strings.Contains(string(body), `"role":"tool","content":"hello","tool_call_id":"call_1"`) {
				t.Fatalf("expected second request to include tool output, got %s", string(body))
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored title"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.Permissions.Profiles["default"] = config.PermissionProfile{
		Rules: []config.PermissionRule{
			{Tool: domain.ToolKindFileRead, Pattern: "*", Action: accesssettings.PermissionModeAllow},
			{Tool: domain.ToolKindFileGlob, Pattern: "*", Action: accesssettings.PermissionModeAllow},
			{Tool: domain.ToolKindFileGrep, Pattern: "*", Action: accesssettings.PermissionModeAllow},
			{Tool: domain.ToolKindBash, Pattern: "*", Action: accesssettings.PermissionModeAsk},
		},
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, "default"); err != nil {
		t.Fatal(err)
	}

	chatRecord := defaultChatForSession(t, st, session.ID)
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	updates, unsub := rt.Subscribe()
	defer unsub()
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "say hello"})
	events := collectLiveUpdates(t, rt, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindApprovalAsk
	})
	var approvalID id.ID
	for _, evt := range events {
		if evt.Kind == domain.EventKindApprovalAsk {
			id, convErr := parseApprovalID(evt.Meta["approval_id"])
			if convErr != nil {
				t.Fatal(convErr)
			}
			approvalID = id
		}
	}
	if approvalID == "" {
		t.Fatal("expected approval request")
	}

	approvedEvents := approveOnlyPendingTool(t, rt, updates, st, chatRecord.ID)
	var sawToolResult bool
	var sawFinalAnswer bool
	for _, evt := range approvedEvents {
		if evt.Kind == domain.EventKindToolResult && strings.Contains(evt.Text, "hello") {
			sawToolResult = true
		}
		if evt.Kind == domain.EventKindMessageDelta && evt.Text == "done" {
			sawFinalAnswer = true
		}
	}
	if !sawToolResult {
		t.Fatal("expected tool result event")
	}
	if !sawFinalAnswer {
		t.Fatal("expected final assistant answer after approval")
	}
	if len(requests) < 2 {
		t.Fatalf("expected at least two provider requests, got %d", len(requests))
	}
}

func TestPermissionProfileChangeReevaluatesPendingApproval(t *testing.T) {
	t.Skip("permission approval profiles were replaced by session access settings")
	t.Parallel()

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		requests = append(requests, string(body))
		switch len(requests) {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf hello\"}"}}]}}],"usage":{"total_tokens":1}}`))
		case 2:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored title"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.Permissions.Profile = permissionprofile.ProfileAsk
	cfg.Permissions.Profiles[permissionprofile.ProfileAsk] = config.PermissionProfile{
		Root:      string(permissionprofile.ModeReadOnly),
		Workspace: string(permissionprofile.ModeReadWrite),
		Rules: []config.PermissionRule{{
			Tool:    domain.ToolKindBash,
			Pattern: "*",
			Action:  accesssettings.PermissionModeAsk,
		}},
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileAsk); err != nil {
		t.Fatal(err)
	}

	chatRecord := defaultChatForSession(t, st, session.ID)
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	updates, unsub := rt.Subscribe()
	defer unsub()
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "say hello"})
	events := collectLiveUpdates(t, rt, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindApprovalAsk
	})
	var approvalID id.ID
	for _, evt := range events {
		if evt.Kind == domain.EventKindApprovalAsk {
			approvalID, err = parseApprovalID(evt.Meta["approval_id"])
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if approvalID == "" {
		t.Fatal("expected approval request")
	}
	pendingBefore, err := testPendingApprovalsForChat(context.Background(), st, chatRecord.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pendingBefore) != 1 {
		t.Fatalf("expected one pending approval, got %#v", pendingBefore)
	}

	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileFullAccess); err != nil {
		t.Fatal(err)
	}
	updated, err := modeltest.GetSession(context.Background(), st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	rt.SetSession(updated)
	rt.ApproveTool(string(pendingBefore[0].ToolCallID))

	var sawToolResult bool
	var sawFinalAnswer bool
	reevalEvents := collectLiveUpdates(t, rt, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindMessageDone || evt.Kind == domain.EventKindError
	})
	for _, evt := range reevalEvents {
		if evt.Kind == domain.EventKindToolResult && strings.Contains(evt.Text, "hello") {
			sawToolResult = true
		}
		if evt.Kind == domain.EventKindMessageDelta && evt.Text == "done" {
			sawFinalAnswer = true
		}
	}
	if !sawToolResult {
		t.Fatal("expected tool result after re-evaluation")
	}
	if !sawFinalAnswer {
		t.Fatal("expected final assistant answer after re-evaluation")
	}

	if updated.PermissionProfile != permissionprofile.ProfileFullAccess {
		t.Fatalf("expected permission profile %q, got %q", permissionprofile.ProfileFullAccess, updated.PermissionProfile)
	}

	chats, err := modeltest.ListChats(context.Background(), st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 1 {
		t.Fatalf("expected one chat, got %d", len(chats))
	}
	pending, err := testPendingApprovalsForChat(context.Background(), st, chats[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected no pending approvals after re-evaluation, got %#v", pending)
	}
	if len(requests) < 2 {
		t.Fatalf("expected approval re-evaluation to continue the model, got %d requests", len(requests))
	}
}

func TestRunPromptExecutesMultipleToolCallsInParallel(t *testing.T) {
	t.Parallel()

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		requests = append(requests, string(body))
		switch len(requests) {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_slow","type":"function","function":{"name":"bash","arguments":"{\"command\":\"sleep 0.2; printf slow\"}"}},{"id":"call_fast","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf fast\"}"}}]}}],"usage":{"total_tokens":1}}`))
		case 2:
			if !strings.Contains(string(body), `"tool_call_id":"call_slow"`) || !strings.Contains(string(body), `"tool_call_id":"call_fast"`) {
				t.Fatalf("expected second request to include both tool outputs, got %s", string(body))
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored title"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.Permissions.Profile = permissionprofile.ProfileFullAccess

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileFullAccess); err != nil {
		t.Fatal(err)
	}

	chatRecord := defaultChatForSession(t, st, session.ID)
	events := runLivePrompt(t, engine, session, chatRecord, "say hello")
	var toolResults []string
	var sawFinalAnswer bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindToolResult {
			toolResults = append(toolResults, evt.Text)
		}
		if evt.Kind == domain.EventKindMessageDelta && evt.Text == "done" {
			sawFinalAnswer = true
		}
	}
	if len(toolResults) != 2 {
		t.Fatalf("expected two tool results, got %#v", toolResults)
	}
	if !strings.Contains(toolResults[0], "fast") {
		t.Fatalf("expected faster tool result first, got %#v", toolResults)
	}
	if !strings.Contains(toolResults[1], "slow") {
		t.Fatalf("expected slower tool result second, got %#v", toolResults)
	}
	if !sawFinalAnswer {
		t.Fatal("expected final assistant answer after tool call")
	}
	if len(requests) < 2 {
		t.Fatalf("expected at least two provider requests, got %d", len(requests))
	}
}

func TestHandleModelToolCallsStopsAfterToolBatchWhenStopRequested(t *testing.T) {
	t.Parallel()

	cfg := testConfig(t)
	cfg.Permissions.Profile = permissionprofile.ProfileFullAccess

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileFullAccess); err != nil {
		t.Fatal(err)
	}
	chat, err := modeltest.CreateChat(context.Background(), st, session.ID, "chat", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	out := make(chan domain.Event, 8)
	ctx := chatpkg.WithShouldStop(context.Background(), func() bool { return true })
	req := tools.Request{
		Tool:       domain.ToolKindBash,
		ToolCallID: "call_1",
		Args:       map[string]string{"command": "printf hi"},
	}
	rt, err := engine.Chat(context.Background(), session, chat)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.AppendAssistantToolRequests(context.Background(), domain.TimelineItem{}, []tools.Request{req}, "", domain.ReasoningContent{}, domain.Usage{}, domain.ModelPerformance{}); err != nil {
		t.Fatal(err)
	}
	needsApproval, err := rt.RunToolCalls(ctx, []tools.Request{req}, out)
	if err != nil {
		t.Fatalf("expected graceful stop after tool call, got %v", err)
	}
	if needsApproval {
		t.Fatal("did not expect approval request")
	}
	close(out)
	var sawToolStart bool
	var sawToolResult bool
	for evt := range out {
		if evt.Kind == domain.EventKindToolStart {
			sawToolStart = true
		}
		if evt.Kind == domain.EventKindToolResult && strings.Contains(evt.Text, "hi") {
			sawToolResult = true
		}
	}
	if !sawToolStart {
		t.Fatal("expected tool start event")
	}
	if !sawToolResult {
		t.Fatal("expected persisted tool result before cancellation")
	}
}

func TestResumePendingToolCallsExecutesAndContinues(t *testing.T) {
	for _, tt := range []struct {
		name string
		tool tools.ID
		args map[string]string
	}{
		{"legacy bash", tools.Bash, map[string]string{"command": "printf hi"}},
		{"exec without description", tools.ExecCommand, map[string]string{"cmd": "printf hi"}},
		{"exec with legacy comment", tools.ExecCommand, map[string]string{"cmd": "printf hi", "comment": "Print greeting"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var requests int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					http.NotFound(w, r)
					return
				}
				requests++
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
			}))
			defer server.Close()

			cfg := testConfig(t)
			cfg.Providers = map[string]config.Provider{"test": {BaseURL: server.URL + "/v1", Timeout: time.Second}}
			cfg.Defaults.ProviderID = "test"
			cfg.Defaults.ModelID = "test-model"
			cfg.Permissions.Profile = permissionprofile.ProfileFullAccess

			st, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()

			engine := New(cfg, st, nil)
			session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileFullAccess); err != nil {
				t.Fatal(err)
			}
			chat := defaultChatForSession(t, st, session.ID)
			req := tools.Request{
				Tool:       tt.tool,
				ToolCallID: "call_1",
				Args:       tt.args,
			}
			appendAssistantToolTimelineItem(t, st, chat.ID, req, "")

			rt, err := engine.Chat(context.Background(), session, chat)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(rt.Close)
			items := waitForTimelineCondition(t, st, chat.ID, func(items []domain.TimelineItem) bool {
				var sawToolResult bool
				var sawFinalAnswer bool
				for _, item := range items {
					if assistant, ok := item.Content.(domain.AssistantMessage); ok {
						if call := assistant.ToolByID(domain.ToolCallID("call_1")); call != nil && call.Result != nil && strings.Contains(call.Result.Text, "hi") {
							sawToolResult = true
						}
						if assistant.Text == "done" {
							sawFinalAnswer = true
						}
					}
				}
				return sawToolResult && sawFinalAnswer
			})
			var sawToolResult bool
			var sawFinalAnswer bool
			for _, item := range items {
				assistant, ok := item.Content.(domain.AssistantMessage)
				if !ok {
					continue
				}
				if call := assistant.ToolByID(domain.ToolCallID("call_1")); call != nil && call.Result != nil && strings.Contains(call.Result.Text, "hi") {
					sawToolResult = true
				}
				if assistant.Text == "done" {
					sawFinalAnswer = true
				}
			}
			if !sawToolResult {
				t.Fatal("expected resumed tool result")
			}
			if !sawFinalAnswer {
				t.Fatal("expected final assistant answer")
			}
			if requests != 1 {
				t.Fatalf("expected one continuation request, got %d", requests)
			}
			waitForChatInactive(t, rt)
		})
	}
}

func TestResumePendingToolCallsIgnoresLaterQueuedUserMessage(t *testing.T) {
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		requests++
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if requests == 1 {
			var payload struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Fatalf("decode request body: %v", err)
			}
			for _, message := range payload.Messages {
				if strings.Contains(message.Content, "next user turn") {
					t.Fatalf("pending tool continuation should not include queued user message: %s", body)
				}
			}
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{"test": {BaseURL: server.URL + "/v1", Timeout: time.Second}}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.Permissions.Profile = permissionprofile.ProfileFullAccess

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileFullAccess); err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	req := tools.Request{
		Tool:       domain.ToolKindBash,
		ToolCallID: "call_1",
		Args:       map[string]string{"command": "printf hi"},
	}
	appendAssistantToolTimelineItem(t, st, chat.ID, req, "")
	chat.QueuedInputs = []domain.QueuedInput{{
		ID:        id.New(),
		Kind:      domain.QueuedInputKindQueued,
		Delivery:  domain.QueuedInputDeliveryNextTurn,
		Origin:    domain.QueuedInputOriginUser,
		Text:      "next user turn",
		Source:    domain.UserMessageSourceUser,
		CreatedAt: time.Now().UTC(),
	}}
	if err := testSetChatQueuedInputs(context.Background(), st, chat.ID, chat.QueuedInputs); err != nil {
		t.Fatal(err)
	}

	rt, err := engine.Chat(context.Background(), session, chat)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	items := waitForTimelineCondition(t, st, chat.ID, func(items []domain.TimelineItem) bool {
		for _, item := range items {
			assistant, ok := item.Content.(domain.AssistantMessage)
			if !ok {
				continue
			}
			if call := assistant.ToolByID(domain.ToolCallID("call_1")); call != nil && call.Result != nil && strings.Contains(call.Result.Text, "hi") {
				return true
			}
		}
		return false
	})
	var sawToolResult bool
	for _, item := range items {
		assistant, ok := item.Content.(domain.AssistantMessage)
		if !ok {
			continue
		}
		if call := assistant.ToolByID(domain.ToolCallID("call_1")); call != nil && call.Result != nil && strings.Contains(call.Result.Text, "hi") {
			sawToolResult = true
		}
	}
	if !sawToolResult {
		t.Fatal("expected resumed tool result")
	}
	waitForChatInactive(t, rt)
}

func TestRunPromptAllowedToolTransitionsPendingToRunning(t *testing.T) {
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		requests++
		switch requests {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"sleep 0.3; printf hi\"}"}}]}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{"test": {BaseURL: server.URL + "/v1", Timeout: time.Second}}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.Permissions.Profile = permissionprofile.ProfileFullAccess

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileFullAccess); err != nil {
		t.Fatal(err)
	}

	chat := defaultChatForSession(t, st, session.ID)
	var sawRunning bool
	var sawRunningEventItem bool
	events := runLivePromptObserve(t, engine, session, chat, "run slow command", func(evt domain.Event) {
		if evt.Kind == domain.EventKindToolStart {
			if assistant, ok := evt.Item.Content.(domain.AssistantMessage); ok {
				if call := assistant.ToolByID(domain.ToolCallID("call_1")); call != nil && call.Status == domain.ToolStatusRunning {
					sawRunningEventItem = true
				}
			}
			sawRunning = waitForToolStatus(t, st, chat.ID, "call_1", domain.ToolStatusRunning)
		}
	})
	var sawDone bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindToolResult && strings.Contains(evt.Text, "hi") {
			sawDone = true
		}
	}
	if !sawRunning {
		t.Fatal("expected allowed tool to transition to running before completion")
	}
	if !sawRunningEventItem {
		t.Fatal("expected tool start event to carry running timeline item")
	}
	if !sawDone {
		t.Fatal("expected allowed tool result")
	}
	assertToolStatus(t, st, chat.ID, "call_1", domain.ToolStatusDone)
}

func TestRunPromptDeniedToolTransitionsPendingToDenied(t *testing.T) {
	t.Skip("permission approval profiles were replaced by session access settings")
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf hi\"}"}}]}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{"test": {BaseURL: server.URL + "/v1", Timeout: time.Second}}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.Permissions.Profiles["default"] = config.PermissionProfile{
		Rules: []config.PermissionRule{{Tool: domain.ToolKindBash, Pattern: "*", Action: accesssettings.PermissionModeDeny}},
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, "default"); err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "run command")
	var sawDenied bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindToolResult && strings.Contains(evt.Text, "denied by policy") {
			sawDenied = true
		}
	}
	if !sawDenied {
		t.Fatal("expected denied tool result")
	}
	chat := defaultChatForSession(t, st, session.ID)
	assertToolStatus(t, st, chat.ID, "call_1", domain.ToolStatusDenied)
	pending, err := testPendingApprovalsForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected no derived pending approvals for denied tool, got %#v", pending)
	}
}

func TestPendingExecutableToolCallsIgnoresStalePendingBeforeLaterUser(t *testing.T) {
	t.Parallel()

	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	req := tools.Request{
		Tool:       domain.ToolKindFileRead,
		ToolCallID: "old_call",
		Args:       map[string]string{"path": "README.md"},
	}
	appendAssistantToolTimelineItem(t, st, chat.ID, req, "")
	appendUserTimelineItem(t, st, chat.ID, "continue")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "done"})

	calls, err := engine.toolsRuntime.PendingExecutableToolCalls(context.Background(), chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Fatalf("expected no stale calls, got %#v", calls)
	}
}

func TestPendingExecutableToolCallsIgnoresStalePendingBeforeFinalAssistant(t *testing.T) {
	t.Parallel()

	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	req := tools.Request{
		Tool:       domain.ToolKindFileRead,
		ToolCallID: "old_call",
		Args:       map[string]string{"path": "README.md"},
	}
	appendAssistantToolTimelineItem(t, st, chat.ID, req, "")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "done"})

	calls, err := engine.toolsRuntime.PendingExecutableToolCalls(context.Background(), chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Fatalf("expected no stale calls, got %#v", calls)
	}
}

func TestExecutePreparedToolCallDoesNotPersistCanceledToolFailure(t *testing.T) {
	t.Parallel()

	cfg := testConfig(t)
	cfg.Permissions.Profile = permissionprofile.ProfileFullAccess

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat, err := modeltest.CreateChat(context.Background(), st, session.ID, "chat", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	req := tools.Request{
		Tool:       domain.ToolKindBash,
		ToolCallID: "call_1",
		Args:       map[string]string{"command": "sleep 1"},
	}
	appendAssistantToolTimelineItem(t, st, chat.ID, req, "")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, runErr := engine.executePreparedToolCall(ctx, chat.ID, session.ID, req)
		done <- runErr
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case runErr := <-done:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("expected context canceled, got %v", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tool cancellation")
	}

	_, parts, err := timelineTranscriptForChat(t, st, chat)
	if err != nil {
		t.Fatal(err)
	}
	for _, byMessage := range parts {
		for _, part := range byMessage {
			if strings.Contains(part.Text(), "context canceled") {
				t.Fatalf("unexpected persisted cancellation tool failure: %#v", part)
			}
		}
	}
}

func TestRunPromptStreamsAssistantResponseWhenEnabled(t *testing.T) {
	t.Parallel()

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		requests = append(requests, string(body))
		switch len(requests) {
		case 1:
			if !strings.Contains(string(body), `"stream":true`) {
				t.Fatalf("expected streaming request body, got %s", string(body))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}],\"usage\":{\"total_tokens\":1}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored title"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
			Stream:  true,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "say hello")
	var deltas []string
	var sawDone bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindMessageDelta {
			deltas = append(deltas, evt.Text)
		}
		if evt.Kind == domain.EventKindMessageDone {
			sawDone = true
		}
	}
	if strings.Join(deltas, "") != "hello" {
		t.Fatalf("expected streamed deltas hello, got %#v", deltas)
	}
	if !sawDone {
		t.Fatal("expected message done event")
	}
	if len(requests) == 0 {
		t.Fatal("expected provider request")
	}
}

func TestRunPromptIgnoresMalformedProviderToolCallsWhenTextIsPresent(t *testing.T) {
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		requests++
		switch requests {
		case 1:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning\":\"Thinking\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hello\",\"tool_calls\":[{\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"arguments\":\"{}\"}}]}}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored title"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
			Stream:  true,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "say hello")
	var sawDone, sawError bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindMessageDone {
			sawDone = true
		}
		if evt.Kind == domain.EventKindError {
			sawError = true
		}
	}
	if !sawDone {
		t.Fatal("expected streamed turn to complete")
	}
	if sawError {
		t.Fatal("did not expect malformed provider tool call to surface as turn error when text is present")
	}

	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 {
		t.Fatalf("expected user and assistant messages, got %d", len(messages))
	}
	assistantParts := parts[messages[1].ID]
	var sawText bool
	for _, part := range assistantParts {
		if part.Kind == domain.PartKindText && part.Body == "hello" {
			sawText = true
		}
	}
	if !sawText {
		t.Fatalf("expected assistant text to be persisted despite malformed tool call, got %#v", assistantParts)
	}
}

func TestRunPromptPersistsInvalidKnownProviderToolCallAsToolError(t *testing.T) {
	t.Parallel()

	var requests [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, body)
		switch len(requests) {
		case 1:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"I'll update the task.\",\"tool_calls\":[{\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"tasks_update\",\"arguments\":\"{\\\"task_key\\\":\\\"M001T001\\\",\\\"status\\\":\\\"bogus\\\"}\"}}]}}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"I saw the tool error."}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
			Stream:  true,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chatRecord := defaultChatForSession(t, st, session.ID)

	events := runLivePrompt(t, engine, session, chatRecord, "update task")
	var sawToolDelta bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindToolCallDelta {
			sawToolDelta = true
		}
	}
	if !sawToolDelta {
		t.Fatal("expected tool call delta for persisted invalid tool call")
	}
	if len(requests) < 2 {
		t.Fatalf("expected invalid tool call to continue with tool error feedback, got %d requests", len(requests))
	}
	if !strings.Contains(string(requests[1]), "Invalid tool call: invalid task status") {
		t.Fatalf("expected second request to include tool error feedback, got %s", requests[1])
	}

	timeline, err := testTimelineForChat(context.Background(), st, chatRecord.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawErroredTool bool
	for _, item := range timeline {
		assistant, ok := item.Content.(domain.AssistantMessage)
		if !ok {
			continue
		}
		for _, tool := range assistant.Tools {
			if tool.Tool == domain.ToolKindTasksUpdate && tool.Status == domain.ToolStatusErrored && tool.Error != nil && strings.Contains(tool.Error.Message, "invalid task status") {
				sawErroredTool = true
			}
		}
	}
	if !sawErroredTool {
		t.Fatalf("expected transcript to contain errored tasks_update call, got %#v", timeline)
	}
}

func TestRunPromptPersistsOversizedStreamedToolCallAsToolError(t *testing.T) {
	t.Parallel()

	var requests [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, body)
		switch len(requests) {
		case 1:
			args, err := json.Marshal(map[string]string{
				"path":    "big.go",
				"content": strings.Repeat("x", 65*1024),
			})
			if err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(map[string]any{
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"id":    "call_big",
							"type":  "function",
							"index": 0,
							"function": map[string]any{
								"name":      "file_write",
								"arguments": string(args),
							},
						}},
					},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"I will use smaller edits."}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
			Stream:  true,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chatRecord := defaultChatForSession(t, st, session.ID)

	events := runLivePrompt(t, engine, session, chatRecord, "write a big file")
	var sawToolDelta bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindToolCallDelta {
			sawToolDelta = true
		}
	}
	if !sawToolDelta {
		t.Fatal("expected tool call delta for persisted oversized tool call")
	}
	if len(requests) < 2 {
		t.Fatalf("expected oversized tool call to continue with tool error feedback, got %d requests", len(requests))
	}
	if !strings.Contains(string(requests[1]), "file_write tool arguments exceeded 64 KiB") {
		t.Fatalf("expected second request to include stream limit feedback, got %s", requests[1])
	}
}

func TestRunPromptMessageDoneCarriesPersistedAssistantRecord(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second, Stream: true},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "say hello")
	var done domain.Event
	for _, evt := range events {
		if evt.Kind == domain.EventKindMessageDone {
			done = evt
		}
	}
	if done.Item.ID == "" {
		t.Fatal("expected persisted assistant item on message done")
	}
	assistant, ok := done.Item.Content.(domain.AssistantMessage)
	if !ok || assistant.Text != "hello" {
		t.Fatalf("expected persisted assistant timeline item, got %#v", done.Item)
	}
}

func TestRunPromptStoresAndReplaysCavemanReasoning(t *testing.T) {
	t.Parallel()

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		requests = append(requests, string(body))
		switch len(requests) {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done","reasoning":"I should inspect the files carefully and then edit the smallest surface."}}],"usage":{"total_tokens":10}}`))
		case 2:
			if !strings.Contains(string(body), `"stream":true`) {
				t.Fatalf("expected caveman rewrite request to stream, got %s", string(body))
			}
			var payload map[string]any
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Fatalf("decode caveman request: %v", err)
			}
			messages, ok := payload["messages"].([]any)
			if !ok || len(messages) != 2 {
				t.Fatalf("expected caveman system and user messages, got %s", string(body))
			}
			systemMsg, _ := messages[0].(map[string]any)
			userMsg, _ := messages[1].(map[string]any)
			if systemMsg["role"] != "system" || !strings.Contains(fmt.Sprint(systemMsg["content"]), "Caveman rewrite only") {
				t.Fatalf("expected caveman instruction as system message, got %s", string(body))
			}
			if userMsg["role"] != "user" || !strings.Contains(fmt.Sprint(userMsg["content"]), "MODEL_THINKING") || !strings.Contains(fmt.Sprint(userMsg["content"]), "inspect the files carefully") {
				t.Fatalf("expected model thinking as user message, got %s", string(body))
			}
			if payload["max_tokens"] != float64(256) {
				t.Fatalf("expected caveman max_tokens cap, got %s", string(body))
			}
			kwargs, ok := payload["chat_template_kwargs"].(map[string]any)
			if !ok || kwargs["enable_thinking"] != false || kwargs["preserve_thinking"] != false {
				t.Fatalf("expected caveman request to disable thinking, got %s", string(body))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"me inspect files.\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\" me edit small.\"}}],\"usage\":{\"total_tokens\":4}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		default:
			t.Fatalf("unexpected provider request %d: %s", len(requests), string(body))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second, Stream: false},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "Qwen/Qwen3.6-35B-A3B"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "Qwen/Qwen3.6-35B-A3B", ModelPreset: provider.ModelPresetAuto})
	cfg.Thinking.CavemanEnabled = true
	cfg.Thinking.CavemanMinTokens = 1
	cfg.Thinking.CavemanPrompt = "Caveman rewrite only:\n{{thinking}}"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	recorder := debugsrv.NewRecorder()
	engine := New(cfg, st, recorder)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "Qwen/Qwen3.6-35B-A3B", nil)
	if err != nil {
		t.Fatal(err)
	}
	events := runLivePromptDefault(t, engine, st, session, "go")
	var done domain.Event
	for _, evt := range events {
		if evt.Kind == domain.EventKindMessageDone {
			done = evt
		}
	}
	assistant, ok := done.Item.Content.(domain.AssistantMessage)
	if !ok {
		t.Fatalf("expected assistant item, got %#v", done.Item)
	}
	if assistant.Reasoning.Text == "" || assistant.Reasoning.Caveman != "me inspect files. me edit small." {
		t.Fatalf("expected original and caveman reasoning, got %#v", assistant.Reasoning)
	}
	if len(requests) != 2 || !strings.Contains(requests[1], "Caveman rewrite only") {
		t.Fatalf("expected caveman rewrite request, got %#v", requests)
	}
	if !hasStatusEvent(events, "Streaming caveman thinking") {
		t.Fatalf("expected caveman streaming status event, got %#v", events)
	}
	traces := recorder.HTTPTraces(debugsrv.HTTPTraceFilter{SessionID: session.ID})
	if len(traces) != 2 {
		t.Fatalf("expected attributed chat traces, got %#v", traces)
	}
	cavemanTrace := traces[1]
	if cavemanTrace.SessionID != session.ID || cavemanTrace.ChatID != done.Item.ChatID || !strings.Contains(cavemanTrace.RequestBody, "Caveman rewrite only") {
		t.Fatalf("expected caveman trace to be attributed to originating chat, got %#v", cavemanTrace)
	}

	next, err := engine.PreviewNextRequest(context.Background(), session, "continue", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var assistantContent string
	var assistantReasoning string
	for _, msg := range next.Messages {
		if msg.Role == provider.RoleAssistant {
			assistantContent += msg.Content
			assistantReasoning += msg.ReasoningContent
		}
	}
	if !strings.Contains(assistantReasoning, "me inspect files. me edit small.") ||
		strings.Contains(assistantReasoning, "inspect the files carefully") ||
		strings.Contains(assistantContent, "inspect the files carefully") {
		raw, _ := json.Marshal(next.Messages)
		t.Fatalf("expected next request to replay caveman reasoning only, content=%q reasoning=%q messages=%s", assistantContent, assistantReasoning, raw)
	}
}

func TestRunPromptStartsCavemanBeforeMainStreamCompletes(t *testing.T) {
	t.Parallel()

	cavemanStarted := make(chan struct{})
	releaseMain := make(chan struct{})
	var cavemanOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("expected flusher")
		}
		if strings.Contains(string(body), "Caveman rewrite only") {
			cavemanOnce.Do(func() { close(cavemanStarted) })
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"me inspect.\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			flusher.Flush()
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"I should inspect.\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n"))
		flusher.Flush()
		select {
		case <-cavemanStarted:
		case <-time.After(time.Second):
			t.Fatal("expected caveman request before main stream completed")
		}
		close(releaseMain)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second, Stream: true},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "Qwen/Qwen3.6-35B-A3B"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "Qwen/Qwen3.6-35B-A3B", ModelPreset: provider.ModelPresetAuto})
	cfg.Thinking.CavemanEnabled = true
	cfg.Thinking.CavemanMinTokens = 1
	cfg.Thinking.CavemanPrompt = "Caveman rewrite only:\n{{thinking}}"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "Qwen/Qwen3.6-35B-A3B", nil)
	if err != nil {
		t.Fatal(err)
	}
	events := runLivePromptDefault(t, engine, st, session, "go")
	select {
	case <-releaseMain:
	default:
		t.Fatal("expected main stream to wait for async caveman start before completing")
	}
	var done domain.Event
	for _, evt := range events {
		if evt.Kind == domain.EventKindMessageDone {
			done = evt
		}
	}
	assistant, ok := done.Item.Content.(domain.AssistantMessage)
	if !ok {
		t.Fatalf("expected assistant item, got %#v", done.Item)
	}
	if assistant.Text != "done" || assistant.Reasoning.Caveman != "me inspect." {
		t.Fatalf("expected streamed response with async caveman reasoning, got %#v", assistant)
	}
}

func TestRunPromptApprovalAskMarksToolAwaitingApproval(t *testing.T) {
	t.Skip("permission approval profiles were replaced by session access settings")
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		requests++
		switch requests {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"pwd\"}"}}]}}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.Permissions.Profiles["default"] = config.PermissionProfile{
		Rules: []config.PermissionRule{{Tool: domain.ToolKindBash, Pattern: "*", Action: accesssettings.PermissionModeAsk}},
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, "default"); err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "run pwd")
	var approval domain.Event
	for _, evt := range events {
		if evt.Kind == domain.EventKindApprovalAsk {
			approval = evt
			break
		}
	}
	if approval.Item.ID == "" {
		t.Fatal("expected persisted assistant item on approval ask")
	}
	assistant, ok := approval.Item.Content.(domain.AssistantMessage)
	if !ok || len(assistant.Tools) != 1 {
		t.Fatalf("expected assistant tool child, got %#v", approval.Item)
	}
	tool := assistant.Tools[0]
	if tool.Status != domain.ToolStatusAwaitingApproval {
		t.Fatalf("expected tool awaiting approval, got %s", tool.Status)
	}
	if tool.Approval != nil {
		t.Fatalf("expected no nested approval request, got %#v", tool.Approval)
	}
	if tool.ApprovalID == "" {
		t.Fatal("expected synthetic approval id on tool child")
	}
	if approval.Meta["tool_call_id"] != "call_1" {
		t.Fatalf("expected approval event tool_call_id call_1, got %q", approval.Meta["tool_call_id"])
	}
}

func TestRunPromptStreamsToolCallArgumentsAcrossChunks(t *testing.T) {
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		requests++
		switch requests {
		case 1:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"id\":\"call_read\",\"type\":\"function\",\"index\":0,\"function\":{\"name\":\"file_read\",\"arguments\":\"\"}}]}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\"}}]}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"path\\\":\\\"note.txt\\\"\"}}]}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		case 2:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored title"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
			Stream:  true,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "note.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionProjectRoot(context.Background(), st, session.ID, workdir); err != nil {
		t.Fatal(err)
	}
	session.ProjectRoot = workdir

	events := runLivePromptDefault(t, engine, st, session, "read the note")
	var sawError bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindError {
			sawError = true
		}
	}
	if sawError {
		t.Fatal("did not expect streamed tool call arguments to fail")
	}

	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawReadOutput bool
	for _, msg := range messages {
		for _, part := range parts[msg.ID] {
			if part.Kind == domain.PartKindToolOutput && strings.Contains(part.Body, "hello") {
				sawReadOutput = true
			}
			if part.Kind == domain.PartKindToolOutput && strings.Contains(part.Body, "path is empty") {
				t.Fatalf("unexpected empty-path tool output: %#v", part)
			}
		}
	}
	if !sawReadOutput {
		t.Fatalf("expected read tool output to be persisted, got %#v", parts)
	}
}

func TestRunPromptPersistsAssistantErrorOnBackendFailure(t *testing.T) {
	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: "http://127.0.0.1:1/v1",
			Timeout: 50 * time.Millisecond,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	engine.retryPause = func(context.Context, time.Duration, func(time.Duration)) error { return nil }
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "hello")

	var sawError bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindError {
			sawError = true
		}
	}
	if !sawError {
		t.Fatal("expected backend failure event")
	}

	chat := defaultChatForSession(t, st, session.ID)
	for _, notice := range timelineNoticesForChat(t, st, chat.ID) {
		if notice.Kind == "model_error" && strings.Contains(notice.Text, "Error:") {
			return
		}
	}
	t.Fatal("expected persisted assistant error notice")
}

func TestHandleModelToolCallAsksForOutsideProjectRead(t *testing.T) {
	t.Skip("permission approval profiles were replaced by session access settings")
	cfg := testConfig(t)
	workdir := t.TempDir()
	cfg.Permissions.Profiles[permissionprofile.ProfileReadAsk] = config.PermissionProfile{
		Root:      string(permissionprofile.ModeReadOnly),
		Workspace: string(permissionprofile.ModeReadWrite),
		Rules: []config.PermissionRule{{
			Tool:    domain.ToolKindFileRead,
			Pattern: "*",
			Action:  accesssettings.PermissionModeAsk,
		}},
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.PermissionProfile = permissionprofile.ProfileReadAsk
	session.ProjectRoot = workdir
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileReadAsk); err != nil {
		t.Fatal(err)
	}
	if err := setSessionProjectRoot(context.Background(), st, session.ID, workdir); err != nil {
		t.Fatal(err)
	}

	outsideDir := t.TempDir()
	outsidePath := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsidePath, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	chat := defaultChatForSession(t, st, session.ID)
	req := tools.Request{
		Tool:       domain.ToolKindFileRead,
		ToolCallID: "call_1",
		Args:       map[string]string{"path": outsidePath},
	}
	appendAssistantToolTimelineItem(t, st, chat.ID, req, "")
	evt, err := engine.handleModelToolCall(context.Background(), session, chat, req)
	if err != nil {
		t.Fatal(err)
	}
	if evt.Kind != domain.EventKindApprovalAsk {
		t.Fatalf("expected approval ask, got %#v", evt)
	}
	if !strings.Contains(evt.Text, "requires approval") {
		t.Fatalf("expected approval text, got %q", evt.Text)
	}
}

func TestHandleModelToolCallAllowsProjectReadInReadAskMode(t *testing.T) {
	cfg := testConfig(t)
	workdir := t.TempDir()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.PermissionProfile = permissionprofile.ProfileReadAsk
	session.ProjectRoot = workdir
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileReadAsk); err != nil {
		t.Fatal(err)
	}
	if err := setSessionProjectRoot(context.Background(), st, session.ID, workdir); err != nil {
		t.Fatal(err)
	}

	targetPath := filepath.Join(workdir, "inside.txt")
	if err := os.WriteFile(targetPath, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	chat := defaultChatForSession(t, st, session.ID)
	evt, err := engine.handleModelToolCall(context.Background(), session, chat, tools.Request{
		Tool: domain.ToolKindFileRead,
		Args: map[string]string{"path": "inside.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Kind != domain.EventKindToolResult {
		t.Fatalf("expected tool result, got %#v", evt)
	}
	if strings.Contains(strings.ToLower(evt.Text), "requires approval") {
		t.Fatalf("expected read to avoid approval in read-ask mode, got %q", evt.Text)
	}
}

func TestHandleModelToolCallAllowsProjectCodeSearchInReadAskMode(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "main.go"), []byte("package main\nfunc Target() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.PermissionProfile = permissionprofile.ProfileReadAsk
	session.ProjectRoot = workdir
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileReadAsk); err != nil {
		t.Fatal(err)
	}
	if err := setSessionProjectRoot(context.Background(), st, session.ID, workdir); err != nil {
		t.Fatal(err)
	}

	chat := defaultChatForSession(t, st, session.ID)
	evt, err := engine.handleModelToolCall(context.Background(), session, chat, tools.Request{
		Tool: domain.ToolKindCodeSearch,
		Args: map[string]string{"query": "Target"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Kind != domain.EventKindToolResult {
		t.Fatalf("expected tool result, got %#v", evt)
	}
	if strings.Contains(strings.ToLower(evt.Text), "requires approval") {
		t.Fatalf("expected code search to avoid approval in read-ask mode, got %q", evt.Text)
	}
}

func TestApproveContinuesAfterOutsideWorkspaceRead(t *testing.T) {
	t.Skip("permission approval profiles were replaced by session access settings")
	t.Parallel()

	outsideDir := t.TempDir()
	outsidePath := filepath.Join(outsideDir, "rules.md")
	if err := os.WriteFile(outsidePath, []byte("# Rules\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		requests = append(requests, string(body))
		args, err := json.Marshal(map[string]string{"path": outsidePath})
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		switch len(requests) {
		case 1:
			_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"file_read","arguments":%q}}]}}],"usage":{"total_tokens":1}}`, string(args))
		case 2:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.Permissions.Profiles[permissionprofile.ProfileReadAsk] = config.PermissionProfile{
		Root:      string(permissionprofile.ModeReadOnly),
		Workspace: string(permissionprofile.ModeReadWrite),
		Rules: []config.PermissionRule{{
			Tool:    domain.ToolKindFileRead,
			Pattern: "*",
			Action:  accesssettings.PermissionModeAsk,
		}},
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	workdir := t.TempDir()
	if err := os.Mkdir(filepath.Join(workdir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.PermissionProfile = permissionprofile.ProfileReadAsk
	session.ProjectRoot = workdir
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileReadAsk); err != nil {
		t.Fatal(err)
	}

	chatRecord := defaultChatForSession(t, st, session.ID)
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	updates, unsub := rt.Subscribe()
	defer unsub()
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "continue"})
	events := collectLiveUpdates(t, rt, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindApprovalAsk
	})
	var approvalID id.ID
	for _, evt := range events {
		if evt.Kind == domain.EventKindApprovalAsk {
			id, convErr := parseApprovalID(evt.Meta["approval_id"])
			if convErr != nil {
				t.Fatal(convErr)
			}
			approvalID = id
		}
	}
	if approvalID == "" {
		t.Fatal("expected approval request")
	}

	approvedEvents := approveOnlyPendingTool(t, rt, updates, st, chatRecord.ID)
	var sawToolResult bool
	var sawFinalAnswer bool
	for _, evt := range approvedEvents {
		if evt.Kind == domain.EventKindToolResult && strings.Contains(evt.Text, "hello") {
			sawToolResult = true
		}
		if evt.Kind == domain.EventKindMessageDelta && evt.Text == "done" {
			sawFinalAnswer = true
		}
	}
	if !sawToolResult {
		t.Fatal("expected approved outside-workspace read to emit tool result")
	}
	if !sawFinalAnswer {
		t.Fatal("expected final assistant answer after approved outside-workspace read")
	}
}

func TestApproveAutoCompactContinuesFromCompactedHistory(t *testing.T) {
	t.Skip("permission approval profiles were replaced by session access settings")
	t.Parallel()

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		request := string(body)
		requests = append(requests, request)
		switch {
		case strings.Contains(request, "Summarize this coding session so another agent can continue it with minimal loss."):
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"## Goal\ncontinue the build fix\n\n## Next Step\nuse the latest tool result and keep going"}}],"usage":{"total_tokens":1}}`))
		case len(requests) == 1:
			args, err := json.Marshal(map[string]string{"command": "head -c 60000 /dev/zero | tr '\\0' x"})
			if err != nil {
				t.Fatalf("marshal args: %v", err)
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":` + strconv.Quote(string(args)) + `}}]}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Compaction.AutoAtPercent = 20
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 50000})
	cfg.Permissions.Profiles["default"] = config.PermissionProfile{
		Root:      string(permissionprofile.ModeReadOnly),
		Workspace: string(permissionprofile.ModeReadWrite),
		Rules: []config.PermissionRule{{
			Tool:    domain.ToolKindBash,
			Pattern: "*",
			Action:  accesssettings.PermissionModeAsk,
		}},
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, "default"); err != nil {
		t.Fatal(err)
	}

	chatRecord := defaultChatForSession(t, st, session.ID)
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	updates, unsub := rt.Subscribe()
	defer unsub()
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "build it"})
	events := collectLiveUpdates(t, rt, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindApprovalAsk
	})
	var approvalID id.ID
	for _, evt := range events {
		if evt.Kind == domain.EventKindApprovalAsk {
			approvalID, err = parseApprovalID(evt.Meta["approval_id"])
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if approvalID == "" {
		t.Fatal("expected approval request")
	}

	approvedEvents := approveOnlyPendingTool(t, rt, updates, st, chatRecord.ID)
	var sawFinalAnswer bool
	for _, evt := range approvedEvents {
		if evt.Kind == domain.EventKindMessageDelta && evt.Text == "done" {
			sawFinalAnswer = true
		}
	}
	if !sawFinalAnswer {
		t.Fatal("expected final assistant answer after auto compact continuation")
	}
	if len(requests) < 3 {
		t.Fatalf("expected prompt, compact, and continuation requests, got %d", len(requests))
	}
	var sawCompactionRequest bool
	for _, req := range requests {
		if strings.Contains(req, "Summarize this coding session so another agent can continue it with minimal loss.") {
			sawCompactionRequest = true
			break
		}
	}
	if !sawCompactionRequest {
		t.Fatalf("expected at least one compaction request, got %#v", requests)
	}
}

func TestConversationMessagesRenderSteerAsSteeringUpdate(t *testing.T) {
	engine := New(testConfig(t), nil, nil)
	session := domain.Session{ID: "session-1", ProjectRoot: "/tmp/project"}
	chat := domain.Chat{ID: "chat-1"}
	item := domain.TimelineItem{
		ID:     "item-1",
		ChatID: chat.ID,
		Content: domain.UserMessage{
			Text:     "we have pdftotext",
			Source:   domain.UserMessageSourceUser,
			Delivery: domain.QueuedInputDeliveryTurnBoundary,
		},
	}

	messages, err := engine.ConversationMessagesForTimelineItem(session, chat, item, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("messages len = %d, want 1", len(messages))
	}
	text := messages[0].Content
	for _, want := range []string{
		"User steering update:",
		"<user_input>\nwe have pdftotext\n</user_input>",
		"Apply this update to the active turn before choosing the next action.",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("steer message missing %q in %q", want, text)
		}
	}
}

func TestRunPromptAutoCompactsKnownOverLimitAfterPauseNotice(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		request := string(body)
		requests = append(requests, request)
		if strings.Contains(request, "Summarize this coding session so another agent can continue it with minimal loss.") {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"compact summary"}}],"usage":{"total_tokens":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Compaction.AutoAtPercent = 80
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 1000})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	chat.LastKnownContextTokens = 850
	chat.ContextTokensKnown = true
	if err := testUpdateChat(context.Background(), st, chat); err != nil {
		t.Fatal(err)
	}
	appendUserTimelineItem(t, st, chat.ID, "previous work")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "stopped before next action"})
	appendNoticeTimelineItem(t, st, chat.ID, domain.Notice{Level: "warning", Text: "Paused continuation", Kind: "model_pause", Reason: "repeated_tool"})

	events := runLivePrompt(t, engine, session, chat, "continue")
	var sawCompactionStatus bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindStatus && strings.HasPrefix(evt.Text, "Auto-compacting at ") {
			sawCompactionStatus = true
		}
	}
	if !sawCompactionStatus {
		t.Fatal("expected auto-compaction from known context usage over threshold")
	}
	if len(requests) != 2 {
		t.Fatalf("expected compaction request and final model request, got %d", len(requests))
	}
	if !strings.Contains(requests[0], "Summarize this coding session so another agent can continue it with minimal loss.") {
		t.Fatalf("expected first request to compact, got %s", requests[0])
	}
	// 850 of 1000 tokens used leaves no room to append the summary request to
	// the chat's own request, so the separate compaction request is used.
	if strings.Contains(requests[0], sharedCompactionPreamble) {
		t.Fatalf("expected the separate compaction request when the window has no room, got %s", requests[0])
	}
	if !strings.Contains(requests[1], "compact summary") {
		t.Fatalf("expected second request to use compacted summary, got %s", requests[1])
	}
	if !strings.Contains(requests[1], "continue") {
		t.Fatalf("expected second request to include the queued user message, got %s", requests[1])
	}
	if strings.Contains(requests[1], "Continue from the compacted session summary") {
		t.Fatalf("expected compacted history to continue without a synthetic user instruction, got %s", requests[1])
	}
	if strings.Contains(requests[1], "previous work") || strings.Contains(requests[1], "stopped before next action") {
		t.Fatalf("expected second request to omit pre-compaction raw history, got %s", requests[1])
	}
	timeline, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range timeline {
		if user, ok := item.Content.(domain.UserMessage); ok && user.Source == domain.UserMessageSourceTurnInstruction {
			t.Fatalf("expected compaction not to persist a turn instruction, got %#v", user)
		}
	}
}

func TestManualCompactNextPromptUsesCompactedLiveTimeline(t *testing.T) {
	requests := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		request := string(body)
		requests <- request
		if strings.Contains(request, "Summarize this coding session so another agent can continue it with minimal loss.") {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"manual compact summary"}}],"usage":{"total_tokens":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 1000})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "raw old work that must be summarized away")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "raw old answer that must be summarized away"})

	rt, err := chatpkg.Load(context.Background(), session, chat, engine.ChatDeps(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	updates, unsub := rt.Subscribe()
	defer unsub()

	if err := rt.Compact(""); err != nil {
		t.Fatal(err)
	}
	compactRequest := receiveRequest(t, requests)
	if !strings.Contains(compactRequest, "raw old work that must be summarized away") {
		t.Fatalf("expected compaction request to include raw history, got %s", compactRequest)
	}

	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "next user prompt"})
	nextRequest := receiveRequest(t, requests)
	if !strings.Contains(nextRequest, "manual compact summary") {
		t.Fatalf("expected next request to include compacted summary, got %s", nextRequest)
	}
	if !strings.Contains(nextRequest, "next user prompt") {
		t.Fatalf("expected next request to include new user prompt, got %s", nextRequest)
	}
	if strings.Contains(nextRequest, "raw old work that must be summarized away") || strings.Contains(nextRequest, "raw old answer that must be summarized away") {
		t.Fatalf("expected next request to omit pre-compaction raw history, got %s", nextRequest)
	}
	waitForLiveEvent(t, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindMessageDone || evt.Kind == domain.EventKindError
	})
}

func TestLivePromptTurnBuildsRequestFromChatRuntimeTimeline(t *testing.T) {
	requests := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		requests <- string(body)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chatRecord := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chatRecord.ID, "loaded live transcript")

	runtime, err := chatpkg.Load(context.Background(), session, chatRecord, engine.ChatDeps(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	updates, unsubscribe := runtime.Subscribe()
	defer unsubscribe()

	appendUserTimelineItem(t, st, chatRecord.ID, "storage side channel")
	runtime.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "new live prompt"})

	var body string
	select {
	case body = <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for provider request")
	}
	if !strings.Contains(body, "loaded live transcript") {
		t.Fatalf("expected request to include loaded live timeline, got %s", body)
	}
	if !strings.Contains(body, "new live prompt") {
		t.Fatalf("expected request to include live prompt, got %s", body)
	}
	if strings.Contains(body, "storage side channel") {
		t.Fatalf("request used storage side-channel timeline: %s", body)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case update := <-updates:
			if update.Event != nil && update.Event.Kind == domain.EventKindMessageDone {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for prompt completion: %#v", runtime.Snapshot())
		}
	}
}

func TestRuntimeKeepsUserPromptVisibleWhenProviderSetupFails(t *testing.T) {
	t.Parallel()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{}
	cfg.Defaults.ProviderID = "missing"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "missing", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chatRecord := defaultChatForSession(t, st, session.ID)
	runtime, err := chatpkg.Load(context.Background(), session, chatRecord, engine.ChatDeps(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	updates, unsubscribe := runtime.Subscribe()
	defer unsubscribe()

	runtime.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "still show this"})

	deadline := time.After(2 * time.Second)
	for {
		select {
		case update := <-updates:
			if update.Event == nil || update.Event.Kind != domain.EventKindError {
				continue
			}
			timeline := runtime.Snapshot().Timeline
			for _, item := range timeline {
				if user, ok := item.Content.(domain.UserMessage); ok && user.Text == "still show this" {
					return
				}
			}
			t.Fatalf("expected failed prompt to remain in timeline, got %#v", timeline)
		case <-deadline:
			t.Fatalf("timed out waiting for provider setup error: %#v", runtime.Snapshot())
		}
	}
}

func TestApproveContinuesAfterApprovedToolFailure(t *testing.T) {
	t.Skip("permission approval profiles were replaced by session access settings")
	t.Parallel()

	missingPath := filepath.Join(t.TempDir(), "missing.md")

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		requests = append(requests, string(body))
		args, err := json.Marshal(map[string]string{"path": missingPath})
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		switch len(requests) {
		case 1:
			_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"file_read","arguments":%q}}]}}],"usage":{"total_tokens":1}}`, string(args))
		case 2:
			if !strings.Contains(requests[1], "no such file or directory") {
				t.Fatalf("expected second request to include tool failure, got %s", requests[1])
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"handled failure"}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.Permissions.Profiles[permissionprofile.ProfileReadAsk] = config.PermissionProfile{
		Root:      string(permissionprofile.ModeReadOnly),
		Workspace: string(permissionprofile.ModeReadWrite),
		Rules: []config.PermissionRule{{
			Tool:    domain.ToolKindFileRead,
			Pattern: "*",
			Action:  accesssettings.PermissionModeAsk,
		}},
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	workdir := t.TempDir()
	if err := os.Mkdir(filepath.Join(workdir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.PermissionProfile = permissionprofile.ProfileReadAsk
	session.ProjectRoot = workdir
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileReadAsk); err != nil {
		t.Fatal(err)
	}

	chatRecord := defaultChatForSession(t, st, session.ID)
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	updates, unsub := rt.Subscribe()
	defer unsub()
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "continue"})
	events := collectLiveUpdates(t, rt, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindApprovalAsk
	})
	var approvalID id.ID
	for _, evt := range events {
		if evt.Kind == domain.EventKindApprovalAsk {
			id, convErr := parseApprovalID(evt.Meta["approval_id"])
			if convErr != nil {
				t.Fatal(convErr)
			}
			approvalID = id
		}
	}
	if approvalID == "" {
		t.Fatal("expected approval request")
	}

	approvedEvents := approveOnlyPendingTool(t, rt, updates, st, chatRecord.ID)
	var sawToolFailure bool
	var sawFinalAnswer bool
	for _, evt := range approvedEvents {
		if evt.Kind == domain.EventKindToolResult && strings.Contains(evt.Text, "no such file or directory") {
			sawToolFailure = true
		}
		if evt.Kind == domain.EventKindMessageDelta && evt.Text == "handled failure" {
			sawFinalAnswer = true
		}
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected failure to be shipped as tool result, got %#v", evt)
		}
	}
	if !sawToolFailure {
		t.Fatal("expected approved tool failure to emit tool result")
	}
	if !sawFinalAnswer {
		t.Fatal("expected final assistant answer after approved tool failure")
	}
}

func TestRunPromptIgnoresUnknownContextUsageAfterCompaction(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		requests = append(requests, string(body))
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Compaction.AutoAtPercent = 80
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 50000})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	chat.LastKnownContextTokens = 850
	chat.ContextTokensKnown = false
	if err := testUpdateChat(context.Background(), st, chat); err != nil {
		t.Fatal(err)
	}
	appendCompactionTimelineItem(t, st, chat.ID, "compact summary", "")
	appendUserTimelineItem(t, st, chat.ID, "small tail")

	events := runLivePrompt(t, engine, session, chat, "continue")
	for _, evt := range events {
		if evt.Kind == domain.EventKindStatus && strings.HasPrefix(evt.Text, "Auto-compacting at ") {
			t.Fatalf("did not expect auto-compaction from unknown context usage, got %#v", evt)
		}
	}
	if len(requests) != 1 {
		t.Fatalf("expected only the model request, got %d", len(requests))
	}
	if strings.Contains(requests[0], "Summarize this coding session so another agent can continue it with minimal loss.") {
		t.Fatalf("did not expect compaction request, got %s", requests[0])
	}
}

func TestCompactSessionDoesNotPersistUsageOrEmitUsageEvent(t *testing.T) {
	t.Parallel()

	var requests int
	var sentMaxTokens bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		requests++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode compaction request: %v", err)
			return
		}
		_, sentMaxTokens = body["max_tokens"]
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"short compact summary"}}],"usage":{"prompt_tokens":1200,"completion_tokens":300}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 32768})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "hello")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "world"})

	client, err := provider.New("test", cfg.Providers["test"], nil)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan domain.Event, 4)
	if err := compactTestChat(t, engine, session, chat, client, "manual", "", events); err != nil {
		t.Fatal(err)
	}
	close(events)

	var sawStatus bool
	var sawRefreshStart bool
	var sawRefreshDone bool
	for evt := range events {
		if evt.Kind == domain.EventKindStatus && evt.Text == "Session compacted" {
			sawStatus = true
		}
		if evt.Kind == domain.EventKindStatus && evt.Meta["compaction"] == "started" && evt.Meta["refresh"] == "details" {
			sawRefreshStart = true
		}
		if evt.Kind == domain.EventKindStatus && evt.Meta["compaction"] == "completed" && evt.Meta["refresh"] == "details" {
			sawRefreshDone = true
		}
		if evt.Kind == domain.EventKindUsage {
			t.Fatalf("did not expect compaction to emit usage event, got %#v", evt)
		}
	}
	if !sawStatus {
		t.Fatal("expected compact session status event")
	}
	if !sawRefreshStart || !sawRefreshDone {
		t.Fatalf("expected compaction lifecycle refresh events, got start=%v done=%v", sawRefreshStart, sawRefreshDone)
	}

	timeline, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawCompaction bool
	for _, item := range timeline {
		switch content := item.Content.(type) {
		case domain.Notice:
			if content.Kind == "usage" {
				t.Fatalf("did not expect compact session to persist usage notice, got %#v", content)
			}
		case domain.Compaction:
			if content.Status == "completed" {
				if strings.TrimSpace(content.Summary) == "" {
					t.Fatalf("expected completed compaction summary, got %#v", content)
				}
				if content.BeforeContextTokens <= 0 || content.AfterContextTokens <= 0 {
					t.Fatalf("expected compaction context sizes, got %#v", content)
				}
				sawCompaction = true
			}
		}
	}
	if !sawCompaction {
		t.Fatal("expected persisted compaction part")
	}
	if requests != 1 {
		t.Fatalf("expected one compaction request, got %d", requests)
	}
	if sentMaxTokens {
		t.Fatal("compaction request must not cap total generation tokens")
	}
}

func TestCheckCompactionSummaryRejectsUnsafeResults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		summary string
		before  int
		after   int
		want    string
	}{
		{name: "empty", summary: "", before: 100_000, after: 10_000, want: "empty"},
		{name: "byte limit", summary: strings.Repeat("x", compactionMaxBytes+1), before: 100_000, after: 10_000, want: "exceeded"},
		{name: "no reduction", summary: "summary", before: 100_000, after: 100_000, want: "did not reduce"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := checkCompactionSummary(test.summary, test.before, test.after)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want containing %q", err, test.want)
			}
		})
	}
}

// TestCompactionSummarizesHistoryLargerThanTheModelInParts covers history
// that does not fit the compaction model: once found by the server's
// rejection, once from the configured context window. Each part must fit,
// carry the previous part's summary, and start on a whole message.
func TestCompactionSummarizesHistoryLargerThanTheModelInParts(t *testing.T) {
	t.Parallel()

	// The server's context is 20,000 tokens, and it counts 8 bytes per token
	// where Koder first guesses 4.
	const serverLimitBytes = 160_000
	for _, test := range []struct {
		name          string
		contextWindow int
		wantRejected  bool
	}{
		{name: "server rejects the whole history", contextWindow: 200_000, wantRejected: true},
		{name: "configured window splits up front", contextWindow: 20_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var accepted []string
			var acceptedMessages [][]provider.Message
			rejected := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request body: %v", err)
					return
				}
				if len(body) > serverLimitBytes {
					rejected++
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprintf(w, `{"error":{"code":"context_length_exceeded","message":"prompt of %d tokens exceeds the context of %d tokens"}}`, len(body)/8, serverLimitBytes/8)
					return
				}
				var decoded struct {
					Messages []provider.Message `json:"messages"`
				}
				if err := json.Unmarshal(body, &decoded); err != nil {
					t.Errorf("decode request: %v", err)
				}
				accepted = append(accepted, string(body))
				acceptedMessages = append(acceptedMessages, decoded.Messages)
				_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":"part summary %d"}}],"usage":{"prompt_tokens":%d}}`, len(accepted), len(body)/8)
			}))
			defer server.Close()

			cfg := testConfig(t)
			cfg.Providers = map[string]config.Provider{"test": {BaseURL: server.URL + "/v1", Timeout: time.Second}}
			cfg.Defaults.ProviderID = "test"
			cfg.Defaults.ModelID = "test-model"
			cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: test.contextWindow})
			st, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			engine := New(cfg, st, nil)
			session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
			if err != nil {
				t.Fatal(err)
			}
			chat := defaultChatForSession(t, st, session.ID)
			appendUserTimelineItem(t, st, chat.ID, "early-history-marker "+strings.Repeat("a", 400))
			for idx := range 160 {
				msg := domain.AssistantMessage{Text: fmt.Sprintf("middle history %03d %s", idx, strings.Repeat("b", 3000))}
				if idx%10 == 0 {
					msg.Tools = []domain.ToolCall{completedFileReadToolCall(fmt.Sprintf("call_%03d", idx), "middle tool output")}
				}
				appendAssistantTimelineItem(t, st, chat.ID, msg)
			}
			appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Tools: []domain.ToolCall{completedFileReadToolCall("call_tail", "tail tool output")}})
			appendUserTimelineItem(t, st, chat.ID, "late-tail-marker")

			client, err := provider.New("test", cfg.Providers["test"], nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := compactTestChat(t, engine, session, chat, client, "manual", "", nil); err != nil {
				t.Fatal(err)
			}

			if (rejected > 0) != test.wantRejected {
				t.Fatalf("rejected requests = %d, want rejections: %v", rejected, test.wantRejected)
			}
			if len(accepted) < 2 {
				t.Fatalf("history was not summarized in parts: %d accepted requests", len(accepted))
			}
			for idx, body := range accepted {
				messages := acceptedMessages[idx]
				for i, msg := range messages {
					if msg.Role == provider.RoleTool && (i == 0 || (messages[i-1].Role != provider.RoleAssistant && messages[i-1].Role != provider.RoleTool)) {
						t.Fatalf("request %d has a tool result without its call at message %d", idx+1, i)
					}
				}
				if idx == 0 {
					if !strings.Contains(body, "early-history-marker") {
						t.Fatal("first part does not start at the beginning of the history")
					}
					continue
				}
				if strings.Contains(body, "early-history-marker") {
					t.Fatalf("part %d repeats history an earlier part summarized", idx+1)
				}
				if !strings.Contains(body, fmt.Sprintf("part summary %d", idx)) {
					t.Fatalf("part %d does not carry the summary of part %d", idx+1, idx)
				}
			}
			// The last two tool calls, in "middle history 150" and the tail,
			// are kept after the summary rather than summarized.
			for idx := range 150 {
				marker := fmt.Sprintf("middle history %03d", idx)
				if !slices.ContainsFunc(accepted, func(body string) bool { return strings.Contains(body, marker) }) {
					t.Fatalf("no part summarized %q", marker)
				}
			}
			if last := accepted[len(accepted)-1]; strings.Contains(last, compactionPartNote) {
				t.Fatal("the last part was told more history follows")
			}
			if !strings.Contains(accepted[0], compactionPartNote) {
				t.Fatal("the first part was not told more history follows")
			}

			timeline, err := testTimelineForChat(context.Background(), st, chat.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("part summary %d", len(accepted))
			if !slices.ContainsFunc(timeline, func(item domain.TimelineItem) bool {
				compacted, ok := item.Content.(domain.Compaction)
				return ok && compacted.Status == "completed" && compacted.Summary == want
			}) {
				t.Fatalf("no completed compaction with the last part's summary %q", want)
			}
		})
	}
}

func TestCompactionBudgetLearnsFromTheServer(t *testing.T) {
	t.Parallel()

	req := provider.ChatRequest{Messages: []provider.Message{{Role: provider.RoleUser, Content: strings.Repeat("x", 8000)}}}
	bytes := compactionRequestBytes(req)

	guessed := newCompactionBudget(0)
	if !guessed.fits(req) || guessed.measured {
		t.Fatal("a budget without a context window must accept any request as a guess")
	}

	counted := newCompactionBudget(0)
	counted.learnOverflow(req, &provider.APIError{StatusCode: 400, Body: fmt.Sprintf(`{"error":{"code":"context_length_exceeded","message":"prompt of %d tokens exceeds the context of %d tokens"}}`, bytes/2, bytes/4)})
	if counted.fits(req) || !counted.measured || counted.bytesPerToken != 2 || counted.tokens != bytes/8 {
		t.Fatalf("budget after a counted overflow = %+v", counted)
	}

	uncounted := newCompactionBudget(0)
	uncounted.learnOverflow(req, &provider.APIError{StatusCode: 400, Body: `{"error":{"code":"context_length_exceeded"}}`})
	if uncounted.fits(req) || !uncounted.measured {
		t.Fatalf("a rejected request must no longer fit: %+v", uncounted)
	}

	usage := newCompactionBudget(100_000)
	usage.learnUsage(req, domain.Usage{PromptTokens: bytes / 3})
	if !usage.measured || usage.bytesPerToken < 2.9 || usage.bytesPerToken > 3.1 {
		t.Fatalf("budget after usage = %+v", usage)
	}
}

func TestEstimateCompactedTimelineIncludesSummary(t *testing.T) {
	t.Parallel()

	engine := New(testConfig(t), nil, nil)
	summary := strings.Repeat("durable summary detail ", 10_000)
	timeline := []domain.TimelineItem{
		{ID: "old", Seq: 1, Content: domain.UserMessage{Text: strings.Repeat("old history ", 20_000)}},
		{ID: "kept", Seq: 2, Content: domain.UserMessage{Text: "retained tail"}},
	}
	got := engine.estimateCompactedTimelineContextTokens(domain.Session{}, domain.Chat{}, timeline, domain.TimelineItem{ID: "compact", Seq: 3}, "kept", summary)
	if minimum := len(summary) / 4; got < minimum {
		t.Fatalf("estimated context = %d, want at least summary estimate %d", got, minimum)
	}
}

func TestCompactSessionAddsManualInstructionsToPrompt(t *testing.T) {
	t.Parallel()

	var requestBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		requestBody = string(body)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"short compact summary"}}]}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 32768})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "hello")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "world"})

	client, err := provider.New("test", cfg.Providers["test"], nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := compactTestChat(t, engine, session, chat, client, "manual", "focus on your list of directives", nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(requestBody, "Additional compaction instructions:") ||
		!strings.Contains(requestBody, "focus on your list of directives") {
		t.Fatalf("expected manual compaction instructions in request, got %s", requestBody)
	}
	// The summary is asked for at the end of the chat's own request, tools
	// and all, so the provider's cached prompt is reused.
	if !strings.Contains(requestBody, `"tools"`) || !strings.Contains(requestBody, sharedCompactionPreamble) {
		t.Fatalf("expected the chat's own request with Koder's compaction request appended, got %s", requestBody)
	}
}

func TestCompactSessionUsesSingleRequestWithPreservedToolTail(t *testing.T) {
	t.Parallel()

	var requestBodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		requestBodies = append(requestBodies, string(body))
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":"compact summary %d"}}]}`, len(requestBodies))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.Compaction.AutoAtPercent = 80
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 200000})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "early-history-marker "+strings.Repeat("a", 400))
	for idx := range 160 {
		appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: fmt.Sprintf("middle history %02d %s", idx, strings.Repeat("b", 700))})
	}
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Tools: []domain.ToolCall{completedFileReadToolCall("call_tail", "tail tool output")}})
	appendUserTimelineItem(t, st, chat.ID, "late-tail-marker "+strings.Repeat("z", 700))

	client, err := provider.New("test", cfg.Providers["test"], nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := compactTestChat(t, engine, session, chat, client, "manual", "", nil); err != nil {
		t.Fatal(err)
	}

	if len(requestBodies) != 1 {
		t.Fatalf("expected one compaction request, got %d", len(requestBodies))
	}
	if !strings.Contains(requestBodies[0], "early-history-marker") {
		t.Fatalf("expected compaction request to include older prefix, got %s", requestBodies[0])
	}
	// The request is the chat's own, so it includes the tail kept after the
	// summary; only the stored boundary decides what is kept.
	if !strings.Contains(requestBodies[0], "late-tail-marker") {
		t.Fatalf("expected the chat's whole request, retained tail included, got %s", requestBodies[0])
	}

	timeline, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	var firstKeptItemID string
	for _, item := range timeline {
		if compacted, ok := item.Content.(domain.Compaction); ok && compacted.Status == "completed" {
			firstKeptItemID = compacted.FirstKeptItemID
		}
	}
	if strings.TrimSpace(firstKeptItemID) == "" {
		t.Fatal("expected compaction to keep completed raw tool replay boundary")
	}
}

func TestBuildCompactionRequestUsesCompletedToolBoundary(t *testing.T) {
	cfg := testConfig(t)
	cfg.Compaction.AutoAtPercent = 80
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 12000})
	engine := New(cfg, nil, nil)
	session := domain.Session{ID: "session-1"}
	chat := domain.Chat{ID: "chat-1", SessionID: session.ID, ProviderID: "test", ModelID: "test-model", WorkflowRole: chatrole.Compaction}
	timeline := []domain.TimelineItem{
		{ID: "early", Seq: 1, Content: domain.UserMessage{Text: "early marker " + strings.Repeat("a", 1000)}},
	}
	for idx := range 80 {
		timeline = append(timeline, domain.TimelineItem{
			ID:      id.ID(fmt.Sprintf("middle-%02d", idx)),
			Seq:     int64(len(timeline) + 1),
			Content: domain.AssistantMessage{Text: fmt.Sprintf("middle %02d %s", idx, strings.Repeat("b", 500))},
		})
	}
	timeline = append(timeline,
		domain.TimelineItem{ID: "tail-tool", Seq: int64(len(timeline) + 1), Content: domain.AssistantMessage{Tools: []domain.ToolCall{completedFileReadToolCall("call_tail", "tail tool output")}}},
		domain.TimelineItem{ID: "tail-user", Seq: int64(len(timeline) + 2), Content: domain.UserMessage{Text: "tail marker"}},
	)

	req, firstKept, err := engine.buildCompactionRequestForTimeline(session, chat, timeline, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if firstKept != "tail-tool" {
		t.Fatalf("expected completed tool replay boundary after compaction, got %s", firstKept)
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "tail marker") {
		t.Fatalf("expected retained current tail to be left out of compaction source, got %s", string(body))
	}
}

func TestBuildConversationIgnoresInvalidCompactionBoundary(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	old := appendUserTimelineItem(t, st, chat.ID, "old item before valid compaction")
	valid, err := testAppendTimeline(context.Background(), st, chat.ID, domain.Compaction{
		Summary:         "valid compact summary",
		Status:          "completed",
		FirstKeptItemID: old.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	appendUserTimelineItem(t, st, chat.ID, "real tail that must survive")
	if _, err := testAppendTimeline(context.Background(), st, chat.ID, domain.Compaction{
		Status:          "failed",
		Trigger:         "manual",
		FirstKeptItemID: valid.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := testAppendTimeline(context.Background(), st, chat.ID, domain.Compaction{
		Summary:         "invalid compact summary",
		Status:          "completed",
		FirstKeptItemID: old.ID,
	}); err != nil {
		t.Fatal(err)
	}

	messages, err := engine.buildConversation(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	joined := providerMessagesText(messages)
	if strings.Contains(joined, "invalid compact summary") {
		t.Fatalf("invalid compaction boundary should be ignored, got %s", joined)
	}
	if !strings.Contains(joined, "real tail that must survive") {
		t.Fatalf("expected tail after failed compaction marker to survive, got %s", joined)
	}
}

func TestCompactionRequestStartsAfterLatestValidCompaction(t *testing.T) {
	cfg := testConfig(t)
	cfg.Compaction.AutoAtPercent = 80
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 5000})
	engine := New(cfg, nil, nil)
	session := domain.Session{ID: "session-1"}
	chat := domain.Chat{ID: "chat-1", SessionID: session.ID, ProviderID: "test", ModelID: "test-model", WorkflowRole: chatrole.Compaction}
	timeline := []domain.TimelineItem{
		{ID: "old-1", Seq: 1, Content: domain.UserMessage{Text: "old prefix " + strings.Repeat("a", 300)}},
		{ID: "old-2", Seq: 2, Content: domain.UserMessage{Text: "old kept"}},
		{ID: "compact-1", Seq: 3, Content: domain.Compaction{Summary: "old summary", Status: "completed", FirstKeptItemID: "old-2"}},
	}
	for idx := range 40 {
		timeline = append(timeline, domain.TimelineItem{
			ID:      id.ID(fmt.Sprintf("new-%02d", idx)),
			Seq:     int64(len(timeline) + 1),
			Content: domain.UserMessage{Text: fmt.Sprintf("new segment %02d %s", idx, strings.Repeat("b", 700))},
		})
	}
	timeline = append(timeline,
		domain.TimelineItem{ID: "tail-tool", Seq: int64(len(timeline) + 1), Content: domain.AssistantMessage{Tools: []domain.ToolCall{completedFileReadToolCall("call_tail", "tail tool output")}}},
		domain.TimelineItem{ID: "tail-user", Seq: int64(len(timeline) + 2), Content: domain.UserMessage{Text: "tail should remain"}},
	)

	req, firstKept, err := engine.buildCompactionRequestForTimeline(session, chat, timeline, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) == 0 {
		t.Fatal("expected compaction request messages")
	}
	if firstKept != "tail-tool" {
		t.Fatalf("expected completed tool replay boundary after compaction, got %s", firstKept)
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	bodyText := string(body)
	if !strings.Contains(bodyText, "old summary") {
		t.Fatalf("expected compaction request to include previous summary, got %s", bodyText)
	}
	if strings.Contains(bodyText, "old prefix") {
		t.Fatalf("did not expect next chunk request to replay already summarized prefix, got %s", bodyText)
	}
	if strings.Contains(bodyText, "tail should remain") {
		t.Fatalf("expected retained current tail to be left out of compaction request, got %s", bodyText)
	}
}

func TestRepeatedCompactionBoundaryIsValidForConversationReplay(t *testing.T) {
	cfg := testConfig(t)
	cfg.Compaction.AutoAtPercent = 80
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 8000})
	engine := New(cfg, nil, nil)
	session := domain.Session{ID: "session-1"}
	chat := domain.Chat{ID: "chat-1", SessionID: session.ID, ProviderID: "test", ModelID: "test-model", WorkflowRole: chatrole.Compaction}
	timeline := []domain.TimelineItem{
		{ID: "old-1", Seq: 1, Content: domain.UserMessage{Text: "old prefix " + strings.Repeat("a", 300)}},
		{ID: "old-2", Seq: 2, Content: domain.UserMessage{Text: "old kept"}},
		{ID: "compact-1", Seq: 3, Content: domain.Compaction{Summary: "old summary", Status: "completed", FirstKeptItemID: "old-2"}},
		{ID: "after-compact-user", Seq: 4, Content: domain.UserMessage{Text: "current segment start"}},
	}
	for idx := range 25 {
		timeline = append(timeline, domain.TimelineItem{
			ID:      id.ID(fmt.Sprintf("current-%02d", idx)),
			Seq:     int64(len(timeline) + 1),
			Content: domain.UserMessage{Text: fmt.Sprintf("current segment %02d %s", idx, strings.Repeat("b", 400))},
		})
	}
	timeline = append(timeline,
		domain.TimelineItem{ID: "tail-tool", Seq: int64(len(timeline) + 1), Content: domain.AssistantMessage{Tools: []domain.ToolCall{completedFileReadToolCall("call_tail", "tail tool output")}}},
		domain.TimelineItem{ID: "tail-user", Seq: int64(len(timeline) + 2), Content: domain.UserMessage{Text: "tail should remain raw"}},
	)

	_, firstKept, err := engine.buildCompactionRequestForTimeline(session, chat, timeline, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if firstKept != "tail-tool" {
		t.Fatalf("expected repeated compaction to keep completed tool boundary, got %s", firstKept)
	}
	timeline = append(timeline, domain.TimelineItem{
		ID:  "compact-2",
		Seq: int64(len(timeline) + 1),
		Content: domain.Compaction{
			Summary:         "new summary",
			Status:          "completed",
			FirstKeptItemID: firstKept,
		},
	})
	messages, err := engine.BuildPromptEnvelopeForTimeline(session, chat, timeline, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	joined := providerMessagesText(provider.SerializePromptEnvelope(messages))
	if !strings.Contains(joined, "new summary") {
		t.Fatalf("expected latest compaction summary in replay, got %s", joined)
	}
	if strings.Contains(joined, "old prefix") || strings.Contains(joined, "current segment start") {
		t.Fatalf("expected repeated compaction to replace prior history, got %s", joined)
	}
	if !strings.Contains(joined, "tail should remain raw") {
		t.Fatalf("expected latest compaction summary to preserve completed raw tail, got %s", joined)
	}
}

func TestRepeatedCompactionWithoutCurrentToolTailKeepsCurrentSegmentBoundary(t *testing.T) {
	cfg := testConfig(t)
	cfg.Compaction.AutoAtPercent = 80
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 8000})
	engine := New(cfg, nil, nil)
	session := domain.Session{ID: "session-1"}
	chat := domain.Chat{ID: "chat-1", SessionID: session.ID, ProviderID: "test", ModelID: "test-model", WorkflowRole: chatrole.Compaction}
	timeline := []domain.TimelineItem{
		{ID: "old-1", Seq: 1, Content: domain.UserMessage{Text: "old prefix " + strings.Repeat("a", 300)}},
		{ID: "old-tool", Seq: 2, Content: domain.AssistantMessage{Tools: []domain.ToolCall{{Tool: domain.ToolKindFileRead, ToolCallID: "call_old"}}}},
		{ID: "old-tool-result", Seq: 3, Content: domain.UserMessage{Text: "old tool output"}},
		{ID: "compact-1", Seq: 4, Content: domain.Compaction{Summary: "old summary", Status: "completed", FirstKeptItemID: "old-tool"}},
		{ID: "current-user", Seq: 5, Content: domain.UserMessage{Text: "current segment starts here"}},
		{ID: "current-assistant", Seq: 6, Content: domain.AssistantMessage{Text: "current answer"}},
	}

	_, firstKept, err := engine.buildCompactionRequestForTimeline(session, chat, timeline, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if firstKept != "" {
		t.Fatalf("expected no raw replay boundary after compaction, got %s", firstKept)
	}
}

func TestRepeatedCompactionIgnoresPendingMarkerInPreservedTail(t *testing.T) {
	cfg := testConfig(t)
	engine := New(cfg, nil, nil)
	session := domain.Session{ID: "session-1"}
	chat := domain.Chat{ID: "chat-1", SessionID: session.ID, ProviderID: "test", ModelID: "test-model"}
	timeline := []domain.TimelineItem{
		{ID: "old-user", Seq: 1, Content: domain.UserMessage{Text: "old history"}},
		{ID: "kept-assistant", Seq: 2, Content: domain.AssistantMessage{Text: "retained tail"}},
		{ID: "pending-compact", Seq: 3, Content: domain.Compaction{
			Status:          "pending",
			FirstKeptItemID: "kept-assistant",
		}},
		{ID: "completed-compact", Seq: 4, Content: domain.Compaction{
			Summary:         "latest summary",
			Status:          "completed",
			FirstKeptItemID: "kept-assistant",
		}},
		{ID: "current-user", Seq: 5, Content: domain.UserMessage{Text: "continue work"}},
	}

	envelope, err := engine.BuildPromptEnvelopeForTimeline(session, chat, timeline, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	joined := providerMessagesText(provider.SerializePromptEnvelope(envelope))
	for _, want := range []string{"latest summary", "retained tail", "continue work"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected replay to contain %q, got %s", want, joined)
		}
	}
	if strings.Contains(joined, "old history") {
		t.Fatalf("expected completed compaction to replace old history, got %s", joined)
	}
}

func completedFileReadToolCall(callID, output string) domain.ToolCall {
	return domain.ToolCall{
		Tool:       domain.ToolKindFileRead,
		ToolCallID: domain.ToolCallID(callID),
		Status:     domain.ToolStatusDone,
		Result: &domain.ToolResult{
			Status: domain.ToolResultStatusOK,
			Text:   output,
		},
	}
}

func providerMessagesText(messages []provider.Message) string {
	var parts []string
	for _, msg := range messages {
		if strings.TrimSpace(msg.Content) != "" {
			parts = append(parts, msg.Content)
		}
		for _, part := range msg.ContentParts {
			if strings.TrimSpace(part.Text) != "" {
				parts = append(parts, part.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func TestCompactSessionStreamsWhenProviderStreamingEnabled(t *testing.T) {
	t.Parallel()

	var sawStream bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		sawStream = strings.Contains(string(body), `"stream":true`)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"streamed compact summary\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[],\"timings\":{\"prompt_n\":1200,\"prompt_ms\":400,\"prompt_per_second\":3000,\"predicted_n\":40,\"predicted_ms\":500,\"predicted_per_second\":80}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
			Stream:  true,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 32768})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "hello")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "world"})

	client, err := provider.New("test", cfg.Providers["test"], nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := compactTestChat(t, engine, session, chat, client, "manual", "", nil); err != nil {
		t.Fatal(err)
	}
	if !sawStream {
		t.Fatal("expected compaction request to stream")
	}

	timeline, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, item := range timeline {
		payload, ok := item.Content.(domain.Compaction)
		if !ok || payload.Status != "completed" {
			continue
		}
		if got := strings.TrimSpace(payload.Summary); got != "streamed compact summary" {
			t.Fatalf("summary = %q", got)
		}
		if perf := payload.Performance; perf == nil || perf.PromptTokensPerSecond != 3000 || perf.GenerationTokensPerSecond != 80 {
			t.Fatalf("compaction performance = %+v, want pp 3000 and tg 80 tokens/s", perf)
		}
		found = true
	}
	if !found {
		t.Fatal("expected persisted compaction summary")
	}
}

func TestCompactSessionEmitsPromptProgressWhenStreaming(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"prompt_progress\":{\"total\":100,\"processed\":4,\"cache\":0,\"time_ms\":12}}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"streamed compact summary\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
			Stream:  true,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 32768})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "hello")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "world"})

	client, err := provider.New("test", cfg.Providers["test"], nil)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan domain.Event, 8)
	if err := compactTestChat(t, engine, session, chat, client, "manual", "", events); err != nil {
		t.Fatal(err)
	}
	close(events)

	var sawProgress bool
	var sawStreaming bool
	for evt := range events {
		if evt.Kind == domain.EventKindStatus && evt.Meta[domain.EventMetaPromptProgress] == "true" {
			sawProgress = true
			if evt.Meta["compaction"] != "progress" {
				t.Fatalf("expected compaction progress marker, got %#v", evt.Meta)
			}
			if evt.Text != "Compaction pre-processing 4%" {
				t.Fatalf("progress text = %q", evt.Text)
			}
		}
		if evt.Kind == domain.EventKindStatus && evt.Meta["compaction"] == "streaming" {
			sawStreaming = true
			if evt.Text != "Streaming compacted results (24 B)" {
				t.Fatalf("streaming text = %q", evt.Text)
			}
		}
	}
	if !sawProgress {
		t.Fatal("expected compaction prompt progress event")
	}
	if !sawStreaming {
		t.Fatal("expected compaction streaming status event")
	}
}

func TestCompactSessionMarksCanceledCompactionFailed(t *testing.T) {
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		<-releaseRequest
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Minute},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 32768})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chatRecord := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chatRecord.ID, "hello")
	appendAssistantTimelineItem(t, st, chatRecord.ID, domain.AssistantMessage{Text: "world"})
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	client, err := provider.New("test", cfg.Providers["test"], nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- engine.compactChat(ctx, session, rt, client, "manual", "", nil, nil)
	}()
	<-requestStarted
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled compaction, got %v", err)
	}
	close(releaseRequest)

	timeline, err := rt.Timeline(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range timeline {
		compaction, ok := item.Content.(domain.Compaction)
		if !ok {
			continue
		}
		if compaction.Status != "failed" {
			t.Fatalf("expected canceled compaction marker to be failed, got %#v", compaction)
		}
		return
	}
	t.Fatal("expected canceled compaction marker")
}

func TestCompactSessionUsesConfiguredCompactionModel(t *testing.T) {
	t.Parallel()

	var sawCompactionModel bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		sawCompactionModel = strings.Contains(string(body), `"model":"compact-model"`)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"compact summary from override"}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"chat": {
			BaseURL: "http://127.0.0.1:1/v1",
			Timeout: time.Second,
		},
		"compact": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "chat"
	cfg.Defaults.ModelID = "chat-model"
	cfg.Compaction.ProviderID = "compact"
	cfg.Compaction.ModelID = "compact-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "chat", ModelID: "chat-model", ContextWindow: 32768})
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "compact", ModelID: "compact-model", ContextWindow: 32768})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "chat", "chat-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "hello")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "world"})

	client, err := provider.New("chat", cfg.Providers["chat"], nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := compactTestChat(t, engine, session, chat, client, "manual", "", nil); err != nil {
		t.Fatal(err)
	}
	if !sawCompactionModel {
		t.Fatal("expected compaction request to use configured compaction model")
	}
}

func TestCompactSessionRejectsInvalidCompactionModelOverride(t *testing.T) {
	t.Parallel()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"chat": {
			BaseURL: "http://127.0.0.1:1/v1",
			Timeout: time.Second,
		},
	}
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "chat", ModelID: "chat-model", ContextWindow: 32768})
	cfg.Compaction.ProviderID = "missing"
	cfg.Compaction.ModelID = "compact-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "chat", "chat-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "hello")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "world"})

	client, err := provider.New("chat", cfg.Providers["chat"], nil)
	if err != nil {
		t.Fatal(err)
	}
	err = compactTestChat(t, engine, session, chat, client, "manual", "", nil)
	if err == nil || !strings.Contains(err.Error(), `compaction provider "missing"`) {
		t.Fatalf("expected invalid compaction provider error, got %v", err)
	}
}

// A reply with only reasoning is not a summary; the compaction fails and the
// history is kept rather than replaced by the model's thinking.
func TestCompactSessionRejectsReasoningOnlySummary(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":null,"reasoning":"reasoning-only compact summary"}}]}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 32768})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "hello")

	client, err := provider.New("test", cfg.Providers["test"], nil)
	if err != nil {
		t.Fatal(err)
	}
	err = compactTestChat(t, engine, session, chat, client, "manual", "", nil)
	if err == nil || !strings.Contains(err.Error(), "without writing a summary") {
		t.Fatalf("compaction error = %v, want rejection of reasoning-only reply", err)
	}

	timeline, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	var failed bool
	for _, item := range timeline {
		payload, ok := item.Content.(domain.Compaction)
		if !ok {
			continue
		}
		if payload.Status == "completed" || strings.TrimSpace(payload.Summary) != "" {
			t.Fatalf("reasoning was stored as a summary: %#v", payload)
		}
		failed = failed || payload.Status == "failed"
	}
	if !failed {
		t.Fatal("expected a failed compaction record")
	}
}

func TestCompactSessionRetriesReasoningOnlySummaryWithoutThinking(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var thinking []any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Kwargs map[string]any `json:"chat_template_kwargs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		thinking = append(thinking, body.Kwargs["enable_thinking"])
		mu.Unlock()
		if body.Kwargs["enable_thinking"] == false {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"## Goal\nsay hello"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":null,"reasoning":"thinking about the summary"}}]}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{"test": {BaseURL: server.URL + "/v1", Timeout: time.Second}}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{
		ProviderID: "test", ModelID: "test-model", ContextWindow: 32768,
		ExtraBody: map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": true}},
	})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "hello")

	client, err := provider.New("test", cfg.Providers["test"], nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := compactTestChat(t, engine, session, chat, client, "manual", "", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(thinking, []any{true, false}) {
		t.Fatalf("enable_thinking per request = %v, want a retry without thinking", thinking)
	}
	timeline, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range timeline {
		if payload, ok := item.Content.(domain.Compaction); ok && payload.Status == "completed" && strings.Contains(payload.Summary, "say hello") {
			return
		}
	}
	t.Fatal("expected the retried summary to complete the compaction")
}

func TestHandleModelToolCallRequiresApprovalForSkill(t *testing.T) {
	t.Skip("permission approval profiles were replaced by session access settings")
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	home := t.TempDir()
	t.Setenv("HOME", home)

	workdir := t.TempDir()
	skillPath := filepath.Join(home, ".agents", "skills", "review", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillPath, []byte("---\nname: review\ndescription: Review code carefully\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.PermissionProfile = permissionprofile.ProfileAsk
	session.ProjectRoot = workdir
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileAsk); err != nil {
		t.Fatal(err)
	}
	if err := setSessionProjectRoot(context.Background(), st, session.ID, workdir); err != nil {
		t.Fatal(err)
	}

	chat := defaultChatForSession(t, st, session.ID)
	_, err = engine.handleModelToolCall(context.Background(), session, chat, tools.Request{
		Tool: domain.ToolKindSkill,
		Args: map[string]string{"name": "review"},
	})
	// Skill tool should now require approval like other tools under ProfileAsk
	if err != nil {
		return // Expected: approval needed error or waiting for approval
	}
}

func TestSaveChatContextUsageStoresLatestRequestUsage(t *testing.T) {
	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	chat.LastKnownContextTokens = 1000
	chat.ContextTokensKnown = false
	if err := testUpdateChat(context.Background(), st, chat); err != nil {
		t.Fatal(err)
	}
	rt, err := engine.Chat(context.Background(), session, chat)
	if err != nil {
		t.Fatal(err)
	}

	if err := rt.SetContextUsage(context.Background(), domain.Usage{PromptTokens: 200, CompletionTokens: 50, TotalTokens: 250}); err != nil {
		t.Fatal(err)
	}
	if err := rt.SetContextUsage(context.Background(), domain.Usage{TotalTokens: 45, CompletionTokens: 5}); err != nil {
		t.Fatal(err)
	}

	stored, err := testGetChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastKnownContextTokens != 40 {
		t.Fatalf("expected latest request context usage, got %d", stored.LastKnownContextTokens)
	}
	if !stored.ContextTokensKnown {
		t.Fatal("expected chat context usage to become known after provider usage")
	}
}

func TestHandleModelToolCallAllowsProjectWriteInWriteAskMode(t *testing.T) {
	cfg := testConfig(t)
	workdir := t.TempDir()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.PermissionProfile = permissionprofile.ProfileWriteAsk
	session.ProjectRoot = workdir
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileWriteAsk); err != nil {
		t.Fatal(err)
	}
	if err := setSessionProjectRoot(context.Background(), st, session.ID, workdir); err != nil {
		t.Fatal(err)
	}

	chat := defaultChatForSession(t, st, session.ID)
	evt, err := engine.handleModelToolCall(context.Background(), session, chat, tools.Request{
		Tool: domain.ToolKindFileWrite,
		Args: map[string]string{"path": "note.txt", "content": "hello"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Kind != domain.EventKindToolResult {
		t.Fatalf("expected tool result, got %#v", evt)
	}
	if _, err := os.Stat(filepath.Join(workdir, "note.txt")); err != nil {
		t.Fatalf("expected write to succeed: %v", err)
	}
}

func TestHandleModelToolCallAsksForBashInWriteAskMode(t *testing.T) {
	t.Skip("permission approval profiles were replaced by session access settings")
	cfg := testConfig(t)
	workdir := t.TempDir()
	cfg.Permissions.Profiles[permissionprofile.ProfileWriteAsk] = config.PermissionProfile{
		Root:      string(permissionprofile.ModeReadOnly),
		Workspace: string(permissionprofile.ModeReadWrite),
		Rules: []config.PermissionRule{{
			Tool:    domain.ToolKindBash,
			Pattern: "*",
			Action:  accesssettings.PermissionModeAsk,
		}},
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", cfg.Defaults.ProviderID, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.PermissionProfile = permissionprofile.ProfileWriteAsk
	session.ProjectRoot = workdir
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, permissionprofile.ProfileWriteAsk); err != nil {
		t.Fatal(err)
	}
	if err := setSessionProjectRoot(context.Background(), st, session.ID, workdir); err != nil {
		t.Fatal(err)
	}

	chat := defaultChatForSession(t, st, session.ID)
	req := tools.Request{
		Tool:       domain.ToolKindBash,
		ToolCallID: "call_1",
		Args:       map[string]string{"command": "pwd"},
	}
	appendAssistantToolTimelineItem(t, st, chat.ID, req, "")
	evt, err := engine.handleModelToolCall(context.Background(), session, chat, req)
	if err != nil {
		t.Fatal(err)
	}
	if evt.Kind != domain.EventKindApprovalAsk {
		t.Fatalf("expected approval ask, got %#v", evt)
	}
	if !strings.Contains(evt.Text, "requires approval") {
		t.Fatalf("unexpected approval text: %q", evt.Text)
	}
}

func TestRunPromptIncludesVisibleTurnInstruction(t *testing.T) {
	t.Parallel()

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		requests = append(requests, string(body))
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chatRecord := defaultChatForSession(t, st, session.ID)
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	updates, unsub := rt.Subscribe()
	defer unsub()
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "hello", Note: "Permission mode changed to ask."})
	_ = collectLiveUpdates(t, rt, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindMessageDone || evt.Kind == domain.EventKindError
	})
	if len(requests) == 0 || !strings.Contains(requests[0], `Session update:\nPermission mode changed to ask.`) {
		t.Fatalf("expected visible turn instruction in request, got %v", requests)
	}
	if strings.Contains(requests[0], `system","content":"Session update`) {
		t.Fatalf("expected session note as visible user message, got %s", requests[0])
	}
	waitForChatInactive(t, rt)
	chatRecord, err = modeltest.DefaultChat(context.Background(), st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	timeline, err := testTimelineForChat(context.Background(), st, chatRecord.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawPrompt, sawInstruction bool
	for _, item := range timeline {
		user, ok := item.Content.(domain.UserMessage)
		if !ok {
			continue
		}
		switch {
		case user.Text == "hello" && user.Source == domain.UserMessageSourceUser:
			sawPrompt = true
		case user.Text == "Session update:\nPermission mode changed to ask." && user.Source == domain.UserMessageSourceTurnInstruction:
			sawInstruction = true
		}
	}
	if !sawPrompt || !sawInstruction {
		t.Fatalf("expected persisted prompt and visible turn instruction, got %#v", timeline)
	}
}

func TestRunContinueSendsContinueInstruction(t *testing.T) {
	t.Parallel()

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		requests = append(requests, string(body))
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"continued"}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = runLiveContinueDefault(t, engine, st, session, "Permission mode changed to write / ask.")
	if len(requests) == 0 || !strings.Contains(requests[0], "Continue from where you left off.") {
		t.Fatalf("expected continue instruction in request, got %v", requests)
	}
	if !strings.Contains(requests[0], "Permission mode changed to write / ask.") {
		t.Fatalf("expected visible turn instruction in continue request, got %v", requests)
	}
	chatRecord, err := modeltest.DefaultChat(context.Background(), st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	timeline, err := testTimelineForChat(context.Background(), st, chatRecord.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawNote, sawResume bool
	for _, item := range timeline {
		user, ok := item.Content.(domain.UserMessage)
		if !ok {
			continue
		}
		switch {
		case user.Text == "Session update:\nPermission mode changed to write / ask." && user.Source == domain.UserMessageSourceTurnInstruction:
			sawNote = true
		case user.Text == "Continue from where you left off." && user.Source == domain.UserMessageSourceAutoResume:
			sawResume = true
		}
	}
	if !sawNote || !sawResume {
		t.Fatalf("expected visible continue instructions, got %#v", timeline)
	}
}

func TestRunPromptCancellationDoesNotPersistAssistantError(t *testing.T) {
	t.Parallel()

	requestStarted := make(chan struct{})
	requestCanceled := make(chan struct{})
	releaseRequest := make(chan struct{})
	closeRelease := func() {
		select {
		case <-releaseRequest:
		default:
			close(releaseRequest)
		}
	}
	t.Cleanup(closeRelease)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/chat/completions" || !strings.Contains(string(body), "hello") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
			return
		}
		select {
		case <-requestStarted:
		default:
			close(requestStarted)
		}
		select {
		case <-r.Context().Done():
			select {
			case <-requestCanceled:
			default:
				close(requestCanceled)
			}
		case <-releaseRequest:
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	chatRecord := defaultChatForSession(t, st, session.ID)
	rt, err := engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	updates, unsub := rt.Subscribe()
	defer unsub()
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "hello"})
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for provider request; snapshot=%#v", rt.Snapshot())
	}
	rt.Cancel(chatpkg.CancelReasonUserInterruptHard)

	select {
	case <-requestCanceled:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for provider request context cancellation; snapshot=%#v", rt.Snapshot())
	}
	closeRelease()

	events := collectLiveUpdates(t, rt, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindStatus && evt.Text == "Interrupted"
	})
	for _, evt := range events {
		if evt.Kind == domain.EventKindStatus && evt.Text == "Interrupted" {
			continue
		}
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected interruption status instead of error, got %#v", evt)
		}
	}
	var sawInterrupted bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindStatus && evt.Text == "Interrupted" {
			sawInterrupted = true
		}
	}
	if !sawInterrupted {
		t.Fatal("expected interrupted status event")
	}

	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) > 0 {
		last := messages[len(messages)-1]
		if last.Role == domain.MessageRoleAssistant && strings.HasPrefix(last.Summary, "Error:") {
			t.Fatalf("did not expect assistant error message after cancellation, got %#v", last)
		}
		for _, part := range parts[last.ID] {
			if part.Kind == domain.PartKindEventNotice && strings.HasPrefix(part.Body, "Error:") {
				t.Fatalf("did not expect assistant error notice after cancellation, got %#v", part)
			}
		}
	}
	for _, byMessage := range parts {
		for _, part := range byMessage {
			if strings.Contains(part.Body, "context canceled") {
				t.Fatalf("unexpected persisted cancellation error: %#v", part)
			}
		}
	}
}

func TestModelTaskPersistsTranscriptUpdate(t *testing.T) {
	t.Parallel()

	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	chat := defaultChatForSession(t, st, session.ID)
	evt, err := engine.handleModelToolCall(context.Background(), session, chat, tools.Request{
		Tool: domain.ToolKindTask,
		Args: map[string]string{"body": "write docs"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Kind != domain.EventKindToolResult || evt.Tool != domain.ToolKindTask || evt.Item.ID == "" {
		t.Fatalf("unexpected task update event: %#v", evt)
	}

	items, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("expected one persisted timeline item, got %d", len(items))
	}
	exec, ok := items[0].Content.(domain.ToolExecution)
	if !ok || exec.Result == nil {
		t.Fatalf("expected task tool execution, got %#v", items[0])
	}
	raw, ok := exec.Result.Data.(json.RawMessage)
	if !ok {
		t.Fatalf("expected raw task result data, got %#v", exec.Result.Data)
	}
	var task tools.TaskStoredResult
	if err := json.Unmarshal(raw, &task); err != nil {
		t.Fatal(err)
	}
	if task.Body != "write docs" {
		t.Fatalf("unexpected task result data: %#v", task)
	}
	if got := exec.Result.Text; got != "write docs" {
		t.Fatalf("unexpected task update body: %q", got)
	}
}

func TestRunPromptRetriesRateLimitAndCompletes(t *testing.T) {
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		switch requests {
		case 1:
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit"}}`))
		case 2:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored title"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	var waited []time.Duration
	engine.retryPause = func(_ context.Context, delay time.Duration, onTick func(time.Duration)) error {
		if onTick != nil {
			onTick(delay)
		}
		waited = append(waited, delay)
		return nil
	}
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "hello")

	var sawRetryStatus bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindStatus && strings.HasPrefix(evt.Text, "Rate limited") {
			sawRetryStatus = true
		}
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected retry to succeed, got %#v", evt)
		}
	}
	if !sawRetryStatus {
		t.Fatal("expected retry status event")
	}
	if len(waited) != 1 || waited[0] != 2*time.Second {
		t.Fatalf("expected single retry wait of 2s, got %#v", waited)
	}

	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	last := messages[len(messages)-1]
	if last.Role != domain.MessageRoleAssistant {
		t.Fatalf("expected assistant message, got %#v", last)
	}
	got := parts[last.ID]
	if len(got) == 0 || got[0].Kind != domain.PartKindText || !strings.Contains(got[0].Body, "done") {
		t.Fatalf("expected final assistant text after retry, got %#v", got)
	}
}

func TestRunPromptRateLimitStatusSaysWhenItRetries(t *testing.T) {
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		switch requests {
		case 1:
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit"}}`))
		case 2:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored title"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	engine.retryPause = func(context.Context, time.Duration, func(time.Duration)) error { return nil }
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	events := runLivePromptDefault(t, engine, st, session, "hello")

	// One status announces the wait with when it ends, so clients can count
	// down on their own, and another says the request is being sent again.
	var waiting, resumed []domain.Event
	for _, evt := range events {
		switch {
		case evt.Kind != domain.EventKindStatus:
		case evt.Meta[domain.EventMetaRetry] == domain.EventRetryWaiting:
			waiting = append(waiting, evt)
		case evt.Meta[domain.EventMetaRetry] == domain.EventRetryResumed:
			resumed = append(resumed, evt)
		}
	}
	if len(waiting) != 1 || len(resumed) != 1 {
		t.Fatalf("retry statuses: waiting %#v, resumed %#v", waiting, resumed)
	}
	meta := waiting[0].Meta
	at, err := time.Parse(time.RFC3339Nano, meta[domain.EventMetaRetryAt])
	if err != nil || at.Sub(start) < 2*time.Second || at.Sub(start) > 5*time.Second {
		t.Fatalf("retry at %q, %v; want about 3s after %s", meta[domain.EventMetaRetryAt], err, start)
	}
	if meta[domain.EventMetaRetryAttempt] != "1" || meta[domain.EventMetaRetryMax] != "10" || meta[domain.EventMetaRetryReason] != "Rate limited" || !strings.Contains(meta[domain.EventMetaRetryError], "429") {
		t.Fatalf("retry meta = %#v", meta)
	}
	if waiting[0].Text != "Rate limited, waiting to retry (attempt 1 of 10)" {
		t.Fatalf("retry status = %q", waiting[0].Text)
	}
}

func TestRunPromptIgnoresSessionTitleRefreshFailure(t *testing.T) {
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		switch requests {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
		case 2:
			time.Sleep(100 * time.Millisecond)
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ignored"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: 50 * time.Millisecond,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "New Session", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.TitleUserDefined = false
	if err := modeltest.PutSession(context.Background(), st, session); err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "hello")

	var sawDone bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected title refresh timeout to stay internal, got %#v", evt)
		}
		if evt.Kind == domain.EventKindMessageDelta && evt.Text == "done" {
			sawDone = true
		}
	}
	if !sawDone {
		t.Fatal("expected visible assistant response")
	}

	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	last := messages[len(messages)-1]
	if last.Role != domain.MessageRoleAssistant {
		t.Fatalf("expected assistant message, got %#v", last)
	}
	got := parts[last.ID]
	if len(got) == 0 || got[0].Kind != domain.PartKindText || got[0].Body != "done" {
		t.Fatalf("expected stored assistant text, got %#v", got)
	}
}

func TestRunPromptNeverReplacesUserDefinedSessionTitle(t *testing.T) {
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "Fairphone 6", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, prompt := range []string{"first", "second", "third"} {
		events := runLivePromptDefault(t, engine, st, session, prompt)
		for _, event := range events {
			if event.Kind == domain.EventKindSessionTitle {
				t.Fatalf("user-defined session title was replaced with %q", event.Text)
			}
		}
	}
	updated, err := modeltest.GetSession(context.Background(), st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Title != "Fairphone 6" || !updated.TitleUserDefined {
		t.Fatalf("session title ownership changed: %#v", updated)
	}
	if requests != 3 {
		t.Fatalf("provider requests = %d, want only three chat turns", requests)
	}
}

func TestRunPromptGeneratesBlankSessionTitleOnce(t *testing.T) {
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		content := "done"
		if requests == 2 {
			content = "Calendar appointment"
		}
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}],"usage":{"total_tokens":1}}`, content)
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "New Session", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	session.TitleUserDefined = false
	if err := modeltest.PutSession(context.Background(), st, session); err != nil {
		t.Fatal(err)
	}
	events := runLivePromptDefault(t, engine, st, session, "I have an appointment tomorrow at ten")
	var generated string
	for _, event := range events {
		if event.Kind == domain.EventKindSessionTitle {
			generated = event.Text
		}
	}
	if generated != "Calendar appointment" {
		t.Fatalf("generated session title = %q", generated)
	}
	updated, err := modeltest.GetSession(context.Background(), st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Title != generated || updated.TitleUserDefined || updated.TitleRefreshCount != 1 {
		t.Fatalf("generated session metadata = %#v", updated)
	}
	for _, event := range runLivePromptDefault(t, engine, st, updated, "Move it to eleven") {
		if event.Kind == domain.EventKindSessionTitle {
			t.Fatalf("generated session title was replaced with %q", event.Text)
		}
	}
	if requests != 3 {
		t.Fatalf("provider requests = %d, want two turns plus one title generation", requests)
	}
}

func TestRunPromptUpdatesGeneratedChatTitle(t *testing.T) {
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "Existing Session", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	if chat.Title != "Main" {
		t.Fatalf("expected generated main title, got %q", chat.Title)
	}

	events := runLivePromptDefault(t, engine, st, session, "compare go code to c reference and identify gaps")
	var chatTitle string
	for _, evt := range events {
		if evt.Kind == domain.EventKindChatTitle {
			chatTitle = evt.Text
		}
	}
	want := "compare go code to c reference"
	if chatTitle != want {
		t.Fatalf("expected chat title event %q, got %q", want, chatTitle)
	}
	updated, err := testGetChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Title != want {
		t.Fatalf("expected stored chat title %q, got %q", want, updated.Title)
	}
	if updated.TitleUserDefined {
		t.Fatal("generated chat title was marked as user-defined")
	}
	if requests != 1 {
		t.Fatalf("expected no extra provider request for chat title, got %d", requests)
	}
}

func TestRunPromptDeniesRepeatedIdenticalToolCallsThenStops(t *testing.T) {
	t.Parallel()

	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"call_%d","type":"function","function":{"name":"file_read","arguments":"{\"path\":\"note.txt\"}"}}]}}],"usage":{"total_tokens":1}}`, requests)
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionProjectRoot(context.Background(), st, session.ID, workdir); err != nil {
		t.Fatal(err)
	}
	session.ProjectRoot = workdir

	events := runLivePromptDefault(t, engine, st, session, "loop")

	var sawPauseStatus bool
	var sawPauseStatusItem bool
	for _, evt := range events {
		if evt.Kind == domain.EventKindStatus && strings.Contains(evt.Text, "identical FileRead calls") {
			sawPauseStatus = true
			if notice, ok := evt.Item.Content.(domain.Notice); ok && notice.Kind == "loop_pause" {
				sawPauseStatusItem = true
			}
		}
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected loop pause instead of error, got %#v", evt)
		}
	}
	if !sawPauseStatus {
		t.Fatal("expected repeated-tool pause status")
	}
	if !sawPauseStatusItem {
		t.Fatal("expected repeated-tool pause status to include persisted notice item for live transcript updates")
	}
	if requests != 4 {
		t.Fatalf("expected provider to receive warning feedback before final stop, got %d requests", requests)
	}

	chat := defaultChatForSession(t, st, session.ID)
	timeline, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	var toolOutputs int
	var deniedOutputs int
	var sawPauseNotice bool
	for _, item := range timeline {
		switch content := item.Content.(type) {
		case domain.AssistantMessage:
			for _, tool := range content.Tools {
				if tool.Result != nil || tool.Error != nil {
					toolOutputs++
				}
				if tool.Status == domain.ToolStatusDenied {
					deniedOutputs++
					if tool.Result == nil || !strings.Contains(tool.Result.Text, "identical call") || !strings.Contains(tool.Result.Text, "Repeated input:") || strings.Contains(tool.Result.Text, "Read the previous tool result") {
						t.Fatalf("expected denied loop tool to state the repeated input as a fact, got %#v", tool.Result)
					}
				}
			}
		case domain.Notice:
			if content.Kind == "loop_pause" && content.Reason == string(chatpkg.ContinuationPauseReasonRepeatedTool) {
				sawPauseNotice = true
			}
		}
	}
	if toolOutputs != 4 {
		t.Fatalf("expected two executed and two denied tool outputs, got %d", toolOutputs)
	}
	if deniedOutputs != 2 {
		t.Fatalf("expected third and fourth identical calls to be denied, got %d denied outputs", deniedOutputs)
	}
	if !sawPauseNotice {
		t.Fatal("expected persisted repeated-tool pause notice")
	}
}

func TestToolLoopTrackerRequiresIdenticalArguments(t *testing.T) {
	t.Parallel()

	tracker := chatpkg.ToolLoopTracker{}
	for _, path := range []string{"one.txt", "two.txt", "three.txt"} {
		if action, pause := tracker.TrackCalls([]tools.Request{{
			Tool: domain.ToolKindFileRead,
			Args: map[string]string{"path": path},
		}}); action != chatpkg.ToolLoopAllow {
			t.Fatalf("did not expect action for different arguments, got %v %#v", action, pause)
		}
	}

	for idx := range chatpkg.RepeatedToolLoopThreshold + 1 {
		action, pause := tracker.TrackCalls([]tools.Request{{
			Tool: domain.ToolKindFileRead,
			Args: map[string]string{"path": "same.txt"},
		}})
		if idx < chatpkg.RepeatedToolLoopThreshold-1 && action != chatpkg.ToolLoopAllow {
			t.Fatalf("did not expect action before threshold, got %v %#v", action, pause)
		}
		if idx == chatpkg.RepeatedToolLoopThreshold-1 {
			if action != chatpkg.ToolLoopDeny {
				t.Fatalf("expected deny at identical-call threshold, got %v", action)
			}
			if pause.Reason != chatpkg.ContinuationPauseReasonRepeatedTool {
				t.Fatalf("unexpected pause reason: %#v", pause)
			}
		}
		if idx == chatpkg.RepeatedToolLoopThreshold && action != chatpkg.ToolLoopStop {
			t.Fatalf("expected stop after denied warning was ignored, got %v", action)
		}
	}
}

func TestToolLoopTrackerAllowsRepeatedExecWriteStdinWaits(t *testing.T) {
	t.Parallel()

	tracker := chatpkg.ToolLoopTracker{}
	for range chatpkg.RepeatedToolLoopThreshold + 1 {
		if action, pause := tracker.TrackCalls([]tools.Request{{
			Tool: domain.ToolKindExecWriteStdin,
			Args: map[string]string{"process_id": "exec_1", "chars": ""},
		}}); action != chatpkg.ToolLoopAllow {
			t.Fatalf("did not expect action for empty exec_write_stdin wait, got %v %#v", action, pause)
		}
	}

	for idx := range chatpkg.RepeatedToolLoopThreshold {
		action, pause := tracker.TrackCalls([]tools.Request{{
			Tool: domain.ToolKindExecStatus,
			Args: map[string]string{"process_id": "exec_1"},
		}})
		if idx < chatpkg.RepeatedToolLoopThreshold-1 && action != chatpkg.ToolLoopAllow {
			t.Fatalf("did not expect exec_status action before threshold, got %v %#v", action, pause)
		}
		if idx == chatpkg.RepeatedToolLoopThreshold-1 && action != chatpkg.ToolLoopDeny {
			t.Fatalf("expected repeated exec_status to be denied, got %v", action)
		}
	}
}

func TestRunPromptPausesOnEmptyProviderResponseAfterToolResult(t *testing.T) {
	t.Parallel()

	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		switch requests {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"file_read","arguments":"{\"path\":\"note.txt\"}"}}]}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "loop")
	for _, evt := range events {
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected empty-response pause instead of error, got %#v", evt)
		}
	}

	chat := defaultChatForSession(t, st, session.ID)
	for _, notice := range timelineNoticesForChat(t, st, chat.ID) {
		if notice.Kind == "loop_pause" && notice.Reason == string(chatpkg.ContinuationPauseReasonEmptyResponse) {
			if !strings.Contains(notice.Text, "after the tool result") {
				t.Fatalf("unexpected continuation pause message: %q", notice.Text)
			}
			return
		}
	}
	t.Fatal("expected persisted empty-response pause notice")
}

func TestRunPromptDoesNotAddInstructionAfterOrdinaryToolResult(t *testing.T) {
	t.Parallel()

	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, string(body))
		switch len(requests) {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"file_read","arguments":"{\"path\":\"note.txt\"}"}}]}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"final answer"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "loop")
	for _, evt := range events {
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected ordinary tool continuation, got %#v", evt)
		}
	}
	if len(requests) != 2 {
		t.Fatalf("expected tool request and final-answer request, got %d", len(requests))
	}
	if strings.Contains(requests[1], chatpkg.AfterToolResultContinuationPrompt) {
		t.Fatalf("did not expect synthetic after-tool instruction in continuation request: %s", requests[1])
	}

	chat := defaultChatForSession(t, st, session.ID)
	timeline, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range timeline {
		user, ok := item.Content.(domain.UserMessage)
		if ok && user.Text == chatpkg.AfterToolResultContinuationPrompt {
			t.Fatalf("did not expect persisted after-tool instruction, got %#v", item)
		}
	}
}

func TestRunPromptContinuesAfterReasoningOnlyTurnFollowingToolResult(t *testing.T) {
	t.Parallel()

	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, string(body))
		switch len(requests) {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"file_read","arguments":"{\"path\":\"note.txt\"}"}}]}}],"usage":{"total_tokens":1}}`))
		case 2:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"reasoning":"thinking only"}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"final answer"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "loop")
	for _, evt := range events {
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected continuation after reasoning-only turn, got %#v", evt)
		}
	}

	if len(requests) < 3 {
		t.Fatalf("expected at least 3 provider requests, got %d", len(requests))
	}
	var sawContinuationInstruction bool
	for _, req := range requests {
		if strings.Contains(req, "one short visible progress sentence") &&
			strings.Contains(req, "Do not expose hidden reasoning") &&
			!strings.Contains(req, `system","content":"Continue from the latest tool result`) {
			sawContinuationInstruction = true
			break
		}
	}
	if !sawContinuationInstruction {
		t.Fatalf("expected continuation instruction after reasoning-only turn, got %v", requests)
	}

	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawFinalText bool
	for _, msg := range messages {
		for _, part := range parts[msg.ID] {
			if part.Kind == domain.PartKindEventNotice && strings.Contains(part.Body, "Paused continuation") {
				t.Fatalf("unexpected pause notice after reasoning-only turn: %#v", part)
			}
			if part.Kind == domain.PartKindText && strings.TrimSpace(part.Body) == "final answer" {
				sawFinalText = true
			}
		}
	}
	if !sawFinalText {
		t.Fatal("expected final assistant answer after reasoning-only continuation")
	}
}

func TestRunPromptAutoContinuesAfterIntentOnlyStopFollowingToolResult(t *testing.T) {
	t.Parallel()

	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, string(body))
		switch len(requests) {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"file_read","arguments":"{\"path\":\"note.txt\"}"}}]}}],"usage":{"total_tokens":1}}`))
		case 2:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Let me inspect the failing test now:"}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"final answer"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "loop")
	for _, evt := range events {
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected continuation after intent-only stop, got %#v", evt)
		}
	}

	if len(requests) < 3 {
		t.Fatalf("expected at least 3 provider requests, got %d", len(requests))
	}
	var sawContinuationInstruction bool
	for _, req := range requests {
		if strings.Contains(req, "Continue by issuing the tool call now") {
			sawContinuationInstruction = true
			break
		}
	}
	if !sawContinuationInstruction {
		t.Fatalf("expected auto-continue instruction after intent-only stop, got %v", requests)
	}

	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawFinalText bool
	for _, msg := range messages {
		for _, part := range parts[msg.ID] {
			if part.Kind == domain.PartKindText && strings.TrimSpace(part.Body) == "Let me inspect the failing test now:" {
				t.Fatal("expected intent-only stop to be skipped instead of persisted")
			}
			if part.Kind == domain.PartKindText && strings.TrimSpace(part.Body) == "final answer" {
				sawFinalText = true
			}
		}
	}
	if !sawFinalText {
		t.Fatal("expected final assistant answer after intent-only continuation")
	}
}

func TestRunPromptDoesNotAutoContinueIntentOnlyStopWhenDisabled(t *testing.T) {
	t.Parallel()

	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, string(body))
		switch len(requests) {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"file_read","arguments":"{\"path\":\"note.txt\"}"}}]}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Let me inspect the failing test now:"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.UI.AutoContinue = false
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "loop")
	for _, evt := range events {
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected disabled auto-continue to persist model text, got %#v", evt)
		}
	}

	for _, req := range requests {
		if strings.Contains(req, "Continue by issuing the tool call now") {
			t.Fatalf("did not expect auto-continue instruction when disabled, got %v", requests)
		}
	}
	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range messages {
		for _, part := range parts[msg.ID] {
			if part.Kind == domain.PartKindText && strings.TrimSpace(part.Body) == "Let me inspect the failing test now:" {
				return
			}
		}
	}
	t.Fatal("expected intent-only stop to be persisted when auto-continue is disabled")
}

func TestRunPromptPausesOnTurnLimit(t *testing.T) {
	t.Parallel()

	workdir := t.TempDir()
	for _, name := range []string{"one.txt", "two.txt"} {
		if err := os.WriteFile(filepath.Join(workdir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		path := "one.txt"
		if requests%2 == 0 {
			path = "two.txt"
		}
		args, err := json.Marshal(map[string]string{"path": path})
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"call_%d","type":"function","function":{"name":"file_read","arguments":%q}}]}}],"usage":{"total_tokens":1}}`, requests, string(args))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.MaxToolLoopSteps = 2
	cfg.Providers = map[string]config.Provider{
		"test": {BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "loop")
	for _, evt := range events {
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected turn-limit pause instead of error, got %#v", evt)
		}
	}

	chat := defaultChatForSession(t, st, session.ID)
	for _, notice := range timelineNoticesForChat(t, st, chat.ID) {
		if notice.Kind == "loop_pause" && notice.Reason == string(chatpkg.ContinuationPauseReasonTurnLimit) && notice.Limit == 2 {
			return
		}
	}
	t.Fatal("expected persisted turn-limit pause notice")
}

func TestRunPromptPersistsEventNoticeWhenRetriesExhausted(t *testing.T) {
	t.Parallel()

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit"}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	engine.retryPause = func(_ context.Context, delay time.Duration, onTick func(time.Duration)) error {
		if onTick != nil {
			onTick(delay)
		}
		return nil
	}
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "hello")

	var sawError bool
	var errorItem domain.TimelineItem
	for _, evt := range events {
		if evt.Kind == domain.EventKindError {
			sawError = true
			errorItem = evt.Item
		}
	}
	if !sawError {
		t.Fatal("expected terminal error event")
	}
	if notice, ok := errorItem.Content.(domain.Notice); !ok || notice.Kind != "model_error" || !strings.Contains(notice.Text, "Error: chat status 429") {
		t.Fatalf("expected error event to carry persisted model error notice, got %#v", errorItem)
	}
	// The first request and ten retries.
	const expectedAttempts = 11
	if requests != expectedAttempts {
		t.Fatalf("expected %d attempts, got %d", expectedAttempts, requests)
	}

	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	last := messages[len(messages)-1]
	got := parts[last.ID]
	if len(got) != 1 || got[0].Kind != domain.PartKindEventNotice {
		t.Fatalf("expected persisted event notice, got %#v", got)
	}
	if !strings.Contains(got[0].Body, "Error: chat status 429") {
		t.Fatalf("expected persisted provider failure, got %#v", got[0])
	}
}

func TestRunPromptPersistsInterruptedEventNoticeDuringRetryWait(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "9")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit"}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {
			BaseURL: server.URL + "/v1",
			Timeout: time.Second,
		},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	var rt *chatpkg.Chat
	engine.retryPause = func(ctx context.Context, _ time.Duration, _ func(time.Duration)) error {
		if rt != nil {
			rt.Cancel(chatpkg.CancelReasonUserInterruptHard)
		}
		<-ctx.Done()
		return ctx.Err()
	}
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	chatRecord := defaultChatForSession(t, st, session.ID)
	rt, err = engine.Chat(context.Background(), session, chatRecord)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	updates, unsub := rt.Subscribe()
	defer unsub()
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "hello"})

	var sawInterrupted bool
	events := collectLiveUpdates(t, rt, updates, func(evt domain.Event) bool {
		return evt.Kind == domain.EventKindStatus && evt.Text == "Interrupted"
	})
	for _, evt := range events {
		if evt.Kind == domain.EventKindStatus && evt.Text == "Interrupted" {
			sawInterrupted = true
		}
		if evt.Kind == domain.EventKindError {
			t.Fatalf("expected interruption status instead of error, got %#v", evt)
		}
	}
	if !sawInterrupted {
		t.Fatal("expected interrupted status event")
	}

	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	last := messages[len(messages)-1]
	got := parts[last.ID]
	if len(got) != 1 || got[0].Kind != domain.PartKindText || got[0].Body != "hello" {
		t.Fatalf("expected no persisted interruption notice, got %#v", got)
	}
}

func TestPersistToolResultSynthesizesVisibleOutputWhenToolReturnsNothing(t *testing.T) {
	t.Parallel()

	cfg := testConfig(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}

	chat := defaultChatForSession(t, st, session.ID)
	loaded, err := engine.LoadSession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := loaded.Chat(context.Background(), chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	evt, err := rt.FinalizeToolResult(context.Background(), engine.toolsRuntime.Runtime(session, chat), tools.Request{Tool: domain.ToolKindBash}, tools.Result{})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Kind != domain.EventKindToolResult || !strings.Contains(evt.Text, "completed with no output") {
		t.Fatalf("unexpected tool result event: %#v", evt)
	}

	messages, parts, err := timelineTranscriptForSession(t, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected one tool message, got %d", len(messages))
	}
	if got := parts[messages[0].ID][0].Body; !strings.Contains(got, "completed with no output") {
		t.Fatalf("expected synthesized visible tool output, got %q", got)
	}
}

func parseApprovalID(raw string) (id.ID, error) {
	id := id.ID(strings.TrimSpace(raw))
	if id == "" {
		return "", fmt.Errorf("approval id is required")
	}
	return id, nil
}

func TestCompactionRunsAsTemporaryChatLikeANormalTurn(t *testing.T) {
	t.Parallel()

	var sawTools bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode compaction request: %v", err)
			return
		}
		_, sawTools = body["tools"]
		// A reply cut off by the server's output limit is accepted, as in a
		// normal turn.
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"compact summary"},"finish_reason":"length"}]}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{"test": {BaseURL: server.URL + "/v1", Timeout: time.Second}}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 32768})
	// A separate compaction model cannot share the chat's cached prompt.
	cfg.Compaction.ProviderID = "test"
	cfg.Compaction.ModelID = "summary-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "summary-model", ContextWindow: 32768})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "hello")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "world"})
	client, err := provider.New("test", cfg.Providers["test"], nil)
	if err != nil {
		t.Fatal(err)
	}

	out := make(chan domain.Event, 32)
	if err := compactTestChat(t, engine, session, chat, client, "manual", "", out); err != nil {
		t.Fatalf("compaction failed: %v", err)
	}
	close(out)
	for evt := range out {
		if evt.Kind == domain.EventKindMessageDelta || evt.Kind == domain.EventKindReasoning {
			t.Fatalf("summary text leaked into the chat as %s", evt.Kind)
		}
	}
	if sawTools {
		t.Fatal("temporary compaction chat must not offer tools")
	}
	items, err := testTimelineForChat(context.Background(), st, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	compaction, ok := items[len(items)-1].Content.(domain.Compaction)
	if !ok || compaction.Status != "completed" || compaction.Summary != "compact summary" {
		t.Fatalf("last item = %#v", items[len(items)-1].Content)
	}
}

func TestCompactSessionRetriesACustomServerWithThinkingOff(t *testing.T) {
	t.Parallel()

	var requestBodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		requestBodies = append(requestBodies, string(body))
		// Like Qwen on a llama.cpp server: it writes the summary inside its
		// thinking unless the template is told not to think.
		if strings.Contains(string(body), `"enable_thinking":false`) {
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"## Goal\nsummary"}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"reasoning_content":"## Goal\nsummary written as thinking"}}]}`)
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{
		"test": {Kind: provider.ProviderKindCompatible, BaseURL: server.URL + "/v1", Timeout: time.Second},
	}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 200000})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	for idx := range 120 {
		appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: fmt.Sprintf("history %02d %s", idx, strings.Repeat("b", 700))})
	}
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Tools: []domain.ToolCall{completedFileReadToolCall("call_tail", "tail tool output")}})
	appendUserTimelineItem(t, st, chat.ID, "tail")

	client, err := provider.New("test", cfg.Providers["test"], nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := compactTestChat(t, engine, session, chat, client, "manual", "", nil); err != nil {
		t.Fatal(err)
	}
	if len(requestBodies) != 2 || strings.Contains(requestBodies[0], "enable_thinking") {
		t.Fatalf("expected a thinking request, then one with thinking off; got %d requests", len(requestBodies))
	}
}

// When the chat's own model compacts in the middle of a turn, the summary is
// asked for at the end of the request the turn would have sent next: same
// tools, same messages, one message from Koder appended. The provider has
// that prompt cached from the previous step, so only the new message is
// processed.
func TestAutoCompactionAppendsToTheChatsOwnRequest(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, string(body))
		n := len(requests)
		mu.Unlock()
		switch {
		case strings.Contains(string(body), sharedCompactionPreamble):
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"compact summary"}}],"usage":{"prompt_tokens":170010,"total_tokens":170020}}`))
		case n == 1:
			// The first step fills the context past the threshold.
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf hello\"}"}}]}}],"usage":{"prompt_tokens":170000,"total_tokens":170001}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Compaction.AutoAtPercent = 80
	cfg.Providers = map[string]config.Provider{"test": {BaseURL: server.URL + "/v1", Timeout: time.Second}}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "test", ModelID: "test-model", ContextWindow: 200000})
	cfg.Permissions.Profiles["default"] = config.PermissionProfile{
		Rules: []config.PermissionRule{{Tool: domain.ToolKindBash, Pattern: "*", Action: accesssettings.PermissionModeAllow}},
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionPermissionProfile(context.Background(), st, session.ID, "default"); err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	appendUserTimelineItem(t, st, chat.ID, "earlier work")
	appendAssistantTimelineItem(t, st, chat.ID, domain.AssistantMessage{Text: "earlier answer"})

	runLivePrompt(t, engine, session, chat, "say hello")

	mu.Lock()
	defer mu.Unlock()
	type request struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    json.RawMessage   `json:"tools"`
	}
	decode := func(body string) request {
		t.Helper()
		var req request
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatal(err)
		}
		return req
	}
	compactAt := -1
	for idx, body := range requests {
		if strings.Contains(body, sharedCompactionPreamble) {
			compactAt = idx
			break
		}
	}
	if compactAt != 1 {
		t.Fatalf("compaction request index = %d, want 1 (right after the first step); %d requests", compactAt, len(requests))
	}
	first, compaction := decode(requests[0]), decode(requests[1])
	if len(first.Tools) == 0 || string(first.Tools) != string(compaction.Tools) {
		t.Fatalf("compaction tools differ from the turn's:\n%s\n%s", first.Tools, compaction.Tools)
	}
	// The previous step's messages, then its tool call and result, then
	// Koder's request: nothing before it is changed.
	if len(compaction.Messages) != len(first.Messages)+3 {
		t.Fatalf("compaction request has %d messages, want %d", len(compaction.Messages), len(first.Messages)+3)
	}
	for idx, msg := range first.Messages {
		if string(msg) != string(compaction.Messages[idx]) {
			t.Fatalf("message %d differs:\n%s\n%s", idx, msg, compaction.Messages[idx])
		}
	}
	if last := string(compaction.Messages[len(compaction.Messages)-1]); !strings.Contains(last, `"role":"user"`) || !strings.Contains(last, "Summarize this coding session") {
		t.Fatalf("last compaction message = %s", last)
	}
	if final := requests[len(requests)-1]; !strings.Contains(final, "compact summary") || strings.Contains(final, "earlier answer") {
		t.Fatalf("request after compaction should use the summary:\n%s", final)
	}
}

// A chat keeps the memory index it started with, so its prompt stays cached,
// and hears about memories another chat or the user changed through a
// memory notification at the end of the conversation, once.
func TestRunningChatHearsAboutMemoryChangedElsewhere(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "question") {
			mu.Lock()
			requests = append(requests, string(body))
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"total_tokens":1}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{"test": {BaseURL: server.URL + "/v1", Timeout: time.Second}}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	engine := New(cfg, st, nil)
	memories := engine.Memory()
	if _, err := memories.Create(memory.Memory{Scope: memory.ScopeGlobal, Name: "time-zone", Description: "Danish local time for scheduling", Content: "CET"}, ""); err != nil {
		t.Fatal(err)
	}
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)

	runLivePrompt(t, engine, session, chat, "first question")
	// Another chat rewrites the memory between this chat's turns.
	updated, err := memories.Update(memory.Memory{Scope: memory.ScopeGlobal, Name: "time-zone", Description: "Europe/Copenhagen time zone", Content: "CET"}, "")
	if err != nil {
		t.Fatal(err)
	}
	memories.RecordWriter("another-chat", updated, "", false)
	runLivePrompt(t, engine, session, chat, "second question")
	runLivePrompt(t, engine, session, chat, "third question")

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("got %d chat requests, want 3", len(requests))
	}
	type request struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	var first, second, third request
	for i, target := range []*request{&first, &second, &third} {
		if err := json.Unmarshal([]byte(requests[i]), target); err != nil {
			t.Fatal(err)
		}
	}
	if first.Messages[0].Role != "system" || !strings.Contains(first.Messages[0].Content, "time-zone: Danish local time for scheduling") {
		t.Fatalf("first system message lacks the memory index:\n%s", first.Messages[0].Content)
	}
	if second.Messages[0].Content != first.Messages[0].Content || third.Messages[0].Content != first.Messages[0].Content {
		t.Fatal("the system message changed; the provider's cached prompt is lost")
	}
	notices := func(req request) int {
		n := 0
		for _, msg := range req.Messages {
			if strings.Contains(msg.Content, "updated global memory time-zone, now: Europe/Copenhagen time zone") {
				if !strings.Contains(msg.Content, `<notification source="memory">`) {
					t.Fatalf("memory change is not framed as a Koder notification:\n%s", msg.Content)
				}
				n++
			}
		}
		return n
	}
	if notices(first) != 0 || notices(second) != 1 || notices(third) != 1 {
		t.Fatalf("memory notifications per request = %d, %d, %d; want 0, 1, 1 (told once, then kept in history)", notices(first), notices(second), notices(third))
	}
}
