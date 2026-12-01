package webui

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

// The settings editors stay in the page while no settings are loaded, before
// the settings dialog is first opened and after it closes. They must not
// read fields of the missing settings and throw.
func TestPageThrowsNoErrorsWithoutLoadedSettings(t *testing.T) {
	ctrl := newTestControllerWithWorkdir(t, t.TempDir())
	state := selectedTestState(t, ctrl)
	serverCtx, stopServer := context.WithCancel(context.Background())
	srv := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() { stopServer(); _ = srv.server.Close() })
	ctx := mobileBrowser(t)

	var mu sync.Mutex
	var thrown []string
	chromedp.ListenTarget(ctx, func(ev any) {
		if e, ok := ev.(*runtime.EventExceptionThrown); ok {
			text := e.ExceptionDetails.Text
			if e.ExceptionDetails.Exception != nil {
				text += " " + e.ExceptionDetails.Exception.Description
			}
			mu.Lock()
			thrown = append(thrown, text)
			mu.Unlock()
		}
	})

	const app = `Alpine.$data(document.documentElement)`
	var settingsLoaded, settingsCleared bool
	if err := chromedp.Run(ctx,
		chromedp.EmulateViewport(1440, 900),
		chromedp.Navigate(srv.URL()+"/s/"+string(state.Session.ID)),
		chromedp.Poll(app+`.sessionLoadedMode() && `+app+`.connected`, nil, chromedp.WithPollingTimeout(20*time.Second)),
		chromedp.Evaluate(app+`.openSettingsDialog()`, nil),
		chromedp.Poll(`!!`+app+`.settings && !`+app+`.settingsLoading`, &settingsLoaded, chromedp.WithPollingTimeout(10*time.Second)),
		chromedp.Evaluate(app+`.closeSettingsDialog()`, nil),
		chromedp.Poll(app+`.settings === null`, &settingsCleared, chromedp.WithPollingTimeout(5*time.Second)),
		chromedp.Sleep(300*time.Millisecond),
	); err != nil {
		t.Fatal(err)
	}
	if !settingsLoaded || !settingsCleared {
		t.Fatalf("settings loaded=%v cleared=%v", settingsLoaded, settingsCleared)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(thrown) > 0 {
		t.Fatalf("page threw %d errors, first: %s", len(thrown), strings.TrimSpace(thrown[0]))
	}
}
