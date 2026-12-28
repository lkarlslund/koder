package modelruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lkarlslund/koder/internal/assets"
	"github.com/lkarlslund/koder/internal/attachment"
	chatpkg "github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/chatrole"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/environment"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/modeloverlay"
	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/reference"
	"github.com/lkarlslund/koder/internal/skills"
	"github.com/lkarlslund/koder/internal/tools"
)

func (r *Runtime) BuildConversationForTurn(_ context.Context, req chatpkg.TurnRequest) ([]provider.Message, error) {
	envelope, err := r.BuildPromptEnvelopeForTimeline(req.Session, req.Chat, req.Timeline, "", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	envelope.Instructions = append(envelope.Instructions, req.EphemeralInstructions...)
	return provider.SerializePromptEnvelope(envelope), nil
}

func (r *Runtime) BuildPromptEnvelopeForTimeline(session domain.Session, chat domain.Chat, timeline []domain.TimelineItem, prompt string, drafts []attachment.Draft, refs []reference.Draft, turnInstructions []provider.InstructionBlock) (provider.PromptEnvelope, error) {
	session.ProjectRoot = chat.WorkingDirectory(session)
	baseInstructions := r.BaseInstructionsForChat(session, chat)
	envelope := provider.PromptEnvelope{Instructions: baseInstructions}
	scope := r.newRenderScope(session, chat)
	segmentStart := 0
	for idx, item := range timeline {
		if compacted, ok := item.Content.(domain.Compaction); ok {
			if strings.TrimSpace(compacted.Summary) == "" {
				continue
			}
			if !ValidCompactionBoundary(timeline[segmentStart:idx], compacted.FirstKeptItemID) {
				continue
			}
			envelope.Instructions = baseInstructions
			envelope.Items = append(envelope.Items[:0], CompactedHistoryMessage(compacted.Summary))
			if segmentStart < idx {
				preserved, err := r.timelineMessagesForCompactionTail(scope, timeline[segmentStart:idx], compacted.FirstKeptItemID)
				if err != nil {
					return provider.PromptEnvelope{}, err
				}
				envelope.Items = append(envelope.Items, preserved...)
			}
			segmentStart = idx + 1
			continue
		}
		messages, err := r.conversationMessages(scope, item)
		if err != nil {
			return provider.PromptEnvelope{}, err
		}
		envelope.Items = append(envelope.Items, messages...)
	}
	envelope.Items = append(envelope.Items, previewTurnInstructionMessages(turnInstructions)...)
	if strings.TrimSpace(prompt) != "" || len(drafts) > 0 {
		msg, ok, err := r.previewUserMessage(session, prompt, drafts, refs)
		if err != nil {
			return provider.PromptEnvelope{}, err
		}
		if ok {
			envelope.Items = append(envelope.Items, msg)
		}
	}
	return envelope, nil
}

func (r *Runtime) EstimateContextTokensForTimeline(session domain.Session, chat domain.Chat, timeline []domain.TimelineItem) (int, error) {
	envelope, err := r.BuildPromptEnvelopeForTimeline(session, chat, timeline, "", nil, nil, nil)
	if err != nil {
		return 0, err
	}
	payload, err := json.Marshal(provider.SerializePromptEnvelope(envelope))
	if err != nil {
		return 0, err
	}
	if len(payload) == 0 {
		return 0, nil
	}
	return len(payload) / 4, nil
}

func previewTurnInstructionMessages(blocks []provider.InstructionBlock) []provider.Message {
	var out []provider.Message
	for _, block := range blocks {
		user, ok := chatpkg.TurnInstructionUserMessage(block)
		if !ok {
			continue
		}
		out = append(out, provider.Message{Role: provider.RoleUser, Content: user.Text})
	}
	return out
}

func (r *Runtime) timelineMessagesForCompactionTail(scope *renderScope, items []domain.TimelineItem, firstKeptItemID string) ([]provider.Message, error) {
	start := FirstKeptTimelineIndex(items, firstKeptItemID)
	if start < 0 {
		start = PreservedTimelineToolCallTailStart(items, r.CompactionKeepToolCalls())
	}
	if start >= len(items) {
		return nil, nil
	}
	out := make([]provider.Message, 0, len(items)-start)
	for _, item := range items[start:] {
		// Compaction items are envelope-boundary metadata, not conversation
		// messages. A canceled compaction can remain in the retained tail when a
		// later compaction completes, so ignore it while rebuilding that tail.
		if _, ok := item.Content.(domain.Compaction); ok {
			continue
		}
		messages, err := r.conversationMessages(scope, item)
		if err != nil {
			return nil, err
		}
		out = append(out, messages...)
	}
	return out, nil
}

func FirstKeptTimelineIndex(items []domain.TimelineItem, firstKeptItemID string) int {
	if strings.TrimSpace(firstKeptItemID) == "" {
		return -1
	}
	for idx, item := range items {
		if item.ID == firstKeptItemID {
			return idx
		}
	}
	return -1
}

func PreservedTimelineToolCallTailStart(items []domain.TimelineItem, keepCalls int) int {
	if keepCalls <= 0 || len(items) == 0 {
		return len(items)
	}
	remaining := keepCalls
	start := len(items)
	for idx := len(items) - 1; idx >= 0; idx-- {
		count := completedTimelineToolCallCount(items[idx])
		if count == 0 {
			continue
		}
		start = idx
		remaining -= count
		if remaining <= 0 {
			return idx
		}
	}
	return start
}

func completedTimelineToolCallCount(item domain.TimelineItem) int {
	message, ok := item.Content.(domain.AssistantMessage)
	if !ok {
		return 0
	}
	count := 0
	for _, tool := range message.Tools {
		if tool.Status == domain.ToolStatusDone || tool.Status == domain.ToolStatusErrored || tool.Status == domain.ToolStatusDenied || tool.Status == domain.ToolStatusCanceled {
			count++
		}
	}
	return count
}

// renderScope holds values shared by every timeline item in one prompt
// render, so rendering a long history computes them once instead of per item.
type renderScope struct {
	session          domain.Session
	chat             domain.Chat
	preserveThinking bool
	replay           string
	replayLoaded     bool
	localDefs        []provider.ToolDefinition
	localDefsLoaded  bool
}

// scopeReasoningReplay returns how preserved reasoning is serialized for the
// scope's chat, resolving the model overlay on first use.
func (r *Runtime) scopeReasoningReplay(scope *renderScope) string {
	if !scope.replayLoaded {
		scope.replay = r.reasoningReplay(scope.chat)
		scope.replayLoaded = true
	}
	return scope.replay
}

func (r *Runtime) newRenderScope(session domain.Session, chat domain.Chat) *renderScope {
	return &renderScope{session: session, chat: chat, preserveThinking: r.preserveThinkingEnabled(chat)}
}

// localDefinitions returns the local tool definitions MCP tool names must not
// collide with, building them on first use.
func (r *Runtime) localDefinitions(scope *renderScope) []provider.ToolDefinition {
	if !scope.localDefsLoaded {
		if r.tools != nil {
			scope.localDefs = tools.Definitions(r.tools.Runtime(scope.session, scope.chat))
		} else {
			scope.localDefs = tools.Definitions(tools.Runtime{})
		}
		scope.localDefsLoaded = true
	}
	return scope.localDefs
}

func (r *Runtime) ConversationMessagesForTimelineItem(session domain.Session, chat domain.Chat, item domain.TimelineItem, preserveThinking bool) ([]provider.Message, error) {
	return r.conversationMessages(&renderScope{session: session, chat: chat, preserveThinking: preserveThinking}, item)
}

func (r *Runtime) conversationMessages(scope *renderScope, item domain.TimelineItem) ([]provider.Message, error) {
	session, chat, preserveThinking := scope.session, scope.chat, scope.preserveThinking
	switch content := item.Content.(type) {
	case domain.UserMessage:
		parts := make([]domain.Part, 0, 1+len(content.Attachments)+len(content.References))
		if strings.TrimSpace(content.Text) != "" {
			parts = append(parts, domain.Part{Kind: domain.PartKindText, Payload: domain.TextPayload{Text: content.Text}})
		}
		for _, attachment := range content.Attachments {
			parts = append(parts, domain.Part{Kind: domain.PartKindAttachment, Payload: domain.AttachmentPayload(attachment)})
		}
		for _, ref := range content.References {
			parts = append(parts, domain.Part{Kind: domain.PartKindReference, Payload: domain.ReferencePayload(ref)})
		}
		msg, ok, err := r.userMessageWithContext(session, parts)
		if err != nil {
			return nil, err
		}
		if ok {
			if domain.IsNotificationSource(content.Source) {
				msg = wrapStructuredNotificationMessage(content.Source, msg)
			} else if userMessageIsSteer(content) {
				msg = wrapStructuredSteerMessage(msg)
			}
			return []provider.Message{msg}, nil
		}
		if strings.TrimSpace(content.Text) == "" {
			return nil, nil
		}
		text := content.Text
		if domain.IsNotificationSource(content.Source) {
			text = domain.NotificationMessageText(content.Source, text)
		} else if userMessageIsSteer(content) {
			text = steerUserMessageText(text)
		}
		return []provider.Message{{Role: provider.RoleUser, Content: text}}, nil
	case domain.AssistantMessage:
		var toolCalls []provider.ToolCall
		for _, tool := range content.Tools {
			if strings.TrimSpace(string(tool.ToolCallID)) == "" {
				return nil, fmt.Errorf("assistant item %s has tool call without id", item.ID)
			}
			req := tools.CanonicalRequest(tools.Request{
				Tool:       tool.Tool,
				ToolCallID: string(tool.ToolCallID),
				Args:       tool.Args,
			})
			toolCalls = append(toolCalls, r.providerToolCall(scope, req))
		}
		textChunks := []string{}
		reasoningChunks := []string{}
		if preserveThinking && content.Reasoning.ReplayText() != "" {
			reasoningChunks = append(reasoningChunks, content.Reasoning.ReplayText())
		}
		if strings.TrimSpace(content.Text) != "" {
			textChunks = append(textChunks, content.Text)
		}
		message := provider.Message{
			Role:      provider.RoleAssistant,
			Content:   strings.TrimSpace(strings.Join(textChunks, "\n\n")),
			ToolCalls: toolCalls,
		}
		// A reasoning-only assistant item is an interrupted response, not a valid
		// historical chat message. In particular, llama.cpp rejects an assistant
		// message that has reasoning_content but neither content nor tool_calls.
		if preserveThinking && len(reasoningChunks) > 0 && (message.Content != "" || len(message.ToolCalls) > 0) {
			message = provider.WithReasoningReplay(message, strings.Join(reasoningChunks, "\n\n"), r.scopeReasoningReplay(scope))
		}
		out := []provider.Message{message}
		if strings.TrimSpace(out[0].Content) == "" && len(out[0].ToolCalls) == 0 {
			out = out[:0]
		}
		for _, tool := range content.Tools {
			msg, ok := r.timelineToolResultMessage(chat, tool)
			if ok {
				out = append(out, msg)
			}
		}
		return out, nil
	case domain.Compaction:
		return nil, fmt.Errorf("compaction item %s must be handled at envelope boundary", item.ID)
	case domain.ToolExecution:
		body := ""
		if content.Result != nil {
			body = strings.TrimSpace(content.Result.Text)
		}
		if content.Error != nil {
			body = strings.TrimSpace(content.Error.Message)
		}
		if body == "" {
			return nil, nil
		}
		return []provider.Message{{Role: provider.RoleUser, Content: fmt.Sprintf("%s output:\n%s", content.Tool, body)}}, nil
	case domain.Notice:
		return nil, nil
	case domain.LintMessage:
		body := strings.TrimSpace(content.Text)
		if body == "" {
			return nil, nil
		}
		return []provider.Message{{Role: provider.RoleUser, Content: "Post-edit diagnostics:\n" + body}}, nil
	default:
		return nil, fmt.Errorf("unsupported timeline item %s content %T", item.ID, item.Content)
	}
}

func (r *Runtime) providerToolCall(scope *renderScope, req tools.Request) provider.ToolCall {
	if req.Tool != domain.ToolKindMCP || r.mcp == nil {
		return tools.ToolCall(req)
	}
	serverID := strings.TrimSpace(req.Args["server"])
	toolName := strings.TrimSpace(req.Args["tool"])
	exposedName, ok := r.mcp.ExposedToolName(serverID, toolName, r.localDefinitions(scope))
	rawArgs := strings.TrimSpace(req.Args["arguments_raw"])
	if rawArgs == "" {
		rawArgs = "{}"
	}
	if req.Args["via"] == tools.ToolCallVia {
		// Replay the call as the model made it, through tool_call.
		if !ok {
			exposedName = toolName
		}
		if !json.Valid([]byte(rawArgs)) {
			rawArgs = "{}"
		}
		bridge, _ := json.Marshal(struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}{exposedName, json.RawMessage(rawArgs)})
		return provider.ToolCall{ID: req.ToolCallID, Type: "function", Function: provider.FunctionCall{Name: tools.ToolCallName, Arguments: string(bridge)}}
	}
	if !ok {
		return tools.ToolCall(req)
	}
	return provider.ToolCall{
		ID:   req.ToolCallID,
		Type: "function",
		Function: provider.FunctionCall{
			Name:      exposedName,
			Arguments: rawArgs,
		},
	}
}

