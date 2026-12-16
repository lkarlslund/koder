package browser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/browserapi"
	"github.com/lkarlslund/koder/internal/config"
)

// TestSaveURLFetchesWithTheTabsCookies opens a page that sets a session
// cookie, then saves a file that needs it. A redirect to another host must
// not carry the cookie there.
func TestSaveURLFetchesWithTheTabsCookies(t *testing.T) {
	if _, err := exec.LookPath(obscuraExecutable); err != nil {
		t.Skip("obscura is not installed")
	}
	var otherHostCookie, otherHostSeen string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHostSeen, otherHostCookie = "yes", r.Header.Get("Cookie")
		_, _ = w.Write([]byte("mirror bytes"))
	}))
	defer other.Close()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "s3cret", Path: "/"})
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><a href="/firmware.zip">Download</a></body></html>`))
		case "/firmware.zip":
			if c, err := r.Cookie("session"); err != nil || c.Value != "s3cret" {
				http.Error(w, "MissingKey", http.StatusForbidden)
				return
			}
			if !strings.HasSuffix(r.Referer(), "/") || r.UserAgent() == "" || strings.HasPrefix(r.UserAgent(), "Go-http-client") {
				http.Error(w, "no browser headers", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", `attachment; filename="PA32UCX_MCM208.zip"`)
			_, _ = w.Write([]byte("PK firmware"))
		case "/mirror":
			// The other server listens on localhost, another host name.
			http.Redirect(w, r, strings.Replace(other.URL, "127.0.0.1", "localhost", 1)+"/file", http.StatusFound)
		}
	}))
	defer site.Close()

	b := config.Default().Browser
	b.Chrome.Enabled, b.Obscura.Enabled = false, true
	r := NewRouter(b, t.TempDir())
	defer func() { _ = r.Stop(context.Background()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	chat := browserapi.Chat{SessionID: "s", ChatID: "c"}
	if _, err := r.NewTabIn(ctx, chat, browserapi.EngineObscura, site.URL+"/"); err != nil {
		t.Fatal(err)
	}

	file, err := r.SaveURL(ctx, chat, site.URL+"/firmware.zip", 1<<20)
	if err != nil {
		t.Fatalf("save a cookie-gated file: %v", err)
	}
	if string(file.Data) != "PK firmware" || file.Name != "PA32UCX_MCM208.zip" || file.MIME != "application/zip" {
		t.Fatalf("saved %q as %q (%s)", file.Data, file.Name, file.MIME)
	}

	if _, err := r.SaveURL(ctx, chat, site.URL+"/firmware.zip", 4); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("a file over the limit should be refused, got %v", err)
	}

	mirrored, err := r.SaveURL(ctx, chat, site.URL+"/mirror", 1<<20)
	if err != nil {
		t.Fatalf("save through a redirect: %v", err)
	}
	if string(mirrored.Data) != "mirror bytes" || otherHostSeen != "yes" {
		t.Fatalf("redirect not followed: %q", mirrored.Data)
	}
	if strings.Contains(otherHostCookie, "s3cret") {
		t.Fatalf("the site's cookie reached another host: %q", otherHostCookie)
	}
}
