package recovery

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// These tests run the recovery manager, with its actor and machine, over the
// fixture API and on a clock the test moves, the way the feed drives it: sessions
// register, alives and messages are told, snapshot_completes come back, and what
// the client sees is read through the manager's own accessors.

func matchURN(n int) types.URN { return types.URN{Prefix: "od", Type: "match", ID: n} }

// The first recovery: the start asks nothing, the first alive of a producer asks
// for a full snapshot, and the producer is up once every session that receives it
// has seen the snapshot_complete.
func TestManager_StartAliveRequestSnapshotCompleteOnEverySessionProducerUp(t *testing.T) {
	r := newRig(t)
	r.open()
	s1, s2 := uuid.New(), uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.openSession(s2, types.AllMessageInterest)
	r.sync()
	if got := len(r.hits.snapshots()); got != 0 {
		t.Fatalf("recoveries asked for before any alive: %d", got)
	}
	if _, ok := r.status(liveID); ok {
		t.Fatal("a producer status exists before the first recovery")
	}

	r.alive(liveID)
	asked := r.waitSnapshots(1)
	if asked[0].producer != "live" || asked[0].afterMillis != 0 {
		t.Fatalf("first request = %+v, want a full snapshot of the live producer", asked[0])
	}
	requestedAt := r.clock.Now().Wall()

	id := asked[0].requestID
	r.snapshotComplete(s1, liveID, id)
	r.sync()
	if _, ok := r.status(liveID); ok {
		t.Fatal("the producer came up on the snapshot_complete of one of its two sessions")
	}
	if !r.isDown(liveID) {
		t.Fatal("the producer is not flagged down while a session still awaits its snapshot_complete")
	}

	r.snapshotComplete(s2, liveID, id)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
	s, _ := r.status(liveID)
	if s.ProducerStatusReason() != types.FirstRecoveryCompletedProducerStatusReason {
		t.Fatalf("up for %v, want the first recovery", s.ProducerStatusReason())
	}
	if r.isDown(liveID) {
		t.Fatal("the producer manager still flags the producer down")
	}
	r.collect()
	if got := r.statuses(liveID); len(got) != 1 || got[0].IsDown() {
		t.Fatalf("streamed statuses = %d, want the one up", len(got))
	}
	// the recovery info of the accepted request, and the resume point at the ack
	eventually(t, "the recovery info", func() bool {
		p, _ := r.pm.GetProducer(t.Context(), liveID)
		return p.RecoveryInfo() != nil
	})
	p, _ := r.pm.GetProducer(t.Context(), liveID)
	if info := *p.RecoveryInfo(); info.RequestID() != id || !info.Successful() {
		t.Fatalf("recovery info = request %d successful %v, want %d, true", info.RequestID(), info.Successful(), id)
	}
	eventually(t, "the resume point", func() bool { return r.timestampForRecovery(liveID).Equal(requestedAt) })
}

// A lost channel takes its session's producers down and, once the queue is bound
// again, a recovery is asked for from what the session had finished: the
// checkpoint, not the last alive.
func TestManager_ChannelLostAndReopenedRecoversFromTheCheckpoint(t *testing.T) {
	r := newRig(t)
	r.open()
	s1, s2 := uuid.New(), uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.openSession(s2, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	r.snapshotComplete(s2, liveID, first.requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })

	r.clock.advance(10 * time.Second)
	r.alive(liveID)
	checkpoint2 := r.processed(s2, liveID) // session 2 finished a message at this time
	r.processed(s1, liveID)
	r.sync()
	r.clock.advance(5 * time.Second)
	r.alive(liveID)
	r.processed(s1, liveID) // session 1 is ahead of it

	r.sync() // what the sessions finished is taken before the loss
	r.mgr.OnFeedChannelLost(s2, 1)
	eventually(t, "the producer down for the lost channel", func() bool {
		s, ok := r.status(liveID)
		return ok && s.IsDown() && s.ProducerStatusReason() == types.ConnectionDownProducerStatusReason
	})
	if !r.isDown(liveID) {
		t.Fatal("the producer manager does not flag the producer down")
	}
	// nothing is asked for before the new queue is bound, whatever alives come
	r.sync()
	r.clock.advance(time.Second)
	r.alive(liveID)
	r.sync()
	if got := len(r.hits.snapshots()); got != 1 {
		t.Fatalf("recoveries asked for while the channel awaits its queue: %d, want the first only", got)
	}

	r.mgr.OnFeedChannelRestored(s2, 2)
	r.alive(liveID)
	second := r.waitSnapshots(2)[1]
	if second.requestID == first.requestID {
		t.Fatal("the second request reuses the first one's id")
	}
	if want := checkpoint2.UnixMilli(); second.afterMillis != want {
		t.Fatalf("recovery after %d, want session 2's checkpoint %d", second.afterMillis, want)
	}

	r.snapshotComplete(s1, liveID, second.requestID)
	r.snapshotComplete(s2, liveID, second.requestID)
	eventually(t, "the producer up again", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
	s, _ := r.status(liveID)
	if s.ProducerStatusReason() != types.ReturnedFromInactivityProducerStatusReason {
		t.Fatalf("up for %v, want returned from inactivity", s.ProducerStatusReason())
	}
	if r.isDown(liveID) {
		t.Fatal("the producer manager still flags the producer down")
	}
}

// An event recovery asked for through the public call comes back as a handle,
// is sent, and ends on the snapshot_complete of every session that receives its
// producer, with the stream telling of it.
func TestManager_EventRecoveryFromTheCallToItsHandlesEnd(t *testing.T) {
	r := newRig(t)
	r.open()
	s1, s2 := uuid.New(), uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.openSession(s2, types.LiveOnlyMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	r.snapshotComplete(s2, liveID, first.requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })

	h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(7))
	if err != nil {
		t.Fatalf("InitiateEventOddsRecoveryHandle: %v", err)
	}
	if h.Status() != types.RecoveryStatusPending || h.ProducerID() != liveID || h.EventID() != matchURN(7) {
		t.Fatalf("handle = status %v producer %d event %v", h.Status(), h.ProducerID(), h.EventID())
	}
	if got, ok := r.mgr.LookupHandle(h.RequestID()); !ok || got != h {
		t.Fatal("the handle is not registered under its request id")
	}
	// the same request while it is in flight is the same handle
	again, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(7))
	if err != nil || again != h {
		t.Fatalf("the same request again = %v, %v, want the handle in flight", again, err)
	}
	eventually(t, "the event recovery request", func() bool { return r.hits.eventRecover.Load() == 1 })
	req := r.hits.all()[len(r.hits.all())-1]
	if req.requestID != h.RequestID() || req.producer != "live" || req.event != "od:match:7" {
		t.Fatalf("request = %+v, want the handle's request for od:match:7 of live", req)
	}

	r.snapshotComplete(s1, liveID, h.RequestID())
	select {
	case <-h.Done():
		t.Fatal("the event recovery ended on the snapshot_complete of one of its two sessions")
	case <-time.After(50 * time.Millisecond):
	}
	r.snapshotComplete(s2, liveID, h.RequestID())
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the event recovery did not end on every session's snapshot_complete")
	}
	if res := h.Result(); res.Status != types.RecoveryStatusCompleted || res.Err != nil {
		t.Fatalf("result = %v, %v, want completed", res.Status, res.Err)
	}
	eventually(t, "the event recovery on the stream", func() bool {
		for _, m := range r.streamed() {
			if e := m.EventRecoveryMessage; e != nil && e.RequestID() == h.RequestID() && e.EventID() == matchURN(7) {
				return true
			}
		}
		return false
	})

	// a stateful one goes to its own endpoint
	hs, err := r.mgr.InitiateEventStatefulRecoveryHandle(t.Context(), liveID, matchURN(7))
	if err != nil {
		t.Fatalf("InitiateEventStatefulRecoveryHandle: %v", err)
	}
	if hs == h {
		t.Fatal("a stateful request coalesced onto an odds one")
	}
	eventually(t, "the stateful request", func() bool { return r.hits.statefulRecover.Load() == 1 })
}

