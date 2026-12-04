package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/accesssettings"
	"github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/permissionprofile"
	"github.com/lkarlslund/koder/internal/provider"
)

// permissionModelServer asks to write note.txt after every user message and
// says "done" after every tool result.
func permissionModelServer(t *testing.T) *httptest.Server {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "tool" {
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"done"},"finish_reason":"stop"}],"usage":{"total_tokens":2}}`)
			return
		}
		id := fmt.Sprintf("write-%d", calls.Add(1))
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":%q,"type":"function","function":{"name":"file_write","arguments":%q}}]},"finish_reason":"tool_calls"}],"usage":{"total_tokens":2}}`,
			id, `{"path":"note.txt","content":"hi"}`)
	}))
	t.Cleanup(server.Close)
	return server
}

func newPermissionTestController(t *testing.T) (*Controller, Selection, string) {
	t.Helper()
	server := permissionModelServer(t)
	ctrl, _ := newPersistentTestControllerWithConfig(t, func(cfg *config.Config) {
		cfg.Providers = map[string]config.Provider{
			"test": {Kind: provider.ProviderKindCompatible, BaseURL: server.URL + "/v1", Timeout: 5 * time.Second},
		}
		cfg.ToolPermissions = permissionprofile.ToolPolicy{Rules: []permissionprofile.ToolRule{
			{Tool: "file_write", Action: accesssettings.PermissionModeAsk},
		}}
	})
	selection := controllerSelection(ctrl)
	state, err := ctrl.StateForSelection(context.Background(), selection)
	if err != nil {
		t.Fatal(err)
	}
	return ctrl, selection, state.Session.ProjectRoot
}

// waitPendingApproval returns the tool call id of the chat's one pending approval.
func waitPendingApproval(t *testing.T, ctrl *Controller, selection Selection) string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		state, err := ctrl.StateForSelection(context.Background(), selection)
		if err == nil && len(state.Snapshot.Approvals) == 1 && state.Snapshot.Status == chat.StatusWaitingApproval {
			return state.Snapshot.Approvals[0].ToolCallID
		}
		if time.Now().After(deadline) {
			t.Fatalf("no pending approval: status=%v approvals=%d err=%v", state.Snapshot.Status, len(state.Snapshot.Approvals), err)
		}
	}
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was not written", path)
		}
	}
}

// "Always allow" runs the call and saves an allow rule for exactly that
// call to the config file.
func TestApproveAlwaysSavesRuleAndRunsCall(t *testing.T) {
	ctrl, selection, root := newPermissionTestController(t)
	ctx := context.Background()
	note := filepath.Join(root, "note.txt")

	if err := ctrl.SendPromptWithKindSelection(ctx, selection, chat.QueueKindUser, "Write the note", nil); err != nil {
		t.Fatal(err)
	}
	callID := waitPendingApproval(t, ctrl, selection)
	if _, err := os.Stat(note); err == nil {
		t.Fatal("the file was written before approval")
	}

	if err := ctrl.ApproveForSelection(ctx, selection, callID, ApprovalAlways); err != nil {
		t.Fatal(err)
	}
	waitFile(t, note)
	waitChatIdle(t, ctrl, selection)

	ctrl.mu.Lock()
	rules := ctrl.cfg.ToolPermissions.Rules
	path := ctrl.cfg.Path()
	ctrl.mu.Unlock()
	want := permissionprofile.ToolRule{Tool: "file_write", Pattern: "note.txt", Action: accesssettings.PermissionModeAllow}
	if len(rules) != 2 || rules[1] != want {
		t.Fatalf("saved rules = %#v, want the ask rule plus %#v", rules, want)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "note.txt") {
		t.Fatalf("rule not saved to %s:\n%s", path, saved)
	}

	// The same call no longer asks.
	if err := ctrl.SendPromptWithKindSelection(ctx, selection, chat.QueueKindUser, "Again", nil); err != nil {
		t.Fatal(err)
	}
	waitChatIdle(t, ctrl, selection)
	if state, _ := ctrl.StateForSelection(ctx, selection); len(state.Snapshot.Approvals) != 0 {
		t.Fatalf("the saved rule did not apply: %d approvals pending", len(state.Snapshot.Approvals))
	}
}

// "Allow for this session" runs the call and stops the same call from
// asking again in the session, without touching the saved permissions.
func TestApproveForSessionGrantsTheSessionOnly(t *testing.T) {
	ctrl, selection, root := newPermissionTestController(t)
	ctx := context.Background()

	if err := ctrl.SendPromptWithKindSelection(ctx, selection, chat.QueueKindUser, "Write the note", nil); err != nil {
		t.Fatal(err)
	}
	callID := waitPendingApproval(t, ctrl, selection)
	if err := ctrl.ApproveForSelection(ctx, selection, callID, ApprovalSession); err != nil {
		t.Fatal(err)
	}
	waitFile(t, filepath.Join(root, "note.txt"))
	waitChatIdle(t, ctrl, selection)

	state, err := ctrl.StateForSelection(ctx, selection)
	if err != nil {
		t.Fatal(err)
	}
	if rules := state.Session.PermissionRules; len(rules) != 1 || rules[0].Tool != "file_write" || rules[0].Pattern != "note.txt" {
		t.Fatalf("session rules = %#v", rules)
	}
	ctrl.mu.Lock()
	saved := len(ctrl.cfg.ToolPermissions.Rules)
	ctrl.mu.Unlock()
	if saved != 1 {
		t.Fatalf("a session approval changed the saved permissions: %d rules", saved)
	}

	if err := ctrl.SendPromptWithKindSelection(ctx, selection, chat.QueueKindUser, "Again", nil); err != nil {
		t.Fatal(err)
	}
	waitChatIdle(t, ctrl, selection)
	if state, _ := ctrl.StateForSelection(ctx, selection); len(state.Snapshot.Approvals) != 0 {
		t.Fatalf("the session grant did not apply: %d approvals pending", len(state.Snapshot.Approvals))
	}
}

// "Always deny" refuses the call and saves a deny rule.
func TestDenyAlwaysSavesDenyRule(t *testing.T) {
	ctrl, selection, root := newPermissionTestController(t)
	ctx := context.Background()

	if err := ctrl.SendPromptWithKindSelection(ctx, selection, chat.QueueKindUser, "Write the note", nil); err != nil {
		t.Fatal(err)
	}
	callID := waitPendingApproval(t, ctrl, selection)
	if err := ctrl.DenyForSelection(ctx, selection, callID, ApprovalAlways); err != nil {
		t.Fatal(err)
	}
	waitChatIdle(t, ctrl, selection)
	if _, err := os.Stat(filepath.Join(root, "note.txt")); err == nil {
		t.Fatal("a denied call wrote the file")
	}
	ctrl.mu.Lock()
	rules := ctrl.cfg.ToolPermissions.Rules
	ctrl.mu.Unlock()
	if n := len(rules); n != 2 || rules[1].Action != accesssettings.PermissionModeDeny || rules[1].Pattern != "note.txt" {
		t.Fatalf("saved rules = %#v", rules)
	}
	if err := ctrl.DenyForSelection(ctx, selection, callID, ApprovalSession); err == nil {
		t.Fatal("a session-wide denial should be rejected")
	}
}