func userMessageIsSteer(msg domain.UserMessage) bool {
	return msg.Delivery == domain.QueuedInputDeliveryTurnBoundary
}

func steerUserMessageText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	return "User steering update:\n" +
		"<user_input>\n" + text + "\n</user_input>\n\n" +
		"Apply this update to the active turn before choosing the next action."
}

func wrapStructuredNotificationMessage(source string, msg provider.Message) provider.Message {
	if strings.TrimSpace(msg.Content) != "" {
		msg.Content = domain.NotificationMessageText(source, msg.Content)
	}
	if len(msg.ContentParts) > 0 {
		wrapped := make([]provider.ContentPart, 0, len(msg.ContentParts)+2)
		wrapped = append(wrapped, provider.TextPart(domain.NotificationOpening(source)))
		wrapped = append(wrapped, msg.ContentParts...)
		wrapped = append(wrapped, provider.TextPart("\n</notification>"))
		msg.ContentParts = wrapped
	}
	return msg
}

func wrapStructuredSteerMessage(msg provider.Message) provider.Message {
	if strings.TrimSpace(msg.Content) != "" {
		msg.Content = steerUserMessageText(msg.Content)
	}
	if len(msg.ContentParts) > 0 {
		wrapped := make([]provider.ContentPart, 0, len(msg.ContentParts)+2)
		wrapped = append(wrapped, provider.TextPart("User steering update:\n"))
		wrapped = append(wrapped, msg.ContentParts...)
		wrapped = append(wrapped, provider.TextPart("\n\nApply this update to the active turn before choosing the next action."))
		msg.ContentParts = wrapped
	}
	return msg
}

