package app

import (
	"slices"
	"sync"

	"github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/domain"
)

// execProcessesChanged stands in a selectionQueue for "the selected chat's
// processes changed". The subscriber turns it into a chat delta when it takes
// it, so a burst of process output costs one process listing, not one each.
const execProcessesChanged = "exec_processes_changed"

// selectionQueue holds the events a selected-session subscriber has not taken
// yet. The session must never wait on a browser, and a browser may be slow,
// so put never blocks; it never drops either. A newer update to the same chat
// item, or to the same chat's metadata, replaces the pending one and moves to
// the back. A slow reader so gets the latest state of everything that changed,
// in the order it last changed, and chat status never goes backwards.
type selectionQueue struct {
	mu      sync.Mutex
	entries []queuedEvent
	closed  bool
	ready   chan struct{}
}

type queuedEvent struct {
	key   string
	event Event
}

func newSelectionQueue() *selectionQueue {
	return &selectionQueue{ready: make(chan struct{}, 1)}
}

func (q *selectionQueue) put(event Event) {
	key := selectionEventKey(event)
	q.mu.Lock()
	if update, ok := event.Payload.(chat.Update); ok && update.ReplaceTimeline {
		// The replacement carries the chat's whole state, so pending updates
		// to it are stale.
		chatID := update.Snapshot.Chat.ID
		q.entries = slices.DeleteFunc(q.entries, func(entry queuedEvent) bool {
			pending, ok := entry.event.Payload.(chat.Update)
			return ok && entry.key != "" && pending.Snapshot.Chat.ID == chatID
		})
	}
	if key != "" {
		if idx := slices.IndexFunc(q.entries, func(entry queuedEvent) bool { return entry.key == key }); idx >= 0 {
			event = mergeSelectionEvents(q.entries[idx].event, event)
			q.entries = slices.Delete(q.entries, idx, idx+1)
		}
	}
	q.entries = append(q.entries, queuedEvent{key: key, event: event})
	q.mu.Unlock()
	q.signal()
}

// next returns the oldest pending event, waiting for one. It reports false
// once done closes, or once the queue is closed and empty.
func (q *selectionQueue) next(done <-chan struct{}) (Event, bool) {
	for {
		q.mu.Lock()
		if len(q.entries) > 0 {
			entry := q.entries[0]
			q.entries[0] = queuedEvent{}
			q.entries = q.entries[1:]
			q.mu.Unlock()
			return entry.event, true
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return Event{}, false
		}
		select {
		case <-q.ready:
		case <-done:
			return Event{}, false
		}
	}
}

func (q *selectionQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.signal()
}

func (q *selectionQueue) signal() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// selectionEventKey names what an event updates; events with the same key
// supersede each other. An empty key is never merged.
func selectionEventKey(event Event) string {
	switch event.Type {
	case "chat_delta":
		update, ok := event.Payload.(chat.Update)
		if !ok || update.ReplaceTimeline || (update.Event != nil && update.Event.Err != nil) {
			return ""
		}
		chatID := string(update.Snapshot.Chat.ID)
		if itemID := updateItemID(update); itemID != "" {
			return "item:" + chatID + ":" + itemID
		}
		return "chat:" + chatID
	case "planning_delta", "legacy_tasks_delta", "session_delta", execProcessesChanged:
		return event.Type
	default:
		return ""
	}
}

func updateItemID(update chat.Update) string {
	if update.Item.ID != "" {
		return string(update.Item.ID)
	}
	if update.Event != nil {
		return string(update.Event.Item.ID)
	}
	return ""
}

// mergeSelectionEvents folds a pending event into the newer one that
// supersedes it, keeping what the newer one alone would lose.
func mergeSelectionEvents(older, newer Event) Event {
	olderUpdate, ok := older.Payload.(chat.Update)
	if !ok {
		return newer
	}
	merged, ok := newer.Payload.(chat.Update)
	if !ok {
		return newer
	}
	merged.TranscriptChanged = merged.TranscriptChanged || olderUpdate.TranscriptChanged
	merged.QueueChanged = merged.QueueChanged || olderUpdate.QueueChanged
	merged.StatusChanged = merged.StatusChanged || olderUpdate.StatusChanged
	merged.ContextChanged = merged.ContextChanged || olderUpdate.ContextChanged
	merged.ApprovalsChanged = merged.ApprovalsChanged || olderUpdate.ApprovalsChanged
	merged.UsageChanged = merged.UsageChanged || olderUpdate.UsageChanged || isUsageEvent(olderUpdate.Event)
	if merged.Snapshot.ExecProcesses == nil {
		merged.Snapshot.ExecProcesses = olderUpdate.Snapshot.ExecProcesses
	}
	if merged.Snapshot.CronJobs == nil {
		merged.Snapshot.CronJobs = olderUpdate.Snapshot.CronJobs
	}
	if isStreamTextEvent(merged.Event) {
		if isStreamTextEvent(olderUpdate.Event) && olderUpdate.Event.Kind == merged.Event.Kind {
			// Both only append text: send the two pieces as one append.
			joined := *merged.Event
			joined.Text = olderUpdate.Event.Text + joined.Text
			merged.Event = &joined
		} else {
			// The reader may not have what the older update carried, so send
			// the whole item, which the newer update holds in full.
			merged.Event = nil
			merged.TranscriptChanged = true
		}
	}
	newer.Payload = merged
	return newer
}

func isUsageEvent(event *domain.Event) bool {
	return event != nil && event.Kind == domain.EventKindUsage
}
