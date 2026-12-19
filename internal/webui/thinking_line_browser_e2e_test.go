package webui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// While the model works the transcript shows what it is doing: first its
// prompt preprocessing progress, then a brain and a token count that grow as
// its thinking streams in, which opens to the text and keeps following it.
func TestThinkingStreamsIntoAnExpandableLine(t *testing.T) {
	chromium := chromiumForTest(t)
	ctrl, _, _ := newTestControllerAndEngine(t, t.TempDir())
	state := selectedTestState(t, ctrl)
	serverCtx, stopServer := context.WithCancel(context.Background())
	server := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() {
		stopServer()
		_ = server.server.Close()
	})
	allocatorCtx, stopAllocator := chromedp.NewExecAllocator(context.Background(), append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromium),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-dev-shm-usage", true),
	)...)
	t.Cleanup(stopAllocator)
	browserCtx, stopBrowser := chromedp.NewContext(allocatorCtx)
	t.Cleanup(stopBrowser)
	browserCtx, cancel := context.WithTimeout(browserCtx, 60*time.Second)
	t.Cleanup(cancel)

	// The page's own state drives the transcript: a reactive timeline and a
	// chat snapshot the test changes as a provider would.
	const setup = `(() => {
		const app = document.documentElement._x_dataStack[0];
		app.testItems = [{id: 'u1', kind: 'user', created_at: '2026-12-19T10:00:00Z', content: {text: 'why is the build slow?', source: 'user'}}];
		app.testSnapshot = {Active: true, Status: 'waiting_llm', StatusText: 'LLM preprocessing 45%'};
		app.renderedTimeline = () => app.testItems;
		app.activeSnapshot = () => app.testSnapshot;
		return true;
	})()`
	app := `document.documentElement._x_dataStack[0]`
	visible := `(sel => { const el = document.querySelector(sel); return !!el && !!el.offsetParent; })`
	var waitLabel, waitBar, live, grown, open, followed, done string
	var spinner, waitGone bool
	shot := func(name string) chromedp.Action {
		return chromedp.ActionFunc(func(ctx context.Context) error {
			dir := os.Getenv("KODER_UI_SHOTS")
			if dir == "" {
				return nil
			}
			for _, width := range []int64{1440, 820, 420} {
				var png []byte
				if err := chromedp.Run(ctx, chromedp.EmulateViewport(width, 900), chromedp.Sleep(200*time.Millisecond), chromedp.CaptureScreenshot(&png)); err != nil {
					return err
				}
				_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d.png", name, width)), png, 0o644)
			}
			return chromedp.EmulateViewport(1440, 900).Do(ctx)
		})
	}
	if err := chromedp.Run(browserCtx,
		chromedp.EmulateViewport(1440, 900),
		chromedp.Navigate(server.URL()+"/s/"+string(state.Session.ID)+"/c/"+string(state.ActiveChatID)),
		chromedp.WaitReady(`.transcript`, chromedp.ByQuery),
		chromedp.Poll(`!!`+app+`?.toolResultHTML`, nil),
		chromedp.Evaluate(setup, nil),

		// Preprocessing: the wait line with its progress.
		chromedp.Poll(visible+`('[data-model-wait]')`, nil),
		chromedp.Evaluate(`document.querySelector('.model-wait-label').textContent.trim()`, &waitLabel),
		chromedp.Evaluate(`document.querySelector('.model-wait-fill').style.width`, &waitBar),
		shot("thinking-preprocessing"),

		// Thinking starts: the wait line goes, a live thinking line appears.
		chromedp.Evaluate(app+`.testSnapshot = {Active: true, Status: 'streaming_thoughts', StatusText: 'Streaming reasoning'}`, nil),
		chromedp.Evaluate(app+`.testItems.push({id: 'a1', kind: 'assistant', created_at: '2026-12-19T10:00:05Z', content: {reasoning: {text: 'The build runs every test twice. '}}})`, nil),
		chromedp.Poll(visible+`('.thinking-line > summary')`, nil),
		chromedp.Poll(`!document.querySelector('[data-model-wait]').offsetParent`, nil, chromedp.WithPollingTimeout(3*time.Second)),
		chromedp.Evaluate(`!document.querySelector('[data-model-wait]').offsetParent`, &waitGone),
		chromedp.Evaluate(`document.querySelector('.thinking-line > summary').textContent.trim()`, &live),
		chromedp.Evaluate(`!!document.querySelector('.thinking-spinner').offsetParent`, &spinner),

		// More thinking streams in; the count follows it.
		chromedp.Evaluate(app+`.testItems[1].content.reasoning.text += 'Check the cache key, the race detector and the e2e suite one at a time. '.repeat(30)`, nil),
		chromedp.Poll(`document.querySelector('.thinking-line > summary').textContent.trim() !== `+"`"+`Thinking · 8 tokens`+"`", nil),
		chromedp.Evaluate(`document.querySelector('.thinking-line > summary').textContent.trim()`, &grown),

		// A click opens it, and the open text keeps following new lines.
		chromedp.Click(`.thinking-line > summary`, chromedp.ByQuery),
		chromedp.Poll(visible+`('.thinking-text')`, nil),
		chromedp.Evaluate(`document.querySelector('.thinking-text').textContent.length > 2000 ? 'open' : 'short'`, &open),
		chromedp.Evaluate(app+`.testItems[1].content.reasoning.text += '\nThe e2e suite is the slow one.'`, nil),
		chromedp.Sleep(200*time.Millisecond),
		chromedp.Evaluate(`(() => { const el = document.querySelector('.thinking-text'); return el.scrollHeight - el.scrollTop - el.clientHeight < 4 ? 'bottom' : 'stuck at ' + el.scrollTop; })()`, &followed),
		shot("thinking-streaming"),

		// The step answers and seals: the line settles on the model's count.
		chromedp.Evaluate(`(() => { const item = `+app+`.testItems[1]; item.content.reasoning.tokens = 512; item.content.text = 'The e2e suite runs twice.'; item.sealed_at = '2026-12-19T10:00:20Z'; `+app+`.testSnapshot = {Active: false, Status: 'idle'}; })()`, nil),
		chromedp.Poll(`document.querySelector('.thinking-line > summary').textContent.trim().startsWith('Thought')`, nil),
		// x-show hides an element on the next frame.
		chromedp.Poll(`!document.querySelector('.thinking-spinner').offsetParent`, nil, chromedp.WithPollingTimeout(3*time.Second)),
		chromedp.Evaluate(`document.querySelector('.thinking-line > summary').textContent.trim() + (document.querySelector('.thinking-line').open ? ' (open)' : ' (closed)') + (document.querySelector('.thinking-spinner').offsetParent ? ' spinning' : '')`, &done),
		shot("thinking-done"),
	); err != nil {
		t.Fatalf("thinking line: %v", err)
	}
	if waitLabel != "LLM preprocessing 45%" || waitBar != "45%" {
		t.Errorf("wait line = %q with bar %q, want the preprocessing progress", waitLabel, waitBar)
	}
	if !waitGone {
		t.Error("the wait line stayed after thinking started")
	}
	if live != "Thinking · 8 tokens" || !spinner {
		t.Errorf("live thinking line = %q (spinner %v)", live, spinner)
	}
	if grown == live || grown == "" {
		t.Errorf("token count did not follow the stream: %q", grown)
	}
	if open != "open" || followed != "bottom" {
		t.Errorf("open thinking = %q, follows new text: %q", open, followed)
	}
	if done != "Thought · 512 tokens (open)" {
		t.Errorf("finished thinking line = %q", done)
	}
}