// An event recovery ends in failure when the session's queue it waits for is
// lost, and keeps going through the rest: a producer going down for another cause
// is no reason.
func TestManager_EventRecoveryFailsOnTheLossOfAQueueOnly(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })

	h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(1))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the request", func() bool { return r.hits.eventRecover.Load() == 1 })
	// the producer goes silent: down for the alive interval
	r.sync()
	r.clock.advance(30 * time.Second)
	r.tick()
	eventually(t, "the producer down for silence", func() bool { s, ok := r.status(liveID); return ok && s.IsDown() })
	if h.IsTerminal() {
		t.Fatalf("an alive-interval down ended the event recovery: %v", h.Snapshot())
	}

	r.mgr.OnFeedChannelLost(s1, 1)
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the loss of the queue did not end the event recovery")
	}
	if res := h.Result(); res.Status != types.RecoveryStatusFailed || res.Err == nil {
		t.Fatalf("result = %v, %v, want failed with a reason", res.Status, res.Err)
	}
}

// An event recovery the API refuses is no recovery: its handle fails with the
// reason, and the slot is free.
func TestManager_EventRecoveryTheApiRefusedFails(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.hits.refuse.Store(true)

	h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(1))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a refused event recovery did not end")
	}
	if res := h.Result(); res.Status != types.RecoveryStatusFailed || res.Err == nil {
		t.Fatalf("result = %v, %v, want failed with a reason", res.Status, res.Err)
	}
}

// An event recovery asked for while a session awaits its queue waits for it: its
// snapshot could go to either queue, or to none.
func TestManager_EventRecoveryAskedForWhileASessionAwaitsItsQueueWaitsForIt(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })

	s2 := uuid.New()
	r.mgr.OnClientSessionOpened(s2, types.LiveOnlyMessageInterest, r.clock.Now()) // its queue is not bound yet
	h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(5))
	if err != nil {
		t.Fatal(err)
	}
	r.sync()
	if got := r.hits.eventRecover.Load(); got != 0 {
		t.Fatalf("the request went out while a session awaited its queue (%d)", got)
	}
	if h.IsTerminal() {
		t.Fatalf("the handle ended while it waits: %v", h.Snapshot())
	}
	r.mgr.OnFeedChannelRestored(s2, 2)
	eventually(t, "the request once the queue is bound", func() bool { return r.hits.eventRecover.Load() == 1 })
	if got := r.hits.all()[len(r.hits.all())-1].requestID; got != h.RequestID() {
		t.Fatalf("sent under id %d, the caller has %d", got, h.RequestID())
	}
}

// A producer the catalog did not have when the feed opened gets its track when
// its first fact arrives.
func TestManager_ProducerLearnedAfterOpenIsTracked(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	// a producer id the catalog does not have is counted and ignored
	r.alive(99)
	r.sync()
	if got := r.mgr.actor().machine.counters.unknownProducers; got != 1 {
		t.Fatalf("unknown producers counted = %d, want 1", got)
	}
	if got := len(r.hits.snapshots()); got != 0 {
		t.Fatalf("a recovery was asked for a producer the catalog does not have: %d", got)
	}
}

// A producer disabled by the client is not recovered, and its alives change nothing.
func TestManager_DisabledProducerIsNotRecovered(t *testing.T) {
	r := newRig(t)
	if err := r.pm.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.pm.SetProducerState(t.Context(), liveID, false); err != nil {
		t.Fatal(err)
	}
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	r.sync()
	if got := len(r.hits.snapshots()); got != 0 {
		t.Fatalf("a disabled producer was recovered: %d requests", got)
	}
	r.alive(preID)
	if got := r.waitSnapshots(1)[0].producer; got != "pre" {
		t.Fatalf("recovered %q, want the enabled prematch producer", got)
	}
}

// A request the API refused is asked for again after the backoff.
func TestManager_RefusedRecoveryIsAskedForAgainAfterTheBackoff(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.hits.refuse.Store(true)
	r.alive(liveID)
	r.waitSnapshots(1)
	eventually(t, "the refusal to be taken", func() bool {
		p, _ := r.pm.GetProducer(t.Context(), liveID)
		info := p.RecoveryInfo()
		return info != nil && !(*info).Successful()
	})
	r.hits.refuse.Store(false)

	r.clock.advance(4 * time.Second)
	r.alive(liveID)
	r.tick()
	r.sync()
	if got := len(r.hits.snapshots()); got != 1 {
		t.Fatalf("asked for again before the backoff (5 s): %d requests", got)
	}
	r.clock.advance(2 * time.Second)
	r.alive(liveID)
	r.tick()
	second := r.waitSnapshots(2)[1]
	r.snapshotComplete(s1, liveID, second.requestID)
	eventually(t, "the producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
}

// The recovery start the client sets after the feed opened lowers the start of the
// next recovery and the resume point, and opens no request of its own.
func TestManager_RecoveryStartSetAfterTheFeedOpenedRewindsTheNextRecovery(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
	r.clock.advance(15 * time.Second)
	r.alive(liveID)
	r.processed(s1, liveID)
	rewound := r.clock.Now().Wall().Add(-10 * time.Minute)

	if err := r.pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, rewound); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the resume point rewound", func() bool { return r.timestampForRecovery(liveID).Equal(rewound) })
	r.sync()
	if got := len(r.hits.snapshots()); got != 1 {
		t.Fatalf("a rewind alone asked for a recovery: %d requests", got)
	}
	// clearing it after the start changes nothing
	if err := r.pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	r.sync()
	if !r.timestampForRecovery(liveID).Equal(rewound) {
		t.Fatalf("a cleared start moved the resume point to %v", r.timestampForRecovery(liveID))
	}

	r.sync()
	r.mgr.OnFeedChannelLost(s1, 1)
	r.mgr.OnFeedChannelRestored(s1, 2)
	r.alive(liveID)
	second := r.waitSnapshots(2)[1]
	if second.afterMillis != rewound.UnixMilli() {
		t.Fatalf("recovery after %d, want the rewound start %d", second.afterMillis, rewound.UnixMilli())
	}
}

