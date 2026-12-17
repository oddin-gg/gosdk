package recovery

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/api"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/types"
)

// The recovery actor on its own: what its queues keep and drop, in what order
// it takes them, and how it closes. The actor here has the real producer manager
// and machine over the fixture, a clock the test moves, and the fake of the
// manager; unless a test runs it, its loop does not, and the test takes turns by
// hand.

// actorRig is an actor over the fixture that is not running yet.
type actorRig struct {
	t     *testing.T
	a     *recoveryActor
	ops   *fakeManagerOps
	pm    *producer.Manager
	clock *fakeClock
	hits  *recoveryHits
	srv   *httptest.Server
}

func newActorRig(t *testing.T, edit ...func(*minimalCfg)) *actorRig {
	t.Helper()
	return newActorRigAs(t, nil, edit...)
}

// newActorRigAs is newActorRig with the producer manager prepared by setUp before the
// actor is built, as a client prepares it before it connects.
func newActorRigAs(t *testing.T, setUp func(pm *producer.Manager, clock *fakeClock), edit ...func(*minimalCfg)) *actorRig {
	t.Helper()
	srv, hits := fixtureSrv(t)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	cfg := &minimalCfg{apiURL: u.Host, token: "tok"}
	for _, e := range edit {
		e(cfg)
	}
	pm := producer.NewManager(cfg, apiClientFor(srv, cfg), newDiscardLogger())
	if err := pm.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	active, err := pm.ActiveProducers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	producers := make([]types.Producer, 0, len(active))
	for _, p := range active {
		producers = append(producers, p)
	}
	ops := newFakeManagerOps()
	clock := newFakeClock()
	clock.wall = time.Now().Truncate(time.Millisecond)
	if setUp != nil {
		setUp(pm, clock)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	a := newRecoveryActor(ctx, cfg, apiClientFor(srv, cfg), pm, ops, newDiscardLogger(), clock, producers, 0)
	return &actorRig{t: t, a: a, ops: ops, pm: pm, clock: clock, hits: hits, srv: srv}
}

// drainAll takes turns until the queues are empty.
func (r *actorRig) drainAll() {
	r.t.Helper()
	for range 1000 {
		r.a.drain()
		r.a.essentialMu.Lock()
		empty := len(r.a.essential) == 0
		r.a.essentialMu.Unlock()
		if empty && len(r.a.samples) == 0 && len(r.a.commands) == 0 {
			return
		}
	}
	r.t.Fatal("the queues did not empty")
}

// withoutFullAsked clears what the close's fallback reads of the live producer: the producer
// had a full snapshot asked at its start (the zero time of a cold start), which the fallback
// answers with the zero time (TestActorClose_FallbackIsTheZeroTime...). The rule the test is of,
// where the facts left would take a timed point, is the one for a producer that had none.
func withoutFullAsked(r *actorRig) { r.a.machine.byID[liveID].fullAsked = false }

// closeBeforeRunning has the close in place before the actor's loop starts, so
// the facts queued are those the close finds.
func (r *actorRig) closeBeforeRunning() {
	r.t.Helper()
	r.a.signalStop()
	go r.a.run()
	if !r.stop() {
		r.t.Fatal("the actor did not stop")
	}
}

// handled records what the actor handles, in order.
type handled struct {
	mu    sync.Mutex
	facts []fact
}

func (h *handled) add(f fact) {
	h.mu.Lock()
	h.facts = append(h.facts, f)
	h.mu.Unlock()
}

func (h *handled) all() []fact {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]fact(nil), h.facts...)
}

func (r *actorRig) record() *handled {
	h := &handled{}
	r.a.setBeforeHandle(h.add)
	return h
}

// run runs the actor's loop, which the test stops with stop.
func (r *actorRig) run() {
	r.t.Helper()
	go r.a.run()
	r.t.Cleanup(func() { r.stop() })
}

func (r *actorRig) stop() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return r.a.stopBounded(ctx)
}

func (r *actorRig) stamp() Stamp { return r.clock.Now() }

// start opens one session of interest and starts the feed, taking the facts by hand.
func (r *actorRig) startWith(interest types.MessageInterest, sessions ...int) {
	r.t.Helper()
	for _, n := range sessions {
		r.a.handle(factOpened{session: sid(n), interest: interest, at: r.stamp()})
		r.a.handle(factChannelReopened{session: sid(n), gen: 1})
	}
	r.a.handle(factStart{})
}

// postAlive posts an alive of the producer generated now, in the enable epoch the
// producers have until a test changes their state: 0.
func (r *actorRig) postAlive(producerID int, subscribed bool) {
	now := r.stamp()
	r.a.onAlive(producerID, now.Wall(), now, subscribed, 0)
}

func kinds(facts []fact) []string {
	out := make([]string, len(facts))
	for i, f := range facts {
		out[i] = strings.TrimPrefix(fmt.Sprintf("%T", f), "recovery.")
	}
	return out
}

// ---- the queues

// The essential facts are never dropped, however many are posted: the queue has
// no capacity of its own.
func TestActor_EssentialFactsAreNeverDropped(t *testing.T) {
	r := newActorRig(t)
	h := r.record()
	const n = sampleCapacity + commandCapacity + 5000
	for i := range n {
		if !r.a.postEssential(factChannelReopened{session: sid(i % 7), gen: 2}) {
			t.Fatalf("essential fact %d refused", i)
		}
	}
	r.a.drain()
	if got := len(h.all()); got != n {
		t.Fatalf("handled %d essential facts, posted %d", got, n)
	}
}

// The samples are lossy: a full queue drops one and counts it, and an essential
// fact posted meanwhile is not touched.
func TestActor_SamplesAreLossyAndEssentialFactsAreNot(t *testing.T) {
	r := newActorRig(t)
	h := r.record()
	r.a.handle(factStart{})
	h.mu.Lock()
	h.facts = nil
	h.mu.Unlock()
	for i := 0; i < sampleCapacity+10; i++ {
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: r.clock.Now().Wall(), taken: r.stamp()})
	}
	if got := r.a.counters.samplesDropped.Load(); got != 10 {
		t.Fatalf("samples dropped = %d, want 10", got)
	}
	if !r.a.postEssential(factChannelLost{session: sid(1), gen: 1}) {
		t.Fatal("an essential fact was refused beside a full sample queue")
	}
	r.drainAll()
	facts := kinds(h.all())
	if len(facts) != sampleCapacity+1 {
		t.Fatalf("handled %d facts, want the essential one and %d samples", len(facts), sampleCapacity)
	}
	if facts[0] != "factChannelLost" {
		t.Fatalf("first handled = %s, want the essential fact before every sample", facts[0])
	}
}

// A sample posted after an essential fact is not handled before it: what a session
// finished on a new channel cannot move a checkpoint before the loss of the old
// channel is known.
func TestActor_SamplePostedAfterAnEssentialFactIsNotHandledBeforeIt(t *testing.T) {
	r := newActorRig(t)
	h := r.record()
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, taken: r.stamp()})
	r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, taken: r.stamp()})
	r.a.drain()
	got := kinds(h.all())
	want := []string{"factChannelLost", "factProcessed", "factProcessed"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("handled %v, want %v", got, want)
	}
}

// The essential queue is looked at after a sample is taken, not only before: a
// poster that put an essential fact in and then a sample, after the actor looked,
// still has the essential fact handled first.
func TestActor_SampleTakenAfterAnEssentialFactWasPostedIsHandledAfterIt(t *testing.T) {
	r := newActorRig(t)
	h := r.record()
	posted := false
	r.a.beforeSample = func() {
		// the actor has looked at the essential queue and found it empty; the
		// fact and the sample arrive now, in that order
		if !posted {
			posted = true
			r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
			r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, taken: r.stamp()})
		}
	}
	r.a.drain()
	got := kinds(h.all())
	want := []string{"factChannelLost", "factProcessed"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("handled %v, want %v", got, want)
	}
}

// The commands wait behind what is essential, too, and a full queue of them
// refuses a request, answered at once.
func TestActor_CommandsAreBoundedAndYieldToEssentialFacts(t *testing.T) {
	r := newActorRig(t)
	h := r.record()
	cmds := make([]*recoverEventCommand, 0, commandCapacity)
	for i := range commandCapacity {
		c := &recoverEventCommand{producerID: liveID, eventID: matchURN(i + 1), reply: make(chan recoverEventReply, 1)}
		if err := r.a.postCommand(t.Context(), c); err != nil {
			t.Fatalf("command %d refused: %v", i, err)
		}
		cmds = append(cmds, c)
	}
	extra := &recoverEventCommand{producerID: liveID, eventID: matchURN(99999), reply: make(chan recoverEventReply, 1)}
	if err := r.a.postCommand(t.Context(), extra); !errors.Is(err, errCommandsFull) {
		t.Fatalf("a request beyond the capacity: %v, want errCommandsFull", err)
	}
	if got := r.a.counters.commandsRefused.Load(); got != 1 {
		t.Fatalf("requests refused = %d, want 1", got)
	}
	r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
	r.drainAll()
	got := kinds(h.all())
	if got[0] != "factChannelLost" {
		t.Fatalf("handled first %s, want the essential fact", got[0])
	}
	for _, c := range cmds {
		select {
		case <-c.reply:
		default:
			t.Fatal("a command was left unanswered after the turns")
		}
	}
}

// A stream of event recovery requests holds up no turn: the actor takes a bounded
// number before it looks at the clock and the rest again.
func TestActor_StreamOfEventRecoveryRequestsHoldsUpNoTurn(t *testing.T) {
	// the feed has not started: each request is refused at once, so no request goes
	// out and no answer comes back to interrupt the turn
	r := newActorRig(t)
	for range commandsPerTurn + 100 {
		c := &recoverEventCommand{producerID: liveID, eventID: matchURN(1), reply: make(chan recoverEventReply, 1)}
		if err := r.a.postCommand(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	r.a.drain()
	if got := len(r.a.commands); got != 100 {
		t.Fatalf("%d requests left after a turn, want 100 of the %d", got, commandsPerTurn+100)
	}
	select {
	case <-r.a.wake:
	default:
		t.Fatal("a turn that left requests behind did not nudge the actor again")
	}
	r.a.drain()
	if got := len(r.a.commands); got != 0 {
		t.Fatalf("%d requests left after the second turn", got)
	}
}

// ---- the alives

// The alives of a producer wait in one slot, however many arrive, and an
// unsubscribed one in it still opens its gap: the machine is given the last
// subscribed alive before it, the unsubscribed one, and the latest.
func TestActor_AlivesInARowTakeOneSlotAndAnUnsubscribedOneInItStillOpensTheGap(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	var queued int
	r.postAlive(liveID, true)
	r.clock.advance(time.Second)
	subscribedBefore := r.clock.Now().Wall()
	r.postAlive(liveID, true)
	r.clock.advance(time.Second)
	r.postAlive(liveID, false)
	for range 100 {
		r.clock.advance(100 * time.Millisecond)
		r.postAlive(liveID, true)
		// an alive of a session is a sample of its own, and takes no slot
		now := r.stamp()
		r.a.postSample(factSessionAlive{gen: 1, session: sid(1), producer: liveID, generatedAt: now.Wall(), taken: now, subscribed: true})
	}
	r.postAlive(preID, true)
	r.a.essentialMu.Lock()
	for _, f := range r.a.essential {
		if _, ok := f.(*factAlives); ok {
			queued++
		}
	}
	r.a.essentialMu.Unlock()
	if queued != 2 {
		t.Fatalf("alive facts queued = %d, want one per producer (2)", queued)
	}
	r.a.drain()
	tr := r.a.machine.byID[liveID]
	if tr.gap == nil {
		t.Fatal("the unsubscribed alive in the slot opened no gap")
	}
	if !tr.gap.from.Equal(subscribedBefore) {
		t.Fatalf("gap from %v, want the last subscribed alive before the unsubscribed one, %v", tr.gap.from, subscribedBefore)
	}
	if r.a.machine.byID[preID].hasAlive != true {
		t.Fatal("the other producer's alive was not taken")
	}
}

// Alives joined in one slot keep the producer's clock as each of them shows it: an alive
// of a producer behind the SDK's clock and one stamped ahead, queued before the actor
// drains, leave the safe point no later than the producer's clock as the first shows it.
func TestActor_AlivesJoinedInASlotKeepTheClockEachShows(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	const behind = 10 * time.Second
	now := r.stamp()
	r.a.onAlive(liveID, now.Wall().Add(-behind), now, true, 0)
	r.clock.advance(time.Second)
	now = r.stamp()
	r.a.onAlive(liveID, now.Wall().Add(30*time.Second), now, true, 0)
	r.a.drain()
	tr := r.a.machine.byID[liveID]
	producerNow := now.Wall().Add(-behind)
	if tr.safePoint.After(producerNow) {
		t.Fatalf("safe point %v after the producer's clock %v", tr.safePoint, producerNow)
	}
}

// Each alive counts once among the offsets of the last minute, whether the actor hands it
// over alone or joined with others: forty alives in forty seconds, the first of a producer's
// clock ten seconds behind, keep that one among them, so the producer's now a point is
// placed at stays ten seconds behind the SDK's clock.
func TestActor_EachAliveCountsOnceAmongTheOffsetsOfTheLastMinute(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	now := r.stamp()
	r.a.onAlive(liveID, now.Wall().Add(-10*time.Second), now, true, 0)
	r.a.drain()
	for range 39 {
		r.clock.advance(time.Second)
		r.postAlive(liveID, true)
		r.a.drain()
	}
	tr := r.a.machine.byID[liveID]
	if got := len(tr.recentOffsets); got != 40 {
		t.Fatalf("offsets kept = %d, want one for each of the 40 alives", got)
	}
	now = r.stamp()
	if got, want := tr.pointNow(now), now.Wall().Add(-10*time.Second); got.After(want) {
		t.Fatalf("producer's now for the points %v, after %v", got, want)
	}
}

// The clocks a slot keeps are the newest maxRecentOffsets of the alives joined in it.
func TestAliveSlot_KeepsTheClocksOfTheNewestAlivesUpToTheCap(t *testing.T) {
	var s aliveSlot
	for i := range maxRecentOffsets + 6 {
		s.add(aliveSeen{generatedAt: time.Unix(int64(i+1), 0), subscribed: true})
	}
	expect(t, len(s.clocks), maxRecentOffsets, "clocks kept")
	expect(t, s.clocks[len(s.clocks)-1].generatedAt.Unix(), int64(maxRecentOffsets+6), "the newest kept")
	expect(t, s.clocks[0].generatedAt.Unix(), int64(7), "the oldest kept")
}

// An alive with no positive timestamp joined in a slot with a valid one stays out of the
// clocks the points read, as an alive handled on its own does.
func TestActor_AliveWithoutAPositiveStampJoinedInASlotStaysOutOfTheClocks(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	now := r.stamp()
	r.a.onAlive(liveID, time.UnixMilli(0), now, true, 0)
	r.clock.advance(time.Second)
	r.postAlive(liveID, true)
	r.a.drain()
	tr := r.a.machine.byID[liveID]
	if got := len(tr.recentOffsets); got != 1 {
		t.Fatalf("offsets kept = %d, want the valid alive's alone", got)
	}
	now = r.stamp()
	expectTime(t, tr.pointNow(now), now.Wall(), "the producer's now for the points")
}

// An alive stamped more than a day behind the SDK's clock is refused where it comes in and
// counted: on its own, it enters no offset; joined in a slot after an alive on time, it does
// not take that alive's place, which the machine still handles.
func TestActor_AliveStampedMoreThanADayBehindIsRefusedAndCounted(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	tr := r.a.machine.byID[liveID]
	kept := len(tr.recentOffsets)
	r.clock.advance(time.Second)
	now := r.stamp()
	r.a.onAlive(liveID, now.Wall().Add(-farBehind-time.Millisecond), now, true, 0)
	r.a.drain()
	expect(t, len(tr.recentOffsets), kept, "offsets kept after the alive more than a day behind")
	expectTime(t, tr.pointNow(r.stamp()), r.stamp().Wall(), "the producer's now for the points")
	expect(t, r.a.counters.alivesRefused.Load(), uint64(1), "alives refused")

	r.clock.advance(time.Second)
	onTime := r.stamp()
	r.postAlive(liveID, true)
	r.clock.advance(time.Second)
	now = r.stamp()
	r.a.onAlive(liveID, now.Wall().Add(-farBehind-time.Millisecond), now, true, 0)
	r.a.drain()
	expect(t, tr.lastAliveAt, onTime.mono, "the last alive the machine handled")
	expectTime(t, tr.pointNow(r.stamp()), r.stamp().Wall(), "the producer's now for the points, joined")
	expect(t, r.a.counters.alivesRefused.Load(), uint64(2), "alives refused")
}

// A client's start ahead, and the first two alives of a producer half a minute behind the
// SDK's clock joined in one slot while the actor was busy: the lanes take the producer's
// clock as the first of them shows it, as they do when each alive is handled on its own,
// not as the second, ten seconds later, would place it.
func TestActor_FirstAlivesJoinedInASlotHoldTheStartWhereTheFirstShowsTheClock(t *testing.T) {
	for _, joined := range []bool{true, false} {
		r := newActorRigAs(t, func(pm *producer.Manager, clock *fakeClock) {
			if err := pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, clock.Now().Wall().Add(59*time.Second)); err != nil {
				t.Fatal(err)
			}
		})
		r.startWith(types.AllMessageInterest, 1)
		r.a.drain()
		first := r.stamp()
		r.a.onAlive(liveID, first.Wall().Add(-30*time.Second), first, true, 0)
		if !joined {
			r.a.drain()
		}
		r.clock.advance(10 * time.Second)
		now := r.stamp()
		r.a.onAlive(liveID, now.Wall().Add(-30*time.Second), now, true, 0)
		r.a.drain()
		cp := r.a.machine.session(sid(1)).lane(liveID).checkpoint
		expectTime(t, cp, first.Wall().Add(-30*time.Second), "the session's checkpoint, joined "+strconv.FormatBool(joined))
	}
}

// A client's start ahead, and the first two alives of a producer joined in one slot while the
// actor was busy: the first stamped ahead of the SDK's clock, the second, ten seconds later,
// showing the producer half a minute behind it. The slot asks for the first recovery at once,
// and it starts, as the session's checkpoint does, at the producer's clock at the first alive's
// receipt as the second places it, not at the SDK's clock the first alive alone placed it at.
func TestActor_FirstAlivesJoinedInASlotTakeTheStartBackToTheFirstAsTheLowestPlacesIt(t *testing.T) {
	r := newActorRigAs(t, func(pm *producer.Manager, clock *fakeClock) {
		if err := pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, clock.Now().Wall().Add(59*time.Second)); err != nil {
			t.Fatal(err)
		}
	})
	r.startWith(types.AllMessageInterest, 1)
	r.a.drain()
	first := r.stamp()
	r.a.onAlive(liveID, first.Wall().Add(20*time.Second), first, true, 0)
	r.clock.advance(10 * time.Second)
	now := r.stamp()
	r.a.onAlive(liveID, now.Wall().Add(-30*time.Second), now, true, 0)
	r.a.drain()
	want := first.Wall().Add(-30 * time.Second)
	a := r.a.machine.byID[liveID].active
	if a == nil {
		t.Fatal("the slot asked for no recovery")
	}
	expectTime(t, a.after, want, "the first recovery")
	expectTime(t, r.a.machine.session(sid(1)).lane(liveID).checkpoint, want, "the session's checkpoint")
}