func (r *Runtime) timelineToolResultMessage(chat domain.Chat, tool domain.ToolCall) (provider.Message, bool) {
	if tool.Result == nil && tool.Error == nil {
		return provider.Message{}, false
	}
	status := domain.ToolResultStatusOK
	text := ""
	diff := ""
	var data any
	if tool.Result != nil {
		status = tool.Result.Status
		text = tool.Result.Text
		diff = tool.Result.Diff
		data = tool.Result.Data
	}
	if tool.Error != nil {
		status = domain.ToolResultStatusError
		text = tool.Error.Message
		data = tools.ErrorStoredResult{Message: tool.Error.Message}
	}
	part := domain.Part{
		Kind: domain.PartKindToolOutput,
		Payload: domain.ToolOutputPayload{
			Tool:       tool.Tool,
			ToolCallID: string(tool.ToolCallID),
			Args:       tool.Args,
			Status:     status,
			Text:       text,
			Diff:       diff,
			Result:     data,
		},
	}
	part.Body = part.Text()
	if imageMsg, ok := r.toolImageMessage(chat, part, string(tool.ToolCallID), text); ok {
		return imageMsg, true
	}
	body := strings.TrimSpace(part.Text())
	if formatted, ok := tools.ModelTextForPart(part, diff); ok {
		body = strings.TrimSpace(formatted)
	} else if diff != "" {
		if body != "" {
			body += "\n\nDiff:\n" + diff
		} else {
			body = "Diff:\n" + diff
		}
	}
	body = modelToolResultBody(tool, status, body)
	body = tools.CapModelResult(body, r.toolResultLimitBytes(chat))
	return provider.Message{Role: provider.RoleTool, Content: body, ToolCallID: string(tool.ToolCallID)}, true
}

