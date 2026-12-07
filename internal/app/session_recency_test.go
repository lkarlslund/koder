package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/provider"
)

func listedSessionUpdatedAt(t *testing.T, ctrl *Controller, sessionID id.ID) time.Time {
	t.Helper()
	state, err := ctrl.ManageableSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range append(state.Sessions, state.QuickChats...) {
		if item.ID == sessionID {
			return item.UpdatedAt
		}
	}
	t.Fatalf("session %s is not listed", sessionID)
	return time.Time{}
}

// Sending a message to the chat that is already open counts as using its
// session, so the session picker lists it by that time.
func TestSendingAMessageMarksTheSessionUsed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"done"},"finish_reason":"stop"}],"usage":{"total_tokens":2}}`)
	}))
	t.Cleanup(server.Close)
	ctrl, _ := newPersistentTestControllerWithConfig(t, func(cfg *config.Config) {
		cfg.Providers = map[string]config.Provider{
			"test": {Kind: provider.ProviderKindCompatible, BaseURL: server.URL + "/v1", Timeout: 5 * time.Second},
		}
	})
	ctx := context.Background()
	selection := controllerSelection(ctrl)
	// The first turn of a new session also stores what it found in
	// AGENTS.md, which bumps the time on its own; measure the second.
	if err := ctrl.SendPromptWithKindSelection(ctx, selection, chat.QueueKindUser, "Hello", nil); err != nil {
		t.Fatal(err)
	}
	waitChatIdle(t, ctrl, selection)
	before := listedSessionUpdatedAt(t, ctrl, selection.SessionID)
	time.Sleep(5 * time.Millisecond)

	if err := ctrl.SendPromptWithKindSelection(ctx, selection, chat.QueueKindUser, "Again", nil); err != nil {
		t.Fatal(err)
	}
	waitChatIdle(t, ctrl, selection)

	if after := listedSessionUpdatedAt(t, ctrl, selection.SessionID); !after.After(before) {
		t.Fatalf("session last used %v did not move past %v after a message", after, before)
	}
}
