package recovery

import (
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// What a producer sent while the client had it disabled is recovered once the client enables
// it again. At the disable, every session of the producer remembers where it had got to, its
// disabled start: its start (the checkpoint, or the earlier point it was late from), and an
// open gap keeps its own earlier start. At the enable, every session gets a gap from it, the
// producer is down for being enabled again, and a recovery is asked for from the earliest
// through the ordinary request path; the producer is up when that recovery completes. The
// same rule holds whatever the length of the disable, and for a disable and an enable within
// one tick, which the enable epoch shows.

// withAlivesOf moves the clock second by second, ticking each time, with an alive of the
// given producers every ten seconds of the clock, on the alive channel and in every session's
// queue: the alives of a disabled producer are dropped by the sessions and never reach the
// machine, so a test leaves it out.
func (f *feed) withAlivesOf(total time.Duration, producers ...int) {
	for range int(total / time.Second) {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			for _, p := range producers {
				f.alive(p)
				for _, s := range f.opened {
					f.sessionAlive(s, p)
				}
			}
		}
		f.m.tick()
	}
}

// disabledPeriodFeed is one session receiving both producers, up, the live producer's last
// alive ten seconds back and the session's checkpoint of it past that alive: the point the
// session had got to when the client disables it.
func disabledPeriodFeed(t *testing.T) (*feed, time.Time) {
	t.Helper()
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.clock.advance(2 * time.Second)
	f.live(1, live, 0)
	cp, _ := f.checkpoint(1, live)
	if !cp.After(f.m.byID[live].safePoint) {
		t.Fatal("the checkpoint is not past the last subscribed alive")
	}
	return f, cp
}

// recoverTheDisabledPeriod completes, seen by these sessions, the one recovery of the producer
// asked for since it had asked recoveries, the one of its disabled period, after an alive if
// none has gone out yet.
func (f *feed) recoverTheDisabledPeriod(p, asked int, sessions ...int) {
	f.t.Helper()
	if len(f.snapshots(p)) == asked {
		f.alive(p)
	}
	expectCalls(f.t, f, p, asked+1, "the recovery of the disabled period")
	f.complete(f.lastSnapshot(p), sessions...)
}

// causesSince are the causes of the producer's status changes from the n-th on.
func (f *feed) causesSince(p, n int) []statusCause {
	return causes(f.statusesOf(p)[n:])
}

func TestDisabledPeriod_ShortDisableIsRecoveredFromTheCheckpointAtTheDisable(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	// the producer's messages are dropped by the session meanwhile: nothing reaches the machine
	f.advance(5 * time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "once enabled after a short disable")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery of the disabled period starts")
	expectDown(t, f, live, true, "the live producer enabled again with its recovery in flight")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
	f.live(1, live, 0)
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the recovery of the disabled period completed")
	f.runWithAlives(time.Minute)
	expectCalls(t, f, live, 2, "a minute later")
	expectDown(t, f, live, false, "the live producer a minute later")
}

// A disable longer than the maximum inactivity is recovered the same way: from the checkpoint at
// the disable, not from the last alive before it, and the producer is down for being enabled
// again, not for "no alive for too long". The request waits for an alive since the enable.
func TestDisabledPeriod_LongDisableIsRecoveredFromTheCheckpointAtTheDisableNotFromTheLastAlive(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(2*time.Minute, pre)
	f.cat.setDisabled(live, false)
	told := len(f.statusesOf(live))
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer enabled again after a long disable")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
	expectCalls(t, f, live, 1, "before an alive since the enable")
	f.alive(live)
	expectCalls(t, f, live, 2, "at the first alive since the enable")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery of the disabled period starts")
	if slices.Contains(f.causesSince(live, told), causeAliveIntervalViolation) {
		t.Fatalf("down for no alive after the enable: %v", f.causesSince(live, told))
	}
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the recovery completed")
}

// A disable longer than the producer's stateful recovery window ends as any gap that old: the
// recovery is clamped to the window's start plus the edge margin.
func TestDisabledPeriod_DisableLongerThanTheWindowIsClampedToTheWindow(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(30 * time.Second)
	f.live(1, live, 0)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(90*time.Minute, pre)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
	f.alive(live)
	expectCalls(t, f, live, 2, "once enabled after a disable longer than the window")
	low := f.now().Add(-60 * time.Minute)
	edge := low.Add(edgeMargin(f.m.byID[live]))
	from := f.m.sessions[0].lane(live).gap.from
	expectTime(t, f.lastSnapshot(live).after, edge, "where the recovery starts: the window's start plus the edge margin")
	expectLine(t, f.logs.take(), "WARN Recovery "+strconv.Itoa(f.lastSnapshot(live).requestID)+" of producer 2: the recovery needs to start at "+
		from.UTC().Format(time.RFC3339Nano)+", before the producer's stateful recovery window of 60 minutes;"+
		" asking from "+edge.UTC().Format(time.RFC3339Nano)+", no later than the window's start plus a margin, so "+
		edge.Sub(from).String()+" of what the producer sent is not recovered, "+low.Sub(from).String()+" of it from before the window")
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the recovery completed")
}

// A disable and an enable within one tick are seen by the enable epoch: one gap and one
// recovery, from the checkpoint before the first message handled after the enable, whatever the
// number of toggles.
func TestDisabledPeriod_DisableAndEnableWithinOneTickAskOnceFromTheCheckpointAtTheDisable(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.clock.advance(300 * time.Millisecond)
	for range 3 {
		f.cat.setDisabled(live, true)
		f.cat.setDisabled(live, false)
	}
	f.clock.advance(300 * time.Millisecond)
	// a message the session took after the enable, handled before the next tick
	f.live(1, live, 0)
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "after a disable and an enable within one tick")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery starts")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
	f.advance(time.Second)
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "two ticks later")
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the recovery completed")
	f.runWithAlives(time.Minute)
	expectCalls(t, f, live, 2, "a minute later")
}

// With no message at all between the disable and the enable, the machine cannot tell that
// nothing was dropped: one recovery all the same.
func TestDisabledPeriod_DisableAndEnableWithNoMessageBetweenAskOnce(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.cat.setDisabled(live, true)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "after a disable and an enable with nothing between")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery starts")
	f.complete(f.lastSnapshot(live), 1)
	f.runWithAlives(time.Minute)
	expectCalls(t, f, live, 2, "a minute later")
	expectDown(t, f, live, false, "the live producer")
}

// inFlightAcrossADisable is the live producer with a recovery of a lost channel in flight and
// accepted, and a live message the session took after it was asked for: the checkpoint the
// session has when the client disables the producer.
func inFlightAcrossADisable(t *testing.T) (*feed, snapshotRequest, time.Time) {
	t.Helper()
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	f.clock.advance(time.Second)
	f.live(1, live, 0)
	cp, _ := f.checkpoint(1, live)
	if !cp.After(r.after) {
		t.Fatal("the checkpoint is not past the start of the recovery in flight")
	}
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	return f, r, cp
}

// A recovery in flight across a disable whose messages reached the session is as of its
// request: what the producer sent while it was disabled lies after it. It completes, and the
// producer stays down: the gap of the disabled period, which joined the lane's gap the
// recovery was asked for and so keeps its earlier start, asks for one more recovery, and the
// producer is up when that completes.
func TestDisabledPeriod_EnableWithARecoveryInFlightThatWasNotDroppedAsksOnceMoreAfterIt(t *testing.T) {
	f, r, _ := inFlightAcrossADisable(t)
	f.advance(3 * time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "once enabled, the recovery in flight")
	expectDown(t, f, live, true, "the live producer enabled again")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
	f.snapshotComplete(1, live, r.requestID)
	expect(t, f.inFlight(live) != r.requestID, true, "the first recovery completed")
	expectDown(t, f, live, true, "the live producer once the recovery asked before the disable completed")
	expectCalls(t, f, live, 3, "once the recovery asked before the disable completed")
	expectTime(t, f.lastSnapshot(live).after, r.after, "where the recovery of the disabled period starts: the joined gap's")
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the recovery of the disabled period completed")
	f.runWithAlives(time.Minute)
	expectCalls(t, f, live, 3, "a minute later")
}

// A recovery in flight whose messages the session dropped while the producer was disabled
// left a gap from where it started, by the drop report; at the enable the gap of the disabled
// period joins it, and one recovery from the earlier start covers both.
func TestDisabledPeriod_EnableWithARecoveryInFlightThatWasDroppedAsksOnceFromItsStart(t *testing.T) {
	f, r, _ := inFlightAcrossADisable(t)
	// the session drops the recovery's messages and its snapshot_complete, and reports it
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	f.snapshotComplete(1, live, r.requestID)
	f.advance(3 * time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expectCalls(t, f, live, 3, "once enabled")
	expectTime(t, f.lastSnapshot(live).after, r.after, "where the recovery starts: the dropped one's start")
	expectDown(t, f, live, true, "the live producer enabled again")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the recovery completed")
	f.runWithAlives(time.Minute)
	expectCalls(t, f, live, 3, "a minute later")
}

// Each session gets a gap from its own disabled start, and the request goes from the earliest.
func TestDisabledPeriod_EachSessionGetsItsOwnStartAndTheRequestGoesFromTheEarliest(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	f.clock.advance(500 * time.Millisecond)
	f.live(2, live, 0)
	cp2, _ := f.checkpoint(2, live)
	f.clock.advance(500 * time.Millisecond)
	f.live(1, live, 0)
	cp1, _ := f.checkpoint(1, live)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.advance(3 * time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	for n, want := range map[int]time.Time{1: cp1, 2: cp2} {
		g := f.m.session(sid(n)).lane(live).gap
		if g == nil {
			t.Fatalf("session %d has no gap of the disabled period", n)
		}
		expectTime(t, g.from, want, "the start of the gap of session "+strconv.Itoa(n))
	}
	expectCalls(t, f, live, 2, "once enabled")
	expectTime(t, f.lastSnapshot(live).after, cp2, "where the recovery starts: the earliest")
	f.complete(f.lastSnapshot(live), 1, 2)
	expectDown(t, f, live, false, "the live producer once both sessions completed the recovery")
}

// Closing the feed while the producer is disabled: the resume point is no later than the start
// remembered at the disable, also once a message the session took before the disabling and
// handled after it has moved the checkpoint past it.
func TestDisabledPeriod_FeedClosedWhileDisabledResumesNoLaterThanTheDisabledStart(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.clock.advance(time.Second)
	takenBefore := f.now()
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.processed(1, live, takenBefore, 0)
	f.advance(3 * time.Second)
	// the actor publishes the points after every fact, the close's among them
	f.m.publishResumePoints()
	f.m.beginClosing()
	f.m.publishResumePoints()
	f.close(1)
	point, ok := f.resume(live)
	if !ok {
		t.Fatal("no resume point of the live producer")
	}
	if point.After(cp) {
		t.Fatalf("the resume point %s is after the start remembered at the disable %s", fmtTime(point), fmtTime(cp))
	}
}

// A gap already open at the disable keeps its earlier start: the gap of the disabled period
// joins it, and the recovery asked for once the producer is enabled starts there.
func TestDisabledPeriod_AnEarlierGapOpenAtTheDisableKeepsItsStart(t *testing.T) {
	f, cp0 := disabledPeriodFeed(t)
	f.lost(1)
	// what the lost queue still had handed over is handled after the loss: the checkpoint moves
	// past the gap's start
	f.clock.advance(time.Second)
	f.processed(1, live, f.now(), 0)
	if cp, _ := f.checkpoint(1, live); !cp.After(cp0) {
		t.Fatal("the checkpoint did not move past the gap's start")
	}
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
	f.reopened(1)
	f.alive(live)
	expectCalls(t, f, live, 2, "once the channel is back")
	expectTime(t, f.lastSnapshot(live).after, cp0, "where the recovery starts: the earlier gap's start")
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the recovery completed")
}

// A session that is late at the disable keeps where it was late from, earlier than its
// checkpoint: the gap of the disabled period starts there.
func TestDisabledPeriod_ALateStartAtTheDisableIsKept(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.clock.advance(28 * time.Second)
	f.alive(live)
	// generated after the checkpoint, and taken 25 s later: late
	f.live(1, live, 25*time.Second)
	l := f.m.session(sid(1)).lane(live)
	if !l.lateSet || !l.lateFrom.Equal(cp) || !l.checkpoint.After(cp) {
		t.Fatalf("the lane is not late from the checkpoint before the late message (late %v from %s, checkpoint %s)",
			l.lateSet, fmtTime(l.lateFrom), fmtTime(l.checkpoint))
	}
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "once enabled, the session still late")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery starts: where the session was late from")
}

// Two disables before an enable keep the first one's start, and a second enable asks for
// nothing more.
func TestDisabledPeriod_DisableTwiceKeepsTheFirstStartAndEnableTwiceAsksNothingMore(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.clock.advance(time.Second)
	takenBefore := f.now()
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	// handled after the disable, and a second disable after an enable no tick saw
	f.processed(1, live, takenBefore, 0)
	f.cat.setDisabled(live, false)
	f.cat.setDisabled(live, true)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "once enabled")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery starts: the first disable's start")
	f.complete(f.lastSnapshot(live), 1)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.runWithAlives(time.Minute)
	expectCalls(t, f, live, 2, "after a second enable")
	expectDown(t, f, live, false, "the live producer")
}

