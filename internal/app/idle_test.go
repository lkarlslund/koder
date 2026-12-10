package app

import (
	"context"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/tools/chattool"
)

// An archived chat never starts its queue, so notices left queued for it
// (such as exec updates sent after it was archived) must not keep Koder from
// counting as idle, or an upgrade waiting for idle waits forever.
func TestBusyReasonIgnoresQueueOfArchivedChat(t *testing.T) {
	ctrl, _ := newTestController(t)
	ctx := context.Background()
	selection := controllerSelection(ctrl)
	owner, err := ctrl.agent.LoadSession(ctx, selection.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := owner.NewChat(ctx, selection.ChatID, "Worker")
	if err != nil {
		t.Fatal(err)
	}
	chatID := rt.Snapshot().Chat.ID
	archived := true
	if _, _, err := owner.UpdateChat(ctx, chatID, chattool.UpdateRequest{Archived: &archived}); err != nil {
		t.Fatal(err)
	}
	rt.Enqueue(chat.QueueItem{Kind: chat.QueueKindSteer, Source: domain.UserMessageSourceExec, Text: "exec session still running"})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if status, err := owner.ChatStatus(ctx, chatID); err == nil && status.QueuedInputs == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the notice was not queued on the archived chat")
		}
	}

	if reason := ctrl.BusyReason(ctx); reason != "" {
		t.Fatalf("BusyReason = %q, want idle: the archived chat's queue never runs", reason)
	}
}
