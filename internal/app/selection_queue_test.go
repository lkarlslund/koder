package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/tools"
)

func queueTestUpdate(chatID, itemID id.ID, status chat.Status, event *domain.Event) Event {
	update := chat.Update{
		Event:    event,
		Snapshot: chat.Snapshot{Chat: domain.Chat{ID: chatID}, Status: status},
		Status:   status,
	}
	if itemID != "" {
		update.Item = domain.TimelineItem{ID: itemID, Content: domain.AssistantMessage{Text: string(itemID) + " " + string(status)}}
	}
	return Event{Type: "chat_delta", Payload: update}
}

func drainSelectionQueue(t *testing.T, q *selectionQueue) []chat.Update {
	t.Helper()
	q.close()
	var out []chat.Update
	for {
		event, ok := q.next(nil)
		if !ok {
			return out
		}
		update, ok := event.Payload.(chat.Update)
		if !ok {
			t.Fatalf("payload %T, want chat.Update", event.Payload)
		}
		out = append(out, update)
	}
}

// A reader that falls behind still gets every item that changed, each in its
// latest state, and the chat's status never steps back to an older one.
func TestSelectionQueueKeepsLatestStateOfEveryChange(t *testing.T) {
	q := newSelectionQueue()
	for i := range 500 {
		q.put(queueTestUpdate("c", id.ID(fmt.Sprintf("item-%03d", i%50)), chat.Status(fmt.Sprintf("s%03d", i)), nil))
	}
	got := drainSelectionQueue(t, q)
	if len(got) != 50 {
		t.Fatalf("got %d updates, want one per changed item (50)", len(got))
	}
	for idx, update := range got {
		wantStatus := chat.Status(fmt.Sprintf("s%03d", 450+idx))
		if update.Status != wantStatus {
			t.Fatalf("update %d has status %q, want %q: statuses must keep their order", idx, update.Status, wantStatus)
		}
		if text := update.Item.Content.(domain.AssistantMessage).Text; text != string(update.Item.ID)+" "+string(wantStatus) {
			t.Fatalf("item %s carries %q, want its latest state", update.Item.ID, text)
		}
	}
}

func TestSelectionQueueMergesUpdatesToOneItem(t *testing.T) {
	delta := func(kind domain.EventKind, text string) *domain.Event {
		return &domain.Event{Kind: kind, Text: text, Item: domain.TimelineItem{ID: "a"}}
	}
	t.Run("appends join into one append", func(t *testing.T) {
		q := newSelectionQueue()
		q.put(queueTestUpdate("c", "a", "streaming", delta(domain.EventKindMessageDelta, "Hel")))
		q.put(queueTestUpdate("c", "a", "streaming", delta(domain.EventKindMessageDelta, "lo")))
		got := drainSelectionQueue(t, q)
		if len(got) != 1 || got[0].Event == nil || got[0].Event.Text != "Hello" {
			t.Fatalf("got %+v, want one append of \"Hello\"", got)
		}
	})
	t.Run("an append after another change sends the whole item", func(t *testing.T) {
		q := newSelectionQueue()
		q.put(queueTestUpdate("c", "a", "running", &domain.Event{Kind: domain.EventKindToolStart, Item: domain.TimelineItem{ID: "a"}}))
		q.put(queueTestUpdate("c", "a", "streaming", delta(domain.EventKindReasoning, "more")))
		got := drainSelectionQueue(t, q)
		if len(got) != 1 || got[0].Event != nil || !got[0].TranscriptChanged || got[0].Item.ID != "a" {
			t.Fatalf("got %+v, want the whole item without an append event", got)
		}
	})
	t.Run("appends of thinking and text send the whole item", func(t *testing.T) {
		q := newSelectionQueue()
		q.put(queueTestUpdate("c", "a", "thinking", delta(domain.EventKindReasoning, "hmm")))
		q.put(queueTestUpdate("c", "a", "streaming", delta(domain.EventKindMessageDelta, "Hi")))
		got := drainSelectionQueue(t, q)
		if len(got) != 1 || got[0].Event != nil {
			t.Fatalf("got %+v, want the whole item", got)
		}
	})
	t.Run("flags survive the merge", func(t *testing.T) {
		q := newSelectionQueue()
		first := queueTestUpdate("c", "", "idle", &domain.Event{Kind: domain.EventKindUsage})
		update := first.Payload.(chat.Update)
		update.QueueChanged = true
		update.Snapshot.ExecProcesses = []tools.ExecProcess{{}}
		first.Payload = update
		q.put(first)
		q.put(queueTestUpdate("c", "", "running", nil))
		got := drainSelectionQueue(t, q)
		if len(got) != 1 || !got[0].QueueChanged || !got[0].UsageChanged || len(got[0].Snapshot.ExecProcesses) != 1 || got[0].Status != "running" {
			t.Fatalf("got %+v, want the newer status with the older queue, usage and process changes", got)
		}
	})
}

func TestSelectionQueueTimelineReplacementSupersedesPendingUpdates(t *testing.T) {
	q := newSelectionQueue()
	q.put(queueTestUpdate("c", "a", "s1", nil))
	q.put(queueTestUpdate("other", "b", "s1", nil))
	q.put(Event{Type: "chat_delta", Payload: chat.Update{Event: &domain.Event{Kind: domain.EventKindError, Err: fmt.Errorf("boom")}, Snapshot: chat.Snapshot{Chat: domain.Chat{ID: "c"}}}})
	replace := queueTestUpdate("c", "", "s2", nil)
	update := replace.Payload.(chat.Update)
	update.ReplaceTimeline = true
	replace.Payload = update
	q.put(replace)
	got := drainSelectionQueue(t, q)
	if len(got) != 3 || got[0].Snapshot.Chat.ID != "other" || got[1].Event == nil || got[1].Event.Err == nil || !got[2].ReplaceTimeline {
		t.Fatalf("got %+v, want the other chat's update, the error, then the replacement", got)
	}
}

// A subscriber that stops reading while the chat keeps changing still gets
// the chat's final state once it reads again. The subscription used to drop
// events once 64 were waiting, so a status, a finished tool or a queued
// message could stay missing until the page was reloaded.
func TestSelectionSubscriberThatFallsBehindGetsTheFinalState(t *testing.T) {
	ctrl, _, _ := newTestControllerWithExec(t)
	ctx := context.Background()
	selection := controllerSelection(ctrl)
	events, unsub, err := ctrl.SubscribeSelection(ctx, selection)
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()
	owner, err := ctrl.agent.LoadSession(ctx, selection.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := owner.Chat(ctx, selection.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	// Changes come at a steady pace, as a running turn makes them, so the
	// session's own buffers keep up and only this subscriber falls behind.
	const changes = 150
	for i := range changes {
		if _, err := rt.SetChatActivity(ctx, domain.ChatActivity{Summary: fmt.Sprintf("step %d", i)}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	want := fmt.Sprintf("step %d", changes-1)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatal("subscription closed")
			}
			if update, ok := event.Payload.(chat.Update); ok && update.Snapshot.Chat.ID == selection.ChatID && update.Snapshot.Chat.Activity.Summary == want {
				return
			}
		case <-deadline:
			t.Fatalf("never received the final activity %q", want)
		}
	}
}