// A client's start ahead, the session's queue not bound, so nothing is asked for: the first
// two alives of a producer half a minute behind, half a minute apart, joined in one slot,
// then an alive in a fact of its own showing the producer a minute behind. The slot's first
// alive is the first the producer's clock is known at, so the later alive takes the
// session's start back to the producer's clock at its receipt, a minute behind it.
func TestActor_LaterAliveTakesTheStartBackToTheFirstAliveOfASlot(t *testing.T) {
	r := newActorRigAs(t, func(pm *producer.Manager, clock *fakeClock) {
		if err := pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, clock.Now().Wall().Add(59*time.Second)); err != nil {
			t.Fatal(err)
		}
	})
	r.startWith(types.AllMessageInterest, 1)
	r.a.handle(factChannelLost{session: sid(1), gen: 1})
	r.a.drain()
	first := r.stamp()
	r.a.onAlive(liveID, first.Wall().Add(-30*time.Second), first, true, 0)
	r.clock.advance(30 * time.Second)
	now := r.stamp()
	r.a.onAlive(liveID, now.Wall().Add(-30*time.Second), now, true, 0)
	r.a.drain()
	r.clock.advance(10 * time.Second)
	now = r.stamp()
	r.a.onAlive(liveID, now.Wall().Add(-time.Minute), now, true, 0)
	r.a.drain()
	if r.a.machine.byID[liveID].active != nil {
		t.Fatal("a recovery was asked for while the session's queue is not bound")
	}
	expectTime(t, r.a.machine.session(sid(1)).lane(liveID).checkpoint, first.Wall().Add(-time.Minute), "the session's checkpoint")
}

// An initial snapshot interval, a producer up, and a slot of two alives: the clocks of the
// slot take nothing back once the machine has handled an alive of the producer, so the
// session's checkpoint and the resume point stay where the processed message put them, not
// the interval back.
func TestActor_SlotOfAlivesOfAProducerUpTakesNothingBack(t *testing.T) {
	r := newActorRig(t)
	r.a.machine.settings.initialSnapshot = 30 * time.Minute
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	id := r.a.machine.byID[liveID].active.requestID
	r.a.postAnswer(id, nil)
	r.clock.advance(time.Second)
	r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: id, taken: r.stamp()})
	r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: id})
	r.a.drain()
	if r.a.machine.byID[liveID].down {
		t.Fatal("the producer is not up after its first recovery")
	}
	r.clock.advance(time.Second)
	r.postAlive(liveID, true)
	taken := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: taken.Wall(), taken: taken})
	r.drainAll()
	cp := r.a.machine.session(sid(1)).lane(liveID).checkpoint
	expectTime(t, cp, taken.Wall(), "the session's checkpoint before the slot")
	r.clock.advance(time.Second)
	r.postAlive(liveID, true)
	r.clock.advance(time.Second)
	r.postAlive(liveID, true)
	r.a.drain()
	expectTime(t, r.a.machine.session(sid(1)).lane(liveID).checkpoint, cp, "the session's checkpoint after the slot")
	expectTime(t, r.timestampForRecovery(liveID), cp, "the resume point after the slot")
}

// An alive is never dropped for want of room: the sample queue full changes
// nothing for it.
func TestActor_AliveIsNeverDroppedForWantOfRoom(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	for range sampleCapacity + 50 {
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, taken: r.stamp()})
	}
	r.postAlive(liveID, true)
	r.a.drain()
	if !r.a.machine.byID[liveID].hasAlive {
		t.Fatal("an alive was dropped beside a full sample queue")
	}
}

func TestAliveSlot_KeepsWhatTheMachineNeedsInOrder(t *testing.T) {
	at := func(n int, subscribed bool) aliveSeen {
		return aliveSeen{generatedAt: time.Unix(int64(n), 0), subscribed: subscribed}
	}
	cases := []struct {
		name   string
		alives []aliveSeen
		want   []int
	}{
		{"only subscribed: the latest", []aliveSeen{at(1, true), at(2, true), at(3, true)}, []int{3}},
		{"an unsubscribed one first", []aliveSeen{at(1, false)}, []int{1}},
		{"subscribed, then unsubscribed", []aliveSeen{at(1, true), at(2, true), at(3, false)}, []int{2, 3}},
		{"with alives after it", []aliveSeen{at(1, true), at(2, false), at(3, true), at(4, true)}, []int{1, 2, 4}},
		{"two unsubscribed", []aliveSeen{at(1, false), at(2, false)}, []int{1, 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var s aliveSlot
			for _, a := range tc.alives {
				s.add(a)
			}
			seen := s.inOrder()
			got := make([]int, 0, len(seen))
			for _, a := range seen {
				got = append(got, int(a.generatedAt.Unix()))
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("in order = %v, want %v", got, tc.want)
			}
		})
	}
}

// ---- stray snapshot_completes

// A flood of snapshot_completes of requests this feed never asked for queues no
// essential fact, is counted, and is told once at info, never at warn. Each is a sample
// of when the session took it, which a full sample queue drops.
func TestActor_FloodOfStraySnapshotCompletesQueuesNothingEssentialAndLogsNothingAtWarn(t *testing.T) {
	r := newActorRig(t)
	sink := &lockedBuffer{}
	r.a.logger = debugLogger(sink)
	for i := range 1000 {
		if _, err := r.a.onSnapshotComplete(sid(1), liveID, 1000+i, r.stamp()); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.a.counters.strayCompletions.Load(); got != 1000 {
		t.Fatalf("strays counted = %d, want 1000", got)
	}
	r.a.essentialMu.Lock()
	queued := len(r.a.essential)
	r.a.essentialMu.Unlock()
	if queued != 0 {
		t.Fatalf("%d essential facts queued for strays", queued)
	}
	if got := len(r.a.samples); got != 1000 {
		t.Fatalf("%d samples queued for strays, want their takes", got)
	}
	out := sink.String()
	if strings.Contains(out, "level=WARN") || strings.Contains(out, "level=ERROR") {
		t.Fatalf("strays logged above info:\n%s", out)
	}
	if got := strings.Count(out, "level=INFO"); got != 1 {
		t.Fatalf("info lines = %d, want 1 told once\n%s", got, out)
	}
}

// A snapshot_complete of a request the actor asked for is queued, once per
// delivery, and one of an id it has forgotten is a stray; the ids of the requests
// that ended are remembered up to the cap.
func TestActor_AskedForRequestsAreRememberedUpToTheCap(t *testing.T) {
	r := newActorRig(t)
	r.a.issuedKept = 3
	for id := 1; id <= 5; id++ {
		r.a.remember(id, liveID)
		r.a.requestEnded(id)
	}
	r.a.remember(6, liveID) // still in flight
	r.a.requestEnded(5)     // twice changes nothing
	for id, want := range map[int]bool{1: false, 2: false, 3: true, 4: true, 5: true, 6: true, 7: false} {
		if got := r.a.wasIssued(liveID, id); got != want {
			t.Errorf("wasIssued(%d) = %v, want %v", id, got, want)
		}
	}
	if _, err := r.a.onSnapshotComplete(sid(1), liveID, 4, r.stamp()); err != nil {
		t.Fatal(err)
	}
	r.a.essentialMu.Lock()
	queued := len(r.a.essential)
	r.a.essentialMu.Unlock()
	if queued != 1 {
		t.Fatalf("facts queued for a request asked for = %d, want 1", queued)
	}
}

// A recovery that is still in flight is not forgotten, however many requests are
// asked for and end after it: its snapshot_complete is queued, not dropped as a
// stray. Only the ids of the requests that ended are bounded.
func TestActor_RequestInFlightIsRememberedWhileLaterOnesEnd(t *testing.T) {
	r := newActorRig(t)
	const inFlight = 1_000_000
	r.a.remember(inFlight, liveID)
	for id := 1; id <= issuedKept+500; id++ {
		r.a.remember(id, liveID)
		r.a.eventEnded(eventOutcome{producerID: liveID, requestID: id, status: types.RecoveryStatusFailed})
	}
	if _, err := r.a.onSnapshotComplete(sid(1), liveID, inFlight, r.stamp()); err != nil {
		t.Fatal(err)
	}
	if got := r.a.counters.strayCompletions.Load(); got != 0 {
		t.Fatalf("the snapshot_complete of a request in flight was taken for a stray (%d strays)", got)
	}
	r.a.essentialMu.Lock()
	queued := len(r.a.essential)
	r.a.essentialMu.Unlock()
	if queued != 1 {
		t.Fatalf("facts queued for the request in flight = %d, want 1", queued)
	}
	// the ended ones are bounded: the oldest is forgotten, the in-flight one stays
	if r.a.wasIssued(liveID, 1) {
		t.Fatal("the id of the oldest request that ended is still remembered past the cap")
	}
	r.a.issuedMu.Lock()
	kept := len(r.a.issued)
	r.a.issuedMu.Unlock()
	if kept != issuedKept+1 {
		t.Fatalf("ids remembered = %d, want %d ended and the one in flight", kept, issuedKept+1)
	}
}

// Every way a request ends moves its id out of the ones in flight: a snapshot
// recovery that completes, fails or is given up, and an event recovery that is
// refused or ends.
func TestActor_EveryEndOfARequestLeavesNoIdInFlight(t *testing.T) {
	r := newActorRig(t)
	r.a.requestEnded(1) // never asked for: ignored
	r.a.remember(1, liveID)
	r.a.requestEnded(1)
	r.a.remember(2, liveID)
	r.a.eventEnded(eventOutcome{producerID: liveID, requestID: 2, status: types.RecoveryStatusTimedOut})
	r.a.issuedMu.Lock()
	defer r.a.issuedMu.Unlock()
	if len(r.a.inFlight) != 0 || len(r.a.endedOrder) != 2 {
		t.Fatalf("in flight %v, ended %v; want none in flight and two ended", r.a.inFlight, r.a.endedOrder)
	}
}

// ---- the facts carry their stamps and marks

// A session's fact is handled with the stamp it was posted with, not a reading
// of the clock taken when it is handled.
func TestActor_SessionFactIsHandledWithTheStampItWasPostedWith(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	taken := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: taken.Wall(), taken: taken})
	r.clock.advance(time.Hour)
	r.a.drain()
	l := r.a.machine.session(sid(1)).lane(liveID)
	if l.lastAt != taken.Mono() {
		t.Fatalf("the lane took the message at %v, want the stamp posted with it, %v", l.lastAt, taken.Mono())
	}
	if !l.checkpoint.Equal(taken.Wall()) {
		t.Fatalf("checkpoint %v, want %v", l.checkpoint, taken.Wall())
	}
}

// An alive of the alive channel is handled with the stamp it was received with.
func TestActor_AliveIsHandledWithTheStampItWasReceivedWith(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	received := r.stamp()
	r.a.onAlive(liveID, received.Wall(), received, true, 0)
	r.clock.advance(time.Hour)
	r.a.drain()
	if got := r.a.machine.byID[liveID].lastAliveAt; got != received.Mono() {
		t.Fatalf("alive taken at %v, want the stamp it was received with, %v", got, received.Mono())
	}
}

// A message stamped ahead of its producer's clock moves a checkpoint no further
// than the producer's now; so does an alive of the session.
func TestActor_CheckpointIsTakenFromTheMarkOfAMessageStampedAhead(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	now := r.stamp()
	ahead := now.Wall().Add(10 * time.Minute)
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: ahead, taken: now})
	r.a.postSample(factSessionAlive{gen: 1, session: sid(1), producer: liveID, generatedAt: ahead, taken: now, subscribed: true})
	r.a.drain()
	if got := r.a.machine.session(sid(1)).lane(liveID).checkpoint; !got.Equal(now.Wall()) {
		t.Fatalf("checkpoint %v, want the producer's now %v", got, now.Wall())
	}
}

// An alive from the producer's far future moves the safe point to the SDK's now.
func TestActor_AliveFromTheFutureMovesTheSafePointToTheSDKsNow(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	now := r.stamp()
	r.a.onAlive(liveID, now.Wall().Add(time.Hour), now, true, 0)
	r.a.drain()
	if got := r.a.machine.byID[liveID].safePoint; !got.Equal(now.Wall()) {
		t.Fatalf("safe point %v, want the SDK's now %v", got, now.Wall())
	}
}

// ---- a fact that fails

// A fact that fails, even with a panic, is counted and the actor goes on with the
// next, and the points it moved are published all the same.
func TestActor_FactThatFailsIsCountedAndTheActorGoesOn(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	var failedOnce atomic.Bool
	r.a.setBeforeHandle(func(f fact) {
		if _, ok := f.(factChannelLost); ok && failedOnce.CompareAndSwap(false, true) {
			panic("a fact that cannot be handled")
		}
	})
	r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
	r.a.postEssential(factChannelReopened{session: sid(1), gen: 2})
	r.a.drain()
	if got := r.a.counters.factsFailed.Load(); got != 1 {
		t.Fatalf("facts failed = %d, want 1", got)
	}
	if r.a.machine.session(sid(1)).lost {
		t.Fatal("the fact after the failed one was not handled")
	}
}

// The resume point is published as the facts move it: the client's start once the
// feed opens, then what the sessions finish as the first recovery's gap closes.
func TestActor_ResumePointIsPublishedAsTheFactsMoveIt(t *testing.T) {
	var seed time.Time
	r := newActorRigAs(t, func(pm *producer.Manager, clock *fakeClock) {
		seed = clock.Now().Wall().Add(-10 * time.Minute)
		if err := pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, seed); err != nil {
			t.Fatal(err)
		}
	})
	r.startWith(types.AllMessageInterest, 1)
	if got := r.timestampForRecovery(liveID); !got.Equal(seed) {
		t.Fatalf("resume point after the start = %v, want the client's start %v", got, seed)
	}
	r.postAlive(liveID, true)
	r.clock.advance(time.Minute)
	taken := r.stamp()
	r.postAlive(liveID, true)
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: taken.Wall(), taken: taken})
	r.drainAll()
	// the gap of the first recovery is still open: the point does not move past it
	if got := r.timestampForRecovery(liveID); !got.Equal(seed) {
		t.Fatalf("resume point moved to %v with the first recovery open, want %v", got, seed)
	}
}

func (r *actorRig) timestampForRecovery(producerID int) time.Time {
	r.t.Helper()
	p, err := r.pm.GetProducer(context.Background(), producerID)
	if err != nil {
		r.t.Fatal(err)
	}
	return p.TimestampForRecovery()
}

// ---- the loop

