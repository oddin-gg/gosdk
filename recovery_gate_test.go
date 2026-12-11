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

func (failingProcessor) OnSnapshotCompleteReceived(context.Context, uuid.UUID, int, int, recovery.Stamp) error {
	return errors.New("closed")
}

func TestRecoveryGate_SnapshotCompleteIsAckedOnlyAfterItsFactWasAdmitted(t *testing.T) {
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
	}
}

func TestRecoveryGate_SnapshotCompleteFactWaitsForTheMessagesBeforeIt(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	acks := 0
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(req)},
		types.AllMessageInterest, func() { acks++ }, false, nil, 0, 1)
	if n := len(l.of("snapshot-complete")); n != 0 || acks != 0 {
		t.Fatalf("snapshot_complete facts = %d, acks = %d before the message before it settled, want 0, 0", n, acks)
	}
	if o.unsettled.Load() != 2 {
		t.Fatalf("unsettled = %d, want the message and the waiting completion", o.unsettled.Load())
	}
	(<-o.msgCh).settled()
	evs := l.snapshot()
	if got := evs[len(evs)-1].kind; got != "snapshot-complete" || acks != 1 {
		t.Fatalf("last fact = %q, acks = %d, want the snapshot_complete after the message's, acked", got, acks)
	}
	if evs[len(evs)-2].kind != "processed" {
		t.Fatalf("facts = %+v, want processed before the snapshot_complete", evs)
	}
	if o.unsettled.Load() != 0 {
		t.Fatalf("unsettled = %d after both", o.unsettled.Load())
	}
}

func TestRecoveryGate_LaterMessagesDoNotHoldTheCompletion(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	req := 7
	t0 := time.Unix(1_700_000_000, 0)
	o.processFeedMessage(t.Context(), oddsChangeFM(t0, &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(req)}, types.AllMessageInterest, nil, false, nil, 0, 1)
	o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(time.Second), nil), types.AllMessageInterest, nil, false, nil, 0, 1) // a live one after it
	(<-o.msgCh).settled()
	if n := len(l.of("snapshot-complete")); n != 1 {
		t.Fatalf("snapshot_complete facts = %d with only a later message unsettled, want 1", n)
	}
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
	if n := len(l.of("snapshot-complete")); n != 1 {
		t.Fatalf("snapshot_complete facts = %d, want 1: a send that never happened holds nothing", n)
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

func TestRecoveryGate_RawSideChannelOfSnapshotCompleteCarriesNoAck(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	acks := 0
	raw := &types.RawFeedMessage{}
	raw.RawMessage = []byte("<snapshot_complete/>")
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(7)},
		types.AllMessageInterest, func() { acks++ }, true, raw, 0, 1)
	env := <-o.msgCh
	if env.msg.RawFeedMessage == nil || env.ack != nil {
		t.Fatalf("envelope = %+v, want the raw one with no ack", env)
	}
	if n := len(l.of("snapshot-complete")); n != 1 || acks != 1 {
		t.Fatalf("facts = %d, acks = %d, want 1 and 1 (the ack follows the fact)", n, acks)
	}
}

func TestRecoveryGate_RawNotAdmittedLeavesTheSnapshotCompleteUnacked(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.msgCh = make(chan sessionEnvelope) // nobody receives
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	acks := 0
	raw := &types.RawFeedMessage{}
	o.processFeedMessage(ctx, &types.FeedMessage{Message: snapshotCompleteMsg(7)},
		types.AllMessageInterest, func() { acks++ }, true, raw, 0, 1)
	if n := len(l.of("snapshot-complete")); n != 0 || acks != 0 {
		t.Fatalf("facts = %d, acks = %d, want 0 and 0", n, acks)
	}
}
