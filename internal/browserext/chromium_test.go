package browserext_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/lkarlslund/koder/internal/browserext"
	"github.com/lkarlslund/koder/internal/browserext/exttest"
)

func chromiumWithExtension(t *testing.T) *browserext.Relay {
	relay, _ := chromiumAndBrowser(t)
	return relay
}

func chromiumAndBrowser(t *testing.T) (*browserext.Relay, *exttest.Browser) {
	t.Helper()
	relay := browserext.New(func() string { return exttest.Token })
	if os.Getenv("KODER_EXTENSION_TRACE") != "" {
		browserext.SetTrace(relay, func(direction string, message any) {
			text := fmt.Sprintf("%+v", message)
			if len(text) > 300 {
				text = text[:300]
			}
			t.Logf("%s %s", direction, text)
		})
	}
	browser := exttest.Chromium(t, relay, "")
	return relay, browser
}

func TestExtensionDrivesATabInChromium(t *testing.T) {
	relay := chromiumWithExtension(t)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/popup":
			fmt.Fprint(w, `<title>Popup</title><p id="p">in the popup</p>`)
		default:
			fmt.Fprint(w, `<title>Start</title><input id="q"><button id="b" onclick="document.getElementById('out').textContent='clicked '+document.getElementById('q').value">Go</button><p id="out"></p><a id="pop" href="/popup" target="_blank">open</a><iframe src="/popup"></iframe>`)
		}
	}))
	defer site.Close()

	url, err := relay.BrowserURL()
	if err != nil {
		t.Fatal(err)
	}
	allocCtx, cancelAlloc := chromedp.NewRemoteAllocator(context.Background(), url)
	defer cancelAlloc()
	browserCtx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	if err := chromedp.Run(browserCtx); err != nil {
		t.Fatalf("connect: %v", err)
	}
	// Open and attach to a tab by its ID, as Koder does.
	tabID, err := target.CreateTarget("about:blank").Do(cdp.WithExecutor(browserCtx, chromedp.FromContext(browserCtx).Browser))
	if err != nil {
		t.Fatalf("open a tab: %v", err)
	}
	ctx, cancelTab := chromedp.NewContext(browserCtx, chromedp.WithTargetID(tabID))
	defer cancelTab()
	ctx, cancelTimeout := context.WithTimeout(ctx, 60*time.Second)
	defer cancelTimeout()

	var out, title string
	if err := chromedp.Run(ctx,
		chromedp.Navigate(site.URL),
		chromedp.SendKeys("#q", "hello", chromedp.ByQuery),
		chromedp.Click("#b", chromedp.ByQuery),
		chromedp.Text("#out", &out, chromedp.ByQuery),
		chromedp.Title(&title),
	); err != nil {
		t.Fatalf("drive the page: %v", err)
	}
	if out != "clicked hello" || title != "Start" {
		t.Fatalf("out = %q, title = %q", out, title)
	}

	var shot []byte
	if err := chromedp.Run(ctx, chromedp.CaptureScreenshot(&shot)); err != nil || len(shot) < 100 {
		t.Fatalf("screenshot: %d bytes, %v", len(shot), err)
	}

	// A popup from Koder's tab is listed as a page whose opener is that tab.
	if err := chromedp.Run(ctx, chromedp.Click("#pop", chromedp.ByQuery)); err != nil {
		t.Fatal(err)
	}
	var popup *target.Info
	for deadline := time.Now().Add(10 * time.Second); popup == nil && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		infos, err := chromedp.Targets(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, info := range infos {
			if info.OpenerID != "" && strings.HasSuffix(info.URL, "/popup") {
				popup = info
			}
		}
	}
	if popup == nil {
		t.Fatal("the popup was not listed")
	}
	popupCtx, cancelPopup := chromedp.NewContext(ctx, chromedp.WithTargetID(popup.TargetID))
	defer cancelPopup()
	var text string
	if err := chromedp.Run(popupCtx, chromedp.Text("#p", &text, chromedp.ByQuery)); err != nil || text != "in the popup" {
		t.Fatalf("popup text = %q, %v", text, err)
	}
}

