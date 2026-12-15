package recovery

import (
	"errors"
	"testing"
	"time"
)

// A start the client sets never replaces the boundary of a real loss, in either order with the
// loss: a cold queue loss (a zero), a later disabled-period loss at a time T, a producer learned
// late whose disabled period began at the registration. The request after the full snapshot in
// flight ends is the full snapshot again or starts no later than the loss.

func noLaterThan(t *testing.T, r snapshotRequest, at time.Time, what string) {
	t.Helper()
	if !r.after.IsZero() && r.after.After(at) {
		t.Errorf("%s: the request starts %s, later than the loss at %s", what, fmtTime(r.after), fmtTime(at))
	}
}

// the cold start's full snapshot is lost with its queue, the session takes a message at T, the
// producer is disabled and enabled, and the client sets a start later than T, in each order with
// the disable and enable; the full snapshot in flight then ends.
func TestClientStart_ColdQueueLossThenADisabledPeriodLossThenAStart(t *testing.T) {
	for _, order := range []string{"start after the enable", "start while disabled", "start before the disable"} {
		for _, end := range []string{"refused", "lost queue"} {
			t.Run(order+"/"+end, func(t *testing.T) {
				f := newFeed(t)
				f.open(1, all)
				f.startFeed()
				f.alive(live)
				p := f.lastSnapshot(live)
				f.accept(p)
				f.lost(1)
				f.reopened(1)
				f.alive(live)
				f.advance(time.Second)
				f.live(1, live, 0)
				takenAt := f.now()
				f.advance(time.Second)
				var start time.Time
				setStart := func() {
					f.advance(time.Second)
					start = f.now()
					f.m.rewind(live, start, f.stamp())
				}
				if order == "start before the disable" {
					setStart()
				}
				f.cat.setDisabled(live, true)
				f.advance(time.Second)
				if order == "start while disabled" {
					setStart()
				}
				f.cat.setDisabled(live, false)
				f.advance(time.Second)
				f.alive(live)
				if order == "start after the enable" {
					setStart()
				}
				// the first request out after the full snapshot in flight ends (or the first one
				// out when none is in flight) is the one to look at: its index is the count now
				before := len(f.snapshots(live))
				if tr := f.m.byID[live]; tr.active != nil {
					if end == "refused" {
						f.m.answered(tr.active.requestID, errors.New("503"))
					} else {
						f.accept(f.lastSnapshot(live))
						f.lost(1)
						f.reopened(1)
					}
				}
				n := askedAfterCount(t, f, live, before)
				noLaterThan(t, n, takenAt, order+"/"+end)
				// no full snapshot completed: the retry is one, and the point is the zero time
				if !n.after.IsZero() {
					t.Errorf("%s: the retry starts %s, a full snapshot is still owed", order+"/"+end, fmtTime(n.after))
				}
				if got, ok := f.resume(live); !ok || !got.IsZero() {
					t.Errorf("%s: the point is %s (%v), want the zero time", order+"/"+end, fmtTime(got), ok)
				}
				checkResume(t, f, live, order)
				if got, ok := f.resume(live); ok && got.After(takenAt) && !got.IsZero() {
					t.Errorf("the resume point %s passes the loss at %s", fmtTime(got), fmtTime(takenAt))
				}
			})
		}
	}
}

// a producer the machine learns after a session registered, the session having dropped what it
// sent while disabled, with no initial interval: its first recovery is a full snapshot, and the
// client's later start, before or after the machine learns the producer, never moves it past
// the registration.
func TestClientStart_LearnedLateDisabledPeriodThenAStart(t *testing.T) {
	for _, order := range []string{"start after learning", "start before learning"} {
		for _, end := range []string{"refused", "queue lost"} {
			t.Run(order+"/"+end, func(t *testing.T) {
				f := withSettings(t, func(s *recoverySettings) {})
				f.cat.hidden = map[int]bool{live: true}
				f.m = newMachine(f.cat, f.m.settings, f.out, f.clock, f.m.log, f.m.nextID)
				f.cat.setDisabled(live, true)
				at, registered := f.stamp(), f.cat.registration()
				f.openRegistered(1, all, at, registered)
				f.startFeed()
				f.alive(pre)
				f.complete(f.lastSnapshot(pre), 1)
				f.withAlivesOf(time.Minute, pre)
				f.cat.setDisabled(live, false)
				f.clock.advance(time.Second)
				if order == "start before learning" {
					f.cat.from[live] = f.now().Add(-time.Second)
				}
				f.alive(live)
				p := f.lastSnapshot(live)
				if !p.after.IsZero() && p.after.After(at.wall) {
					t.Fatalf("setup: the first request starts %s, later than the registration", fmtTime(p.after))
				}
				if order == "start after learning" {
					f.m.rewind(live, f.now().Add(-time.Second), f.stamp())
				}
				if end == "refused" {
					f.refuse(p)
				} else {
					f.accept(p)
					f.lost(1)
					f.reopened(1)
				}
				n := askedAfter(t, f, live, p)
				noLaterThan(t, n, at.wall, order+"/"+end)
				// a first recovery that was a full snapshot no session has completed: the retry is
				// one, and the point the zero time (one that began at the client's start is timed)
				if p.after.IsZero() {
					if !n.after.IsZero() {
						t.Errorf("%s: the retry starts %s, a full snapshot is still owed", order+"/"+end, fmtTime(n.after))
					}
					if got, ok := f.resume(live); !ok || !got.IsZero() {
						t.Errorf("%s: the point is %s (%v), want the zero time", order+"/"+end, fmtTime(got), ok)
					}
				}
				checkResume(t, f, live, order)
			})
		}
	}
}