// A subscribed alive the session took after the enable, handled before the next tick, moves the
// checkpoint as a message does: the disable it reads first starts no later than where the
// session was.
func TestDisabledPeriod_DisableAndEnableWithinOneTickBeforeASessionAliveAskFromTheCheckpointAtTheDisable(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.cat.setDisabled(live, true)
	f.cat.setDisabled(live, false)
	f.clock.advance(300 * time.Millisecond)
	f.sessionAlive(1, live)
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "after a disable and an enable within one tick")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery starts")
}

// A disable and an enable no reading saw, then the completion of a recovery asked before them:
// the completion reads them first, so the producer is not told up, and the gap of the disabled
// period, which joined the lane's gap, asks for one more recovery at once.
func TestDisabledPeriod_DisableAndEnableUnseenBeforeACompletionKeepTheProducerDown(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	f.clock.advance(time.Second)
	f.live(1, live, 0)
	told := len(f.statusesOf(live))
	f.cat.setDisabled(live, true)
	f.cat.setDisabled(live, false)
	f.snapshotComplete(1, live, r.requestID)
	for _, c := range f.statusesOf(live)[told:] {
		if !c.down {
			t.Fatalf("told up (%s) by a completion of a recovery asked before the disable", c.cause)
		}
	}
	expectCalls(t, f, live, 3, "once the recovery asked before the disable completed")
	expectTime(t, f.lastSnapshot(live).after, r.after, "where the next recovery starts: the joined gap's")
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the disabled period is recovered")
}

// A disable and an enable no reading saw, then a request for another gap: the request reads them
// first, and one recovery covers both.
func TestDisabledPeriod_DisableAndEnableUnseenBeforeARequestAreCoveredByIt(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.lost(1)
	f.cat.setDisabled(live, true)
	f.cat.setDisabled(live, false)
	f.reopened(1)
	expectCalls(t, f, live, 2, "once the channel is back")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery starts")
	f.complete(f.lastSnapshot(live), 1)
	f.runWithAlives(time.Minute)
	expectCalls(t, f, live, 2, "a minute later: one recovery covered the lost queue and the disabled period")
	expectDown(t, f, live, false, "the live producer")
}

// A session opened while the producer is disabled has no disabled start: it misses what the
// producer sent from when it opened, and gets a gap from there at the enable.
func TestDisabledPeriod_SessionOpenedWhileDisabledGetsAGapFromWhereItOpened(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.clock.advance(5 * time.Second)
	f.open(2, all)
	opened, _ := f.checkpoint(2, live)
	f.advance(5 * time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	g := f.m.session(sid(2)).lane(live).gap
	if g == nil {
		t.Fatal("the session opened while the producer was disabled has no gap")
	}
	expectTime(t, g.from, opened, "the start of its gap: where it opened")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery starts: the earliest")
	f.complete(f.lastSnapshot(live), 1, 2)
	expectDown(t, f, live, false, "the live producer")
}

// Before the producer's first recovery completes, a start the client sets replaces the seed,
// but never moves a lane's gap past where the session was when the producer was disabled: what
// the session dropped is missing whatever the start, as for a lost queue.
func TestDisabledPeriod_AStartTheClientSetsLaterKeepsTheDisabledPeriod(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(live)
	first := f.lastSnapshot(live)
	f.clock.advance(time.Second)
	f.live(1, live, 0)
	cp, _ := f.checkpoint(1, live)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.m.rewind(live, f.now(), f.stamp())
	f.complete(first, 1)
	expectCalls(t, f, live, 2, "once the first recovery completed")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery of the disabled period starts, the client's start later")
}

// The readings of a producer before the feed starts remember nothing: the lanes have nothing
// yet, and the start gives them the client's seed, from which the producer disabled before the
// start is asked for once it is enabled. Until its first alive the resume point is a full
// snapshot: the producer's clock is not known yet, and the disable is not placed on it.
func TestDisabledPeriod_ProducerDisabledBeforeTheStartAsksFromTheSeedOnceEnabled(t *testing.T) {
	f := newFeed(t)
	seed := f.now().Add(-time.Hour)
	f.cat.from[live] = seed
	f.open(1, all)
	f.m.tick()
	f.cat.setDisabled(live, true)
	f.m.tick()
	f.startFeed()
	f.alive(pre)
	f.complete(f.lastSnapshot(pre), 1)
	f.runWithAlives(30 * time.Second)
	expectCalls(t, f, live, 0, "while the live producer is disabled")
	if point, ok := f.resume(live); !ok || !point.IsZero() {
		t.Fatalf("the resume point while disabled is %s, want a full snapshot", fmtTime(point))
	}
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.alive(live)
	expectCalls(t, f, live, 1, "once enabled, at its first alive")
	expectTime(t, f.lastSnapshot(live).after, seed, "where it starts: the seed")
	if point, ok := f.resume(live); !ok || !point.Equal(seed) {
		t.Fatalf("the resume point after the first alive is %s, want the seed %s", fmtTime(point), fmtTime(seed))
	}
}

// A producer no session receives has nothing dropped that a session misses: the enable puts it
// down for nothing.
func TestDisabledPeriod_ProducerNoSessionReceivesIsNotPutDownAtTheEnable(t *testing.T) {
	f := newFeed(t)
	f.open(1, types.PrematchOnlyMessageInterest)
	f.startFeed()
	f.alive(pre)
	f.complete(f.lastSnapshot(pre), 1)
	f.alive(live)
	expectDown(t, f, live, false, "the live producer no session receives")
	told := len(f.statusesOf(live))
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expect(t, len(f.statusesOf(live)), told, "status changes of the live producer")
	expectCalls(t, f, live, 0, "recoveries of the live producer")
}

// A reading of the producer's state that fails may come after a disable: while it fails, the
// resume point stays no later than where the session was at it. The next good reading that
// shows no change since the last asks for nothing, and the point moves on.
func TestDisabledPeriod_AnUnreadableStateIsNoChangeOnceReadAgain(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.cat.unreadable = map[int]bool{live: true}
	f.clock.advance(time.Second)
	f.live(1, live, 0)
	f.advance(time.Second)
	if point, ok := f.resume(live); !ok || point.After(cp) {
		t.Fatalf("the resume point while the state cannot be read is %s, after the checkpoint at the failed reading %s",
			fmtTime(point), fmtTime(cp))
	}
	delete(f.cat.unreadable, live)
	f.advance(time.Second)
	expectCalls(t, f, live, 1, "after a reading that failed")
	expectDown(t, f, live, false, "the live producer")
	f.runWithAlives(time.Minute)
	if point, ok := f.resume(live); !ok || !point.After(cp) {
		t.Fatalf("the resume point a minute after the state was read again is %s, not past %s", fmtTime(point), fmtTime(cp))
	}
}

// A reading that fails at the first message after a disable and an enable no reading saw: the
// message moves the checkpoint past what the session dropped, so the lane remembers where it
// was before, and the next good reading asks for the disabled period from there.
func TestDisabledPeriod_AFailedReadingAtTheFirstMessageAfterAnUnseenToggleKeepsTheDisabledStart(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.cat.setDisabled(live, true)
	f.clock.advance(time.Second)
	missing := f.now() // sent while disabled, dropped by the session
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.cat.unreadable = map[int]bool{live: true}
	f.live(1, live, 0)
	if moved, _ := f.checkpoint(1, live); !moved.After(missing) {
		t.Fatal("the message did not move the checkpoint past the dropped one")
	}
	delete(f.cat.unreadable, live)
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "once the state was read again")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery of the disabled period starts")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the recovery completed")
}

// A start the client sets after a disable and an enable that no reading has seen yet: the
// rewind reads them first, so the lane's gap keeps where the session was at the disable.
func TestDisabledPeriod_AStartTheClientSetsBeforeTheDisableAndTheEnableAreReadKeepsTheDisabledPeriod(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(live)
	first := f.lastSnapshot(live)
	f.cat.setDisabled(live, true)
	f.clock.advance(time.Second)
	missing := f.now() // sent while disabled, dropped by the session
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.m.rewind(live, f.now(), f.stamp())
	f.complete(first, 1)
	expectCalls(t, f, live, 2, "once the first recovery completed")
	if after := f.lastSnapshot(live).after; !after.Before(missing) {
		t.Fatalf("the recovery starts at %s, after the message dropped at %s", fmtTime(after), fmtTime(missing))
	}
}

// A reading that fails while the producer is disabled, and a good one after it that shows no
// change: the producer was disabled all along, and the start remembered at the disable stays,
// though a message the session took before the disable has moved the checkpoint past it since.
func TestDisabledPeriod_AFailedReadingWhileDisabledKeepsTheStartOfTheDisable(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.clock.advance(time.Second)
	takenBefore := f.now()
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.cat.unreadable = map[int]bool{live: true}
	f.processed(1, live, takenBefore, 0)
	delete(f.cat.unreadable, live)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "once enabled")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery starts: the start at the disable")
}

// Once the disabled period is recovered, the disabled start holds the resume point back no more:
// a minute of alives later the point published is past it.
func TestDisabledPeriod_TheResumePointMovesOnOnceTheDisabledPeriodIsRecovered(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.advance(3 * time.Second)
	if point, ok := f.resume(live); !ok || point.After(cp) {
		t.Fatalf("the resume point while disabled is %s, after the start at the disable %s", fmtTime(point), fmtTime(cp))
	}
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the disabled period is recovered")
	f.runWithAlives(time.Minute)
	if point, ok := f.resume(live); !ok || !point.After(cp) {
		t.Fatalf("the resume point a minute after the disabled period was recovered is %s, not past the start at the disable %s",
			fmtTime(point), fmtTime(cp))
	}
}