// modelToolResultBody frames a failed tool result as facts: status, tool and
// arguments, then the error. Qwen-style templates render tool results inside a
// user turn, so instructions here read as a new user message; how to react to
// a failed call is part of the system prompt instead.
// toolResultLimitBytes depends only on the chat's model, so a result renders
// the same on every turn and the prompt cache keeps matching.
func (r *Runtime) toolResultLimitBytes(chat domain.Chat) int {
	contextWindow := 0
	if r.settings != nil {
		if model, err := r.settings.Model(chat); err == nil {
			contextWindow = model.ContextWindow
		}
	}
	return tools.ModelResultLimitBytes(contextWindow)
}

func modelToolResultBody(tool domain.ToolCall, status domain.ToolResultStatus, body string) string {
	body = strings.TrimSpace(body)
	var state string
	switch {
	case tool.Status == domain.ToolStatusCanceled:
		state = "canceled"
	case status == domain.ToolResultStatusDenied:
		state = "denied"
	case status == domain.ToolResultStatusError:
		state = "error"
	default:
		return body
	}
	lines := []string{"status: " + state}
	if tool.Tool != "" {
		lines = append(lines, "tool: "+tool.Tool.String())
	}
	if args := strings.TrimSpace((tools.Request{Tool: tool.Tool, Args: tool.Args}).ArgumentsJSON()); args != "" && args != "{}" {
		lines = append(lines, "arguments: "+args)
	}
	if body != "" {
		label := "error:"
		if state != "error" {
			label = "detail:"
		}
		lines = append(lines, label, body)
	}
	return strings.Join(lines, "\n")
}

