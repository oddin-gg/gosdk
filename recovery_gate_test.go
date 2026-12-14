package gosdk

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// failingProcessor refuses the snapshot_complete, as a closed recovery manager does.
type failingProcessor struct{ *factLog }

func (failingProcessor) OnSnapshotCompleteReceived(context.Context, uuid.UUID, int, int, recovery.Stamp) (bool, error) {
	return false, errors.New("closed")
}

// The recovery is told the receipt of a snapshot_complete at once and the delivery is acked
// on it, only when the recovery admitted it: whatever is waiting in the hand-over.
func TestRecoveryGate_SnapshotCompleteIsAckedOnlyAfterItsReceiptWasAdmitted(t *testing.T) {
	for _, admitted := range []bool{true, false} {
		l := &factLog{}
		o := factSession(l, &stepClock{})
		if !admitted {
			o.recoveryMessageProcessor = failingProcessor{l}
		}
		acks := 0
		o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(7)},
			types.AllMessageInterest, func() { acks++ }, false, nil, 0, 1)
		want := 0
		if admitted {
			want = 1
		}
		if acks != want {
			t.Fatalf("admitted=%v: acks = %d, want %d", admitted, acks, want)
		}
		if !admitted {
			notesDrained(t, o) // what the session would have posted has run by now
			if n := len(l.of("snapshot-settled")); n != 0 {
				t.Fatalf("a settlement of a refused snapshot_complete: %d", n)
			}
		}
	}
}

// The receipt does not wait for the messages handed to the pump before it, which a slow
// consumer may keep for as long as it likes: the deadline of the snapshot goes by the
// receipt. Only the settlement waits, and it follows the last of them.
func TestRecoveryGate_ReceiptDoesNotWaitForTheMessagesBeforeItButTheSettlementDoes(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	acks := 0
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(req)},
		types.AllMessageInterest, func() { acks++ }, false, nil, 0, 1)
	if n := len(l.of("snapshot-complete")); n != 1 || acks != 1 {
		t.Fatalf("receipts = %d, acks = %d with the message before it unsettled, want 1, 1", n, acks)
	}
	if n := waitingInGate(o); n != 1 { // the settlement waits in the gate, not in the worker
		t.Fatalf("%d waiters in the gate, want the settlement waiting for the message before it", n)
	}
	notesDrained(t, o)
	if n := len(l.of("snapshot-settled")); n != 0 {
		t.Fatalf("settlements = %d before the message before the marker settled, want 0", n)
	}
	(<-o.msgCh).settled()
	waitFor(t, func() bool { return len(l.of("snapshot-settled")) == 1 }, "the settlement after the message settled")
	evs := l.snapshot()
	if k := evs[len(evs)-1].kind; k != "snapshot-settled" || evs[len(evs)-2].kind != "processed" {
		t.Fatalf("facts = %+v, want the processed fact before the settlement, which is last", evs)
	}
	if o.unsettled.Load() != 0 {
		t.Fatalf("unsettled = %d after it", o.unsettled.Load())
	}
}

func TestRecoveryGate_LaterMessagesDoNotHoldTheSettlement(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	req := 7
	t0 := time.Unix(1_700_000_000, 0)
	o.processFeedMessage(t.Context(), oddsChangeFM(t0, &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(req)}, types.AllMessageInterest, nil, false, nil, 0, 1)
	o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(time.Second), nil), types.AllMessageInterest, nil, false, nil, 0, 1) // a live one after it
	(<-o.msgCh).settled()
	waitFor(t, func() bool { return len(l.of("snapshot-settled")) == 1 }, "the settlement with only a later message unsettled")
}

func TestRecoveryGate_CancelledHandOverIsNotWaitedFor(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.msgCh = make(chan sessionEnvelope) // nobody receives
	req := 7
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	o.processFeedMessage(ctx, oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(req)}, types.AllMessageInterest, nil, false, nil, 0, 1)
	waitFor(t, func() bool { return len(l.of("snapshot-settled")) == 1 }, "the settlement: a send that never happened holds nothing")
}

// With nothing handed over before it, the settlement is posted at once (from the worker).
func TestRecoveryGate_SettlementWithNothingBeforeItIsPostedAtOnce(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(7)}, types.AllMessageInterest, nil, false, nil, 0, 1)
	waitFor(t, func() bool { return len(l.of("snapshot-settled")) == 1 }, "the settlement")
	if evs := l.snapshot(); evs[len(evs)-1].kind != "snapshot-settled" {
		t.Fatalf("facts = %+v, want the receipt, then the settlement", evs)
	}
}

// The settlement is posted from the session's own worker, never on the goroutine that settles
// the last message (the subscription pump): a recovery that does not take it for a while (its
// inbox is full) cannot wedge the pump. Settlements keep their order.
type blockingSettleProcessor struct {
	*factLog
	release chan struct{}
}

func (p blockingSettleProcessor) OnSnapshotCompleteSettled(ctx context.Context, s uuid.UUID, prod, req int) error {
	<-p.release
	return p.factLog.OnSnapshotCompleteSettled(ctx, s, prod, req)
}

