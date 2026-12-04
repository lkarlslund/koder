package chat

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lkarlslund/koder/internal/accesssettings"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/permissionprofile"
	"github.com/lkarlslund/koder/internal/tools"
)

const permissionTestToolID tools.ID = "test_permission_counter"

type permissionTestTool struct{}

var permissionTestCalls atomic.Int32

func init() {
	tools.Register(permissionTestTool{}, tools.ToolSpec{Title: "Permission test", ExposeToLLM: false})
}

func (permissionTestTool) ID() tools.ID             { return permissionTestToolID }
func (permissionTestTool) BypassesPermission() bool { return false }
func (permissionTestTool) NormalizeArgs(args map[string]string) (map[string]string, error) {
	return args, nil
}
func (permissionTestTool) Preview(req tools.Request) string { return "send " + req.Args["path"] }
func (permissionTestTool) Call(context.Context, tools.Options) (tools.Result, error) {
	permissionTestCalls.Add(1)
	return tools.Result{Text: "sent"}, nil
}

// permissionTestService decides by the call's "path" argument.
type permissionTestService struct{}

func (permissionTestService) ToolPermission(_ context.Context, _ *Chat, req tools.Request) permissionprofile.Decision {
	switch req.Args["path"] {
	case "ask":
		return permissionprofile.Decision{Mode: accesssettings.PermissionModeAsk, Reason: "test asks"}
	case "deny":
		return permissionprofile.Decision{Mode: accesssettings.PermissionModeDeny, Reason: "test denies"}
	default:
		return permissionprofile.Decision{Mode: accesssettings.PermissionModeAllow}
	}
}

