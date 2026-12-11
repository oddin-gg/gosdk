package gosdk

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// delayedActor stands for a recovery actor that is behind: the settlements told to it are
// kept, and applied (the request ends, which queues the marker) only when released, at the
// barrier the subscription's last flush waits on.
type delayedActor struct {
	*factLog
	c       *Client
	mu      sync.Mutex
	settled []int
	release chan struct{}
	// barrierCalls counts the barrier calls
	barrierCalls int
	// hold, when set, holds the posting of a settlement to the actor until it is closed
	hold chan struct{}
}

func (a *delayedActor) OnSnapshotCompleteSettled(ctx context.Context, s uuid.UUID, prod, req int) error {
	_ = a.factLog.OnSnapshotCompleteSettled(ctx, s, prod, req)
	if a.hold != nil {
		<-a.hold
	}
	a.mu.Lock()
	a.settled = append(a.settled, req)
	a.mu.Unlock()
	return nil
}

// Barrier returns once the actor has handled everything told before it.
func (a *delayedActor) Barrier(ctx context.Context) error {
	a.mu.Lock()
	a.barrierCalls++
	a.mu.Unlock()
	select {
	case <-a.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	a.mu.Lock()
	done := a.settled
	a.settled = nil
	a.mu.Unlock()
	for _, req := range done {
		a.c.onRequestEnd(recovery.RequestEnd{ProducerID: 3, RequestID: req, Completed: true, Sessions: []uuid.UUID{harnessSession}})
	}
	return nil
}

func finalMarkerHarness(t *testing.T, buffer int, timeout time.Duration) (*oddsFeedSessionImpl, *delayedActor, *Client, *Subscription) {
	t.Helper()
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.msgCh = make(chan sessionEnvelope)
	c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger(), cfg: Config{recoveryMarkers: true}}
	a := &delayedActor{factLog: l, c: c, release: make(chan struct{})}
	o.recoveryMessageProcessor = a
	sub := &Subscription{
		id: uuid.New(), messages: make(chan types.SessionMessage, buffer), closed: make(chan struct{}),
		underlying: &pumpFakeSession{respCh: o.msgCh, of: o}, client: c, pumpDone: make(chan struct{}),
		pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: timeout,
	}
	c.subs[sub.id] = sub
	c.opening = map[uuid.UUID]*Subscription{harnessSession: sub}
	c.wg.Add(1)
	go c.pumpSubscription(sub)
	return o, a, c, sub
}

// The last replay message settles and the stream reaches its end while the recovery actor has
// not handled the settlement yet: the final flush waits for the actor, so the completed
// marker arrives before Messages() closes, and Close reports a clean drain.
func TestFinalMarker_GracefulCloseDeliversTheMarkerOfTheLastSettlement(t *testing.T) {
	o, a, _, sub := finalMarkerHarness(t, 8, 10*time.Second)
	closeErr := make(chan error, 1)
	go func() { closeErr <- sub.Close(t.Context()) }()
	waitFor(t, func() bool { return sub.graceful.Load() }, "the graceful drain started")

	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)
	waitFor(t, func() bool { a.mu.Lock(); defer a.mu.Unlock(); return len(a.settled) == 1 }, "the settlement told to the actor")
	close(o.msgCh) // the stream ends: the actor has not handled the settlement

	if m := readMessage(t, sub); !replayOf(m) {
		t.Fatalf("first message = %+v, want the replay message", m)
	}
	waitFor(t, func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.barrierCalls == 1 }, "the pump waiting for the actor")
	select {
	case m, ok := <-sub.Messages():
		t.Fatalf("Messages() gave %+v (open=%v) before the actor handled the settlement", m, ok)
	case <-time.After(100 * time.Millisecond):
	}
	close(a.release) // the actor catches up
	m, ok := <-sub.Messages()
	if !ok || m.RecoveryMarker == nil || m.RecoveryMarker.RequestID != req || m.RecoveryMarker.Outcome != types.RecoveryMarkerCompleted {
		t.Fatalf("message = %+v, open = %v, want the completed marker of request %d", m, ok, req)
	}
	if _, ok := <-sub.Messages(); ok {
		t.Fatal("Messages() not closed after the marker")
	}
	if err := <-closeErr; err != nil {
		t.Fatalf("Close = %v, want a clean drain", err)
	}
}