// The actor looks at the clock on its own, whatever else happens: a tick
// reaches the manager (the handles are collected) and the machine is told which
// sessions have a message in processing.
func TestActor_LoopTicksOnItsOwnAndTellsTheMachineWhichSessionsAreStuck(t *testing.T) {
	r := newActorRig(t)
	r.a.tickEvery = 5 * time.Millisecond
	r.startWith(types.AllMessageInterest, 1)
	r.ops.setProcessing(map[uuid.UUID]time.Duration{sid(1): 3 * time.Second})
	r.run()
	eventually(t, "three ticks", func() bool {
		r.ops.mu.Lock()
		defer r.ops.mu.Unlock()
		return r.ops.gcs >= 3
	})
	if !r.stop() {
		t.Fatal("the actor did not stop")
	}
	s := r.a.machine.session(sid(1))
	if !s.processing || s.processingSince != 3*time.Second {
		t.Fatalf("the machine was told processing=%v since %v, want true since 3s", s.processing, s.processingSince)
	}
}

// A tick that finds a producer silent for longer than the maximum inactivity takes
// the producer down through the manager.
func TestActor_TickTakesASilentProducerDownThroughTheProducerManager(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	r.clock.advance(time.Minute)
	r.a.handle(factTick{})
	if down, _ := r.pm.IsProducerDown(context.Background(), liveID); !down {
		t.Fatal("the producer manager does not flag a silent producer down")
	}
	var got []types.ProducerStatus
	for _, m := range r.ops.emitted() {
		if m.ProducerStatus != nil && m.ProducerStatus.Producer().ID() == liveID {
			got = append(got, m.ProducerStatus)
		}
	}
	if len(got) != 1 || !got[0].IsDown() || got[0].ProducerStatusReason() != types.AliveIntervalViolationProducerStatusReason {
		t.Fatalf("statuses = %v, want one: down for the alive interval", got)
	}
	if cur := r.a.currentStatus(liveID); cur == nil || !cur.IsDown() {
		t.Fatalf("current status = %v, want the one told", cur)
	}
}

// ---- the end

func TestActor_StopBoundedReturnsOnItsDeadlineForAWedgedActorAndJoinsALiveOne(t *testing.T) {
	wedged := newActorRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if wedged.a.stopBounded(ctx) {
		t.Fatal("stopBounded reported completion on a never-running actor")
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("stopBounded blocked %v despite the ctx bound", el)
	}

	live := newActorRig(t)
	live.run()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if !live.a.stopBounded(ctx2) {
		t.Fatal("stopBounded reported a timeout on a live actor")
	}
	if !live.a.stopBounded(ctx2) { // idempotent
		t.Fatal("a second stopBounded failed")
	}
}

// What is essential and queued when the close comes is handled before the actor
// ends: its delivery was acked on the strength of the admission.
func TestActor_EssentialFactsQueuedWhenTheCloseComesAreHandledBeforeTheActorEnds(t *testing.T) {
	for range 10 {
		r := newActorRig(t)
		h := r.record()
		r.startWith(types.AllMessageInterest, 1)
		r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
		r.a.postEssential(factChannelReopened{session: sid(1), gen: 2})
		go r.a.run()
		if !r.stop() {
			t.Fatal("the actor did not stop")
		}
		got := kinds(h.all())
		n := len(got)
		if n < 2 || got[n-2] != "factChannelLost" || got[n-1] != "factChannelReopened" {
			t.Fatalf("handled %v, want the queued facts handled before the end", got)
		}
	}
}

// Nothing posted after the close is taken: posting is refused, so a snapshot_complete
// stays unacked for the broker to redeliver, and a request is answered as closed.
func TestActor_FactsPostedAfterTheCloseAreRefused(t *testing.T) {
	r := newActorRig(t)
	r.run()
	r.stop()
	if r.a.postEssential(factChannelLost{session: sid(1), gen: 1}) {
		t.Fatal("an essential fact was taken after the close")
	}
	if _, err := r.a.onSnapshotComplete(sid(1), liveID, 1, r.stamp()); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("snapshot_complete after the close = %v, want ErrManagerClosed", err)
	}
	c := &recoverEventCommand{producerID: liveID, eventID: matchURN(1), reply: make(chan recoverEventReply, 1)}
	if err := r.a.postCommand(t.Context(), c); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("a request after the close = %v, want ErrManagerClosed", err)
	}
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID})
	if len(r.a.samples) != 0 {
		t.Fatal("a sample was queued after the close")
	}
}

// With no time left to handle what is queued, the resume points go back to each
// producer's last subscribed alive.
func TestActor_FactsLeftUnhandledWhenTheTimeToFinishRunsOutTakeThePointsBack(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	r.clock.advance(10 * time.Second)
	lastSubscribed := r.stamp().Wall()
	r.postAlive(liveID, true)
	taken := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: taken.Wall(), taken: taken})
	r.a.drain()
	before := r.timestampForRecovery(liveID)

	r.a.finishWait = 0
	r.a.postEssential(factChannelLost{session: sid(1), gen: 1}) // left unhandled: its time is up
	r.closeBeforeRunning()
	if got := r.a.counters.unhandledAtClose.Load(); got != 1 {
		t.Fatalf("unhandled-at-close = %d, want 1", got)
	}
	got := r.timestampForRecovery(liveID)
	if got.After(before) || !got.Equal(lastSubscribed) && !got.Before(lastSubscribed) {
		t.Fatalf("resume point after the close = %v, want back at or before the last subscribed alive %v (was %v)", got, lastSubscribed, before)
	}
}

// A fact queued when the close comes that opens a gap (an unsubscribed alive)
// takes the point back before the actor ends.
func TestActor_GapQueuedWhenTheCloseComesTakesThePointBack(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	r.clock.advance(10 * time.Second)
	subscribed := r.stamp().Wall()
	r.postAlive(liveID, true)
	r.a.drain()
	r.clock.advance(10 * time.Second)
	r.postAlive(liveID, false) // queued when the close comes
	go r.a.run()
	if !r.stop() {
		t.Fatal("the actor did not stop")
	}
	if got := r.timestampForRecovery(liveID); got.After(subscribed) {
		t.Fatalf("resume point %v, want back at the last subscribed alive %v", got, subscribed)
	}
}

// A session's close queued when the actor closes moves no point forward: the sessions close
// one by one at shutdown, and the point the client persists must not depend on
// the order. The session that is behind leaves, and the point stays where it was.
func TestActor_SessionsCloseQueuedWhenTheActorClosesMovesThePointNoFurther(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1, 2)
	r.postAlive(liveID, true)
	r.a.drain()
	first := r.a.machine.byID[liveID].active.requestID
	r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: first, taken: r.stamp()})
	r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: first})
	r.a.handle(factSnapshotComplete{session: sid(2), producer: liveID, requestID: first, taken: r.stamp()})
	r.a.handle(factMarkerSettled{session: sid(2), producer: liveID, requestID: first})
	if r.a.machine.byID[liveID].active != nil {
		t.Fatal("the first recovery did not complete")
	}
	r.clock.advance(10 * time.Second)
	r.postAlive(liveID, true)
	behind := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: behind.Wall(), taken: behind})
	r.clock.advance(10 * time.Second)
	r.postAlive(liveID, true)
	ahead := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: ahead.Wall(), taken: ahead})
	r.drainAll()
	if got := r.timestampForRecovery(liveID); !got.Equal(behind.Wall()) {
		t.Fatalf("resume point before the close = %v, want the session that is behind, %v", got, behind.Wall())
	}
	r.a.postEssential(factClosed{session: sid(1)})
	r.a.postEssential(factClosed{session: sid(2)})
	r.closeBeforeRunning()
	if got := r.timestampForRecovery(liveID); !got.Equal(behind.Wall()) {
		t.Fatalf("closing the sessions at the close moved the point to %v, want it where it was, %v", got, behind.Wall())
	}
}

// A request waiting in the queue when the actor closes is answered as closed, and
// an event recovery in flight fails as closed: its handle classifies under the
// closed-client sentinel.
func TestActor_CloseAnswersWaitingRequestsAndFailsEventRecoveriesInFlight(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	inFlight := &recoverEventCommand{producerID: liveID, eventID: matchURN(1), reply: make(chan recoverEventReply, 1)}
	if err := r.a.postCommand(t.Context(), inFlight); err != nil {
		t.Fatal(err)
	}
	r.a.drain()
	rep := <-inFlight.reply
	if rep.err != nil || rep.handle == nil {
		t.Fatalf("reply = %+v", rep)
	}

	waiting := &recoverEventCommand{producerID: liveID, eventID: matchURN(2), reply: make(chan recoverEventReply, 1)}
	if err := r.a.postCommand(t.Context(), waiting); err != nil {
		t.Fatal(err)
	}
	r.closeBeforeRunning()
	w := <-waiting.reply
	if !errors.Is(w.err, ErrManagerClosed) || w.handle != nil {
		t.Fatalf("a waiting request = %+v, want ErrManagerClosed", w)
	}
	select {
	case <-rep.handle.Done():
	default:
		t.Fatal("the event recovery in flight did not end with the actor")
	}
	if res := rep.handle.Result(); res.Status != types.RecoveryStatusFailed || !errors.Is(res.Err, ErrManagerClosed) {
		t.Fatalf("result = %v, %v, want failed as closed", res.Status, res.Err)
	}
}

// An event recovery deferred for a channel does not make the close wait.
func TestActor_DeferredEventRecoveryDoesNotMakeTheCloseWait(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.a.handle(factOpened{session: sid(2), interest: types.LiveOnlyMessageInterest, at: r.stamp()}) // queue not bound
	c := &recoverEventCommand{producerID: liveID, eventID: matchURN(1), reply: make(chan recoverEventReply, 1)}
	if err := r.a.postCommand(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	r.a.drain()
	rep := <-c.reply
	if rep.err != nil {
		t.Fatal(rep.err)
	}
	go r.a.run()
	start := time.Now()
	if !r.stop() {
		t.Fatal("the actor did not stop")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("closing took %v with a deferred event recovery", time.Since(start))
	}
	if res := rep.handle.Result(); res.Status != types.RecoveryStatusFailed || !errors.Is(res.Err, ErrManagerClosed) {
		t.Fatalf("deferred event recovery ended %v, %v, want failed as closed", res.Status, res.Err)
	}
	if got := r.hits.eventRecover.Load(); got != 0 {
		t.Fatalf("a deferred request went out: %d", got)
	}
}

// ---- the requests

// An event recovery request is rooted at the actor's lifetime, not at the caller's
// context: callers cancel their context the moment they hold the handle.
func TestManager_EventRecoveryRequestIsNotAbortedByTheCallersCancel(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseIt := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseIt()
	var requestCtxErr atomic.Pointer[error]

	r := newRigWith(t, func(w http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.Path, "/odds/events/") {
			close(entered)
			<-release
			e := req.Context().Err()
			requestCtxErr.Store(&e)
			_, _ = io.WriteString(w, okBody)
			return true
		}
		return false
	})
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)

	callerCtx, cancelCaller := context.WithCancel(context.Background())
	h, err := r.mgr.InitiateEventOddsRecoveryHandle(callerCtx, liveID, matchURN(1))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the request never reached the server")
	}
	cancelCaller()
	releaseIt()
	eventually(t, "the request to finish", func() bool { return requestCtxErr.Load() != nil })
	if err := *requestCtxErr.Load(); err != nil {
		t.Fatalf("the caller's cancel aborted the request: %v", err)
	}
	if h.IsTerminal() {
		t.Fatalf("the recovery ended on the caller's cancel: %v", h.Snapshot())
	}
}

// Closing the manager cancels a request in flight at once, and says nothing at
// warn or above: an ordinary close during a recovery is nothing to act on.
func TestManager_CloseAbortsARequestInFlightAndLogsNothingAboveInfo(t *testing.T) {
	entered := make(chan struct{}, 1)
	aborted := make(chan struct{}, 1)
	r := newRigWith(t, func(w http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.Path, "/recovery/initiate_request") {
			entered <- struct{}{}
			<-req.Context().Done()
			aborted <- struct{}{}
			return true
		}
		return false
	})
	sink := &lockedBuffer{}
	r.mgr.logger = debugLogger(sink)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the snapshot request never reached the server")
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
	for line := range strings.SplitSeq(sink.String(), "\n") {
		if strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR") {
			t.Fatalf("close logged above info: %s", line)
		}
	}
}

// A request that a new one for the same producer supersedes is cancelled, not
// retried beside it.
func TestManager_SnapshotRequestSupersededByTheNextIsCancelled(t *testing.T) {
	var calls atomic.Int32
	firstAborted := make(chan struct{}, 1)
	r := newRigWith(t, func(w http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.Path, "/recovery/initiate_request") {
			if calls.Add(1) == 1 {
				<-req.Context().Done()
				firstAborted <- struct{}{}
				return true
			}
		}
		return false
	})
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	eventually(t, "the first request to be in flight", func() bool { return calls.Load() == 1 })
	r.sync()
	r.mgr.OnFeedChannelLost(s1, 1)
	r.mgr.OnFeedChannelRestored(s1, 2)
	r.alive(liveID)
	select {
	case <-firstAborted:
	case <-time.After(3 * time.Second):
		t.Fatal("the superseded request was not cancelled")
	}
	eventually(t, "the second request", func() bool { return calls.Load() >= 2 })
}

// ---- what the client's settings become

func TestSettingsOf_DeadlineForASnapshotCompleteIsNeverAboveTheMaximumRecoveryTime(t *testing.T) {
	cfg := &minimalCfg{maxRecovery: time.Minute, snapshotDeadline: time.Hour}
	if got := settingsOf(cfg, 0).snapshotCompleteTimeout; got != time.Minute {
		t.Fatalf("snapshot-complete timeout = %v, want the maximum recovery time, 1m", got)
	}
	cfg = &minimalCfg{maxRecovery: time.Hour, snapshotDeadline: time.Minute}
	s := settingsOf(cfg, 90*time.Minute)
	if s.snapshotCompleteTimeout != time.Minute || s.maxRecoveryTime != time.Hour || s.initialSnapshot != 90*time.Minute || s.maxInactivity != 20*time.Second {
		t.Fatalf("settings = %+v", s)
	}
	node := 4
	cfg = &minimalCfg{nodeID: &node}
	if got := settingsOf(cfg, 0).nodeID; got == nil || *got != 4 {
		t.Fatalf("node id = %v, want 4", got)
	}
}

// WithInitialSnapshotTime narrows a first recovery with no recovery start to a
// window back from now; none asks for the full history.
func TestManager_InitialSnapshotTimeNarrowsTheFirstRecovery(t *testing.T) {
	r := newRig(t)
	r.mgr.initialSnapshotTime = 30 * time.Minute // inside the producers' window of an hour
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	before := r.clock.Now().Wall()
	r.alive(liveID)
	got := r.waitSnapshots(1)[0]
	want := before.Add(-30 * time.Minute).UnixMilli()
	if d := got.afterMillis - want; d < -2000 || d > 2000 {
		t.Fatalf("first recovery after %d, want about now less 30 minutes (%d)", got.afterMillis, want)
	}
}

// A request for an event recovery after the manager is closed does not hang, and
// one for a producer the catalog does not have costs the actor nothing.
func TestManager_EventRecoveryOfAnInvalidProducerCostsNoCommand(t *testing.T) {
	r := newRig(t)
	r.open()
	for id := 1000; id < 1020; id++ {
		if _, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), id, matchURN(1)); !errors.Is(err, producer.ErrProducerNotFound) {
			t.Fatalf("producer %d: err = %v, want producer.ErrProducerNotFound", id, err)
		}
	}
	if got := len(r.mgr.actor().commands); got != 0 {
		t.Fatalf("%d commands queued for producers the catalog does not have", got)
	}
	if got := r.mgr.actor().counters.factsHandledTotal.Load(); got > 3 {
		t.Fatalf("the actor handled %d facts for producers the catalog does not have", got)
	}
	if got := r.hits.eventRecover.Load(); got != 0 {
		t.Fatalf("%d requests sent for producers the catalog does not have", got)
	}
}

func TestManager_EventRecoveryCallRacingTheCloseDoesNotHang(t *testing.T) {
	for range 20 {
		r := newRig(t)
		r.open()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = r.mgr.InitiateEventOddsRecoveryHandle(context.Background(), liveID, matchURN(1))
		}()
		r.mgr.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("a request racing the close never returned")
		}
	}
}

