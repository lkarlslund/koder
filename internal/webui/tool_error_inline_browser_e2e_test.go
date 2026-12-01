package webui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// A failed tool shows its reason inline in the transcript, so the user sees
// why it failed without opening the inspector. A bare exit status adds
// nothing over the badge and stays out, and a tool that succeeded shows no
// error line.
func TestFailedToolShowsReasonInline(t *testing.T) {
	ctrl := newTestControllerWithWorkdir(t, t.TempDir())
	state := selectedTestState(t, ctrl)
	serverCtx, stopServer := context.WithCancel(context.Background())
	srv := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() { stopServer(); _ = srv.server.Close() })
	ctx := mobileBrowser(t)

	const app = `Alpine.$data(document.documentElement)`
	const message = "file_write failed: cmd/glcf/macho.go already exists; file_write overwrites an existing file only with force_overwrite=true"
	// Inject one assistant turn with a failed file_write, a failed bash
	// (bare exit status), and a successful file_write, then let the
	// transcript re-render from the reactive state write.
	inject := `(() => {
		const app = ` + app + `;
		const id = 'chat-inline-error';
		const item = {id: 'a1', kind: 'assistant', content: {text: '', tools: [
			{tool_call_id: 'w1', tool: 'file_write', status: 'errored', args: {path: 'cmd/glcf/macho.go'}, error: {message: ` + "`" + message + "`" + `}},
			{tool_call_id: 'b1', tool: 'bash', status: 'errored', args: {cmd: 'false'}, error: {message: 'bash failed: exit status 1'}},
			{tool_call_id: 'ok1', tool: 'file_write', status: 'done', args: {path: 'a.txt'}, result: {text: 'wrote a.txt'}}
		]}};
		app.state.active_chat_id = id;
		app.state.snapshots = Object.assign({}, app.state.snapshots, {[id]: {Chat: {ID: id}, Timeline: [item]}});
		return true;
	})()`
	read := `JSON.stringify({
		lines: [...document.querySelectorAll('.tool-error-line')].map(el => el.textContent.trim()),
		toolCount: document.querySelectorAll('.tool').length
	})`

	var injected bool
	var dump string
	if err := chromedp.Run(ctx,
		chromedp.EmulateViewport(1440, 900),
		chromedp.Navigate(srv.URL()+"/s/"+string(state.Session.ID)),
		chromedp.Poll(app+`.sessionLoadedMode() && `+app+`.connected`, nil, chromedp.WithPollingTimeout(20*time.Second)),
		chromedp.Evaluate(inject, &injected),
		chromedp.Poll(`document.querySelectorAll('.tool-error-line').length > 0`, nil, chromedp.WithPollingTimeout(10*time.Second)),
		chromedp.Evaluate(read, &dump),
	); err != nil {
		t.Fatalf("run: %v (injected=%v)", err, injected)
	}

	var got struct {
		Lines     []string `json:"lines"`
		ToolCount int      `json:"toolCount"`
	}
	if err := json.Unmarshal([]byte(dump), &got); err != nil {
		t.Fatalf("decode %q: %v", dump, err)
	}
	if got.ToolCount != 3 {
		t.Fatalf("expected 3 tool cards, got %d (%s)", got.ToolCount, dump)
	}
	// Exactly one inline error line: the file_write reason. The bash bare
	// exit status is suppressed, and the successful tool has none.
	if len(got.Lines) != 1 {
		t.Fatalf("expected exactly one inline error line, got %d: %v", len(got.Lines), got.Lines)
	}
	if !strings.Contains(got.Lines[0], "already exists") {
		t.Fatalf("inline error line is not the file_write reason: %q", got.Lines[0])
	}

	// The method leaves out a bare exit status and an error-free tool.
	var bare, success string
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(app+`.toolErrorLine({tool: 'bash', error: {message: 'bash failed: exit status 1'}})`, &bare),
		chromedp.Evaluate(app+`.toolErrorLine({tool: 'file_write', status: 'done', result: {text: 'ok'}})`, &success),
	); err != nil {
		t.Fatalf("method run: %v", err)
	}
	if bare != "" {
		t.Fatalf("bare exit status should give no inline line, got %q", bare)
	}
	if success != "" {
		t.Fatalf("successful tool should give no inline line, got %q", success)
	}
}