// A session opened while the producer is disabled, before its first recovery, gets a disabled
// start where it opens, the seed: what it drops meanwhile is missing whatever start the client
// sets later, so the enable asks from there, not from that later start.
func TestDisabledPeriod_SessionOpenedWhileDisabledBeforeTheFirstRecoveryKeepsItsSeedAgainstALaterStart(t *testing.T) {
	f := newFeed(t)
	seed := f.now().Add(-time.Hour)
	f.cat.from[live] = seed
	f.open(1, types.PrematchOnlyMessageInterest)
	f.startFeed()
	f.alive(pre)
	f.complete(f.lastSnapshot(pre), 1)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.open(2, all)
	f.clock.advance(time.Second)
	dropped := f.now() // a live message session 2 dropped
	f.advance(time.Second)
	f.m.rewind(live, f.now(), f.stamp())
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.alive(live)
	expectCalls(t, f, live, 1, "once enabled, at its first alive")
	if after := f.lastSnapshot(live).after; after.After(dropped) {
		t.Fatalf("the recovery starts at %s, after the message dropped at %s", fmtTime(after), fmtTime(dropped))
	}
	expectTime(t, f.lastSnapshot(live).after, seed, "where it starts: the seed session 2 opened with")
}

// A producer disabled before the start is read disabled after it: the lanes get their disabled
// starts, the seed, before a start the client sets while it is disabled can move them.
func TestDisabledPeriod_ProducerDisabledBeforeTheStartKeepsTheSeedAgainstALaterStart(t *testing.T) {
	f := newFeed(t)
	seed := f.now().Add(-time.Hour)
	f.cat.from[live] = seed
	f.open(1, all)
	f.m.tick()
	f.cat.setDisabled(live, true)
	f.m.tick()
	f.startFeed()
	f.alive(pre)
	f.complete(f.lastSnapshot(pre), 1)
	f.runWithAlives(15 * time.Second)
	dropped := f.now() // a live message the session dropped
	f.runWithAlives(15 * time.Second)
	f.m.rewind(live, f.now(), f.stamp())
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.alive(live)
	expectCalls(t, f, live, 1, "once enabled, at its first alive")
	if after := f.lastSnapshot(live).after; after.After(dropped) {
		t.Fatalf("the recovery starts at %s, after the message dropped at %s", fmtTime(after), fmtTime(dropped))
	}
	expectTime(t, f.lastSnapshot(live).after, seed, "where it starts: the seed")
}

// A start the client sets while the producer is disabled has no effect on a lane that took
// nothing before the disable: it keeps the seed it had then as its disabled start, and the
// enable asks from that seed, not from the later start. More is repeated than needed; nothing
// is lost.
func TestDisabledPeriod_AStartTheClientSetsWhileDisabledHasNoEffectOnALaneThatTookNothing(t *testing.T) {
	f := newFeed(t)
	seed := f.now().Add(-time.Hour)
	f.cat.from[live] = seed
	f.open(1, all)
	f.startFeed()
	f.alive(live)
	first := f.lastSnapshot(live)
	expectTime(t, first.after, seed, "where the first recovery starts")
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.advance(time.Second)
	f.m.rewind(live, f.now(), f.stamp())
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.complete(first, 1)
	expectCalls(t, f, live, 2, "once the first recovery completed")
	expectTime(t, f.lastSnapshot(live).after, seed, "where the recovery of the disabled period starts: the seed, not the later start")
}

// Enabled again with one session's gap of a reset still open, the producer is down for the
// reset, whichever session comes first: the reset's gap stands until a recovery has reached the
// session.
func TestDisabledPeriod_EnableKeepsTheCauseOfAnotherSessionsResetGap(t *testing.T) {
	f := newNet(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	before := f.calls()
	if f.stale(2, oldAge, 5*time.Minute, f.untilAsked(before)) < 0 {
		t.Fatal("the net did not ask for the reset of session 2")
	}
	f.accept(f.lastSnapshot(pre))
	f.resetDone()
	f.complete(f.lastSnapshot(pre), 1, 2)
	if g := f.m.session(sid(2)).lane(live).gap; g == nil || !g.afterReset {
		t.Fatal("session 2 has no gap of the reset of the live producer")
	}
	if g := f.m.session(sid(1)).lane(live).gap; g != nil {
		t.Fatal("session 1 has a gap of the live producer before the enable")
	}
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expectDown(t, f.feed, live, true, "the live producer enabled again")
	expect(t, f.lastStatus(live).cause, causeSafetyNetReset, "why it is down")
	expect(t, f.lastStatus(live).cause.reason(), types.ProcessingQueueDelayViolationProducerStatusReason, "the reason the client is told")
}

// The client enables the producer right after the tick's reading of it found it disabled, after
// a disable longer than the maximum inactivity: the tick goes by that reading, so no silence is
// judged on the alives from before the disable, and the next reading asks for the disabled
// period from the checkpoint at the disable.
func TestDisabledPeriod_AnEnableRightAfterTheTicksReadingIsNoSilence(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(2*time.Minute, pre)
	told := len(f.statusesOf(live))
	f.cat.flipAfterNextStateRead(live)
	f.advance(time.Second)
	f.advance(time.Second)
	f.alive(live)
	expectCalls(t, f, live, 2, "at the first alive since the enable")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery of the disabled period starts")
	if slices.Contains(f.causesSince(live, told), causeAliveIntervalViolation) {
		t.Fatalf("down for no alive after the enable: %v", f.causesSince(live, told))
	}
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
}

// The client enables the producer right after a completion's reading of it found it disabled:
// the completion does not tell the producer up before the disabled period is recovered.
func TestDisabledPeriod_AnEnableRightAfterACompletionsReadingIsNotToldUp(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	f.clock.advance(time.Second)
	f.live(1, live, 0)
	cp, _ := f.checkpoint(1, live)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	told := len(f.statusesOf(live))
	f.cat.flipAfterNextStateRead(live)
	f.snapshotComplete(1, live, r.requestID)
	for _, c := range f.statusesOf(live)[told:] {
		if !c.down {
			t.Fatalf("told up (%s) by a completion read with the producer disabled, enabled since", c.cause)
		}
	}
	expectCalls(t, f, live, 3, "at the completion, whose bring-up read the enable")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery of the disabled period starts")
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the disabled period is recovered")
}

// A producer disabled before the start, whose state cannot be read at the first readings after
// it: a start the client sets meanwhile moves no lane past the seed, as the failed reading of
// that start remembers where each lane is, and the enable asks from the seed.
func TestDisabledPeriod_AFailedFirstReadingAfterTheStartKeepsTheSeedAgainstALaterStart(t *testing.T) {
	f := newFeed(t)
	seed := f.now().Add(-time.Hour)
	f.cat.from[live] = seed
	f.open(1, all)
	f.cat.setDisabled(live, true)
	f.cat.unreadable = map[int]bool{live: true}
	f.startFeed()
	f.alive(pre)
	f.complete(f.lastSnapshot(pre), 1)
	f.clock.advance(15 * time.Second)
	dropped := f.now() // a live message the session dropped
	f.clock.advance(15 * time.Second)
	f.m.rewind(live, f.now(), f.stamp())
	delete(f.cat.unreadable, live)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.alive(live)
	expectCalls(t, f, live, 1, "once enabled, at its first alive")
	if after := f.lastSnapshot(live).after; after.After(dropped) {
		t.Fatalf("the recovery starts at %s, after the message dropped at %s", fmtTime(after), fmtTime(dropped))
	}
	expectTime(t, f.lastSnapshot(live).after, seed, "where it starts: the seed")
}

// The client enables the producer right after a request's reading of it found it disabled: no
// recovery goes out on that reading, and the next reading, which acts on the enable, asks once
// for the lost queue and the disabled period together.
func TestDisabledPeriod_AnEnableRightAfterARequestsReadingAsksOnceForBoth(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.lost(1)
	f.cat.flipAfterNextStateRead(live)
	f.reopened(1)
	expectCalls(t, f, live, 1, "at the reading that found the producer disabled")
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "once the enable is read")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery starts")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
	f.complete(f.lastSnapshot(live), 1)
	f.runWithAlives(time.Minute)
	expectCalls(t, f, live, 2, "a minute later: one recovery covered the lost queue and the disabled period")
	expectDown(t, f, live, false, "the live producer")
}

// A completion whose reading of the producer's state fails does not tell the producer up: that
// reading may come after a disable. The next tick whose reading shows no change brings it up,
// nothing being missing.
func TestDisabledPeriod_ACompletionWhoseReadingFailsIsUpAtTheNextGoodReading(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	r := f.lastSnapshot(live)
	told := len(f.statusesOf(live))
	f.cat.unreadable = map[int]bool{live: true}
	f.complete(r, 1)
	for _, c := range f.statusesOf(live)[told:] {
		if !c.down {
			t.Fatalf("told up (%s) on a reading of the state that failed", c.cause)
		}
	}
	delete(f.cat.unreadable, live)
	f.advance(time.Second)
	expectDown(t, f, live, false, "the live producer at the tick after a good reading")
	expectCalls(t, f, live, 2, "after the good reading")
}

// After a disable longer than the maximum inactivity, the first alive since the enable asks for
// the disabled period, and a tick runs before the session handles an alive of its own: the
// session is not silent for the alives it dropped while the producer was disabled, so the tick
// finds it on time, and its first sample opens no gap of a processing delay beside the one of
// the disabled period. That recovery brings the producer up.
func TestDisabledPeriod_ATickBeforeTheSessionsFirstAliveAfterALongDisableFindsItOnTime(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(2*time.Minute, pre)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.alive(live)
	expectCalls(t, f, live, 2, "at the first alive since the enable")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery of the disabled period starts")
	f.advance(time.Second)
	if l := f.m.session(sid(1)).lane(live); l.lateSet || l.late {
		t.Fatalf("the session is late (start set %v, late %v) before it took anything since the enable", l.lateSet, l.late)
	}
	f.sessionAlive(1, live)
	f.advance(time.Second)
	f.complete(f.lastSnapshot(live), 1)
	f.runWithAlives(time.Minute)
	expectCalls(t, f, live, 2, "a minute later: the recovery of the disabled period covered the session")
	expectDown(t, f, live, false, "the live producer")
}

// A session late at the disable keeps its late start through a long disable: measured from the
// enable, its silence no longer says it is late, but where it was late from stays and is asked for.
func TestDisabledPeriod_ALateStartSetBeforeALongDisableIsKept(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.clock.advance(28 * time.Second)
	f.alive(live)
	f.live(1, live, 25*time.Second)
	if l := f.m.session(sid(1)).lane(live); !l.lateSet || !l.lateFrom.Equal(cp) {
		t.Fatal("the lane is not late from the checkpoint before the late message")
	}
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(2*time.Minute, pre)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.alive(live)
	f.advance(time.Second)
	expectCalls(t, f, live, 2, "at the first alive since the enable")
	expectTime(t, f.lastSnapshot(live).after, cp, "where the recovery starts: where the session was late from")
}