func (r *Runtime) BaseInstructionsForChat(session domain.Session, chat domain.Chat) []provider.InstructionBlock {
	session.ProjectRoot = chat.WorkingDirectory(session)
	instructions := []provider.InstructionBlock{{
		Kind: provider.InstructionKindBaseSystem,
		Text: r.systemPrompt(),
	}, {
		Kind: provider.InstructionKindEnvironment,
		Text: r.sessionEnvironmentPrompt(session),
	}}

	if roleText := strings.TrimSpace(chatrole.SystemPromptForChat(chat)); roleText != "" {
		instructions = append(instructions, provider.InstructionBlock{
			Kind: provider.InstructionKindProjectInstructions,
			Text: roleText,
		})
	}
	if agentsText := strings.TrimSpace(session.AgentsResolved); agentsText != "" {
		instructions = append(instructions, provider.InstructionBlock{
			Kind: provider.InstructionKindProjectInstructions,
			Text: "Resolved project AGENTS.md instructions:\n" + agentsText,
		})
	}
	if skillText := strings.TrimSpace(skills.PromptContextWithOptions(sessionProjectRoot(session), skills.OptionsFromConfig(r.cfg))); skillText != "" {
		instructions = append(instructions, provider.InstructionBlock{
			Kind: provider.InstructionKindSkills,
			Text: skillText,
		})
	}
	if memoryText := r.memoryInstructions(session, chat); memoryText != "" {
		instructions = append(instructions, provider.InstructionBlock{
			Kind: provider.InstructionKindMemory,
			Text: memoryText,
		})
	}
	return instructions
}

// memoryInstructions returns the memory index for a chat. It is read once
// per chat and then kept, in the store too so a restart keeps it, so
// memories written during the chat do not change its instructions and break
// the provider's prompt cache; the memory tool shows the live state.
func (r *Runtime) memoryInstructions(session domain.Session, chat domain.Chat) string {
	store := r.tools.Memory()
	if store == nil {
		return ""
	}
	r.memoryMu.Lock()
	defer r.memoryMu.Unlock()
	if known, ok := r.memoryIndex[chat.ID]; ok && chat.ID != "" {
		return known.index
	}
	if r.memoryIndex == nil {
		r.memoryIndex = map[id.ID]*chatMemory{}
	}
	if pinned, ok := r.loadPinnedMemory(chat.ID); ok {
		r.memoryIndex[chat.ID] = pinned
		return pinned.index
	}
	root := sessionProjectRoot(session)
	generation := store.Generation()
	text := store.Instructions(root)
	if chat.ID != "" {
		pinned := &chatMemory{index: text, known: store.Snapshot(root), generation: generation}
		r.memoryIndex[chat.ID] = pinned
		r.savePinnedMemory(chat.ID, pinned)
	}
	return text
}