// The producer's stalled client holds the snapshot deadline: with a session's
// callback stuck, the recovery is not asked for again however long it takes.
func TestManager_StuckClientCallbackHoldsTheSnapshotDeadline(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.sync()

	// the session's callback takes a message and never returns
	r.mgr.OnMessageProcessingStarted(s1, liveID, r.clock.Now())
	for range 40 {
		r.clock.advance(time.Minute)
		r.alive(liveID)
		r.tick()
		r.sync()
	}
	if got := len(r.hits.snapshots()); got != 1 {
		t.Fatalf("a stuck callback did not hold the deadline: %d requests after 40 minutes", got)
	}

	// it returns: the deadline counts again, from there
	r.mgr.OnMessageProcessingEnded(s1, liveID, time.Time{})
	r.clock.advance(5*time.Minute + time.Second)
	r.alive(liveID)
	r.tick()
	r.sync()
	r.clock.advance(6 * time.Second) // the backoff
	r.alive(liveID)
	r.tick()
	second := r.waitSnapshots(2)[1]
	if second.requestID == first.requestID {
		t.Fatal("asked for again under the same id")
	}
}

// What the client persists is not moved by the facts of the sessions that close
// after the manager did: the point is final when Close returns.
func TestManager_ResumePointIsFinalOnceCloseReturns(t *testing.T) {
	r := newRig(t)
	r.open()
	s1, s2 := uuid.New(), uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.openSession(s2, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	r.snapshotComplete(s2, liveID, first.requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
	r.clock.advance(10 * time.Second)
	r.alive(liveID)
	behind := r.processed(s1, liveID)
	r.sync()
	r.clock.advance(time.Second)
	r.processed(s2, liveID)
	r.sync()
	if got := r.timestampForRecovery(liveID); !got.Equal(behind) {
		t.Fatalf("resume point before the close = %v, want the slower session's %v", got, behind)
	}

	r.mgr.Close()
	// the sessions close one by one after the manager: no fact of theirs reaches it
	r.mgr.OnFeedSessionGone(s1)
	r.mgr.OnFeedSessionGone(s2)
	if got := r.timestampForRecovery(liveID); !got.Equal(behind) {
		t.Fatalf("resume point after the close = %v, want %v still", got, behind)
	}
}

func TestManager_ClosedManagerAnswersEventRecoveriesAsClosed(t *testing.T) {
	r := newRig(t)
	r.open()
	r.mgr.Close()
	if _, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(1)); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("err = %v, want ErrManagerClosed", err)
	}
}

// Every producer starts down, whatever an earlier feed left in the producer
// manager: the machine says so, and the manager's flag follows.
func TestManager_EveryProducerStartsDownWhateverAnEarlierFeedLeft(t *testing.T) {
	r := newRig(t)
	if err := r.pm.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.pm.SetProducerDown(liveID, false); err != nil {
		t.Fatal(err)
	}
	r.open()
	r.sync()
	for _, id := range []int{liveID, preID, mixedID} {
		if !r.isDown(id) {
			t.Fatalf("producer %d is not flagged down at the start", id)
		}
	}
}

// ---- what the session callbacks do to the producer manager

// The processing callbacks move the producer's last-message and last-processed
// timestamps, monotonically; a zero timestamp moves nothing.
func TestManager_ProcessingCallbacksMoveTheProducersTimestamps(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	t1 := r.clock.Now()
	r.mgr.OnMessageProcessingStarted(s1, liveID, t1)
	t2 := t1.Wall().Add(time.Minute)
	r.mgr.OnMessageProcessingEnded(s1, liveID, t2)
	p, _ := r.pm.GetProducer(t.Context(), liveID)
	if !p.LastMessageTimestamp().Equal(t1.Wall()) {
		t.Fatalf("last message timestamp = %v, want %v", p.LastMessageTimestamp(), t1.Wall())
	}
	if !p.LastProcessedMessageGenTimestamp().Equal(t2) {
		t.Fatalf("last processed timestamp = %v, want %v", p.LastProcessedMessageGenTimestamp(), t2)
	}
	// an older message of a slower session moves neither back; zero moves nothing
	r.mgr.OnMessageProcessingStarted(s1, liveID, NewStamp(t1.Wall().Add(-time.Hour), t1.Mono()))
	r.mgr.OnMessageProcessingEnded(s1, liveID, t2.Add(-time.Hour))
	r.mgr.OnMessageProcessingStarted(s1, liveID, NewStamp(time.Time{}, t1.Mono()))
	r.mgr.OnMessageProcessingEnded(s1, liveID, time.Time{})
	if !p.LastMessageTimestamp().Equal(t1.Wall()) || !p.LastProcessedMessageGenTimestamp().Equal(t2) {
		t.Fatalf("timestamps went back: %v, %v", p.LastMessageTimestamp(), p.LastProcessedMessageGenTimestamp())
	}
	// the processing of the session is known while a message is in it, and only then
	r.mgr.OnMessageProcessingStarted(s1, liveID, t1)
	if got := r.mgr.processingSince(); len(got) != 1 || got[s1] != t1.Mono() {
		t.Fatalf("processing since = %v, want session %s at %v", got, s1, t1.Mono())
	}
	r.mgr.OnMessageProcessingEnded(s1, liveID, time.Time{})
	if got := r.mgr.processingSince(); len(got) != 0 {
		t.Fatalf("processing since = %v after the message ended, want none", got)
	}
}