// lateThroughADisable is the disabled-period feed with the session found late, genuinely, from
// its checkpoint cp, then the live producer disabled and enabled again: the recovery of the
// disabled period is asked for and returned, the one before it counted in asked.
func lateThroughADisable(t *testing.T) (f *feed, cp time.Time, asked int, r snapshotRequest) {
	t.Helper()
	f, cp = disabledPeriodFeed(t)
	f.clock.advance(28 * time.Second)
	f.alive(live)
	// generated after the checkpoint, and taken 25 s later: late, with no replay in its wait
	f.live(1, live, 25*time.Second)
	if l := f.m.session(sid(1)).lane(live); !l.lateSet || !l.genuine || !l.lateFrom.Equal(cp) {
		t.Fatal("the lane is not genuinely late from the checkpoint before the late message")
	}
	asked = len(f.snapshots(live))
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expectCalls(t, f, live, asked+1, "once enabled")
	return f, cp, asked, f.lastSnapshot(live)
}

// A session's genuine late start kept through a disable joins the gap the enable opens: the
// earlier start wins, one recovery from it covers both, and it counts as the producer's
// recovery of what lateness may have dropped. On time after it, the session asks for nothing
// more. Kept beside the gap, the late start was asked for again by a second recovery from the
// same start, ten seconds after the first completed.
func TestDisabledPeriod_AGenuineLateStartKeptThroughADisableJoinsTheEnablesGap(t *testing.T) {
	f, cp, asked, r := lateThroughADisable(t)
	expectTime(t, r.after, cp, "where the recovery starts: where the session was late from")
	f.complete(r, 1)
	for range 6 {
		f.clock.advance(10 * time.Second)
		f.alive(live)
		f.live(1, live, 0)
		f.m.tick()
	}
	expectCalls(t, f, live, asked+1, "a minute on, the session on time: the one recovery covered the late start")
	expectDown(t, f, live, false, "the live producer")
}

// A session late after the enable takes a new late start, as any: the recovery of the disabled
// period covered the one kept through the disable, and counted as the producer's delay
// recovery, so the new one's recovery waits for delayRecoveryEvery from it once the session is
// on time, and starts where the session was found late after the enable.
func TestDisabledPeriod_ALaneStillLateAfterTheEnableKeepsANewLateStartAndWaitsForTheInterval(t *testing.T) {
	f, cp, asked, r := lateThroughADisable(t)
	sentAt := f.m.mono()
	f.clock.advance(time.Second)
	f.alive(live)
	newLate, _ := f.checkpoint(1, live)
	f.live(1, live, 25*time.Second)
	if l := f.m.session(sid(1)).lane(live); !l.lateSet || !newLate.After(cp) {
		t.Fatalf("the lane is not late again after the enable from its checkpoint %s", fmtTime(newLate))
	}
	f.complete(r, 1)
	expectCalls(t, f, live, asked+1, "once the recovery of the disabled period completed")
	notBefore := sentAt + delayRecoveryEvery*f.m.settings.maxInactivity
	for f.m.mono() < notBefore-time.Second {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(live)
			f.live(1, live, 0)
		}
		f.m.tick()
		expectCalls(t, f, live, asked+1, "on time again before the interval from the recovery of the disabled period")
	}
	expectDown(t, f, live, true, "the live producer, the new late start kept")
	for range 15 {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(live)
			f.live(1, live, 0)
		}
		f.m.tick()
	}
	expectCalls(t, f, live, asked+2, "once the interval is up")
	// the new late start is newLate; the recovery of the disabled period, asked from cp, was in
	// flight while the lane turned late and may have lost what it sent to the queue's limit with the
	// rest of the backlog, so the delay recovery asks from no later than it did (gap.start)
	expectTime(t, f.lastSnapshot(live).after, cp, "the delay recovery's start: no later than the recovery the late lane may have lost")
}

// A session registers while the producer, recovered before, has no other session; its open is
// queued behind an alive. The client disables the producer, the session drops a live message,
// and the client enables it again, all before the alive is handled: that alive reads the enable
// with no lane to give a gap to. The session's lane, made after it, is judged by the reading
// taken at the registration: the epoch has moved since, so the lane gets a gap from where it
// opened, and the dropped message is asked for.
func TestDisabledPeriod_ASessionWhoseOpenIsHandledAfterAnEnableAlreadyReadGetsAGap(t *testing.T) {
	for _, disabledAtRegistration := range []bool{false, true} {
		t.Run("disabled at the registration "+strconv.FormatBool(disabledAtRegistration), func(t *testing.T) {
			f := upWith(t, all)
			f.runWithAlives(30 * time.Second)
			f.close(1)
			if disabledAtRegistration {
				f.cat.setDisabled(live, true)
				f.advance(time.Second)
			}
			at, registered := f.stamp(), f.cat.registration()
			f.cat.setDisabled(live, true)
			f.clock.advance(time.Second)
			dropped := f.now() // a live message the new session dropped
			f.cat.setDisabled(live, false)
			f.clock.advance(time.Second)
			asked := len(f.snapshots(live))
			f.alive(live)
			expectCalls(t, f, live, asked, "at the alive that read the enable with no session receiving the producer")
			f.openRegistered(2, all, at, registered)
			f.alive(live)
			expectCalls(t, f, live, asked+1, "once the session's open is handled")
			if after := f.lastSnapshot(live).after; after.After(dropped) {
				t.Fatalf("the recovery starts at %s, after the message dropped at %s", fmtTime(after), fmtTime(dropped))
			}
			expectDown(t, f, live, true, "the live producer with the session's gap open")
			expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
			f.complete(f.lastSnapshot(live), 2)
			expectDown(t, f, live, false, "the live producer once the session's gap is recovered")
		})
	}
}

// A session whose registration and open read the same epoch, the producer enabled, gets no gap:
// nothing changed in between that it could have dropped.
func TestDisabledPeriod_ASessionOpenedWithNoToggleSinceItsRegistrationGetsNoGap(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.complete(f.lastSnapshot(live), 1)
	asked := len(f.snapshots(live))
	at, registered := f.stamp(), f.cat.registration()
	f.clock.advance(time.Second)
	f.openRegistered(2, all, at, registered)
	f.runWithAlives(time.Minute)
	expectCalls(t, f, live, asked, "a minute after the session opened")
	if g := f.m.session(sid(2)).lane(live).gap; g != nil {
		t.Fatal("the session has a gap of the live producer")
	}
	expectDown(t, f, live, false, "the live producer")
}

// As above, but the machine's reading at the open fails: the last good reading, which acted on
// the enable with no lane there, says the epoch moved since the registration with the producer
// enabled, so the lane gets its gap now; the next good reading shows no change, and would
// forget a disabled start remembered for the failed one.
func TestDisabledPeriod_ASessionWhoseOpenReadsNothingAfterAnEnableAlreadyReadGetsAGap(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.close(1)
	at, registered := f.stamp(), f.cat.registration()
	f.cat.setDisabled(live, true)
	f.clock.advance(time.Second)
	dropped := f.now() // a live message the new session dropped
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	asked := len(f.snapshots(live))
	f.alive(live)
	f.cat.unreadable = map[int]bool{live: true}
	f.openRegistered(2, all, at, registered)
	delete(f.cat.unreadable, live)
	f.advance(time.Second)
	f.alive(live)
	expectCalls(t, f, live, asked+1, "once the session's open is handled and the state read again")
	if after := f.lastSnapshot(live).after; after.After(dropped) {
		t.Fatalf("the recovery starts at %s, after the message dropped at %s", fmtTime(after), fmtTime(dropped))
	}
	f.complete(f.lastSnapshot(live), 2)
	expectDown(t, f, live, false, "the live producer once the session's gap is recovered")
}

// The net asked for a recovery of each producer of a late session, and the client disables the
// live producer and enables it again before the API accepts the last of them, with no reading in
// between: the final acceptance reads the enable first, and the gap of the disabled period,
// which the net's recovery in flight does not cover, vetoes the reset as any open gap does.
func TestDisabledPeriod_AnEnableUnreadAtTheNetsLastAcceptanceVetoesTheReset(t *testing.T) {
	f := upNet(t, all)
	before := f.calls()
	if f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before)) < 0 {
		t.Fatal("the net did not ask for the recoveries of its reset")
	}
	preReq, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
	f.accept(liveReq)
	f.cat.setDisabled(live, true)
	f.cat.setDisabled(live, false)
	f.accept(preReq)
	expect(t, len(f.out.resets), 0, "resets asked for at the last acceptance")
	expectDown(t, f.feed, live, true, "the live producer enabled again")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
}

// A session whose registration has no reading of a producer, one the catalog did not have as the
// session registered, is judged by the machine's reading at the open alone. The producer reads
// enabled: nothing since the registration is owed, whatever its enable epoch, which is no change
// from a reading that was never taken. It reads disabled: the lane's start is its disabled start,
// and the enable asks from there.
func TestDisabledPeriod_ASessionWithNoReadingOfAProducerAtItsRegistrationGoesByTheMachinesReading(t *testing.T) {
	// up is the live producer, recovered, disabled and enabled once and recovered again: its
	// enable epoch is past the first
	up := func(t *testing.T) *feed {
		t.Helper()
		f := upWith(t, all)
		f.runWithAlives(30 * time.Second)
		f.cat.setDisabled(live, true)
		f.advance(time.Second)
		f.cat.setDisabled(live, false)
		f.advance(time.Second)
		f.complete(f.lastSnapshot(live), 1)
		expectDown(t, f, live, false, "the live producer once its disabled period is recovered")
		if f.cat.epochs[live] == 0 {
			t.Fatal("the live producer's enable epoch is the first")
		}
		return f
	}
	t.Run("enabled", func(t *testing.T) {
		f := up(t)
		asked, told := len(f.snapshots(live)), len(f.statusesOf(live))
		at, registered := f.stamp(), f.cat.registration()
		delete(registered, live)
		f.clock.advance(time.Second)
		f.openRegistered(2, all, at, registered)
		if g := f.m.session(sid(2)).lane(live).gap; g != nil {
			t.Fatal("the session has a gap of the live producer")
		}
		expect(t, len(f.statusesOf(live)), told, "the live producer's status changes at the open")
		f.runWithAlives(time.Minute)
		expectCalls(t, f, live, asked, "a minute after the session opened")
		expectDown(t, f, live, false, "the live producer")
	})
	t.Run("disabled", func(t *testing.T) {
		f := up(t)
		f.cat.setDisabled(live, true)
		f.advance(time.Second)
		at, registered := f.stamp(), f.cat.registration()
		delete(registered, live)
		f.clock.advance(time.Second)
		f.openRegistered(2, all, at, registered)
		f.advance(time.Second)
		f.cat.setDisabled(live, false)
		asked := len(f.snapshots(live))
		f.advance(time.Second)
		f.recoverTheDisabledPeriod(live, asked, 1, 2)
		if after := f.lastSnapshot(live).after; after.After(at.wall) {
			t.Fatalf("the recovery starts at %s, after the session opened at %s", fmtTime(after), fmtTime(at.wall))
		}
		expectDown(t, f, live, false, "the live producer once its disabled period is recovered")
	})
}

