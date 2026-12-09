package recovery

import (
	"testing"
	"time"
)

// rewindCoveredFeed is the feed of TestMachine_ARewindCoveredByAClampedRecovery...: a client
// rewind older than the window, covered by the clamped recovery in flight of a lost queue's gap.
func rewindCoveredFeed(t *testing.T) (*feed, *track, snapshotRequest) {
	t.Helper()
	return rewindCoveredFeedWith(t, defaultSettings())
}

func rewindCoveredFeedWith(t *testing.T, settings recoverySettings) (*feed, *track, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, settings, 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(10 * time.Second)
	tr := f.m.byID[live]
	f.lost(1)
	f.runWithAlives(70 * time.Minute)
	f.m.rewind(live, f.now().Add(-4*time.Hour), f.stamp())
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	first := f.lastSnapshot(live)
	expect(t, tr.rewind != nil && tr.rewind.seq <= tr.active.covers, true, "the recovery covers the rewind")
	expect(t, first.after.After(tr.rewind.from), true, "the recovery is clamped to the window")
	f.accept(first)
	return f, tr, first
}

// I2: a second client rewind, earlier, while the clamped recovery that covers the first rewind
// is in flight, renumbers the rewind. The recovery given up must still be asked for again from
// where it asked (a lane's gap does so, renumbering).
func TestMachine_ASecondRewindWhileAClampedRecoveryCoversTheRewindKeepsWhereItAsked(t *testing.T) {
	f, tr, first := rewindCoveredFeed(t)
	f.advance(time.Second)
	f.m.rewind(live, f.now().Add(-6*time.Hour), f.stamp())
	expect(t, tr.rewind.seq > tr.active.covers, true, "the renumbered rewind is no longer covered")
	f.advance(25 * time.Second)
	expect(t, tr.active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expect(t, !again.after.After(first.after), true, "no later than where the given-up recovery asked")
}

// I2 with the lane's gap closed too: the rewind alone carries the start.
func TestMachine_ASecondRewindAfterTheSessionClosedKeepsWhereItAsked(t *testing.T) {
	f, tr, first := rewindCoveredFeed(t)
	f.close(1)
	f.advance(time.Second)
	f.m.rewind(live, f.now().Add(-6*time.Hour), f.stamp())
	f.advance(25 * time.Second)
	expect(t, tr.active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expect(t, !again.after.After(first.after), true, "no later than where the given-up recovery asked")
}

// I2 with a renumber from a lost queue instead of a second rewind.
func TestMachine_ALostQueueWhileAClampedRecoveryCoversARewindKeepsWhereItAsked(t *testing.T) {
	f, tr, first := rewindCoveredFeed(t)
	f.advance(time.Second)
	f.lost(2)
	f.reopened(2)
	f.close(1)
	f.advance(25 * time.Second)
	expect(t, tr.active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expect(t, !again.after.After(first.after), true, "no later than where the given-up recovery asked")
}

// A rewind covered, the covering recovery given up, the session closed: the retry is right
// (this is the existing test); a second recovery that is given up in turn keeps the start too.
func TestMachine_AGivenUpRetryOfARewindIsAskedAgainFromTheFirstStartAfterTheSecondIsGivenUp(t *testing.T) {
	f, tr, first := rewindCoveredFeed(t)
	f.close(1)
	f.advance(25 * time.Second)
	expect(t, tr.active == nil, true, "given up")
	f.alive(live)
	second := f.lastSnapshot(live)
	expect(t, second.requestID != first.requestID, true, "asked for again")
	f.accept(second)
	f.advance(25 * time.Second)
	expect(t, tr.active == nil, true, "the second given up")
	f.alive(live)
	third := f.lastSnapshot(live)
	expect(t, third.requestID != second.requestID, true, "asked a third time")
	expect(t, !third.after.After(first.after), true, "no later than the first start")
}

// A recovery that covers a rewind and times out (the session stays open, no snapshot_complete)
// is asked for again, and again after each next timeout, through the backoffs and the slow
// pace after the cap: the rewind gap is not forgotten, and each request asks from no later
// than the first one did.
func TestMachine_ARewindCoveredByRecoveriesThatTimeOutIsAskedAgainEachTime(t *testing.T) {
	settings := defaultSettings()
	settings.snapshotCompleteTimeout = 20 * time.Second
	f, tr, first := rewindCoveredFeedWith(t, settings)
	seen := first.requestID
	asks := 0
	// the first start leaves the window after 5 minutes of alives at the latest: the ones that
	// follow are judged against the start the window allows (earliestNow), not the first one
	for step := 0; step < 400 && asks < 8; step++ {
		f.runWithAlives(10 * time.Second)
		if a := tr.active; a != nil && a.requestID != seen {
			seen = a.requestID
			asks++
			if asks <= 2 {
				expect(t, !a.after.After(first.after), true, "no later than where the first recovery asked")
			}
			if a.after.IsZero() {
				t.Fatalf("request %d asks from nothing", a.requestID)
			}
		}
	}
	expect(t, asks >= 8, true, "asked again after every timeout, through the cap and the slow pace")
}

// The same with the default deadline of five minutes: the timeout comes after it, the next
// request after the backoff that follows, well inside 1500 s of alives from the first. By then
// the first start has left the window, so the request asks from the window's edge, and this
// pins only that a request comes with a start (the keep of askedAgainFrom is pinned by the
// test above, whose deadline of twenty seconds leaves the first start inside the window).
func TestMachine_ARewindCoveredByARecoveryThatTimedOutByTheDefaultDeadlineIsAskedAgainFromSomeStart(t *testing.T) {
	f, tr, first := rewindCoveredFeed(t)
	began := f.now()
	for (tr.active == nil || tr.active.requestID == first.requestID) && f.now().Sub(began) < 1500*time.Second {
		f.runWithAlives(10 * time.Second)
	}
	expect(t, tr.active != nil && tr.active.requestID != first.requestID, true, "asked again within 1500 s")
	expect(t, tr.active.after.IsZero(), false, "from a start")
}

// A client rewind set after the request of a clamped recovery is no rewind that recovery
// covered: given up, the recovery takes nothing of where it asked into the rewind, and the
// retry asks from the rewind's own start (the window's edge, later than where the given-up
// recovery asked), not from the earlier start of the recovery given up.
func TestMachine_ARewindSetAfterTheRequestTakesNothingOfTheRecoveryGivenUp(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(10 * time.Second)
	tr := f.m.byID[live]
	f.lost(1)
	f.runWithAlives(70 * time.Minute)
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	first := f.lastSnapshot(live)
	f.accept(first)
	expect(t, tr.rewind == nil, true, "no rewind yet")
	f.advance(time.Second)
	f.m.rewind(live, f.now().Add(-4*time.Hour), f.stamp())
	expect(t, tr.rewind != nil && tr.rewind.seq > tr.active.covers, true, "the rewind is set after the request")
	f.close(1)
	f.advance(25 * time.Second)
	expect(t, tr.active == nil, true, "given up")
	expect(t, len(tr.rewind.asked), 0, "starts the rewind took of a recovery that did not cover it")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expect(t, again.after.After(first.after), true, "from the rewind's start, not from where the given-up recovery asked")
}