// MemoryChangeNotice describes how memory changed since the chat last
// heard: added, deleted or updated memories, by another chat or by hand.
// The chat's instructions keep their memory index, so the prompt cache
// stays valid; the notice goes at the end of the conversation instead. It
// is empty when nothing changed or the chat has no memory index yet.
func (r *Runtime) MemoryChangeNotice(session domain.Session, chat domain.Chat) string {
	if r == nil || r.tools == nil || chat.ID == "" {
		return ""
	}
	store := r.tools.Memory()
	if store == nil {
		return ""
	}
	r.memoryMu.Lock()
	defer r.memoryMu.Unlock()
	known, ok := r.memoryIndex[chat.ID]
	if !ok {
		if known, ok = r.loadPinnedMemory(chat.ID); !ok {
			return ""
		}
		if r.memoryIndex == nil {
			r.memoryIndex = map[id.ID]*chatMemory{}
		}
		r.memoryIndex[chat.ID] = known
	}
	generation := store.Generation()
	if store.Watching() && generation == known.generation {
		return ""
	}
	session.ProjectRoot = chat.WorkingDirectory(session)
	now := store.Snapshot(sessionProjectRoot(session))
	notice := store.ChangeNotice(known.known, now, string(chat.ID))
	changed := !maps.Equal(known.known, now)
	known.known, known.generation = now, generation
	if changed {
		r.savePinnedMemory(chat.ID, known)
	}
	return notice
}

// ForgetMemoryIndex drops a chat's kept memory index, so its next request
// carries the current one. Compaction calls it, since the request after a
// compaction starts a new prompt anyway, and so does deleting the chat.
func (r *Runtime) ForgetMemoryIndex(chatID id.ID) {
	if r == nil {
		return
	}
	r.memoryMu.Lock()
	defer r.memoryMu.Unlock()
	delete(r.memoryIndex, chatID)
	r.deletePinnedMemory(chatID)
}

func CompactedHistoryMessage(summary string) provider.Message {
	return provider.Message{
		Role: provider.RoleUser,
		Content: strings.TrimSpace(
			"Compacted session summary for continuation:\n" +
				summary +
				"\n\nUse this summary as replacement history for the earlier conversation. Continue the task from the preserved context instead of restarting.",
		),
	}
}

func (r *Runtime) previewUserMessage(session domain.Session, prompt string, drafts []attachment.Draft, refs []reference.Draft) (provider.Message, bool, error) {
	parts := make([]domain.Part, 0, len(drafts)+len(refs)+1)
	if strings.TrimSpace(prompt) != "" {
		parts = append(parts, domain.Part{Kind: domain.PartKindText, Payload: domain.TextPayload{Text: prompt}})
	}
	for _, draft := range drafts {
		parts = append(parts, domain.Part{
			Kind: domain.PartKindAttachment,
			Payload: domain.AttachmentPayload{
				ID: draft.ID, Name: draft.Name, MIME: draft.MIME, Path: draft.Path, Size: draft.Size, Source: draft.Source, Original: draft.Original,
			},
		})
	}
	for _, ref := range refs {
		parts = append(parts, domain.Part{
			Kind: domain.PartKindReference,
			Payload: domain.ReferencePayload{
				Kind: string(ref.Kind), Path: ref.Path, Display: ref.Display, Start: ref.Start, End: ref.End,
			},
		})
	}
	if msg, ok, err := r.userMessageWithContext(session, parts); ok || err != nil {
		return msg, ok, err
	}
	if len(parts) == 0 {
		return provider.Message{}, false, nil
	}
	return provider.Message{Role: provider.RoleUser, Content: strings.TrimSpace(prompt)}, true, nil
}

