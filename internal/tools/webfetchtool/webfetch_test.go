package webfetchtool

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/tools"
)

func TestWebFetchMarkdownAndRedirectMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/page", http.StatusFound)
		case "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>Example Title</title></head><body><h1>Guide</h1><p>Hello <a href="https://example.com/docs">docs</a>.</p><ul><li>One</li></ul></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	req, err := tools.Normalize(tools.Request{
		Tool: domain.ToolKindWebFetch,
		Args: map[string]string{"url": server.URL + "/start"},
	})
	if err != nil {
		t.Fatal(err)
	}

	result, err := tool{}.Call(context.Background(), tools.Options{Runtime: tools.Runtime{
		Workdir:    t.TempDir(),
		HTTPClient: server.Client(),
	}, Request: req})
	if err != nil {
		t.Fatal(err)
	}
	if result.Meta["format"] != "markdown" {
		t.Fatalf("expected default markdown format, got %q", result.Meta["format"])
	}
	if result.Meta["final_url"] != server.URL+"/page" {
		t.Fatalf("expected redirected final URL, got %q", result.Meta["final_url"])
	}
	if !strings.Contains(result.Output, "# Example Title") {
		t.Fatalf("expected markdown title, got %q", result.Output)
	}
	if !strings.Contains(result.Output, "[docs](https://example.com/docs)") {
		t.Fatalf("expected markdown link, got %q", result.Output)
	}
}

func TestWebFetchDefinitionDirectsRenderedPagesToBrowserTools(t *testing.T) {
	spec := tools.Info(domain.ToolKindWebFetch)
	for _, expected := range []string{"does not run JavaScript", "the browser tool", "action=open", "action=snapshot", "action=find"} {
		if !strings.Contains(spec.Usage, expected) {
			t.Fatalf("webfetch usage does not mention %q: %s", expected, spec.Usage)
		}
	}
	if strings.Contains(spec.Description, "rendered contents") {
		t.Fatalf("webfetch description incorrectly promises rendered contents: %s", spec.Description)
	}
}

func TestWebFetchTextAndHTMLFormats(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body><h1>Title</h1><p>Hello <strong>world</strong>.</p></body></html>`))
	}))
	defer server.Close()

	runtime := tools.Runtime{Workdir: t.TempDir(), HTTPClient: server.Client()}

	textReq, err := tools.Normalize(tools.Request{
		Tool: domain.ToolKindWebFetch,
		Args: map[string]string{"url": server.URL, "format": "text"},
	})
	if err != nil {
		t.Fatal(err)
	}
	textResult, err := tool{}.Call(context.Background(), tools.Options{Runtime: runtime, Request: textReq})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(textResult.Output, "<h1>") {
		t.Fatalf("expected extracted text output, got %q", textResult.Output)
	}
	if !strings.Contains(textResult.Output, "Hello world .") && !strings.Contains(textResult.Output, "Hello world.") {
		t.Fatalf("expected plain text output, got %q", textResult.Output)
	}

	htmlReq, err := tools.Normalize(tools.Request{
		Tool: domain.ToolKindWebFetch,
		Args: map[string]string{"url": server.URL, "format": "html"},
	})
	if err != nil {
		t.Fatal(err)
	}
	htmlResult, err := tool{}.Call(context.Background(), tools.Options{Runtime: runtime, Request: htmlReq})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(htmlResult.Output, "<h1>Title</h1>") {
		t.Fatalf("expected raw html output, got %q", htmlResult.Output)
	}
}

func TestWebFetchMaxCharsLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Repeat("a", 100)))
	}))
	defer server.Close()

	req, err := tools.Normalize(tools.Request{
		Tool: domain.ToolKindWebFetch,
		Args: map[string]string{"url": server.URL, "max_chars": "20"},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := tool{}.Call(context.Background(), tools.Options{Runtime: tools.Runtime{
		Workdir:    t.TempDir(),
		HTTPClient: server.Client(),
	}, Request: req})
	if err != nil {
		t.Fatal(err)
	}
	if result.Meta["truncated"] != "true" {
		t.Fatalf("expected truncated metadata, got %#v", result.Meta)
	}
	if !strings.Contains(result.Output, "... truncated") {
		t.Fatalf("expected truncated output footer, got %q", result.Output)
	}
}

// An error page is described by its title and the start of its text, not
// quoted as kilobytes of markup.
func TestWebFetchErrorPageIsSummarised(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Just a moment...</title><style>` + strings.Repeat("body{margin:0}", 500) + `</style><script>` + strings.Repeat("var a=1;", 500) + `</script></head><body><p>Checking your browser before accessing the site.</p>` + strings.Repeat("<div class=x></div>", 500) + `</body></html>`))
	}))
	defer server.Close()
	_, err := tool{}.Call(context.Background(), tools.Options{Runtime: tools.Runtime{HTTPClient: server.Client()}, Request: tools.Request{
		Tool: domain.ToolKindWebFetch,
		Args: map[string]string{"url": server.URL + "/blocked", "format": "markdown"},
	}})
	if err == nil {
		t.Fatal("expected an error")
	}
	want := "fetch status 403 (Just a moment...): Checking your browser before accessing the site."
	if err.Error() != want {
		t.Fatalf("error = %q\nwant %q", err.Error(), want)
	}
}