func loadPermissionTestChat(t *testing.T) *Chat {
	t.Helper()
	st := openTestStore(t)
	session, chatRecord, _ := createSessionWithPlan(t, st)
	rt, err := Load(context.Background(), session, chatRecord, Deps{
		Store:       st,
		Runtime:     cancelTestRuntime{runtime: tools.Runtime{SessionID: session.ID, ChatID: chatRecord.ID}},
		Permissions: permissionTestService{},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	return rt
}

func permissionTestRequest(id, path string) tools.Request {
	return tools.Request{Tool: permissionTestToolID, ToolCallID: id, Args: map[string]string{"path": path}}
}

func appendPermissionTestCalls(t *testing.T, rt *Chat, reqs ...tools.Request) {
	t.Helper()
	if _, err := rt.AppendAssistantToolRequests(context.Background(), domain.TimelineItem{}, reqs, "", domain.ReasoningContent{}, domain.Usage{}, domain.ModelPerformance{}); err != nil {
		t.Fatal(err)
	}
}

func permissionTestCall(t *testing.T, rt *Chat, id string) domain.ToolCall {
	t.Helper()
	timeline := rt.SnapshotTimeline()
	for idx := len(timeline) - 1; idx >= 0; idx-- {
		if assistant, ok := timeline[idx].Content.(domain.AssistantMessage); ok {
			if call := assistant.ToolByID(domain.ToolCallID(id)); call != nil {
				return *call
			}
		}
	}
	t.Fatalf("tool call %s not found", id)
	return domain.ToolCall{}
}

func drainEvents(out chan domain.Event) []domain.Event {
	var events []domain.Event
	for {
		select {
		case evt := <-out:
			events = append(events, evt)
		default:
			return events
		}
	}
}

// An "ask" decision parks the call for approval without running it; once the
// user approves it, the next run goes through.
func TestToolPermissionAskParksCallUntilApproved(t *testing.T) {
	rt := loadPermissionTestChat(t)
	req := permissionTestRequest("call_ask", "ask")
	appendPermissionTestCalls(t, rt, req)
	before := permissionTestCalls.Load()

	out := make(chan domain.Event, 16)
	waiting, err := rt.RunToolCalls(context.Background(), []tools.Request{req}, out)
	if err != nil {
		t.Fatal(err)
	}
	if !waiting {
		t.Fatal("expected the turn to wait for approval")
	}
	if got := permissionTestCalls.Load(); got != before {
		t.Fatalf("tool ran %d times before approval", got-before)
	}
	if call := permissionTestCall(t, rt, "call_ask"); call.Status != domain.ToolStatusAwaitingApproval {
		t.Fatalf("status = %s, want awaiting_approval", call.Status)
	}
	events := drainEvents(out)
	if len(events) != 1 || events[0].Kind != domain.EventKindApprovalAsk || !strings.Contains(events[0].Text, "send ask") {
		t.Fatalf("unexpected events: %#v", events)
	}
	if !rt.HasPendingApprovals() {
		t.Fatal("approval missing from the pending list")
	}

	rt.MarkApprovedOnce("call_ask")
	waiting, err = rt.RunToolCalls(context.Background(), []tools.Request{req}, make(chan domain.Event, 16))
	if err != nil || waiting {
		t.Fatalf("approved run: waiting=%v err=%v", waiting, err)
	}
	if got := permissionTestCalls.Load(); got != before+1 {
		t.Fatalf("tool ran %d times after approval, want 1", got-before)
	}
	if call := permissionTestCall(t, rt, "call_ask"); call.Status != domain.ToolStatusDone {
		t.Fatalf("status after approval = %s, want done", call.Status)
	}
	if rt.HasPendingApprovals() {
		t.Fatal("approval still pending after the call ran")
	}

	// The one-time approval is spent: a rerun asks again.
	if waiting, _ := rt.RunToolCalls(context.Background(), []tools.Request{req}, make(chan domain.Event, 16)); !waiting {
		t.Fatal("approval was reused for a second run")
	}
}

func TestToolPermissionDenyRefusesWithReason(t *testing.T) {
	rt := loadPermissionTestChat(t)
	req := permissionTestRequest("call_deny", "deny")
	appendPermissionTestCalls(t, rt, req)
	before := permissionTestCalls.Load()

	waiting, err := rt.RunToolCalls(context.Background(), []tools.Request{req}, make(chan domain.Event, 16))
	if err != nil || waiting {
		t.Fatalf("waiting=%v err=%v", waiting, err)
	}
	if got := permissionTestCalls.Load(); got != before {
		t.Fatal("denied tool ran")
	}
	call := permissionTestCall(t, rt, "call_deny")
	if call.Status != domain.ToolStatusDenied {
		t.Fatalf("status = %s, want denied", call.Status)
	}
	if call.Result == nil || !strings.Contains(call.Result.Text, "test denies") {
		t.Fatalf("denial lacks the reason: %#v", call.Result)
	}
}

// In one reply, allowed calls run while another waits; the approval request
// is sent after the allowed call's result.
func TestToolPermissionMixedBatch(t *testing.T) {
	rt := loadPermissionTestChat(t)
	allowed := permissionTestRequest("call_allowed", "ok")
	asked := permissionTestRequest("call_asked", "ask")
	appendPermissionTestCalls(t, rt, allowed, asked)
	before := permissionTestCalls.Load()

	out := make(chan domain.Event, 16)
	waiting, err := rt.RunToolCalls(context.Background(), []tools.Request{allowed, asked}, out)
	if err != nil || !waiting {
		t.Fatalf("waiting=%v err=%v", waiting, err)
	}
	if got := permissionTestCalls.Load(); got != before+1 {
		t.Fatalf("tool ran %d times, want 1", got-before)
	}
	if call := permissionTestCall(t, rt, "call_allowed"); call.Status != domain.ToolStatusDone {
		t.Fatalf("allowed call status = %s", call.Status)
	}
	if call := permissionTestCall(t, rt, "call_asked"); call.Status != domain.ToolStatusAwaitingApproval {
		t.Fatalf("asked call status = %s", call.Status)
	}
	events := drainEvents(out)
	if len(events) == 0 || events[len(events)-1].Kind != domain.EventKindApprovalAsk {
		t.Fatalf("approval request is not the last event: %#v", events)
	}
}