// The flag that a session processes the producer late is told on its own while
// the producer's state is otherwise unchanged, and ProducerStatus reports it.
func TestManager_DelayedFlagIsToldAndClearsOnTheTicks(t *testing.T) {
	r := newRig(t)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	first := r.waitSnapshots(1)[0]
	r.snapshotComplete(s1, liveID, first.requestID)
	eventually(t, "the producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDown() })
	if s, _ := r.status(liveID); s.IsDelayed() {
		t.Fatal("a producer that just came up is delayed")
	}

	// the session takes a message 25 s after the producer generated it
	r.clock.advance(5 * time.Second)
	r.alive(liveID)
	now := r.clock.Now()
	r.mgr.OnMessageProcessed(s1, liveID, now.Wall().Add(-25*time.Second), now, 1, 0)
	r.sync()
	r.tick()
	eventually(t, "the delayed flag", func() bool { s, ok := r.status(liveID); return ok && s.IsDelayed() })
	if s, _ := r.status(liveID); !s.IsDown() || s.ProducerStatusReason() != types.ProcessingQueueDelayViolationProducerStatusReason {
		t.Fatalf("status while late = down %v reason %v", s.IsDown(), s.ProducerStatusReason())
	}

	r.clock.advance(time.Second)
	r.alive(liveID)
	now = r.clock.Now()
	r.mgr.OnMessageProcessed(s1, liveID, now.Wall(), now, 1, 0)
	r.sync()
	r.tick()
	eventually(t, "the flag clearing", func() bool { s, ok := r.status(liveID); return ok && !s.IsDelayed() })
	if s, _ := r.status(liveID); !s.IsDown() {
		t.Fatal("up before the recovery of what the lateness may have dropped")
	}
	// on time again, the session asks for what its queue may have dropped meanwhile
	second := r.waitSnapshots(2)[1]
	r.snapshotComplete(s1, liveID, second.requestID)
	eventually(t, "the producer up", func() bool { s, ok := r.status(liveID); return ok && !s.IsDelayed() && !s.IsDown() })
}

// newRigWith is newRig over a fixture that lets a test answer some requests itself:
// the handler returns true for the ones it served.
func newRigWith(t *testing.T, handle func(http.ResponseWriter, *http.Request) bool) *rig {
	t.Helper()
	r := newRig(t)
	r.hits.override.Store(&handle)
	return r
}

// ---- an alive is never handled before an essential fact posted before it

// blockRecoveryPosts makes the fixture hold every recovery request until its context ends.
func blockRecoveryPosts(r *actorRig) {
	h := func(w http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.Path, "/recovery/initiate_request") {
			<-req.Context().Done()
			return true
		}
		return false
	}
	r.hits.override.Store(&h)
}

// An unsubscribed alive received after the API accepted the request gives the recovery
// up (the producer took it and then said it is not subscribed: it lost it), whether
// the actor handles the facts as they are posted or has them wait in its queue while
// the clock moves on: an alive does not join a fact queued before the acceptance, and
// the acceptance counts from when the answer arrived, not from when it was handled.
func TestActor_UnsubscribedAliveAfterTheAcceptanceIsHandledAfterItWhateverTheActorIsDoing(t *testing.T) {
	run := func(stalled bool, lag time.Duration) (abandoned int, inFlight bool) {
		r := newActorRig(t)
		blockRecoveryPosts(r)
		r.startWith(types.AllMessageInterest, 1)
		r.postAlive(liveID, true)
		r.a.drain()
		id := r.a.machine.byID[liveID].active.requestID
		r.clock.advance(time.Second)
		r.postAlive(liveID, true)
		if !stalled {
			r.a.drain()
		}
		r.clock.advance(time.Second)
		r.a.postAnswer(id, nil) // the API accepted
		if !stalled {
			r.a.drain()
		}
		r.clock.advance(time.Second)
		r.postAlive(liveID, false) // received after the acceptance
		r.clock.advance(lag)       // the actor gets to its queue this much later
		r.a.drain()
		return r.a.machine.counters.abandoned, r.a.machine.byID[liveID].active != nil
	}
	ab, act := run(false, time.Millisecond)
	if ab != 1 {
		t.Fatalf("facts handled as they come: abandoned = %d, want the recovery given up", ab)
	}
	for _, lag := range []time.Duration{0, time.Millisecond, 3 * time.Second} {
		ab2, act2 := run(true, lag)
		if ab != ab2 || act != act2 {
			t.Fatalf("lag %v: the same facts give another outcome when they wait: abandoned %d/%d, in flight %v/%v", lag, ab, ab2, act, act2)
		}
	}
}

// Alives that arrive one after the other share a fact; an essential fact between
// them ends the sharing.
func TestActor_AlivesShareAFactOnlyWhileNothingEssentialIsPostedBetweenThem(t *testing.T) {
	r := newActorRig(t)
	count := func() int {
		r.a.essentialMu.Lock()
		defer r.a.essentialMu.Unlock()
		n := 0
		for _, f := range r.a.essential {
			if _, ok := f.(*factAlives); ok {
				n++
			}
		}
		return n
	}
	r.postAlive(liveID, true)
	r.postAlive(liveID, true)
	r.postAlive(liveID, false)
	if got := count(); got != 1 {
		t.Fatalf("alives in a row: %d facts, want 1", got)
	}
	r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
	r.postAlive(liveID, true)
	r.postAlive(liveID, true)
	if got := count(); got != 2 {
		t.Fatalf("alives after an essential fact: %d facts, want 2", got)
	}
	r.postAlive(preID, true)
	r.postAlive(liveID, true)
	if got := count(); got != 3 {
		t.Fatalf("an alive of another producer in between: %d facts, want 3: it does not end the sharing", got)
	}
	r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
	r.postAlive(preID, true)
	r.postAlive(liveID, true)
	if got := count(); got != 5 {
		t.Fatalf("alives after another essential fact: %d facts, want 5", got)
	}
}

// A stalled actor holds one fact per producer between two essential facts that are not
// alives, however many alives come and however many producers send them: alternating
// producers do not end each other's sharing. (Essential facts that are not alives are
// never dropped, so a lost channel after each alive does grow the queue; that is the
// feed's own pace.)
func TestActor_AlivesOfSeveralProducersCostOneFactEachWhileTheActorIsStalled(t *testing.T) {
	r := newActorRig(t)
	const n = 20_000
	for range n {
		r.postAlive(liveID, true)
		r.postAlive(preID, true)
		r.postAlive(mixedID, false)
	}
	r.a.essentialMu.Lock()
	got := len(r.a.essential)
	r.a.essentialMu.Unlock()
	if got != 3 {
		t.Fatalf("%d alives of three producers hold %d facts, want 3", 3*n, got)
	}
	// each producer's alives keep their order, and the first unsubscribed one of the
	// producer that sends unsubscribed alives is given to the machine
	var mixed []bool
	r.a.setBeforeHandle(func(f fact) {
		if al, ok := f.(*factAlives); ok && al.producer == mixedID {
			for _, a := range al.slot.inOrder() {
				mixed = append(mixed, a.subscribed)
			}
		}
	})
	r.drainAll()
	if len(mixed) == 0 || mixed[0] {
		t.Fatalf("the machine was given %v of the third producer, want its unsubscribed alive", mixed)
	}
}

// ---- a close with a request in flight

// closeWhileTheActorIsBusy closes the manager with the actor held inside a fact, after
// the requests in flight have been aborted by the close and their goroutines have
// finished: an answer they posted is in the actor's queue before the actor sees
// the close.
func closeWhileTheActorIsBusy(t *testing.T, r *rig, aborted <-chan struct{}) {
	t.Helper()
	a := r.mgr.actor()
	busy := make(chan struct{})
	release := make(chan struct{})
	a.setBeforeHandle(func(f fact) {
		if _, ok := f.(factBarrier); ok {
			close(busy)
			<-release
		}
	})
	a.postEssential(factBarrier{})
	<-busy
	closed := make(chan struct{})
	go func() {
		r.mgr.CloseCtx(t.Context())
		close(closed)
	}()
	select {
	case <-aborted:
	case <-time.After(5 * time.Second):
		t.Fatal("close did not cancel the request in flight")
	}
	a.detached.Wait() // the goroutines of the requests have posted what they were going to
	close(release)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("close did not return")
	}
}

func noLogAboveInfo(t *testing.T, sink *lockedBuffer) {
	t.Helper()
	for line := range strings.SplitSeq(sink.String(), "\n") {
		if strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR") {
			t.Fatalf("a clean close logged above info: %s", line)
		}
	}
}

// An event recovery whose request the close aborted ends as closed, not as a refusal
// by the API, however busy the actor is when the aborted request answers.
func TestManager_CloseWhileTheActorIsBusyEndsAnEventRecoveryAsClosed(t *testing.T) {
	entered := make(chan struct{}, 1)
	aborted := make(chan struct{})
	r := newRigWith(t, func(w http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.Path, "/odds/events/") {
			entered <- struct{}{}
			<-req.Context().Done()
			close(aborted)
			return true
		}
		return false
	})
	sink := &lockedBuffer{}
	r.mgr.logger = debugLogger(sink)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	h, err := r.mgr.InitiateEventOddsRecoveryHandle(t.Context(), liveID, matchURN(1))
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	closeWhileTheActorIsBusy(t, r, aborted)
	res := h.Result()
	if res.Status != types.RecoveryStatusFailed || !errors.Is(res.Err, ErrManagerClosed) {
		t.Fatalf("result = %v, %v, want failed as closed", res.Status, res.Err)
	}
	noLogAboveInfo(t, sink)
}

// A snapshot recovery whose request the close aborted is no failure: nothing above info
// is logged, no backoff is announced and the recovery info is not touched.
func TestManager_CloseWhileTheActorIsBusyLogsNothingAboveInfoForASnapshotRequest(t *testing.T) {
	entered := make(chan struct{}, 1)
	aborted := make(chan struct{})
	r := newRigWith(t, func(w http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.Path, "/recovery/initiate_request") {
			entered <- struct{}{}
			<-req.Context().Done()
			close(aborted)
			return true
		}
		return false
	})
	sink := &lockedBuffer{}
	r.mgr.logger = debugLogger(sink)
	r.open()
	s1 := uuid.New()
	r.openSession(s1, types.AllMessageInterest)
	r.alive(liveID)
	<-entered
	closeWhileTheActorIsBusy(t, r, aborted)
	noLogAboveInfo(t, sink)
	p, _ := r.pm.GetProducer(t.Context(), liveID)
	if info := p.RecoveryInfo(); info != nil {
		t.Fatalf("recovery info = request %d successful %v after a clean close, want none", (*info).RequestID(), (*info).Successful())
	}
}

// ---- the end, in detail

// A start the client set and the actor did not get to before it closed takes the point
// back to it, as handling it would have.
func TestActor_StartTheClientSetAndLeftUnhandledAtTheCloseTakesThePointBackToIt(t *testing.T) {
	run := func(finishWait time.Duration) (point, to time.Time) {
		r := newActorRig(t)
		blockRecoveryPosts(r)
		r.startWith(types.AllMessageInterest, 1)
		r.postAlive(liveID, true)
		r.a.drain()
		first := r.a.machine.byID[liveID].active.requestID
		r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: first, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: first})
		r.clock.advance(10 * time.Second)
		r.postAlive(liveID, true)
		taken := r.stamp()
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: taken.Wall(), taken: taken})
		r.drainAll()
		to = r.stamp().Wall().Add(-10 * time.Minute)
		r.a.finishWait = finishWait
		r.a.postEssential(factRewind{producer: liveID, to: to, at: r.stamp()})
		withoutFullAsked(r)
		r.closeBeforeRunning()
		return r.timestampForRecovery(liveID), to
	}
	handled, to := run(2 * time.Second)
	if !handled.Equal(to) {
		t.Fatalf("handled, the point = %v, want the start %v", handled, to)
	}
	unhandled, to := run(0)
	if !unhandled.Equal(to) {
		t.Fatalf("left unhandled, the point = %v, want the start %v as when it is handled", unhandled, to)
	}
}

// A completion moves session 1's checkpoint while a delivery it took is not reported yet,
// and its channel's loss is left unhandled at the close: handled, the loss would open the
// lane's gap at the checkpoint the lane had before the completion (lossStart), earlier than
// the published point and the last subscribed alive; left, it takes the point back there as
// well.
func TestActor_ChannelLossLeftUnhandledAtTheCloseTakesThePointBackToWhereItsGapWouldStart(t *testing.T) {
	run := func(finishWait time.Duration) (point, want time.Time) {
		r := newActorRig(t)
		blockRecoveryPosts(r)
		r.startWith(types.AllMessageInterest, 1, 2)
		r.postAlive(liveID, true)
		r.a.drain()
		first := r.a.machine.byID[liveID].active.requestID
		r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: first, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: first})
		r.a.handle(factSnapshotComplete{session: sid(2), producer: liveID, requestID: first, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(2), producer: liveID, requestID: first})
		r.clock.advance(5 * time.Second)
		taken := r.stamp()
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: taken.Wall(), taken: taken})
		r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: taken.Wall(), taken: taken})
		r.drainAll()
		want = taken.Wall()
		// a subscribed alive a second on, then session 2's queue is lost, and its recovery
		// goes out a second later
		r.clock.advance(time.Second)
		r.postAlive(liveID, true)
		r.a.drain()
		r.clock.advance(time.Second)
		r.a.handle(factChannelLost{session: sid(2), gen: 1})
		r.a.handle(factChannelReopened{session: sid(2), gen: 2})
		r.a.drain()
		second := r.a.machine.byID[liveID].active.requestID
		// session 1 takes a delivery it does not report yet, then the marker
		r.clock.advance(time.Second)
		r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: second, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: second})
		r.a.handle(factSnapshotComplete{session: sid(2), producer: liveID, requestID: second, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(2), producer: liveID, requestID: second})
		r.a.finishWait = finishWait
		r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
		withoutFullAsked(r) // the producer's per-fact rule, not the zero fallback of one that asked a full snapshot
		r.closeBeforeRunning()
		return r.timestampForRecovery(liveID), want
	}
	handled, want := run(2 * time.Second)
	if handled.After(want) {
		t.Fatalf("handled, the point = %v, want no later than %v", handled, want)
	}
	unhandled, want := run(0)
	if unhandled.After(want) {
		t.Fatalf("left unhandled, the point = %v, want no later than %v as when it is handled", unhandled, want)
	}
}

// The same with a reset of session 1's queue that replaced it, done as the close comes: left
// unhandled, it takes the point back to where the reset's loss would open the lane's gap, as
// handling it does. A reset that replaced nothing drops nothing, and takes nothing back.
func TestActor_ReplacedResetLeftUnhandledAtTheCloseTakesThePointBackToWhereItsGapWouldStart(t *testing.T) {
	run := func(finishWait time.Duration, replaced bool) (point, want time.Time) {
		r := newActorRig(t)
		blockRecoveryPosts(r)
		r.startWith(types.AllMessageInterest, 1, 2)
		r.postAlive(liveID, true)
		r.a.drain()
		first := r.a.machine.byID[liveID].active.requestID
		r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: first, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: first})
		r.a.handle(factSnapshotComplete{session: sid(2), producer: liveID, requestID: first, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(2), producer: liveID, requestID: first})
		r.clock.advance(5 * time.Second)
		taken := r.stamp()
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: taken.Wall(), taken: taken})
		r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: taken.Wall(), taken: taken})
		r.drainAll()
		want = taken.Wall()
		r.clock.advance(time.Second)
		r.postAlive(liveID, true)
		r.a.drain()
		r.clock.advance(time.Second)
		r.a.handle(factChannelLost{session: sid(2), gen: 1})
		r.a.handle(factChannelReopened{session: sid(2), gen: 2})
		r.a.drain()
		second := r.a.machine.byID[liveID].active.requestID
		r.clock.advance(time.Second)
		r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: second, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: second})
		r.a.handle(factSnapshotComplete{session: sid(2), producer: liveID, requestID: second, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(2), producer: liveID, requestID: second})
		// the net's reset of session 1 is with the transport (made as by the net)
		const number = 7
		r.a.machine.session(sid(1)).underway = number
		r.a.finishWait = finishWait
		r.a.postEssential(factResetDone{session: sid(1), number: number, replaced: replaced, ended: 1, gen: 2})
		withoutFullAsked(r)
		r.closeBeforeRunning()
		return r.timestampForRecovery(liveID), want
	}
	for _, c := range []struct {
		name       string
		finishWait time.Duration
	}{
		{"handled", 2 * time.Second},
		{"left unhandled", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			if point, want := run(c.finishWait, true); point.After(want) {
				t.Fatalf("the point = %v, want no later than %v", point, want)
			}
		})
	}
	t.Run("left unhandled, nothing replaced", func(t *testing.T) {
		if point, want := run(0, false); !point.After(want) {
			t.Fatalf("the point = %v, want past %v: a reset that replaced nothing takes nothing back", point, want)
		}
	})
}

