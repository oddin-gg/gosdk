package recovery

import (
	"fmt"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// An alive more than a day behind the SDK's clock is a bad value on its own, but a run of
// them that moves on with the time is the producer's clock: an SDK whose clock is more than a
// day ahead of a producer's does not keep the producer down for good.

const dayAndAnHour = 25 * time.Hour

// An SDK whose clock is 25 hours ahead of the producer's from the start: the first two alives
// are refused, the third, ten seconds after the second and stamped ten seconds later, is the
// producer's clock, and the alives after it are a time at once. A stamp far behind that clock
// too is still refused, and the next alive on it is a time again.
func TestActor_AlivesInARowMoreThanADayBehindThatMoveOnWithTheTimeAreAClock(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	tr := r.a.machine.byID[liveID]
	behind := func() Stamp {
		r.clock.advance(10 * time.Second)
		now := r.stamp()
		r.a.onAlive(liveID, now.Wall().Add(-dayAndAnHour), now, true, 0)
		r.a.drain()
		return now
	}
	for n := 1; n <= 2; n++ {
		behind()
		expect(t, r.a.counters.alivesRefused.Load(), uint64(n), fmt.Sprintf("alives refused after the %d. of the run", n))
		expect(t, tr.hasAlive, false, "an alive of the producer")
	}
	third := behind()
	expect(t, r.a.counters.alivesRefused.Load(), uint64(2), "alives refused after the third of the run")
	expect(t, tr.hasAlive, true, "an alive of the producer")
	expectTime(t, tr.pointNow(r.stamp()), r.stamp().Wall().Add(-dayAndAnHour), "the producer's now for the points")
	expect(t, tr.lastAliveAt, third.mono, "the last alive the machine handled")
	fourth := behind()
	expect(t, r.a.counters.alivesRefused.Load(), uint64(2), "alives refused after the fourth")
	expect(t, tr.lastAliveAt, fourth.mono, "the last alive the machine handled")

	r.clock.advance(time.Second)
	now := r.stamp()
	r.a.onAlive(liveID, now.Wall().Add(-3*24*time.Hour), now, true, 0)
	r.a.drain()
	expect(t, r.a.counters.alivesRefused.Load(), uint64(3), "alives refused after one two days behind the producer's clock")
	expect(t, tr.lastAliveAt, fourth.mono, "the last alive the machine handled")
	next := behind()
	expect(t, r.a.counters.alivesRefused.Load(), uint64(3), "alives refused after the next on the producer's clock")
	expect(t, tr.lastAliveAt, next.mono, "the last alive the machine handled")
}

// A producer on time, and the SDK's clock stepped 25 hours forward: the alives after the step
// are a time at once, by the producer's clock as its alives showed it, moved by the step.
func TestActor_AliveAfterAStepOfTheSDKsClockByMoreThanADayIsATime(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	tr := r.a.machine.byID[liveID]
	r.clock.stepWall(dayAndAnHour)
	r.clock.advance(10 * time.Second)
	now := r.stamp()
	r.a.onAlive(liveID, now.Wall().Add(-dayAndAnHour), now, true, 0)
	r.a.drain()
	expect(t, r.a.counters.alivesRefused.Load(), uint64(0), "alives refused")
	expect(t, tr.lastAliveAt, now.mono, "the last alive the machine handled")
}

// The same at the machine: a producer whose every alive is 25 hours behind the SDK's clock
// is asked for, and comes up, from the third alive on.
func TestMachineTime_ProducerADayAndAnHourBehindComesUp(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	for range 3 {
		f.advance(10 * time.Second)
		f.aliveOffBy(pre, -dayAndAnHour, true)
	}
	r := f.lastSnapshot(pre)
	f.complete(r, 1)
	expectDown(t, f, pre, false, "up once its recovery completed")
	got, _ := f.resume(pre)
	expect(t, got.After(f.now().Add(-dayAndAnHour)), false, "the resume point is not after the producer's clock")
}

// A far stamp on its own, one that stays put, one that jumps, and a run whose stamps drift
// from the time between their receipts by more than the jitter are no clock; within the jitter
// the third of the run is.
func TestFarClocks_OnlyARunThatMovesOnWithTheTimeIsAClock(t *testing.T) {
	start := Stamp{wall: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), mono: time.Hour}
	run := func(step, drift time.Duration) []bool {
		var c farClocks
		got := make([]bool, 0, 4)
		for n := range 4 {
			at := Stamp{wall: start.wall.Add(time.Duration(n) * 10 * time.Second), mono: start.mono + time.Duration(n)*10*time.Second}
			got = append(got, c.clock(1, start.wall.Add(-dayAndAnHour+time.Duration(n)*(step+drift)), at))
		}
		return got
	}
	for _, c := range []struct {
		name        string
		step, drift time.Duration
		want        []bool
	}{
		{"moves on with the time", 10 * time.Second, 0, []bool{false, false, true, true}},
		{"within the jitter", 10 * time.Second, farRunJitter, []bool{false, false, true, true}},
		{"beyond the jitter", 10 * time.Second, farRunJitter + time.Millisecond, []bool{false, false, false, false}},
		{"stays put", 0, 0, []bool{false, false, false, false}},
		{"jumps", time.Minute, 0, []bool{false, false, false, false}},
	} {
		got := run(c.step, c.drift)
		for i := range got {
			expect(t, got[i], c.want[i], fmt.Sprintf("%s: alive %d", c.name, i+1))
		}
	}
	var c farClocks
	expect(t, c.clock(1, start.wall.Add(-dayAndAnHour), start), false, "a far stamp on its own")
	expect(t, c.clock(1, time.UnixMilli(0), start), false, "a stamp at the epoch")
	expect(t, c.clock(1, start.wall.Add(-time.Hour), start), true, "an hour behind")
}

// The alive channel follows the clocks of 64 producers at most: a further one is judged by the
// SDK's clock alone, and a run of its alives more than a day behind stays refused.
func TestFarClocks_FollowsSixtyFourProducersAtMost(t *testing.T) {
	now := Stamp{wall: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), mono: time.Hour}
	var c farClocks
	for id := 1; id <= farClocksKept; id++ {
		expect(t, c.clock(id, now.wall, now), true, fmt.Sprintf("producer %d on time", id))
	}
	extra := farClocksKept + 1
	expect(t, c.clock(extra, now.wall, now), true, "a further producer on time")
	for n := range farRun {
		at := Stamp{wall: now.wall.Add(time.Duration(n+1) * 10 * time.Second), mono: now.mono + time.Duration(n+1)*10*time.Second}
		expect(t, c.clock(extra, at.wall.Add(-dayAndAnHour), at), false, fmt.Sprintf("the further producer's %d. alive a day and an hour behind", n+1))
	}
	expect(t, len(c.clocks), farClocksKept, "producers followed")
}