// A session's queue is lost while the client has the live producer disabled: the lane gets its
// gap, and the producer, disabled, is not told down for it. The client enables it, and an alive
// reaches the machine before the next tick: the alive reads the enable before it tells the
// status of the gaps, and the producer is told down once, for the cause the gaps give it (it was
// enabled again, which the gap of the disabled period joined), not first for the lost queue and
// then for the enable.
func TestDisabledPeriod_TheFirstAliveAfterAnEnableTellsTheProducerDownOnce(t *testing.T) {
	f, _ := disabledPeriodFeed(t)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.lost(1)
	f.reopened(1)
	expectDown(t, f, live, false, "the live producer, disabled, with the session's queue lost")
	f.cat.setDisabled(live, false)
	told, asked := len(f.statusesOf(live)), len(f.snapshots(live))
	f.clock.advance(time.Second)
	f.alive(live)
	var downs []statusCause
	for _, c := range f.statusesOf(live)[told:] {
		if c.public && c.down {
			downs = append(downs, c.cause)
		}
	}
	if !slices.Equal(downs, []statusCause{causeEnabledAgain}) {
		t.Fatalf("the live producer was told down at the first alive after the enable for %v, want once for %v", downs, causeEnabledAgain)
	}
	f.recoverTheDisabledPeriod(live, asked, 1)
	expectDown(t, f, live, false, "the live producer once its gap is recovered")
}

// The prematch producer's stale samples have the net about to ask for the recoveries of a
// late session's reset, and the client disables the live producer, which the session receives
// too, and enables it again just before the sample that triggers it, with no reading in between.
// The net reads the enable of every producer it would ask for before it decides: the gap of the
// disabled period is open, so the live producer's own recovery goes first, as for any open gap,
// and the net asks nothing and does not back off for it. Its reset comes once that recovery
// completed and the session is still late.
func TestDisabledPeriod_AnEnableUnreadAtTheNetsTriggerHoldsTheNetBack(t *testing.T) {
	probe := upNet(t, all)
	second := probe.stale(1, oldAge, 5*time.Minute, probe.untilAsked(probe.calls()))
	if second < 0 {
		t.Fatal("the net did not ask for the recoveries of its reset")
	}
	f := upNet(t, all)
	f.stale(1, oldAge, time.Duration(second-1)*time.Second, func() bool { return false })
	preAsked, liveAsked := len(f.snapshots(pre)), len(f.snapshots(live))
	// the second the net triggers at, by hand: the toggle lands after the alives and before the
	// stale sample
	f.clock.advance(time.Second)
	if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
		f.aliveBoth()
	}
	f.cat.setDisabled(live, true)
	f.cat.setDisabled(live, false)
	at := f.now().Add(-oldAge)
	f.m.processed(sid(1), f.gen(1), pre, at, at, f.stamp(), 0)
	if f.m.session(sid(1)).pending != nil {
		t.Fatal("the net staged its reset with the gap of the live producer's disabled period open")
	}
	expectCalls(t, f.feed, pre, preAsked, "at the sample after the unread enable")
	expectDown(t, f.feed, live, true, "the live producer enabled again")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "why it is down")
	f.m.tick()
	f.recoverTheDisabledPeriod(live, liveAsked, 1)
	before := f.calls()
	if f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before)) < 0 {
		t.Fatal("the net did not ask for the recoveries of its reset once the disabled period was recovered")
	}
	f.accept(f.lastSnapshot(pre))
	f.accept(f.lastSnapshot(live))
	expect(t, len(f.out.resets), 1, "resets asked for once the net's recoveries were accepted")
}

// lateFeed is a feed whose catalog has the live producer but had not activated it when the
// machine was made: the machine learns it from the first fact about it, an alive say, and the
// sessions already open get their lanes of it then. The first recovery of a producer that has
// not recovered starts an initial snapshot interval of five minutes back.
func lateFeed(t *testing.T) *feed {
	t.Helper()
	f := withSettings(t, func(s *recoverySettings) { s.initialSnapshot = 5 * time.Minute })
	f.cat.hidden = map[int]bool{live: true}
	f.m = newMachine(f.cat, f.m.settings, f.out, f.clock, f.m.log, f.m.nextID)
	return f
}

// A session registers while the machine has no track of the live producer, and the producer
// is disabled at the registration, or toggled since. The session drops what the producer sends
// while it is disabled, and none of that reaches the machine. Ten minutes later the client has
// it enabled, and its first alive has the machine learn it: the session's new lane starts where
// the session registered, not five minutes back from now, so the first recovery asks for what
// the session dropped. A producer the registration has no reading of may have been disabled
// since, and starts there too. One enabled all along at both readings was dropped by nobody: its
// lane keeps the seed, five minutes back, and the session is not asked from its registration for
// a producer the machine learns late.
func TestDisabledPeriod_AProducerLearnedAfterTheRegistrationStartsNoLaterThanTheRegistration(t *testing.T) {
	for _, c := range []struct {
		name string
		// before is what the client does before the registration, between is after it, while the
		// session drops what the producer sends
		before, between func(f *feed)
		// noReading leaves the producer out of the registration's readings
		noReading bool
		// fromRegistration says the lane starts where the session registered, not at the seed
		fromRegistration bool
	}{
		{"disabled at the registration", func(f *feed) { f.cat.setDisabled(live, true) }, nil, false, true},
		{"toggled since the registration", nil, func(f *feed) {
			f.cat.setDisabled(live, true)
			f.clock.advance(time.Minute)
			f.cat.setDisabled(live, false)
		}, false, true},
		{"no reading at the registration", func(f *feed) { f.cat.setDisabled(live, true) }, nil, true, true},
		{"enabled all along", nil, nil, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := lateFeed(t)
			if c.before != nil {
				c.before(f)
			}
			at, registered := f.stamp(), f.cat.registration()
			if c.noReading {
				delete(registered, live)
			}
			f.openRegistered(1, all, at, registered)
			f.startFeed()
			f.alive(pre)
			f.complete(f.lastSnapshot(pre), 1)
			if f.m.byID[live] != nil {
				t.Fatal("the machine tracks the live producer before a fact about it")
			}
			f.withAlivesOf(time.Minute, pre)
			if c.between != nil {
				c.between(f)
			}
			f.withAlivesOf(9*time.Minute, pre)
			f.cat.setDisabled(live, false)
			f.clock.advance(time.Second)
			f.alive(live)
			expectCalls(t, f, live, 1, "at the live producer's first alive")
			want := f.now().Add(-5 * time.Minute)
			if c.fromRegistration {
				want = at.wall
			}
			expectTime(t, f.lastSnapshot(live).after, want, "where the first recovery of the live producer starts")
			f.complete(f.lastSnapshot(live), 1)
			expectDown(t, f, live, false, "the live producer once its first recovery completed")
		})
	}
}

// As above, the producer disabled at the registration, but the machine learns it from a message
// the session took just before the client disabled it again, handled after that: the reading at
// the new track finds it disabled, so the lane's disabled start is where the session registered,
// and the enable asks from there, though the message moved the checkpoint on.
func TestDisabledPeriod_AProducerLearnedWhileDisabledKeepsTheRegistrationAsItsDisabledStart(t *testing.T) {
	f := lateFeed(t)
	f.cat.setDisabled(live, true)
	at, registered := f.stamp(), f.cat.registration()
	f.openRegistered(1, all, at, registered)
	f.startFeed()
	f.alive(pre)
	f.complete(f.lastSnapshot(pre), 1)
	f.withAlivesOf(8*time.Minute, pre)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	taken := f.now()
	f.cat.setDisabled(live, true)
	f.processed(1, live, taken, 0)
	if f.m.byID[live] == nil {
		t.Fatal("the machine did not learn the live producer from the message")
	}
	f.withAlivesOf(5*time.Minute, pre)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.alive(live)
	expectCalls(t, f, live, 1, "at the live producer's first alive since the enable")
	expectTime(t, f.lastSnapshot(live).after, at.wall, "where the recovery starts: where the session registered")
}

// Before the live producer's first recovery completes, the client sets a start a little ahead
// of its clock, which the setter allows, while the session has taken nothing. The lanes take the
// start capped at the producer's now as the client set it, not as the machine handles it: what
// the producer sends after the client set it the client cannot have had. So a message sent
// after that and dropped while the client has the producer disabled is asked for at the enable:
// one the client disables right after the reading of its state that the start takes, before the
// lanes move, and one still in the session's queue when the client disables the producer later.
func TestDisabledPeriod_AStartTheClientSetsAheadIsCappedAtTheProducersNowAsItWasSet(t *testing.T) {
	for _, c := range []struct {
		name string
		// handle hands the machine the start set at set, ahead of the producer's clock; it
		// returns when the message the session drops was sent
		handle func(f *feed, set Stamp) time.Time
	}{
		{"disabled right after the start's reading", func(f *feed, set Stamp) time.Time {
			var dropped time.Time
			f.cat.afterNextStateRead(live, func() {
				f.cat.setDisabled(live, true)
				f.clock.advance(time.Second)
				dropped = f.now() // sent and dropped before the lanes move
				f.clock.advance(time.Second)
			})
			f.m.rewind(live, set.wall.Add(50*time.Second), set)
			return dropped
		}},
		{"disabled later, the message still queued", func(f *feed, set Stamp) time.Time {
			f.clock.advance(3 * time.Second)
			queued := f.now() // sent after the start was set, still in the session's queue
			f.clock.advance(2 * time.Second)
			f.m.rewind(live, set.wall.Add(50*time.Second), set)
			f.cat.setDisabled(live, true)
			f.advance(time.Second)
			return queued
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFeed(t)
			f.cat.from[live] = f.now().Add(-time.Hour)
			f.open(1, all)
			f.startFeed()
			f.alive(live)
			first := f.lastSnapshot(live)
			f.clock.advance(time.Second)
			dropped := c.handle(f, f.stamp())
			f.advance(time.Second)
			f.cat.setDisabled(live, false)
			f.advance(time.Second)
			f.complete(first, 1)
			f.alive(live)
			expectCalls(t, f, live, 2, "once the first recovery completed and the producer is enabled again")
			if after := f.lastSnapshot(live).after; after.After(dropped) {
				t.Fatalf("the recovery starts at %s, after the message sent at %s and dropped", fmtTime(after), fmtTime(dropped))
			}
		})
	}
}

// aliveBehind is a subscribed alive of a producer whose clock runs lag behind the SDK's,
// generated now by that clock, as the alive channel sees it.
func (f *feed) aliveBehind(p int, lag time.Duration) {
	at := f.now().Add(-lag)
	f.m.alive(p, at, at, f.stamp(), true)
}