func (r *Runtime) userMessageWithContext(session domain.Session, parts []domain.Part) (provider.Message, bool, error) {
	contentParts := make([]provider.ContentPart, 0, len(parts)+1)
	imageParts := make([]provider.ContentPart, 0, len(parts))
	attachmentTextParts := make([]provider.ContentPart, 0, len(parts))
	var prompt string
	var refs []reference.Metadata
	var hasStructured bool
	for _, part := range parts {
		switch part.Kind {
		case domain.PartKindText:
			if text := strings.TrimSpace(part.Text()); text != "" {
				prompt = part.Text()
			}
		case domain.PartKindReference:
			hasStructured = true
			if payload, ok := part.Payload.(domain.ReferencePayload); ok {
				refs = append(refs, reference.Metadata{
					Kind: reference.Kind(payload.Kind), Path: payload.Path, Display: payload.Display, Start: payload.Start, End: payload.End,
				})
			}
		case domain.PartKindAttachment:
			hasStructured = true
			payload, ok := part.Payload.(domain.AttachmentPayload)
			if !ok {
				return provider.Message{}, false, fmt.Errorf("attachment part has %T payload", part.Payload)
			}
			meta := attachment.Metadata{
				ID: payload.ID, Name: payload.Name, MIME: payload.MIME, Path: payload.Path, Size: payload.Size, Source: payload.Source, Original: payload.Original,
			}
			switch attachment.ClassifyMIME(meta.MIME) {
			case attachment.KindText:
				body, err := r.files.ReadText(meta)
				if err != nil {
					return provider.Message{}, false, err
				}
				attachmentTextParts = append(attachmentTextParts, provider.TextPart("Attached file "+meta.Name+":\n"+body))
			case attachment.KindImage:
				data, err := r.files.ReadBytes(meta)
				if err != nil {
					return provider.Message{}, false, err
				}
				imageParts = append(imageParts, provider.ImagePart(meta.MIME, data))
			default:
				return provider.Message{}, false, fmt.Errorf("unsupported attachment in conversation: %s", meta.MIME)
			}
		}
	}
	contentParts = append(contentParts, imageParts...)
	if len(refs) > 0 {
		slices.SortFunc(refs, func(a, b reference.Metadata) int {
			if a.Start != b.Start {
				return a.Start - b.Start
			}
			if a.End != b.End {
				return a.End - b.End
			}
			return strings.Compare(a.Path, b.Path)
		})
		cursor := 0
		for _, ref := range refs {
			start := max(0, min(ref.Start, len(prompt)))
			end := max(start, min(ref.End, len(prompt)))
			if start > cursor {
				contentParts = append(contentParts, provider.TextPart(prompt[cursor:start]))
			}
			resolved, err := ResolveReference(session, ref)
			if err != nil {
				return provider.Message{}, false, err
			}
			contentParts = append(contentParts, provider.TextPart(resolved))
			cursor = end
		}
		if cursor < len(prompt) {
			contentParts = append(contentParts, provider.TextPart(prompt[cursor:]))
		}
	} else if strings.TrimSpace(prompt) != "" {
		contentParts = append(contentParts, provider.TextPart(prompt))
	}
	contentParts = append(contentParts, attachmentTextParts...)
	if !hasStructured {
		return provider.Message{}, false, nil
	}
	message := provider.Message{Role: provider.RoleUser, ContentParts: contentParts}
	if len(contentParts) == 0 && strings.TrimSpace(prompt) != "" {
		message.Content = prompt
	}
	return message, true, nil
}

func ResolveReference(session domain.Session, meta reference.Metadata) (string, error) {
	root := sessionProjectRoot(session)
	switch meta.Kind {
	case reference.KindFile:
		return reference.ResolveFile(root, meta)
	case reference.KindDirectory:
		return reference.ResolveDirectory(root, meta)
	default:
		return "", fmt.Errorf("unsupported reference kind %q", meta.Kind)
	}
}

func (r *Runtime) toolImageMessage(chat domain.Chat, part domain.Part, toolCallID string, body string) (provider.Message, bool) {
	image, ok := tools.ModelImageForPart(part)
	if !ok || !r.chatSupportsImageAttachments(chat) {
		return provider.Message{}, false
	}
	if len(image.Data) > 0 {
		data, mimeType, err := attachment.PrepareImage(image.Data)
		if err != nil {
			return provider.Message{}, false
		}
		return toolMessageWithImage(toolCallID, body, mimeType, data), true
	}
	sourcePath := image.SourcePath
	if sourcePath == "" && image.Attachment != nil && r.files != nil {
		sourcePath, _ = r.files.SessionFile(id.ID(image.SessionID), image.Attachment.ID)
	}
	if sourcePath == "" || image.MIMEType == "" {
		return provider.Message{}, false
	}
	data, mimeType, err := attachment.LoadImage(sourcePath)
	if err != nil || len(data) == 0 {
		return provider.Message{}, false
	}
	return toolMessageWithImage(toolCallID, body, mimeType, data), true
}

