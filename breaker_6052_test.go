package gosdk

import (
	"context"
	"errors"
	goruntime "runtime"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// handedAtLeast reports whether the gate has registered at least n hand-overs, under its mutex.
func (g *completionGate) handedAtLeast(n uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.handed >= n
}

// Breaker cases for the recovery ordering: the gate, the markers, the recovery queue.

// failingBuilder cannot build a message: the session emits an unparsable one.
type failingBuilder struct{ fakeMessageBuilder } //nolint:unused // embedded for the rest of the builder interface

func (failingBuilder) BuildMessage(context.Context, *types.FeedMessage) (any, error) {
	return nil, errors.New("bad body")
}
func (failingBuilder) BuildUnparsableMessage(context.Context, *types.FeedMessage) types.UnparsableMessage {
	return unparsableStub{}
}

type unparsableStub struct{ types.UnparsableMessage }

// An unparsable replay message handed to the pump ahead of the snapshot_complete is a replay
// message of the recovery the consumer has not been handed: the snapshot_complete fact must
// wait for it like for any other message.
func TestBreaker_UnparsableReplayMessageHoldsTheSnapshotComplete(t *testing.T) {
	o, l, _, sub := orderHarness(t, 1)
	t0 := time.Unix(1_700_000_000, 0)
	o.processFeedMessage(t.Context(), oddsChangeFM(t0, nil), types.AllMessageInterest, nil, false, nil, 0, 1) // fills the buffer
	o.feedMessageFactory = failingBuilder{}
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(time.Second), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)
	// a settlement is posted to the recovery from the session's ordered worker: once a callback
	// posted after the receipt has run, one posted before it has too, so a regression that
	// bypassed the gate cannot hide behind the worker not having been scheduled yet
	barrier := make(chan struct{})
	o.notes.post(func() { close(barrier) })
	select {
	case <-barrier:
	case <-time.After(10 * time.Second):
		t.Fatal("the session's worker never ran")
	}
	if n := len(l.of("snapshot-settled")); n != 0 {
		t.Fatalf("settled through the snapshot_complete (%d) while the unparsable replay message is not in Messages(): buffer holds %d", n, len(sub.Messages()))
	}
	// the consumer drains the filler: the unparsable message is admitted, and only then does
	// the snapshot_complete settle, once
	if m := readMessage(t, sub); m.UnparsableMessage != nil {
		t.Fatalf("first message = %+v, want the filler", m)
	}
	if m := readMessage(t, sub); m.UnparsableMessage == nil {
		t.Fatalf("second message = %+v, want the unparsable replay message", m)
	}
	for deadline := time.Now().Add(10 * time.Second); len(l.of("snapshot-settled")) < 1; goruntime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatal("the snapshot_complete never settled although the unparsable replay message was admitted")
		}
	}
	if n := len(l.of("snapshot-settled")); n != 1 {
		t.Fatalf("settled %d times, want exactly once", n)
	}
}

// A replay message waits in the hand-over (the pump is busy with an older one) when the
// recovery fails: the failed marker must not overtake it.
func TestBreaker_FailedMarkerDoesNotOvertakeAReplayMessageWaitingForThePump(t *testing.T) {
	const rounds = 60
	for i := range rounds {
		o, _, c, sub := orderHarness(t, 1)
		t0 := time.Unix(1_700_000_000, 0)
		o.processFeedMessage(t.Context(), oddsChangeFM(t0, nil), types.AllMessageInterest, nil, false, nil, 0, 1)                  // filler in the buffer
		o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(time.Second), nil), types.AllMessageInterest, nil, false, nil, 0, 1) // in the pump's hand
		req := 9
		sent := make(chan struct{})
		go func() {
			o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(2*time.Second), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
			close(sent)
		}()
		// the third message is registered with the gate (under its mutex) before the end is told
		for deadline := time.Now().Add(5 * time.Second); !o.gate.handedAtLeast(3); goruntime.Gosched() {
			if time.Now().After(deadline) {
				t.Fatalf("round %d: the third message was never handed over", i)
			}
		}
		c.onRequestEnd(endOf(req, false, false, harnessSession))
		var got []types.SessionMessage
		for len(got) < 4 {
			got = append(got, readMessage(t, sub))
		}
		<-sent
		if got[3].RecoveryMarker == nil {
			t.Fatalf("round %d: the failed marker came before the replay message that had been handed over: %+v", i, got)
		}
	}
}