// The clock of the live producer runs one or two minutes behind the SDK's. A session registers
// with it disabled while the machine has no track of it, and drops what it sends from then on,
// stamped by its clock. The machine learns it with no alive of it yet, at its first alive ten
// minutes later or from a message the session took while the client had it enabled for a moment,
// and places the registration at the SDK's clock; the initial snapshot interval is five minutes.
// The producer's first alive gives its clock, and the first recovery starts no later than the
// producer's time at the registration, so what the session dropped in the first minutes after it
// is asked for. The checkpoint a message the session took moved keeps the message's time.
func TestDisabledPeriod_AProducerLearnedLateWithItsClockBehindStartsNoLaterThanItsTimeAtTheRegistration(t *testing.T) {
	for _, lag := range []time.Duration{time.Minute, 2 * time.Minute} {
		for _, c := range []struct {
			name string
			// learn has the machine learn the producer, disabled since the registration, and
			// enables it; the alive that follows is its first. It returns the time of a message
			// the session took, by the producer's clock, the zero time for none
			learn func(f *feed, lag time.Duration) time.Time
		}{
			{"at its first alive", func(f *feed, _ time.Duration) time.Time {
				f.withAlivesOf(10*time.Minute, pre)
				f.cat.setDisabled(live, false)
				f.clock.advance(time.Second)
				return time.Time{}
			}},
			{"from a message while disabled", func(f *feed, lag time.Duration) time.Time {
				f.withAlivesOf(4*time.Minute, pre)
				f.cat.setDisabled(live, false)
				f.clock.advance(time.Second)
				taken := f.now().Add(-lag)
				f.cat.setDisabled(live, true)
				f.processed(1, live, taken, 0)
				if f.m.byID[live] == nil {
					t.Fatal("the machine did not learn the live producer from the message")
				}
				f.withAlivesOf(6*time.Minute, pre)
				f.cat.setDisabled(live, false)
				f.clock.advance(time.Second)
				return taken
			}},
		} {
			t.Run(fmt.Sprintf("%s behind, learned %s", lag, c.name), func(t *testing.T) {
				f := lateFeed(t)
				f.cat.setDisabled(live, true)
				at, registered := f.stamp(), f.cat.registration()
				f.openRegistered(1, all, at, registered)
				f.startFeed()
				f.alive(pre)
				f.complete(f.lastSnapshot(pre), 1)
				taken := c.learn(f, lag)
				f.aliveBehind(live, lag)
				expectCalls(t, f, live, 1, "at the live producer's first alive")
				// sent just after the registration by the producer's clock, and dropped
				dropped := at.wall.Add(-lag + time.Second)
				if after := f.lastSnapshot(live).after; after.After(dropped) {
					t.Fatalf("the recovery starts at %s, after the message sent at %s by the producer's clock and dropped",
						fmtTime(after), fmtTime(dropped))
				}
				expectTime(t, f.lastSnapshot(live).after, at.wall.Add(-lag), "where the recovery starts: the producer's time at the registration")
				if !taken.IsZero() {
					// the message's own time, after every point placed at the SDK's clock
					checkpoint, _ := f.checkpoint(1, live)
					expectTime(t, checkpoint, taken, "the checkpoint the message the session took moved")
				}
			})
		}
	}
}

// As above, the live producer's clock one or two minutes behind and the initial snapshot interval
// five minutes, but the machine tracks it from the start. Before any alive of it, the client sets
// a start a little ahead, which the lanes take capped at the SDK's clock as the client set it,
// and then disables the producer, whose messages the session drops. The producer's first alive,
// ten minutes later at the enable, gives its clock, and the recovery starts no later than the
// producer's time as the client set the start: what it sent after that the client cannot have had.
func TestDisabledPeriod_AStartTheClientSetsBeforeTheProducersClockIsKnownIsCappedAtItsTimeAsItWasSet(t *testing.T) {
	for _, lag := range []time.Duration{time.Minute, 2 * time.Minute} {
		t.Run(fmt.Sprintf("%s behind", lag), func(t *testing.T) {
			f := withSettings(t, func(s *recoverySettings) { s.initialSnapshot = 5 * time.Minute })
			f.open(1, all)
			f.startFeed()
			f.alive(pre)
			f.complete(f.lastSnapshot(pre), 1)
			f.clock.advance(time.Second)
			set := f.stamp()
			f.m.rewind(live, set.wall.Add(50*time.Second), set)
			f.cat.setDisabled(live, true)
			f.advance(time.Second)
			// sent after the start was set by the producer's clock, and dropped
			dropped := set.wall.Add(-lag + 2*time.Second)
			f.withAlivesOf(10*time.Minute, pre)
			f.cat.setDisabled(live, false)
			f.clock.advance(time.Second)
			f.aliveBehind(live, lag)
			expectCalls(t, f, live, 1, "at the live producer's first alive")
			if after := f.lastSnapshot(live).after; after.After(dropped) {
				t.Fatalf("the recovery starts at %s, after the message sent at %s by the producer's clock and dropped",
					fmtTime(after), fmtTime(dropped))
			}
			expectTime(t, f.lastSnapshot(live).after, set.wall.Add(-lag), "where the recovery starts: the producer's time as the client set the start")
		})
	}
}

// The client's start is the first fact about the live producer: the machine learns it from the
// start, which the client set a little ahead, and its lanes take it capped at the producer's now
// as the client set it, not as the machine handles the start. The session registered with the
// producer enabled, and it stays so until the start is handled: the lane keeps the start. A
// message the producer sent after the client set the start, still in the session's queue when
// the client disables the producer, is dropped, and the enable asks for it, also with the
// producer's clock two minutes behind the SDK's.
func TestDisabledPeriod_AStartThatIsTheFirstFactAboutAProducerIsCappedAtItsNowAsItWasSet(t *testing.T) {
	for _, lag := range []time.Duration{0, 2 * time.Minute} {
		t.Run(fmt.Sprintf("%s behind", lag), func(t *testing.T) {
			f := lateFeed(t)
			f.open(1, all)
			f.startFeed()
			f.alive(pre)
			f.complete(f.lastSnapshot(pre), 1)
			f.clock.advance(time.Second)
			set := f.stamp()
			to := set.wall.Add(50 * time.Second)
			// the setter stores the start before the machine handles it
			f.cat.from[live] = to
			f.clock.advance(3 * time.Second)
			queued := f.now().Add(-lag) // sent after the start was set, still in the session's queue
			f.clock.advance(2 * time.Second)
			f.m.rewind(live, to, set)
			if f.m.byID[live] == nil {
				t.Fatal("the machine did not learn the live producer from the start")
			}
			f.cat.setDisabled(live, true)
			f.advance(time.Second)
			f.withAlivesOf(time.Minute, pre)
			f.cat.setDisabled(live, false)
			f.clock.advance(time.Second)
			f.aliveBehind(live, lag)
			expectCalls(t, f, live, 1, "at the live producer's first alive")
			if after := f.lastSnapshot(live).after; after.After(queued) {
				t.Fatalf("the recovery starts at %s, after the message sent at %s and dropped", fmtTime(after), fmtTime(queued))
			}
		})
	}
}

// longDisableAndEnable disables the live producer for two minutes, with the prematch producer's
// alives meanwhile, enables it again, and hands the machine the first alive of the live producer
// since the enable, on the alive channel: the machine reads the enable there. The session has
// taken nothing of the live producer since before the disable.
func (f *feed) longDisableAndEnable() {
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(2*time.Minute, pre)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.alive(live)
}

// The feed begins to close right after a long disable and the enable, before the session takes
// anything of the live producer: its silence counts from the enable, so the close finds it on
// time and keeps no late start, though it took nothing for longer than the maximum inactivity.
// Once silent for longer than that since the enable, it is quiet at the close, and where it
// was late from is kept; with the time the session spent on replayed messages since the enable
// explaining the silence, the lateness is not genuine.
func TestDisabledPeriod_TheCloseAfterALongDisableCountsTheSilenceFromTheEnable(t *testing.T) {
	t.Run("right after the enable", func(t *testing.T) {
		f, _ := disabledPeriodFeed(t)
		f.longDisableAndEnable()
		f.clock.advance(time.Second)
		f.m.beginClosing()
		if l := f.m.session(sid(1)).lane(live); l.lateSet {
			t.Fatalf("the close keeps a late start from %s for what the session dropped while the producer was disabled", fmtTime(l.lateFrom))
		}
	})
	t.Run("silent since the enable on replayed messages", func(t *testing.T) {
		f, cp := disabledPeriodFeed(t)
		f.longDisableAndEnable()
		// the session takes the prematch producer's replayed messages, one a second, and nothing
		// of the live producer, whose alives the alive channel has
		for i := range 30 {
			f.clock.advance(time.Second)
			at := f.now().Add(-time.Hour)
			f.m.processed(sid(1), f.gen(1), pre, at, at, f.stamp(), 999)
			if i%10 == 9 {
				f.alive(live)
			}
		}
		f.m.beginClosing()
		l := f.m.session(sid(1)).lane(live)
		if !l.lateSet || !l.lateFrom.Equal(cp) {
			t.Fatalf("the close keeps a late start %v from %s, want one from the checkpoint at the last take %s", l.lateSet, fmtTime(l.lateFrom), fmtTime(cp))
		}
		if l.genuine {
			t.Fatal("the lateness is genuine, though replayed messages since the enable explain the silence")
		}
	})
}

// An alive of the live producer left unhandled at the close, right after a long disable and the
// enable: the session's silence counts from the enable, so the alive makes no lane quiet, and
// no start is given for it. Once the session has been silent for longer than the maximum
// inactivity since the enable, the alive makes it quiet, and its start is the checkpoint at its
// last take.
func TestDisabledPeriod_AnAliveLeftAtTheCloseCountsTheSilenceFromTheEnable(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	f.longDisableAndEnable()
	f.clock.advance(time.Second)
	starts := map[int]time.Time{}
	earliest := func(p int, at time.Time) { starts[p] = at }
	f.m.quietStartsWithAlive(live, f.stamp().mono, earliest)
	if at, ok := starts[live]; ok {
		t.Fatalf("an alive left at the close gives the start %s for what the session dropped while the producer was disabled", fmtTime(at))
	}
	f.clock.advance(25 * time.Second)
	f.m.quietStartsWithAlive(live, f.stamp().mono, earliest)
	if at, ok := starts[live]; !ok || !at.Equal(cp) {
		t.Fatalf("an alive left at the close after a silence since the enable gives %s (%v), want the checkpoint at the last take %s", fmtTime(at), ok, fmtTime(cp))
	}
}

// A session whose reading of the live producer's state failed as it registered may have missed
// a disable: the producer, recovered before, reads enabled at its open, and the lane gets a gap
// from where it opened, and one short recovery. With no good reading of the producer at all yet,
// the producer has not recovered, and the lane's seed gap covers what it may have dropped.
func TestDisabledPeriod_ASessionWhoseRegistrationCouldNotReadTheProducerMayHaveMissedADisable(t *testing.T) {
	t.Run("recovered before", func(t *testing.T) {
		f := upWith(t, all)
		f.runWithAlives(30 * time.Second)
		asked := len(f.snapshots(live))
		f.cat.unreadable = map[int]bool{live: true}
		at, registered := f.stamp(), f.cat.registration()
		delete(f.cat.unreadable, live)
		if registered[live].epoch != unknownEpoch {
			t.Fatal("the registration read the live producer")
		}
		f.clock.advance(time.Second)
		f.openRegistered(2, all, at, registered)
		g := f.m.session(sid(2)).lane(live).gap
		if g == nil {
			t.Fatal("the session whose registration could not read the live producer has no gap of it")
		}
		expectTime(t, g.from, at.wall, "the start of its gap: where it opened")
		f.alive(live)
		expectCalls(t, f, live, asked+1, "once the session opened")
		expectTime(t, f.lastSnapshot(live).after, at.wall, "where the recovery starts: where the session opened")
		f.complete(f.lastSnapshot(live), 1, 2)
		expectDown(t, f, live, false, "the live producer once the recovery completed")
		f.runWithAlives(time.Minute)
		expectCalls(t, f, live, asked+1, "a minute later")
	})
	t.Run("no good reading yet", func(t *testing.T) {
		f := newFeed(t)
		seed := f.now().Add(-time.Hour)
		f.cat.from[live] = seed
		f.cat.unreadable = map[int]bool{live: true}
		f.open(1, types.PrematchOnlyMessageInterest)
		f.startFeed()
		f.alive(pre)
		f.complete(f.lastSnapshot(pre), 1)
		f.runWithAlives(30 * time.Second)
		at, registered := f.stamp(), f.cat.registration()
		f.clock.advance(time.Second)
		f.openRegistered(2, all, at, registered)
		if f.m.byID[live].epochKnown {
			t.Fatal("the machine has a good reading of the live producer")
		}
		delete(f.cat.unreadable, live)
		f.advance(time.Second)
		f.alive(live)
		expectCalls(t, f, live, 1, "once the state reads")
		expectTime(t, f.lastSnapshot(live).after, seed, "where the first recovery starts: the seed")
	})
}

