package recovery

import (
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// The producer's clock runs whatever the client's state of it: the alives received while the
// client has the producer disabled keep their clock offsets among those of the last minute that
// place the producer's now, and tell nothing of its status.

// A producer disabled from the start whose alives show its clock ten minutes behind the SDK's,
// and whose first alive after the enable is stamped at the SDK's clock, ten minutes ahead of
// them: the first recovery counts the initial snapshot interval back from the producer's clock
// as the alives of the last minute show it, not from that one alive's.
func TestMachineTime_AlivesWhileDisabledPlaceTheProducersNowAfterTheEnable(t *testing.T) {
	f := withSettings(t, func(s *recoverySettings) { s.initialSnapshot = 30 * time.Minute })
	f.cat.disabled[pre] = true
	f.open(1, all)
	f.startFeed()
	for range 4 {
		f.advance(10 * time.Second)
		f.aliveOffBy(pre, -10*time.Minute, true)
	}
	tr := f.m.byID[pre]
	expect(t, tr.hasAlive, false, "an alive of the producer while it is disabled")
	expect(t, len(f.snapshots(pre)), 0, "recoveries asked for while it is disabled")
	delete(f.cat.disabled, pre)
	f.advance(time.Second)
	f.alive(pre)
	r := f.lastSnapshot(pre)
	expectTime(t, r.after, f.now().Add(-10*time.Minute-30*time.Minute),
		"the start: the initial snapshot interval before the producer's clock as the alives of the minute show it")
}

// An alive of a disabled producer, handled while it is disabled, keeps its offset and changes
// nothing else: not the producer's last alive, its subscription, its gaps or its status.
func TestMachineTime_AliveWhileDisabledKeepsItsOffsetAlone(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	tr := f.m.byID[pre]
	f.cat.disabled[pre] = true
	f.advance(time.Second)
	lastAlive, offset, kept := tr.lastAliveAt, tr.offset, len(tr.recentOffsets)
	asked, told := len(f.snapshots(pre)), len(f.statusesOf(pre))
	f.advance(5 * time.Second)
	f.unsubscribed(pre)
	expect(t, len(tr.recentOffsets), kept+1, "offsets kept")
	expect(t, tr.lastAliveAt, lastAlive, "the last alive")
	expect(t, tr.offset, offset, "the last alive's offset")
	expect(t, tr.subscribed, true, "the subscription")
	expect(t, tr.gap == nil, true, "no gap of the producer's")
	expect(t, len(f.snapshots(pre)), asked, "recoveries asked for")
	expect(t, len(f.statusesOf(pre)), told, "status changes")
}

// An alive the session received while the client had the producer disabled tells its clock
// alone: on its own it is no alive of the producer, and joined in a slot after one that counts
// it keeps its offset, among those that place the producer's now, and takes no place among the
// alives the machine handles.
func TestActor_AliveOfADisabledProducerTellsItsClockAlone(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.clock.advance(time.Second)
	now := r.stamp()
	r.a.onAliveClock(liveID, now.Wall().Add(-10*time.Minute), now)
	r.a.drain()
	tr := r.a.machine.byID[liveID]
	expect(t, tr.hasAlive, false, "an alive of the producer from its clock alone")
	expect(t, len(tr.recentOffsets), 1, "offsets kept")

	r.clock.advance(time.Second)
	onTime := r.stamp()
	r.postAlive(liveID, true)
	r.clock.advance(time.Second)
	now = r.stamp()
	r.a.onAliveClock(liveID, now.Wall().Add(-10*time.Minute), now)
	r.a.drain()
	expect(t, tr.lastAliveAt, onTime.mono, "the last alive the machine handled")
	expect(t, len(tr.recentOffsets), 3, "offsets kept")
	expectTime(t, tr.pointNow(r.stamp()), r.stamp().Wall().Add(-10*time.Minute), "the producer's now for the points")
}

// Prematch is up after its first recovery with its last two alives stamped four days ahead, two
// minutes apart, so the offsets of the last minute say its clock is four days ahead. The
// client disables the producer, an on-time alive comes while it is disabled and tells its clock
// alone, and the client enables it. A fact the actor took before that alive, a tick say, is
// handled after the enable, and reads it: the disable's recovery is asked for there, before the
// on-time alive's offset is told (it is in the fact behind), so the window the stateful recovery
// is clamped to is read on the offsets of the alives stamped ahead and starts days ahead of the
// producer's clock, after what the producer sent during the disable.
func TestActor_AnAliveOnTimeDuringADisableCorrectsTheWindowBeforeTheRecoveryOfTheDisabledTimeIsAsked(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	m := r.a.machine
	epoch := func() uint64 {
		_, e, err := r.pm.ProducerEnableEpoch(t.Context(), preID)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	now := r.stamp()
	r.a.onAlive(preID, now.Wall(), now, true, epoch())
	r.drainAll()
	tr := m.byID[preID]
	if tr.active == nil {
		t.Fatal("the first recovery was not asked for")
	}
	m.answered(tr.active.requestID, nil)
	m.snapshotComplete(sid(1), preID, tr.active.requestID, r.stamp())
	m.markerSettled(sid(1), preID, tr.active.requestID)
	for range 2 {
		r.clock.advance(2 * time.Minute)
		ahead := r.stamp()
		r.a.onAlive(preID, ahead.Wall().Add(4*24*time.Hour), ahead, true, epoch())
		r.drainAll()
	}
	if tr.active != nil {
		t.Fatal("a recovery is in flight before the disable")
	}

	disabledAt := r.clock.Now().Wall()
	if err := r.pm.SetProducerState(t.Context(), preID, false); err != nil {
		t.Fatal(err)
	}
	// the fact the actor takes after the enable, posted before the alive of the disabled time
	r.a.postEssential(factTick{})
	r.clock.advance(time.Second)
	whileDisabled := r.stamp()
	// the producer's clock is ten minutes behind the SDK's: the alive's offset is not zero
	clockOf := whileDisabled.Wall().Add(-10 * time.Minute)
	r.a.onAliveClock(preID, clockOf, whileDisabled)
	r.clock.advance(time.Second)
	if err := r.pm.SetProducerState(t.Context(), preID, true); err != nil {
		t.Fatal(err)
	}
	r.clock.advance(time.Second)
	afterEnable := r.stamp()
	r.a.onAlive(preID, afterEnable.Wall(), afterEnable, true, epoch())
	r.drainAll()

	if tr.active == nil {
		t.Fatal("the recovery of the disabled time was not asked for")
	}
	// whatever was told ahead of the fact is the alive's own reading, and kept once
	var kept []clockOffset
	for _, o := range tr.recentOffsets {
		if o.at == whileDisabled.mono {
			kept = append(kept, o.offset)
		}
	}
	if len(kept) != 1 || kept[0] != measureOffset(clockOf, whileDisabled) {
		t.Fatalf("the offsets the machine keeps for the alive of the disabled time are %v, want its own, once", kept)
	}
	if after := tr.active.after; after.After(disabledAt) {
		t.Fatalf("the recovery of the disabled time asks from %s, after the disable at %s: what the producer sent during it is skipped",
			fmtTime(after), fmtTime(disabledAt))
	}
}

// The alives of the disabled time wait in the actor until a fact that is not an alives fact
// tells them, and are told once: an alive told again after its minute, by a later such fact,
// would be kept in the offsets with its old reading, which the points ignore but the list
// holds.
func TestActor_AnAliveOfTheDisabledTimeIsToldOnceNotAgainAfterItsMinute(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.clock.advance(time.Second)
	first := r.stamp()
	r.a.onAliveClock(liveID, first.Wall().Add(-10*time.Minute), first)
	r.a.postEssential(factTick{})
	r.drainAll()
	tr := r.a.machine.byID[liveID]
	expect(t, len(tr.recentOffsets), 1, "offsets kept once the first alive is told")

	r.clock.advance(2 * time.Minute)
	r.postAlive(liveID, true)
	r.drainAll()
	r.a.postEssential(factTick{})
	r.drainAll()
	for _, o := range tr.recentOffsets {
		if o.at == first.mono {
			t.Fatalf("the first alive's offset, a minute old, was told again: %v", tr.recentOffsets)
		}
	}
	expect(t, len(tr.recentOffsets), 1, "offsets kept: the alive that counted, a minute after the first")
}