func TestRecoveryGate_ASlowRecoveryInboxNeverBlocksThePumpAndSettlementsKeepTheirOrder(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	p := blockingSettleProcessor{factLog: l, release: make(chan struct{})}
	o.recoveryMessageProcessor = p
	req := 7
	t0 := time.Unix(1_700_000_000, 0)
	o.processFeedMessage(t.Context(), oddsChangeFM(t0, &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(req)}, types.AllMessageInterest, nil, false, nil, 0, 1)
	o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(time.Second), &req), types.AllMessageInterest, nil, false, nil, 0, 2)
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(8)}, types.AllMessageInterest, nil, false, nil, 0, 1)

	settledOnPump := make(chan struct{})
	go func() { // the pump settles the two messages
		(<-o.msgCh).settled()
		(<-o.msgCh).settled()
		close(settledOnPump)
	}()
	select {
	case <-settledOnPump:
	case <-time.After(2 * time.Second):
		t.Fatal("the pump is blocked by the settlement the recovery has not taken")
	}
	close(p.release)
	waitFor(t, func() bool { return len(l.of("snapshot-settled")) == 2 }, "both settlements")
	got := l.of("snapshot-settled")
	if got[0].requestID != req || got[1].requestID != 8 {
		t.Fatalf("settlements for %d then %d, want %d then 8", got[0].requestID, got[1].requestID, req)
	}
}

func snapshotCompleteMsg(req int) *feedXML.SnapshotComplete {
	return &feedXML.SnapshotComplete{ProductID: 3, RequestID: req}
}

func (l *factLog) snapshot() []factEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]factEvent(nil), l.events...)
}

// With extended data the raw envelope of the snapshot_complete carries the delivery's ack, so
// the ack fires only once the raw is admitted, as for any other delivery; and the raw envelope
// counts for the gate: the settlement follows its admission.
func TestRecoveryGate_RawEnvelopeOfSnapshotCompleteCarriesTheAckAndIsPartOfTheGate(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	acks := 0
	raw := &types.RawFeedMessage{}
	raw.RawMessage = []byte("<snapshot_complete/>")
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(7)},
		types.AllMessageInterest, func() { acks++ }, true, raw, 0, 1)
	if n := len(l.of("snapshot-complete")); n != 1 {
		t.Fatalf("receipts = %d, want 1 at once", n)
	}
	if acks != 0 {
		t.Fatalf("acks = %d before the raw envelope was admitted, want 0", acks)
	}
	notesDrained(t, o)
	if n := len(l.of("snapshot-settled")); n != 0 {
		t.Fatalf("settlements = %d before the raw envelope was admitted, want 0", n)
	}
	env := <-o.msgCh
	if env.msg.RawFeedMessage == nil || env.ack == nil || env.settled == nil {
		t.Fatalf("envelope = %+v, want the raw one carrying the ack, counted for the gate", env)
	}
	env.ack() // the pump: admitted, then acked
	env.settled()
	if acks != 1 {
		t.Fatalf("acks = %d after admission, want 1", acks)
	}
	waitFor(t, func() bool { return len(l.of("snapshot-settled")) == 1 }, "the settlement after the raw envelope")
}

// A raw envelope that cannot be admitted (shutdown) leaves the delivery unacked and the marker
// unsettled; the receipt was told before it, as it is for any delivery.
func TestRecoveryGate_RawNotAdmittedLeavesTheSnapshotCompleteUnackedAndUnsettled(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.msgCh = make(chan sessionEnvelope) // nobody receives
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	acks := 0
	raw := &types.RawFeedMessage{}
	o.processFeedMessage(ctx, &types.FeedMessage{Message: snapshotCompleteMsg(7)},
		types.AllMessageInterest, func() { acks++ }, true, raw, 0, 1)
	notesDrained(t, o)
	if n := len(l.of("snapshot-settled")); n != 0 || acks != 0 {
		t.Fatalf("settlements = %d, acks = %d, want 0 and 0", n, acks)
	}
}

// holdProcessedProcessor blocks the fact that a message is processed, which the message's
// settlement tells to the recovery first, until the test lets it go.
type holdProcessedProcessor struct {
	*factLog
	entered chan struct{}
	release chan struct{}
}

func (p holdProcessedProcessor) OnMessageProcessed(s uuid.UUID, prod int, generated time.Time, taken recovery.Stamp, gen uint64, req int) {
	close(p.entered)
	<-p.release
	p.factLog.OnMessageProcessed(s, prod, generated, taken, gen, req)
}

// The settlement of a snapshot_complete follows the processed fact of the message before it:
// while that fact is still being told, the gate has not let the settlement go.
func TestRecoveryGate_TheSettlementWaitsForTheProcessedFactOfTheMessageBeforeIt(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	p := holdProcessedProcessor{factLog: l, entered: make(chan struct{}), release: make(chan struct{})}
	o.recoveryMessageProcessor = p
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(req)}, types.AllMessageInterest, nil, false, nil, 0, 1)
	done := make(chan struct{})
	go func() { // the pump settles the message
		defer close(done)
		(<-o.msgCh).settled()
	}()
	<-p.entered // the processed fact is being told, and held
	notesDrained(t, o)
	if n := len(l.of("snapshot-settled")); n != 0 {
		t.Fatalf("%d settlements while the processed fact of the message before it is still being told, want 0", n)
	}
	close(p.release)
	<-done
	waitFor(t, func() bool { return len(l.of("snapshot-settled")) == 1 }, "the settlement once the fact is told")
}
