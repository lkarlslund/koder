package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/browserapi"
	chatpkg "github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/modeltest"
	"github.com/lkarlslund/koder/internal/store"
)

// After a failed turn, a browser idle notice must not start another turn:
// it would only send the failing request again.
func TestBrowserIdleNoticeDoesNotRestartAFailedChat(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"request refused"}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{"test": {BaseURL: server.URL + "/v1", Timeout: time.Second}}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	engine := New(cfg, st, nil)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := defaultChatForSession(t, st, session.ID)
	// The notice goes to the chat the registry holds, so run the turn there.
	rt, err := engine.registry.Chat(context.Background(), session.ID, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	rt.Enqueue(chatpkg.QueueItem{Kind: chatpkg.QueueKindUser, Text: "hello"})
	deadline := time.Now().Add(2 * time.Second)
	for rt.Snapshot().Status != chatpkg.StatusErrored || rt.Snapshot().Active {
		if time.Now().After(deadline) {
			t.Fatalf("turn did not fail: status=%v", rt.Snapshot().Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	before := requests.Load()

	engine.deliverBrowserIdleNotification(browserapi.Chat{SessionID: session.ID, ChatID: chat.ID}, "event: browser idle (informational)")
	time.Sleep(200 * time.Millisecond)
	if got := requests.Load(); got != before {
		t.Fatalf("the notice sent %d more model requests", got-before)
	}
	if snapshot := rt.Snapshot(); snapshot.Active || len(snapshot.QueuedInputs) != 0 {
		t.Fatalf("the notice was queued or started a turn: active=%v queue=%d", snapshot.Active, len(snapshot.QueuedInputs))
	}
}
