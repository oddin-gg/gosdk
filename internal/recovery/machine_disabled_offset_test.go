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
