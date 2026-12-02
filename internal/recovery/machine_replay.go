package recovery

import (
	"slices"
	"time"
)

// replayTime is the time a session spent on replayed messages: the snapshots of the
// recoveries of any producer it receives, of the event recoveries it awaits, and of any
// other client's recoveries the feed sends to its queue, all of which go through the one
// queue its live messages of every producer do. A live delivery that waited longer than the
// maximum inactivity is excused only for the part of its wait the session spent on replayed
// messages: the rest of the wait says the queue was behind on its own.
//
// A replayed message counts from when the session took it to when it took its next
// delivery, of whatever kind, maxReplaySpan at most. The machine learns the takes out of order: the messages in
// the order taken, but an alive taken while a message handed to the client had not settled
// (held) can be reported before that message, and a snapshot_complete is an essential fact
// that overtakes the samples queued. So the end of a replayed message's span is the take of
// the next message, or of an alive or a marker taken after it that the machine heard of
// earlier, whichever is first. Where the record cannot tell, it counts less replay time,
// never more: a delivery is then late evidence, which costs a recovery at most.
//
// The time is kept as a few episodes, each the stretch from its first span's start to its
// last span's end with the replay time inside; spans less than replayMergeGap apart are one
// episode, so a replay with live messages between its own stays one. Within a wait, an
// episode counts all its replay time when the wait holds it whole, and otherwise no more
// than the part of it that cannot lie outside the wait. The oldest episode is forgotten
// beyond replayEpisodes.
type replayTime struct {
	episodes []episode
	// open says the last message the machine was told of is a replayed one, taken at
	// openFrom, whose next take it does not know yet.
	open     bool
	openFrom time.Duration
	// lastMsg is the take of the last message the machine was told of.
	lastMsg time.Duration
	// marks are the takes of the alives held and the markers the machine was told of that
	// no message or alive not held has passed: one may be the next take after a replayed
	// message reported later. At most replayMarks are kept, the earliest; cut says some
	// later ones were forgotten, cutFrom the earliest of those and cutTo the latest.
	marks          []time.Duration
	cut            bool
	cutFrom, cutTo time.Duration
}

// episode is a stretch of the monotonic clock in which the session took replayed messages,
// and how long it spent on them.
type episode struct {
	from, to time.Duration
	replay   time.Duration
}

const (
	// replayEpisodes bounds the episodes a session keeps.
	replayEpisodes = 8
	// replayMarks bounds the takes of the alives held and the markers a session keeps.
	replayMarks = 8
	// replayMergeGap joins replayed messages closer than this into one episode.
	replayMergeGap = time.Second
	// maxReplaySpan is the most one replayed message counts. Its next take may be one the
	// machine never hears of (a disabled producer's delivery, an unparsable message), and
	// what follows a stall or a lost queue: a session that takes one replayed message and
	// then nothing for minutes is stalled, not replaying, and one message must not excuse a
	// lateness of any size. A client slower than this on each replayed message has the rest
	// of its time counted as its queue's own: one recovery more at most.
	maxReplaySpan = time.Second
)

// message says the session took a message at at, replayed or not; messages are told in the
// order taken.
func (r *replayTime) message(at time.Duration, replayed bool) {
	if r.open {
		r.close(at)
	}
	r.lastMsg = max(r.lastMsg, at)
	r.pass(at)
	if replayed {
		// its next take may be a mark kept already (an alive held, a marker heard of
		// first) or a message still to be reported: it stays open until a message or an
		// alive not held is told, whichever ends it
		r.open, r.openFrom = true, at
	}
}

// alive says the session took an alive at at. One not held comes after the reports of
// everything taken before it: it ends the span of a replayed message open. A held one may
// come before the report of a message taken earlier, as a marker may (marker): it is kept as
// a possible end.
func (r *replayTime) alive(at time.Duration, held bool) {
	if held {
		r.mark(at)
		return
	}
	if r.open && at > r.openFrom {
		r.close(at)
	}
	r.pass(at)
}

// marker says the session took a snapshot_complete at at.
func (r *replayTime) marker(at time.Duration) { r.mark(at) }

func (r *replayTime) mark(at time.Duration) {
	if at <= r.lastMsg {
		return
	}
	// a message taken before it may still be reported: the span of a replayed message
	// open ends at that message or at this mark, whichever was taken first
	i, _ := slices.BinarySearch(r.marks, at)
	r.marks = slices.Insert(r.marks, i, at)
	if len(r.marks) > replayMarks {
		last := r.marks[len(r.marks)-1]
		r.marks = r.marks[:len(r.marks)-1]
		if !r.cut {
			r.cut, r.cutFrom, r.cutTo = true, last, last
		}
		r.cutFrom, r.cutTo = min(r.cutFrom, last), max(r.cutTo, last)
	}
}

// pass forgets the marks at or before at: everything taken before at has been told.
func (r *replayTime) pass(at time.Duration) {
	r.marks = slices.DeleteFunc(r.marks, func(m time.Duration) bool { return m <= at })
	if r.cut && at >= r.cutTo {
		r.cut = false
	}
}

// markAfter is the earliest mark after at, as far as the marks kept tell.
func (r *replayTime) markAfter(at time.Duration) (time.Duration, bool) {
	for _, m := range r.marks {
		if m > at {
			return m, true
		}
	}
	return 0, false
}

// close ends the span of the open replayed message at the next take known, next at most.
func (r *replayTime) close(next time.Duration) {
	r.open = false
	end := r.spanEnd(next)
	if end <= r.openFrom {
		return
	}
	r.add(r.openFrom, end)
}

// spanEnd is where the span of the open replayed message ends, next at most: at the first
// take known after it, no later than maxReplaySpan after it.
func (r *replayTime) spanEnd(next time.Duration) time.Duration {
	end := min(next, r.openFrom+maxReplaySpan)
	if m, ok := r.markAfter(r.openFrom); ok {
		end = min(end, m)
	}
	if r.cut {
		// a take forgotten may have come first: no later than the earliest forgotten, and
		// nothing at all when that is not after the start
		end = min(end, max(r.cutFrom, r.openFrom))
	}
	return end
}

func (r *replayTime) add(from, to time.Duration) {
	if n := len(r.episodes); n > 0 && from-r.episodes[n-1].to < replayMergeGap {
		last := &r.episodes[n-1]
		last.to = max(last.to, to)
		last.replay += to - from
		return
	}
	if len(r.episodes) == replayEpisodes {
		r.episodes = slices.Delete(r.episodes, 0, 1)
	}
	r.episodes = append(r.episodes, episode{from: from, to: to, replay: to - from})
}

// until is within for a stretch that ends now: the replayed message the session took last,
// with no take after it known, has had the session since it was taken, and that counts too.
// No take after it is known only while the session is on it, or on what it holds of the
// client's in the subscription's buffer ahead of it.
func (r *replayTime) until(from, now time.Duration) time.Duration {
	sum := r.within(from, now)
	if r.open {
		// up to the take after it the machine knows of already, as a closed span is
		sum += max(0, r.spanEnd(now)-max(r.openFrom, from))
	}
	return sum
}

// within is the replay time the session spent in [from, to), as far as it can tell: no
// more than there was.
func (r *replayTime) within(from, to time.Duration) time.Duration {
	var sum time.Duration
	for _, e := range r.episodes {
		inside := min(e.to, to) - max(e.from, from)
		if inside <= 0 {
			continue
		}
		outside := (e.to - e.from) - inside
		sum += max(0, e.replay-outside)
	}
	return sum
}
