package modelruntime

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	chatpkg "github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/retrywait"
)

// A model-swapping server that will not swap while another request runs
// answers 503. The retry status and the final error then name the models it
// has loaded, so the person can switch to one.
func TestRefusedModelSwapSuggestsTheLoadedModels(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"qwen","loaded":false},{"id":"nemo","loaded":true}]}`)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"code":"model_switch_blocked","message":"model nemo is serving 1 request(s); switching to qwen needs it idle for 60 s (retry later)"}}`)
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{"swap": {BaseURL: server.URL + "/v1", Timeout: time.Second}}
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "swap", ModelID: "qwen", SourceProviderID: "swap", SourceModelID: "qwen"})
	runtime := New(Config{Config: cfg})
	// The person gives up at the first retry wait.
	runtime.SetRetryPause(func(context.Context, time.Duration, func(time.Duration)) error { return retrywait.ErrGaveUp })
	client, err := provider.New("swap", cfg.Providers["swap"], nil)
	if err != nil {
		t.Fatal(err)
	}

	events := make(chan domain.Event, 16)
	session := domain.Session{ID: "session-test"}
	chat := domain.Chat{ID: "chat-test", SessionID: session.ID, ProviderID: "swap", ModelID: "qwen"}
	_, err = runtime.CompleteModelRequest(context.Background(), session, chat, client, events, provider.ChatRequest{
		Model:    "qwen",
		Messages: []provider.Message{{Role: provider.RoleUser, Content: "hello"}},
	}, domain.TimelineItem{ID: chatpkg.NewTimelineID(time.Now().UTC())})
	close(events)

	var suggested *chatpkg.ModelSuggestionError
	if !errors.As(err, &suggested) {
		t.Fatalf("error %v does not suggest a model", err)
	}
	if suggested.Suggestion.ProviderID != "swap" || !slices.Equal(suggested.Suggestion.Models, []string{"nemo"}) {
		t.Fatalf("suggestion = %#v", suggested.Suggestion)
	}
	var apiErr *provider.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("the suggestion hides the server's error: %v", err)
	}
	var retryMeta map[string]string
	for evt := range events {
		if evt.Meta[domain.EventMetaRetry] == domain.EventRetryWaiting {
			retryMeta = evt.Meta
		}
	}
	if retryMeta[domain.EventMetaLoadedModels] != "nemo" || retryMeta[domain.EventMetaLoadedProvider] != "swap" {
		t.Fatalf("retry status meta = %#v", retryMeta)
	}
}

// When the requested model is the loaded one, or the server does not say,
// there is nothing better to offer.
func TestNoSuggestionWhenTheRequestedModelIsLoaded(t *testing.T) {
	t.Parallel()

	for name, models := range map[string]string{
		"requested is loaded": `{"data":[{"id":"qwen","loaded":true},{"id":"nemo","loaded":true}]}`,
		"not reported":        `{"data":[{"id":"qwen"},{"id":"nemo"}]}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, models)
		}))
		client, err := provider.New("swap", config.Provider{BaseURL: server.URL + "/v1", Timeout: time.Second}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if suggestion, ok := loadedModelSuggestion(context.Background(), client, "swap", "qwen", &provider.APIError{StatusCode: 503}); ok {
			t.Errorf("%s: suggested %#v", name, suggestion)
		}
		server.Close()
	}
}

// An error the server sends inside a stream it answered 200 is retried and
// named as a server error, not as a dropped connection.
func TestStreamErrorIsRetriedAsAServerError(t *testing.T) {
	reason, retryable := retryReason(&provider.StreamError{Message: "cudaMalloc: CUDA error 2: out of memory"})
	if !retryable || reason != "Server error" {
		t.Fatalf("retryReason = %q, %v", reason, retryable)
	}
}