// behindTheDisable is a feed whose one session receives both producers, the live producer's
// clock a minute behind the SDK's and no alive of it yet, with the client's start before
// the feed opened the given time before the disable by the SDK's clock: the start lies after
// what the producer sends once disabled, stamped by its own clock. The client disables the
// live producer two seconds after the start, and half a minute goes by. It returns the
// producer's time at the disable: what it sends from there on the session drops.
func behindTheDisable(t *testing.T, beforeTheDisable time.Duration) (*feed, time.Time) {
	t.Helper()
	f := newFeed(t)
	f.cat.from[live] = f.now().Add(2*time.Second - beforeTheDisable)
	f.open(1, all)
	f.startFeed()
	f.clock.advance(2 * time.Second)
	droppedFrom := f.now().Add(-time.Minute)
	f.cat.setDisabled(live, true)
	f.advance(30 * time.Second)
	return f, droppedFrom
}

// The live producer is disabled before its first alive with its clock a minute behind the
// SDK's, and the client's start five or thirty seconds before the disable by the SDK's clock:
// the SDK cannot compare the two clocks before that alive, and by the producer's clock the
// start lies after what the producer sent once disabled. The resume point published while
// the producer is disabled, and at the close, is a full snapshot, and a restart from it five
// minutes later skips nothing that was dropped.
func TestDisabledPeriod_AStartBeforeTheDisableOfAProducerBehindTheSDKsClockLetsARestartSkipNothingDropped(t *testing.T) {
	for _, before := range []time.Duration{5 * time.Second, 30 * time.Second} {
		t.Run(fmt.Sprintf("the start %s before the disable", before), func(t *testing.T) {
			f, droppedFrom := behindTheDisable(t, before)
			if point, ok := f.resume(live); !ok || !point.IsZero() {
				t.Errorf("the resume point while disabled is %s, want a full snapshot", fmtTime(point))
			}
			// the actor publishes the points after every fact, the close's among them
			f.m.beginClosing()
			f.m.publishResumePoints()
			f.close(1)
			point, ok := f.resume(live)
			if !ok || !point.IsZero() {
				t.Errorf("the resume point at the close is %s, want a full snapshot", fmtTime(point))
			}

			restart := newFeed(t)
			restart.clock.advance(5 * time.Minute)
			restart.cat.from[live] = point
			restart.open(1, all)
			restart.startFeed()
			restart.aliveBehind(live, time.Minute)
			expectCalls(t, restart, live, 1, "the restart's first recovery")
			if after := restart.lastSnapshot(live).after; after.After(droppedFrom) {
				t.Fatalf("the restart's recovery starts at %s from the published point %s, after %s: what was dropped is skipped",
					fmtTime(after), fmtTime(point), fmtTime(droppedFrom))
			}
		})
	}
}

// As above, but the client enables the live producer again a minute later and its first alive
// comes: that alive places the disable on the producer's clock, so the recovery of the
// disabled period, and the resume point published from then on, are no later than the
// producer's time at the disable.
func TestDisabledPeriod_TheFirstAliveOfAProducerBehindTheSDKsClockPlacesADisableBeforeItOnItsClock(t *testing.T) {
	for _, before := range []time.Duration{5 * time.Second, 30 * time.Second} {
		t.Run(fmt.Sprintf("the start %s before the disable", before), func(t *testing.T) {
			f, droppedFrom := behindTheDisable(t, before)
			f.withAlivesOf(time.Minute, pre)
			f.cat.setDisabled(live, false)
			f.clock.advance(time.Second)
			f.aliveBehind(live, time.Minute)
			expectCalls(t, f, live, 1, "at the live producer's first alive")
			if after := f.lastSnapshot(live).after; after.After(droppedFrom) {
				t.Fatalf("the recovery starts at %s, after %s: what was dropped is skipped", fmtTime(after), fmtTime(droppedFrom))
			}
			if point, ok := f.resume(live); !ok || point.After(droppedFrom) {
				t.Fatalf("the resume point after the first alive is %s, after %s", fmtTime(point), fmtTime(droppedFrom))
			}
		})
	}
}

// restartSkipsNothing restarts the feed five minutes later from the point, with the live
// producer's clock a minute behind the SDK's, and fails when its first recovery starts after
// droppedFrom, by the producer's clock.
func restartSkipsNothing(t *testing.T, point, droppedFrom time.Time) {
	t.Helper()
	restartSkipsNothingWithInterval(t, 0, 5*time.Minute, point, droppedFrom)
}

// restartSkipsNothingWithInterval is restartSkipsNothing for a restart after the given time
// whose first recovery of a cold start asks an initial snapshot interval back (none with 0).
func restartSkipsNothingWithInterval(t *testing.T, interval, after time.Duration, point, droppedFrom time.Time) {
	t.Helper()
	restart := withSettings(t, func(s *recoverySettings) { s.initialSnapshot = interval })
	restart.clock.advance(after)
	restart.cat.from[live] = point
	restart.open(1, all)
	restart.startFeed()
	restart.aliveBehind(live, time.Minute)
	expectCalls(t, restart, live, 1, "the restart's first recovery")
	if after := restart.lastSnapshot(live).after; after.After(droppedFrom) {
		t.Fatalf("the restart's recovery starts at %s from the published point %s, after %s: what was dropped is skipped",
			fmtTime(after), fmtTime(point), fmtTime(droppedFrom))
	}
}

// closeAndResume begins the close, publishes, closes session 1, and returns the resume point
// of the live producer, which must be a full snapshot.
func (f *feed) closeAndResume() time.Time {
	f.t.Helper()
	point := f.closeAndResumeCold()
	if !point.IsZero() {
		f.t.Errorf("the resume point at the close is %s, want a full snapshot", fmtTime(point))
	}
	return point
}

// closeAndResumeCold is closeAndResume without the check of the point, for a feed with an initial
// snapshot interval, whose point is the start a cold start asks from.
func (f *feed) closeAndResumeCold() time.Time {
	f.t.Helper()
	f.m.beginClosing()
	f.m.publishResumePoints()
	f.close(1)
	point, ok := f.resume(live)
	if !ok {
		f.t.Fatal("no resume point at the close")
	}
	return point
}

// The live producer, its clock a minute behind the SDK's, is disabled before the feed opens and
// never enabled, the client's start a few seconds before the start by the SDK's clock: the
// point the start publishes, before any tick, is a full snapshot already, and so is the one at
// a close that follows at once; a restart from it skips nothing dropped.
func TestDisabledPeriod_AProducerDisabledBeforeTheFeedOpensPublishesAFullSnapshotFromTheStart(t *testing.T) {
	f := newFeed(t)
	f.cat.from[live] = f.now().Add(-5 * time.Second)
	f.cat.setDisabled(live, true)
	f.open(1, all)
	droppedFrom := f.now().Add(-time.Minute)
	f.startFeed()
	if point, ok := f.resume(live); !ok || !point.IsZero() {
		t.Errorf("the resume point the start publishes is %s, want a full snapshot", fmtTime(point))
	}
	restartSkipsNothing(t, f.closeAndResume(), droppedFrom)
}

// A session registers while the live producer, its clock a minute behind the SDK's, is disabled
// and the machine has no track of it, with the client's start at the registration by the SDK's
// clock. A minute later the client enables it, and a message the session takes has the machine
// learn it, enabled, before any alive of it: the lane starts at the registration by the SDK's
// clock, after what the producer sent once the session registered, by its own. The point
// published from then on is a full snapshot, and a restart from the one at the close skips
// nothing the session dropped, with no initial snapshot interval and with one of five minutes
// ten minutes later: the start of a cold start, counted back from the feed's start, is the
// point, as for a producer the machine had at the start.
func TestDisabledPeriod_AProducerLearnedLateAndEnabledBeforeItsFirstAlivePublishesTheStartOfAColdStart(t *testing.T) {
	f := lateFeed(t)
	f.cat.setDisabled(live, true)
	at, registered := f.stamp(), f.cat.registration()
	f.cat.from[live] = at.Wall()
	f.openRegistered(1, all, at, registered)
	droppedFrom := at.Wall().Add(-time.Minute + time.Second)
	f.startFeed()
	f.alive(pre)
	f.complete(f.lastSnapshot(pre), 1)
	f.withAlivesOf(time.Minute, pre)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.processed(1, live, f.now().Add(-time.Minute), 0)
	if f.m.byID[live] == nil {
		t.Fatal("the machine did not learn the live producer from the message")
	}
	if point, ok := f.resume(live); !ok || point.IsZero() || point.After(droppedFrom) {
		t.Errorf("the resume point once the producer is learned is %s, want the cold start's, no later than %s", fmtTime(point), fmtTime(droppedFrom))
	}
	point := f.closeAndResumeCold()
	restartSkipsNothing(t, point, droppedFrom)
	restartSkipsNothingWithInterval(t, 5*time.Minute, 10*time.Minute, point, droppedFrom)
}

// A session registers while the live producer, its clock a minute behind the SDK's, is disabled
// and unknown to the machine; its first alive, generated while disabled, has the machine learn it
// disabled. With an initial snapshot interval of five minutes the point published until the
// producer's first alive that finds it enabled is the start a cold start asks from, counted back
// from the feed's start, and a restart ten minutes later with the same interval asks no later
// than what the producer sent in the first part of the disabled time.
func TestDisabledPeriod_AProducerLearnedFromADisabledAlivePublishesTheStartOfAColdStart(t *testing.T) {
	f := lateFeed(t)
	f.cat.setDisabled(live, true)
	at, registered := f.stamp(), f.cat.registration()
	f.cat.from[live] = at.Wall()
	f.openRegistered(1, all, at, registered)
	droppedFrom := at.Wall().Add(-time.Minute + time.Second)
	f.startFeed()
	f.alive(pre)
	f.complete(f.lastSnapshot(pre), 1)
	f.withAlivesOf(time.Minute, pre)
	f.clock.advance(time.Second)
	f.m.alive(live, f.now().Add(-time.Minute), f.now().Add(-time.Minute), f.stamp(), true)
	if f.m.byID[live] == nil {
		t.Fatal("the machine did not learn the live producer from the alive")
	}
	point, ok := f.resume(live)
	if !ok || point.IsZero() || point.After(droppedFrom) {
		t.Fatalf("the resume point once the producer is learned is %s, want the cold start's, no later than %s", fmtTime(point), fmtTime(droppedFrom))
	}
	restartSkipsNothingWithInterval(t, 5*time.Minute, 10*time.Minute, f.closeAndResumeCold(), droppedFrom)
}

// A window of an hour and one session: the clamped recovery fails on the snapshot-complete
// timeout, and its re-issue, clamped to the edge minutes later, is accepted. The client disables
// the producer once the older start has left the window and the newer one has not, the session
// drops what it still holds of both and reports each, and the client enables the producer ten
// seconds later. The recovery of the disabled period asks from the newer recovery's start, the
// earliest start still inside the window that the lane may have held, not from the edge as it
// is then, which would skip what the newer one sent before it.
func TestDisabledPeriod_DisableWhileALaneMayHoldTwoRecoveriesAsksFromTheEarliestStartStillInsideTheWindow(t *testing.T) {
	f, older := clampedFeed(t, 1)
	newer := clampedTwice(t, f, older)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.m.recoveryDiscarded(sid(1), live, older.requestID)
	f.m.recoveryDiscarded(sid(1), live, newer.requestID)
	f.withAlivesOf(10*time.Second, pre)
	f.cat.setDisabled(live, false)
	f.runWithAlives(10 * time.Second)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != newer.requestID, true, "the recovery of the disabled period")
	expectTime(t, again.after, newer.after, "from the newer recovery's start, the earliest the lane may hold still inside the window")
}