// What a session finishes, a message or an alive, moves the resume point the client
// persists: the point is the oldest checkpoint over the sessions once nothing is open.
func TestManager_SessionAliveAndProcessedMessagesMoveTheResumePoint(t *testing.T) {
	r := newRig(t)
	r.open()
	s1, s2 := uuid.New(), uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.openSession(s2, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	r.snapshotComplete(s2, liveID, first.requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
	start := r.clock.Now().Wall()
	eventually(t, "the point at the request", func() bool { return r.timestampForRecovery(liveID).Equal(start) })

	r.clock.advance(10 * time.Second)
	r.alive(liveID)
	now := r.clock.Now()
	r.mgr.OnSessionAlive(s1, liveID, now.Wall(), now, 1, true, false)
	r.processed(s2, liveID)
	r.sync()
	if got := r.timestampForRecovery(liveID); !got.Equal(now.Wall()) {
		t.Fatalf("resume point = %v, want both sessions' checkpoint %v", got, now.Wall())
	}
	// an unsubscribed alive of a session moves nothing, and one of a session of the
	// client reaches no other session's checkpoint
	r.clock.advance(10 * time.Second)
	later := r.clock.Now()
	r.alive(liveID)
	r.mgr.OnSessionAlive(s1, liveID, later.Wall(), later, 1, true, false)
	r.sync()
	if got := r.timestampForRecovery(liveID); !got.Equal(now.Wall()) {
		t.Fatalf("resume point = %v, want session 2's older checkpoint %v", got, now.Wall())
	}
}

// The loss of a channel no session of the actor's owns, the SDK's own alive channel,
// opens no gap and takes no producer down; a callback before Open is nothing.
func TestManager_LossOfTheSDKsOwnAliveChannelOpensNoGap(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
	r.collect()
	before := len(r.statuses(liveID))

	// the alive-only session is never registered; its channel's loss and rebind are no facts of a session
	aliveOnly := uuid.New()
	r.mgr.OnClientSessionOpened(aliveOnly, types.SystemAliveOnly, r.clock.Now())
	r.mgr.OnFeedChannelLost(aliveOnly, 1)
	r.mgr.OnFeedChannelRestored(aliveOnly, 2)
	r.mgr.OnFeedSessionGone(aliveOnly)
	r.alive(liveID)
	r.collect()
	if got := len(r.statuses(liveID)); got != before {
		t.Fatalf("statuses = %d, want the %d from before: the loss took the producer down", got, before)
	}
	if got := len(r.hits.snapshots()); got != 1 {
		t.Fatalf("recoveries = %d, want the first only", got)
	}
}

func TestManager_FeedCallbacksBeforeOpenAreNoOps(t *testing.T) {
	r := newRig(t)
	s1 := uuid.New()
	now := r.clock.Now()
	r.mgr.OnClientSessionOpened(s1, types.AllMessageInterest, now)
	r.mgr.OnFeedChannelLost(s1, 1)
	r.mgr.OnFeedChannelRestored(s1, 2)
	r.mgr.OnFeedSessionGone(s1)
	r.mgr.OnMessageProcessed(s1, liveID, now.Wall(), now, 1, 0)
	r.mgr.OnSessionAlive(s1, liveID, now.Wall(), now, 1, true, false)
	r.mgr.OnAliveReceived(liveID, types.MessageTimestamp{Created: now.Wall(), Received: now.Wall()}, now, true, r.enableEpoch(liveID))
	if _, ok := r.mgr.ProducerStatus(liveID); ok {
		t.Fatal("a status exists before Open")
	}
	// opened afterwards, the manager knows nothing of them
	r.open()
	r.sync()
	if got := len(r.mgr.actor().machine.sessions); got != 0 {
		t.Fatalf("sessions the machine knows = %d, want none", got)
	}
}

// ---- the requests

// A request in flight does not hold up the actor: it answers its other facts
// whenever the API is slow.
func TestManager_SnapshotRequestInFlightDoesNotBlockTheActor(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	r := newRigWith(t, func(w http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.Path, "/recovery/initiate_request") {
			entered <- struct{}{}
			<-release
			_, _ = io.WriteString(w, okBody)
			return true
		}
		return false
	})
	defer close(release)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the request never reached the server")
	}
	r.sync() // the actor takes its facts while the request hangs
	h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), preID, matchURN(1))
	if err != nil || h == nil {
		t.Fatalf("an event recovery while a snapshot request hangs = %v, %v", h, err)
	}
}

// An event recovery request is cancelled when its recovery ends, so a slow API
// does not keep its goroutine for the rest of the API timeout.
func TestManager_EventRecoveryThatEndsHasItsRequestCancelled(t *testing.T) {
	entered := make(chan struct{}, 1)
	aborted := make(chan struct{}, 1)
	r := newRigWith(t, func(w http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.Path, "/odds/events/") {
			entered <- struct{}{}
			<-req.Context().Done()
			aborted <- struct{}{}
			return true
		}
		return false
	})
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })

	h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(1))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the request never reached the server")
	}
	r.sync()
	r.mgr.OnFeedChannelLost(s1, 1) // the queue the recovery waits for is gone: it ends
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the event recovery did not end")
	}
	select {
	case <-aborted:
	case <-time.After(3 * time.Second):
		t.Fatal("the request of the ended event recovery was not cancelled")
	}
}

// Closing the manager cancels an event recovery request in flight at once and fails
// its handle as closed.
func TestManager_CloseAbortsAnEventRecoveryRequestInFlightAndFailsItsHandle(t *testing.T) {
	entered := make(chan struct{}, 1)
	aborted := make(chan struct{}, 1)
	r := newRigWith(t, func(w http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.Path, "/odds/events/") {
			entered <- struct{}{}
			<-req.Context().Done()
			aborted <- struct{}{}
			return true
		}
		return false
	})
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(1))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the request never reached the server")
	}
	start := time.Now()
	if !r.mgr.CloseCtx(t.Context()) {
		t.Fatal("close did not complete")
	}
	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("close did not cancel the request in flight")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("close took %v", time.Since(start))
	}
	select {
	case <-h.Done():
	default:
		t.Fatal("the handle did not end with the close")
	}
	if res := h.Result(); res.Status != types.RecoveryStatusFailed || !errors.Is(res.Err, ErrManagerClosed) {
		t.Fatalf("result = %v, %v, want failed as closed", res.Status, res.Err)
	}
}

// ---- the producers of both scopes

// A producer of both scopes completes once every session that receives it has taken
// a snapshot_complete: a live-only and a prematch-only session each take their own,
// and a live-only session alone is enough when it is the only one.
func TestManager_MixedProducerCompletesOnEverySessionsSnapshotComplete(t *testing.T) {
	r := newRig(t)
	r.open()
	live, pre := uuid.New(), uuid.New()
	r.openSession(live, types.LiveOnlyMessageInterest)
	r.openSession(pre, types.PrematchOnlyMessageInterest)
	r.alive(mixedID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(live, mixedID, first.requestID)
	r.sync()
	if _, ok := r.status(mixedID); ok {
		t.Fatal("the mixed producer came up on the live session's snapshot_complete alone")
	}
	r.snapshotComplete(pre, mixedID, first.requestID)
	eventually(t, "the mixed producer up", func() bool { s, ok := r.status(mixedID); return ok && !s.IsDown() })

	only := newRig(t)
	only.open()
	s := uuid.New()
	only.openSession(s, types.LiveOnlyMessageInterest)
	only.alive(mixedID)
	req := only.waitSnapshots(1)[0]
	only.snapshotComplete(s, mixedID, req.requestID)
	eventually(t, "the mixed producer up with a live-only session", func() bool {
		st, ok := only.status(mixedID)
		return ok && !st.IsDown()
	})
}

// ---- the client's recovery start, before the producer has recovered

// A start the client sets after Connect and before it subscribes is where the first
// recovery starts, whether the producer's alive came before it or not, and what the
// client reads back is what it set; nothing is logged above info.
func TestManager_RecoveryStartSetBetweenConnectAndSubscribeIsTheFirstRecoverysStart(t *testing.T) {
	for _, withAlive := range []bool{false, true} {
		r := newRig(t)
		sink := &lockedBuffer{}
		r.mgr.logger = debugLogger(sink)
		r.open()
		r.sync()
		if withAlive {
			r.alive(liveID)
			r.sync()
		}
		want := r.clock.Now().Wall().Add(-10 * time.Minute)
		if err := r.pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, want); err != nil {
			t.Fatal(err)
		}
		r.sync()
		if got := r.timestampForRecovery(liveID); !got.Equal(want) {
			t.Fatalf("withAlive=%v: TimestampForRecovery = %v, want what was set, %v", withAlive, got, want)
		}
		s1 := uuid.New()
		r.openSession(s1, types.AllMessageInterest)
		r.alive(liveID)
		req := r.waitSnapshots(1)[0]
		if req.afterMillis != want.UnixMilli() {
			t.Fatalf("withAlive=%v: the first recovery after %d, want the start set, %d", withAlive, req.afterMillis, want.UnixMilli())
		}
		if got := r.timestampForRecovery(liveID); !got.Equal(want) {
			t.Fatalf("withAlive=%v: TimestampForRecovery during the recovery = %v, want %v", withAlive, got, want)
		}
		noLogAboveInfo(t, sink)
		r.mgr.Close()
	}
}

