package gosdk

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// The harness's session has the zero id (pumpFakeSession.ID).
var harnessSession = uuid.UUID{}

func endOf(req int, event, completed bool, sessions ...uuid.UUID) recovery.RequestEnd {
	return recovery.RequestEnd{ProducerID: 3, RequestID: req, Event: event, Completed: completed, Sessions: sessions}
}

func readMessage(t *testing.T, sub *Subscription) types.SessionMessage {
	t.Helper()
	select {
	case m := <-sub.Messages():
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("no message on Messages()")
		return types.SessionMessage{}
	}
}

func replayOf(m types.SessionMessage) bool { return m.OddsChange != nil }

// The marker of a recovery comes after the replay message of it the session took.
func TestRecoveryMarker_FollowsTheReplayMessagesOfItsRequest(t *testing.T) {
	o, _, c, sub := orderHarness(t, 8)
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)
	waitEvent(t, c) // the recovery completed for the session
	end := endOf(req, true, true, harnessSession)
	end.Producer = recoveryTestProducer{id: 3}
	c.onRequestEnd(end)

	if m := readMessage(t, sub); !replayOf(m) {
		t.Fatalf("first message = %+v, want the replay message", m)
	}
	m := readMessage(t, sub)
	if m.RecoveryMarker == nil {
		t.Fatalf("second message = %+v, want the marker", m)
	}
	got := *m.RecoveryMarker
	if got.RequestID != req || got.Kind != types.RecoveryMarkerEvent || got.Outcome != types.RecoveryMarkerCompleted {
		t.Fatalf("marker = %+v", got)
	}
	if got.Producer == nil || got.Producer.ID() != 3 {
		t.Fatalf("marker producer = %v, want producer 3", got.Producer)
	}
	if m.OddsChange != nil || m.UnparsableMessage != nil || m.RawFeedMessage != nil {
		t.Fatalf("a marker envelope carries nothing else: %+v", m)
	}
}

// With the public buffer full, the replay message is in the pump's hand when the recovery
// ends as failed: the marker still comes after it.
func TestRecoveryMarker_FailedMarkerStaysBehindAReplayMessageInThePumpsHand(t *testing.T) {
	o, _, c, sub := orderHarness(t, 1)
	t0 := time.Unix(1_700_000_000, 0)
	o.processFeedMessage(t.Context(), oddsChangeFM(t0, nil), types.AllMessageInterest, nil, false, nil, 0, 1) // the filler
	req := 9
	o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(time.Second), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	c.onRequestEnd(endOf(req, false, false, harnessSession))

	if m := readMessage(t, sub); !replayOf(m) {
		t.Fatalf("first message = %+v, want the filler", m)
	}
	if m := readMessage(t, sub); !replayOf(m) {
		t.Fatalf("second message = %+v, want the replay message", m)
	}
	m := readMessage(t, sub)
	if m.RecoveryMarker == nil || m.RecoveryMarker.Outcome != types.RecoveryMarkerFailed || m.RecoveryMarker.Kind != types.RecoveryMarkerSnapshot {
		t.Fatalf("third message = %+v, want the failed snapshot marker", m)
	}
}

// A subscription whose session did not await the recovery gets none, and with the option
// off nobody does.
func TestRecoveryMarker_OnlyForSessionsThatAwaitedItAndOnlyWhenAskedFor(t *testing.T) {
	_, _, c, sub := orderHarness(t, 8)
	c.onRequestEnd(endOf(1, true, true, uuid.New()))
	if n := len(sub.takeMarkers()); n != 0 {
		t.Fatalf("%d markers for a recovery the session did not await", n)
	}
	c.onRequestEnd(endOf(2, true, true))
	if n := len(sub.takeMarkers()); n != 0 {
		t.Fatalf("%d markers for a recovery no session awaited", n)
	}
	c.cfg.recoveryMarkers = false
	c.onRequestEnd(endOf(3, true, true, harnessSession))
	if n := len(sub.takeMarkers()); n != 0 {
		t.Fatalf("%d markers with the option off", n)
	}
	c.cfg.recoveryMarkers = true
	c.onRequestEnd(endOf(4, false, true, harnessSession))
	if n := len(sub.takeMarkers()); n != 1 {
		t.Fatalf("%d markers for a recovery the session awaited, want 1", n)
	}
}

// The option is off by default, and WithRecoveryMarkers(true) switches it on.
func TestRecoveryMarker_OptionDefaultsToOff(t *testing.T) {
	var cfg Config
	if cfg.recoveryMarkers {
		t.Fatal("on by default")
	}
	WithRecoveryMarkers(true)(&cfg)
	if !cfg.recoveryMarkers {
		t.Fatal("WithRecoveryMarkers(true) did not switch it on")
	}
	WithRecoveryMarkers(false)(&cfg)
	if cfg.recoveryMarkers {
		t.Fatal("WithRecoveryMarkers(false) did not switch it off")
	}
}

// A marker still queued when the stream ends is delivered before it closes, and a pump that
// is stopped drops it without a panic.
func TestRecoveryMarker_QueuedMarkerIsFlushedWhenTheStreamEnds(t *testing.T) {
	c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger(), cfg: Config{recoveryMarkers: true}}
	respCh := make(chan sessionEnvelope)
	sub := &Subscription{
		id: uuid.New(), messages: make(chan types.SessionMessage, 4), closed: make(chan struct{}),
		underlying: &pumpFakeSession{respCh: respCh}, client: c, pumpDone: make(chan struct{}),
		pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: time.Second,
	}
	c.subs[sub.id] = sub
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 5, Kind: types.RecoveryMarkerEvent, Outcome: types.RecoveryMarkerCompleted})
	<-sub.markerWake // only the end of the stream can flush it now
	c.wg.Add(1)
	close(respCh)
	c.pumpSubscription(sub)
	m, ok := <-sub.messages
	if !ok || m.RecoveryMarker == nil || m.RecoveryMarker.RequestID != 5 {
		t.Fatalf("message = %+v, ok = %v, want the queued marker", m, ok)
	}
	if _, ok := <-sub.messages; ok {
		t.Fatal("stream not closed")
	}

	// a stopped pump: the send of a marker into a full buffer gives way to pumpStop
	full := &Subscription{messages: make(chan types.SessionMessage, 1), pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1)}
	full.messages <- types.SessionMessage{}
	full.enqueueMarker(types.RecoveryMarker{RequestID: 6})
	close(full.pumpStop)
	if c.flushMarkers(full) {
		t.Fatal("flushMarkers did not report the stop")
	}
}

// The ack of a snapshot_complete follows its fact, and only a fact that was admitted.
// The fact of the snapshot_complete is posted after the facts of the messages handed before
// it, and the ack with it: the delivery waits for them too.
// Messages handed after the snapshot_complete do not hold it back.
// A message whose hand-over was cancelled is not waited for.
// With extended data on, the raw envelope of the snapshot_complete goes out first and
// without the ack; the ack follows the fact.
type recoveryTestProducer struct {
	types.Producer
	id int
}

func (p recoveryTestProducer) ID() int { return p.id }

// When the raw envelope of the snapshot_complete cannot be admitted (shutdown), nothing is
// posted and the delivery stays unacked, for the broker to redeliver.