// Session 1 takes its last message, a recovery of session 2's lost queue completes and moves
// session 1's checkpoint past that take, and the actor then handles nothing for longer than
// the maximum inactivity: the last alive it handled is stale, and a fresh one waits in its
// queue as the close comes. Handled, the fresh alive makes session 1's lane quiet, and the
// close keeps the checkpoint the lane had at its last take as where it was late from; left
// unhandled, it takes the point back there all the same.
func TestActor_FreshAliveQueuedAtTheCloseKeepsWhereALaneTurnedQuietWasLateFrom(t *testing.T) {
	run := func(finishWait time.Duration, closes bool) (point, want time.Time) {
		r := newActorRig(t)
		blockRecoveryPosts(r)
		r.startWith(types.AllMessageInterest, 1, 2)
		r.postAlive(liveID, true)
		r.a.drain()
		first := r.a.machine.byID[liveID].active.requestID
		r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: first, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: first})
		r.a.handle(factSnapshotComplete{session: sid(2), producer: liveID, requestID: first, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(2), producer: liveID, requestID: first})
		r.clock.advance(5 * time.Second)
		taken := r.stamp()
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: taken.Wall(), taken: taken})
		r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: taken.Wall(), taken: taken})
		r.drainAll()
		want = taken.Wall()
		r.clock.advance(time.Second)
		r.postAlive(liveID, true)
		r.a.drain()
		r.a.handle(factChannelLost{session: sid(2), gen: 1})
		r.a.handle(factChannelReopened{session: sid(2), gen: 2})
		r.a.drain()
		second := r.a.machine.byID[liveID].active.requestID
		r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: second, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: second})
		r.a.handle(factSnapshotComplete{session: sid(2), producer: liveID, requestID: second, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(2), producer: liveID, requestID: second})
		if cp := r.a.machine.session(sid(1)).lane(liveID).checkpoint; !cp.After(want) {
			t.Fatalf("the completion left session 1's checkpoint at %v, want past its last take %v", cp, want)
		}
		// nothing handled for 25 s; a fresh alive is queued as the close comes
		r.clock.advance(25 * time.Second)
		r.postAlive(liveID, true)
		if closes {
			r.a.postEssential(factClosed{session: sid(1)})
		}
		r.a.finishWait = finishWait
		withoutFullAsked(r) // the producer's per-fact rule, not the zero fallback of one that asked a full snapshot
		r.closeBeforeRunning()
		return r.timestampForRecovery(liveID), want
	}
	t.Run("handled", func(t *testing.T) {
		if point, want := run(2*time.Second, false); point.After(want) {
			t.Fatalf("the point = %v, want no later than the lane's last take %v", point, want)
		}
	})
	t.Run("handled, the session's closure queued after it", func(t *testing.T) {
		if point, want := run(2*time.Second, true); point.After(want) {
			t.Fatalf("the point = %v, want no later than the lane's last take %v", point, want)
		}
	})
	t.Run("left unhandled", func(t *testing.T) {
		if point, want := run(0, false); point.After(want) {
			t.Fatalf("the point = %v, want no later than the lane's last take %v", point, want)
		}
	})
}

// The close's own deadline bounds what the actor spends on the facts it holds: with it
// past, nothing is handled and the points are taken back.
func TestActor_CloseDeadlineBoundsWhatTheActorHandlesAsItCloses(t *testing.T) {
	r := newActorRig(t)
	h := r.record()
	r.startWith(types.AllMessageInterest, 1)
	n := len(h.all())
	r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	r.a.stopBounded(ctx) // sets the close, with its deadline already past
	go r.a.run()
	select {
	case <-r.a.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the actor did not stop")
	}
	if got := len(h.all()); got != n {
		t.Fatalf("the actor handled %d facts past the deadline of the close", got-n)
	}
	if got := r.a.counters.unhandledAtClose.Load(); got != 1 {
		t.Fatalf("unhandled-at-close = %d, want 1", got)
	}
}

// blockingTransport answers every request, but only once released, whatever its
// context says: a request that cannot be cancelled.
type blockingTransport struct {
	release chan struct{}
	entered chan struct{}
}

func (b *blockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"application/xml"}},
		Body:       io.NopCloser(strings.NewReader(okBody)),
		Request:    req,
	}, nil
}

// The close joins the goroutines of the requests, bounded by its deadline: it reports
// that it did not complete while one is still running, and that it did once it has ended.
func TestActor_StopBoundedJoinsTheRequestsInFlightWithinItsDeadline(t *testing.T) {
	r := newActorRig(t)
	bt := &blockingTransport{release: make(chan struct{}), entered: make(chan struct{}, 1)}
	released := false
	release := func() {
		if !released {
			released = true
			close(bt.release)
		}
	}
	defer release()
	cfg := &minimalCfg{apiURL: "api.test", token: "tok"}
	blocked := api.New(cfg)
	blocked.SetHTTPClient(&http.Client{Transport: bt, Timeout: time.Minute})
	r.a.api = blocked
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain() // the request goes out and waits in the transport
	select {
	case <-bt.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the transport")
	}
	go r.a.run()

	short, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if r.a.stopBounded(short) {
		t.Fatal("stopBounded reported completion with a request still running")
	}
	release()
	long, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if !r.a.stopBounded(long) {
		t.Fatal("stopBounded did not complete once the request had ended")
	}
}

// A fact handled while the actor closes asks for nothing: no request goes out once the
// actor is closing.
func TestActor_NoRequestGoesOutWhileTheActorIsClosing(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true) // the alive that would ask for the first recovery, left for the close
	r.closeBeforeRunning()
	r.a.detached.Wait()
	if got := r.hits.recover.Load(); got != 0 {
		t.Fatalf("%d recovery requests went out while the actor closed", got)
	}
	// nothing was even started: a request that was would have left its cancel behind
	if got := len(r.a.snapshotCancels); got != 0 {
		t.Fatalf("%d requests were started while the actor closed", got)
	}
}

// What a REST worker tells the machine: the API's error, or a refusal when it said no
// without one, or nothing when it accepted.
func TestAnswerOf_ASuccessIsAcceptedAndAFailureWithOrWithoutAnErrorIsNot(t *testing.T) {
	boom := errors.New("503")
	for _, tc := range []struct {
		success bool
		err     error
		want    error
	}{
		{true, nil, nil},
		{false, boom, boom},
		{true, boom, boom},
		{false, nil, errNotAccepted},
	} {
		if got := answerOf(tc.success, tc.err); !errors.Is(got, tc.want) && (got != nil || tc.want != nil) {
			t.Errorf("answerOf(%v, %v) = %v, want %v", tc.success, tc.err, got, tc.want)
		}
	}
}

// A request that the close cancelled, or one a newer request superseded, has no answer
// for the machine.
func TestActor_AnswerOfACancelledRequestIsNotPosted(t *testing.T) {
	r := newActorRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	r.a.answer(ctx, 1, true, nil)
	cancel()
	r.a.answer(ctx, 2, false, context.Canceled)
	r.a.essentialMu.Lock()
	defer r.a.essentialMu.Unlock()
	if len(r.a.essential) != 1 {
		t.Fatalf("%d answers queued, want the one of the request that was not cancelled", len(r.a.essential))
	}
	if f, ok := r.a.essential[0].(factAnswered); !ok || f.requestID != 1 || f.err != nil {
		t.Fatalf("queued %+v", r.a.essential[0])
	}
}

// ---- what wakes the actor

// A sample, a command and a turn that left work behind each wake the actor, without
// the clock's tick: the loop here ticks once an hour.
func TestActor_ASampleOrACommandWakesTheActorAndALeftOverQueueIsTakenWithoutATick(t *testing.T) {
	r := newActorRig(t)
	r.a.tickEvery = time.Hour
	h := r.record()
	r.run()
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, taken: r.stamp()})
	eventually(t, "a sample to be handled", func() bool { return len(h.all()) == 1 })
	c := &recoverEventCommand{producerID: liveID, eventID: matchURN(1), reply: make(chan recoverEventReply, 1)}
	if err := r.a.postCommand(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.reply:
	case <-time.After(5 * time.Second):
		t.Fatal("a command was not taken without a tick")
	}
	r.stop()

	// more samples than a turn takes, queued before the loop runs: the turn that
	// leaves some behind wakes the actor for the rest
	again := newActorRig(t)
	again.a.tickEvery = time.Hour
	ha := again.record()
	total := samplesPerTurn*2 + 500
	for range total {
		again.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, taken: again.stamp()})
	}
	again.run()
	eventually(t, "every sample to be handled", func() bool { return len(ha.all()) == total })
}

// A command is handled after the essential facts posted before it, even those that
// arrive after the actor looked.
func TestActor_CommandTakenAfterAnEssentialFactWasPostedIsHandledAfterIt(t *testing.T) {
	r := newActorRig(t)
	h := r.record()
	posted := false
	r.a.beforeCommand = func() {
		if !posted {
			posted = true
			r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
			c := &recoverEventCommand{producerID: liveID, eventID: matchURN(1), reply: make(chan recoverEventReply, 1)}
			_ = r.a.postCommand(t.Context(), c)
		}
	}
	c := &recoverEventCommand{producerID: liveID, eventID: matchURN(2), reply: make(chan recoverEventReply, 1)}
	if err := r.a.postCommand(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	r.drainAll()
	got := kinds(h.all())
	want := []string{"factChannelLost", "*recovery.recoverEventCommand", "*recovery.recoverEventCommand"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("handled %v, want %v", got, want)
	}
}

// Under a random mix of essential facts and alives of three producers, a stalled
// actor hands the machine every alive after each essential fact posted before it, and
// each producer's alives in the order posted.
func TestActor_AlivesKeepTheirOrderAgainstEssentialFactsAndPerProducer(t *testing.T) {
	r := newActorRig(t)
	base := r.stamp().Wall()
	rng := rand.New(rand.NewSource(7))
	const n = 5000
	producers := []int{liveID, preID, mixedID}
	postedAfter := map[uint64]uint64{} // alive seq -> seq of the last essential fact posted before it
	var lastEssential uint64
	for i := uint64(1); i <= n; i++ {
		if rng.Intn(4) == 0 {
			var sid uuid.UUID
			binary.BigEndian.PutUint64(sid[8:], i)
			r.a.postEssential(factChannelLost{session: sid, gen: 1})
			lastEssential = i
			continue
		}
		at := base.Add(time.Duration(i) * time.Millisecond)
		r.a.onAlive(producers[rng.Intn(3)], at, Stamp{wall: at, mono: time.Duration(i) * time.Millisecond}, rng.Intn(5) != 0, 0)
		postedAfter[i] = lastEssential
	}
	handledEssential := map[uint64]bool{}
	lastPerProducer := map[int]uint64{}
	r.a.setBeforeHandle(func(f fact) {
		switch f := f.(type) {
		case factChannelLost:
			handledEssential[binary.BigEndian.Uint64(f.session[8:])] = true
		case *factAlives:
			for _, a := range f.slot.inOrder() {
				seq := uint64(a.generatedAt.Sub(base) / time.Millisecond)
				if e := postedAfter[seq]; e != 0 && !handledEssential[e] {
					t.Errorf("alive %d handled before the essential fact %d posted before it", seq, e)
				}
				if seq <= lastPerProducer[f.producer] {
					t.Errorf("alive %d of producer %d handled after %d", seq, f.producer, lastPerProducer[f.producer])
				}
				lastPerProducer[f.producer] = seq
			}
		}
	})
	r.drainAll()
}

// ---- the client's start while the manager opens

// A start the client sets between the reading of the seeds and the start of the feed
// reaches the actor before the start and is the seed; the last of several is.
func TestActor_StartSetBeforeTheFeedStartsIsTheSeedAndTheLastOfThemWins(t *testing.T) {
	r := newActorRig(t)
	first := r.clock.Now().Wall().Add(-20 * time.Minute)
	last := r.clock.Now().Wall().Add(-10 * time.Minute)
	r.a.postEssential(factRewind{producer: liveID, to: first, at: r.stamp()})
	r.a.postEssential(factRewind{producer: liveID, to: last, at: r.stamp()})
	r.a.postEssential(factRewind{producer: liveID, to: time.Time{}}) // the zero time does nothing
	r.a.postEssential(factStart{})
	r.a.postEssential(factOpened{session: sid(1), interest: types.AllMessageInterest, at: r.stamp()})
	r.a.postEssential(factChannelReopened{session: sid(1), gen: 2})
	r.a.drain()
	r.postAlive(liveID, true)
	r.a.drain()
	eventually(t, "the first request", func() bool { return len(r.hits.snapshots()) >= 1 })
	if got := r.hits.snapshots()[0].afterMillis; got != last.UnixMilli() {
		t.Fatalf("the first recovery after %d, want the last start set, %d", got, last.UnixMilli())
	}
}

// A start set after the start of the feed is a fact the machine handles.
func TestActor_StartSetAfterTheFeedStartsIsHandledByTheMachine(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	to := r.clock.Now().Wall().Add(-10 * time.Minute)
	r.a.postEssential(factRewind{producer: liveID, to: to, at: r.stamp()})
	r.a.drain()
	r.postAlive(liveID, true)
	r.a.drain()
	eventually(t, "the first request", func() bool { return len(r.hits.snapshots()) >= 1 })
	if got := r.hits.snapshots()[0].afterMillis; got != to.UnixMilli() {
		t.Fatalf("the first recovery after %d, want %d", got, to.UnixMilli())
	}
}

// The relay holds what the client sets while the actor does not exist, in order, and
// posts it when the actor is attached; after that it posts at once.
func TestStartRelay_HoldsStartsUntilTheActorIsAttachedAndKeepsTheirOrder(t *testing.T) {
	r := newActorRig(t)
	h := r.record()
	relay := &startRelay{clock: r.clock}
	first := r.clock.Now().Wall().Add(-20 * time.Minute)
	second := r.clock.Now().Wall().Add(-10 * time.Minute)
	relay.tell(liveID, first)
	relay.tell(preID, second)
	r.a.drain()
	if len(h.all()) != 0 {
		t.Fatal("the relay posted before the actor was attached")
	}
	relay.attach(r.a)
	r.clock.advance(time.Second)
	told := r.stamp()
	relay.tell(liveID, second)
	r.a.drain()
	posted := h.all()
	got := make([]factRewind, 0, len(posted))
	for _, f := range posted {
		got = append(got, f.(factRewind))
	}
	if len(got) != 3 || got[0].to != first || got[1].producer != preID || got[2].to != second || got[2].producer != liveID {
		t.Fatalf("starts posted = %+v, want the two held in order and then the one told after", got)
	}
	if got[2].at != told {
		t.Fatalf("the start told after was read at %v, want the clock as it was told, %v", got[2].at, told)
	}
}

// The client's call racing Manager.Open: whatever it sets last before the feed starts is
// the seed, and nothing it sets is lost.
func TestManager_StartSetWhileOpenIsRunningIsNeverLost(t *testing.T) {
	const runs = 300
	lost := 0
	for i := range runs {
		r := newRig(t)
		if err := r.pm.Open(t.Context()); err != nil {
			t.Fatal(err)
		}
		set := r.clock.Now().Wall().Add(-10 * time.Minute)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range i % 400 {
				_ = time.Now()
			}
			_ = r.pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, set)
		}()
		r.open()
		<-done
		s1 := uuid.New()
		r.openSession(s1, types.AllMessageInterest)
		r.alive(liveID)
		if got := r.waitSnapshots(1)[0].afterMillis; got != set.UnixMilli() {
			lost++
		}
		r.mgr.Close()
		r.srv.Close()
	}
	if lost > 0 {
		t.Fatalf("the start the client set while Open ran was lost in %d of %d runs", lost, runs)
	}
}

// ---- what is left unhandled at the close, from the facts themselves

// The earliest start among several left unhandled counts, a zero one counts for nothing,
// and the mark of an alive left unhandled takes the point back to it.
func TestActor_EarliestOfTheStartsAndAlivesLeftUnhandledTakesThePointBack(t *testing.T) {
	run := func(left func(r *actorRig, base time.Time)) (point, base time.Time) {
		r := newActorRig(t)
		blockRecoveryPosts(r)
		r.startWith(types.AllMessageInterest, 1)
		r.postAlive(liveID, true)
		r.a.drain()
		first := r.a.machine.byID[liveID].active.requestID
		r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: first, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: first})
		r.clock.advance(10 * time.Second)
		r.postAlive(liveID, true)
		taken := r.stamp()
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: taken.Wall(), taken: taken})
		r.drainAll()
		base = r.stamp().Wall()
		r.a.finishWait = 0
		left(r, base)
		withoutFullAsked(r)
		r.closeBeforeRunning()
		return r.timestampForRecovery(liveID), base
	}
	// several starts: the earliest, not the first or the last
	point, base := run(func(r *actorRig, base time.Time) {
		r.a.postEssential(factRewind{producer: liveID, to: base.Add(-20 * time.Minute), at: r.stamp()})
		r.a.postEssential(factRewind{producer: liveID, to: base.Add(-30 * time.Minute), at: r.stamp()})
		r.a.postEssential(factRewind{producer: liveID, to: base.Add(-10 * time.Minute), at: r.stamp()})
	})
	if want := base.Add(-30 * time.Minute); !point.Equal(want) {
		t.Fatalf("several starts left: the point = %v, want the earliest, %v", point, want)
	}
	// a zero start counts for nothing
	point, base = run(func(r *actorRig, base time.Time) {
		r.a.postEssential(factRewind{producer: liveID, to: time.Time{}})
	})
	if point.IsZero() || point.Before(base.Add(-time.Minute)) {
		t.Fatalf("a zero start left took the point to %v", point)
	}
	// an alive left unhandled: the point goes back to its mark
	point, base = run(func(r *actorRig, base time.Time) {
		at := base.Add(-5 * time.Minute)
		r.a.onAlive(liveID, at, Stamp{wall: at, mono: r.stamp().mono}, true, 0)
	})
	if want := base.Add(-5 * time.Minute); !point.Equal(want) {
		t.Fatalf("an alive left: the point = %v, want its mark, %v", point, want)
	}
}

