package browser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/browserapi"
	"github.com/lkarlslund/koder/internal/config"
)

func TestEngineConfigDerivesEachEngine(t *testing.T) {
	b := config.Default().Browser
	b.Chrome = config.BrowserChrome{Enabled: true, Executable: "/opt/chrome", Headed: true}
	b.UserChrome = config.BrowserUserChrome{Enabled: true}
	b.Obscura = config.BrowserObscura{Enabled: true, Stealth: true}
	b.Task = config.BrowserTask{ModelProviderID: "local", ModelID: "qwen", MaxSteps: 5}

	chrome := engineConfig(browserapi.EngineChrome, b)
	if !chrome.Enabled || chrome.Executable != "/opt/chrome" || !chrome.Headed || chrome.Attach != "" {
		t.Fatalf("chrome config = %#v", chrome)
	}
	user := engineConfig(browserapi.EngineUserChrome, b)
	if !user.Enabled || user.Attach != "auto" {
		t.Fatalf("user chrome should attach automatically by default: %#v", user)
	}
	obscura := engineConfig(browserapi.EngineObscura, b)
	if !obscura.Enabled || !obscura.Obscura.Stealth || obscura.Attach != "" {
		t.Fatalf("obscura config = %#v", obscura)
	}
	if chrome.TaskDecisionModelID != "qwen" || chrome.TaskMaxSteps != 5 {
		t.Fatalf("task settings not carried into the engine: %#v", chrome)
	}
}

func TestRouterOffersOnlyEnabledEngines(t *testing.T) {
	b := config.Default().Browser
	b.Chrome.Enabled = false
	b.UserChrome.Enabled = false
	b.Obscura.Enabled = true
	r := NewRouter(b, t.TempDir())
	if got := r.EnabledEngines(); !slices.Equal(got, []string{browserapi.EngineObscura}) {
		t.Fatalf("enabled engines = %v", got)
	}
	chat := browserapi.Chat{SessionID: "s", ChatID: "c"}
	_, err := r.NewTabIn(context.Background(), chat, browserapi.EngineChrome, "about:blank")
	if err == nil || !strings.Contains(err.Error(), "disabled") || !strings.Contains(err.Error(), "obscura") {
		t.Fatalf("opening a disabled engine should name the enabled ones, got %v", err)
	}
	_, err = r.NewTabIn(context.Background(), chat, "firefox", "about:blank")
	if err == nil || !strings.Contains(err.Error(), "unknown browser") {
		t.Fatalf("unknown engine error = %v", err)
	}
	if got := r.currentEngine(chat); got != browserapi.EngineObscura {
		t.Fatalf("a chat with no tab should work in the first enabled engine, got %q", got)
	}
}

func TestRouterRunsTasksThroughChrome(t *testing.T) {
	r := NewRouter(config.Default().Browser, t.TempDir())
	chat := browserapi.Chat{SessionID: "s", ChatID: "c"}
	r.setCurrent(chat, browserapi.EngineObscura)
	if got := r.taskEngine(chat); got != browserapi.EngineChrome {
		t.Fatalf("a chat in Obscura should run tasks through Chrome, got %q", got)
	}
}

// TestRouterDrivesObscura opens a tab in a real Obscura server through the
// router, reads it, and checks that stopping the router ends the server.
func TestRouterDrivesObscura(t *testing.T) {
	if _, err := exec.LookPath(obscuraExecutable); err != nil {
		t.Skip("obscura is not installed")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>Router page</title></head><body><h1>Hello from the router</h1><button>Press</button></body></html>`))
	}))
	defer page.Close()

	b := config.Default().Browser
	b.Chrome.Enabled = false
	b.Obscura.Enabled = true
	r := NewRouter(b, t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	defer func() { _ = r.Stop(context.Background()) }()

	chat := browserapi.Chat{SessionID: "s", ChatID: "c"}
	tab, err := r.NewTabIn(ctx, chat, browserapi.EngineObscura, page.URL)
	if err != nil {
		t.Fatalf("open obscura tab: %v", err)
	}
	if tab.Browser != browserapi.EngineObscura {
		t.Fatalf("tab browser = %q", tab.Browser)
	}
	snap, err := r.Snapshot(ctx, chat, "", 0, 4000)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if !strings.Contains(snap.Text, "Hello from the router") {
		t.Fatalf("snapshot did not read the page: %q", snap.Text)
	}
	tabs, err := r.Tabs(ctx, chat)
	if err != nil {
		t.Fatalf("tabs: %v", err)
	}
	if !slices.ContainsFunc(tabs, func(t browserapi.Tab) bool {
		return t.ID == tab.ID && t.Browser == browserapi.EngineObscura && t.Selected
	}) {
		t.Fatalf("tabs should list the selected obscura tab: %#v", tabs)
	}
	status := r.Status(ctx, chat)
	if status.State != stateRunning || status.Executable != obscuraDisplayName || status.Attached {
		t.Fatalf("obscura status = %#v", status)
	}

	server := r.Engine(browserapi.EngineObscura).obscuraServerForTest()
	if server == nil {
		t.Fatal("the obscura engine should own a server while running")
	}
	if err := r.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	select {
	case <-server.done:
	case <-time.After(10 * time.Second):
		t.Fatal("stopping the router should end the obscura server")
	}
}

// A timed-out operation resets the browser. For Obscura that must stop the
// server Koder started, and tell the web UI the tabs are gone so it does
// not keep offering previews of them.
func TestResettingObscuraStopsItsServer(t *testing.T) {
	if _, err := exec.LookPath(obscuraExecutable); err != nil {
		t.Skip("obscura is not installed")
	}
	b := config.Default().Browser
	b.Chrome.Enabled, b.Obscura.Enabled = false, true
	r := NewRouter(b, t.TempDir())
	defer func() { _ = r.Stop(context.Background()) }()
	changed := make(chan struct{}, 8)
	r.OnTabsChange(func() { changed <- struct{}{} })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	chat := browserapi.Chat{SessionID: "s", ChatID: "c"}
	tab, err := r.NewTabIn(ctx, chat, browserapi.EngineObscura, "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	m := r.Engine(browserapi.EngineObscura)
	server := m.obscuraServerForTest()
	if server == nil {
		t.Fatal("no obscura server after opening a tab")
	}
	for len(changed) > 0 {
		<-changed
	}

	m.invalidateUnhealthyBrowser(nil, m.browserContext(), context.DeadlineExceeded)

	select {
	case <-server.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the reset left the obscura server running")
	}
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("the reset did not report the lost tabs")
	}
	if _, err := r.ScreenshotTab(ctx, chat, tab.ID, "jpeg", 72); err == nil {
		t.Fatal("a reset tab still answered a preview")
	}
	// The next action starts one fresh server.
	if _, err := r.NewTabIn(ctx, chat, browserapi.EngineObscura, "about:blank"); err != nil {
		t.Fatalf("reopen after reset: %v", err)
	}
	if next := m.obscuraServerForTest(); next == nil || next == server {
		t.Fatal("no fresh obscura server after reset")
	}
}