// An actor that never catches up: the wait ends at the subscription's shutdown deadline, the
// marker is lost, and Close says so.
func TestFinalMarker_AnActorThatNeverCatchesUpIsReportedByClose(t *testing.T) {
	o, a, _, sub := finalMarkerHarness(t, 8, 300*time.Millisecond)
	closeErr := make(chan error, 1)
	go func() { closeErr <- sub.Close(t.Context()) }()
	waitFor(t, func() bool { return sub.graceful.Load() }, "the graceful drain started")
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)
	waitFor(t, func() bool { a.mu.Lock(); defer a.mu.Unlock(); return len(a.settled) == 1 }, "the settlement told to the actor")
	close(o.msgCh)
	readMessage(t, sub)
	select {
	case err := <-closeErr:
		if err == nil {
			t.Fatal("Close = nil, but the completed marker was lost")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return: the wait for the actor is unbounded")
	}
	select {
	case <-sub.pumpDone:
	case <-time.After(3 * time.Second):
		t.Fatal("the pump still waits for the actor after the subscription ended")
	}
}

// The settlement is still on its way to the actor (the session's worker has not posted it)
// when the stream ends: the barrier is asked for only after it was posted, or it would pass
// before the settlement and the marker would be lost.
func TestFinalMarker_TheBarrierFollowsTheSettlementStillOnItsWay(t *testing.T) {
	o, a, _, sub := finalMarkerHarness(t, 8, 10*time.Second)
	a.hold = make(chan struct{})
	close(a.release)
	closeErr := make(chan error, 1)
	go func() { closeErr <- sub.Close(t.Context()) }()
	waitFor(t, func() bool { return sub.graceful.Load() }, "the graceful drain started")
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)
	close(o.msgCh)
	readMessage(t, sub)
	time.Sleep(100 * time.Millisecond)
	a.mu.Lock()
	early := a.barrierCalls
	a.mu.Unlock()
	if early != 0 {
		t.Fatalf("barrier asked for %d times while a settlement was still being posted", early)
	}
	close(a.hold)
	m, ok := <-sub.Messages()
	if !ok || m.RecoveryMarker == nil || m.RecoveryMarker.RequestID != req {
		t.Fatalf("message = %+v, open = %v, want the marker of request %d", m, ok, req)
	}
	if err := <-closeErr; err != nil {
		t.Fatalf("Close = %v", err)
	}
}

// An abrupt end waits for no actor.
func TestFinalMarker_AnAbruptEndWaitsForNoBarrier(t *testing.T) {
	o, a, _, sub := finalMarkerHarness(t, 8, time.Second)
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)
	close(o.msgCh)
	<-sub.pumpDone
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.barrierCalls != 0 {
		t.Fatalf("barrier called %d times without a graceful drain", a.barrierCalls)
	}
}

// A terminal session error reaches the subscription even when the pump is blocked sending a
// marker into a full Messages(): Done() closes with the error, within the shutdown budget.
func TestTerminalError_ReachesTheSubscriptionWhileAMarkerSendIsBlocked(t *testing.T) {
	o, _, _, sub := finalMarkerHarness(t, 1, 300*time.Millisecond)
	sub.messages <- types.SessionMessage{} // full, and nobody reads
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 5, Outcome: types.RecoveryMarkerCompleted})
	time.Sleep(50 * time.Millisecond) // the pump is inside the blocked marker send
	boom := errors.New("terminal")
	o.setErr(boom)
	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done() did not close: the terminal error is hidden behind the blocked marker")
	}
	if !errors.Is(sub.Err(), boom) {
		t.Fatalf("Err() = %v, want the terminal error", sub.Err())
	}
}

// The same at the end of the stream: the closed stream's terminal error is looked at before
// the markers are flushed into a full buffer.
func TestTerminalError_IsLookedAtBeforeTheMarkersAreFlushedAtTheEndOfTheStream(t *testing.T) {
	boom := errors.New("terminal")
	respCh := make(chan sessionEnvelope)
	c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger(), cfg: Config{recoveryMarkers: true}}
	sub := &Subscription{
		id: uuid.New(), messages: make(chan types.SessionMessage, 1), closed: make(chan struct{}),
		underlying: &pumpFakeSession{respCh: respCh, err: boom}, client: c, pumpDone: make(chan struct{}),
		pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: 300 * time.Millisecond,
	}
	c.subs[sub.id] = sub
	sub.messages <- types.SessionMessage{}
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 5})
	<-sub.markerWake // only the end of the stream flushes it
	c.wg.Add(1)
	go c.pumpSubscription(sub)
	close(respCh)
	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done() did not close: the terminal error is hidden behind the blocked marker")
	}
	if !errors.Is(sub.Err(), boom) {
		t.Fatalf("Err() = %v, want the terminal error", sub.Err())
	}
}