// A request whose context was cancelled has no outcome, a success included: nothing is
// posted for it.
func TestActor_AnswerOfACancelledRequestIsNotPostedWhateverItSays(t *testing.T) {
	r := newActorRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.a.answer(ctx, 1, true, nil)
	r.a.answer(ctx, 2, false, context.Canceled)
	r.a.answer(ctx, 3, false, nil)
	r.a.essentialMu.Lock()
	defer r.a.essentialMu.Unlock()
	if len(r.a.essential) != 0 {
		t.Fatalf("%d answers posted for cancelled requests", len(r.a.essential))
	}
}

// An alive wakes the actor without the clock's tick.
func TestActor_AnAliveWakesTheActorWithoutATick(t *testing.T) {
	r := newActorRig(t)
	r.a.tickEvery = time.Hour
	h := r.record()
	r.run()
	r.postAlive(liveID, true)
	eventually(t, "the alive to be handled", func() bool { return len(h.all()) == 1 })
}

// A full queue of requests is refused at once with its own text, which names no
// producer's cap, and still matches the module's too-many-pending refusal.
func TestActor_FullRequestQueueIsRefusedWithItsOwnTextAndMatchesTooManyPending(t *testing.T) {
	r := newActorRig(t)
	var err error
	queued := 0
	for {
		c := &recoverEventCommand{producerID: liveID, eventID: matchURN(queued), reply: make(chan recoverEventReply, 1)}
		if err = r.a.postCommand(context.Background(), c); err != nil {
			break
		}
		queued++
	}
	if queued != commandCapacity {
		t.Fatalf("refused after %d, want %d", queued, commandCapacity)
	}
	if !errors.Is(err, errCommandsFull) || !errors.Is(err, ErrTooManyPendingEventRecoveries) {
		t.Fatalf("err = %v, want errCommandsFull and, inside the module, too many pending", err)
	}
	if strings.Contains(err.Error(), "for producer") || !strings.Contains(err.Error(), "request queue") {
		t.Fatalf("text = %q, want its own: it must not name a producer's cap", err.Error())
	}
}

// An unsubscribed alive received before the API's answer arrived is no sign the producer
// lost the request, even when the actor handles it after the answer: the acceptance
// counts from the answer's arrival.
func TestActor_UnsubscribedAliveReceivedBeforeTheAnswerArrivedDoesNotGiveTheRecoveryUp(t *testing.T) {
	r := newActorRig(t)
	blockRecoveryPosts(r)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	id := r.a.machine.byID[liveID].active.requestID
	receivedBefore := r.stamp()
	r.clock.advance(time.Second)
	r.a.postAnswer(id, nil) // arrives a second later, and is posted first
	r.a.onAlive(liveID, receivedBefore.Wall(), receivedBefore, false, 0)
	r.a.drain()
	if got := r.a.machine.counters.abandoned; got != 0 {
		t.Fatalf("the recovery was given up by an alive received before the answer arrived (%d)", got)
	}
	if r.a.machine.byID[liveID].active == nil {
		t.Fatal("the recovery is no longer in flight")
	}
}

// A close signalled while the actor drains stops the drain: the session closures
// still queued are the close's to handle, once the machine knows the feed is
// closing, so the one that is behind does not leave first and carry the resume
// point forward.
func TestActor_CloseSignalledDuringTheDrainLeavesTheQueuedClosuresToTheClose(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1, 2)
	r.postAlive(liveID, true)
	r.a.drain()
	first := r.a.machine.byID[liveID].active.requestID
	r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: first, taken: r.stamp()})
	r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: first})
	r.a.handle(factSnapshotComplete{session: sid(2), producer: liveID, requestID: first, taken: r.stamp()})
	r.a.handle(factMarkerSettled{session: sid(2), producer: liveID, requestID: first})
	r.clock.advance(10 * time.Second)
	r.postAlive(liveID, true)
	behind := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: behind.Wall(), taken: behind})
	r.clock.advance(10 * time.Second)
	r.postAlive(liveID, true)
	ahead := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: ahead.Wall(), taken: ahead})
	r.drainAll()
	if got := r.timestampForRecovery(liveID); !got.Equal(behind.Wall()) {
		t.Fatalf("resume point before the close = %v, want the session that is behind, %v", got, behind.Wall())
	}

	r.a.postEssential(factClosed{session: sid(1)})
	r.a.postEssential(factClosed{session: sid(2)})
	// the close is signalled while the drain is under way, before it takes the first closure
	r.a.beforeEssential = r.a.signalStop
	r.a.drain()
	if r.a.machine.session(sid(1)) == nil {
		t.Fatal("the drain handled a session's closure after the close was signalled")
	}
	if got := r.timestampForRecovery(liveID); !got.Equal(behind.Wall()) {
		t.Fatalf("the drain moved the point to %v after the close was signalled, want it where it was, %v", got, behind.Wall())
	}

	go r.a.run()
	if !r.stop() {
		t.Fatal("the actor did not stop")
	}
	if got := r.timestampForRecovery(liveID); !got.Equal(behind.Wall()) {
		t.Fatalf("closing moved the point to %v, want it where it was, %v", got, behind.Wall())
	}
}

// A close signalled after the drain has looked at it and before it takes the
// next fact is still the close's: the closure queued is not handled as an
// ordinary one, which would take the slowest session out and carry the resume
// point forward.
func TestActor_CloseSignalledBetweenTheLookAndTheTakeLeavesTheClosureToTheClose(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1, 2)
	r.postAlive(liveID, true)
	r.a.drain()
	first := r.a.machine.byID[liveID].active.requestID
	r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: first, taken: r.stamp()})
	r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: first})
	r.a.handle(factSnapshotComplete{session: sid(2), producer: liveID, requestID: first, taken: r.stamp()})
	r.a.handle(factMarkerSettled{session: sid(2), producer: liveID, requestID: first})
	r.clock.advance(10 * time.Second)
	r.postAlive(liveID, true)
	behind := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: behind.Wall(), taken: behind})
	r.clock.advance(10 * time.Second)
	r.postAlive(liveID, true)
	ahead := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: ahead.Wall(), taken: ahead})
	r.drainAll()
	if got := r.timestampForRecovery(liveID); !got.Equal(behind.Wall()) {
		t.Fatalf("resume point before the close = %v, want the session that is behind, %v", got, behind.Wall())
	}

	r.a.postEssential(factClosed{session: sid(1)})
	// the close is signalled after the drain decided to go on, right before the take
	r.a.afterEssentialCheck = r.a.signalStop
	r.a.drain()
	if r.a.machine.session(sid(1)) == nil {
		t.Fatal("the drain handled a session's closure after the close was signalled")
	}
	if got := r.timestampForRecovery(liveID); !got.Equal(behind.Wall()) {
		t.Fatalf("the drain moved the point to %v after the close was signalled, want it where it was, %v", got, behind.Wall())
	}

	go r.a.run()
	if !r.stop() {
		t.Fatal("the actor did not stop")
	}
	if got := r.timestampForRecovery(liveID); !got.Equal(behind.Wall()) {
		t.Fatalf("closing moved the point to %v, want it where it was, %v", got, behind.Wall())
	}
}

// A report that a session dropped what a recovery sent is queued for a request the actor asked
// for and still remembers, in flight or ended: the session may have dropped a delivery before
// another fact ended the request, and the report still counts once the machine handles it. One
// never asked for, or forgotten, is dropped at admission, and a session's report of a request is
// queued once, so a feed that keeps naming a request cannot grow the queue.
func TestActor_DiscardReportIsQueuedForARequestTheActorRemembers(t *testing.T) {
	r := newActorRig(t)
	r.a.issuedKept = 1
	queued := func() int {
		r.a.essentialMu.Lock()
		defer r.a.essentialMu.Unlock()
		return len(r.a.essential)
	}
	r.a.remember(1, liveID)
	r.a.requestEnded(1)
	for range 10_000 {
		if err := r.a.onDiscarded(sid(1), liveID, 1); err != nil { // ended, still remembered
			t.Fatal(err)
		}
		if err := r.a.onDiscarded(sid(1), liveID, 2); err != nil { // never asked for
			t.Fatal(err)
		}
		if err := r.a.onDiscarded(sid(1), preID, 1); err != nil { // another producer's
			t.Fatal(err)
		}
	}
	if got := queued(); got != 1 {
		t.Fatalf("facts queued for a request that ended and is remembered = %d, want 1", got)
	}
	r.a.remember(3, liveID)
	r.a.requestEnded(3) // the actor forgets request 1
	if err := r.a.onDiscarded(sid(2), liveID, 1); err != nil {
		t.Fatal(err)
	}
	if got := queued(); got != 1 {
		t.Fatalf("a report of a forgotten request was queued (%d facts)", got)
	}
	r.a.issuedMu.Lock()
	_, kept := r.a.discardQueued[1]
	r.a.issuedMu.Unlock()
	if kept {
		t.Fatal("the reports of a forgotten request are still remembered")
	}
}

// One report per session and request is queued, whatever the session sends: a session that
// cycles one request in flight through nine unknown ids, which pushes it out of its own memory
// of what it reported, queues one report, not one per cycle, and none more once the request has
// ended. A report whose producer is not the request's is not queued. A request asked for again
// under the same id, once the actor forgot it, is a new one: its reports are queued again.
func TestActor_DiscardReportIsQueuedOnceForASessionAndRequestInFlight(t *testing.T) {
	r := newActorRig(t)
	queued := func() int {
		r.a.essentialMu.Lock()
		defer r.a.essentialMu.Unlock()
		return len(r.a.essential)
	}
	r.a.remember(1, liveID)
	for i := range 10_000 {
		id := 1
		if i%10 != 0 {
			id = 1000 + i%10 // nine unknown ids
		}
		if err := r.a.onDiscarded(sid(1), liveID, id); err != nil {
			t.Fatal(err)
		}
	}
	if got := queued(); got != 1 {
		t.Fatalf("reports queued for one session and one request in flight = %d, want 1", got)
	}
	if err := r.a.onDiscarded(sid(2), liveID, 1); err != nil {
		t.Fatal(err)
	}
	if got := queued(); got != 2 {
		t.Fatalf("reports queued with a second session = %d, want 2", got)
	}
	r.a.remember(2, liveID)
	if err := r.a.onDiscarded(sid(1), preID, 2); err != nil { // another producer's
		t.Fatal(err)
	}
	if got := queued(); got != 2 {
		t.Fatalf("a report of another producer's request was queued (%d)", got)
	}
	r.a.requestEnded(1)
	if err := r.a.onDiscarded(sid(1), liveID, 1); err != nil {
		t.Fatal(err)
	}
	if got := queued(); got != 2 {
		t.Fatalf("a second report of a session for a request that ended was queued (%d)", got)
	}
	r.a.remember(1, liveID) // the id asked for again
	if err := r.a.onDiscarded(sid(1), liveID, 1); err != nil {
		t.Fatal(err)
	}
	if got := queued(); got != 3 {
		t.Fatalf("reports queued for the request asked for again under the same id = %d, want 3", got)
	}
}

// ---- a tick after the facts already queued

// pastTheDeadlineWithoutATick moves the feed's clock past the snapshot-complete timeout with
// alives of both producers on the alive channel and in session 2's queue, but no tick: the
// deadline is due at the next one.
func pastTheDeadlineWithoutATick(f *feed) {
	for range 32 {
		f.clock.advance(10 * time.Second)
		for _, p := range []int{pre, live} {
			f.alive(p)
			f.sessionAlive(2, p)
		}
	}
}

// tickWithQueued runs the actor's loop on the feed's machine with only the ticker to wake it,
// the report that session 2 dropped requestID already queued, until a tick has been handled.
// It returns the kinds of the facts handled, in order.
func tickWithQueued(t *testing.T, f *feed, requestID int) []string {
	t.Helper()
	r := newActorRig(t)
	r.a.machine = f.m
	r.a.remember(requestID, live)
	if err := r.a.onDiscarded(sid(2), live, requestID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.a.wake: // the nudge of the report: only the ticker wakes the loop now
	default:
	}
	r.a.tickEvery = 5 * time.Millisecond
	h := r.record()
	r.run()
	eventually(t, "a tick", func() bool { return slices.Contains(kinds(h.all()), "factTick") })
	if !r.stop() {
		t.Fatal("the actor did not stop")
	}
	return kinds(h.all())
}

// A report of dropped messages that is already queued when the deadline of its recovery is
// due at a tick is handled before the tick: the recovery ends for the drop, so the producer is
// not told up, no failure is counted and no failed recovery is published, and it is asked for
// again from where it started.
func TestActor_TickHandlesTheDropReportAlreadyQueuedBeforeTheRecoveryDeadline(t *testing.T) {
	f, rq := olderGapClosedNewerSessionAwaited(t)
	f.complete(f.lastSnapshot(pre), 2)
	f.accept(rq)
	pastTheDeadlineWithoutATick(f)
	told, infos, failed := len(f.statusesOf(live)), len(f.out.infos), f.m.counters.failed
	handled := tickWithQueued(t, f, rq.requestID)
	if handled[0] != "factDiscarded" {
		t.Fatalf("handled %v: the tick came before the report queued ahead of it", handled)
	}
	for _, c := range f.statusesOf(live)[told:] {
		if !c.down {
			t.Fatalf("the live producer was told up (%s)", c.cause)
		}
	}
	expect(t, f.m.counters.failed, failed, "recoveries counted as failed")
	for _, i := range f.out.infos[infos:] {
		if i.producerID == live && !i.info.Successful() {
			t.Fatalf("a failed recovery of the live producer was published (request %d)", i.info.RequestID())
		}
	}
	again := f.lastSnapshot(live)
	expect(t, again.requestID != rq.requestID, true, "the recovery asked for again")
	expectTime(t, again.after, rq.after, "where it starts")
}

// The same for an event recovery whose only session left awaited dropped it: it ends as failed
// for the drop, not as timed out.
func TestActor_TickHandlesTheDropReportAlreadyQueuedBeforeTheEventRecoveryDeadline(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.close(1)
	pastTheDeadlineWithoutATick(f)
	handled := tickWithQueued(t, f, id)
	if handled[0] != "factDiscarded" {
		t.Fatalf("handled %v: the tick came before the report queued ahead of it", handled)
	}
	ends := f.endsOf(id)
	if len(ends) == 0 {
		t.Fatal("the event recovery did not end")
	}
	expect(t, ends[0].status, types.RecoveryStatusFailed, "how it ended")
	expect(t, errors.Is(ends[0].err, errDiscarded), true, "it ended for the drop")
}

// The tick waits for the essential facts queued when it fired, and for no more: one posted
// while those are handled is handled after the tick, so a stream of facts cannot hold it back.
func TestActor_TickWaitsOnlyForTheFactsQueuedWhenItFired(t *testing.T) {
	r := newActorRig(t)
	r.a.postEssential(factChannelReopened{session: sid(1)})
	posted := false
	var order []string
	r.a.setBeforeHandle(func(f fact) {
		order = append(order, kinds([]fact{f})[0])
		if !posted {
			posted = true
			r.a.postEssential(factChannelLost{session: sid(1)})
		}
	})
	r.a.tickTurn()
	expect(t, strings.Join(order, " "), "factChannelReopened factTick", "the facts handled in the tick's turn")
	expect(t, r.a.essentialQueued(), 1, "facts left queued for the drain after the tick")
}

// A close signalled while a tick's turn handles the facts queued before it stops that drain,
// and the tick is not handled: the facts left are the close's, and no deadline is judged
// without them (an event recovery timed out whose report of dropped messages was left, say).
func TestActor_TickIsNotHandledWhenTheCloseInterruptsItsDrain(t *testing.T) {
	r := newActorRig(t)
	r.a.postEssential(factChannelReopened{session: sid(1)})
	r.a.postEssential(factDiscarded{session: sid(1), producer: liveID, requestID: 1})
	takes := 0
	r.a.beforeEssential = func() {
		takes++
		if takes == 2 {
			r.a.signalStop() // after the first fact, before the report
		}
	}
	h := r.record()
	r.a.tickTurn()
	expect(t, strings.Join(kinds(h.all()), " "), "factChannelReopened", "the facts handled in the tick's turn")
	expect(t, r.a.essentialQueued(), 1, "facts left for the close")
}

// The samples already queued are handled before the tick looks at the clock, so a late
// one that waits is seen by the delay check of that tick.
func TestActor_TickHandlesTheSamplesAlreadyQueuedFirst(t *testing.T) {
	r := newActorRig(t)
	h := r.record()
	for range 3 {
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, taken: r.stamp()})
	}
	r.a.tickTurn()
	got := kinds(h.all())
	want := []string{"factProcessed", "factProcessed", "factProcessed", "factTick"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("handled %v, want %v", got, want)
	}
}