// When Koder restarts, the extension finds it again by itself, so Chrome
// needs nothing from the user.
func TestExtensionReconnectsAfterKoderRestarts(t *testing.T) {
	_, browser := chromiumAndBrowser(t)
	next := browserext.New(func() string { return exttest.Token })
	started := time.Now()
	browser.RestartKoder(next)
	if !next.WaitConnected(context.Background(), 20*time.Second) {
		t.Fatalf("the extension did not reconnect: %+v", next.Info())
	}
	t.Logf("reconnected after %s", time.Since(started).Round(100*time.Millisecond))
	url, err := next.BrowserURL()
	if err != nil {
		t.Fatal(err)
	}
	allocCtx, cancelAlloc := chromedp.NewRemoteAllocator(context.Background(), url)
	defer cancelAlloc()
	browserCtx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(browserCtx, 30*time.Second)
	defer cancelTimeout()
	if err := chromedp.Run(ctx); err != nil {
		t.Fatalf("connect after the restart: %v", err)
	}
	tabID, err := target.CreateTarget("about:blank").Do(cdp.WithExecutor(ctx, chromedp.FromContext(ctx).Browser))
	if err != nil {
		t.Fatalf("open a tab after the restart: %v", err)
	}
	tabCtx, cancelTab := chromedp.NewContext(ctx, chromedp.WithTargetID(tabID))
	defer cancelTab()
	var title string
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `<title>again</title>`) }))
	defer site.Close()
	if err := chromedp.Run(tabCtx, chromedp.Navigate(site.URL), chromedp.Title(&title)); err != nil || title != "again" {
		t.Fatalf("drive a tab after the restart: %q, %v", title, err)
	}
}

// An upgraded Koder rewrites its own copy of the extension; the copy Chrome
// runs reloads the new files when Koder asks, with no help from the user.
func TestKodersCopyOfTheExtensionUpdatesItself(t *testing.T) {
	relay, browser := chromiumAndBrowser(t)
	if info := relay.Info(); info.Build != browserext.Build() || !info.Managed || info.Outdated {
		t.Fatalf("before the upgrade: %+v", info)
	}
	const next = "0123456789ab"
	if err := browserext.WriteDirWithBuild(browser.ExtensionDir, browser.KoderURL, exttest.Token, next); err != nil {
		t.Fatal(err)
	}
	upgraded := browserext.New(func() string { return exttest.Token })
	browserext.SetBuild(upgraded, next)
	browser.RestartKoder(upgraded)
	deadline := time.Now().Add(20 * time.Second)
	for upgraded.Info().Build != next {
		if time.Now().After(deadline) {
			t.Logf("extensions: %s", extensionsInternals(browser))
			t.Fatalf("the extension did not reload its new files: %+v", upgraded.Info())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if info := upgraded.Info(); !info.Connected || info.Outdated {
		t.Fatalf("after the upgrade: %+v", info)
	}
	if _, err := upgraded.BrowserURL(); err != nil {
		t.Fatal(err)
	}
}

// extensionsInternals is Chrome's own account of its extensions, with why
// it disabled any, for a test that fails to see why.
func extensionsInternals(browser *exttest.Browser) string {
	allocCtx, cancelAlloc := chromedp.NewRemoteAllocator(context.Background(), "http://127.0.0.1:"+browser.DevToolsPort)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 10*time.Second)
	defer cancelTimeout()
	var text string
	if err := chromedp.Run(ctx, chromedp.Navigate("chrome://extensions-internals"), chromedp.Sleep(time.Second), chromedp.Evaluate(`document.body.innerText`, &text)); err != nil {
		return err.Error()
	}
	return text
}

// After Chrome restarts, the extension connects to Koder again by itself.
func TestExtensionReconnectsAfterChromeRestarts(t *testing.T) {
	relay, browser := chromiumAndBrowser(t)
	started := time.Now()
	if !browser.RestartChrome() {
		t.Logf("extensions: %s", extensionsInternals(browser))
		t.Fatalf("the extension did not connect after Chrome restarted: %+v", relay.Info())
	}
	t.Logf("reconnected %s after Chrome was asked to quit", time.Since(started).Round(100*time.Millisecond))
	if _, err := relay.BrowserURL(); err != nil {
		t.Fatal(err)
	}
}
