package gosdk

import (
	"slices"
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
// off nobody does. The marker of the one recovery it did await comes first on Messages():
// the pump takes markers in the order they were queued, so a marker owed for an earlier call
// would have come before it.
func TestRecoveryMarker_OnlyForSessionsThatAwaitedItAndOnlyWhenAskedFor(t *testing.T) {
	_, _, c, sub := orderHarness(t, 8)
	c.onRequestEnd(endOf(1, true, true, uuid.New()))
	c.onRequestEnd(endOf(2, true, true))
	c.cfg.recoveryMarkers = false
	c.onRequestEnd(endOf(3, true, true, harnessSession))
	c.cfg.recoveryMarkers = true
	c.onRequestEnd(endOf(4, false, true, harnessSession))
	m := readMessage(t, sub)
	if m.RecoveryMarker == nil || m.RecoveryMarker.RequestID != 4 {
		t.Fatalf("first message = %+v, want the marker of request 4: none was owed for requests 1 to 3", m)
	}
	time.Sleep(30 * time.Millisecond)
	if n := len(sub.Messages()); n != 0 {
		t.Fatalf("%d more messages, want none", n)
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

type recoveryTestProducer struct {
	types.Producer
	id int
}

func (p recoveryTestProducer) ID() int { return p.id }

// Pins the documented behaviour of a failed marker: it says the SDK stopped waiting for the
// recovery, not that the broker stopped sending it. A replay message of it that is delivered
// afterwards is not dropped; it arrives as an ordinary message after the marker, carrying
// the request id, and the follow-up recovery's own marker comes after its own replay.
func TestRecoveryMarker_LateReplayOfAFailedRecoveryArrivesAfterItsMarkerAndIsNotDropped(t *testing.T) {
	o, l, c, sub := orderHarness(t, 8)
	t0 := time.Unix(1_700_000_000, 0)
	failed, followUp := 7, 8
	o.processFeedMessage(t.Context(), oddsChangeFM(t0, &failed), types.AllMessageInterest, nil, false, nil, 0, 1)
	c.onRequestEnd(endOf(failed, false, false, harnessSession))
	got := make([]types.SessionMessage, 0, 5)
	got = append(got, readMessage(t, sub), readMessage(t, sub)) // the replay, the failed marker
	// the broker still delivers replay of the failed request: it arrives after the marker
	o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(time.Second), &failed), types.AllMessageInterest, nil, false, nil, 0, 1)
	// then the follow-up recovery: its replay, then its marker
	o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(2*time.Second), &followUp), types.AllMessageInterest, nil, false, nil, 0, 1)
	c.onRequestEnd(endOf(followUp, false, true, harnessSession))
	for len(got) < 5 {
		got = append(got, readMessage(t, sub))
	}
	if !replayOf(got[0]) {
		t.Fatalf("message 0 = %+v, want the replay of request %d", got[0], failed)
	}
	if m := got[1].RecoveryMarker; m == nil || m.RequestID != failed || m.Outcome != types.RecoveryMarkerFailed {
		t.Fatalf("message 1 = %+v, want the failed marker of request %d", got[1], failed)
	}
	if !replayOf(got[2]) {
		t.Fatalf("message 2 = %+v, want the late replay of request %d as an ordinary message", got[2], failed)
	}
	if !replayOf(got[3]) {
		t.Fatalf("message 3 = %+v, want the replay of request %d", got[3], followUp)
	}
	// the three messages carried the ids the broker gave them: the late one the failed id
	waitFor(t, func() bool { return len(l.of("processed")) == 3 }, "the processed facts of the three replay messages")
	processed := l.of("processed")
	ids := make([]int, 0, len(processed))
	for _, e := range processed {
		ids = append(ids, e.requestID)
	}
	if !slices.Equal(ids, []int{failed, failed, followUp}) {
		t.Fatalf("request ids of the replay messages = %v, want %v", ids, []int{failed, failed, followUp})
	}
	if m := got[4].RecoveryMarker; m == nil || m.RequestID != followUp || m.Outcome != types.RecoveryMarkerCompleted {
		t.Fatalf("message 4 = %+v, want the completed marker of request %d after its replay", got[4], followUp)
	}
}

// With the default Config (markers off) Messages() carries the replay of a recovery and
// nothing else: no marker, and no envelope for its snapshot_complete.
func TestRecoveryMarker_ADefaultConfigCarriesOnlyTheReplayOnMessages(t *testing.T) {
	// the Config a caller gets without WithRecoveryMarkers, not one with the field set by hand
	o, _, c, sub := finalMarkerHarnessConfig(t, 8, time.Second, false, NewConfig("token", types.IntegrationEnvironment))
	if c.cfg.recoveryMarkers {
		t.Fatal("test setup: the markers are on")
	}
	req := 9
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)
	c.onRequestEnd(endOf(req, false, true, harnessSession))
	close(o.msgCh) // the stream ends: what is in Messages() is all there will be
	<-sub.pumpDone
	var got []types.SessionMessage
	for m := range sub.Messages() {
		got = append(got, m)
	}
	if len(got) != 1 || !replayOf(got[0]) || got[0].RecoveryMarker != nil {
		t.Fatalf("Messages() carried %+v, want the one replay message", got)
	}
}
