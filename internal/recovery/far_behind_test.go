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

// The offset a sample's take reads is that of the last alive received at or before the take,
// within the offset window; an alive received after the take, or none, tells nothing.
func TestFarClocks_OffsetBeforeIsTheLastAliveReceivedAtOrBeforeTheTake(t *testing.T) {
	var c farClocks
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(sec int) Stamp {
		return NewStamp(base.Add(time.Duration(sec)*time.Second), time.Duration(sec)*time.Second)
	}
	if _, ok := c.offsetBefore(1, at(5)); ok {
		t.Fatal("an offset is known before any alive")
	}
	// an on-time alive at 10 s, a delayed one (10 s behind) at 20 s
	c.clock(1, at(10).Wall(), at(10))
	c.clock(1, at(20).Wall().Add(-10*time.Second), at(20))
	if _, ok := c.offsetBefore(1, at(9)); ok {
		t.Error("an offset is known before the first alive was received")
	}
	if o, ok := c.offsetBefore(1, at(15)); !ok || o.offset != 0 {
		t.Errorf("take at 15 s: offset %v known %v, want the on-time alive's 0", o.offset, ok)
	}
	if o, ok := c.offsetBefore(1, at(20)); !ok || o.offset != 10*time.Second {
		t.Errorf("take at 20 s: offset %v known %v, want the delayed alive's 10 s", o.offset, ok)
	}
	if _, ok := c.offsetBefore(1, at(20+int(offsetWindow/time.Second)+1)); ok {
		t.Error("an offset is known beyond the offset window")
	}
	if _, ok := c.offsetBefore(2, at(15)); ok {
		t.Error("an offset is known for another producer")
	}
}

// A sample's age is the larger of the age by the offset as of its take and the one by the
// offset now; with no offset known at the take, the offset now alone judges.
func TestMachineTime_AgeIsTheLargerOfTheOffsetAtTheTakeAndNow(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	taken := NewStamp(base, time.Hour)
	tr := &track{hasAlive: true, offset: clockOffset{offset: 10 * time.Second, skew: wallMinusMono(taken)}}
	m := &machine{}
	generated := base.Add(-25 * time.Second)
	for _, c := range []struct {
		name  string
		known bool
		at    time.Duration
		want  time.Duration
	}{
		{"unknown at the take: the offset now (10 s) alone", false, 0, 15 * time.Second},
		{"known, smaller than now: the offset at the take", true, 0, 25 * time.Second},
		{"known, larger than now: the offset now", true, 20 * time.Second, 15 * time.Second},
	} {
		s := taken
		s.known, s.offset = c.known, clockOffset{offset: c.at, skew: wallMinusMono(taken)}
		if got := m.ageOf(tr, generated, s); got != c.want {
			t.Errorf("%s: age %s, want %s", c.name, got, c.want)
		}
	}
}

// The alive that ends a run of far-behind alives is a clock like any, and a sample taken after it
// reads its offset.
func TestFarClocks_OffsetBeforeKnowsTheAliveThatEndsARunOfFarBehindAlives(t *testing.T) {
	var c farClocks
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var last Stamp
	for i := 1; i <= farRun; i++ {
		last = NewStamp(base.Add(time.Duration(10*i)*time.Second), time.Duration(10*i)*time.Second)
		c.clock(1, last.Wall().Add(-dayAndAnHour), last)
	}
	if o, ok := c.offsetBefore(1, last); !ok || o.offset != dayAndAnHour {
		t.Errorf("offset %v known %v, want the run's %v", o.offset, ok, dayAndAnHour)
	}
}

// A sample is posted with the offset the alive channel knew at its take, whichever kind of
// sample it is, and with none known before the first alive.
func TestActor_SamplesCarryTheOffsetKnownAtTheirTake(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	post := func() (Stamp, Stamp) {
		now := r.stamp()
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: now.Wall(), taken: now})
		r.a.postSample(factSessionAlive{gen: 1, session: sid(1), producer: liveID, generatedAt: now.Wall(), taken: now, subscribed: true})
		return (<-r.a.samples).(factProcessed).taken, (<-r.a.samples).(factSessionAlive).taken
	}
	if p, a := post(); p.known || a.known {
		t.Errorf("an offset is known before the first alive: delivery %v alive %v", p.known, a.known)
	}
	r.clock.advance(time.Second)
	r.postAlive(liveID, true)
	r.clock.advance(time.Second)
	if p, a := post(); !p.known || !a.known {
		t.Errorf("the offset of the alive is not carried: delivery %v alive %v", p.known, a.known)
	}
}