// A start set before Connect is the seed whatever the client does with it afterwards:
// the zero time after Connect clears nothing.
func TestManager_StartSetBeforeConnectIsTheSeedWhateverIsSetToZeroAfterIt(t *testing.T) {
	r := newRig(t)
	if err := r.pm.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := r.clock.Now().Wall().Add(-20 * time.Minute)
	if err := r.pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, want); err != nil {
		t.Fatal(err)
	}
	r.open()
	if err := r.pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	r.sync()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	if got := r.waitSnapshots(1)[0].afterMillis; got != want.UnixMilli() {
		t.Fatalf("the first recovery after %d, want the start set before Connect, %d", got, want.UnixMilli())
	}
}

// Once the producer has recovered, a start later than its point is ignored with a
// warning, and an earlier one rewinds.
func TestManager_StartSetAfterTheProducerRecoveredIsIgnoredWithAWarningWhenLater(t *testing.T) {
	r := newRig(t)
	sink := &lockedBuffer{}
	r.mgr.logger = debugLogger(sink)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
	r.clock.advance(time.Second)
	r.alive(liveID)
	r.processed(s1, liveID)
	r.sync()
	point := r.timestampForRecovery(liveID)

	if err := r.pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, point.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	r.sync()
	if got := r.timestampForRecovery(liveID); !got.Equal(point) {
		t.Fatalf("a later start moved the point to %v from %v", got, point)
	}
	if !strings.Contains(sink.String(), "later than the point it is at") {
		t.Fatalf("no warning for the start that was ignored:\n%s", sink.String())
	}
}

// ---- the session callbacks and the manager's state

// A session that is gone is no longer waited for.
func TestManager_SessionGoneIsNoLongerWaitedFor(t *testing.T) {
	r := newRig(t)
	r.open()
	s1, s2 := uuid.New(), uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.openSession(s2, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	r.sync()
	if _, ok := r.status(liveID); ok {
		t.Fatal("the producer came up with a session still to take its snapshot_complete")
	}
	r.mgr.OnFeedSessionGone(s2)
	eventually(t, "the producer up once the session is gone", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
}

// The producer's last-message timestamp moves with the alive the feed stamped on it, not
// with its creation time, and not for a producer the client disabled.
func TestManager_AliveMovesTheLastMessageTimestampOfAnEnabledProducerToItsReceivedTime(t *testing.T) {
	r := newRig(t)
	if err := r.pm.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.pm.SetProducerState(t.Context(), preID, false); err != nil {
		t.Fatal(err)
	}
	r.open()
	now := r.clock.Now()
	received := now.Wall().Add(2 * time.Second)
	ts := types.MessageTimestamp{Created: now.Wall().Add(-time.Minute), Received: received}
	r.mgr.OnAliveReceived(liveID, ts, now, true, r.enableEpoch(liveID))
	r.mgr.OnAliveReceived(preID, ts, now, true, r.enableEpoch(preID))
	r.sync()
	live, _ := r.pm.GetProducer(t.Context(), liveID)
	if got := live.LastMessageTimestamp(); !got.Equal(received) {
		t.Fatalf("last message timestamp = %v, want the received time %v", got, received)
	}
	pre, _ := r.pm.GetProducer(t.Context(), preID)
	if got := pre.LastMessageTimestamp(); !got.IsZero() {
		t.Fatalf("the disabled producer's last message timestamp moved to %v", got)
	}
}

// A message started while the manager is not open moves no timestamp, and is still
// tracked as in processing.
func TestManager_ProcessingStartedBeforeOpenMovesNoTimestamp(t *testing.T) {
	r := newRig(t)
	if err := r.pm.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	s1 := uuid.New()
	now := r.clock.Now()
	r.mgr.OnMessageProcessingStarted(s1, liveID, now)
	r.mgr.OnMessageProcessingEnded(s1, liveID, now.Wall())
	p, _ := r.pm.GetProducer(t.Context(), liveID)
	if !p.LastMessageTimestamp().IsZero() || !p.LastProcessedMessageGenTimestamp().IsZero() {
		t.Fatalf("timestamps moved before Open: %v, %v", p.LastMessageTimestamp(), p.LastProcessedMessageGenTimestamp())
	}
}

// ---- event recoveries

// An event recovery for a producer no session receives has nothing to wait for, and
// nothing could say its snapshot reached the client: it is refused, no request goes out, and
// nothing is told on the stream.
func TestManager_EventRecoveryWithNoSubscriptionIsRefusedAndNothingIsSent(t *testing.T) {
	r := newRig(t)
	r.open()
	h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(1))
	if !errors.Is(err, ErrNoEventReceiver) || h != nil {
		t.Fatalf("handle, err = %v, %v, want no handle and ErrNoEventReceiver", h, err)
	}
	if got := r.hits.eventRecover.Load(); got != 0 {
		t.Fatalf("event recovery requests = %d, want 0", got)
	}
	r.closeAndCollect()
	for _, m := range r.streamed() {
		if m.EventRecoveryMessage != nil {
			t.Fatal("a refused event recovery was told on the stream")
		}
	}
}

// A subscription bound to specific events is told to the manager with them: an event recovery
// of another event is refused with no request, one of its own is asked for and ends with its
// marker.
func TestManager_EventRecoveryIsAwaitedOnlyByTheSubscriptionBoundToItsEvent(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.mgr.OnClientSessionOpenedFor(s1, types.SpecifiedMatchesOnlyMessageInterest, map[types.URN]struct{}{matchURN(2): {}}, r.clock.Now())
	r.mgr.OnFeedChannelRestored(s1, 1)
	if h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(1)); !errors.Is(err, ErrNoEventReceiver) || h != nil {
		t.Fatalf("handle, err = %v, %v, want no handle and ErrNoEventReceiver", h, err)
	}
	if got := r.hits.eventRecover.Load(); got != 0 {
		t.Fatalf("event recovery requests = %d, want 0", got)
	}
	h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(2))
	if err != nil {
		t.Fatal(err)
	}
	if h.RequestID() == 0 {
		t.Fatal("no request id")
	}
	eventually(t, "the request", func() bool { return r.hits.eventRecover.Load() == 1 })
	r.snapshotComplete(s1, liveID, h.RequestID())
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the marker of the subscription bound to the event did not complete its recovery")
	}
	if res := h.Result(); res.Status != types.RecoveryStatusCompleted {
		t.Fatalf("result = %v, %v, want completed", res.Status, res.Err)
	}
}

