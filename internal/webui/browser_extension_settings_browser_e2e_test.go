package webui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/lkarlslund/koder/internal/browserext"
)

// With the user's Chrome on, the browser settings offer Koder's Chrome
// extension: a download set up to connect back, the steps to install it,
// and its pairing token. Once an extension connects, the panel says so
// without a reload.
func TestBrowserSettingsOfferTheChromeExtension(t *testing.T) {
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
	var state string
	var steps bool
	var download map[string]any
	if err := chromedp.Run(ctx,
		chromedp.EmulateViewport(1440, 1000),
		chromedp.Navigate(server.URL()),
		chromedp.WaitVisible(`[data-settings-open]`, chromedp.ByQuery),
		chromedp.Evaluate(app+`.openSettingsDialog('tools')`, nil),
		chromedp.Poll(`!!`+app+`.settings?.browser?.chrome`, nil),
		chromedp.Evaluate(app+`.openBrowserEditor()`, nil),
		chromedp.Poll(visible+`('[data-browser-engine="obscura"]')`, nil),
		chromedp.Evaluate(visible+`('[data-browser-extension]')`, &steps),
	); err != nil {
		t.Fatalf("open browser settings: %v", err)
	}
	if steps {
		t.Fatal("the extension panel shows while the user's Chrome is off")
	}
	if err := chromedp.Run(ctx,
		chromedp.Click(`label.toggle-switch:has(> #settings-browser-user-chrome-enabled)`, chromedp.ByQuery),
		chromedp.Poll(visible+`('[data-browser-extension]')`, nil),
		chromedp.Poll(`document.querySelector('[data-browser-extension-state]').textContent.trim() === 'Not installed yet.'`, nil),
		chromedp.Evaluate(visible+`('.browser-extension-steps')`, &steps),
		chromedp.Evaluate(`fetch(document.querySelector('[data-browser-extension-download]').href).then(async r => ({status: r.status, type: r.headers.get('content-type'), size: (await r.arrayBuffer()).byteLength}))`, &download, func(p *cdpruntime.EvaluateParams) *cdpruntime.EvaluateParams { return p.WithAwaitPromise(true) }),
	); err != nil {
		t.Fatalf("turn on the user's Chrome: %v", err)
	}
	if !steps {
		t.Error("the install steps are hidden before the extension connects")
	}
	if download["status"] != float64(200) || download["type"] != "application/zip" || download["size"].(float64) < 1000 {
		t.Fatalf("download = %v", download)
	}
	shots := func(name string) {
		dir := os.Getenv("KODER_UI_SHOTS")
		if dir == "" {
			return
		}
		for _, width := range []int64{1440, 820, 420} {
			var shot []byte
			if err := chromedp.Run(ctx, chromedp.EmulateViewport(width, 1000),
				chromedp.ScrollIntoView(`[data-browser-extension]`, chromedp.ByQuery),
				chromedp.Sleep(250*time.Millisecond), chromedp.CaptureScreenshot(&shot)); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d.png", name, width)), shot, 0o644)
		}
		_ = chromedp.Run(ctx, chromedp.EmulateViewport(1440, 1000))
	}
	shots("browser-extension-not-installed")

	// An extension connects with the token; the panel notices by itself.
	relay := ctrl.BrowserExtension()
	dialCtx, cancelDial := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDial()
	conn, _, err := websocket.Dial(dialCtx, "ws"+strings.TrimPrefix(server.URL(), "http")+"/api/browser-extension", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	if err := wsjson.Write(dialCtx, conn, map[string]any{"type": "hello", "token": relay.Token(), "protocol": browserext.ProtocolVersion, "version": "1.0.0", "userAgent": "Mozilla/5.0 Chrome/157.0.8103.78 Safari/537.36"}); err != nil {
		t.Fatal(err)
	}
	var welcome map[string]any
	if err := wsjson.Read(dialCtx, conn, &welcome); err != nil || welcome["type"] != "welcome" {
		t.Fatalf("welcome = %v, %v", welcome, err)
	}
	go func() {
		for {
			var ignored map[string]any
			if wsjson.Read(context.Background(), conn, &ignored) != nil {
				return
			}
		}
	}()
	if err := chromedp.Run(ctx,
		chromedp.Poll(`document.querySelector('[data-browser-extension-state]').textContent.trim() === 'Connected to Chrome 157.0.8103.78.'`, nil, chromedp.WithPollingTimeout(10*time.Second)),
		chromedp.Evaluate(visible+`('.browser-extension-steps')`, &steps),
		chromedp.Text(`[data-browser-extension-state]`, &state, chromedp.ByQuery),
	); err != nil {
		t.Fatalf("connected state: %v", err)
	}
	if steps {
		t.Error("the install steps still show after the extension connected")
	}
	shots("browser-extension-connected")
}
