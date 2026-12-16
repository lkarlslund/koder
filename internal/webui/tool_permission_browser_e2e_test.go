package webui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/lkarlslund/koder/internal/accesssettings"
	"github.com/lkarlslund/koder/internal/app"
	"github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/permissionprofile"
)

func saveUIShots(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	dir := os.Getenv("KODER_UI_SHOTS")
	if dir == "" {
		return
	}
	for _, width := range []int64{1440, 820, 420} {
		var shot []byte
		if err := chromedp.Run(ctx, chromedp.EmulateViewport(width, 1000), chromedp.Sleep(300*time.Millisecond), chromedp.CaptureScreenshot(&shot)); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d.png", name, width)), shot, 0o644)
	}
	if err := chromedp.Run(ctx, chromedp.EmulateViewport(1440, 1000)); err != nil {
		t.Fatal(err)
	}
}

// A call the tool permissions ask about shows what it would do and the ways
// to answer; "Allow for session" runs it.
func TestToolApprovalPromptRunsCallWhenAllowed(t *testing.T) {
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"The note is written."},"finish_reason":"stop"}],"usage":{"total_tokens":2}}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"write-%d","type":"function","function":{"name":"file_write","arguments":%q}}]},"finish_reason":"tool_calls"}],"usage":{"total_tokens":2}}`,
			calls.Add(1), `{"path":"note.txt","content":"Meeting moved to 3pm"}`)
	}))
	t.Cleanup(model.Close)
	workdir := t.TempDir()
	ctrl, _, _ := newTestControllerAndEngine(t, workdir, model.URL+"/v1")
	if err := ctrl.AddToolPermissionRule(permissionprofile.ToolRule{Tool: "file_write", Pattern: "*", Action: accesssettings.PermissionModeAsk}); err != nil {
		t.Fatal(err)
	}
	state := selectedTestState(t, ctrl)
	serverCtx, stopServer := context.WithCancel(context.Background())
	srv := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() { stopServer(); _ = srv.server.Close() })
	ctx := mobileBrowser(t)

	if err := chromedp.Run(ctx,
		chromedp.EmulateViewport(1440, 1000),
		chromedp.Navigate(srv.URL()+"/s/"+string(state.Session.ID)+"/c/"+string(state.ActiveChatID)),
		chromedp.WaitVisible(`.composer`, chromedp.ByQuery),
	); err != nil {
		t.Fatal(err)
	}
	selection := app.Selection{SessionID: state.Session.ID, ChatID: state.ActiveChatID}
	if err := ctrl.SendPromptWithKindSelection(context.Background(), selection, chat.QueueKindUser, "Write the note", nil); err != nil {
		t.Fatal(err)
	}

	var prompt struct {
		Heading, Detail string
		Buttons         []string
	}
	if err := chromedp.Run(ctx,
		chromedp.Poll(`!!document.querySelector('.tool-approval')?.offsetParent`, nil, chromedp.WithPollingTimeout(10*time.Second)),
		chromedp.Evaluate(`(() => {
			const el = document.querySelector('.tool-approval');
			return {
				Heading: el.querySelector('.tool-approval-heading').textContent.trim(),
				Detail: el.querySelector('.tool-approval-detail').textContent,
				Buttons: Array.from(el.querySelectorAll('button')).filter(b => b.offsetParent && !b.disabled).map(b => b.dataset.approval),
			};
		})()`, &prompt),
	); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(prompt.Heading, "Approve") || !strings.Contains(prompt.Detail, "Meeting moved to 3pm") {
		t.Fatalf("prompt = %+v", prompt)
	}
	for _, want := range []string{"once", "session", "always", "deny", "deny-always"} {
		if !slices.Contains(prompt.Buttons, want) {
			t.Fatalf("enabled approval buttons = %v, missing %q", prompt.Buttons, want)
		}
	}
	if _, err := os.Stat(filepath.Join(workdir, "note.txt")); err == nil {
		t.Fatal("the file was written before approval")
	}
	saveUIShots(t, ctx, "tool-approval")

	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`document.querySelector('.tool-approval [data-approval="session"]').click()`, nil),
		chromedp.Poll(`!document.querySelector('.tool-approval')`, nil, chromedp.WithPollingTimeout(10*time.Second)),
	); err != nil {
		t.Fatalf("approval prompt did not go away: %v", err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(filepath.Join(workdir, "note.txt")); err == nil && string(data) == "Meeting moved to 3pm" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the approved call did not write the file")
		}
	}
	after := selectedTestState(t, ctrl)
	if rules := after.Session.PermissionRules; len(rules) != 1 || rules[0].Pattern != "note.txt" {
		t.Fatalf("session rules after allowing for the session = %#v", rules)
	}
}

// The Permissions settings tab shows the rule tree in words and saves rules
// added with its controls.
func TestToolPermissionsSettingsTabEditsRules(t *testing.T) {
	ctrl := newTestControllerWithWorkdir(t, t.TempDir())
	state := selectedTestState(t, ctrl)
	serverCtx, stopServer := context.WithCancel(context.Background())
	srv := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() { stopServer(); _ = srv.server.Close() })
	ctx := mobileBrowser(t)

	const app = `Alpine.$data(document.documentElement)`
	type ruleView struct {
		Tool, Pattern, Action, Summary string
	}
	readRules := `Array.from(document.querySelectorAll('.tool-permission-rule')).filter(el => el.offsetParent).map(el => ({
		Tool: el.querySelector('.tool-permission-tool').value,
		Pattern: el.querySelector('.tool-permission-pattern').value,
		Action: el.querySelector('.tool-permission-action').value,
		Summary: el.querySelector('.tool-permission-rule-summary').textContent.trim(),
	}))`
	var before []ruleView
	var addEnabled bool
	if err := chromedp.Run(ctx,
		chromedp.EmulateViewport(1440, 1000),
		chromedp.Navigate(srv.URL()+"/s/"+string(state.Session.ID)),
		chromedp.Poll(app+`.sessionLoadedMode() && `+app+`.connected`, nil, chromedp.WithPollingTimeout(20*time.Second)),
		chromedp.Evaluate(app+`.openSettingsDialog('permissions')`, nil),
		chromedp.Poll(`!!document.querySelector('.tool-permission-rule')?.offsetParent`, nil, chromedp.WithPollingTimeout(10*time.Second)),
		chromedp.Evaluate(readRules, &before),
		chromedp.Evaluate(`(() => { const b = document.querySelector('button[aria-label="Add rule"]'); return !!b && !!b.offsetParent && !b.disabled; })()`, &addEnabled),
	); err != nil {
		t.Fatal(err)
	}
	if len(before) != 1 || before[0].Tool != "mcp" || before[0].Action != "ask" || !strings.HasPrefix(before[0].Summary, "Asks before running every MCP function") {
		t.Fatalf("default rules shown = %+v", before)
	}
	if !addEnabled {
		t.Fatal("the add rule button is not usable")
	}

	var after []ruleView
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`document.querySelector('button[aria-label="Add rule"]').click()`, nil),
		chromedp.Poll(`document.querySelectorAll('.tool-permission-rule').length === 2`, nil, chromedp.WithPollingTimeout(3*time.Second)),
		chromedp.Evaluate(`(() => {
			const row = document.querySelectorAll('.tool-permission-rule')[1];
			const set = (sel, value, event) => { const el = row.querySelector(sel); el.value = value; el.dispatchEvent(new Event(event, {bubbles: true})); };
			set('.tool-permission-tool', 'exec_command', 'change');
			set('.tool-permission-pattern', 'git push*', 'input');
			set('.tool-permission-action', 'deny', 'change');
		})()`, nil),
		chromedp.Sleep(150*time.Millisecond),
		chromedp.Evaluate(readRules, &after),
	); err != nil {
		t.Fatal(err)
	}
	if len(after) != 2 || after[1].Tool != "exec_command" || after[1].Action != "deny" || !strings.HasPrefix(after[1].Summary, "Refuses ") || !strings.Contains(after[1].Summary, "git push*") {
		t.Fatalf("rules after adding = %+v", after)
	}
	saveUIShots(t, ctx, "tool-permissions")

	if err := chromedp.Run(ctx,
		chromedp.Poll(`!document.querySelector('button[title="Save settings"]').disabled`, nil, chromedp.WithPollingTimeout(3*time.Second)),
		chromedp.Evaluate(`document.querySelector('button[title="Save settings"]').click()`, nil),
		chromedp.Poll(app+`.settingsStatus === 'Saved settings'`, nil, chromedp.WithPollingTimeout(10*time.Second)),
	); err != nil {
		t.Fatalf("save: %v", err)
	}
	prefs, err := ctrl.Preferences(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := permissionprofile.ToolRule{Tool: "exec_command", Pattern: "git push*", Action: accesssettings.PermissionModeDeny}
	if rules := prefs.ToolPermissions.Policy.Rules; len(rules) != 2 || rules[1] != want {
		t.Fatalf("saved rules = %#v", rules)
	}
}

// A rule can name one action of a native tool with actions: the editor
// offers browser as a tool and suggests its actions.
func TestToolPermissionsRuleNamesABrowserAction(t *testing.T) {
	ctrl := newTestControllerWithWorkdir(t, t.TempDir())
	state := selectedTestState(t, ctrl)
	serverCtx, stopServer := context.WithCancel(context.Background())
	srv := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() { stopServer(); _ = srv.server.Close() })
	ctx := mobileBrowser(t)

	const app = `Alpine.$data(document.documentElement)`
	var view struct {
		ToolOffered bool
		Suggested   []string
		Placeholder string
		Summary     string
	}
	if err := chromedp.Run(ctx,
		chromedp.EmulateViewport(1440, 1000),
		chromedp.Navigate(srv.URL()+"/s/"+string(state.Session.ID)),
		chromedp.Poll(app+`.sessionLoadedMode() && `+app+`.connected`, nil, chromedp.WithPollingTimeout(20*time.Second)),
		chromedp.Evaluate(app+`.openSettingsDialog('permissions')`, nil),
		chromedp.Poll(`!!document.querySelector('.tool-permission-rule')?.offsetParent`, nil, chromedp.WithPollingTimeout(10*time.Second)),
		chromedp.Click(`button[aria-label="Add rule"]`, chromedp.ByQuery),
		chromedp.Poll(`document.querySelectorAll('.tool-permission-rule').length === 2`, nil, chromedp.WithPollingTimeout(3*time.Second)),
		chromedp.Evaluate(`(() => {
			const row = document.querySelectorAll('.tool-permission-rule')[1];
			const tool = row.querySelector('.tool-permission-tool');
			const offered = Array.from(tool.options).some(o => o.value === 'browser');
			tool.value = 'browser'; tool.dispatchEvent(new Event('change', {bubbles: true}));
			return offered;
		})()`, &view.ToolOffered),
		chromedp.Sleep(150*time.Millisecond),
		chromedp.Evaluate(`document.querySelectorAll('.tool-permission-rule')[1].querySelector('.tool-permission-pattern').select()`, nil),
		chromedp.SendKeys(`.settings-rule-list > div.tool-permission-rule:nth-of-type(2) .tool-permission-pattern`, "evaluate", chromedp.ByQuery),
		chromedp.Sleep(150*time.Millisecond),
		chromedp.Evaluate(`(() => {
			const row = document.querySelectorAll('.tool-permission-rule')[1];
			const pattern = row.querySelector('.tool-permission-pattern');
			return {
				ToolOffered: true,
				Suggested: Array.from(pattern.list?.options || []).map(o => o.value),
				Placeholder: pattern.placeholder,
				Summary: row.querySelector('.tool-permission-rule-summary').textContent.trim(),
			};
		})()`, &view),
	); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(view.Suggested, "evaluate") || !slices.Contains(view.Suggested, "open") {
		t.Fatalf("suggested browser actions = %v", view.Suggested)
	}
	if !strings.Contains(view.Placeholder, "Action") {
		t.Fatalf("placeholder = %q", view.Placeholder)
	}
	if view.Summary != "Asks before running the browser action evaluate." {
		t.Fatalf("summary = %q", view.Summary)
	}
	saveUIShots(t, ctx, "tool-permissions-browser")

	if err := chromedp.Run(ctx,
		chromedp.Poll(`!document.querySelector('button[title="Save settings"]').disabled`, nil, chromedp.WithPollingTimeout(3*time.Second)),
		chromedp.Click(`button[title="Save settings"]`, chromedp.ByQuery),
		chromedp.Poll(app+`.settingsStatus === 'Saved settings'`, nil, chromedp.WithPollingTimeout(10*time.Second)),
	); err != nil {
		t.Fatalf("save: %v", err)
	}
	prefs, err := ctrl.Preferences(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := permissionprofile.ToolRule{Tool: "browser", Pattern: "evaluate", Action: accesssettings.PermissionModeAsk}
	if rules := prefs.ToolPermissions.Policy.Rules; len(rules) != 2 || rules[1] != want {
		t.Fatalf("saved rules = %#v", rules)
	}
}
