package gosdk

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	log "github.com/oddin-gg/gosdk/internal/log"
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
	// barrierCalls counts the barrier calls; goneAtBarrier says the session's departure had been
	// told when the first one came.
	barrierCalls  int
	goneAtBarrier bool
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
	if a.barrierCalls == 1 {
		a.goneAtBarrier = len(a.factLog.of("gone")) > 0
	}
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
	return finalMarkerHarnessWith(t, buffer, timeout, false)
}

// finalMarkerHarnessWith is finalMarkerHarness, with the session's departure wired as a real
// session wires it when withGone: the test says when the consumer and the loop have exited
// (o.gone.consumerExited, o.gone.loopExited).
func finalMarkerHarnessWith(t *testing.T, buffer int, timeout time.Duration, withGone bool) (*oddsFeedSessionImpl, *delayedActor, *Client, *Subscription) {
	t.Helper()
	return finalMarkerHarnessMarkers(t, buffer, timeout, withGone, true)
}

// finalMarkerHarnessMarkers is finalMarkerHarnessWith with the recovery markers on or off.
func finalMarkerHarnessMarkers(t *testing.T, buffer int, timeout time.Duration, withGone, markers bool) (*oddsFeedSessionImpl, *delayedActor, *Client, *Subscription) {
	t.Helper()
	return finalMarkerHarnessConfig(t, buffer, timeout, withGone, Config{recoveryMarkers: markers})
}

// finalMarkerHarnessConfig is the harness with the Config the client is given.
func finalMarkerHarnessConfig(t *testing.T, buffer int, timeout time.Duration, withGone bool, cfg Config) (*oddsFeedSessionImpl, *delayedActor, *Client, *Subscription) {
	t.Helper()
	l := &factLog{}
	o := factSession(l, &stepClock{})
	if withGone {
		o.gone = &sessionGone{post: o.postGone}
	}
	o.msgCh = make(chan sessionEnvelope)
	c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger(), cfg: cfg}
	a := &delayedActor{factLog: l, c: c, release: make(chan struct{})}
	o.recoveryMessageProcessor = a
	sub := &Subscription{
		id: uuid.New(), messages: make(chan types.SessionMessage, buffer), closed: make(chan struct{}),
		underlying: &pumpFakeSession{respCh: o.msgCh, of: o}, client: c, pumpDone: make(chan struct{}),
		pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: timeout,
		watchTerminal: cfg.recoveryMarkers,
	}
	c.subs[sub.id] = sub
	c.opening = map[uuid.UUID]*Subscription{harnessSession: sub}
	c.wg.Add(1)
	go c.pumpSubscription(sub)
	// the pump ends with the test: one blocked on a full Messages() would run on, up to the
	// shutdown budget, into the next test that sets slowConsumerWarnInterval
	t.Cleanup(func() {
		if !sub.stopPump() {
			t.Error("the pump did not stop at the end of the test")
		}
	})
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
// marker is lost, and Close says so. The drain's flag is set by hand and Close is called only
// once the replay is admitted and the pump waits on the actor, so that the deadline cannot
// expire before the replay is handed over: the test does not depend on how fast it runs.
func TestFinalMarker_AnActorThatNeverCatchesUpIsReportedByClose(t *testing.T) {
	o, a, _, sub := finalMarkerHarness(t, 8, 300*time.Millisecond)
	sub.graceful.Store(true)
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)
	waitFor(t, func() bool { a.mu.Lock(); defer a.mu.Unlock(); return len(a.settled) == 1 }, "the settlement told to the actor")
	close(o.msgCh)
	readMessage(t, sub)
	waitFor(t, func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.barrierCalls == 1 }, "the pump waiting for the actor")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := sub.Close(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close = %v, want the deadline: the completed marker was lost", err)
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
	// the pump took the marker out of its queue: its next step is the send into the full Messages()
	waitFor(t, func() bool { return !sub.markersQueued() }, "the pump to take the marker and block on its send")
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

// The session's departure is told after its last settlement, and the actor has it before the
// pump takes the markers of its final flush: the pump waits for the departure, which waits for
// the consumer and the loop to have exited, and the barrier it asks for comes after it. A
// recovery that ends after that no longer awaits the session.
func TestFinalMarker_TheDepartureFollowsTheSettlementAndPrecedesTheBarrier(t *testing.T) {
	o, a, _, sub := finalMarkerHarnessWith(t, 8, 10*time.Second, true)
	closeErr := make(chan error, 1)
	go func() { closeErr <- sub.Close(t.Context()) }()
	waitFor(t, func() bool { return sub.graceful.Load() }, "the graceful drain started")
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)
	waitFor(t, func() bool { a.mu.Lock(); defer a.mu.Unlock(); return len(a.settled) == 1 }, "the settlement told to the actor")
	close(o.msgCh) // the stream ends; the consumer and the loop have not reported their exit yet
	readMessage(t, sub)
	time.Sleep(100 * time.Millisecond)
	a.mu.Lock()
	early := a.barrierCalls
	a.mu.Unlock()
	if early != 0 {
		t.Fatalf("barrier asked for %d times before the departure of the session could be told", early)
	}
	o.gone.consumerExited()
	o.gone.loopExited()
	waitFor(t, func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.barrierCalls == 1 }, "the pump asking for the barrier")
	a.mu.Lock()
	seen := a.goneAtBarrier
	a.mu.Unlock()
	if !seen {
		t.Fatal("the barrier was asked for before the departure of the session was told")
	}
	kinds := a.factLog.kinds()
	settled, gone := -1, -1
	for i, k := range kinds {
		switch k {
		case "snapshot-settled":
			settled = i
		case "gone":
			gone = i
		}
	}
	if settled < 0 || gone < settled {
		t.Fatalf("facts %v: the departure must come after the settlement", kinds)
	}
	close(a.release)
	m, ok := <-sub.Messages()
	if !ok || m.RecoveryMarker == nil || m.RecoveryMarker.RequestID != req {
		t.Fatalf("message = %+v, open = %v, want the marker of request %d", m, ok, req)
	}
	if err := <-closeErr; err != nil {
		t.Fatalf("Close = %v", err)
	}
}