// Only a completed event recovery is told on the stream.
func TestManager_EventRecoveryThatFailsIsNotToldOnTheStream(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.hits.refuse.Store(true)
	h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(1))
	if err != nil {
		t.Fatal(err)
	}
	<-h.Done()
	r.sync()
	time.Sleep(50 * time.Millisecond)
	for _, m := range r.streamed() {
		if m.EventRecoveryMessage != nil {
			t.Fatalf("a failed event recovery was told on the stream: %+v", m.EventRecoveryMessage)
		}
	}
}

// ---- the clock the handles are stamped by

// A handle ends at the time of the clock the actor reads, whether its recovery ends or
// the close ends it.
func TestManager_HandlesAreStampedByTheActorsClock(t *testing.T) {
	r := newRig(t)
	r.hits.refuse.Store(true)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.clock.advance(time.Hour) // far from the system's clock
	refused, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(1))
	if err != nil {
		t.Fatal(err)
	}
	<-refused.Done()
	if got, want := refused.Result().EndedAt, r.clock.Now().Wall(); !got.Equal(want) {
		t.Fatalf("a refused recovery ended at %v, want the actor's clock, %v", got, want)
	}

	r.hits.refuse.Store(false)
	pending, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(2))
	if err != nil {
		t.Fatal(err)
	}
	r.sync()
	r.clock.advance(time.Hour)
	r.mgr.Close()
	<-pending.Done()
	if got, want := pending.Result().EndedAt, r.clock.Now().Wall(); !got.Equal(want) {
		t.Fatalf("a recovery the close ended, at %v, want the actor's clock, %v", got, want)
	}
}

// A handle the close fails is stamped by the manager's clock.
func TestManager_FailPendingHandlesStampsByTheManagersClock(t *testing.T) {
	clock := newFakeClock()
	clock.advance(24 * time.Hour)
	m := NewManager(&minimalCfg{}, nil, nil, newDiscardLogger(), 0)
	m.clk = clock
	h := NewHandle(1, liveID, matchURN(1), clock.Now().Wall())
	m.registerHandle(h)
	m.failPendingHandles(ErrManagerClosed)
	if got, want := h.Result().EndedAt, clock.Now().Wall(); !got.Equal(want) {
		t.Fatalf("ended at %v, want the manager's clock, %v", got, want)
	}
}

// A start the client sets after the seeds were read and before the actor is attached
// reaches the actor all the same: the hook is installed before the seeds are read.
func TestManager_StartSetAfterTheSeedsWereReadAndBeforeTheActorIsAttachedIsTheSeed(t *testing.T) {
	r := newRig(t)
	if err := r.pm.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	set := r.clock.Now().Wall().Add(-10 * time.Minute)
	r.mgr.afterSeedsRead = func() {
		if err := r.pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, set); err != nil {
			t.Error(err)
		}
	}
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	if got := r.waitSnapshots(1)[0].afterMillis; got != set.UnixMilli() {
		t.Fatalf("the first recovery after %d, want the start set while Open ran, %d", got, set.UnixMilli())
	}
}