// The pump stops (subscription closed) while the replay message is unadmitted: the
// snapshot_complete is never admitted to recovery, nothing panics, nothing waits for ever.
func TestBreaker_PumpStoppedWithTheReplayUnadmittedNeverAdmitsTheSnapshotComplete(t *testing.T) {
	o, l, _, sub := orderHarness(t, 1)
	t0 := time.Unix(1_700_000_000, 0)
	o.processFeedMessage(t.Context(), oddsChangeFM(t0, nil), types.AllMessageInterest, nil, false, nil, 0, 1)
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(time.Second), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)
	sub.stopPump()
	<-sub.pumpDone
	sub.pumpStop = make(chan struct{}) // the harness cleanup closes it again
	// a callback posted to the session's ordered worker after the receipt has run once every
	// one posted before it has: no settlement can still be on its way
	barrier := make(chan struct{})
	o.notes.post(func() { close(barrier) })
	select {
	case <-barrier:
	case <-time.After(10 * time.Second):
		t.Fatal("the session's worker never ran")
	}
	if n := len(l.of("snapshot-complete")); n < 1 {
		t.Fatalf("the snapshot_complete receipt was not told (%d): the worker did not process it", n)
	}
	if n := len(l.of("snapshot-settled")); n != 0 {
		t.Fatalf("settled (%d) although the replay message was never admitted", n)
	}
	if _, ok := <-sub.messages; !ok {
		t.Fatal("buffer closed with the filler lost")
	}
	if _, ok := <-sub.messages; ok {
		t.Fatal("stream not closed after the pump stopped")
	}
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 1}) // after close: no panic
}

// Many replay messages and snapshot_completes against a real pump and a consumer that
// reads in bursts: every snapshot_complete fact comes after the processed facts of every
// message handed to the pump before it. Run under -race.
func TestBreaker_GateOrderUnderConcurrencyAndASlowConsumer(t *testing.T) {
	o, l, _, sub := orderHarness(t, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		n := 0
		for range sub.Messages() {
			n++
			if n%7 == 0 {
				goruntime.Gosched()
			}
		}
	}()
	t0 := time.Unix(1_700_000_000, 0)
	for round := 1; round <= 150; round++ {
		for k := range 3 {
			req := round
			o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(time.Duration(round*10+k)*time.Second), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
		}
		takeSnapshotComplete(t, o, round)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(l.of("snapshot-settled")) < 150 && time.Now().Before(deadline) {
		goruntime.Gosched()
	}
	processed := map[int]int{}
	for _, e := range l.snapshot() {
		switch e.kind {
		case "processed":
			processed[e.requestID]++
		case "snapshot-settled":
			if processed[e.requestID] != 3 {
				t.Fatalf("settlement through the snapshot_complete of %d posted after %d of its 3 replay messages settled", e.requestID, processed[e.requestID])
			}
		}
	}
	if n := len(l.of("snapshot-settled")); n != 150 {
		t.Fatalf("%d settlements, want 150", n)
	}
}

// --- the recovery queue ---

func statusEv(prod int, down bool) RecoveryEvent {
	return RecoveryEvent{Kind: RecoveryEventKindProducerStatus, ProducerStatus: fakeStatus{prod: prod, down: down}}
}

func completionEv(id int) RecoveryEvent {
	return RecoveryEvent{Kind: RecoveryEventKindEventRecovery, EventRecovery: fakeEventRecovery{requestID: id}}
}

// Pushes from many goroutines into a queue whose channel is tiny and read slowly: nothing is
// lost, Seq is 1, 2, 3, ... with no gap and no repeat.
func TestBreaker_QueueSeqRisesByOneUnderConcurrentPushes(t *testing.T) {
	var q recoveryQueue
	out := make(chan RecoveryEvent, 2)
	const workers, each = 8, 400
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				q.push(completionEv(w*each+i), out)
			}
		}()
	}
	seen := map[int]bool{}
	var prev uint64
	for n := 0; n < workers*each; n++ {
		select {
		case ev := <-out:
			if ev.Seq != prev+1 {
				t.Fatalf("Seq %d after %d", ev.Seq, prev)
			}
			prev = ev.Seq
			seen[ev.EventRecovery.RequestID()] = true
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d of %d completions arrived", n, workers*each)
		}
	}
	wg.Wait()
	if len(seen) != workers*each {
		t.Fatalf("%d distinct completions, want %d", len(seen), workers*each)
	}
	q.close()
}