// A consumer or loop that never reports its exit holds the departure back; the wait ends at the
// shutdown deadline, and Close says a marker may be missing.
func TestFinalMarker_ADepartureThatCannotBeToldIsBoundedByTheDeadline(t *testing.T) {
	o, a, _, sub := finalMarkerHarnessWith(t, 8, 300*time.Millisecond, true)
	closeErr := make(chan error, 1)
	go func() { closeErr <- sub.Close(t.Context()) }()
	waitFor(t, func() bool { return sub.graceful.Load() }, "the graceful drain started")
	close(o.msgCh) // the consumer and the loop never report
	select {
	case err := <-closeErr:
		if err == nil {
			t.Fatal("Close = nil although the departure could not be told")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return: the wait for the departure is unbounded")
	}
	if a.barrierCalls != 0 {
		t.Fatalf("barrier asked for %d times without the departure", a.barrierCalls)
	}
}

// What the pump of a graceful drain waits for is bounded by what the drain has left of its
// budget, not by a whole budget started at the end of the stream.
func TestFinalMarker_TheWaitIsBoundedByWhatTheDrainHasLeft(t *testing.T) {
	_, _, _, sub := finalMarkerHarness(t, 8, 10*time.Second)
	if got := sub.drainLeft(); got != 10*time.Second {
		t.Fatalf("drainLeft without a drain = %s, want the whole budget", got)
	}
	dl := time.Now().Add(250 * time.Millisecond)
	sub.drainBy.Store(&dl)
	if got := sub.drainLeft(); got <= 0 || got > 250*time.Millisecond {
		t.Fatalf("drainLeft = %s, want what is left of 250ms", got)
	}
	past := time.Now().Add(-time.Second)
	sub.drainBy.Store(&past)
	if got := sub.drainLeft(); got != 0 {
		t.Fatalf("drainLeft past the deadline = %s, want 0", got)
	}
}

// A marker the pump was sending into a full Messages() when it was stopped is lost: it is
// recorded, so that a close that finds the buffer empty afterwards (the consumer read it all
// after the pump was gone) does not report a clean drain.
func TestFinalMarker_AMarkerUnsentWhenThePumpStopsIsReportedByClose(t *testing.T) {
	_, _, _, sub := finalMarkerHarness(t, 1, 5*time.Second)
	sub.messages <- types.SessionMessage{} // full
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 5, Outcome: types.RecoveryMarkerCompleted})
	waitFor(t, func() bool { return !sub.markersQueued() }, "the pump taking the marker in hand")
	if !sub.stopPump() { // the pump is blocked on the marker send and stops
		t.Fatal("the pump did not stop")
	}
	if !sub.markersLost.Load() {
		t.Fatal("the unsent marker was not recorded")
	}
	<-sub.messages // the consumer reads the last message: the buffer is empty
	if err := sub.Close(t.Context()); err == nil {
		t.Fatal("Close = nil, but a marker was owed and never sent")
	}
}