// A recovery whose messages the session dropped because the client had the producer disabled
// did not reach the client: the producer is not up on its snapshot_complete, and the recovery
// is asked for again, through the actor's facts in order.
func TestManager_RecoveryDroppedWhileTheProducerWasDisabledIsAskedForAgain(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	asked := r.waitSnapshots(1)
	id := asked[0].requestID

	if err := r.mgr.OnRecoveryDiscarded(t.Context(), s1, liveID, id); err != nil {
		t.Fatalf("OnRecoveryDiscarded: %v", err)
	}
	r.snapshotComplete(s1, liveID, id)
	r.sync()
	if _, ok := r.status(liveID); ok {
		t.Fatal("the producer came up on a recovery that did not reach the client")
	}
	r.alive(liveID)
	again := r.waitSnapshots(2)
	if again[1].requestID == id {
		t.Fatal("the recovery was not asked for again")
	}
	r.snapshotComplete(s1, liveID, again[1].requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
}

// An alive of the alive channel carries the producer's enable epoch as the manager reads it
// when the alive is received: every change of the producer's enabled state counts.
func TestManager_AliveCarriesTheEnableEpochItWasReceivedIn(t *testing.T) {
	r := newRig(t)
	r.open()
	for _, enabled := range []bool{false, true} {
		if err := r.pm.SetProducerState(t.Context(), liveID, enabled); err != nil {
			t.Fatal(err)
		}
	}
	r.alive(liveID)
	r.sync()
	if got := r.mgr.actor().machine.byID[liveID].subscribedEpoch; got != 2 {
		t.Fatalf("the alive's enable epoch = %d, want 2 (disabled once, enabled once)", got)
	}
}

// A client that disables a producer and enables it again between two looks at the clock, as
// the producer manager counts it: the recovery machine reads the change in the enable epoch
// before the next message moves the checkpoint, and asks for the disabled period from where the
// session was.
func TestManager_DisableAndEnableBetweenTwoTicksAskForTheDisabledPeriod(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
	r.clock.advance(time.Second)
	at := r.processed(s1, liveID)
	r.sync()
	for _, enabled := range []bool{false, true} {
		if err := r.pm.SetProducerState(t.Context(), liveID, enabled); err != nil {
			t.Fatal(err)
		}
	}
	r.clock.advance(time.Second)
	r.processed(s1, liveID)
	r.tick()
	second := r.waitSnapshots(2)[1]
	if second.producer != "live" || second.afterMillis != at.UnixMilli() {
		t.Fatalf("the recovery of the disabled period: producer %q after %d, want live after %d", second.producer, second.afterMillis, at.UnixMilli())
	}
	r.snapshotComplete(s1, liveID, second.requestID)
	eventually(t, "the live producer up again", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
}

// factGate holds the actor inside its handling until released, so that what is posted meanwhile
// queues behind it. Tests only.
type factGate struct{ entered, release chan struct{} }

func (factGate) isFact() {}

// A session registers while the actor is busy with a fact posted before it, the live producer
// recovered and received by no other session. The client disables the producer and enables it
// again before the actor gets to the session's open: the fact ahead of it reads the enable with
// no session to give a gap to. The open carries the reading the registration took, so the
// session's lane still gets a gap, and what it dropped is asked for.
func TestManager_ASessionWhoseOpenIsQueuedBehindAnEnableGetsTheDisabledPeriod(t *testing.T) {
	r := newRig(t)
	r.open()
	r.openQueuedBehindAnEnable(liveID, "live")
}

// openQueuedBehindAnEnable has a session, the only one, recover the producer and close; then a
// second session registers while the actor is held inside a fact posted before it, with an alive
// of the producer queued ahead of its open, and the client disables the producer and enables it
// again before the actor is let go. The alive reads the enable with no session to give a gap to,
// and the second session's open is judged by the reading its registration took: the recovery of
// what it dropped is asked for, from no later than where it registered.
//
// The actor is held for no longer than the test: its release is registered as a cleanup that
// runs before the manager's close, and the wait to enter it is bounded.
func (r *rig) openQueuedBehindAnEnable(producerID int, name string) {
	t := r.t
	t.Helper()
	a := r.mgr.actor()
	a.setBeforeHandle(func(f fact) {
		switch f := f.(type) {
		case factBarrier:
			close(f.done)
		case factGate:
			close(f.entered)
			<-f.release
		}
	})
	asked := func() []recordedRequest {
		var of []recordedRequest
		for _, s := range r.hits.snapshots() {
			if s.producer == name {
				of = append(of, s)
			}
		}
		return of
	}
	waitAsked := func(n int) []recordedRequest {
		t.Helper()
		eventually(t, strconv.Itoa(n)+" snapshot recoveries of "+name, func() bool { return len(asked()) >= n })
		return asked()
	}
	up := func(what string) {
		t.Helper()
		eventually(t, what, func() bool { s, ok := r.status(producerID); return ok && !s.IsDown() })
	}
	s1, s2 := uuid.New(), uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(producerID)
	first := waitAsked(1)[0]
	r.snapshotComplete(s1, producerID, first.requestID)
	up("the producer up")
	r.mgr.OnFeedSessionGone(s1)
	r.sync()
	r.clock.advance(time.Second)
	gate := factGate{entered: make(chan struct{}), release: make(chan struct{})}
	if !a.postEssential(gate) {
		t.Fatal("the actor took no gate")
	}
	release := sync.OnceFunc(func() { close(gate.release) })
	t.Cleanup(release)
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the actor did not enter the gate")
	}
	r.alive(producerID) // queued ahead of the session's open
	opened := r.clock.Now().Wall()
	r.openSession(s2, types.AllMessageInterest)
	for _, enabled := range []bool{false, true} {
		if err := r.pm.SetProducerState(t.Context(), producerID, enabled); err != nil {
			t.Fatal(err)
		}
	}
	release()
	r.sync()
	r.clock.advance(time.Second)
	r.alive(producerID)
	second := waitAsked(2)[1]
	if second.afterMillis > opened.UnixMilli() {
		t.Fatalf("the recovery of what the session dropped: after %d, want no later than %d", second.afterMillis, opened.UnixMilli())
	}
	r.snapshotComplete(s2, producerID, second.requestID)
	up("the producer up again")
}

// lateID is a producer of the catalog that is not active when the feed opens: the recovery
// starts without it, and learns it from its first alive once the client enables it.
const lateID = 4

// newRigWithLateProducer is newRig with the late producer in the catalog besides the fixture's.
func newRigWithLateProducer(t *testing.T) *rig {
	t.Helper()
	body := strings.Replace(producersBody, "</producers>",
		`  <producer id="4" name="late" description="Late" active="false" api_url="https://x" scope="live" stateful_recovery_window_in_minutes="60"/>
</producers>`, 1)
	return newRigWith(t, func(w http.ResponseWriter, req *http.Request) bool {
		if !strings.HasSuffix(req.URL.Path, "/descriptions/producers") {
			return false
		}
		_, _ = io.WriteString(w, body)
		return true
	})
}

// newRigWithLateProducerAndAnUnknownScope is newRigWithLateProducer with one more entry the
// catalog has not activated, whose scope the SDK does not know: the feed opens with it, as
// it opens with any inactive entry.
func newRigWithLateProducerAndAnUnknownScope(t *testing.T) *rig {
	t.Helper()
	body := strings.Replace(producersBody, "</producers>",
		`  <producer id="4" name="late" description="Late" active="false" api_url="https://x" scope="live" stateful_recovery_window_in_minutes="60"/>
  <producer id="5" name="retired" description="Retired" active="false" api_url="https://x" scope="some_future_scope" stateful_recovery_window_in_minutes="60"/>
</producers>`, 1)
	return newRigWith(t, func(w http.ResponseWriter, req *http.Request) bool {
		if !strings.HasSuffix(req.URL.Path, "/descriptions/producers") {
			return false
		}
		_, _ = io.WriteString(w, body)
		return true
	})
}

// As for a session whose open is queued behind an enable, with a producer the recovery learned
// after the start, and a catalog that also has an inactive entry whose scope the SDK does not
// know: the registration reads every producer it can, the late one included, and leaves that
// entry out. So the session's open is judged by the late producer's reading at the registration,
// and what the session dropped of it is asked for.
func TestManager_ARegistrationReadsALateProducerBesideAnEntryWithAnUnknownScope(t *testing.T) {
	r := newRigWithLateProducerAndAnUnknownScope(t)
	r.open()
	if err := r.pm.SetProducerState(t.Context(), lateID, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.mgr.actor().catalog.enableReadings(types.AllMessageInterest)[lateID]; !ok {
		t.Fatal("the registration has no reading of the late producer")
	}
	r.openQueuedBehindAnEnable(lateID, "late")
}

// A session registers with a reading of the enabled state of every producer of the catalog in
// its interest, not only of those active when the feed opened: the machine tracks a producer
// it learns later all the same, and judges a session's new lane of it by that reading.
func TestManager_ARegistrationReadsEveryProducerOfTheCatalog(t *testing.T) {
	r := newRigWithLateProducer(t)
	r.open()
	if err := r.pm.SetProducerState(t.Context(), lateID, true); err != nil {
		t.Fatal(err)
	}
	readings := r.mgr.actor().catalog.enableReadings(types.AllMessageInterest)
	got, ok := readings[lateID]
	if !ok {
		t.Fatal("the registration has no reading of the producer the catalog had not activated")
	}
	if want := (enableReading{enabled: true, epoch: r.enableEpoch(lateID)}); got != want {
		t.Fatalf("the reading of the late producer = %+v, want %+v", got, want)
	}
	for _, id := range []int{liveID, preID, mixedID} {
		if _, ok := readings[id]; !ok {
			t.Fatalf("the registration has no reading of producer %d", id)
		}
	}
}

// A producer the catalog has but had not activated when the feed opened, which the client
// enables and the machine learns from its first alive, recovers and is up. A session that opens
// later reads its enabled state as it registers, as it reads every producer of the catalog: it
// stayed enabled throughout, so the session's open owes no gap of a disabled period and takes
// it down for nothing.
func TestManager_ASessionOpenedLaterKeepsUpAProducerLearnedAfterTheStart(t *testing.T) {
	r := newRigWithLateProducer(t)
	r.open()
	if err := r.pm.SetProducerState(t.Context(), lateID, true); err != nil {
		t.Fatal(err)
	}
	if r.enableEpoch(lateID) == 0 {
		t.Fatal("the producer enabled after the start has the first enable epoch")
	}
	s1, s2 := uuid.New(), uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(lateID)
	first := r.waitSnapshots(1)[0]
	if first.producer != "late" {
		t.Fatalf("the first recovery is of producer %q, want late", first.producer)
	}
	r.snapshotComplete(s1, lateID, first.requestID)
	eventually(t, "the late producer up", func() bool { s, ok := r.status(lateID); return ok && !s.IsDown() })
	// the actor updates the status before it streams it: the baseline counts it once collected
	r.collect()
	told := len(r.statuses(lateID))
	r.clock.advance(time.Second)
	r.openSession(s2, types.AllMessageInterest)
	r.sync()
	r.clock.advance(time.Second)
	r.alive(lateID)
	r.collect()
	if s, ok := r.status(lateID); !ok || s.IsDown() {
		t.Fatal("the late producer is down once a session opened, though it stayed enabled")
	}
	if got := r.statuses(lateID)[told:]; len(got) != 0 {
		t.Fatalf("the late producer's statuses since the session opened = %d, want none", len(got))
	}
	if got := len(r.hits.snapshots()); got != 1 {
		t.Fatalf("snapshot recoveries = %d, want the first alone", got)
	}
}

// With a sink set the manager hands every message to it, in order, however many: the
// 1,024-entry drop-oldest channel is not in the way, so nothing is lost before the sink.
func TestManager_SinkTakesEveryMessageInOrderWithoutTheBoundedChannel(t *testing.T) {
	r := newRig(t)
	var mu sync.Mutex
	var got []int
	r.mgr.SetRecoverySink(func(m types.RecoveryMessage) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, m.EventRecoveryMessage.RequestID())
	})
	r.open()
	const burst = 3 * 1024
	for i := range burst {
		r.mgr.emitRecoveryMessage(types.RecoveryMessage{EventRecoveryMessage: &eventRecoveryMessageImpl{requestID: i + 1}})
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != burst {
		t.Fatalf("the sink took %d of %d", len(got), burst)
	}
	for i, id := range got {
		if id != i+1 {
			t.Fatalf("message %d is request %d: out of order", i, id)
		}
	}
	if n := len(r.streamed()); n != 0 {
		t.Fatalf("%d messages on the channel although a sink is set", n)
	}
}

// Without a sink the channel is used, as before.
func TestManager_WithoutASinkTheChannelCarriesTheMessages(t *testing.T) {
	r := newRig(t)
	r.open()
	r.mgr.emitRecoveryMessage(types.RecoveryMessage{EventRecoveryMessage: &eventRecoveryMessageImpl{requestID: 5}})
	r.collect()
	if n := len(r.streamed()); n != 1 {
		t.Fatalf("%d messages on the channel, want 1", n)
	}
}

// Through the real manager and actor: the receipt of the snapshot_complete does not bring the
// producer up; the settlement of every session does, and with it the end of the recovery is
// told to the handler.
func TestManager_ProducerUpOnlyAfterEverySessionSettledThroughTheMarker(t *testing.T) {
	r := newRig(t)
	var mu sync.Mutex
	var ends []RequestEnd
	r.mgr.SetRequestEndHandler(func(e RequestEnd) {
		mu.Lock()
		ends = append(ends, e)
		mu.Unlock()
	})
	r.open()
	s1, s2 := uuid.New(), uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.openSession(s2, types.AllMessageInterest)
	r.alive(liveID)
	id := r.waitSnapshots(1)[0].requestID
	r.snapshotCompleteReceived(s1, liveID, id)
	r.snapshotCompleteReceived(s2, liveID, id)
	r.sync()
	if _, ok := r.status(liveID); ok {
		t.Fatal("the producer came up on the receipts alone")
	}
	if err := r.mgr.OnSnapshotCompleteSettled(t.Context(), s1, liveID, id); err != nil {
		t.Fatal(err)
	}
	r.sync()
	if _, ok := r.status(liveID); ok {
		t.Fatal("the producer came up with one session settled of two")
	}
	if err := r.mgr.OnSnapshotCompleteSettled(t.Context(), s2, liveID, id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the live producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
	mu.Lock()
	defer mu.Unlock()
	if len(ends) != 1 || !ends[0].Completed || len(ends[0].Sessions) != 2 {
		t.Fatalf("ends = %+v, want one completed end for both sessions", ends)
	}
	if ends[0].Producer == nil || ends[0].Producer.ID() != liveID {
		t.Fatalf("the end carries producer %v, want the live producer", ends[0].Producer)
	}
}

// The path from the actor's finished through the manager to the handler, with a real actor
// and manager: the end reaches the handler; one no session awaited is told too, with no
// sessions (a session that was not named may hold a settlement for the request, which only the
// end cancels); a producer the catalog cannot find is still told, with no producer; and nothing
// is told once the manager is not open.
func TestManager_FinishedReachesTheHandlerAlsoWithNoSessionsAndWithoutAProducerWhenItIsUnknown(t *testing.T) {
	r := newRig(t)
	var mu sync.Mutex
	var ends []RequestEnd
	r.mgr.SetRequestEndHandler(func(e RequestEnd) {
		mu.Lock()
		ends = append(ends, e)
		mu.Unlock()
	})
	r.open()
	a := r.mgr.actor()
	told := func() []RequestEnd { mu.Lock(); defer mu.Unlock(); return append([]RequestEnd(nil), ends...) }
	s := uuid.New()

	a.finished(RequestEnd{ProducerID: liveID, RequestID: 1, Completed: true}) // no session
	if got := told(); len(got) != 1 || got[0].RequestID != 1 || len(got[0].Sessions) != 0 {
		t.Fatalf("ends = %+v, want request 1 told with no sessions", got)
	}
	a.finished(RequestEnd{ProducerID: liveID, RequestID: 2, Completed: true, Sessions: []uuid.UUID{s}})
	if got := told(); len(got) != 2 || got[1].RequestID != 2 || got[1].Producer == nil || got[1].Producer.ID() != liveID {
		t.Fatalf("ends = %+v, want request 2 with the live producer", got)
	}
	a.finished(RequestEnd{ProducerID: 987654, RequestID: 3, Sessions: []uuid.UUID{s}}) // unknown producer
	got := told()
	if len(got) != 3 || got[2].RequestID != 3 || got[2].Producer != nil {
		t.Fatalf("ends = %+v, want request 3 told with no producer", got)
	}
	r.mgr.Close()
	a.finished(RequestEnd{ProducerID: liveID, RequestID: 4, Sessions: []uuid.UUID{s}})
	if n := len(told()); n != 3 {
		t.Fatalf("%d ends told, want none once the manager is closed", n-3)
	}
}

// A handler set after Open is told too (it is read at each end), and none set is no failure.
func TestManager_EndWithNoHandlerIsNoFailure(t *testing.T) {
	r := newRig(t)
	r.open()
	r.mgr.actor().finished(RequestEnd{ProducerID: liveID, RequestID: 1, Sessions: []uuid.UUID{uuid.New()}})
}

// The manager gives the take stamp the clock offset of the producer's alives, none before one.
func TestManager_WithClockCarriesTheOffsetOfTheProducersAlives(t *testing.T) {
	r := newRig(t)
	r.open()
	if r.mgr.WithClock(liveID, r.clock.Now()).known {
		t.Error("an offset is known before the first alive")
	}
	r.alive(liveID)
	r.clock.advance(time.Second)
	if !r.mgr.WithClock(liveID, r.clock.Now()).known {
		t.Error("the offset of the alive is not carried")
	}
}
