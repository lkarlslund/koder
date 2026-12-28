package webui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"github.com/lkarlslund/koder/internal/app"
	"github.com/lkarlslund/koder/internal/chat"
)

// TestRenderMeasureStreamingTurn streams a three-round turn from a fake model
// and logs how the transcript moved: layout shifts and their elements, frames
// painted away from the bottom while it should follow, and the status steps.
// KODER_RENDER_FRAMES=<dir> also saves a screenshot every ~150 ms. It reports
// rather than asserts, so it only runs on request:
// KODER_RENDER_MEASURE=1 go test ./internal/webui -run TestRenderMeasureStreamingTurn -v
func TestRenderMeasureStreamingTurn(t *testing.T) {
	if os.Getenv("KODER_RENDER_MEASURE") == "" {
		t.Skip("measurement only")
	}
	var round atomic.Int32
	chunk := func(w http.ResponseWriter, v any) {
		raw, _ := json.Marshal(v)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		w.(http.Flusher).Flush()
		time.Sleep(25 * time.Millisecond)
	}
	words := func(text string) []string { return strings.SplitAfter(text, " ") }
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		n := round.Add(1)
		for _, word := range words(strings.Repeat("Thinking about what to do next with the files here. ", 6)) {
			chunk(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"reasoning_content": word}}}})
		}
		text := "Here is a plan:\n\n1. First item in the list\n2. Second item with `code`\n\n```go\nfunc main() {\n\tfmt.Println(\"hi\")\n}\n```\n\nThen I run a command."
		if n >= 3 {
			text = strings.Repeat("The final answer explains everything in a paragraph that wraps over several lines in the transcript. ", 8) + "\n\n- point one\n- point two\n"
		}
		for _, word := range words(text) {
			chunk(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": word}}}})
		}
		if n < 3 {
			args := `{"cmd":"sleep 0.8; seq 1 40","description":"Count to forty slowly"}`
			chunk(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call-%d", n), "type": "function", "function": map[string]any{"name": "exec_command", "arguments": args}}}}}}})
			chunk(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}}})
		} else {
			chunk(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}})
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(model.Close)
	chromium := chromiumForTest(t)
	t.Setenv("KODER_TEST_PROVIDER_STREAM", "1")
	ctrl, _, _ := newTestControllerAndEngine(t, t.TempDir(), model.URL+"/v1")
	state := selectedTestState(t, ctrl)
	serverCtx, stopServer := context.WithCancel(context.Background())
	srv := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() { stopServer(); _ = srv.server.Close() })
	allocatorCtx, stopAllocator := chromedp.NewExecAllocator(context.Background(), append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromium), chromedp.Flag("no-sandbox", true), chromedp.Flag("disable-dev-shm-usage", true))...)
	t.Cleanup(stopAllocator)
	browserCtx, stopBrowser := chromedp.NewContext(allocatorCtx)
	t.Cleanup(stopBrowser)
	browserCtx, cancel := context.WithTimeout(browserCtx, 90*time.Second)
	t.Cleanup(cancel)

	if err := chromedp.Run(browserCtx,
		chromedp.EmulateViewport(1200, 800),
		chromedp.Navigate(srv.URL()+"/s/"+string(state.Session.ID)+"/c/"+string(state.ActiveChatID)),
		chromedp.WaitVisible(`.composer`, chromedp.ByQuery),
		chromedp.Evaluate(`(() => {
			window.__m = {shifts: [], frames: [], shrink: 0, offBottom: 0, maxOff: 0, statuses: []};
			new PerformanceObserver(list => {
				for (const e of list.getEntries()) {
					if (e.hadRecentInput) continue;
					window.__m.shifts.push({t: Math.round(e.startTime), v: +e.value.toFixed(4),
						src: (e.sources || []).map(s => {
							const n = s.node && s.node.nodeType === 1 ? s.node : s.node?.parentElement;
							const path = [];
							for (let el = n; el && path.length < 4 && el !== document.body; el = el.parentElement) path.push((el.className || el.nodeName).toString().split(' ')[0]);
							return path.join('<') + ' dy=' + Math.round(s.currentRect.y - s.previousRect.y) + ' dh=' + Math.round(s.currentRect.height - s.previousRect.height);
						}).join(' | ')});
				}
			}).observe({type: 'layout-shift', buffered: false});
			const el = document.querySelector('.transcript');
			let lastH = 0;
			const app = document.documentElement._x_dataStack[0];
			const tick = () => {
				const off = el.scrollHeight - el.scrollTop - el.clientHeight;
				if (lastH && el.scrollHeight < lastH - 2) window.__m.shrink++;
				lastH = el.scrollHeight;
				if (off > 4) { window.__m.offBottom++; window.__m.maxOff = Math.max(window.__m.maxOff, off); window.__m.offs = window.__m.offs || []; window.__m.offs.push(Math.round(performance.now()) + ':' + Math.round(off) + ':' + (app.activeSnapshot().Status || '') + ':stick=' + app.transcriptStickToBottom); }
				if (lastH && el.scrollHeight < lastH - 2) { window.__m.shrinks = window.__m.shrinks || []; window.__m.shrinks.push(Math.round(performance.now()) + ':' + (lastH - el.scrollHeight) + ':' + (app.activeSnapshot().Status || '')); }
				window.__m.frames.push(off);
				const st = app.activeSnapshot().Status || '';
				if (window.__m.statuses[window.__m.statuses.length - 1] !== st) window.__m.statuses.push(st);
				requestAnimationFrame(() => setTimeout(tick, 0));
			};
			// Measure after each paint: what the user saw.
			requestAnimationFrame(() => setTimeout(tick, 0));
		})()`, nil),
	); err != nil {
		t.Fatal(err)
	}
	shotDir := os.Getenv("KODER_RENDER_FRAMES")
	stopShots := make(chan struct{})
	shotsDone := make(chan struct{})
	go func() {
		defer close(shotsDone)
		if shotDir == "" {
			return
		}
		for i := 0; ; i++ {
			select {
			case <-stopShots:
				return
			default:
			}
			var shot []byte
			if err := chromedp.Run(browserCtx, chromedp.CaptureScreenshot(&shot)); err == nil {
				_ = os.WriteFile(fmt.Sprintf("%s/f%04d.png", shotDir, i), shot, 0o644)
			}
			time.Sleep(120 * time.Millisecond)
		}
	}()
	selection := app.Selection{SessionID: state.Session.ID, ChatID: state.ActiveChatID}
	if err := ctrl.SendPromptWithKindSelection(context.Background(), selection, chat.QueueKindUser, "Do the thing", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if err := ctrl.SendPromptWithKindSelection(context.Background(), selection, chat.QueueKindUser, "A queued follow-up", nil); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Shifts    []map[string]any
		Frames    int
		OffBottom int
		MaxOff    float64
		Shrink    int
		Statuses  []string
		Offs      []string
		Shrinks   []string
		LayoutCLS float64
	}
	if err := chromedp.Run(browserCtx,
		chromedp.Poll(`(() => { const a = document.documentElement._x_dataStack[0]; return a.activeSnapshot().Status === 'idle' && a.renderedTimeline().length >= 6; })()`, nil, chromedp.WithPollingTimeout(60*time.Second)),
		chromedp.Sleep(500*time.Millisecond),
		chromedp.Evaluate(`(() => { const m = window.__m; return {Shifts: m.shifts, Frames: m.frames.length, OffBottom: m.offBottom, MaxOff: m.maxOff, Shrink: m.shrink, Statuses: m.statuses, Offs: m.offs || [], Shrinks: m.shrinks || [], LayoutCLS: m.shifts.reduce((a, s) => a + s.v, 0)}; })()`, &result, func(p *cdpruntime.EvaluateParams) *cdpruntime.EvaluateParams { return p.WithAwaitPromise(true) }),
	); err != nil {
		t.Fatal(err)
	}
	close(stopShots)
	<-shotsDone
	t.Logf("frames=%d offBottom=%d maxOff=%.0f shrink=%d CLS=%.3f shifts=%d", result.Frames, result.OffBottom, result.MaxOff, result.Shrink, result.LayoutCLS, len(result.Shifts))
	t.Logf("statuses: %v", result.Statuses)
	t.Logf("off-bottom frames: %v", result.Offs)
	t.Logf("shrinks: %v", result.Shrinks)
	for _, s := range result.Shifts {
		t.Logf("shift %v", s)
	}
}
