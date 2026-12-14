package recovery

import (
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/oddin-gg/gosdk/internal/producer"
)

// systemLikeClock reads both clocks as the system clock does: its wall reading is a
// time.Time with Go's monotonic reading in it, as time.Now gives. A step of the wall clock
// moves the wall reading, and not the monotonic reading in it, as a real step does.
type systemLikeClock struct {
	mu      sync.Mutex
	base    time.Time
	elapsed time.Duration
	step    time.Duration
}

func newSystemLikeClock() *systemLikeClock { return &systemLikeClock{base: time.Now()} }

// Now reads both clocks into a stamp as the system clock does (stampOf).
func (c *systemLikeClock) Now() Stamp {
	c.mu.Lock()
	defer c.mu.Unlock()
	return stampOf(c.rawLocked(), c.elapsed+time.Hour)
}

// raw is the wall reading as time.Now would give it, the monotonic reading in it.
func (c *systemLikeClock) raw() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rawLocked()
}

func (c *systemLikeClock) rawLocked() time.Time {
	wall := c.base.Add(c.elapsed + c.step)
	// the monotonic reading in it moved by the time that passed alone, not by the step
	(*struct {
		wall uint64
		ext  int64
		loc  *time.Location
	})(unsafe.Pointer(&wall)).ext -= int64(c.step)
	return wall
}

func (c *systemLikeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.elapsed += d
	c.mu.Unlock()
}

func (c *systemLikeClock) stepWall(d time.Duration) {
	c.mu.Lock()
	c.step += d
	c.mu.Unlock()
}

// The clock above is what it says: a wall reading with a monotonic reading in it, which a
// step moves apart.
func TestSystemLikeClock_StepMovesTheWallReadingAndNotTheMonotonicOneInIt(t *testing.T) {
	c := newSystemLikeClock()
	before := c.raw()
	if !strings.Contains(before.String(), "m=") {
		t.Skip("no monotonic reading in time.Now on this platform")
	}
	c.stepWall(time.Hour)
	after := c.raw()
	if got := after.Round(0).Sub(before.Round(0)); got != time.Hour {
		t.Fatalf("wall moved %s, want an hour", got)
	}
	if got := after.Sub(before); got != 0 {
		t.Fatalf("monotonic reading moved %s, want nothing", got)
	}
}

// A producer's clock steadily ahead of the SDK's, a checkpoint placed at the SDK's clock, and
// a forward step of the SDK's wall clock: the resume point stays at the checkpoint, read as
// the wall time it is, not past it by the step the monotonic reading in a time.Time hides.
func TestMachineClock_WallStepOfTheSystemClockMovesNoResumePointPastTheCheckpoint(t *testing.T) {
	f := newFeed(t)
	c := newSystemLikeClock()
	f.m.clock = c
	if !strings.Contains(c.raw().String(), "m=") {
		t.Skip("no monotonic reading in time.Now on this platform")
	}
	const ahead = 30 * time.Second
	alive := func() {
		st := c.Now()
		// the producer's clock runs on with the real time, ahead of the SDK's by ahead
		gen := st.wall.Round(0).Add(-c.step).Add(ahead)
		f.m.alive(pre, gen, aliveMark(gen, st), st, true)
	}
	f.m.sessionOpened(sid(1), all, c.Now(), f.cat.registration())
	f.m.channelReopened(sid(1), f.gen(1))
	f.m.start()
	f.m.connectionUp()
	alive()
	first := f.lastSnapshot(pre)
	f.m.answered(first.requestID, nil)
	f.m.snapshotComplete(sid(1), pre, first.requestID, c.Now())
	// the receipt alone leaves the recovery, and the gap it covers, open: the settlement ends it
	f.m.markerSettled(sid(1), pre, first.requestID)
	if es := finishesOf(f, first.requestID); len(es) != 1 || !es[0].Completed {
		t.Fatalf("the first recovery ended as %+v, want one completed", es)
	}
	c.advance(5 * time.Second)
	alive()
	// a live message, stamped by the producer's clock, ahead of the SDK's: marked at the SDK's
	st := c.Now()
	gen := st.wall.Round(0).Add(ahead)
	f.m.processed(sid(1), f.gen(1), pre, gen, f.m.markOf(pre, gen, st), st, 0)
	cp, _ := f.checkpoint(1, pre)
	f.m.publishResumePoints()
	// with no gap open the resume point has reached the checkpoint, so that the assertion
	// below is about the step and not about a gap that pins the point lower
	if before, _ := f.out.lastPoint(pre); before.Round(0).Before(cp.Round(0)) {
		t.Fatalf("the resume point %s is before the checkpoint %s before the step", before.Round(0), cp.Round(0))
	}

	c.advance(time.Second)
	c.stepWall(time.Hour)
	f.m.publishResumePoints()
	got, _ := f.out.lastPoint(pre)
	if got.Round(0).After(cp.Round(0)) {
		t.Fatalf("the resume point %s is after the checkpoint %s", got.Round(0), cp.Round(0))
	}
}

// A client's start, a time.Time from the client that may carry a monotonic reading, enters
// the machine as wall time only: read as the seed, and told as a start set later.
func TestClientStartEntersTheMachineAsWallTimeOnly(t *testing.T) {
	set := time.Now().Add(-time.Minute)
	if !strings.Contains(set.String(), "m=") {
		t.Skip("no monotonic reading in time.Now on this platform")
	}
	r := newActorRigAs(t, func(pm *producer.Manager, _ *fakeClock) {
		if err := pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, set); err != nil {
			t.Fatal(err)
		}
	})
	if got := r.a.machine.catalog.recoveryFrom(liveID); strings.Contains(got.String(), "m=") || !got.Equal(set.Round(0)) {
		t.Fatalf("the seed read is %v, want %v with no monotonic reading", got, set.Round(0))
	}
	relay := startRelay{clock: r.clock}
	relay.tell(liveID, set)
	if got := relay.pending[0].to; strings.Contains(got.String(), "m=") {
		t.Fatalf("the start told is %v, with a monotonic reading", got)
	}
}
