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
func TestBreaker_ASecondRewindWhileAClampedRecoveryCoversTheRewindKeepsWhereItAsked(t *testing.T) {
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
func TestBreaker_ASecondRewindAfterTheSessionClosedKeepsWhereItAsked(t *testing.T) {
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
func TestBreaker_ALostQueueWhileAClampedRecoveryCoversARewindKeepsWhereItAsked(t *testing.T) {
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
func TestBreaker_AGivenUpRetryOfARewindIsAskedAgainFromTheFirstStartAfterTheSecondIsGivenUp(t *testing.T) {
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
