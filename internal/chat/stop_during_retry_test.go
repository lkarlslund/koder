package chat

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/retrywait"
)

// retryWaitRunner fails its first model request and waits to retry it the
// way modelruntime does, then answers every later request.
type retryWaitRunner struct {
	runtimeFakeRunner
	mu    sync.Mutex
	calls int
}

func (f *retryWaitRunner) CompleteModelRequest(ctx context.Context, _ domain.Session, _ domain.Chat, _ *provider.Client, out chan<- domain.Event, _ provider.ChatRequest, _ domain.TimelineItem) (ModelResponse, error) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.mu.Unlock()
	if call > 1 {
		return ModelResponse{Text: "done"}, nil
	}
	failure := errors.New("chat status 503: model switch blocked")
	out <- domain.Event{Kind: domain.EventKindStatus, Text: "Server error 503, waiting to retry", Meta: map[string]string{
		domain.EventMetaRetry:        domain.EventRetryWaiting,
		domain.EventMetaRetryAt:      time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano),
		domain.EventMetaRetryAttempt: strconv.Itoa(1),
		domain.EventMetaRetryMax:     strconv.Itoa(10),
		domain.EventMetaRetryReason:  "Server error 503",
		domain.EventMetaRetryError:   failure.Error(),
	}}
	// Whether the wait ends by giving up or by running out, this runner's
	// retry fails the turn.
	_ = retrywait.FromContext(ctx).Wait(ctx, time.Minute, nil)
	return ModelResponse{}, failure
}

func (f *retryWaitRunner) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func waitForChat(t *testing.T, rt *Chat, what string, done func(Snapshot) bool) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for !done(rt.Snapshot()) {
		select {
		case <-deadline:
			snapshot := rt.Snapshot()
			t.Fatalf("timed out waiting for %s; status=%q active=%v queue=%d", what, snapshot.Status, snapshot.Active, len(snapshot.QueuedInputs))
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// A stop asked for while the turn waits to retry ends the wait, and the
// failed turn does not leave the stop behind to block the next message.
func TestStopWhileWaitingToRetryLetsTheNextMessageRun(t *testing.T) {
	st := openTestStore(t)
	session, chatRecord, _ := createSessionWithPlan(t, st)
	runner := &retryWaitRunner{}
	rt := newTestChat(t, st, session, chatRecord, runner)

	rt.Enqueue(QueueItem{Kind: QueueKindUser, Text: "first"})
	waitForChat(t, rt, "the retry wait", func(s Snapshot) bool { return s.Retry != nil })

	rt.StopAfterCurrentTurn()
	waitForChat(t, rt, "the failed turn", func(s Snapshot) bool { return s.Status == StatusErrored && !s.Active })

	rt.Enqueue(QueueItem{Kind: QueueKindUser, Text: "retry"})
	waitForChat(t, rt, "the next message to run", func(s Snapshot) bool {
		return runner.callCount() == 2 && s.Status == StatusIdle && !s.Active && len(s.QueuedInputs) == 0
	})
}

// Giving up on the retry after a stop is what the person did in the chat
// that got stuck: the stop, then Cancel on the retry banner.
func TestGiveUpRetryAfterStopLetsTheNextMessageRun(t *testing.T) {
	st := openTestStore(t)
	session, chatRecord, _ := createSessionWithPlan(t, st)
	runner := &retryWaitRunner{}
	rt := newTestChat(t, st, session, chatRecord, runner)

	rt.Enqueue(QueueItem{Kind: QueueKindUser, Text: "first"})
	waitForChat(t, rt, "the retry wait", func(s Snapshot) bool { return s.Retry != nil })

	rt.StopAfterCurrentTurn()
	rt.GiveUpRetry()
	waitForChat(t, rt, "the failed turn", func(s Snapshot) bool { return s.Status == StatusErrored && !s.Active })

	rt.Enqueue(QueueItem{Kind: QueueKindUser, Text: "retry"})
	waitForChat(t, rt, "the next message to run", func(s Snapshot) bool {
		return runner.callCount() == 2 && s.Status == StatusIdle && !s.Active && len(s.QueuedInputs) == 0
	})
}
