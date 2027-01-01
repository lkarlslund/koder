package browser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/browserapi"
	"github.com/lkarlslund/koder/internal/browserext"
	"github.com/lkarlslund/koder/internal/browserext/exttest"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/id"
)

// Koder drives its own tabs in the user's Chrome through its extension: it
// opens, reads, clicks in and closes them, follows their popups, and leaves
// the user's tabs alone, with no remote debugging prompt. Stopping and
// starting again needs nothing from the user either.
func TestExtensionDrivesTheUsersChrome(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mine":
			_, _ = w.Write([]byte(`<!doctype html><title>Users own tab</title><p>private</p>`))
		case "/popup":
			_, _ = w.Write([]byte(`<!doctype html><title>Koder popup</title>`))
		default:
			_, _ = w.Write([]byte(`<!doctype html><title>Koder page</title><p>agent content</p>
<button onclick="window.open('/popup','koder-popup','width=600,height=400')">Open</button>
<label>Name <input id="name"></label><input type="file" aria-label="Upload file"><button onclick="document.querySelector('output').textContent='hello '+document.querySelector('#name').value">Greet</button><output></output>`))
		}
	}))
	defer server.Close()

	relay := browserext.New(func() string { return exttest.Token })
	chromium := exttest.Chromium(t, relay, server.URL+"/mine")
	type page struct{ ID, Type, Title, URL string }
	pages := func() []string {
		t.Helper()
		resp, err := http.Get("http://127.0.0.1:" + chromium.DevToolsPort + "/json/list")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var targets []page
		if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, p := range targets {
			if p.Type == "page" {
				titles = append(titles, p.Title)
			}
		}
		slices.Sort(titles)
		return titles
	}
	waitPages := func(want ...string) []string {
		t.Helper()
		slices.Sort(want)
		got := pages()
		for deadline := time.Now().Add(5 * time.Second); !slices.Equal(got, want) && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			got = pages()
		}
		return got
	}

	cfg := config.Default().Browser
	cfg.Enabled = true
	cfg.Attach = AttachExtension
	manager := newEngineManager(browserapi.EngineUserChrome, cfg, t.TempDir())
	manager.SetExtension(relay)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	chat := browserapi.Chat{SessionID: id.New(), ChatID: id.New()}

	tab, err := manager.NewTab(ctx, chat, server.URL+"/koder")
	if err != nil {
		t.Fatalf("open a tab in the user's Chrome: %v", err)
	}
	if tab.Title != "Koder page" {
		t.Fatalf("new tab = %+v", tab)
	}
	if got := waitPages("Users own tab", "Koder page"); !slices.Equal(got, []string{"Koder page", "Users own tab"}) {
		t.Errorf("after connecting, Chrome's tabs are %q, want the user's and Koder's page", got)
	}
	if status := manager.Status(ctx, chat); !status.Attached || !status.Extension || status.State != stateRunning || !strings.Contains(status.Version, "Chrome") {
		t.Fatalf("status = %+v, want running in the user's Chrome through the extension", status)
	}
	snapshot, err := manager.Snapshot(ctx, chat, "", 0, 4000)
	if err != nil || !strings.Contains(snapshot.Text, "agent content") {
		t.Fatalf("snapshot = %+v, %v", snapshot, err)
	}
	if err := manager.Interact(ctx, chat, "fill", browserapi.Locator{Target: "Name", Role: "textbox"}, "Koder"); err != nil {
		t.Fatalf("fill: %v", err)
	}
	if err := manager.Interact(ctx, chat, "click", browserapi.Locator{Target: "Greet", Role: "button", Exact: true}, ""); err != nil {
		t.Fatalf("click: %v", err)
	}
	if value, err := manager.Evaluate(ctx, chat, `document.querySelector('output').textContent`); err != nil || value != `"hello Koder"` {
		t.Fatalf("after fill and click, output = %s, %v", value, err)
	}
	upload := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(upload, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := manager.Upload(ctx, chat, browserapi.Locator{Target: "Upload file"}, []string{upload}); err != nil {
		t.Errorf("upload: %v", err)
	} else if size, err := manager.Evaluate(ctx, chat, `document.querySelector('input[type=file]').files[0]?.size`); err != nil || size != `5` {
		t.Errorf("uploaded file size = %s, %v", size, err)
	}
	if shot, err := manager.Screenshot(ctx, chat, browserapi.Locator{}, false, "png", 0); err != nil || len(shot.Data) == 0 {
		t.Errorf("screenshot: %d bytes, %v", len(shot.Data), err)
	}

	if err := manager.Interact(ctx, chat, "click", browserapi.Locator{Target: "Open", Role: "button", Exact: true}, ""); err != nil {
		t.Fatalf("open a popup: %v", err)
	}
	var popup browserapi.Tab
	for deadline := time.Now().Add(10 * time.Second); popup.ID == "" && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		tabs, err := manager.Tabs(ctx, chat)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range tabs {
			if item.Title == "Koder popup" {
				popup = item
			}
		}
	}
	if popup.ID == "" {
		t.Fatalf("the popup is not among the chat's tabs; Chrome has %v", pages())
	}
	unowned, err := manager.Tabs(ctx, browserapi.Chat{})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range unowned {
		if strings.Contains(item.URL, "/mine") {
			t.Errorf("Koder lists the user's tab: %+v", item)
		}
	}
	if err := manager.CloseTab(ctx, chat, popup.ID); err != nil {
		t.Fatalf("close the popup: %v", err)
	}

	// Stopping closes Koder's tabs and leaves the user's; starting again
	// connects through the extension without asking anything.
	if err := manager.Stop(ctx); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if got := waitPages("Users own tab"); !slices.Equal(got, []string{"Users own tab"}) {
		t.Errorf("after disconnecting, Chrome's tabs are %q, want only the user's", got)
	}
	again, err := manager.NewTab(ctx, chat, server.URL+"/again")
	if err != nil || again.Title != "Koder page" {
		t.Fatalf("open a tab after reconnecting: %+v, %v", again, err)
	}
}