// Markers still waiting in the queue when the pump is stopped are lost too.
func TestFinalMarker_MarkersQueuedWhenThePumpStopsAreReportedByClose(t *testing.T) {
	_, _, _, sub := finalMarkerHarness(t, 1, 5*time.Second)
	sub.messages <- types.SessionMessage{}
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 1})
	waitFor(t, func() bool { return !sub.markersQueued() }, "the pump taking the first marker in hand")
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 2}) // behind the one the pump is stuck on
	sub.stopPump()
	<-sub.messages
	if err := sub.Close(t.Context()); err == nil {
		t.Fatal("Close = nil, but two markers were owed and never sent")
	}
}

// closedActor stands for a recovery manager that is closed: its barrier says so.
type closedActor struct{ *factLog }

func (closedActor) Barrier(context.Context) error { return recovery.ErrManagerClosed }

// A closed recovery owes no marker: the wait for it is over, true, and a graceful close is clean.
func TestAwaitRecoveryFacts_AClosedManagerOwesNothing(t *testing.T) {
	o, _, _, sub := finalMarkerHarness(t, 8, 5*time.Second)
	o.recoveryMessageProcessor = closedActor{&factLog{}}
	if !o.awaitRecoveryFacts(make(chan struct{}), time.Second) {
		t.Fatal("awaitRecoveryFacts = false for a closed manager, which owes nothing")
	}
	closeErr := make(chan error, 1)
	go func() { closeErr <- sub.Close(t.Context()) }()
	waitFor(t, func() bool { return sub.graceful.Load() }, "the graceful drain started")
	close(o.msgCh)
	select {
	case err := <-closeErr:
		if err != nil {
			t.Fatalf("Close = %v, want a clean drain on a closed manager", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
}

// A pump that is stopped while it waits for the actor is released at once, and the wait says
// false: a marker may be missing.
func TestAwaitRecoveryFacts_AStoppedPumpIsReleasedFromTheWait(t *testing.T) {
	o, a, _, _ := finalMarkerHarness(t, 8, 5*time.Second) // the actor's barrier is never released
	stop := make(chan struct{})
	got := make(chan bool, 1)
	go func() { got <- o.awaitRecoveryFacts(stop, time.Minute) }()
	waitFor(t, func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.barrierCalls == 1 }, "the wait reaching the barrier")
	close(stop)
	select {
	case ok := <-got:
		if ok {
			t.Fatal("awaitRecoveryFacts = true for a wait that was stopped")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stopped wait did not return")
	}
}

// A recovery processor with no barrier has no handling to wait for: the facts told to it are
// the only ones, and they are posted: true.
func TestAwaitRecoveryFacts_AProcessorWithoutABarrierOwesNothing(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	if !o.awaitRecoveryFacts(make(chan struct{}), time.Second) {
		t.Fatal("awaitRecoveryFacts = false for a processor with no barrier")
	}
}

// With the markers off, a graceful close of an ordinary subscription waits for no recovery
// actor: the actor's barrier is never released here, and Close still returns nil promptly
// without asking for it.
func TestFinalMarker_AGracefulDrainWithMarkersOffSkipsTheRecoveryWait(t *testing.T) {
	o, a, c, sub := finalMarkerHarnessWith(t, 8, 10*time.Second, true)
	c.cfg.recoveryMarkers = false
	closeErr := make(chan error, 1)
	go func() { closeErr <- sub.Close(t.Context()) }()
	waitFor(t, func() bool { return sub.graceful.Load() }, "the graceful drain started")
	close(o.msgCh)
	o.gone.consumerExited()
	o.gone.loopExited()
	select {
	case err := <-closeErr:
		if err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close waited for the recovery actor although the markers are off")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.barrierCalls != 0 {
		t.Fatalf("barrier called %d times with the markers off", a.barrierCalls)
	}
}

// A graceful Close that won the race for the subscription's shutdown while the pump is blocked
// sending a marker: the terminal error of the session is not lost behind the drain's deadline.
func TestTerminalError_IsReportedByACloseThatWonTheShutdownWhileAMarkerSendIsBlocked(t *testing.T) {
	o, _, _, sub := finalMarkerHarness(t, 1, 300*time.Millisecond)
	sub.messages <- types.SessionMessage{} // full, and nobody reads
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 5, Outcome: types.RecoveryMarkerCompleted})
	closeErr := make(chan error, 1)
	go func() { closeErr <- sub.Close(t.Context()) }()
	waitFor(t, func() bool { return sub.graceful.Load() }, "the graceful drain started")
	boom := errors.New("terminal")
	o.setErr(boom) // the abort the watcher makes is a no-op: Close owns the shutdown
	select {
	case err := <-closeErr:
		if !errors.Is(err, boom) {
			t.Fatalf("Close = %v, want it to carry the terminal error", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close = %v, want it to carry the drain's deadline as well", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	if !errors.Is(sub.Err(), boom) {
		t.Fatalf("Err() = %v, want the terminal error", sub.Err())
	}
}

// A recovery marker blocked on a full Messages() warns about the slow consumer like any
// envelope does, once per detection window, and goes out when the consumer reads.
func TestMarkerSend_WarnsAboutASlowConsumerLikeAnEnvelope(t *testing.T) {
	oldInterval := slowConsumerWarnInterval
	slowConsumerWarnInterval = 20 * time.Millisecond
	defer func() { slowConsumerWarnInterval = oldInterval }()

	rec := &recordingHandler{}
	respCh := make(chan sessionEnvelope)
	c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: log.New(slog.New(rec)), cfg: Config{recoveryMarkers: true}}
	sub := &Subscription{
		id: uuid.New(), messages: make(chan types.SessionMessage, 1), closed: make(chan struct{}),
		underlying: &pumpFakeSession{respCh: respCh}, client: c, pumpDone: make(chan struct{}),
		pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: time.Second,
	}
	c.subs[sub.id] = sub
	sub.messages <- types.SessionMessage{} // full, and nobody reads
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 5, Outcome: types.RecoveryMarkerCompleted})
	c.wg.Add(1)
	go c.pumpSubscription(sub)
	t.Cleanup(func() { close(sub.pumpStop); <-sub.pumpDone })

	for deadline := time.Now().Add(5 * time.Second); count(rec.messages(), "subscription buffer full") < 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("slow-consumer warnings = %d, want >= 2; msgs=%v", count(rec.messages(), "subscription buffer full"), rec.messages())
		}
	}
	<-sub.messages
	m := <-sub.messages
	if m.RecoveryMarker == nil || m.RecoveryMarker.RequestID != 5 {
		t.Fatalf("message = %+v, want the marker of request 5", m)
	}
}