// The session is late, quiet for half a minute after the clamped recovery completed on its
// marker (clampedThenQuiet), when the client disables the producer, and enables it ten seconds
// later. The genuine late start joins the enable's gap with where the clamped recovery asked,
// whose replay the queue's limit may have dropped: the recovery of the disabled period asks
// from there, not from the edge as it is then.
func TestDisabledPeriod_ALateStartThatJoinsTheEnablesGapAsksFromWhereTheRecoveryItReachesBackPastAsked(t *testing.T) {
	f, clamped := clampedThenQuiet(t)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(10*time.Second, pre)
	l := laneOf(f, 1, live)
	expect(t, l.lateSet && l.genuine, true, "the session is late, genuinely, at the enable")
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expect(t, l.lateSet, false, "the late start joined the enable's gap")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the recovery of the disabled period")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// A producer disabled before its first alive, with an initial snapshot interval of five
// minutes: the point published for a restart is the zero time, but a restart with none reads
// it as a cold start, which asks only the interval back, so a restart ten minutes after the
// disable skips what the producer sent in the first five.
func TestDisabledPeriod_ARestartFromThePointPublishedForADisableBeforeTheFirstAliveSkipsNothingWithAnInitialSnapshotInterval(t *testing.T) {
	withInterval := func(s *recoverySettings) { s.initialSnapshot = 5 * time.Minute }
	f := withSettings(t, withInterval)
	f.open(1, all)
	f.startFeed()
	f.clock.advance(2 * time.Second)
	droppedFrom := f.now()
	f.cat.setDisabled(live, true)
	f.advance(30 * time.Second)
	f.m.beginClosing()
	f.m.publishResumePoints()
	f.close(1)
	point, _ := f.out.lastPoint(live)

	restart := withSettings(t, withInterval)
	restart.clock.advance(10 * time.Minute)
	restart.cat.from[live] = point
	restart.open(1, all)
	restart.startFeed()
	restart.alive(live)
	expectCalls(t, restart, live, 1, "the restart's first recovery")
	if after := restart.lastSnapshot(live).after; !after.IsZero() && after.After(droppedFrom) {
		t.Fatalf("the restart's recovery from %s, the published point %s: what was dropped after %s is skipped",
			fmtTime(after), fmtTime(point), fmtTime(droppedFrom))
	}
}

// A window of an hour: the clamped recovery of the live producer is in flight, accepted, when
// the session is late, genuinely, from a start set after that request (so lateAsked has not
// taken its start), and the client disables the producer and enables it again. The enable's gap
// joins the late start and the start of the recovery in flight; the session completes that
// recovery, and the recovery of the disabled period asks from the start of the one in flight,
// the earliest still inside the window, not from the edge as it is then, which lies past it.
func TestDisabledPeriod_AnEnableThatJoinsALateStartAlsoJoinsTheStartOfTheRecoveryInFlight(t *testing.T) {
	f, clamped := clampedFeed(t, 1)
	f.accept(clamped)
	l := laneOf(f, 1, live)
	l.lateSet, l.genuine, l.lateFrom, l.lateAsked = true, true, l.checkpoint, nil
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(10*time.Second, pre)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expect(t, l.lateSet, false, "the late start joined the enable's gap")
	expect(t, f.inFlight(live), clamped.requestID, "the clamped recovery is still in flight at the enable")
	f.complete(clamped, 1)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the recovery of the disabled period")
	expectTime(t, again.after, clamped.after, "from where the recovery in flight asked")
}

// A late start that is not genuine (every late delivery of the spell was explained by replay
// traffic) is not what the enable joins to its gap: the lane keeps it, and the gap of the disabled
// period does not count as the producer's recovery of what lateness dropped.
func TestDisabledPeriod_AnEnableLeavesALateStartThatIsNotGenuineWithTheLane(t *testing.T) {
	f, _ := clampedThenQuiet(t)
	l := laneOf(f, 1, live)
	l.genuine = false
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(10*time.Second, pre)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expect(t, l.lateSet, true, "the late start stays with the lane")
	expect(t, l.gap != nil && l.gap.fromLate, false, "the enable's gap does not take it")
}

// A lane whose gap of an earlier enable already joined a late start, still open, is late again
// from a later start when the client disables the producer and enables it once more: the gap
// keeps the earlier late start.
func TestDisabledPeriod_AnEnableKeepsTheEarlierLateStartOfAGapThatAlreadyJoinedOne(t *testing.T) {
	f, _ := clampedThenQuiet(t)
	l := laneOf(f, 1, live)
	first := l.lateFrom
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(10*time.Second, pre)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	if l.gap == nil || !l.gap.fromLate || !l.gap.lateFrom.Equal(first) {
		t.Fatalf("the first enable's gap is not late from %s: %+v", fmtTime(first), l.gap)
	}
	// the lane is late again, from a later start, with the gap still open
	later := f.now()
	l.lateSet, l.genuine, l.lateFrom = true, true, later
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(10*time.Second, pre)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	if l.gap == nil || !l.gap.fromLate {
		t.Fatal("the gap of the second enable is not late")
	}
	expectTime(t, l.gap.lateFrom, first, "the gap keeps the earlier late start")
}

// What the late start asked, that the enable joins to its gap, is not kept by the lane: a late
// start it takes later starts from nothing.
func TestDisabledPeriod_AnEnableClearsWhatTheLateStartAsked(t *testing.T) {
	f, clamped := clampedThenQuiet(t)
	l := laneOf(f, 1, live)
	expect(t, l.repeat.set, true, "the late start repeats something")
	undelivered := l.repeat.at.Add(time.Second)
	l.lateAsked = starts(nil).with(undelivered)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.withAlivesOf(10*time.Second, pre)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expect(t, len(l.lateAsked), 0, "what the late start asked is cleared")
	expect(t, l.repeat.set, false, "what the late start repeated is cleared")
	expect(t, l.gap.repeat.set, true, "the gap took it")
	expectTime(t, l.gap.repeat.at, clamped.after, "from where the clamped recovery asked")
	expect(t, slices.Contains(l.gap.asked, undelivered), true, "the gap took the start that did not reach the session")
}

// The live producer's clock runs ten seconds behind the SDK's. The client disables it two seconds
// after the start, the client's start a few seconds before the start by the SDK's clock, and
// enables it before its first alive, which is stamped an hour ahead: it places the disable at the
// SDK's clock, and the recovery goes out at once from the client's start, after the disable on
// the producer's clock. The next alive, on time, shows the clock: what the producer sent in the
// seconds after the disable, stamped before that start, is asked for by the recovery that
// follows the one in flight, and the resume point published meanwhile is no later than the
// producer's time at the disable.
func TestDisabledPeriod_AnAliveOnTimeAfterTheFirstOneStampedAheadMovesTheDisableBackBeforeTheRequestInFlightsStart(t *testing.T) {
	f := newFeed(t)
	f.cat.from[live] = f.now().Add(-5 * time.Second)
	f.open(1, all)
	f.startFeed()
	f.clock.advance(2 * time.Second)
	droppedFrom := f.now().Add(-10 * time.Second)
	f.cat.setDisabled(live, true)
	f.advance(20 * time.Second)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.aliveOffBy(live, time.Hour, true)
	first := f.lastSnapshot(live)
	expect(t, first.after.After(droppedFrom), true, "the first recovery starts after the disable on the producer's clock")
	f.clock.advance(time.Second)
	f.aliveBehind(live, 10*time.Second)
	if point, ok := f.resume(live); !ok || point.After(droppedFrom) {
		t.Fatalf("the resume point with the first recovery in flight is %s, after %s", fmtTime(point), fmtTime(droppedFrom))
	}
	f.complete(first, 1)
	for range 30 {
		f.advance(time.Second)
		f.aliveBehind(live, 10*time.Second)
	}
	earliest := first.after
	for _, r := range f.snapshots(live) {
		earliest = earlierOf(earliest, r.after)
	}
	if earliest.After(droppedFrom) {
		t.Fatalf("no recovery starts at or before %s, the producer's time at the disable, the earliest from %s: what it sent after is skipped",
			fmtTime(droppedFrom), fmtTime(earliest))
	}
}

// The window is an hour and the client disabled the live producer seventy minutes before its
// first alive, stamped five seconds ahead: the recovery is clamped to the window's edge. An
// alive ten seconds behind moves the disable back, which renumbers the session's gap past the
// recovery in flight. The producer then goes silent and the recovery is given up: the one
// asked for again starts where the given-up one started, not at the window's edge as it is
// then.
func TestDisabledPeriod_ALaneGapRenumberedByTheDisableCorrectionKeepsWhereTheClampedRecoveryAsked(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.cat.from[live] = f.now().Add(-5 * time.Second)
	f.open(1, all)
	f.startFeed()
	f.clock.advance(2 * time.Second)
	f.cat.setDisabled(live, true)
	f.advance(70 * time.Minute)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.aliveOffBy(live, 5*time.Second, true)
	first := f.lastSnapshot(live)
	f.accept(first)
	f.clock.advance(time.Second)
	f.aliveBehind(live, 10*time.Second)
	f.advance(25 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expectTime(t, again.after, first.after, "from where the given-up recovery asked")
}

// The same for an enable that joins the session's gap, which the recovery in flight covers,
// with the disabled start and renumbers it: the client disables the producer once more and
// enables it again while the clamped recovery is out.
func TestDisabledPeriod_ALaneGapRenumberedByAnEnableKeepsWhereTheClampedRecoveryAsked(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.cat.from[live] = f.now().Add(-5 * time.Second)
	f.open(1, all)
	f.startFeed()
	f.clock.advance(2 * time.Second)
	f.cat.setDisabled(live, true)
	f.advance(70 * time.Minute)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.aliveOffBy(live, 5*time.Second, true)
	first := f.lastSnapshot(live)
	f.accept(first)
	f.cat.setDisabled(live, true)
	f.advance(10 * time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.aliveOffBy(live, 5*time.Second, true)
	f.advance(25 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expectTime(t, again.after, first.after, "from where the given-up recovery asked")
}

// A gap the enable opened after the recovery in flight was asked is no gap that recovery
// covers: a second enable, while it is out, joins it with nothing of where that recovery
// asked, which the gap asks for nothing of.
func TestDisabledPeriod_AnEnableJoiningAGapTheRecoveryInFlightDoesNotCoverTakesNoStartOfIt(t *testing.T) {
	f, clamped := clampedFeed(t, 1)
	f.accept(clamped)
	for range 2 {
		f.cat.setDisabled(live, true)
		f.advance(5 * time.Second)
		f.cat.setDisabled(live, false)
		f.advance(time.Second)
	}
	expect(t, f.inFlight(live), clamped.requestID, "the clamped recovery is still in flight")
	l := laneOf(f, 1, live)
	expect(t, l.gap != nil, true, "the enables' gap is open")
	expect(t, len(l.gap.asked), 0, "starts the gap took")
}