// A burst far over the channel's capacity: every completion arrives, and the last status of
// each producer is the last one pushed, whatever statuses came in between.
func TestBreaker_QueueBurstKeepsEveryCompletionAndTheLastStatusPerProducer(t *testing.T) {
	var q recoveryQueue
	out := make(chan RecoveryEvent, 4)
	const completions = 3000
	last := map[int]bool{}
	for i := range completions {
		prod := i % 3
		down := i%5 == 0
		q.push(statusEv(prod, down), out)
		last[prod] = down
		q.push(completionEv(i), out)
	}
	gotCompletions := 0
	lastSeen := map[int]bool{}
	var prev uint64
	for gotCompletions < completions {
		select {
		case ev := <-out:
			if ev.Seq != prev+1 {
				t.Fatalf("Seq %d after %d", ev.Seq, prev)
			}
			prev = ev.Seq
			if ev.Kind == RecoveryEventKindEventRecovery {
				if ev.EventRecovery.RequestID() != gotCompletions {
					t.Fatalf("completion %d out of order, want %d", ev.EventRecovery.RequestID(), gotCompletions)
				}
				gotCompletions++
			} else {
				lastSeen[ev.ProducerStatus.Producer().ID()] = ev.ProducerStatus.IsDown()
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d completions of %d", gotCompletions, completions)
		}
	}
	// drain the statuses still queued behind the last completion
	for {
		select {
		case ev := <-out:
			lastSeen[ev.ProducerStatus.Producer().ID()] = ev.ProducerStatus.IsDown()
			continue
		case <-time.After(200 * time.Millisecond):
		}
		break
	}
	for prod, down := range last {
		if got, ok := lastSeen[prod]; !ok || got != down {
			t.Fatalf("producer %d: last status seen down=%v (seen=%v), last pushed down=%v", prod, got, ok, down)
		}
	}
	q.close()
}

// close with a blocked drain and a pending queue: the goroutine is gone when close returns,
// a later push is ignored, and the caller can close the channel without a panic.
func TestBreaker_QueueCloseWithBlockedConsumerLeavesNoGoroutineAndNoSend(t *testing.T) {
	var q recoveryQueue
	out := make(chan RecoveryEvent) // nobody reads
	for i := range 50 {
		q.push(completionEv(i), out)
	}
	q.close() // returns only when the queue's own goroutine has exited (wg.Wait)
	q.mu.Lock()
	running := q.running
	q.mu.Unlock()
	if running {
		t.Fatal("the queue's goroutine still runs after close")
	}
	q.push(completionEv(99), out)
	q.mu.Lock()
	running, pending := q.running, len(q.items)
	q.mu.Unlock()
	if running || pending != 0 {
		t.Fatalf("a push after close started the goroutine (%v) or kept %d items", running, pending)
	}
	select {
	case ev := <-out:
		t.Fatalf("an event was sent after close: %+v", ev)
	default:
	}
	close(out)
}

// Close races with pushes from other goroutines and a reader: no panic, no deadlock, no
// send on the closed channel (run under -race).
func TestBreaker_QueueCloseRacesPushesAndReader(t *testing.T) {
	for range 200 {
		var q recoveryQueue
		out := make(chan RecoveryEvent, 1)
		stopRead := make(chan struct{})
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			for {
				select {
				case <-out:
				case <-stopRead:
					return
				}
			}
		}()
		var wg sync.WaitGroup
		for w := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 50 {
					q.push(completionEv(w*100+i), out)
				}
			}()
		}
		q.close()
		wg.Wait()
		q.close() // idempotent
		close(out)
		close(stopRead)
		<-readDone
	}
}

// A recovery that ends while Subscribe has not admitted the subscription yet (the session is
// open, its subscription is among the opening ones) still gives its session the marker, after
// the replay message the session had handed over.
func TestBreaker_MarkerForASessionWhoseSubscriptionIsNotAdmittedYet(t *testing.T) {
	o, _, c, sub := orderHarness(t, 4)
	c.subsMu.Lock()
	delete(c.subs, sub.id)
	c.opening = map[uuid.UUID]*Subscription{harnessSession: sub}
	c.subsMu.Unlock()
	req := 11
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	c.onRequestEnd(endOf(req, false, true, harnessSession))
	if m := readMessage(t, sub); !replayOf(m) {
		t.Fatalf("first message = %+v, want the replay message", m)
	}
	if m := readMessage(t, sub); m.RecoveryMarker == nil || m.RecoveryMarker.Outcome != types.RecoveryMarkerCompleted {
		t.Fatalf("second message = %+v, want the completed marker", m)
	}
}

// A session taken out of the recovery is told failed even when the recovery completed for the others.
func TestBreaker_DroppedSessionGetsAFailedMarkerOfACompletedRecovery(t *testing.T) {
	_, _, c, sub := orderHarness(t, 4)
	end := endOf(5, false, true, harnessSession)
	end.Dropped = []uuid.UUID{harnessSession}
	c.onRequestEnd(end)
	if m := readMessage(t, sub); m.RecoveryMarker == nil || m.RecoveryMarker.Outcome != types.RecoveryMarkerFailed {
		t.Fatalf("message = %+v, want the failed marker", m)
	}
}
