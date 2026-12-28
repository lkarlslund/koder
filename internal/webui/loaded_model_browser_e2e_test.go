package webui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/lkarlslund/koder/internal/app"
	"github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/domain"
)

// A model-swapping server refuses the chat's model while it has another one
// loaded and busy. Both the retry banner and the failed-turn banner offer the
// loaded model, and using it switches the chat and carries on.
func TestFailedRequestOffersTheProvidersLoadedModel(t *testing.T) {
	chromium := chromiumForTest(t)
	var (
		mu        sync.Mutex
		requested []string
	)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			_, _ = io.WriteString(w, `{"data":[{"id":"model","loaded":false},{"id":"vendor/loaded-model","loaded":true}]}`)
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			requested = append(requested, body.Model)
			mu.Unlock()
			if body.Model != "vendor/loaded-model" {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"code":"model_switch_blocked","message":"model vendor/loaded-model is serving 1 request(s); switching to model needs it idle for 60 s (retry later)"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"Hello from the loaded model"}}],"usage":{"total_tokens":1}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)
	ctrl, _, _ := newTestControllerAndEngine(t, t.TempDir(), provider.URL+"/v1")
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

	selection := app.Selection{SessionID: state.Session.ID, ChatID: state.ActiveChatID}
	if err := chromedp.Run(browserCtx,
		chromedp.EmulateViewport(1440, 1000),
		chromedp.Navigate(server.URL()+"/s/"+string(state.Session.ID)+"/c/"+string(state.ActiveChatID)),
		chromedp.WaitVisible(`.composer`, chromedp.ByQuery),
	); err != nil {
		t.Fatalf("open page: %v", err)
	}
	if err := ctrl.SendPromptWithKindSelection(context.Background(), selection, chat.QueueKindUser, "Hello", nil); err != nil {
		t.Fatal(err)
	}

	type banner struct {
		Visible    bool
		Note       string
		Use        []string
		Continue   bool
		Headline   string
		ErrorShown bool
	}
	read := func(selector string) string {
		return `(() => {
			const el = document.querySelector('` + selector + `');
			const visible = b => !!b && !!b.offsetParent && !b.disabled;
			return {
				Visible: !!el?.offsetParent,
				Note: el?.querySelector('.retry-banner-suggestion')?.offsetParent ? el.querySelector('.retry-banner-suggestion').textContent.trim() : '',
				Use: Array.from(el?.querySelectorAll('[data-use-loaded-model]') || []).filter(visible).map(b => b.textContent.trim()),
				Continue: visible(Array.from(el?.querySelectorAll('button') || []).find(b => b.textContent.trim() === 'Continue')),
				Headline: el?.querySelector('.retry-banner-headline')?.textContent.trim() || '',
				ErrorShown: !!el?.querySelector('.retry-banner-error')?.textContent.includes('model_switch_blocked'),
			};
		})()`
	}
	shots := os.Getenv("KODER_UI_SHOTS")
	capture := func(name, visible string) {
		if shots == "" {
			return
		}
		for _, width := range []int64{1440, 820, 420} {
			var shot []byte
			if err := chromedp.Run(browserCtx,
				chromedp.EmulateViewport(width, 900),
				chromedp.Poll(visible, nil, chromedp.WithPollingTimeout(5*time.Second)),
				chromedp.Sleep(200*time.Millisecond),
				chromedp.CaptureScreenshot(&shot),
			); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(shots, fmt.Sprintf("%s-%d.png", name, width)), shot, 0o644)
		}
		if err := chromedp.Run(browserCtx, chromedp.EmulateViewport(1440, 1000)); err != nil {
			t.Fatal(err)
		}
	}

	const retryShown = `!!document.querySelector('[data-retry] [data-use-loaded-model]')?.offsetParent`
	var retrying banner
	if err := chromedp.Run(browserCtx,
		chromedp.Poll(retryShown, nil, chromedp.WithPollingTimeout(10*time.Second)),
		chromedp.Evaluate(read("[data-retry]"), &retrying),
	); err != nil {
		t.Fatalf("retry banner with the loaded model: %v", err)
	}
	if !retrying.Visible || retrying.Note != "test has loaded-model loaded." || len(retrying.Use) != 1 || retrying.Use[0] != "Use loaded-model" {
		t.Fatalf("retry banner = %+v", retrying)
	}
	capture("loaded-model-retry", retryShown)

	const failureShown = `!!document.querySelector('[data-turn-failure]')?.offsetParent`
	var failed banner
	var retryGone bool
	if err := chromedp.Run(browserCtx,
		chromedp.Evaluate(`document.querySelector("[data-retry] .btn-outline-secondary").click()`, nil),
		chromedp.Poll(failureShown+` && !document.querySelector('[data-retry]')?.offsetParent`, nil, chromedp.WithPollingTimeout(5*time.Second)),
		chromedp.Evaluate(read("[data-turn-failure]"), &failed),
		chromedp.Evaluate(`!document.querySelector('[data-retry]')?.offsetParent`, &retryGone),
	); err != nil {
		t.Fatalf("failed-turn banner: %v", err)
	}
	if !retryGone || !failed.Visible || failed.Headline != "The last turn failed" || !failed.ErrorShown || failed.Note != "test has loaded-model loaded." || len(failed.Use) != 1 || !failed.Continue {
		t.Fatalf("failed-turn banner = %+v, retry banner gone = %v", failed, retryGone)
	}
	capture("loaded-model-failed", failureShown)

	if err := chromedp.Run(browserCtx,
		chromedp.Evaluate(`document.querySelector("[data-turn-failure] [data-use-loaded-model]").click()`, nil),
		chromedp.Poll(`!document.querySelector('[data-turn-failure]')?.offsetParent && document.querySelector('.transcript')?.textContent.includes('Hello from the loaded model')`, nil, chromedp.WithPollingTimeout(10*time.Second)),
	); err != nil {
		after, _ := ctrl.StateForSelection(context.Background(), selection)
		t.Fatalf("use the loaded model: %v; status=%v text=%q", err, after.Snapshot.Status, after.Snapshot.StatusText)
	}
	after, err := ctrl.StateForSelection(context.Background(), selection)
	if err != nil {
		t.Fatal(err)
	}
	if after.Snapshot.Chat.ModelID != "vendor/loaded-model" || after.Snapshot.Status != chat.StatusIdle || after.Snapshot.ModelSuggestion != nil {
		t.Fatalf("after using the loaded model: model=%q status=%v suggestion=%+v", after.Snapshot.Chat.ModelID, after.Snapshot.Status, after.Snapshot.ModelSuggestion)
	}
	mu.Lock()
	last := requested[len(requested)-1]
	mu.Unlock()
	if last != "vendor/loaded-model" {
		t.Fatalf("last request asked for %q", last)
	}
	answered := false
	for _, item := range after.Snapshot.Timeline {
		if message, ok := item.Content.(domain.AssistantMessage); ok && strings.Contains(message.Text, "Hello from the loaded model") {
			answered = true
		}
	}
	if !answered {
		t.Fatal("the continued turn left no answer from the loaded model")
	}
}
