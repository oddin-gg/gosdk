package recovery

import (
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// The rules that need the clock to run: the deadlines of a recovery, a
// producer's inactivity, and a session that processes late. Failure, backoff
// and the slow retry that these deadlines feed are in machine.go, next to
// complete.

// processing says which sessions have a message of the client in processing,
// and since when, on the monotonic clock: the sessions not in it have none. The
// actor tells it before each tick, from what the sessions report. It is what
// holds the deadline of a recovery while a session's queue is stuck behind a
// message, see stalledAmong.
func (m *machine) processing(since map[uuid.UUID]time.Duration) {
	for _, s := range m.sessions {
		s.processingSince, s.processing = since[s.id]
	}
}

// stalledAmong reports whether a session of those awaited that has not seen the
// snapshot_complete has had one message of the client in processing for longer
// than the maximum inactivity. A busy client always has some message in
// processing; only one that stays there that long says the session's queue is
// stuck behind it, with the snapshot it waits for.
func (m *machine) stalledAmong(awaited, seen map[uuid.UUID]bool, mono time.Duration) bool {
	for _, s := range m.sessions {
		if awaited[s.id] && !seen[s.id] && s.processing && mono-s.processingSince > m.settings.maxInactivity {
			return true
		}
	}
	return false
}

// tick says the clock moved on: recoveries time out, producers without alives
// go down, sessions that lag take producers down and bring them back, and
// recoveries waiting for their backoff go out. The actor calls it at least once a
// second.
//
// Event recoveries expire here, and the deferred ones.
func (m *machine) tick() {
	mono := m.mono()
	m.cancelResetsWaitingForDisabledProducers(mono)
	for _, t := range m.tracks {
		// a disable or an enable since the last reading: the gaps of a disabled period. The
		// tick goes by this one reading: a second one could find the producer enabled with
		// that enable not acted on, and judge its silence on the alives before the disable
		if !m.seeEnabling(t) {
			// its messages reach no sample: what the net had of its stale window goes
			m.clearStaleWindows(t)
			// the cap on the recovery's time holds while the producer is disabled, as it does
			// for an event recovery: one that every session took but one has not settled
			// through must not outlive it with no end told
			if a := t.active; a != nil && mono-a.issuedMono > m.settings.maxRecoveryTime {
				m.timedOutAtMaxTime(t, a, mono)
			}
			if !t.disabledSeen {
				t.disabledSeen = true
				m.producerDisabled(t)
			}
			continue
		}
		t.disabledSeen = false
		// a gap opened while the producer was disabled could not be told: it is seen the
		// first time the producer is enabled
		m.downForWhatIsMissing(t)
		if a := t.active; a != nil {
			if m.stalledAmong(a.awaited, a.seen, mono) {
				// a session with a client message in processing for longer than the
				// maximum inactivity counts as heard: its queue is stuck behind the
				// message, the snapshot with it, and a request again would queue a
				// second one there
				a.heardAt = mono
			}
			switch {
			case mono-a.issuedMono > m.settings.maxRecoveryTime:
				m.timedOutAtMaxTime(t, a, mono)
			case mono-a.heardAt > m.settings.snapshotCompleteTimeout && !m.underwayFor(t) && !a.receivedByAll():
				// a reset underway gives it up once done; else its snapshot_complete is lost.
				// Not once every awaited session has taken it: what is left is a client still
				// handing its sessions' replay to the subscriptions (the settlement), which is
				// no loss; the maximum recovery time above still bounds it
				m.counters.timedOut++
				m.failed(t, a, mono,
					"no snapshot complete, nor anything on its way, within "+m.settings.snapshotCompleteTimeout.String(), endedTimedOut)
			}
		}
		if m.started {
			last := t.lastAliveAt
			if !t.hasAlive {
				last = max(t.createdAt, m.startedAt)
			}
			// the alives of a disabled producer are dropped: its silence counts from when it
			// was enabled again at the earliest, and the disabled period is asked for as such
			last = max(last, t.enabledAt)
			if !t.inactive && mono-last > m.settings.maxInactivity {
				t.inactive = true
				if a := t.active; a != nil {
					// before the gap is opened, which numbers the producer's own gap anew, past
					// what the recovery covers
					m.askedAgainFrom(t, a)
				}
				m.openProducerGap(t, t.lastAliveMark, causeAliveIntervalViolation)
				// a producer that went silent while a recovery was in flight may have lost it
				m.giveUp(t, mono, "the producer sent no alive for "+m.settings.maxInactivity.String(), false)
				m.markDown(t, causeAliveIntervalViolation)
			}
			m.checkDelay(t, mono)
			m.upIfNothingMissing(t)
		}
		m.maybeRequest(t, mono)
	}
	m.expireEvents(mono)
}

// timedOutAtMaxTime ends the recovery that outlived the maximum recovery time.
func (m *machine) timedOutAtMaxTime(t *track, a *active, mono time.Duration) {
	if m.underwayFor(t) {
		// the reset of a session replaces the queue its snapshot went to, and its
		// snapshot_complete is ignored meanwhile: it is given up, not failed, so
		// that no retry delay holds back the recovery asked for once it is done
		m.giveUp(t, mono, "no snapshot complete within "+m.settings.maxRecoveryTime.String()+", with a reset under way", true)
		return
	}
	m.counters.timedOut++
	m.failed(t, a, mono, m.maxTimeCause(a.receivedByAll()), endedTimedOut)
}

// maxTimeCause is what a recovery that outlived the maximum recovery time says it waited
// for: its snapshot_complete, or, with every awaited session having taken it, the sessions
// settling through it (their replay handed to the subscriptions), which no feed failure caused.
func (m *machine) maxTimeCause(receivedByAll bool) string {
	if receivedByAll {
		return "every session took the snapshot complete, but not every one settled through it within " + m.settings.maxRecoveryTime.String()
	}
	return "no snapshot complete within " + m.settings.maxRecoveryTime.String()
}

// expireEvents ends the event recoveries that took longer than the maximum
// recovery time, or that the API accepted and nothing of was heard for the
// snapshot-complete timeout since: their snapshot_complete is lost. One the API
// has not answered yet waits for its REST worker's own deadlines, and the
// maximum recovery time. A deferred one expires at the maximum recovery time
// too: the channel it waited for never came back. The maximum counts from when
// the recovery was asked for, whether it waited or not.
func (m *machine) expireEvents(mono time.Duration) {
	for _, e := range m.sortedEvents() {
		if e.accepted && m.stalledAmong(e.awaited, e.seen, mono) {
			// as for a recovery: a stuck callback holds the deadline
			e.heardAt = mono
		}
		var why string
		switch {
		case mono-e.askedMono > m.settings.maxRecoveryTime:
			why = m.maxTimeCause(e.receivedByAll())
		case e.accepted && mono-e.heardAt > m.settings.snapshotCompleteTimeout && !e.receivedByAll():
			why = "no snapshot complete, nor anything of it heard, within " + m.settings.snapshotCompleteTimeout.String()
		default:
			continue
		}
		m.counters.eventExpired++
		m.log.Debugf("Event recovery %d of %s: %s", e.requestID, e.eventID.ToString(), why)
		m.failEvent(e, types.RecoveryStatusTimedOut, errors.New(why))
	}
	var waiting []deferredEvent
	for _, d := range m.deferred {
		if mono-d.deferredAt <= m.settings.maxRecoveryTime {
			waiting = append(waiting, d)
			continue
		}
		m.expireDeferred(d)
	}
	m.deferred = waiting
}

// heard says what a session took may say the recovery in flight is still on its
// way to it, which puts off the deadline for its snapshot_complete: a message of
// its snapshot, or one the snapshot and its snapshot_complete queue behind (a
// live message or an alive sent before the request, or a snapshot message of an
// earlier recovery of the producer that failed or was given up, or of an event
// recovery asked for before it). This is evidence per session: nothing global is
// read. Only a session that awaits the recovery and has not seen its
// snapshot_complete is heard. An event recovery is put off the same way, by its
// own snapshot and by what queues ahead of it.
func (m *machine) heard(t *track, id uuid.UUID, generatedAt time.Time, requestID int) {
	mono := m.mono()
	for _, e := range m.eventRecoveries {
		if e.producerID == t.id && e.awaited[id] && !e.seen[id] && m.eventAhead(t, e, generatedAt, requestID) {
			e.heardAt = mono
		}
	}
	a := t.active
	if a == nil || !a.awaited[id] || a.seen[id] {
		return
	}
	if requestID == 0 {
		if !generatedAt.Before(a.requestedAt) {
			return
		}
	} else if !m.ahead(t, a, requestID) {
		return
	}
	a.heardAt = mono
}

// ahead reports whether a snapshot message of requestID is the recovery's own,
// or queued ahead of it: one of the recoveries or event recoveries of the
// producer that ended without completing, or an event recovery in flight, asked
// for before the one in flight. An event recovery asked for since is not: one
// after another they would hold a recovery whose snapshot_complete is lost for
// the maximum recovery time. Order is by when each was sent, never by the
// value of an id: the sequence number says it, not the clock, which can read the
// same for two requests.
func (m *machine) ahead(t *track, a *active, requestID int) bool {
	if requestID == a.requestID {
		return true
	}
	if e := m.eventRecoveries[requestID]; e != nil {
		return e.producerID == t.id && e.seq < a.seq
	}
	// what ended before the one in flight was asked for: the one in flight is the
	// only one at a time, so no order is read
	for _, e := range t.ended {
		if e.requestID == requestID {
			return true
		}
	}
	return askedBefore(t.endedEvents, requestID, a.seq)
}

// eventAhead reports whether a message a session took is the event recovery's own
// snapshot, or queued ahead of it: a live message or an alive generated before it
// was asked for, or a snapshot message of a recovery or an event recovery of the
// producer asked for before it, in flight still or ended without completing.
func (m *machine) eventAhead(t *track, e *eventActive, generatedAt time.Time, requestID int) bool {
	if requestID == 0 {
		return generatedAt.Before(e.requestedAt)
	}
	if requestID == e.requestID {
		return true
	}
	if a := t.active; a != nil && a.requestID == requestID {
		return a.seq < e.seq
	}
	if other := m.eventRecoveries[requestID]; other != nil {
		return other.producerID == t.id && other.seq < e.seq
	}
	return askedBefore(t.ended, requestID, e.seq) || askedBefore(t.endedEvents, requestID, e.seq)
}

// askedBefore reports whether the request id is one of list, sent before the
// request numbered seq.
func askedBefore(list []ended, requestID int, seq uint64) bool {
	for _, e := range list {
		if e.requestID == requestID {
			return e.seq < seq
		}
	}
	return false
}

// observeLate judges a live delivery, or an alive not held, that the session took on its
// current queue: older than the maximum inactivity when the session took it, by the
// producer's clock, it is late (judge). It runs before the delivery moves the lane's
// checkpoint, and whatever newer sample has been judged, so that the start is what the
// session had finished before it, and no on-time alive taken meanwhile hides it. jumped is read
// before the delivery's take and settle (lane.jumpedBy).
func (m *machine) observeLate(s *session, l *lane, t *track, generatedAt time.Time, taken Stamp, jumped priorJumps) {
	age, ok := m.lateAge(t, generatedAt, taken)
	if ok {
		m.judge(s, l, t, age, taken.mono, jumped)
	}
	if !m.offsetFresh(t, m.mono()) {
		m.lateUnknownAtClose(s, l, t, taken, jumped)
	}
}

// lateAge is the age that shows a delivery late: by ageOf while the current offset is fresh;
// when it has expired, the offset known at the take alone, which an alive that came after the
// take can bring back to fresh before the delivery is judged: lateness it showed is evidence
// all the same. Not ok when neither is known. Whether the lane is caught up, and the safety
// net, keep reading the freshness of the current offset.
func (m *machine) lateAge(t *track, generatedAt time.Time, taken Stamp) (time.Duration, bool) {
	switch {
	case m.offsetFresh(t, m.mono()):
		return m.ageOf(t, generatedAt, taken), true
	case taken.known:
		return taken.wall.Add(-taken.offset.at(taken)).Sub(generatedAt), true
	}
	return 0, false
}

// ageOf is how old a message generated at generatedAt was when the session took it: by the
// producer's clock as its alives show it now, and, when the alive channel knew an offset at the
// take, as that showed it: the larger of the two. Lateness is evidence that only grows: a
// delayed alive handled between the take and the judgment makes the offset larger and the age
// smaller, and must not take a late delivery back. With no offset known at the take, only the
// offset now judges. One rule for the running machine and the close, which share the handler.
func (m *machine) ageOf(t *track, generatedAt time.Time, taken Stamp) time.Duration {
	age := t.producerNow(taken).Sub(generatedAt)
	if taken.known {
		age = max(age, taken.wall.Add(-taken.offset.at(taken)).Sub(generatedAt))
	}
	return age
}

// lateUnknownAtClose says a delivery the close handles, whose age no fresh clock offset
// shows, is late: the running machine does not know its age either and does nothing, and
// the close errs earlier, the point taken back for a delivery that was on time, never kept
// past a late one. It is the one place the close judges where the running loop does not.
func (m *machine) lateUnknownAtClose(s *session, l *lane, t *track, taken Stamp, jumped priorJumps) {
	if !m.closing {
		return
	}
	m.lateFound(t, s, l, jumped.startOf(l.checkpointAt(taken.mono)), taken.mono, true)
	l.lateAsked = l.lateAsked.withAll(jumped.unfinished)
	l.repeat = l.repeat.earlier(jumped.repeat)
}

// holdLate keeps a late alive held behind a message not reported yet, to be judged once the
// session reports something taken after it (settle). Beyond maxHeld the oldest is judged at
// once, with the replay time known then: possibly less than there was.
func (m *machine) holdLate(s *session, l *lane, t *track, generatedAt time.Time, taken Stamp, jumped priorJumps) {
	age, ok := m.lateAge(t, generatedAt, taken)
	if !m.offsetFresh(t, m.mono()) {
		m.lateUnknownAtClose(s, l, t, taken, jumped)
	}
	if !ok || age <= m.settings.maxInactivity {
		return
	}
	l.held = append(l.held, heldLate{at: taken.mono, age: age, jumped: jumped})
	if len(l.held) > maxHeld {
		h := l.held[0]
		l.held = l.held[1:]
		m.judge(s, l, t, h.age, h.at, h.jumped)
	}
}

// judge says what a delivery the session took at at, age old, tells of the lane's queue.
// Late, it is a possible start of what the queue may have dropped: the checkpoint the lane
// had when it was taken, completions since accounted for (checkpointAt). It is genuine when
// the wait, less the time the session spent on replayed messages in it, is still longer
// than the limit: the queue was behind on its own. Every delivery counts, of whichever
// producer's replay it waited behind; nothing it is judged by is taken back later. A delivery
// that is the first the lane took after a clamped completion is late from the checkpoint the
// lane had before it, and keeps where the completion asked from (jumped).
func (m *machine) judge(s *session, l *lane, t *track, age, at time.Duration, jumped priorJumps) {
	limit := m.settings.maxInactivity
	if age <= limit {
		return
	}
	genuine := age-s.replayed.within(at-age, at) > limit
	// the replay of a completion at or before the take came off the queue ahead of it, and no
	// limit of the queue can have dropped it since, unless the completion was clamped: its
	// replay may have been dropped while the lane was late, and the first delivery taken after
	// it keeps its start if late (jumpedBy). The jumps after the take (a delivery held until
	// the session settled, judged after a completion it did not wait behind) are the other
	// starts the late start keeps (lateHeldStarts). Their unfinished starts are kept whatever their
	// relation to the late start: the completion handled after the take may have asked from
	// before the lane's checkpoint, and the queue may have lost its replay with the rest. They
	// join the bounded set (lateAsked, maxStarts): a retained pre-take start can fill it and
	// evict an in-window start (compacted), so a retry can skip what that start covered. A
	// completed timed recovery's repeat joins lane.repeat, the earliest kept, for one more
	// recovery to ask from.
	kept := l.jumps
	l.jumps = slices.DeleteFunc(slices.Clone(kept), func(j jump) bool { return j.at <= at })
	m.lateFound(t, s, l, jumped.startOf(l.checkpointAt(at)), at, genuine)
	for _, j := range kept {
		if j.at > at {
			l.lateAsked = l.lateAsked.withAll(j.unfinished)
			l.repeat = l.repeat.earlier(j.repeat)
		}
	}
	l.jumps = kept
	l.lateAsked = l.lateAsked.withAll(jumped.unfinished)
	l.repeat = l.repeat.earlier(jumped.repeat)
}

// sampleAtClose handles a sample the actor still held as it closed, as the running loop
// would have: it is the running handler (processed, sessionAlive) itself, called after the
// essential facts, against the clock offsets those facts set, the lanes they opened and the
// checkpoints they moved; a session they closed has no lane for it. A late live delivery or
// alive of a session's current queue is a start of its lane, so that the resume point
// published does not pass what the queue may have dropped before it. The machine is closing
// (m.closing); what differs from the running loop is only this:
//   - the safety net starts no reset: trigger notes the reset it would have made
//     (session.wouldReset, with what each lane's gap would have asked), and the lane stays marked
//     above the stale limit as the running sample marks it;
//   - a delivery whose age no fresh clock offset shows counts as late (lateUnknownAtClose).
//
// The checkpoints move as the running handler moves them (markOf), so the net's checks read the
// state it would. The published point does not move later while the feed closes: that is the
// publication rule (publishResumePoints takes only a point that goes back), not a frozen
// checkpoint.
func (m *machine) sampleAtClose(f fact) {
	switch f := f.(type) {
	case factProcessed:
		m.processed(f.session, f.gen, f.producer, f.generatedAt, m.markOf(f.producer, f.generatedAt, f.taken), f.taken, f.requestID)
	case factSessionAlive:
		m.sessionAlive(f.session, f.gen, f.producer, f.generatedAt, m.markOf(f.producer, f.generatedAt, f.taken), f.taken, f.subscribed, f.held)
	case factForeignMarker:
		// ends the time of a replayed message before it, as the running loop's handler does
		m.foreignMarker(f.session, f.taken)
	}
}

// lateFound says the lane is late where its queue may have lost messages to a queue
// length limit: it keeps from, the earliest while it stays late, or turns late again
// before it was used; at the time at, on the monotonic clock; genuine says the queue was
// behind on its own (see lane.genuine), and is never taken back. A lane with a gap that
// only its lateness opened and nothing has asked for yet takes it back into the start: a
// recovery sent into the renewed backlog could be cut from the queue with it. That gap
// came of a genuine spell, and the start stays one, with the starts the gap asked for again
// and its repeat. The start keeps the starts of the recoveries that ended without completing
// whose messages the queue may hold that it reaches back past (lateHeldStarts), and the earliest
// start to repeat of a completed one: the limit may have dropped those messages with the rest.
func (m *machine) lateFound(t *track, s *session, l *lane, from time.Time, at time.Duration, genuine bool) {
	if g := l.gap; g != nil && g.onlyLate && !(t.active != nil && g.seq <= t.active.covers) {
		from = earlierOf(from, g.from)
		l.lateAsked = l.lateAsked.withAll(g.asked)
		l.repeat = l.repeat.earlier(g.repeat)
		l.gap = nil
		genuine = true
	}
	if l.lateSet {
		l.lateFrom = earlierOf(l.lateFrom, from)
	} else {
		l.lateSet, l.lateFrom = true, from
	}
	asked, repeat := m.lateHeldStarts(t, s, l, l.lateFrom)
	l.lateAsked = l.lateAsked.withAll(asked)
	l.repeat = l.repeat.earlier(repeat)
	l.genuine = l.genuine || genuine
	l.lateAt = max(l.lateAt, at)
}

// seenLate says the lane's last sample shows it late, at the time at on the monotonic
// clock, whether or not that sample may set a new start (it may have been queued behind
// a replay): a gap that only its lateness opened and nothing has asked for goes back into
// the late start, as a request for it would reach the backlog the lane has just seen.
func (m *machine) seenLate(t *track, s *session, l *lane, at time.Duration) {
	if l.lateSet {
		// a late start kept is released only by a sample taken after the lane was last
		// found late, whether or not that finding may set a start
		l.lateAt = max(l.lateAt, at)
	}
	if g := l.gap; g != nil && g.onlyLate && !(t.active != nil && g.seq <= t.active.covers) {
		// the gap is taken back, genuine as it was (lateFound)
		m.lateFound(t, s, l, g.from, at, false)
	}
}

// checkDelay says whether a session processes the producer late: its last sample
// older than the maximum inactivity, or nothing taken for that long while alives say
// the producer sends. Each session is judged by what it took itself. A session that
// has taken nothing yet counts as on time. Late takes an up producer down; on time
// again brings it back. That is the producer's status, on every sample, a recovery's
// replay included.
//
// Where a lane was late from is kept by observeLate, from the deliveries that prove it,
// and here by a lane that takes nothing while alives flow on a bound queue for longer than
// the limit since its last delivery: from the checkpoint it had then. That silence is
// genuine when it outlasts the limit with the time the session spent on replayed messages
// taken out. No gap opens, and nothing is asked, while it is late: a recovery then would
// land behind the backlog, and could be dropped from the queue with it. The lane opens a
// gap from there when it is on time again, on the evidence of a sample taken on its queue
// within the limit with the producer's clock offset fresh, if the start is genuine; one
// that is not, every late delivery of it explained by replay traffic, is dropped then.
// Without that evidence it stays as it is. A lane whose open gap a recovery in flight covers
// keeps its late start instead of opening one: it would only join the covered gap and
// renumber it, and nothing could be asked before that recovery ends anyway. The producer then
// stays down until the recovery of it completes.
func (m *machine) checkDelay(t *track, mono time.Duration) {
	limit := m.settings.maxInactivity
	delayed := false
	opened := false
	held := false
	for _, s := range m.sessions {
		l := s.lane(t.id)
		if l == nil {
			continue
		}
		quiet := m.quiet(t, l, mono)
		l.late = m.isLate(t, l, mono)
		if l.late {
			m.seenLate(t, s, l, mono)
		}
		if quiet && m.bound(s) {
			// what the session spent on replayed messages meanwhile explains that much of
			// the silence, the one it is on now included
			since := l.silentSince(t)
			genuine := mono-since-s.replayed.until(since, mono) > limit
			m.lateFound(t, s, l, l.checkpointAt(l.lastAt), mono, genuine)
		}
		switch {
		case l.late:
			delayed = true
		case m.onTimeAgain(t, l, mono) && !l.genuine:
			// every late delivery of the spell was explained by replay traffic
			m.dropLateStart(l)
		case m.onTimeAgain(t, l, mono) && mono >= t.delayNotBefore && !(t.active != nil && l.gap != nil && l.gap.seq <= t.active.covers):
			m.lateAgain(t, l, mono)
			opened = true
		case m.onTimeAgain(t, l, mono):
			// on time, but the last recovery of what lateness may have dropped was sent
			// less than delayRecoveryEvery ago: the lane keeps its late start, and the producer
			// stays down for the delay, until the time allows
			held = true
		}
	}
	t.delayed = delayed
	switch {
	case (delayed || held || m.anyLateStart(t)) && !t.down:
		// a late start kept needs on-time evidence and its own recovery whatever the
		// current measurement says (the offset may have lapsed): the producer is down for it
		m.markDown(t, causeProcessingDelay)
	// not while a recovery of the producer is active: its completion (receipt and settlement of
	// every awaited session) is what brings the producer up, a closed session's gap gone or not
	case !delayed && t.down && t.cause == causeProcessingDelay && t.active == nil && !(opened || m.hasDownGaps(t) || m.anyLateStart(t)):
		m.markUp(t, causeDelayStabilized)
	}
	if t.told && t.toldDelayed != t.delayed {
		// the flag differs from the one the client last heard, with no change of the
		// producer's state to carry it: it is told on its own, with the cause the producer has
		m.tell(t, t.cause, true, t.delayed)
	}
}

// onTimeAgain says a lane that kept where it was late from is on time on evidence: a
// sample on its queue taken after it was last found late, within the limit, with the
// producer's clock offset fresh, and the lane not quiet.
func (m *machine) onTimeAgain(t *track, l *lane, mono time.Duration) bool {
	limit := m.settings.maxInactivity
	quiet := m.quiet(t, l, mono)
	return l.lateSet && l.hasAge && l.age <= limit && !quiet && l.sampledAt >= l.lateAt &&
		m.offsetFresh(t, mono) && !m.closing && !m.closed
}

// lateAgain says a lane that was late is on time: what its queue may have lost
// meanwhile is asked for. The gap is joined with the one open, with a new number, so a
// recovery in flight does not cover it. It is opened only when the producer's last
// recovery of such a gap was sent delayRecoveryEvery ago or more (checkDelay), or when a
// recovery goes out for another reason and covers it (request), and never while a recovery
// in flight covers the lane's open gap (checkDelay keeps the late start then). Taking an up
// producer down for the delay, it tells whether a lane is late now, not the flag of the last
// tick.
func (m *machine) lateAgain(t *track, l *lane, mono time.Duration) {
	alone := l.gap == nil || l.gap.onlyLate
	lateFrom := l.lateFrom
	if l.gap != nil && l.gap.fromLate {
		lateFrom = earlierOf(lateFrom, l.gap.lateFrom)
	}
	// a gap the net opened for its reset starts at the lane's start already, the late start
	// with it: joined, it stays the net's, with the net's cause, or the net's own request
	// would cancel the reset
	netsOwn := l.gap != nil && l.gap.pendingReset && !l.gap.from.After(l.lateFrom)
	cause := causeProcessingDelay
	if netsOwn {
		cause = l.gap.cause
	}
	l.gap = m.openGap(l.gap, l.lateFrom, netsOwn, cause)
	l.gap.fromLate, l.gap.lateFrom = true, lateFrom
	l.gap.onlyLate = alone
	l.gap.repeat = l.gap.repeat.earlier(l.repeat)
	// the recoveries whose messages the queue's limit may have dropped while the lane was
	// late: the recovery of the gap asks from no later than the earliest still inside the
	// window
	hadOver := t.active != nil && slices.Contains(l.gap.asked, t.active.after)
	l.gap.asked = l.gap.asked.withAll(l.lateAsked)
	if a := t.active; a != nil {
		// and the one in flight, asked after the late start was set or last moved: it is in
		// neither lateAsked nor the gap's asked once the late start is cleared, and the end of
		// the recovery (lateOverRecovery) finds no late start to keep it in. A start that was
		// not in the gap's asked before is marked, so the completion takes it off again
		marked := l.gap.lateOver == a
		l.gap.addAsked(starts{a.after})
		if !hadOver || marked {
			l.gap.lateOver = a
		}
	}
	// where the lateness may have dropped messages from, as for a lost queue: a seed the
	// client sets later does not move it
	if l.hasLoss {
		l.lossFrom = earlierOf(l.lossFrom, l.lateFrom)
	} else {
		l.hasLoss, l.lossFrom = true, l.lateFrom
	}
	l.lateSet, l.lateFrom, l.genuine, l.lateAsked, l.repeat = false, time.Time{}, false, nil, repeatStart{}
	m.log.Infof("Producer %d: a session is on time again; it asks for what it may have missed while it was late", t.id)
	if !t.down {
		m.markDownWithDelayed(t, causeProcessingDelay, m.anyLate(t, mono))
	}
}

// dropLateStart forgets a late start that is not genuine, the lane being on time again:
// what its spell waited behind was replay traffic.
func (m *machine) dropLateStart(l *lane) {
	l.lateSet, l.lateFrom, l.lateAsked, l.repeat = false, time.Time{}, nil, repeatStart{}
}

// quiet reports whether the lane has taken nothing of the producer for longer than the
// limit while the producer's alives say it sends: silent since its last take, or since the
// producer was enabled again when that is later (silentSince).
func (m *machine) quiet(t *track, l *lane, mono time.Duration) bool {
	return l.taken && mono-l.silentSince(t) > m.settings.maxInactivity && m.aliveRecent(t, mono)
}

// isLate reports whether the lane processes the producer late: its last sample older than
// the maximum inactivity with the producer's clock offset fresh, or nothing taken for longer
// than the limit while alives say the producer sends.
func (m *machine) isLate(t *track, l *lane, mono time.Duration) bool {
	return (l.hasAge && l.age > m.settings.maxInactivity && m.offsetFresh(t, mono)) || m.quiet(t, l, mono)
}

// anyLate reports whether a session's lane of the producer is late now.
func (m *machine) anyLate(t *track, mono time.Duration) bool {
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && m.isLate(t, l, mono) {
			return true
		}
	}
	return false
}

// silentSince is when, on the monotonic clock, the lane's silence starts: its last take, or
// the producer's last enable when that is later. The session dropped the producer's
// deliveries while the client had it disabled, and is no more silent for that; the disabled
// period is asked for as such (enabledAgain). A late start the lane kept from before the
// disable stays: only the silence since is measured from the enable.
func (l *lane) silentSince(t *track) time.Duration {
	return max(l.lastAt, t.enabledAt)
}

// anyLateStart reports whether a lane of the producer keeps where it was late from: a late
// start, a late alive held and not judged yet, or a genuine late start folded into a gap the
// safety net opened for a reset it has not made (which keeps no producer down by itself).
// Each keeps the producer down for the processing delay.
func (m *machine) anyLateStart(t *track) bool {
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && l.keepsLateStart() {
			return true
		}
	}
	return false
}

func (l *lane) keepsLateStart() bool {
	return l.lateSet || len(l.held) > 0 || (l.gap != nil && l.gap.pendingReset && l.gap.fromLate)
}