// With the markers off a terminal error of the session does not abort the subscription while
// the stream is open: the pump holds a delivery for a consumer that is late, and it still
// sends it (as StrategyThrow always did) before it sees the error at the close of the stream.
func TestTerminalError_WithMarkersOffDoesNotDropTheDeliveryThePumpHolds(t *testing.T) {
	o, _, _, sub := finalMarkerHarnessMarkers(t, 1, 50*time.Millisecond, false, false)
	sub.messages <- types.SessionMessage{} // full: the next delivery waits in the pump's hand
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), nil), types.AllMessageInterest, nil, false, nil, 0, 1)
	boom := errors.New("terminal")
	o.setErr(boom)
	select {
	case <-sub.Done():
		t.Fatal("the subscription was aborted at the terminal error while the pump held a delivery")
	case <-time.After(300 * time.Millisecond): // six times the shutdown budget
	}
	<-sub.Messages() // the late consumer reads: the held delivery is admitted
	m := readMessage(t, sub)
	if !replayOf(m) {
		t.Fatalf("held delivery = %+v, want the message the pump held", m)
	}
	close(o.msgCh)
	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done() did not close at the end of the stream")
	}
	if !errors.Is(sub.Err(), boom) {
		t.Fatalf("Err() = %v, want the terminal error", sub.Err())
	}
}

// The watcher of the terminal error follows the option: a subscription of a client with the
// markers on has it, one without does not.
func TestNewSubscription_ArmsTheTerminalWatcherOnlyWithMarkersOn(t *testing.T) {
	for _, on := range []bool{true, false} {
		c := &Client{cfg: Config{recoveryMarkers: on}}
		if got := c.newSubscription(&pumpFakeSession{}).watchTerminal; got != on {
			t.Fatalf("watchTerminal = %v with the markers %v", got, on)
		}
	}
}
