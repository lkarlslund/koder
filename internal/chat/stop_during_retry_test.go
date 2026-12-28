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
	// suggestion, when set, is offered with the retry wait and the failure,
	// as modelruntime does when the provider has other models loaded.
	suggestion *ModelSuggestion
}

func (f *retryWaitRunner) CompleteModelRequest(ctx context.Context, _ domain.Session, _ domain.Chat, _ *provider.Client, out chan<- domain.Event, _ provider.ChatRequest, _ domain.TimelineItem) (ModelResponse, error) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.mu.Unlock()
	if call > 1 {
		return ModelResponse{Text: "done"}, nil
	}
	var failure error = errors.New("chat status 503: model switch blocked")
	evt := domain.Event{Kind: domain.EventKindStatus, Text: "Server error 503, waiting to retry", Meta: map[string]string{
		domain.EventMetaRetry:        domain.EventRetryWaiting,
		domain.EventMetaRetryAt:      time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano),
		domain.EventMetaRetryAttempt: strconv.Itoa(1),
		domain.EventMetaRetryMax:     strconv.Itoa(10),
		domain.EventMetaRetryReason:  "Server error 503",
		domain.EventMetaRetryError:   failure.Error(),
	}}
	if f.suggestion != nil {
		f.suggestion.AddToMeta(evt.Meta)
		failure = &ModelSuggestionError{Err: failure, Suggestion: *f.suggestion}
	}
	out <- evt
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

// The models a provider had loaded are offered while the turn waits to retry
// and after it fails, and the next turn drops the offer.
func TestFailedTurnOffersTheLoadedModelsUntilTheNextTurn(t *testing.T) {
	st := openTestStore(t)
	session, chatRecord, _ := createSessionWithPlan(t, st)
	runner := &retryWaitRunner{suggestion: &ModelSuggestion{ProviderID: "quench6k", Models: []string{"nemo"}}}
	rt := newTestChat(t, st, session, chatRecord, runner)
	offersNemo := func(s Snapshot) bool {
		return s.ModelSuggestion != nil && s.ModelSuggestion.ProviderID == "quench6k" && len(s.ModelSuggestion.Models) == 1 && s.ModelSuggestion.Models[0] == "nemo"
	}

	rt.Enqueue(QueueItem{Kind: QueueKindUser, Text: "first"})
	waitForChat(t, rt, "the offer during the retry wait", func(s Snapshot) bool { return s.Retry != nil && offersNemo(s) })

	rt.GiveUpRetry()
	waitForChat(t, rt, "the offer after the failure", func(s Snapshot) bool { return s.Status == StatusErrored && !s.Active && offersNemo(s) })

	rt.Enqueue(QueueItem{Kind: QueueKindUser, Text: "retry"})
	waitForChat(t, rt, "the next turn to drop the offer", func(s Snapshot) bool {
		return runner.callCount() == 2 && s.Status == StatusIdle && s.ModelSuggestion == nil
	})
}
