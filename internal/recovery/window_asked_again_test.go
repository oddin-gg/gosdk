package recovery

import (
	"testing"
	"time"
)

// A gap that began five minutes ago, inside an hour's window, asks again for a recovery that
// began sixty-one minutes ago, before the window: the next request is clamped to the window's
// edge as any start before the window is, not asked from the gap's own start, and the safety
// net judges it at the window's start.
func TestWindowClamp_AGapInsideTheWindowThatAsksAgainForAStartBeforeItIsClamped(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(10 * time.Second)
	tr := f.m.byID[live]
	now := f.now()
	from := now.Add(-5 * time.Minute)
	asked := now.Add(-61 * time.Minute)
	tr.gap = &gap{from: from, asked: starts(nil).with(asked)}
	low := tr.earliestNow(f.stamp()).Add(-time.Hour)
	expect(t, from.Before(low), false, "setup: the gap began inside the window")
	expect(t, asked.Before(low), true, "setup: the asked start has left the window")
	after, judged := f.m.after(tr, f.m.oldestGap(tr))
	expectTime(t, after, low.Add(edgeMargin(tr)), "clamped to the edge: the start it asks again for has left the window")
	expectTime(t, judged, low, "judged at the window's start")
}

// The control: when the start the gap asks again for is still inside the window, the request
// asks from it, as before.
func TestWindowClamp_AGapInsideTheWindowThatAsksAgainForAnInsideStartKeepsIt(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(10 * time.Second)
	tr := f.m.byID[live]
	now := f.now()
	from := now.Add(-5 * time.Minute)
	asked := now.Add(-30 * time.Minute)
	tr.gap = &gap{from: from, asked: starts(nil).with(asked)}
	low := tr.earliestNow(f.stamp()).Add(-time.Hour)
	expect(t, asked.Before(low), false, "setup: the asked start is inside the window")
	after, judged := f.m.after(tr, f.m.oldestGap(tr))
	expectTime(t, after, asked, "from the start it asks again for, still inside the window")
	expectTime(t, judged, after, "judged at the same start")
}