// A sample never goes before an essential fact. The one queued when the tick fired is the
// tick's to handle first, then the samples; one posted while the tick's turn runs waits for
// the drain after the tick, and so do the samples behind it: the tick handles none of them,
// and the turn that follows takes the essential fact, then the samples.
func TestActor_TickHandlesNoSampleBeforeAnEssentialFactThatWaits(t *testing.T) {
	r := newActorRig(t)
	h := r.record()
	r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, taken: r.stamp()})
	r.a.tickTurn()
	if got, want := kinds(h.all()), []string{"factChannelLost", "factProcessed", "factTick"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("handled %v at the tick with the essential fact queued before it, want %v", got, want)
	}

	r = newActorRig(t)
	var order []string
	posted := false
	r.a.setBeforeHandle(func(f fact) {
		order = append(order, kinds([]fact{f})[0])
		if !posted {
			posted = true
			r.a.postEssential(factChannelReopened{session: sid(1), gen: 2})
		}
	})
	r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
	r.a.postSample(factProcessed{gen: 2, session: sid(1), producer: liveID, taken: r.stamp()})
	r.a.tickTurn()
	if got, want := order, []string{"factChannelLost", "factTick"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("handled %v at the tick with an essential fact posted during its turn, want %v", got, want)
	}
	r.drainAll()
	want := []string{"factChannelLost", "factTick", "factChannelReopened", "factProcessed"}
	if fmt.Sprint(order) != fmt.Sprint(want) {
		t.Fatalf("handled %v, want %v", order, want)
	}
}

// A flood of samples does not hold the tick back: it takes a turn of them, no more, and
// the rest wait for the turns after it.
func TestActor_TickIsNotStarvedByAFloodOfSamples(t *testing.T) {
	r := newActorRig(t)
	h := r.record()
	for range samplesPerTurn * 3 {
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, taken: r.stamp()})
	}
	r.a.tickTurn()
	got := kinds(h.all())
	if len(got) != samplesPerTurn+1 || got[len(got)-1] != "factTick" {
		t.Fatalf("handled %d facts, the last %q, want %d samples and then the tick", len(got), got[len(got)-1], samplesPerTurn)
	}
	if left := len(r.a.samples); left != samplesPerTurn*2 {
		t.Fatalf("%d samples left, want %d", left, samplesPerTurn*2)
	}
}

// ---- a refusal handled before a sample taken earlier

// The API's refusal of a request is an essential fact, and overtakes the samples already
// queued: it says nothing of the session's queue either way. What decides is the order the
// session took its deliveries in, which the samples keep. A late delivery taken while a
// request was awaited and before any replayed message waited behind nothing replayed: the
// lane recovers what its queue may have dropped once it is on time. One taken after the
// session spent ten seconds on replayed messages is excused for those ten seconds, and
// with them its wait is within the limit: nothing is asked.
func TestActor_RefusalThatOvertakesQueuedSamplesChangesNothingOfTheirOrder(t *testing.T) {
	for _, replayFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("replayed message taken first %v", replayFirst), func(t *testing.T) {
			r := newActorRig(t)
			blockRecoveryPosts(r)
			r.startWith(types.AllMessageInterest, 1)
			m := r.a.machine
			producers := []int{liveID, preID, 3}
			second := func(sessionAlives bool) {
				r.clock.advance(time.Second)
				now := r.stamp()
				for _, p := range producers {
					r.postAlive(p, true)
					if sessionAlives {
						r.a.postSample(factSessionAlive{gen: 1, session: sid(1), producer: p, generatedAt: now.Wall(), taken: now, subscribed: true})
					}
				}
				r.drainAll()
				r.a.tickTurn()
			}
			for _, p := range producers {
				r.postAlive(p, true)
			}
			r.drainAll()
			for _, tr := range m.tracks {
				if a := tr.active; a != nil {
					r.a.postAnswer(a.requestID, nil)
					r.a.postEssential(factSnapshotComplete{session: sid(1), producer: tr.id, requestID: a.requestID, taken: r.stamp()})
					r.a.postEssential(factMarkerSettled{session: sid(1), producer: tr.id, requestID: a.requestID})
				}
			}
			r.drainAll()
			for range 30 {
				second(true)
			}
			if m.byID[preID].down {
				t.Fatal("the prematch producer is not up")
			}
			r.postAlive(liveID, false) // a recovery of the live producer goes out
			r.drainAll()
			id := m.byID[liveID].active.requestID
			for range 19 {
				second(false) // the session takes nothing
			}
			replayed := func(taken Stamp) {
				r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: taken.Wall().Add(-time.Hour), taken: taken, requestID: id})
			}
			for range 10 {
				if replayFirst {
					replayed(r.stamp()) // the session takes the replay, a message a second
				}
				second(false)
			}
			now := r.stamp()
			r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: preID, generatedAt: now.Wall().Add(-25 * time.Second), taken: now})
			if !replayFirst {
				r.clock.advance(10 * time.Millisecond)
				replayed(r.stamp())
			}
			r.clock.advance(10 * time.Millisecond)
			r.a.postAnswer(id, errors.New("503")) // the refusal of a request whose snapshot did go out
			r.drainAll()
			for range 3 {
				second(true) // on time
			}
			asked := m.byID[preID].active != nil
			expect(t, asked, !replayFirst, "a recovery of the prematch producer")
		})
	}
}

// ---- the order of a session's samples

// The samples of one session reach the machine in the order the session posted them, also
// while other sessions post into the same queue at once and the queue overflows: a full
// queue drops samples, and those it keeps keep their order. The session posts its messages
// in the order it took them (one pump reports them one at a time) and its alives as it
// takes them, so the machine meets each in take order, less the ones dropped.
func TestActor_SamplesOfOneSessionAreHandledInTheOrderItPostedThemUnderLoad(t *testing.T) {
	r := newActorRig(t)
	var mu sync.Mutex
	var seen []time.Duration
	r.a.setBeforeHandle(func(f fact) {
		if p, ok := f.(factProcessed); ok && p.session == sid(1) {
			mu.Lock()
			seen = append(seen, p.taken.Mono())
			mu.Unlock()
		}
	})
	r.run()
	const each = 3 * sampleCapacity
	var wg sync.WaitGroup
	for n := 2; n <= 4; n++ {
		wg.Go(func() {
			for i := range each {
				r.a.postSample(factSessionAlive{gen: 1, session: sid(n), producer: liveID, taken: NewStamp(time.Time{}, time.Duration(i))})
			}
		})
	}
	wg.Go(func() {
		for i := range each {
			r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, taken: NewStamp(time.Time{}, time.Duration(i+1))})
		}
	})
	wg.Wait()
	deadline := time.Now().Add(10 * time.Second)
	for len(r.a.samples) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	r.stop()
	if r.a.counters.samplesDropped.Load() == 0 {
		t.Fatal("the queue never overflowed: the load this test needs did not occur")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 {
		t.Fatal("no sample of the session was handled")
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] <= seen[i-1] {
			t.Fatalf("sample taken at %v handled after one taken at %v", seen[i], seen[i-1])
		}
	}
}

// ---- the samples queued as the actor closes

// A late sample still queued as the actor closes takes the resume point back before what
// its session's queue may have dropped, also when a completion handled at the close, of a
// recovery that started later and that the session took after the sample, moved its
// checkpoint past that.
func TestActor_LateSampleQueuedAtTheCloseTakesTheResumePointBack(t *testing.T) {
	lateSampleAtTheClose(t, false, false, false)
}

// So does one the actor took off its queue just as the close was signalled: it is the
// close's, as the samples still queued are.
func TestActor_LateSampleTakenAsTheCloseIsSignalledTakesTheResumePointBack(t *testing.T) {
	lateSampleAtTheClose(t, true, false, false)
}

// One queued while the session's closure waits among the essential facts the close handles is
// read before the closure removes the session's lane (readClosingSamples): the running loop, which
// handles the closure first, drops it, but a restart from a point past what the broker dropped
// of the session's backlog would skip it (TestActorClose_QueuedClosureRemovingTheOnlyGapLeavesTheSurvivingSessionsSamplesTheZero
// has the samples of the sessions that stay judged against the state the closure leaves).
func TestActor_LateSampleQueuedBehindItsSessionsClosureAtTheCloseTakesTheResumePointBack(t *testing.T) {
	lateSampleAtTheClose(t, false, true, false)
}

// So does one of a producer whose clock offset has lapsed by the close, with a fresh alive of
// the producer queued behind it: the samples are read first, and the alive makes the offset
// fresh only once handled, so the late start must not be lost for the stale offset the sample
// meets.
func TestActor_LateSampleQueuedAheadOfAFreshAliveAtTheCloseTakesTheResumePointBack(t *testing.T) {
	lateSampleAtTheClose(t, false, false, true)
}

// The same when the session's closure is queued ahead of the fresh alive: the sample is read
// before the closure takes the lane.
func TestActor_LateSampleWhoseSessionClosesAheadOfTheFreshAliveTakesTheResumePointBack(t *testing.T) {
	lateSampleAtTheClose(t, false, true, true)
}

// The closure behind the fresh alive: the sample is read before the facts, the closure's among them.
func TestActor_LateSampleWhoseSessionClosesBehindTheFreshAliveTakesTheResumePointBack(t *testing.T) {
	lateSampleAtTheClose(t, false, true, true, "alive", "close")
}

// Another fact handled first, an alive of another producer that leaves the offset stale.
func TestActor_LateSampleQueuedBehindAnotherFactAheadOfTheFreshAliveTakesTheResumePointBack(t *testing.T) {
	lateSampleAtTheClose(t, false, true, true, "other", "alive", "close")
}

// The closure of another session ahead of the fresh alive: the sample's own session closes behind it.
func TestActor_LateSampleQueuedBehindAnotherSessionsClosureTakesTheResumePointBack(t *testing.T) {
	lateSampleAtTheClose(t, false, true, true, "closeOther", "alive", "close")
}

// A fact behind the fresh alive that makes the sample no sample of the session's current
// queue: the facts come first, and the sample is dropped, as the running loop drops it.
func TestActor_LateSampleWhoseQueueIsLostBehindTheFreshAliveIsDropped(t *testing.T) {
	lateSampleAtTheClose(t, false, false, true, "alive", "lost", "reopen")
}

// A late delivery of session 1, 25 s old, is queued; behind it come an on-time alive, the
// closure of session 2 and an alive delayed by 10 s. The facts are handled first and the delayed
// alive's offset is the last, which alone would show the delivery 15 s old, on time. The
// delivery is judged by the larger age of that offset and the one known when it was taken: late,
// by the running actor and by the close alike.
func TestActor_LateSampleIsNotHiddenByADelayedAliveQueuedBehindIt(t *testing.T) {
	for _, running := range []bool{true, false} {
		t.Run(fmt.Sprintf("running=%v", running), func(t *testing.T) {
			lateSampleScenario(t, running, false, false, true, "alive", "closeOther", "aliveDelayed")
		})
	}
}

// Every order of up to two essential facts queued behind a late sample at the close: the
// resume point is never past session 1's checkpoint before the late message.
func TestActor_LateSampleAtTheCloseTakesTheResumePointBackWhateverIsQueuedBehindIt(t *testing.T) {
	facts := []string{"close", "closeOther", "alive", "other", "lost", "reopen"}
	var orders [][]string
	var gen func(prefix []string)
	gen = func(prefix []string) {
		orders = append(orders, append([]string{"none"}, prefix...))
		if len(prefix) == 2 {
			return
		}
		for _, f := range facts {
			gen(append(append([]string{}, prefix...), f))
		}
	}
	gen(nil)
	for _, taken := range []bool{false, true} {
		for _, lapsed := range []bool{false, true} {
			for _, order := range orders {
				joined := strings.Join(order, ",")
				if lapsed && !strings.Contains(joined, "alive") && !strings.Contains(joined, "lost") &&
					!strings.Contains(joined, ",close,") && !strings.HasSuffix(joined, ",close") {
					continue // the explicit tests cover these: no fact queued behind the sample judges it
				}
				name := fmt.Sprintf("taken=%v lapsed=%v %s", taken, lapsed, joined)
				t.Run(name, func(t *testing.T) {
					lateSampleAtTheClose(t, taken, false, lapsed, order...)
				})
			}
		}
	}
}

// A late sample of session 1 is still queued as the actor closes, the producer's clock offset
// has lapsed (no alive of it for a while), and a completion handled ahead of it moved the
// resume point 15 s past session 1's checkpoint before the sample. Nothing queued behind the
// sample judges it (no fresh alive of the producer, no closure or loss of session 1), and at
// the close nothing ever will: it counts as late, as it does when the closure comes first, and
// the point goes back.
func TestActor_StaleLateSampleWithNothingBehindItTakesTheResumePointBackAtTheClose(t *testing.T) {
	lateSampleAtTheClose(t, false, false, true, "none")
}

// The same with an alive of another producer behind it, which leaves the offset stale.
func TestActor_StaleLateSampleWithAnotherProducersAliveBehindItTakesTheResumePointBack(t *testing.T) {
	lateSampleAtTheClose(t, false, false, true, "other")
}

// The same with the closure of another session behind it.
func TestActor_StaleLateSampleWithAnotherSessionsClosureBehindItTakesTheResumePointBack(t *testing.T) {
	lateSampleAtTheClose(t, false, false, true, "closeOther")
}

// The same with the sample taken off the queue as the close is signalled.
func TestActor_StaleLateSampleTakenAsTheCloseIsSignalledTakesTheResumePointBack(t *testing.T) {
	lateSampleAtTheClose(t, true, false, true, "none")
}

// order is the essential facts queued after the sample, from "alive" (a fresh alive of the
// producer), "other" (one of another producer), "close" and "closeOther" (the closure of
// session 1 and of session 2); by default the closure of session 1 if sessionCloses, then
// the alive if offsetLapsed.
func lateSampleAtTheClose(t *testing.T, takenAsTheCloseComes, sessionCloses, offsetLapsed bool, order ...string) {
	t.Helper()
	lateSampleScenario(t, false, takenAsTheCloseComes, sessionCloses, offsetLapsed, order...)
}