func toolMessageWithImage(toolCallID, body, mimeType string, data []byte) provider.Message {
	contentParts := make([]provider.ContentPart, 0, 2)
	if strings.TrimSpace(body) != "" {
		contentParts = append(contentParts, provider.TextPart(body))
	}
	contentParts = append(contentParts, provider.ImagePart(mimeType, data))
	return provider.Message{Role: provider.RoleTool, ContentParts: contentParts, ToolCallID: toolCallID}
}

func (r *Runtime) chatSupportsImageAttachments(chat domain.Chat) bool {
	providerID, modelID, err := resolvedChatModel(r.cfg, chat)
	if err != nil {
		return false
	}
	providerCfg, _ := r.cfg.Provider(providerID)
	supported, err := r.caps.SupportsAttachment(providerID, providerCfg, modelID, attachment.KindImage)
	return err == nil && supported
}

func (r *Runtime) preserveThinkingEnabled(chat domain.Chat) bool {
	model, err := r.settings.Model(chat)
	if err != nil {
		return false
	}
	return provider.PreserveThinkingEnabled(model.Provider, model.Model, r.modelOverlays)
}

func (r *Runtime) reasoningReplay(chat domain.Chat) string {
	model, err := r.settings.Model(chat)
	if err != nil {
		return modeloverlay.ReasoningReplayTagThink
	}
	return provider.ReasoningReplay(model.Provider, model.Model, r.modelOverlays)
}

func (r *Runtime) CompactionKeepToolCalls() int {
	return config.NormalizeCompactionKeepToolCalls(r.settings.Snapshot().Compaction.KeepToolCalls)
}

func ValidCompactionBoundary(items []domain.TimelineItem, firstKeptItemID string) bool {
	if strings.TrimSpace(firstKeptItemID) == "" {
		return true
	}
	return FirstKeptTimelineIndex(items, firstKeptItemID) >= 0
}

func (r *Runtime) systemPrompt() string {
	return ManagedPrompt(r.cfg.ManagedAssetsDir(), "system-prompt.md")
}

// ManagedPrompt returns the user's managed copy of a prompt asset, or the
// embedded default when there is none. The managed file is re-read only when
// its size or modification time changes, so edits still apply on the next
// model step.
func ManagedPrompt(root string, name string) string {
	if root = strings.TrimSpace(root); root != "" {
		if text, ok := managedPrompts.read(filepath.Join(root, name)); ok {
			return text
		}
	}
	data, err := assets.DefaultContent(name)
	if err != nil {
		panic(err)
	}
	return strings.TrimSpace(string(data))
}

func (r *Runtime) sessionEnvironmentPrompt(session domain.Session) string {
	r.envMu.Lock()
	defer r.envMu.Unlock()
	if r.envCache == nil {
		r.envCache = map[string]string{}
	}
	key := string(session.ID)
	if text := r.envCache[key]; text != "" {
		return text
	}
	text := environment.Prompt(sessionProjectRoot(session))
	r.envCache[key] = text
	return text
}

func sessionProjectRoot(session domain.Session) string {
	return strings.TrimSpace(session.ProjectRoot)
}

var managedPrompts = &promptFileCache{entries: map[string]promptFile{}}

type promptFile struct {
	size    int64
	modTime time.Time
	text    string
}

type promptFileCache struct {
	mu      sync.Mutex
	entries map[string]promptFile
}

func (c *promptFileCache) read(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[path]; ok && entry.size == info.Size() && entry.modTime.Equal(info.ModTime()) {
		return entry.text, true
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	text := strings.TrimSpace(string(data))
	c.entries[path] = promptFile{size: info.Size(), modTime: info.ModTime(), text: text}
	return text, true
}
