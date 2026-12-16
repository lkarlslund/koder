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

// The browser settings turn each engine on or off on its own: Koder's
// Chrome, the user's running Chrome and Obscura. An engine's own settings
// show only while it is on, and the Tools row's switch turns every engine off
// and back on.
func TestBrowserSettingsTurnEnginesOnAlone(t *testing.T) {
	chromium := chromiumForTest(t)
	ctrl := newTestController(t)
	serverCtx, stopServer := context.WithCancel(context.Background())
	server := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() { stopServer(); _ = server.server.Close() })
	allocCtx, stopAlloc := chromedp.NewExecAllocator(context.Background(), append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromium), chromedp.Flag("no-sandbox", true), chromedp.Flag("disable-dev-shm-usage", true))...)
	t.Cleanup(stopAlloc)
	ctx, stopBrowser := chromedp.NewContext(allocCtx)
	t.Cleanup(stopBrowser)
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	t.Cleanup(cancel)

	const app = `document.documentElement._x_dataStack[0]`
	const visible = `(selector => { const el = document.querySelector(selector); return !!el && !!el.offsetParent; })`
	fields := []string{"#settings-browser-executable", "#settings-browser-attach", "#settings-browser-obscura-executable"}
	var shown map[string]bool
	read := chromedp.Evaluate(`Object.fromEntries(`+jsStrings(fields)+`.map(s => [s, `+visible+`(s)]))`, &shown)
	toggle := func(id string) chromedp.Action {
		return chromedp.Click(`label.toggle-switch:has(> #`+id+`)`, chromedp.ByQuery)
	}
	if err := chromedp.Run(ctx,
		chromedp.EmulateViewport(1440, 1000),
		chromedp.Navigate(server.URL()),
		chromedp.WaitVisible(`[data-settings-open]`, chromedp.ByQuery),
		chromedp.Evaluate(app+`.openSettingsDialog('tools')`, nil),
		chromedp.Poll(`!!`+app+`.settings?.browser?.chrome`, nil),
		chromedp.Evaluate(app+`.openBrowserEditor()`, nil),
		chromedp.Poll(visible+`('[data-browser-engine="obscura"]')`, nil),
		read,
	); err != nil {
		t.Fatalf("open browser settings: %v", err)
	}
	if !shown["#settings-browser-executable"] || shown["#settings-browser-attach"] || !shown["#settings-browser-obscura-executable"] {
		t.Errorf("defaults: shown = %v, want Koder's Chrome and Obscura settings and no Chrome address", shown)
	}

	// Turn on the user's Chrome alongside the others, then turn Koder's
	// Chrome off.
	if err := chromedp.Run(ctx,
		toggle("settings-browser-user-chrome-enabled"),
		chromedp.Poll(visible+`('#settings-browser-attach')`, nil),
		chromedp.Poll(`document.querySelector('#settings-browser-attach').value === 'auto'`, nil),
		toggle("settings-browser-chrome-enabled"),
		chromedp.Poll(`!`+visible+`('#settings-browser-executable')`, nil),
		read,
	); err != nil {
		t.Fatalf("switch engines: %v", err)
	}
	if !shown["#settings-browser-attach"] || !shown["#settings-browser-obscura-executable"] {
		t.Errorf("after switching: shown = %v, want the Chrome address and Obscura settings", shown)
	}
	if dir := os.Getenv("KODER_UI_SHOTS"); dir != "" {
		for _, width := range []int64{1440, 820, 420} {
			var shot []byte
			if err := chromedp.Run(ctx, chromedp.EmulateViewport(width, 1000), chromedp.Sleep(250*time.Millisecond), chromedp.CaptureScreenshot(&shot)); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("browser-engines-%d.png", width)), shot, 0o644)
		}
		var shot []byte
		if err := chromedp.Run(ctx, chromedp.EmulateViewport(1440, 1000),
			chromedp.Evaluate(`(() => { const f = document.querySelector('[x-show*="showBrowserEditor"] .settings-item-form'); f.scrollTop = f.scrollHeight; })()`, nil),
			chromedp.Sleep(250*time.Millisecond), chromedp.CaptureScreenshot(&shot)); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(dir, "browser-engines-bottom-1440.png"), shot, 0o644)
	}
	var saveEnabled bool
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`!document.querySelector('[x-show*="showBrowserEditor"] header .btn-primary').disabled`, &saveEnabled),
	); err != nil {
		t.Fatal(err)
	}
	if !saveEnabled {
		t.Fatal("Save should be enabled after changing engines")
	}
	if err := chromedp.Run(ctx,
		chromedp.Click(`[x-show*="showBrowserEditor"] header .btn-primary`, chromedp.ByQuery),
		chromedp.Poll(`(() => { const a = `+app+`; return !a.settingsSaving && !a.settingsDirty(); })()`, nil),
	); err != nil {
		t.Fatalf("save: %v", err)
	}
	saved, err := ctrl.Preferences(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if b := saved.Browser; b.Chrome.Enabled || !b.UserChrome.Enabled || b.UserChrome.Attach != "auto" || !b.Obscura.Enabled {
		t.Fatalf("saved engines: chrome=%#v user=%#v obscura=%#v", b.Chrome, b.UserChrome, b.Obscura)
	}

	// The Tools row's switch turns every browser off and back on.
	var summary string
	var warned bool
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(app+`.closeBrowserEditor()`, nil),
		chromedp.Poll(visible+`('[data-browser-summary]')`, nil),
		chromedp.Text(`[data-browser-summary]`, &summary, chromedp.ByQuery),
	); err != nil {
		t.Fatalf("tools row: %v", err)
	}
	if summary != "Your Chrome · Obscura" {
		t.Errorf("tools row summary = %q", summary)
	}
	editorClosed := chromedp.Poll(`!`+visible+`('[data-browser-engine="obscura"]')`, nil)
	if err := chromedp.Run(ctx,
		editorClosed,
		chromedp.Click(`.settings-item-row:has([data-browser-summary]) label.toggle-switch`, chromedp.ByQuery),
		chromedp.Poll(`document.querySelector('[data-browser-summary]').textContent === 'No browser is on.'`, nil),
		chromedp.Evaluate(app+`.openBrowserEditor()`, nil),
		chromedp.Poll(visible+`('[data-browser-engine="obscura"]')`, nil),
		chromedp.Evaluate(`[...document.querySelectorAll('.alert-warning')].some(el => el.offsetParent && el.textContent.includes('No browser is on'))`, &warned),
		chromedp.Evaluate(app+`.closeBrowserEditor()`, nil),
		editorClosed,
		chromedp.Click(`.settings-item-row:has([data-browser-summary]) label.toggle-switch`, chromedp.ByQuery),
		chromedp.Poll(`document.querySelector('[data-browser-summary]').textContent === 'Your Chrome · Obscura'`, nil),
	); err != nil {
		t.Fatalf("turn every browser off and on: %v", err)
	}
	if !warned {
		t.Error("the editor should warn when no browser is on")
	}
}

func jsStrings(values []string) string {
	out := "["
	for i, value := range values {
		if i > 0 {
			out += ","
		}
		out += fmt.Sprintf("%q", value)
	}
	return out + "]"
}