// lateSampleScenario is lateSampleAtTheClose, or with running the same facts handled by the
// running actor (drain) instead of the close.
func lateSampleScenario(t *testing.T, running, takenAsTheCloseComes, sessionCloses, offsetLapsed bool, order ...string) {
	t.Helper()
	if len(order) == 0 {
		if sessionCloses {
			order = append(order, "close")
		}
		if offsetLapsed {
			order = append(order, "alive")
		}
	}
	r := newActorRig(t)
	blockRecoveryPosts(r)
	r.startWith(types.AllMessageInterest, 1, 2)
	m := r.a.machine
	producers := []int{liveID, preID, 3}
	second := func(sessions ...int) {
		r.clock.advance(time.Second)
		now := r.stamp()
		for _, p := range producers {
			r.postAlive(p, true)
			for _, n := range sessions {
				r.a.postSample(factSessionAlive{gen: r.a.machine.session(sid(n)).gen, session: sid(n), producer: p, generatedAt: now.Wall(), taken: now, subscribed: true})
			}
		}
		r.drainAll()
		r.a.tickTurn()
	}
	complete := func(tr *track, taken Stamp, sessions ...int) {
		a := tr.active
		r.a.postAnswer(a.requestID, nil)
		for _, n := range sessions {
			r.a.postEssential(factSnapshotComplete{session: sid(n), producer: tr.id, requestID: a.requestID, taken: taken})
			r.a.postEssential(factMarkerSettled{session: sid(n), producer: tr.id, requestID: a.requestID})
		}
	}
	for _, p := range producers {
		r.postAlive(p, true)
	}
	r.drainAll()
	for _, tr := range m.tracks {
		if tr.active != nil {
			complete(tr, r.stamp(), 1, 2)
		}
	}
	r.drainAll()
	for range 30 {
		second(1, 2)
	}
	finished := m.session(sid(1)).lane(preID).checkpoint
	for range 15 {
		second(2) // session 1 takes nothing
	}
	// session 2's queue is lost and replaced: a recovery from its own checkpoint, later
	r.a.postEssential(factChannelLost{session: sid(2), gen: 1})
	r.a.postEssential(factChannelReopened{session: sid(2), gen: 2})
	r.drainAll()
	second(2)
	tr := m.byID[preID]
	if tr.active == nil || !tr.active.after.After(finished) {
		t.Fatalf("no recovery of the prematch producer from after session 1's checkpoint")
	}
	// session 1 takes a late message, then the recovery's marker; the marker, an essential
	// fact, is handled ahead of the sample, which is still queued as the actor closes
	if offsetLapsed {
		// no alive of the producer for longer than its clock offset is fresh, and the
		// session has just taken a message of the recovery's replay: its lane is not quiet
		r.clock.advance(10 * time.Second)
		replayed := r.stamp()
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: preID, generatedAt: replayed.Wall(), taken: replayed, requestID: tr.active.requestID})
		r.a.drainSamples()
		r.clock.advance(time.Second)
	}
	now := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: preID, generatedAt: now.Wall().Add(-lateBy), taken: r.a.takeWithClock(preID, now)})
	r.clock.advance(10 * time.Millisecond)
	complete(tr, r.stamp(), 1, 2)
	r.a.drainEssential()
	if tr.active != nil || !r.timestampForRecovery(preID).After(finished) {
		t.Fatal("the completion did not move the resume point on")
	}
	if takenAsTheCloseComes {
		// the actor takes the sample off its queue, and the close is signalled before it
		// handles it
		signalled := false
		r.a.beforeEssential = func() {
			if !signalled {
				signalled = true
				r.a.signalStop()
			}
		}
		r.a.drainSamples()
		r.a.beforeEssential = nil
		expect(t, len(r.a.samples), 0, "the sample is off the queue")
	}
	for _, what := range order {
		switch what {
		case "close":
			r.a.postEssential(factClosed{session: sid(1)})
		case "closeOther":
			r.a.postEssential(factClosed{session: sid(2)})
		case "alive":
			// a fresh alive of the producer queued behind the sample
			r.postAlive(preID, true)
		case "aliveDelayed":
			// an alive of the producer that is 10 s old when taken: it makes the offset fresh
			// with the delay in it, as the producer's clock reads 10 s behind
			now := r.stamp()
			r.a.onAlive(preID, now.Wall().Add(-10*time.Second), now, true, 0)
		case "other":
			r.postAlive(3, true)
		case "lost":
			r.a.postEssential(factChannelLost{session: sid(1), gen: 1})
		case "reopen":
			r.a.postEssential(factChannelReopened{session: sid(1), gen: 2})
		}
	}
	if running {
		r.drainAll()
	} else {
		r.closeBeforeRunning()
	}
	if slices.Contains(order, "close") || slices.Contains(order, "lost") || slices.Contains(order, "aliveDelayed") {
		// the running loop handles the facts first: the sample of a session a closure took, or of a
		// queue a loss replaced, is dropped; one a delayed alive refreshed the offset for is
		// judged by the offset as of its take as well (the larger age), so the delay cannot hide it
		got := r.timestampForRecovery(preID)
		session := m.session(sid(1))
		var one *lane
		if session != nil {
			one = session.lane(preID)
		}
		closed, lost := slices.Index(order, "close"), slices.Index(order, "lost")
		if closed >= 0 && session != nil {
			t.Errorf("session 1 is still there after its closure %v", order)
		}
		if closed >= 0 && (lost < 0 || closed < lost) && running && !got.After(finished) {
			// the running loop drops the sample of a session it closed: the sample would have
			// taken the point back to the checkpoint before its take
			t.Errorf("resume point %s, not past session 1's checkpoint %s: the sample of the closed session was not dropped", fmtTime(got), fmtTime(finished))
		}
		if closed >= 0 && !running && got.After(finished) {
			// the close reads the samples of a session its closure removes first: the point the
			// restart takes does not pass the backlog the broker may have dropped
			t.Errorf("resume point %s, past session 1's checkpoint %s: the late sample of the closed session was lost to its closure", fmtTime(got), fmtTime(finished))
		}
		if lost >= 0 && (closed < 0 || lost < closed) && !slices.Contains(order, "aliveDelayed") && got.After(finished) {
			// the loss precedes the closure, or nothing closes: the point is no later than what
			// session 1 had finished before the loss
			t.Errorf("resume point %s, past session 1's finished %s after the loss of its queue", fmtTime(got), fmtTime(finished))
		}
		if lost >= 0 && one != nil && one.lateSet {
			t.Errorf("the lane keeps a late start %s of a sample of the queue the loss replaced", fmtTime(one.lateFrom))
		}
		if slices.Contains(order, "aliveDelayed") {
			if one == nil || !one.lateSet || got.After(finished) {
				t.Errorf("running=%v lane %+v point %s, want a late lane and a point no later than %s: a delayed alive must not hide the late delivery", running, one, fmtTime(got), fmtTime(finished))
			}
		}
		return
	}
	if got := r.timestampForRecovery(preID); got.After(finished) {
		t.Fatalf("resume point %s, past session 1's checkpoint %s before its late message", fmtTime(got), fmtTime(finished))
	}
}

// ---- another client's replay

// The snapshot_complete of a request another client asked for, routed to this feed too, is
// no completion of the machine's; but the session took it, and its take ends the time of
// the replayed message before it.
func TestActor_MarkerOfAnotherClientsRequestEndsTheTimeOfTheReplayedMessageBeforeIt(t *testing.T) {
	r := newActorRig(t)
	blockRecoveryPosts(r)
	r.startWith(types.AllMessageInterest, 1)
	m := r.a.machine
	producers := []int{liveID, preID, 3}
	for _, p := range producers {
		r.postAlive(p, true)
	}
	r.drainAll()
	for _, tr := range m.tracks {
		if a := tr.active; a != nil {
			r.a.postAnswer(a.requestID, nil)
			r.a.postEssential(factSnapshotComplete{session: sid(1), producer: tr.id, requestID: a.requestID, taken: r.stamp()})
			r.a.postEssential(factMarkerSettled{session: sid(1), producer: tr.id, requestID: a.requestID})
		}
	}
	r.drainAll()
	alives := func() {
		for _, p := range producers {
			r.postAlive(p, true)
		}
		r.drainAll()
	}
	now := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: preID, generatedAt: now.Wall(), taken: now})
	r.clock.advance(time.Second)
	now = r.stamp() // another client's replayed message
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: now.Wall().Add(-time.Hour), taken: now, requestID: 99999})
	r.clock.advance(100 * time.Millisecond)
	if _, err := r.a.onSnapshotComplete(sid(1), liveID, 99999, r.stamp()); err != nil { // its marker
		t.Fatal(err)
	}
	r.drainAll()
	for range 19 {
		r.clock.advance(time.Second)
		alives()
	}
	now = r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: preID, generatedAt: now.Wall().Add(-20500 * time.Millisecond), taken: now})
	r.drainAll()
	l := m.session(sid(1)).lane(preID)
	expect(t, l.lateSet && l.genuine, true, "0.1 s of replay excuses no 20.5 s wait")
}

// The catalog reads a producer's state and enable epoch in one reading as the producer manager
// has them, and a reading that fails as unknownEpoch: read as 0, the first epoch, it would be a
// change for the machine to act on, or none, where it can tell nothing.
func TestActorCatalog_EnableStateThatCannotBeReadIsUnknown(t *testing.T) {
	r := newActorRig(t)
	wantEnabled, want, err := r.pm.ProducerEnableEpoch(t.Context(), liveID)
	if err != nil {
		t.Fatal(err)
	}
	if enabled, got := r.a.catalog.enableState(liveID); enabled != wantEnabled || got != want {
		t.Fatalf("the state of a producer the manager has = %v, %d, want %v, %d", enabled, got, wantEnabled, want)
	}
	const missing = 999
	if _, got := r.a.catalog.enableState(missing); got != unknownEpoch {
		t.Fatalf("the enable epoch of a producer the manager cannot read = %d, want unknownEpoch", got)
	}
}

// A snapshot request that the machine gives up (the channel was lost, the
// recovery expired) while its REST call waits for a Retry-After is ended with
// it: the waiting retry never goes out, so the API does not start a snapshot
// that nothing tracks any more.
func TestActor_ASnapshotRequestGivenUpDuringARetryAfterNeverSendsAgain(t *testing.T) {
	r := newActorRig(t)
	var served atomic.Int32
	rateLimited := make(chan struct{}, 1)
	serve := func(w http.ResponseWriter, req *http.Request) bool {
		if !strings.Contains(req.URL.Path, "/recovery/initiate_request") {
			return false
		}
		served.Add(1)
		select {
		case rateLimited <- struct{}{}:
		default:
		}
		// the API's form: the Unix time, here two minutes ahead
		w.Header().Set("Retry-After", strconv.FormatInt(time.Now().Unix()+120, 10))
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	r.hits.override.Store(&serve)

	r.a.request(snapshotRequest{producerID: liveID, producer: "live", requestID: 77})
	select {
	case <-rateLimited:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the API")
	}
	r.a.requestEnded(77) // the machine gives the request up

	done := make(chan struct{})
	go func() { r.a.detached.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker kept waiting for the Retry-After after its request was given up")
	}
	if got := served.Load(); got != 1 {
		t.Fatalf("%d POSTs reached the API, want the one that was rate limited", got)
	}
}

// The twin for an event recovery, odds and stateful: when the recovery ends
// (expired, closed) while its REST call waits for a Retry-After, the worker
// ends with it and the request is not sent again.
func TestActor_AnEventRecoveryEndedDuringARetryAfterNeverSendsAgain(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		t.Run(fmt.Sprintf("stateful=%v", stateful), func(t *testing.T) {
			r := newActorRig(t)
			var served atomic.Int32
			rateLimited := make(chan struct{}, 1)
			serve := func(w http.ResponseWriter, req *http.Request) bool {
				if !strings.Contains(req.URL.Path, "/events/") {
					return false
				}
				served.Add(1)
				select {
				case rateLimited <- struct{}{}:
				default:
				}
				w.Header().Set("Retry-After", strconv.FormatInt(time.Now().Unix()+120, 10))
				w.WriteHeader(http.StatusTooManyRequests)
				return true
			}
			r.hits.override.Store(&serve)

			r.a.eventRequest(eventRequest{producerID: liveID, producer: "live", requestID: 78, eventID: matchURN(1), stateful: stateful})
			select {
			case <-rateLimited:
			case <-time.After(5 * time.Second):
				t.Fatal("the request never reached the API")
			}
			r.a.eventEnded(eventOutcome{producerID: liveID, requestID: 78, status: types.RecoveryStatusTimedOut})

			done := make(chan struct{})
			go func() { r.a.detached.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the worker kept waiting for the Retry-After after its recovery ended")
			}
			if got := served.Load(); got != 1 {
				t.Fatalf("%d POSTs reached the API, want the one that was rate limited", got)
			}
		})
	}
}

// The actor shutting down while the API client stays open ends every recovery
// call that waits for a Retry-After: none sends again once the actor has stopped
// handling answers.
func TestActor_ShutdownEndsRecoveryCallsWaitingForARetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		path  string
		start func(a *recoveryActor)
	}{
		{"snapshot", "/recovery/initiate_request", func(a *recoveryActor) {
			a.request(snapshotRequest{producerID: liveID, producer: "live", requestID: 81})
		}},
		{"event odds", "/odds/events/", func(a *recoveryActor) {
			a.eventRequest(eventRequest{producerID: liveID, producer: "live", requestID: 82, eventID: matchURN(1)})
		}},
		{"event stateful", "/stateful_messages/events/", func(a *recoveryActor) {
			a.eventRequest(eventRequest{producerID: liveID, producer: "live", requestID: 83, eventID: matchURN(1), stateful: true})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newActorRig(t)
			var served atomic.Int32
			rateLimited := make(chan struct{}, 1)
			serve := func(w http.ResponseWriter, req *http.Request) bool {
				if !strings.Contains(req.URL.Path, tc.path) {
					return false
				}
				served.Add(1)
				select {
				case rateLimited <- struct{}{}:
				default:
				}
				w.Header().Set("Retry-After", strconv.FormatInt(time.Now().Unix()+120, 10))
				w.WriteHeader(http.StatusTooManyRequests)
				return true
			}
			r.hits.override.Store(&serve)
			r.run()

			tc.start(r.a)
			select {
			case <-rateLimited:
			case <-time.After(5 * time.Second):
				t.Fatal("the request never reached the API")
			}
			// the API client stays open: only the actor stops
			started := time.Now()
			if !r.stop() {
				t.Fatal("the actor and its workers did not end: a call is still waiting for its Retry-After")
			}
			if took := time.Since(started); took > 2*time.Second {
				t.Fatalf("the shutdown took %v", took)
			}
			if got := served.Load(); got != 1 {
				t.Fatalf("%d POSTs reached the API, want the one that was rate limited", got)
			}
		})
	}
}

// A settlement of a request this feed never asked for queues nothing: there is nothing to
// settle, and no fact is posted for it.
func TestActor_StraySettlementQueuesNothing(t *testing.T) {
	r := newActorRig(t)
	for i := range 100 {
		if err := r.a.onMarkerSettled(sid(1), liveID, 1000+i); err != nil {
			t.Fatal(err)
		}
	}
	r.a.essentialMu.Lock()
	queued := len(r.a.essential)
	r.a.essentialMu.Unlock()
	if queued != 0 {
		t.Fatalf("%d essential facts queued for stray settlements", queued)
	}
}

// Only a request in flight is awaited for its settlement: a marker of a request never asked
// for, or one that has ended, is told as nothing owed (and is still admitted as before).
func TestActor_OnlyARequestInFlightAwaitsASettlement(t *testing.T) {
	r := newActorRig(t)
	r.a.remember(10, liveID)
	r.a.remember(11, liveID)
	r.a.eventEnded(eventOutcome{producerID: liveID, requestID: 11, status: types.RecoveryStatusFailed})
	for _, tc := range []struct {
		name string
		id   int
		want bool
	}{{"in flight", 10, true}, {"ended", 11, false}, {"never asked for", 12, false}} {
		got, err := r.a.onSnapshotComplete(sid(1), liveID, tc.id, r.stamp())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s: awaitsSettlement = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The barrier returns only once the actor has handled what was posted before it.
func TestActor_BarrierReturnsOnceEarlierFactsAreHandled(t *testing.T) {
	r := newActorRig(t)
	done := make(chan error, 1)
	go func() { done <- r.a.barrier(t.Context()) }()
	eventually(t, "the barrier queued", func() bool { r.a.essentialMu.Lock(); defer r.a.essentialMu.Unlock(); return len(r.a.essential) == 1 })
	select {
	case err := <-done:
		t.Fatalf("barrier returned %v before the actor handled it", err)
	case <-time.After(50 * time.Millisecond):
	}
	r.drainAll()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("barrier = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("barrier did not return after the actor handled it")
	}
}

// The barrier comes after a settlement queued before it, and after the end of the recovery
// that settlement tells: with the handler of the end held, the barrier does not return, and it
// does once the handler lets go.
func TestActor_BarrierWaitsForTheEndOfARecoveryAnEarlierSettlementTold(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	id := r.a.machine.byID[liveID].active.requestID
	r.a.postAnswer(id, nil)
	r.clock.advance(time.Second)
	r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: id, taken: r.stamp()})
	r.drainAll()
	entered, hold := make(chan struct{}), make(chan struct{})
	r.ops.onRequestEnd = func() {
		close(entered)
		<-hold
	}
	r.a.remember(id, liveID)                                        // the actor's request workers do not run in this rig
	if err := r.a.onMarkerSettled(sid(1), liveID, id); err != nil { // queued ahead of the barrier
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- r.a.barrier(t.Context()) }()
	eventually(t, "the settlement and the barrier queued", func() bool {
		r.a.essentialMu.Lock()
		defer r.a.essentialMu.Unlock()
		// the request worker may post its own answer in between
		settled := -1
		for i, f := range r.a.essential {
			switch f.(type) {
			case factMarkerSettled:
				settled = i
			case factSync:
				return settled >= 0 // the barrier is behind the settlement
			}
		}
		return false
	})
	r.run()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the settlement did not end the recovery")
	}
	select {
	case err := <-done:
		t.Fatalf("barrier returned %v while the end of the recovery was still being told", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(hold)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("barrier = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("barrier did not return after the end was told")
	}
	r.ops.mu.Lock()
	ends := slices.Clone(r.ops.requestEnds)
	r.ops.mu.Unlock()
	if len(ends) != 1 || !ends[0].Completed {
		t.Fatalf("ends told = %+v, want one completed", ends)
	}
}

// A barrier that is cancelled, or on a manager that is closed, returns the reason.
func TestActor_BarrierEndsWithItsContextAndOnAClosedManager(t *testing.T) {
	r := newActorRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.a.barrier(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled barrier = %v, want context.Canceled", err)
	}
	r.a.essentialMu.Lock()
	r.a.closed = true
	r.a.essentialMu.Unlock()
	if err := r.a.barrier(t.Context()); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("barrier on a closed actor = %v, want ErrManagerClosed", err)
	}
}

// A marker whose request id is one this feed issued, but for another producer, is a
// foreign marker: it awaits no settlement, queues no receipt and settles nothing, so it
// cannot take the place of the genuine one.
func TestActor_AMarkerOfAnotherProducerSharingTheIDIsForeign(t *testing.T) {
	r := newActorRig(t)
	r.a.remember(10, liveID)
	const other = liveID + 1
	got, err := r.a.onSnapshotComplete(sid(1), other, 10, r.stamp())
	if err != nil {
		t.Fatal(err)
	}
	if got {
		t.Fatal("a marker naming another producer awaits a settlement")
	}
	if n := r.a.counters.strayCompletions.Load(); n != 1 {
		t.Fatalf("strays = %d, want the foreign marker counted", n)
	}
	for _, f := range r.a.essential {
		if _, ok := f.(factSnapshotComplete); ok {
			t.Fatal("a receipt was queued for a marker of another producer")
		}
	}
	if err := r.a.onMarkerSettled(sid(1), other, 10); err != nil {
		t.Fatal(err)
	}
	for _, f := range r.a.essential {
		if _, ok := f.(factMarkerSettled); ok {
			t.Fatal("a settlement was queued for a marker of another producer")
		}
	}
	// the genuine one is unaffected
	got, err = r.a.onSnapshotComplete(sid(1), liveID, 10, r.stamp())
	if err != nil || !got {
		t.Fatalf("the genuine marker: awaits=%v err=%v, want true", got, err)
	}
}
