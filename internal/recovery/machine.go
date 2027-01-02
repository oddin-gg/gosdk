package recovery

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/types"
)

// machine is every producer's recovery state and the rules that change it: the
// state machine the recovery actor runs. Each method is one fact, handled
// to the end before the next. What the machine decides goes out through the
// outbox, and the outcome of a request comes back as another fact. Nothing
// here blocks, locks, reads the time on its own or calls the client.
//
// Gaps. A gap is what a session may be missing of a producer's messages, and
// where it starts. A session's queue loses what it held when the connection or
// its channel goes: that gap starts at the session's checkpoint, the running
// maximum of the timestamps of the live messages and subscribed alives it has
// finished, or the time of the request whose snapshot_complete it has seen. A
// producer that stops sending (an alive that says the feed is unsubscribed, or
// no alive for too long) leaves a gap in every session from its last
// subscribed alive, which says everything before it was sent, or from its
// first alive when no alive was subscribed; the queues still hold whatever
// they had. A recovery starts from the oldest open gap.
// Snapshot messages never move a checkpoint, and a gap keeps its start until a
// recovery that covers it completes, so asking again starts from the same
// point as the first time. The oldest of the open gaps' starts and the
// sessions' checkpoints is the producer's resume point: where a client that
// restarts resumes from, published through publishResumePoints.
//
// A producer the client disables and enables again leaves every session a gap from where
// it had got to at the disable: its sessions dropped what it sent meanwhile. The machine sees
// no event of either; it reads the producer's enable epoch, which counts every change, before
// what can move a checkpoint and at each tick (seeEnabling), so a disable and an enable between
// two readings show as well.
//
// Recoveries. A producer has at most one recovery in flight; whatever happens
// meanwhile joins it. A recovery covers the gaps open when it was asked for. It
// completes once every session that receives the producer has seen its
// snapshot_complete; a gap opened later asks for one more. A loss that takes
// the recovery's own snapshot with it (the connection, or the channel of a
// session that has not seen the snapshot_complete yet) gives it up, and a new
// one is asked for. So does a gap of the producer's, which may have lost the
// request: an alive still unsubscribed after the API accepted it, or no alive
// for too long; the next alive asks again. A recovery is asked for only while
// an alive says the producer is there, the transport has reported the
// connection up, and every session that receives the producer has a bound
// queue. One that fails, or times out (no snapshot_complete within the
// snapshot-complete timeout once nothing more of it comes, or within the
// maximum recovery time at all), is asked for again with backoff, at most
// recoveryReissues times in a row; after that the producer stays down and the
// request is repeated at a slow, steady pace until it succeeds or an alive
// arrives after a gap.
//
// Time. Every duration the machine measures between two local events
// (a producer's inactivity, a request's deadlines, the backoffs) runs on the
// monotonic side of the clock, so a step of the wall clock neither fires a
// deadline nor holds one back. What the machine publishes and what it compares
// with a producer's own timestamps (the clock offset, the cap at the
// producer's now) is wall time. A step of the wall clock after an offset was
// measured would read as an age, so the offset is moved by the step where it is
// read: see clockOffset.at. Every time.Time the machine compares is wall time only:
// the stamps are made so (stampOf), the client's start is taken so, and a producer's
// stamps are parsed from the feed; Go's monotonic reading in a time.Time from
// time.Now would compare two of them by itself, against the wall clock after a step.
//
// Event recoveries. The client may ask for one event's messages again, odds
// only or stateful; any number run beside a producer's recovery, and each is
// its own request. One asked for while another of the same event and kind is
// in flight is that one; a producer has at most maxPendingEventRecoveries in
// flight, and one more is refused. An event recovery waits for the
// snapshot_complete of every session that receives the event when it was asked
// for (a session with a lane of the producer, and for the specified-events
// interest bound to the event's canonical replay key), and completes once each
// has seen it and settled through it (every replay message the session handed
// to its subscription before the marker is admitted to its buffer). A marker
// says the API took the request, whatever it answers later: the recovery can
// complete before the API answers, and a later answer changes nothing. While
// the feed is running, a session that closes stops being waited for: one that
// saw the marker and settled through it before closing is a delivery witness,
// one that closed before settling is not. It does not wait for the producer to
// be up, and a producer going down does not end it: only the loss of a queue
// of a session that has not seen its snapshot_complete does (the connection or
// the channel; the transport reports a connection drop per session), since
// that takes its snapshot_complete with it. connectionDown, which only the
// tests drive, abandons every event recovery in flight. It fails
// when the API refuses it before a marker is received and times out at the
// maximum recovery time, or when it still awaits a marker and nothing of it is
// heard for the snapshot-complete timeout after the API accepted it or a marker
// was received (once every awaited session has taken its marker, only the
// maximum recovery time bounds the settlement). One asked for while a session
// that receives the event has no queue bound waits for it, since its snapshot
// could go to either queue or to none,
// and is asked for once the queue is back. Whatever is in flight when the feed
// closes fails (its handle ends Failed with ErrManagerClosed, which matches the
// public ErrAlreadyClosed), and one asked for once the feed is closing is
// refused. A producer the catalog has disabled is no reason to refuse one.
//
// The safety net. A session whose live messages of a producer stay older than the
// stale limit, by the producer's clock, for the stale window is too far behind:
// the broker's queue for it holds a backlog that only grows. The net first asks
// for a recovery of every producer the session receives that the catalog has
// enabled, from the session's checkpoint, and once the API has accepted them all it
// replaces the session's channel, which drops the queue and what it held. The
// recoveries are then asked for again, as for a lost queue, since part of what
// they sent went with the old queue, and any other recovery of those producers still
// in flight, asked before the reset, is given up for the same reason.
//
// The net starts only when every one of those producers can be asked for now. A
// reset drops the backlog of all of them, and the recovery of one that could not be
// asked for now would start later, from a window that has moved on, and repeat
// nothing of it. A producer that is silent, in backoff or waiting for its slow
// retry, with a recovery in flight, or held back by a session without a bound queue,
// so holds the net back for every session that receives it: the net waits, with no
// request, gap, lagging or backoff, and acts on a later sample. A recovery of the
// net's that ends before the reset is made, however it ends, cancels the reset. The net measures against the offset of the
// producer's clock taken on the alive channel, and is off while that is stale. It
// is paused for a producer while a recovery of it is in flight or a gap is open,
// while the session's reset is pending or under way, and for messages taken before
// the last recovery ended: a snapshot ahead of a live message makes it old on every
// session. A session is reset at most safetyNetResets times per safetyNetCooldown,
// with a backoff that doubles between resets; once spent it is lagging, which is a
// warning only and takes no producer down by itself (a session that processes a
// producer later than the maximum inactivity keeps it down for that delay all the
// same). A request of the net's that the API does not accept or that times out, a
// recovery of it given up or completed, or a producer that is disabled before its
// request is accepted, cancels the reset, and the net waits before it tries again: 1,
// 2 or 4 minutes, by the resets already made within the cool-down, as between resets.
// So does a snapshot_complete of the session's own for one of the recoveries it waits
// for: the session has what it sent. A lost connection or channel cancels it too, but
// starts no backoff: it is no failure of the net's. The
// snapshot_completes of a session whose reset is under way are ignored, since they
// come from the queue being replaced, and the reset gives every lane of the session a
// new gap, so that no recovery asked before it can close it.
//
// A session is not reset when its checkpoint of any producer the catalog has enabled
// lies before where that producer's recovery would start, clamped to its stateful
// recovery window, or within resetReserve of that start (resetWindowMargin, at most half
// the window, plus edgeMargin, a minute, at most a quarter of the window, where the
// recovery after the reset starts once the window has passed the checkpoint): what
// the reset drops of it no recovery repeats. A client's pending rewind
// of the producer does not count in that check, so a rewind that stays does not keep
// the session lagging. But the recoveries the net asked for start at the earlier of
// the rewind and the checkpoint, clamped, and what they replay before the checkpoint
// is in the old queue only: the last acceptance cancels the reset when the start of
// one of them lies before the window start now plus the reserve, and they finish on
// the queue as it is, which clears the rewind. The margin covers the
// time from the last acceptance to the recovery asked into the new queue, during
// which the window moves on; it is a margin, not a proof. With a window of four minutes
// or less the reserve is three quarters of the window: a backlog of such a producer that
// began before the last quarter of the window (15 seconds for a window of a minute) keeps
// the session from being reset. The session is lagging
// instead, with a warning of its own for the episode, and nothing is asked. The same
// check is made when the last acceptance arrives; a reset that fails it is cancelled. Once the feed is closing the resets waiting for the API
// are cancelled, and an acceptance handled after that makes none.
//
// Another session of a producer without a bound queue (its channel is lost, or its
// reset is under way) is one of the reasons a producer cannot be asked for now: its
// recovery cannot be asked for until that queue is back, by when the window may have
// moved past the checkpoint. A reset waiting for the API when it happens is cancelled,
// by the loss of the recovery or at the last acceptance.
//
// The last acceptance makes the reset from what holds then, not from what held when
// the net asked: each enabled producer of the session must have, in flight and
// accepted, the very recovery the net asked for; one enabled since has none that
// covers what the reset drops of it, and cancels the reset. So does an offset of a
// producer's clock that is no longer fresh by the rule of the stale samples (offsetFresh).
// So does a gap that has
// opened since, which the recovery asked for does not cover: the producer's ordinary
// recovery goes first. Each of these cancellations starts the net's backoff.
//
// The stale window counts only time spent stale: one that began before the last
// recovery of the producer ended starts again, a recovery that took no sample of the
// session included, and so does one that began before an alive refreshed an offset
// that had lapsed (two alive intervals without one); samples taken until then are no
// samples of the net's. Both are the track's pausedUntil.
//
// The zero time.Time stands for "none" where a time is optional, and for "a
// full snapshot" where it is a gap's start or a request's.
//
// Not safe for concurrent use: the recovery actor's goroutine is the only one
// that calls it.
type machine struct {
	catalog  producerCatalog
	settings recoverySettings
	out      outbox
	clock    Clock
	log      *log.Logger
	// nextID gives a request id that is not in use by a request in flight.
	nextID func() int
	// seq is the sequence number of the last request sent: what orders requests,
	// since two can be sent at one reading of the clock.
	seq      uint64
	counters machineCounters

	// tracks is every producer the machine knows, in the order it learned them.
	tracks []*track
	byID   map[int]*track
	// sessions are the sessions of the client, in the order they opened.
	sessions []*session

	started bool
	// closing says the feed is closing: from then on a resume point is
	// published only when it goes back, so sessions closing one by one at
	// shutdown cannot carry it past what one of them had left.
	closing bool
	// settled says the close has handled and judged everything it was given (settleAtClose):
	// the resume point is decided over the settled state.
	settled bool
	// closed says the feed has closed: nothing is asked for after it.
	closed bool
	// startedAt is when the feed opened, on the monotonic clock.
	startedAt time.Duration
	// startReading is the clock's reading at the start, from which a cold start counts the
	// initial snapshot interval back, for a producer learned after the start too (addTrack).
	startReading Stamp
	// connected says the transport has reported its connection up with every
	// session's channel bound: not before its first up, so the first recovery
	// cannot go out to queues that do not exist yet.
	connected bool
	// gapSeq is the number of the last gap opened; a recovery covers the gaps
	// up to the number at its start.
	gapSeq uint64
	// resetSeq is the number of the last reset the safety net set out to make.
	resetSeq uint64

	// eventRecoveries are the event recoveries in flight, by request id.
	eventRecoveries map[int]*eventActive
	// deferred are the event recoveries asked for while a session that receives
	// the producer awaited its channel, in the order they were asked for. Each
	// has its request id already, which no other request takes.
	deferred []deferredEvent

	// far judges the clock of the alives handed to alive, the entry that no gate of the
	// alive channel has judged, as the actor's judges those it hands to aliveOfEpoch.
	far farClocks
}

// machineCounters count what happened, for tests and logs.
type machineCounters struct {
	requested          int
	reissued           int
	completed          int
	failed             int
	timedOut           int
	abandoned          int
	unknownCompletions int
	unknownProducers   int
	eventRequested     int
	eventRefused       int
	eventNoReceiver    int // of eventRefused, the refusals because no session receives the event
	eventExpired       int
	eventAbandoned     int
	// resets are the resets the transport made; resetRequestsFailed the resets
	// the net gave up because a recovery it asked for was refused, failed or
	// became unnecessary; lagging how often a session began to lag.
	resets              int
	resetRequestsFailed int
	lagging             int
}

func newMachine(
	catalog producerCatalog,
	settings recoverySettings,
	out outbox,
	clock Clock,
	logger *log.Logger,
	nextID func() int,
) *machine {
	m := &machine{
		catalog:  catalog,
		settings: settings,
		out:      out,
		clock:    clock,
		log:      logger,
		nextID:   nextID,
		byID:     make(map[int]*track),

		eventRecoveries: make(map[int]*eventActive),
	}
	for _, producer := range catalog.producers() {
		m.addTrack(producer, clock.Now())
	}
	return m
}

// ---- the lifecycle

// enableReading is a producer's enabled state and enable epoch in one reading, the epoch
// unknownEpoch for a reading that failed.
type enableReading struct {
	enabled bool
	epoch   uint64
}

// sessionOpened registers a session whose queue is bound, before or after
// start. A session whose interest has a lane gets one for every producer it
// covers. openedAt is a reading of the clock taken by the caller before the
// session's queue is bound, so no message in the queue is older than the
// lane's checkpoint; registered is the reading of each producer's enabled state the
// caller took then too, before the session could drop a delivery of a disabled producer
// (missedToggle). A producer it has no reading of is judged by the machine's reading alone.
func (m *machine) sessionOpened(id uuid.UUID, interest types.MessageInterest, openedAt Stamp, registered map[int]enableReading) {
	m.openSession(id, interest, nil, openedAt, registered, true)
}

// sessionOpening registers a session whose queue is not bound yet, as
// sessionOpened does: nothing is asked for its producers, and no event
// recovery of theirs is sent, until channelReopened says the queue is bound. A
// recovery asked for before would send its snapshot to a queue that does not
// exist, and its snapshot_complete with it.
func (m *machine) sessionOpening(id uuid.UUID, interest types.MessageInterest, openedAt Stamp, registered map[int]enableReading) {
	m.openSession(id, interest, nil, openedAt, registered, false)
}

// sessionOpeningFor is sessionOpening for a session whose interest is restricted to specific
// events: events are the ones it is bound to, the only events whose messages it receives.
// The set is of no concern to a session of any other interest, which receives its producers
// whole.
func (m *machine) sessionOpeningFor(id uuid.UUID, interest types.MessageInterest, events map[types.URN]struct{}, openedAt Stamp, registered map[int]enableReading) {
	m.openSession(id, interest, events, openedAt, registered, false)
}

func (m *machine) openSession(id uuid.UUID, interest types.MessageInterest, events map[types.URN]struct{}, openedAt Stamp, registered map[int]enableReading, bound bool) {
	if m.session(id) != nil {
		m.log.Warnf("Session %s opened twice; the second is ignored", id)
		return
	}
	s := &session{id: id, interest: interest, events: events, eventKeys: eventKeysOf(events), lost: !bound, openedAt: openedAt, registered: registered}
	m.sessions = append(m.sessions, s)
	if !hasLane(interest) {
		// a client's alive-only session receives no producer's messages: no
		// lane, so its channel's loss and its pace take no producer down, and
		// no recovery waits for its snapshot_complete
		return
	}
	for _, t := range m.tracks {
		if interest.IsProducerInScope(t.producer) {
			// one reading decides: it acts on a change for the lanes there are, and the new
			// lane is judged by it against the reading taken at the registration
			enabled := m.seeEnabling(t)
			l := m.addLane(s, t, openedAt)
			reading, read := registered[t.id]
			m.missedToggle(t, l, reading, read, enabled)
		}
	}
	for _, l := range s.lanes {
		if l.gap != nil {
			m.maybeRequest(m.byID[l.producer], m.mono())
		}
	}
}

// addLane gives the session a lane of the producer.
//
// Before start, a lane has nothing yet: start gives it its gap. After it, the
// lane of a producer that has not completed a first recovery gets the same gap
// the lanes got at start, from the client's seed, so what it never received is
// asked for. A lane of a producer that has recovered starts at the producer's
// now, with no gap: it has nothing from before it, and misses nothing a
// recovery could bring; its checkpoint is that reading of the producer's clock
// at openedAt, as a point may be placed at it (pointNow), the reading taken
// before the session's queue was bound.
func (m *machine) addLane(s *session, t *track, openedAt Stamp) *lane {
	l := &lane{producer: t.id}
	s.lanes = append(s.lanes, l)
	if !m.started {
		return l
	}
	// a session that opens while a full snapshot is in flight is not awaited by it
	l.missedFull = t.active != nil && t.active.after.IsZero()
	if !t.everRecovered {
		l.gap = m.openGap(nil, m.seedAt(t, openedAt), false, causeSessionOpened)
		l.checkpoint = l.gap.from
		// a producer that is up with a recovery to make is down until it is made
		m.markDown(t, causeSessionOpened)
		return l
	}
	l.checkpoint = t.pointNow(openedAt)
	return l
}

// missedToggle judges a lane the session got after its registration, whose consumer may have
// taken deliveries since and dropped those of a disabled producer, by the reading of the
// producer's enabled state taken at the registration (registered) and the machine's reading
// at the lane (enabled, the one seeEnabling just took). A disable and an enable since the
// registration may have been read before the lane was there, by a fact queued ahead of the
// session's: they are acted on for the lanes there were, and the new lane is owed its own gap.
//
//   - The epoch has moved since the registration, or the registration's reading failed, and
//     the producer reads enabled: the session may have dropped what the producer sent while it
//     was disabled, and the lane gets a gap from where it opened, as at an enable (enabledAgain).
//   - The producer reads disabled: the lane's start is its disabled start, as for any lane of a
//     producer disabled (rememberMissingDisabledStarts), and the enable asks from it.
//   - The machine's reading failed: the lane remembers its start as for a reading that fails
//     (rememberDisabledStarts), and the next good reading decides; but a change since the
//     registration that the last good reading had already acted on, with the producer enabled,
//     owes the gap now, as no later reading shows it again.
//
// A producer the registration has no reading of (read false), one the catalog did not have as
// the session registered, has no epoch to compare: no change since the registration is owed for
// it, and the machine's reading alone decides, the disabled start of a producer it reads
// disabled or whose reading failed. Its zero value, the first epoch, would count as a change for
// a producer enabled since, and take it down for a disabled period it never had.
//
// Before the start, nothing: the start gives every lane its seed, and the first reading after
// it the disabled start of a producer still disabled.
//
// The epoch has moved when the last good reading's differs from the registration's: a failed
// registration reading has unknownEpoch, which is no producer's, and so has moved. Both cases
// that owe the gap have a good reading (epochKnown): the machine's at the lane, or with that one
// failed, an earlier one.
func (m *machine) missedToggle(t *track, l *lane, registered enableReading, read, enabled bool) {
	if !m.started {
		return
	}
	moved := read && t.epochSeen != registered.epoch
	switch {
	case t.epochUnread && moved && t.epochKnown && t.enabledSeen, !t.epochUnread && enabled && moved:
		from := l.start()
		l.gap = m.openGap(l.gap, from, false, causeEnabledAgain)
		l.lose(from)
		m.log.Infof("Producer %d enabled again since a session registered: what the session dropped meanwhile is asked for", t.id)
		m.markDown(t, m.gapCause(t))
	case !enabled:
		l.disabledSet, l.disabledFrom = true, l.start()
	}
}

// sessionClosed removes a session: it leaves the checkpoints and the
// completions at once, so a recovery that waited only for it completes. While the
// feed is closing, which is when the sessions close, it updates the recovery state as
// the running machine does (a recovery that waited only for it completes or ends, a
// producer with nothing missing is rearmed and brought up), with the request, status and
// end notifications suppressed (quietOutbox). The event recoveries are left to close().
// An event recovery a session dropped that nobody is awaited for waits for the API's
// answer only while a session that dropped it is still open: when the last one has
// closed, it ends at that close, for the drop.
func (m *machine) sessionClosed(id uuid.UUID) {
	s := m.removeSession(id)
	if s == nil {
		return
	}
	mono := m.mono()
	out := m.out
	if m.closing {
		// the state is the running machine's: a recovery that waited only for this session
		// completes or ends on the closure, with the jumps and the ends that makes. What the
		// outside would hear of it is not sent (quietOutbox)
		m.out = quietOutbox{out}
		defer func() { m.out = out }()
	}
	for _, l := range s.lanes {
		t := m.byID[l.producer]
		a := t.active
		if a != nil && a.awaited[id] {
			// a session that took the marker and settled through it has delivered what the
			// recovery replayed to it; one that took it and closed before settling is no
			// witness: its replay may still have been unadmitted and discarded at the close
			switch {
			case a.seen[id] && a.settled[id]:
				a.delivered = true
			case a.seen[id]:
				a.closedUnsettled = true
			}
			delete(a.awaited, id)
			delete(a.seen, id)
			delete(a.settled, id)
			// a snapshot_complete stands for the API's acceptance (a.accepted is set by the
			// first receipt); with none seen, and none left to wait for, the API's answer decides
			if a.ready() && a.accepted {
				// complete gives it up, not completes it, when the last session left after
				// taking the marker without settling through it and none delivered
				m.complete(t, a, mono)
			}
		} else if a == nil {
			m.upIfNothingMissing(t)
		}
	}
	m.releaseDeferred()
	if m.closing {
		// the event recoveries fail as the feed closes (close), the outcome the client hears
		return
	}
	for _, e := range m.sortedEvents() {
		if !e.awaited[id] {
			// the last session that dropped it closes, after the others did: nobody is left
			// that could still be answered, so it ends as the close of the last awaited one
			// would have ended it
			if e.discarded[id] && len(e.awaited) == 0 && e.ready() && !m.discardedOpen(e) {
				m.eventNoneAwaited(e)
			}
			continue
		}
		// a session that closed with the marker received but not settled through is no
		// witness: its replay may still have been unadmitted and discarded at the close
		if e.seen[id] && e.settled[id] {
			e.delivered = true
		}
		delete(e.awaited, id)
		delete(e.seen, id)
		// as for a recovery: with no snapshot_complete seen, and none left to wait
		// for, the API's answer decides (a snapshot_complete seen has accepted it);
		// with none left, eventNoneAwaited says whether it completed; a request none received
		// and no session dropped does not wait for the API's answer, which no session is
		// left to make use of (one a session dropped that is still open is ended by its
		// marker or the answer; one whose session has closed since has no one to wait for)
		if e.ready() && (e.accepted || (len(e.awaited) == 0 && !m.discardedOpen(e))) {
			if len(e.awaited) == 0 {
				m.eventNoneAwaited(e)
			} else {
				m.eventCompleted(e)
			}
		}
	}
}

// start opens the feed: every session misses everything before now, from the
// recovery point the client set, or from nothing, a full snapshot. Each producer
// asks at its first alive once the transport has reported its first
// connectionUp.
//
// A gap a session's lane got before (the connection down or its channel lost,
// told before the start) is replaced, not joined: nothing was received before
// the start, so there is nothing more to miss than the seed says, and joining
// it at the checkpoint the lane started from would ask for a full snapshot.
//
// Each producer's change of its enabled state not read yet is placed no earlier than now
// (track.readAt). The first reading after the start, connectionUp's in the same fact, finds
// a producer disabled before it disabled (disabledBeforeFirstAlive).
func (m *machine) start() {
	if m.started {
		return
	}
	m.started = true
	m.startedAt = m.mono()
	for _, s := range m.sessions {
		for _, l := range s.lanes {
			l.gap = m.openGap(nil, m.seed(m.byID[l.producer]), false, causeStarting)
			l.hasLoss = false
			// the start it got (an initial interval counted back from now, say)
			// is where a later loss starts too, while the session has processed
			// nothing to move it
			l.checkpoint = l.gap.from
		}
	}
	at := m.clock.Now()
	m.startReading = at
	for _, t := range m.tracks {
		// nothing before the start counts: a change not read yet is placed no earlier
		t.readAt, t.readAtSet = at, true
		m.setColdStart(t)
	}
}

// setColdStart gives a track the start a cold start asks from: the initial snapshot interval
// counted back from the feed's start reading, the same for a producer the machine learns
// after the start as for one it had then.
func (m *machine) setColdStart(t *track) {
	if m.settings.initialSnapshot > 0 {
		t.coldStart = m.startReading.Wall().Add(-m.settings.initialSnapshot)
	}
}

// close is the end of the feed: the event recoveries in flight have failed with
// errFeedClosing, and so have the ones that waited for a channel; the actor
// reports each handle Failed with ErrManagerClosed (matching the public
// ErrAlreadyClosed). Nothing is asked for after it.
func (m *machine) close() {
	m.closed = true
	for _, e := range m.sortedEvents() {
		m.endEvent(e, types.RecoveryStatusFailed, errFeedClosing)
	}
	for _, d := range m.deferred {
		m.failDeferred(d, errFeedClosing)
	}
	m.deferred = nil
}

// beginClosing says the feed has begun to close: from now on the published
// resume points only go back. A session that closes takes its checkpoint out of
// the point; at shutdown that would move the point past its unprocessed
// messages, and the point the client persists would depend on the order the
// sessions close in. A gap opened meanwhile still takes the point back.
//
// The resets that wait for the API are cancelled: an acceptance still queued is
// handled as the recovery's, and drops nothing, since a reset then would take what
// the shutdown is about to settle. The running machine would make it, so it counts as one the
// closing refused (noteWouldReset).
//
// A lane that has turned quiet since the last look at the clock keeps where it was late
// from, as the next look would have kept it (quietAtClose); the actor looks again after
// each essential fact it handles at the close (quietLanesAtClose), since an alive queued
// can make a lane quiet that the stale alives handled before it did not.
func (m *machine) beginClosing() {
	m.closing = true
	mono := m.mono()
	for _, s := range m.sessions {
		if s.pending != nil {
			// a reset awaiting the API's acceptance is one the running machine makes when it
			// comes: what each lane's gap asks is read now, before the cancel closes the gaps
			m.noteWouldReset(s)
			m.cancelReset(s, mono)
		}
		m.quietAtClose(s, mono)
	}
}

// reconcileEnabling reads each producer's enable epoch as a tick does (seeEnabling), at the
// close: a disable or an enable since the last reading gives the lanes the disabled period's
// start and gap before the queued facts are handled. A toggle after this is out of scope of the
// resume point's guarantee.
func (m *machine) reconcileEnabling() {
	for _, t := range m.tracks {
		m.seeEnabling(t)
	}
}

// settleAtClose is the last step of the close, after every fact the actor was given is handled:
// each late alive a lane still holds is judged as the take that settles it would judge it, with
// the age and the take time it was stored with (settle), so its late start and the starts it
// keeps (lateAsked) are in the state; and the resume point is from now on decided over this
// settled state (owesFullSnapshot). A recovery still in flight is ended first, as a given-up one
// is (giveUp), so the gaps, the late lanes and the jumps hold every start the next request would
// ask from; it sends nothing (quietOutbox).
func (m *machine) settleAtClose() {
	// a recovery still in flight ends as the running machine ends one that is given up, with
	// nothing sent (quietOutbox): the starts the next request would ask are in the state the
	// point is read from
	func() {
		out := m.out
		m.out = quietOutbox{out}
		defer func() { m.out = out }()
		for _, t := range m.tracks {
			m.giveUp(t, m.mono(), "the client is closing", false)
		}
	}()
	for _, s := range m.sessions {
		for _, l := range s.lanes {
			held := l.held
			l.held = nil
			if t := m.byID[l.producer]; t != nil {
				for _, h := range held {
					m.judge(s, l, t, h.age, h.at, h.jumped)
				}
			}
		}
	}
	m.settled = true
}

// quietAtClose keeps where each lane of the session that has turned quiet since the last
// look at the clock was late from, as that look would (checkDelay): the close comes before
// the next, and the published point goes back to it.
func (m *machine) quietAtClose(s *session, mono time.Duration) {
	if !m.bound(s) {
		return
	}
	for _, l := range s.lanes {
		t := m.byID[l.producer]
		if t == nil || !m.catalog.enabled(t.id) || !m.quiet(t, l, mono) {
			continue
		}
		since := l.silentSince(t)
		genuine := mono-since-s.replayed.until(since, mono) > m.settings.maxInactivity
		m.lateFound(t, s, l, l.checkpointAt(l.lastAt), mono, genuine)
	}
}

// quietLanesAtClose is quietAtClose for every session, after an essential fact the close
// handled: a fresh alive among them makes a lane quiet that the stale ones did not, and a
// session's closure after it would take the lane, and where it was late from, away.
func (m *machine) quietLanesAtClose() {
	mono := m.mono()
	for _, s := range m.sessions {
		m.quietAtClose(s, mono)
	}
}

// producerGapStartsWithAlive tells earliest where the producer's gap would start were an
// unsubscribed alive with mark left unhandled at the close and handled now: the start
// producerGapStart gives it. It is for an alive left unhandled at the close.
func (m *machine) producerGapStartsWithAlive(producerID int, mark time.Time, earliest func(int, time.Time)) {
	if t := m.byID[producerID]; t != nil {
		earliest(producerID, t.producerGapStart(mark))
	}
}

// quietStartsWithAlive tells earliest where each lane of the producer would be late from were
// an alive the producer sent, received at received on the monotonic clock, handled now: a lane
// it makes quiet (quietAtClose) is late from the checkpoint it had at its last take. It is
// for an alive left unhandled at the close.
func (m *machine) quietStartsWithAlive(producerID int, received time.Duration, earliest func(int, time.Time)) {
	t := m.byID[producerID]
	mono := m.mono()
	limit := m.settings.maxInactivity
	if t == nil || !m.catalog.enabled(t.id) || mono-received > limit {
		return
	}
	for _, s := range m.sessions {
		if l := s.lane(producerID); l != nil && m.bound(s) && l.taken && mono-l.silentSince(t) > limit {
			earliest(producerID, l.checkpointAt(l.lastAt))
		}
	}
}

// unhandledAtClose says the actor closed with facts still queued that it did not
// handle: each published resume point goes back to the producer's last subscribed
// alive, and to the earliest time among the facts left that could have taken it back
// further (backTo, by producer): the start the client set, and the mark of an alive,
// whichever alive it is, since an unsubscribed alive opens its gap from the safe point
// there is, a subscribed alive left before it moves that safe point, and with none from
// the producer's first alive, or from the alive's own mark when that is earlier (the
// actor adds that start for each unsubscribed alive left); and where a lost or replaced
// queue would open its lanes' gaps (lossStart), which a completion that moved a checkpoint
// past a delivery not reported yet puts before both. Nothing else left can take a point
// back: a session opened among them starts from the point there is. A producer that has had a full snapshot
// asked since the feed started, or whose seed is the zero time with the first recovery not completed, takes the zero time
// instead: no reasoning about what the facts left would do to its lanes. The rule gives the point the facts would, or an earlier one: it is never
// later than handling them would have made it, and where it cannot tell it goes
// earlier, as every point only goes back once the feed is closing. A producer with no
// point published, because the feed never started or no session received it, keeps the
// client's start.
func (m *machine) unhandledAtClose(backTo map[int]time.Time) {
	for _, t := range m.tracks {
		if t.published == nil {
			continue
		}
		floor := *t.published
		if !t.safePoint.IsZero() {
			floor = earlierOf(floor, t.safePoint)
		}
		if at, ok := backTo[t.id]; ok {
			floor = earlierOf(floor, at)
		}
		unbacked := !t.everRecovered && m.clientStart(t).IsZero()
		switch {
		case t.fullAsked || unbacked && m.settings.initialSnapshot == 0:
			// a full snapshot was asked since the feed started, or the point is not backed by a
			// completed recovery and its zero seed is a full snapshot (no initial snapshot
			// interval, the first recovery pending): what the facts left would do to the
			// lanes is not reasoned about, the point is the zero time
			floor = time.Time{}
		case unbacked && !t.coldStart.IsZero():
			// with an initial snapshot interval the zero time is a cold start, which asks the
			// interval back from its own now, later than the seed: the start the cold start
			// asked from is the earliest safe point (publishResumePoints)
			floor = earlierOf(floor, t.coldStart)
		}
		if floor.Equal(*t.published) {
			continue
		}
		m.log.Warnf("The recovery actor closed with facts it could not handle: producer %d resumes from %s",
			t.id, fmtResume(floor))
		t.published = &floor
		m.out.resumePoint(t.id, floor)
	}
}

// fmtResume is a resume point for the log.
func fmtResume(point time.Time) string {
	if point.IsZero() {
		return "a full snapshot"
	}
	return point.UTC().Format(time.RFC3339Nano)
}

// rewind is the client setting the producer's recovery start after the feed has
// started; the zero time never reaches it, it does nothing.
//
// Until the producer has completed a first recovery its start is the seed, and a value
// the client sets replaces it: the lanes that got the seed gap start from the new
// value, unless a loss of their queue opened the gap from an earlier checkpoint, or a
// recovery they dropped left them the producer's own gap, which a start never moves, and
// so does every lane opened later. A value the seed already
// has does nothing. The recovery that is in flight, if any, keeps what it asked for,
// and does not close the new start: one more is asked for from it.
//
// Once the producer has recovered, the point the client sets only lowers the next
// recovery's start: it opens no request by itself, it is a gap that does not trigger
// one, folded into the start of the next request and into the published resume point,
// and closed only when a recovery that covers it completes, so a failed request keeps
// it. A point later than the one the producer is at is ignored, with a warning, and
// the point it is at, which the client set already or a loss left, does nothing.
//
// Before the start the client's value is the seed, which the actor reads as the feed
// opens.
//
// at is the reading of the clock the client's goroutine took as it set the value, before
// the machine reads anything for it: the producer's now then is where reseed caps the
// value, not the now at which the machine moves the lanes (reseed).
func (m *machine) rewind(producerID int, to time.Time, at Stamp) {
	if !m.started {
		return
	}
	// a producer the machine learns from the client's start: its lanes take the start capped
	// at the producer's now as the client set it, as reseed caps it, and not as the machine
	// handles it, which they would read the start the client stored at, with nothing left
	// for reseed to change
	t := m.byID[producerID]
	if t == nil {
		t = m.learn(producerID, at)
	}
	if t == nil {
		return
	}
	// before the seed moves a lane's gap and checkpoint, and before the point it is at is
	// read: a disable since the last reading starts no later than where the lanes are now
	m.seeEnabling(t)
	if !t.everRecovered {
		m.reseed(t, to, at)
		return
	}
	current := m.currentPoint(t)
	if to.After(current) {
		m.log.Warnf("The recovery timestamp of producer %d, %s, is later than the point it is at, %s: ignored",
			t.id, to.UTC().Format(time.RFC3339Nano), current.UTC().Format(time.RFC3339Nano))
		return
	}
	if to.Equal(current) {
		// nothing to lower: a rewind to the point it is at would outlive the recovery
		// that covers it, and hold the resume point there
		return
	}
	m.renumbering(t, t.rewind)
	t.rewind = m.openGap(t.rewind, to, false, causeStarting)
}

// reseed replaces the seed of a producer that has not completed a first recovery: what
// its lanes got from the old one (the gap, and the checkpoint that no message moved)
// becomes the new one, capped at the producer's now as the client set it, at (pointNow),
// not as the machine handles it. A value the client set already does nothing.
//
// A start shapes what has not been asked yet and never removes a full snapshot that is owed:
// a lane's gap that begins at the zero time after a recovery was asked for keeps the zero among
// its asked starts (a full snapshot in flight over it keeps it through renumbering), and every
// loss boundary keeps the earlier of its own and the start.
//
// The cap is that early because the session may drop what the producer sends from the
// reading of its enabled state that rewind took on: a client may disable the producer
// right after it, before the lanes move. What the producer sent after at the client
// cannot have had, whatever value it set, a value up to a minute ahead of its clock
// included: the lanes start no later than that, and so do their disabled starts, and the
// enable asks for it. What it sent before at and the value covers, the client set the
// value past: a session that drops it then misses nothing the client asked for, as for a
// disable read after the lanes moved. Before the producer's first alive the cap is the SDK's
// clock at at, and the lanes keep the reading: the producer's clock, once known, takes them
// back to its now at at should it run behind the SDK's (placedUnclocked).
func (m *machine) reseed(t *track, to time.Time, at Stamp) {
	if m.clientStart(t).Equal(to) {
		return
	}
	t.seeded = &to
	seed := earlierOf(to, t.pointNow(at))
	for _, s := range m.sessions {
		l := s.lane(t.id)
		if l == nil || l.gap == nil {
			continue
		}
		from := seed
		if l.hasLoss {
			// the queue was lost at a checkpoint, or the producer stopped sending: what that
			// left out is missing whatever the start
			from = earlierOf(seed, l.lossFrom)
		}
		m.placedUnclocked(t, l, at, from)
		if l.checkpoint.Equal(l.gap.from) {
			// no message moved it past the seed
			l.checkpoint = from
		}
		// a new number, so a recovery already asked for does not close it: it
		// covered what the old seed said
		owed := l.gap.from.IsZero() && t.asked
		// the start a timed recovery in flight over the gap asked from stays with it for a
		// retry only: a completion takes it off again (settleDeferredZero)
		a := t.active
		seeded := a != nil && !a.after.IsZero() && l.gap.seq <= a.covers
		m.renumbering(t, l.gap)
		if seeded {
			l.gap.reseededBy = a
		}
		if owed && l.gap.renumberedFrom == nil {
			// the zero seed was a full snapshot already asked and not completed (refused, timed
			// out, discarded, its queue lost): the start never removes it, it only moves
			// where the gap is said to begin. A full snapshot still in flight over the gap keeps
			// its zero through renumbering (renumberedFrom)
			l.gap.asked = l.gap.asked.with(time.Time{})
		}
		m.gapSeq++
		l.gap.from, l.gap.seq = from, m.gapSeq
	}
}

// currentPoint is where the producer is for a rewind to be before: its resume
// point, else with no session to have one the last subscribed alive, else the
// client's start.
func (m *machine) currentPoint(t *track) time.Time {
	if point, ok := m.resumePoint(t); ok {
		return point
	}
	if !t.safePoint.IsZero() {
		return t.safePoint
	}
	return m.seed(t)
}

// ---- the transport

// connectionDown says the connection is gone, and every queue with what it
// held: each session misses everything after its checkpoint, and the
// recoveries in flight lose their snapshots.
func (m *machine) connectionDown() {
	m.connected = false
	mono := m.mono()
	for _, t := range m.tracks {
		if t.active != nil {
			m.giveUp(t, mono, "its snapshot went with the connection", true)
		}
	}
	for _, s := range m.sessions {
		s.pending = nil
		// every queue the session has bound is gone: the newest one the machine knows
		// is the last of them
		s.deadGen = max(s.deadGen, s.gen)
		for _, l := range s.lanes {
			m.loseLane(s, l, causeConnectionLost, s.gen)
		}
	}
	m.giveUpEvents(nil)
	for _, t := range m.tracks {
		if m.receivers(t) > 0 {
			m.markDown(t, causeConnectionLost)
		}
	}
}

// connectionUp says the connection is up with every channel open, the first
// time or back after a loss: recoveries go out now to producers whose last
// alive is recent, else at their next alives.
func (m *machine) connectionUp() {
	m.connected = true
	mono := m.mono()
	for _, t := range m.tracks {
		m.maybeRequest(t, mono)
		m.upIfNothingMissing(t)
	}
}

// channelLost says a session's channel was lost: its queue lost what it held. A
// recovery that waited for this session's snapshot_complete loses it too.
// Nothing is asked for the session's producers until channelReopened says a new
// queue is bound: what the feed sends before then reaches no queue,
// snapshot_complete included.
//
// Only a session's own channel is a fact: the SDK's internal alive channel is
// no session, and losing it alone opens no gap.
//
// gen is the generation of the queue that was lost: a delivery of it or of an
// earlier one is of a queue that is gone, whenever it is handled; one of a later
// generation is of the replacement, also when it is handled before channelReopened.
func (m *machine) channelLost(id uuid.UUID, gen uint64) {
	s := m.session(id)
	if s == nil {
		return
	}
	s.pending = nil
	s.lost = true
	s.deadGen = max(s.deadGen, gen)
	// another session's reset that waits for a recovery of a producer this one
	// receives goes with it, whether or not this session had seen that recovery's
	// snapshot_complete: its queue is gone, and its follow-up cannot be asked for
	// until the new one is bound. No backoff: it is no failure of the net's.
	for _, o := range m.sessions {
		if o != s && o.pending != nil && slices.ContainsFunc(s.lanes, func(l *lane) bool { return o.pending.asked[l.producer] != nil }) {
			m.dropPending(o)
			m.log.Warnf("The safety net did not reset session %s: the channel of session %s, which receives a producer it asked for, was lost", o.id, s.id)
		}
	}
	m.queueLost(s, causeChannelLost, m.mono(), gen)
}

// channelReopened says a new channel replaced the one lost: its queue is bound,
// and what the session misses is asked for now, or at the next alives. gen is the
// generation of the queue bound, which the session's first bind reports too.
func (m *machine) channelReopened(id uuid.UUID, gen uint64) {
	s := m.session(id)
	if s == nil {
		return
	}
	s.gen = max(s.gen, gen)
	if !s.lost {
		return
	}
	s.lost = false
	mono := m.mono()
	for _, l := range s.lanes {
		m.maybeRequest(m.byID[l.producer], mono)
	}
	m.releaseDeferred()
}

// resetDone says the reset of the session's channel numbered number ended: replaced
// when the channel was closed and a new one is bound. The session's queue lost what
// it held, as with a lost channel: every recovery still in flight for a producer the
// session receives was asked before the reset, so part of what it sent went with the
// old queue and it cannot cover the gap the reset opened, whether the session awaited
// it or saw its snapshot_complete already. They are given up, and asked for again in
// this step, with no delay: a give-up is no failure. A reset that was not made
// (replaced is false) left the queue as it was, so nothing is lost; the recoveries
// the session has not seen the snapshot_complete of are given up all the same,
// those whose snapshot_complete was ignored meanwhile and will not come, and
// those whose snapshot_complete is still in the unchanged queue. The second kind
// is asked for again for nothing, which costs duplicates only.
//
// A reset with the transport stays one through a lost connection or channel:
// replacing the channel late can still drop what the new one holds, so its report
// counts all the same. The report of a reset that is not the one underway, or of
// none, changes nothing. Only a reset made counts against the cap and the backoff;
// one the transport could not make (replaced is false, nothing was dropped) leaves
// the cap alone, and the backoff as long as after the last reset made, but the
// snapshot_completes ignored meanwhile are gone, and recovered by asking again.
//
// ended is the generation of the queue the reset closed and gen that of the queue
// bound now; when nothing was replaced they are the same generation and no queue is gone.
func (m *machine) resetDone(id uuid.UUID, number uint64, replaced bool, ended, gen uint64) {
	s := m.session(id)
	if s == nil || s.underway == 0 || s.underway != number {
		return
	}
	s.underway = 0
	s.gen = max(s.gen, gen)
	mono := m.mono()
	m.pruneResets(s, mono)
	if replaced {
		s.resets = append(s.resets, mono)
		s.nextResetAt = mono + backoff(firstResetBackoff, len(s.resets))
		m.counters.resets++
		if s.lagging {
			s.lagging = false
			m.log.Infof("Session %s caught up", id)
		}
		s.deadGen = max(s.deadGen, ended)
		m.loseQueue(s, causeSafetyNetReset, ended)
		// every recovery still in flight for a producer the session receives was asked
		// before the reset, and cannot cover the gap the reset opened, whether the
		// session awaited it or saw its snapshot_complete already: it is given up,
		// and asked for again here, at once
		for _, l := range s.lanes {
			m.giveUp(m.byID[l.producer], mono, "it was asked before the reset of session "+id.String(), true)
		}
		m.notSeen(s, mono)
	} else {
		m.log.Warnf("The safety net's reset of session %s was not made", id)
		s.nextResetAt = mono + backoff(firstResetBackoff, max(1, len(s.resets)))
		m.notSeen(s, mono)
	}
	m.releaseDeferred()
}

// pruneResets forgets the session's resets that are older than the cool-down at mono:
// the cap and the backoff count the resets of the last safetyNetCooldown only.
func (m *machine) pruneResets(s *session, mono time.Duration) {
	for len(s.resets) > 0 && mono-s.resets[0] >= safetyNetCooldown {
		s.resets = s.resets[1:]
	}
}

// loseLane opens the lane's gap from its checkpoint, and remembers where the loss
// began: a start the client sets later replaces the seed, never this. gen is the
// generation of the queue that ended: what the lane took of a later one, handled before
// the end was, is evidence of the queue that took its place, and stays.
func (m *machine) loseLane(s *session, l *lane, cause statusCause, gen uint64) {
	l.above = false
	// the queue that held the backlog of a late lane is gone, and the gap starts
	// where that backlog may have lost messages; what the new queue holds says
	// nothing of the lane yet
	start := m.lossStart(s, l)
	// what the queue may have held of the recoveries that start reaches back past goes with
	// it: the recovery that asks for it again asks from no later than the earliest of them
	// still inside the window, as for a recovery the session dropped
	var asked starts
	if t := m.byID[l.producer]; t != nil {
		asked = m.laneHeldAsked(t, s, l, start)
	}
	// a completion the lane has taken nothing after yet (jumps are pruned at the lane's next
	// take after them) may have a delivery taken before it still waiting among the actor's
	// samples behind the loss; that sample is of the dead generation and is never judged, so
	// the loss keeps the completion's starts. A start the lane did not need costs a repeat of
	// what lies between it and the checkpoint, unless the bounded set is full: past maxStarts
	// a middle start goes (compacted), so it can cost a skip.
	for _, j := range l.jumps {
		asked = asked.withAll(j.asked)
	}
	l.gap = m.openGap(l.gap, start, false, cause)
	l.gap.addAsked(asked)
	l.gap.repeat = l.gap.repeat.earlier(l.repeat)
	l.lose(start)
	if l.evGen > gen {
		return
	}
	l.lateSet, l.lateFrom, l.genuine, l.lateAsked, l.repeat = false, time.Time{}, false, nil, repeatStart{}
	l.held = nil
	// what the lane took, and how old, was of the queue that is gone: the new one has
	// none yet, and a lane that has taken nothing counts as on time
	l.taken, l.hasAge = false, false
}

// lose says the lane misses what came after from whatever the client's start: its gap
// never starts later than from, however the seed changes.
func (l *lane) lose(from time.Time) {
	if l.hasLoss {
		l.lossFrom = earlierOf(l.lossFrom, from)
	} else {
		l.hasLoss, l.lossFrom = true, from
	}
}

// lossStart is where a loss of the session's queue would open the lane's gap: the lane's
// start, or earlier the checkpoint it had at the first delivery the session took and has not
// reported yet, or at its own last take, completions since accounted for. A delivery of that
// queue handled after the loss judges nothing, and a lane that has just turned quiet has no
// late start until the next tick.
func (m *machine) lossStart(s *session, l *lane) time.Time {
	return earlierOf(l.start(), m.dropStart(s, l))
}

// dropStart is where what a loss of the session's queue drops itself starts: the lane's
// checkpoint, or earlier the checkpoint it had at the first delivery the session took and
// has not reported yet, or at its own last take, completions since accounted for. A late
// start before it is where the queue's limit may have dropped messages already: they are
// gone, or were delivered, whatever happens to the queue now. The net checks its reset's
// window against this point, so that the recovery after the reset can repeat what the
// reset drops; the recovery starts at the lane's gap clamped to the window all the same.
func (m *machine) dropStart(s *session, l *lane) time.Time {
	at := s.settled
	if l.taken {
		at = min(at, l.lastAt)
	}
	return earlierOf(l.checkpoint, l.checkpointBefore(at))
}

// heldAsked are where the recoveries asked from whose messages the lane's queue may hold: the
// recovery in flight and those that ended without reaching the session (ended.undelivered),
// whose replay may cover the producer's gap as well as the lane's, and those whose completion
// moved the lane's checkpoint while the lane keeps the jump (lane.jumps) and that started
// after from, the start that reaches back past them. It is for a loss of the queue, which may
// take with it what a recovery sent, completed or not (jump.asked). A lane keeps a jump until
// it has taken something after it: a quiet lane starts at the checkpoint of its last take, so
// what its queue held after that take, the replay ahead of the marker included, counts as what
// a queue length limit or a loss may have dropped. A recovery that asks for them again asks
// from no later than the earliest still inside the window (after): clamped to the edge as it
// is then, it would skip the start of what that recovery sent. A start the lane did not need
// costs a repeat of what lies between it and the edge, unless the bounded set is full: past
// maxStarts a middle start goes (compacted), so it can cost a skip.
func (m *machine) heldAsked(t *track, s *session, l *lane, from time.Time) starts {
	asked := m.heldCommon(t, s, l)
	for _, j := range l.jumps {
		for _, at := range j.asked {
			if at.IsZero() || at.After(from) {
				asked = asked.with(at)
			}
		}
	}
	return asked
}

// heldCommon are the starts of the recoveries whose messages the lane's queue may hold
// whatever became of the completion: the recovery in flight, those that ended without
// reaching the session (ended.undelivered), and those the lane still owes (lane.owed).
func (m *machine) heldCommon(t *track, s *session, l *lane) starts {
	var asked starts
	if a := t.active; a != nil {
		asked = asked.with(a.after)
	}
	for _, e := range t.ended {
		if e.undelivered[s.id] {
			asked = asked.with(e.retry.after)
		}
	}
	return asked.withAll(l.owed)
}

// lateHeldStarts is heldAsked for a lane found late: the starts of the recoveries that ended
// without completing (jump.unfinished), which the queue's limit may have dropped, and the
// earliest start to repeat of a completed one (jump.repeat) after from, from which the next
// recovery asks once. Both are the starts the lane's late start reaches back past.
func (m *machine) lateHeldStarts(t *track, s *session, l *lane, from time.Time) (starts, repeatStart) {
	asked := m.heldCommon(t, s, l)
	var repeat repeatStart
	for _, j := range l.jumps {
		for _, at := range j.unfinished {
			if at.IsZero() || at.After(from) {
				asked = asked.with(at)
			}
		}
		if j.repeat.set && j.repeat.at.After(from) {
			repeat = repeat.earlier(j.repeat)
		}
	}
	return asked, repeat
}

// laneHeldAsked is heldAsked, the starts the lane's queue may hold of the completions that
// moved the lane's checkpoint after a held late alive's take (a delivery held until the session
// settled, judged after a completion it did not wait behind), and the starts a late lane keeps
// (lane.lateAsked).
func (m *machine) laneHeldAsked(t *track, s *session, l *lane, from time.Time) starts {
	asked := m.heldAsked(t, s, l, from)
	for _, h := range l.held {
		for _, j := range l.jumps {
			if j.at > h.at {
				asked = asked.withAll(j.asked)
			}
		}
		asked = asked.withAll(h.jumped.asked)
	}
	if l.lateSet {
		asked = asked.withAll(l.lateAsked)
	}
	return asked
}

// holdsFullSnapshot says what a reset of the session would drop of the producer may be a full
// snapshot's, which any checkpoint is inside: the window holds all of it, so the net may reset
// whatever the checkpoint, and the recovery that asks again is a full snapshot (after).
func (m *machine) holdsFullSnapshot(t *track, s *session, l *lane) bool {
	return l.missedFull || m.laneHeldAsked(t, s, l, m.dropStart(s, l)).fullSnapshot()
}

// lateOverRecovery says the recovery a has ended without completing: a lane late meanwhile may
// have lost what it sent to the queue's limit, with the rest of its backlog, so the late
// start keeps where it asked from (lane.lateAsked). A completion keeps it there only for the
// lanes that did not see its marker (complete); the others get a start to repeat (lane.repeat).
func (m *machine) lateOverRecovery(t *track, a *active) {
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && l.lateSet {
			l.lateAsked = l.lateAsked.with(a.after)
		}
	}
}

// queueLost says the session's queue lost what it held: it misses everything
// after its checkpoints, and a recovery that waited for its snapshot_complete
// will not see it.
func (m *machine) queueLost(s *session, cause statusCause, mono time.Duration, gen uint64) {
	m.loseQueue(s, cause, gen)
	m.notSeen(s, mono)
}

// loseQueue opens the session's lanes' gaps and takes its producers down, for cause;
// gen is the generation of the queue that ended.
func (m *machine) loseQueue(s *session, cause statusCause, gen uint64) {
	for _, l := range s.lanes {
		m.loseLane(s, l, cause, gen)
		if cause == causeSafetyNetReset {
			l.gap.afterReset = true
		}
	}
	for _, l := range s.lanes {
		m.markDown(m.byID[l.producer], cause)
	}
}

// notSeen says the session will not see the snapshot_completes it has not seen
// yet: the recoveries and event recoveries waiting for them are given up, and asked for again as far
// as anything is missing.
func (m *machine) notSeen(s *session, mono time.Duration) {
	m.giveUpEvents(s)
	for _, l := range s.lanes {
		t := m.byID[l.producer]
		if a := t.active; a != nil && a.awaited[s.id] && !a.seen[s.id] {
			m.giveUp(t, mono, "its snapshot went with session "+s.id.String()+"'s queue", true)
		}
		m.maybeRequest(t, mono)
	}
}

// ---- the feed

// alive is an alive from the SDK's own alive channel: the producer is there. It
// measures the producer's clock offset and alive interval; subscribed, it is the
// point everything before was sent; unsubscribed, the producer has stopped
// sending since the last one that was. One that shows no producer's clock
// (farClocks.clock), with no positive timestamp, or stamped more than farBehind
// behind the SDK's clock and the producer's but for a run of them that moves on
// with the time, is ignored: as the producer's clock it would put the producer's
// now that far back, and every recovery and resume point capped at it with it.
// The actor judges the alives it hands to aliveOfEpoch so, as they come in.
//
// markAt is what the safe point is taken from: generatedAt, or the producer's now
// at receipt when the alive is stamped ahead of it, and no later than pointNow at
// receipt. The offset is measured from generatedAt as it is: it is the producer's
// clock, which ages are judged by. received is when the SDK
// received it: the wall reading is compared with the producer's clock and
// published, the monotonic one measures the alive interval and orders it against
// the recovery's acceptance.
func (m *machine) alive(producerID int, generatedAt, markAt time.Time, received Stamp, subscribed bool) {
	if !m.far.clock(producerID, generatedAt, received) {
		return
	}
	m.aliveOfEpoch(producerID, generatedAt, markAt, received, subscribed, m.catalog.enableEpoch(producerID))
}

// aliveOfEpoch is alive for an alive received in the producer's enable epoch epoch:
// what it says of the producer's subscription holds only while the epoch is the
// producer's.
//
// It goes by one reading of the producer's enabled state that reconciles the enable epoch
// first (seeEnabling): a disable and an enable since the last reading give the lanes the gap of
// the disabled period, which joins the gaps open, before the status of the gaps is told
// (downForWhatIsMissing). So the producer is told down once, for the cause the gaps give it
// (gapCause), and not first for a gap opened while it was disabled and then for the enable. One
// of a producer that reading finds disabled, or that it cannot read, keeps its offset alone
// (keepOffset).
func (m *machine) aliveOfEpoch(producerID int, generatedAt, markAt time.Time, received Stamp, subscribed bool, epoch uint64) {
	t := m.known(producerID)
	if t == nil {
		return
	}
	if !m.seeEnabling(t) {
		m.keepOffset(t, generatedAt, received)
		return
	}
	if !validStamp(generatedAt) {
		return
	}
	m.downForWhatIsMissing(t)
	mono := m.mono()
	// the alive after the one that gave a recovery up: it may be asked for again
	t.awaitsAlive = false
	if t.hasAlive && received.mono-t.lastAliveAt > 2*t.aliveInterval {
		// the offset was not fresh until now: what was taken before this alive
		// was not measured against it, and a window of stale samples that began
		// before it counts time with no age; it is the pause of a recovery
		t.pausedUntil = max(t.pausedUntil, received.mono)
	}
	if t.hasAlive {
		// a second at least, and the maximum inactivity at most, unless that is less
		measured := min(max(received.mono-t.lastAliveAt, time.Second), max(time.Second, m.settings.maxInactivity))
		t.aliveInterval += (measured - t.aliveInterval) / 4
	}
	first := !t.hasAlive
	t.hasAlive = true
	t.lastAliveAt = received.mono
	t.offset = measureOffset(generatedAt, received)
	t.recentOffsets = recentOffsets(t.recentOffsets, t.offset, received.mono)
	// the mark is a point: no later than the producer's now as the SDK has evidence
	// for it, which this alive alone does not move forward
	point := t.pointNow(received)
	if t.firstClock.wall.IsZero() {
		t.firstClock, t.firstPoint = received, point
	}
	if first {
		// the producer's clock is known from now on: a client's start the lanes took
		// before it, at the SDK's clock, goes back to it should the producer's be behind
		m.holdLanesAt(t, m.unrecoveredStart(t, point))
	}
	if !t.everRecovered && t.active == nil {
		// nothing asked for yet: an alive that shows the producer's clock behind what the
		// first showed takes that start back to the producer's clock at the first, as the
		// offsets known now place it. So does the first alive handled here when the slot it
		// was joined in began with another (clockSeen): the lowest of the slot places it
		// before the request this alive may ask for
		if at := t.pointNow(t.firstClock); at.Before(t.firstPoint) {
			t.firstPoint = at
			m.holdLanesAt(t, m.unrecoveredStart(t, at))
		}
		// a point a lane took at the SDK's clock before the producer's clock was known goes
		// back to the producer's clock at the reading it was placed at, as this alive and
		// those before it place it
		m.clockLanes(t)
	}
	if !t.everRecovered {
		// and nothing a lane holds is after the producer's clock at a disable read before
		// this producer's first alive: what the sessions dropped came after it. Unlike the
		// starts above, a recovery in flight does not end it: the first alive may have placed
		// the disable at the SDK's clock and asked at once, and the alive that shows the
		// producer's clock moves it back before the start that was asked from, the gap with
		// it (uncover), for the recovery that follows to ask for what lies between
		m.clockDisable(t)
	}
	markAt = earlierOf(markAt, point)
	t.lastAliveMark = markAt
	if t.inactive {
		// an alive after a gap re-arms the cap at once
		t.inactive = false
		t.rearm()
	}
	t.subscribed, t.subscribedEpoch = subscribed, epoch
	if subscribed {
		t.safePoint = laterOf(t.safePoint, markAt)
	} else {
		if a := t.active; a != nil {
			// before the gap is opened, which numbers the producer's own gap anew, past what
			// the recovery covers: it is given up on this alive or at silence, and asks again
			// from where it asked
			if a.after.IsZero() {
				// the producer's gap the full snapshot covers is renumbered by the gap that
				// follows: it asks the full snapshot again only if this one is given up, not
				// when it completes (renumbering)
				m.renumbering(t, t.gap)
			} else {
				m.askedAgainFrom(t, a)
			}
		}
		m.openProducerGap(t, markAt, causeUnsubscribed)
		if a := t.active; a != nil && a.accepted && received.mono >= a.acceptedAt {
			// still unsubscribed after the producer took the request: it lost it,
			// restarting say, and will send neither the snapshot nor its
			// snapshot_complete
			m.giveUp(t, mono, "the producer says unsubscribed since it accepted it", false)
			t.awaitsAlive = true
		}
		m.markDown(t, causeUnsubscribed)
	}
	m.maybeRequest(t, mono)
	if subscribed && t.down && m.started && m.connected && !m.closing && m.receivers(t) == 0 {
		// no session has a lane of this producer, so there is nothing to
		// recover: a fresh alive is all it takes to be up, and a gap opened
		// while no lane received it is of no use to a session that opens later,
		// which starts at the producer's now. Not while the feed closes: nothing
		// is up for a session that has closed at shutdown.
		t.gap = nil
		m.bringUp(t, causeRecoveryCompleted)
	}
}

// clockSeen records the producer's clock as an alive the actor joined with others
// shows it, among the offsets of the last minute that the points read (pointNow), and,
// before the machine has handled an alive of the producer, holds the lanes at the
// producer's now at its receipt (holdLanesAt): the alive itself, if the machine is given
// it, is handled by alive. One the machine would
// ignore is ignored here too, and a producer the catalog does not have is counted by
// alive alone. One of a producer the client has disabled keeps its offset alone
// (keepOffset): the client's starts are capped at the clock of the alives that count.
func (m *machine) clockSeen(producerID int, generatedAt time.Time, received Stamp) {
	if _, ok := m.catalog.producer(producerID); !ok && m.byID[producerID] == nil {
		return
	}
	t := m.known(producerID)
	if t == nil {
		return
	}
	if !m.catalog.enabled(t.id) {
		m.keepOffset(t, generatedAt, received)
		return
	}
	if !validStamp(generatedAt) {
		return
	}
	offset := measureOffset(generatedAt, received)
	t.recentOffsets = recentOffsets(t.recentOffsets, offset, received.mono)
	if t.firstClock.wall.IsZero() {
		t.firstClock, t.firstPoint = received, received.wall.Add(-offset.notAhead(received))
	}
	if !t.hasAlive {
		// the producer's clock is known from this alive's receipt on, not from the later one
		// of the slot that alive handles: a client's start the lanes took before it goes back
		// to the producer's now at this receipt, as alive would take it back had this one
		// been handled on its own
		m.holdLanesAt(t, m.unrecoveredStart(t, received.wall.Add(-offset.notAhead(received))))
	}
}

// offsetSeen keeps the offset an alive of the alive channel shows, and nothing else: one
// the session received while the client had the producer disabled, whose delivery it
// dropped (aliveSeen.clockOnly). A producer the catalog does not have is counted by alive
// alone.
func (m *machine) offsetSeen(producerID int, generatedAt time.Time, received Stamp) {
	if _, ok := m.catalog.producer(producerID); !ok && m.byID[producerID] == nil {
		return
	}
	if t := m.known(producerID); t != nil {
		m.keepOffset(t, generatedAt, received)
	}
}

// keepOffset keeps the offset an alive shows among those of the last minute that the points
// and the window's start read (pointNow, earliestNow), whatever the client's state of the
// producer: its clock runs all the same, and an alive stamped ahead after an enable must not
// stand alone there. It is no alive of the producer for anything else: its status, its
// subscription, its inactivity and the client's starts go by the alives that count, those
// received while it was enabled. One with no positive timestamp is ignored.
func (m *machine) keepOffset(t *track, generatedAt time.Time, received Stamp) {
	if !validStamp(generatedAt) {
		return
	}
	t.recentOffsets = recentOffsets(t.recentOffsets, measureOffset(generatedAt, received), received.mono)
}

// unrecoveredStart is what a lane of a producer that has not recovered may hold at most once
// the producer's clock shows its now at point: point, or, with no start set by the client and
// an initial snapshot interval, the interval counted back from point, as a lane opened before
// the producer's clock was known counted it back from the SDK's.
func (m *machine) unrecoveredStart(t *track, point time.Time) time.Time {
	if m.clientStart(t).IsZero() && m.settings.initialSnapshot > 0 {
		return point.Add(-m.settings.initialSnapshot)
	}
	return point
}

// processed says a session has finished a message of the producer. A live one
// moves the session's checkpoint; a snapshot one, from a recovery, does not. One
// without a positive timestamp moves none of that, as an alive stamped so,
// which sessionAlive ignores, moves none: it was delivered, and a snapshot one
// still puts off the deadline for its snapshot_complete.
//
// markAt is what the session's checkpoint is taken from: generatedAt, or the
// producer's now at receipt when the message is stamped ahead of it. taken is
// when the session began processing it. requestID is the recovery's request id a
// snapshot message carries, 0 for a live one.
func (m *machine) processed(id uuid.UUID, gen uint64, producerID int, generatedAt, markAt time.Time, taken Stamp, requestID int) {
	if s := m.session(id); s != nil {
		// whatever its producer and its queue: the session spent the time on it
		s.replayed.message(taken.mono, requestID != 0)
	}
	s, t, l := m.laneOf(id, producerID)
	if l == nil {
		return
	}
	// before the take moves lastAt and the settle forgets the completions' jumps: the delivery
	// may be the first the lane takes after one, which a late start it sets reads (observeLate)
	jumped := l.jumpedBy(taken.mono)
	// before the checkpoint moves: a disable since the last reading starts no later than here
	m.seeEnabling(t)
	current := m.current(s, gen)
	if current {
		l.lastAt, l.taken = max(l.lastAt, taken.mono), true
		l.evGen = max(l.evGen, gen)
	}
	m.settle(s, taken.mono)
	if !validStamp(generatedAt) {
		// not a time: as the sample it would read as an age from the epoch. A
		// snapshot message is still heard: the request id says it is on its way,
		// whatever it is stamped
		if requestID != 0 {
			m.heard(t, id, generatedAt, requestID)
		}
		return
	}
	m.heard(t, id, generatedAt, requestID)
	if requestID == 0 {
		// before the checkpoint moves: what the queue may have lost lies after the
		// checkpoint the session had before this delivery
		if current {
			m.observeLate(s, l, t, generatedAt, taken, jumped)
		}
		l.checkpoint = laterOf(l.checkpoint, markAt)
		if current {
			m.sample(s, l, t, generatedAt, taken)
		}
	}
}

// sessionAlive says a session has finished an alive from its own queue:
// everything the producer sent before it is done, so a subscribed one moves the
// session's checkpoint. One without a positive timestamp is ignored, as alive
// ignores it. The checkpoint is taken from markAt, as processed takes it.
//
// held says a message of the session that was handed to the client has not
// settled yet: its delivery is not acked, and a restart from a point past it
// would skip it. The alive is heard all the same, for liveness and for the age of
// the session, but it moves no checkpoint; the next alive, or the message when it
// settles, does.
func (m *machine) sessionAlive(id uuid.UUID, gen uint64, producerID int, generatedAt, markAt time.Time, taken Stamp, subscribed, held bool) {
	if s := m.session(id); s != nil {
		s.replayed.alive(taken.mono, held)
	}
	if !validStamp(generatedAt) {
		return
	}
	s, t, l := m.laneOf(id, producerID)
	if l == nil {
		return
	}
	jumped := l.jumpedBy(taken.mono)
	m.seeEnabling(t)
	current := m.current(s, gen)
	if current {
		l.lastAt, l.taken = max(l.lastAt, taken.mono), true
		l.evGen = max(l.evGen, gen)
	}
	if !held {
		// after the take moves lastAt, as for a message (processed): a jump of a completion
		// before this alive is settled by it, not left for the next delivery, which a loss of
		// the queue in between would read as held (heldAsked)
		m.settle(s, taken.mono)
	}
	m.heard(t, id, generatedAt, 0)
	switch {
	case current && held:
		// a message taken before it may be a replayed one not reported yet: it is judged
		// once the session reports something taken after it
		m.holdLate(s, l, t, generatedAt, taken, jumped)
	case current:
		m.observeLate(s, l, t, generatedAt, taken, jumped)
	}
	if subscribed && !held {
		l.checkpoint = laterOf(l.checkpoint, markAt)
	}
	if current {
		m.sample(s, l, t, generatedAt, taken)
	}
}

// sample records how old the session's last live message or alive was: its taken
// time against its timestamp by the producer's clock. It is unknown when the offset
// is not fresh. It is also the safety net's sample: the session is above the stale
// limit while its samples are older than it, and acts once they have been for the
// stale window. The net is paused while a recovery of the producer is in flight or
// a gap is open (a snapshot ahead of a live message makes it old on every session),
// while the session's reset is pending or under way, and for what was taken before
// the last recovery of the producer ended, whenever it is handled.
func (m *machine) sample(s *session, l *lane, t *track, generatedAt time.Time, taken Stamp) {
	if l.sampled && taken.mono < l.sampledAt {
		// settled after a newer one: what the pump finished late says nothing of how
		// the lane is now, and would start the window at a time already behind it
		return
	}
	l.sampled, l.sampledAt = true, taken.mono
	mono := m.mono()
	if !m.offsetFresh(t, mono) {
		l.hasAge = false
		l.above = false
		return
	}
	// one subtraction, against the producer's estimated now: two would wrap a
	// timestamp so far ahead that the first saturates, and a timestamp after the
	// producer's now has no age
	l.age = max(m.ageOf(t, generatedAt, taken), 0)
	l.hasAge = true
	if l.age > m.settings.maxInactivity {
		m.seenLate(t, s, l, taken.mono)
	}
	if m.settings.staleLimit <= 0 {
		return
	}
	if t.active != nil || m.hasGaps(t) || s.pending != nil || s.underway != 0 || taken.mono <= t.pausedUntil {
		l.above = false
		return
	}
	if l.age <= m.settings.staleLimit {
		l.above = false
		if s.lagging && !m.behind(s) {
			s.lagging = false
			m.log.Infof("Session %s caught up", s.id)
		}
		return
	}
	if !l.above || l.aboveSince <= t.pausedUntil {
		// a window that began before the last recovery of the producer ended
		// counts its time: it starts again
		l.above = true
		l.aboveSince = taken.mono
	} else if taken.mono-l.aboveSince >= m.settings.staleWindow {
		m.trigger(s, t, l.age, mono)
	}
}

// recoveryDiscarded says a session dropped a message of the recovery, or its
// snapshot_complete, because the client had the producer disabled: what the recovery
// sent never reached the client. It is acted on here, not when the recovery ends, so
// that no way a recovery ends needs to know: the session's lane gets the gap that asks
// for it again at once, and the session is taken out of the recovery, which no longer
// waits for its snapshot_complete and does not count as delivered to it.
//
// The report counts whatever the machine handled before it: a recovery that ended
// meanwhile without reaching the session (its channel lost, its deadline, a refusal) is
// still remembered, and the session gets the same gap from it as from one in flight. So
// the outcome does not depend on whether the report or the end came first. Once a later
// recovery of the producer has reached the session, a drop of one that ended before it
// counts nothing: the session has the later state already.
//
// A session whose reset is under way is no exception: the reset gives its recoveries
// up and asks again from the gap it opens at the session's checkpoint, which may be
// later than where the dropped recovery began. The gap of the drop, from there, and the
// reset's merge into one, from the earlier start.
//
// A session that has supplied its marker already has what the request sent, and a
// duplicate dropped later says nothing against it; a request that is neither in flight
// nor remembered, or not awaited from the session, is left as it is.
func (m *machine) recoveryDiscarded(id uuid.UUID, producerID, requestID int) {
	t := m.byID[producerID]
	s := m.session(id)
	if t == nil || s == nil || requestID == 0 || s.lane(producerID) == nil {
		return
	}
	if a := t.active; a != nil && a.requestID == requestID {
		if a.awaited[id] && !a.seen[id] {
			m.takeOutOfRecovery(t, a, s)
		}
		return
	}
	if e := m.eventRecoveries[requestID]; e != nil && e.producerID == producerID {
		if e.awaited[id] && !e.seen[id] {
			m.takeOutOfEventRecovery(e, s)
		}
		return
	}
	for _, e := range t.ended {
		if e.requestID == requestID && e.undelivered[id] {
			delete(e.undelivered, id)
			m.droppedAfterTheEnd(t, e, s)
			return
		}
	}
}

// reachedBy says the recovery reached the session: it has what the recovery sent, as of a
// time later than every recovery of the producer that ended before it was asked for. A
// message of one of those the session drops later says nothing against that, so the
// session is no longer among those they did not reach. Only a recovery that asked from no later
// than the earlier one stands for it: a timed one does not hold what an earlier full snapshot
// carried (state older than its start), so the session stays among those the full snapshot did
// not reach. A recovery clamped to the window's edge also stands for every timed one that
// asked from before the window it judged (netAfter): what lay before it can no longer be
// asked for, and keeping it owed would clamp every later recovery of the lane to the edge.
func (m *machine) reachedBy(t *track, a *active, id uuid.UUID) {
	for _, e := range t.ended {
		if e.seq < a.seq && a.standsFor(e.retry.after) {
			delete(e.undelivered, id)
		}
	}
	if s := m.session(id); s != nil {
		if l := s.lane(t.id); l != nil {
			l.owed = slices.DeleteFunc(slices.Clone(l.owed), a.standsFor)
		}
	}
}

// standsFor reports whether the recovery stands for a start at: one that asked from no later
// than it, or one clamped to the window's edge for every timed start before the window it
// judged (netAfter).
func (a *active) standsFor(at time.Time) bool {
	return !a.after.After(at) || a.beforeWindow && !at.IsZero() && at.Before(a.netAfter)
}

// repeats reports whether the recovery repeated the start r for a lane that saw its marker: every
// start to repeat a lane holds before the completion comes from a recovery that completed
// before this one was asked for. A full snapshot repeats none: it gives the state as it is, not
// the messages since r.
func (a *active) repeats(r repeatStart) bool {
	return r.set && !a.after.IsZero() && a.standsFor(r.at)
}

// leftToRepeat is what of the start to repeat r the session still has to ask for once the
// recovery completed for it. Only a recovery asked for with a start to repeat in the session's
// own gap uses the start up. What a recovery made for another session sent may have gone into
// this one's backlog, where the queue's limit drops the oldest, so the session keeps the start,
// late or on time again. A start before where the recovery asked from has left the recovery
// window: the session keeps the part still inside it, from where the recovery asked.
func (a *active) leftToRepeat(s *session, r repeatStart) repeatStart {
	switch {
	case !a.repeats(r):
		return r
	case a.repeatedFor[s.id]:
		return repeatStart{}
	case r.at.Before(a.after):
		return repeatStart{at: a.after, set: true}
	default:
		return r
	}
}

// droppedAfterTheEnd leaves the session the gap a drop of the recovery would have left
// while it was in flight: the recovery ended without reaching it, and it is asked for
// again from there.
func (m *machine) droppedAfterTheEnd(t *track, e ended, s *session) {
	m.retryWhatWasDropped(s.lane(t.id), e.retry)
	m.markDownForGaps(t)
	m.log.Infof("Recovery %d of producer %d, which has ended, did not reach session %s: the producer was disabled while it arrived; it is asked for again once the producer is enabled",
		e.requestID, t.id, s.id)
	m.maybeRequest(t, m.mono())
}

// takeOutOfRecovery leaves the session with a gap of its own that asks for the recovery
// again, and stops the recovery waiting for it. What the readers of the recovery's
// awaited and seen sessions then do for it: a later marker, duplicate or not, is
// ignored (it is no awaited session); a lost channel gives nothing up for it (it
// awaits nothing) and merges its loss into the gap; it counts for no witness of the
// recovery, so a first recovery nobody else received leaves the producer as never
// recovered; no deadline waits for it; and a reset of its own that asked for the
// recovery is cancelled, as when it has what the recovery sent. When it was the last
// session awaited, the recovery ends as it does when the last one closes, and counts no
// failure: its gap, which no recovery in flight covers, asks again.
func (m *machine) takeOutOfRecovery(t *track, a *active, s *session) {
	mono := m.mono()
	m.retryWhatWasDropped(s.lane(t.id), m.retryRangeOf(t, a))
	delete(a.awaited, s.id)
	a.dropped = true
	if a.takenOut == nil {
		a.takenOut = make(map[uuid.UUID]bool)
	}
	a.takenOut[s.id] = true
	if p := s.pending; p != nil && p.asked[t.id] == a {
		m.cancelResetQuietly(s, mono)
	}
	m.markDownForGaps(t)
	m.log.Infof("Recovery %d of producer %d did not reach session %s: the producer was disabled while it arrived; its gap stays open and it is asked for again once the producer is enabled",
		a.requestID, t.id, s.id)
	if t.active == a && a.ready() && (a.accepted || len(a.seen) > 0) {
		m.complete(t, a, mono)
	}
}

// takeOutOfEventRecovery takes the session out of the event recovery as not delivered, and
// keeps that it was. The sessions still awaited go on; with none left, and none that had it
// and closed, it ends as failed, with the reason, as a close that empties it after a drop does.
func (m *machine) takeOutOfEventRecovery(e *eventActive, s *session) {
	delete(e.awaited, s.id)
	if e.discarded == nil {
		e.discarded = make(map[uuid.UUID]bool)
	}
	e.discarded[s.id] = true
	switch {
	case len(e.awaited) == 0 && !e.delivered:
		m.log.Infof("Event recovery %d of %s did not reach session %s: the producer was disabled while it arrived",
			e.requestID, e.eventID.ToString(), s.id)
		m.counters.eventAbandoned++
		m.failEvent(e, types.RecoveryStatusFailed, errDiscarded)
	case e.ready():
		m.eventCompleted(e)
	}
}

// discardedOpen says whether a session that dropped the event recovery is still open: only
// its marker could still tell the API took the request. e.discarded keeps the ones that have
// closed, so that how the recovery ended does not depend on the order of the drop and the close.
func (m *machine) discardedOpen(e *eventActive) bool {
	for id := range e.discarded {
		if m.session(id) != nil {
			return true
		}
	}
	return false
}

// eventNoneAwaited ends an event recovery, accepted or not, that no session is awaited for: as
// failed for the drop when sessions took it out of it (open or closed since) and none that had it closed; as
// failed, not completed, when no session that closed had an accepted receipt and settled
// through it (delivered; eventNotAwaited); else as completed.
func (m *machine) eventNoneAwaited(e *eventActive) {
	switch {
	case len(e.discarded) > 0 && !e.delivered:
		m.counters.eventAbandoned++
		m.failEvent(e, types.RecoveryStatusFailed, errDiscarded)
	case !e.delivered:
		m.eventNotAwaited(e)
	default:
		m.eventCompleted(e)
	}
}

// downForWhatIsMissing puts an enabled producer down that is up, or down only for a
// processing delay, while something keeps it down: a reset under way or the gap one left,
// or any other gap that keeps it down. A gap opened while the client had the producer
// disabled could not put it down then, and enabling is no fact of the machine's, so this
// runs wherever the machine acts on an enabled producer: at the tick, at its alive, and
// before every request of it, so that no recovery goes out while it still says it is up.
func (m *machine) downForWhatIsMissing(t *track) {
	m.downWhileResetting(t)
	m.markDownForGaps(t)
}

// markDownForGaps puts an enabled producer down that has a gap that keeps it down while
// it is up or down only for a processing delay: it stays down until a recovery has reached
// the session whose gap it is, and the delay check, which would bring it up as soon as the
// sessions are on time, does not decide that while a gap is open. It is put down for what
// opened the gap.
func (m *machine) markDownForGaps(t *track) {
	if (!t.down || t.cause == causeProcessingDelay) && m.hasDownGaps(t) {
		m.markDown(t, m.gapCause(t))
	}
}

// gapCause is what opened the gaps that keep the producer down: the producer's own gap
// first, then a gap a reset of a queue opened in any session's lane, which stands for the
// reset until a recovery has reached the session, whatever joined it, then the lanes' in the
// order of the sessions.
func (m *machine) gapCause(t *track) statusCause {
	if t.gap != nil {
		return t.gap.cause
	}
	cause, found := causeRecoveryDiscarded, false
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && l.gap != nil && !l.gap.pendingReset {
			if l.gap.afterReset {
				return causeSafetyNetReset
			}
			if !found {
				cause, found = l.gap.cause, true
			}
		}
	}
	return cause
}

// settle says the machine has handled every delivery the session took before taken, on the
// monotonic clock (see session.settled): the late alives held before it are judged, now that
// what they waited behind has been reported, and a completion's jump that only such a
// delivery could need is forgotten.
func (m *machine) settle(s *session, taken time.Duration) {
	if taken <= s.settled {
		return
	}
	s.settled = taken
	for _, l := range s.lanes {
		if t := m.byID[l.producer]; t != nil {
			for len(l.held) > 0 && l.held[0].at < taken {
				h := l.held[0]
				l.held = l.held[1:]
				m.judge(s, l, t, h.age, h.at, h.jumped)
			}
		}
		if len(l.held) == 0 {
			l.held = nil
		}
		// the quiet lane's start is the checkpoint at its own last take: a jump after that
		// stays until the lane takes something after it, whatever the other lanes take
		bound := taken
		if l.taken {
			bound = min(bound, l.lastAt)
		}
		l.jumps = slices.DeleteFunc(l.jumps, func(j jump) bool { return j.at <= bound })
	}
}

// snapshotComplete says a session has seen a snapshot_complete; an id the
// machine has not in flight is counted, and ignored. taken is when the session took
// the marker: a take, which may end the span of a replayed message reported later.
// For an in-flight request the marker sets accepted (the API took it, whatever it
// answers later) and can complete it once every awaited session has seen and
// settled through it.
func (m *machine) snapshotComplete(id uuid.UUID, producerID, requestID int, taken Stamp) {
	t := m.known(producerID)
	s := m.session(id)
	if s != nil {
		s.replayed.marker(taken.mono)
	}
	if t == nil || (s != nil && s.underway != 0) {
		// from the queue the reset replaces: what it completes is asked for again
		// once the reset is done
		return
	}
	if a := t.active; a != nil && a.requestID == requestID {
		if a.awaited[id] {
			a.seen[id] = true
			m.reachedBy(t, a, id)
			if s != nil && s.pending != nil && s.pending.asked[producerID] == a {
				// the session has what the recovery sent: a reset now would drop it; no
				// failure of the net's, so it is reported only for a producer disabled meanwhile
				m.cancelResetQuietly(s, m.mono())
			}
			if !a.accepted {
				// a snapshot_complete says the API took the request, whatever it answers later
				m.accepted(t, a, m.mono())
			}
			if t.active == a && a.ready() {
				m.complete(t, a, m.mono())
			}
		} else if !a.accepted && s != nil {
			// a session taken out of the recovery (it dropped it) changes nothing for itself,
			// but its marker still says the API took the request
			m.accepted(t, a, m.mono())
		}
		return
	}
	if e := m.eventRecoveries[requestID]; e != nil && e.producerID == producerID {
		if e.awaited[id] {
			// a session's second snapshot_complete is no sign of life for the
			// sessions still awaited
			first := !e.seen[id]
			e.seen[id] = true
			// a snapshot_complete says the API took the request, whatever it answers later
			e.accepted = true
			switch {
			case e.ready():
				m.eventCompleted(e)
			case first:
				e.heardAt = m.mono()
			}
		} else if e.discarded[id] && !e.accepted {
			// a session taken out of the recovery (it dropped it) is no delivery, but its
			// marker still says the API took the request, whatever it answers later
			e.accepted = true
			e.heardAt = m.mono()
			if len(e.awaited) == 0 {
				m.eventNoneAwaited(e)
			}
		}
		return
	}
	m.counters.unknownCompletions++
	m.log.Debugf("Snapshot complete of producer %d for request %d, which is not in flight", producerID, requestID)
}

// markerSettled says a session has settled through the snapshot_complete of a request:
// every message it handed to its subscription before it was admitted to the subscription's
// buffer (see recoveryMessageProcessor.OnSnapshotCompleteSettled). The receipt of the marker
// (snapshotComplete) is what the acceptance and the deadline go by; this is only what the
// completion, and so the producer coming up, waits for besides. One for a request not in
// flight, or of a session not awaited, changes nothing.
func (m *machine) markerSettled(id uuid.UUID, producerID, requestID int) {
	t := m.known(producerID)
	if t == nil {
		return
	}
	if a := t.active; a != nil && a.requestID == requestID {
		if !a.awaited[id] || !a.seen[id] {
			// a settlement counts only for a receipt the machine accepted from the same
			// session (as for an event recovery below): the receipt of one whose queue a reset
			// replaces was ignored, and its settlement is no delivery witness
			return
		}
		if a.settled == nil {
			a.settled = make(map[uuid.UUID]bool)
		}
		a.settled[id] = true
		if t.active == a && a.ready() {
			m.complete(t, a, m.mono())
		}
		return
	}
	// a settlement counts only for a receipt the machine accepted from the same session: the
	// receipt of one whose queue a reset replaces was ignored, and its settlement is no
	// delivery witness
	if e := m.eventRecoveries[requestID]; e != nil && e.producerID == producerID && e.awaited[id] && e.seen[id] {
		if e.settled == nil {
			e.settled = make(map[uuid.UUID]bool)
		}
		e.settled[id] = true
		if e.ready() {
			m.eventCompleted(e)
		}
	}
}

// foreignMarker says a session took the snapshot_complete of a request another client
// asked for: it completes nothing here, but it is a take, which may end the time of the
// replayed message before it.
func (m *machine) foreignMarker(id uuid.UUID, taken Stamp) {
	if s := m.session(id); s != nil {
		s.replayed.marker(taken.mono)
	}
}

// ---- the REST workers

// answered is a request's outcome: accepted when err is nil.
func (m *machine) answered(requestID int, err error) {
	m.answeredAt(requestID, err, m.mono())
}

// answeredAt is answered for an answer that arrived at arrived, on the monotonic clock,
// and was handled later: an alive received after the API accepted a request is judged
// against when the answer arrived, not when it was handled, however far behind the
// actor was.
func (m *machine) answeredAt(requestID int, err error, arrived time.Duration) {
	mono := m.mono()
	if e := m.eventRecoveries[requestID]; e != nil {
		m.eventAnswered(e, err, mono)
		return
	}
	for _, t := range m.tracks {
		a := t.active
		if a == nil || a.requestID != requestID {
			continue
		}
		switch {
		case a.accepted:
			// a snapshot_complete came first and said the API took it: the answer changes nothing
			m.log.Debugf("Request %d answered after a snapshot complete of it", requestID)
		case err == nil:
			m.accepted(t, a, min(arrived, mono))
		default:
			m.failed(t, a, mono, "the API did not accept it: "+err.Error(), endedRefused)
		}
		return
	}
	m.log.Debugf("Request %d answered after it was given up", requestID)
}

// ---- recoveries

// maybeRequest asks for a recovery when the producer misses something and
// nothing holds the request back.
func (m *machine) maybeRequest(t *track, mono time.Duration) {
	// no request goes out without the gap of a disabled period it would have to cover, nor on
	// a reading that found the producer disabled: a second reading could find it enabled with
	// the gaps of that enable not opened yet
	if !m.seeEnabling(t) {
		return
	}
	if m.hasGaps(t) && m.canRequest(t, mono) && !m.delayHeld(t, mono) {
		m.request(t, mono)
	}
}

// delayHeld reports whether the only gaps the producer has are those that lateness alone
// opened, and either the last recovery of such a gap was sent less than delayRecoveryEvery
// ago (track.delayNotBefore) or a lane of the producer is late now: at most one recovery of
// what lateness may have dropped goes out in that time, whatever became of the last, so a
// retry after a refusal waits for it; and none goes out while a lane that receives it has
// taken nothing for longer than the limit since the last look at the clock, or keeps a late
// start. The recovery goes to every session that receives the producer, and would land
// behind the backlog of a late one, whose snapshot_complete the queue's limit could drop
// with it: a lane with a gap takes the gap back into its late start at the next look, and one
// without waits for its own gap, which the same recovery then covers. A gap of any other
// cause is asked for as soon as the ordinary rules allow, and takes the delay gap with it.
func (m *machine) delayHeld(t *track, mono time.Duration) bool {
	if t.gap != nil {
		return false
	}
	delayOnly, late := false, false
	for _, s := range m.sessions {
		l := s.lane(t.id)
		if l == nil {
			continue
		}
		if l.gap != nil {
			if !l.gap.onlyLate {
				return false
			}
			delayOnly = true
		}
		// quiet now, or keeping a late start: late again since its gap opened (a recovery
		// that claimed it ended meanwhile), or still late while another lane caught up
		late = late || m.quiet(t, l, mono) || l.lateSet || len(l.held) > 0
	}
	return delayOnly && (mono < t.delayNotBefore || late)
}

// canRequest reports whether a recovery may go out now: none in flight, a
// session to receive it, the connection up, every channel that receives it
// bound, an alive that says the producer is there (after the one that gave the
// last recovery up), and its backoff over.
func (m *machine) canRequest(t *track, mono time.Duration) bool {
	return t.active == nil && m.askable(t, mono)
}

// askable is canRequest with no regard to a recovery in flight: whether the producer
// could be asked for once it has none.
func (m *machine) askable(t *track, mono time.Duration) bool {
	return m.started &&
		m.connected &&
		m.catalog.enabled(t.id) &&
		m.receivers(t) > 0 &&
		m.aliveRecent(t, mono) &&
		!t.awaitsAlive &&
		!m.awaitsChannel(t) &&
		mono >= t.retryAt
}

func (m *machine) request(t *track, mono time.Duration) {
	m.downForWhatIsMissing(t)
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && m.onTimeAgain(t, l, mono) {
			// a recovery goes out for another reason: it covers what the lane's lateness
			// may have dropped too, the lane being on time on evidence; a start that is not
			// genuine is dropped as the delay check drops it
			if l.genuine {
				m.lateAgain(t, l, mono)
			} else {
				m.dropLateStart(l)
			}
		}
	}
	now := m.clock.Now()
	gapStart := m.oldestGap(t)
	after, judged, beforeWindow := m.afterClamp(t, gapStart)
	effective := m.oldestAskedGap(t, gapStart)
	requestID := m.newRequestID()
	a := &active{
		requestID:    requestID,
		after:        after,
		from:         gapStart,
		netAfter:     judged,
		beforeWindow: beforeWindow,
		capped:       after.Before(effective),
		issuedWall:   now.wall,
		issuedMono:   mono,
		seq:          m.nextSeq(),
		requestedAt:  t.producerNow(now),
		asOf:         t.pointNow(now),
		covers:       m.gapSeq,
		awaited:      m.awaited(t),
		seen:         make(map[uuid.UUID]bool),
		repeatedFor:  make(map[uuid.UUID]bool),
		heardAt:      mono,
	}
	a.earlier = m.earlierThanCheckpoints(t, a)
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && l.gap != nil && l.gap.repeat.set {
			a.repeatedFor[s.id] = true
		}
		if l := s.lane(t.id); l != nil && l.gap != nil && l.gap.fromLate && l.gap.seq <= a.covers {
			// at most one recovery of what lateness may have dropped for each
			// delayRecoveryEvery from when it is sent, whatever becomes of it
			t.delayNotBefore = mono + delayRecoveryEvery*m.settings.maxInactivity
		}
	}
	a.causes = append(a.causes, t.cause)
	t.active = a
	t.asked = true
	if after.IsZero() {
		t.fullAsked = true
	}
	m.counters.requested++
	if t.failures > 0 {
		m.counters.reissued++
	}
	m.log.Infof("Recovery %d of producer %d %s", requestID, t.id, fromWhere(after))
	if after.After(gapStart) || beforeWindow {
		m.clamped(t, requestID, effective, judged, after)
	}
	m.out.request(snapshotRequest{
		producerID: t.id,
		producer:   t.producer.Name(),
		requestID:  requestID,
		after:      after,
	})
}

// whyFirstFoundLate is why a recovery starts before a session's checkpoint when the
// session's own late start accounts for it.
const whyFirstFoundLate = "where the session was first found late"

// holdLanesAt lowers what the producer's lanes hold after point, the producer's now as a
// point may be placed at it (pointNow), to it, never raising anything: a client's start a
// lane took at the SDK's clock before the producer's clock was known. The machine holds
// them so at the producer's first alive, when its clock is known: a recovery is capped
// there (capped), a completion moves no checkpoint back, and a point kept ahead of it would
// start a later loss's gap where no recovery reached, and the resume point with it. Every
// point taken since is taken capped (seed, markOf, the request's asOf). What a lane holds
// is its checkpoint, its gap's start, the repeats of the gap and of the lane, the late start
// the gap took in (which a reset of the net that is not made gives back to the lane,
// dropPending), where a lost queue began and where the lane was late from.
func (m *machine) holdLanesAt(t *track, point time.Time) {
	lower := func(at *time.Time) {
		if at.After(point) {
			*at = point
		}
	}
	for _, s := range m.sessions {
		l := s.lane(t.id)
		if l == nil {
			continue
		}
		lower(&l.checkpoint)
		if l.gap != nil {
			from := l.gap.from
			lower(&l.gap.from)
			if l.gap.fromLate {
				lower(&l.gap.lateFrom)
			}
			if l.gap.repeat.set {
				lower(&l.gap.repeat.at)
			}
			m.uncover(t, l.gap, from)
		}
		if l.hasLoss {
			lower(&l.lossFrom)
		}
		if l.lateSet {
			lower(&l.lateFrom)
			if l.repeat.set {
				lower(&l.repeat.at)
			}
		}
	}
}

// uncover renumbers the gap whose start went back from was, when it is now before where the
// recovery in flight asked from: the recovery covers what lies after its start, not what the
// gap now reaches back to, so the gap outlives it and the next recovery asks for the rest.
func (m *machine) uncover(t *track, g *gap, was time.Time) {
	if a := t.active; a != nil && g.seq <= a.covers && g.from.Before(was) && g.from.Before(a.after) {
		m.renumbering(t, g)
		m.gapSeq++
		g.seq = m.gapSeq
	}
}

// renumbering says a lane's gap the recovery in flight covers is joined with another start and
// renumbered, so that the recovery no longer covers it: the gap keeps where the recovery
// asked from (gap.asked), for the recovery that asks again if this one is given up, which
// asked from the window's edge as it is then would skip what lies between.
func (m *machine) renumbering(t *track, g *gap) {
	if a := t.active; a != nil && g != nil && g.seq <= a.covers {
		if a.after.IsZero() {
			// a full snapshot that completes closes what it covers of the gap, and the rest
			// asks a timed start: the zero is kept only if the recovery is given up
			// (askedAgainFrom)
			g.renumberedFrom = a
			g.asked = g.asked.withoutFullSnapshot()
			return
		}
		g.asked = g.asked.with(a.after)
	}
}

// placedUnclocked records on the lane that it was placed at point, by the SDK's clock at the
// reading at, the producer's clock not known yet (pointNow reads the SDK's clock before the
// first alive): where the session registered, for a producer the machine learned after that
// (learnedLate), the client's start capped at the producer's now as the client set it (reseed),
// and the start of a lane the machine gave a session as it learned the producer (addTrack).
// A producer whose clock runs behind the SDK's sent what it sent after that reading at its
// own earlier time: a lane left at the SDK's would skip it, should the session have dropped
// it while the producer was disabled. Once the producer's clock is known, clockLanes takes
// the lane back to the producer's now at that reading. One with an alive already is placed
// at the producer's clock: nothing to record.
func (m *machine) placedUnclocked(t *track, l *lane, at Stamp, point time.Time) {
	if t.hasAlive {
		return
	}
	if !l.unclocked {
		l.unclocked, l.unclockedAt, l.unclockedTo = true, at, point
		return
	}
	if at.mono < l.unclockedAt.mono {
		l.unclockedAt = at
	}
	l.unclockedTo = laterOf(l.unclockedTo, point)
}

// clockLanes takes what each lane of the producer placed at the SDK's clock before the
// producer's clock was known (placedUnclocked) back to the producer's now at the earliest such
// reading, never raising anything. pointNow places that reading by every offset measured since
// (each measured after it), with a producer's clock ahead of the SDK's taken as the SDK's: the
// earliest of the producer's clock and the SDK's then, so the start errs earlier, never later.
// A point the lane holds after the latest point placed so was not placed so: a message's own
// time, say, which it keeps. The machine does so at each alive it handles until the first
// recovery is asked for, the first one included, as an alive that shows the producer's clock
// further behind places the reading earlier; no recovery is asked for before an alive is
// handled.
func (m *machine) clockLanes(t *track) {
	for _, s := range m.sessions {
		l := s.lane(t.id)
		if l == nil || !l.unclocked {
			continue
		}
		point, upTo := t.pointNow(l.unclockedAt), l.unclockedTo
		lower := func(at *time.Time) {
			if at.After(point) && !at.After(upTo) {
				*at = point
			}
		}
		lower(&l.checkpoint)
		if l.gap != nil {
			lower(&l.gap.from)
			if l.gap.fromLate {
				lower(&l.gap.lateFrom)
			}
			if l.gap.repeat.set {
				lower(&l.gap.repeat.at)
			}
		}
		if l.hasLoss {
			lower(&l.lossFrom)
		}
		if l.lateSet {
			lower(&l.lateFrom)
			if l.repeat.set {
				lower(&l.repeat.at)
			}
		}
		if l.disabledSet {
			lower(&l.disabledFrom)
		}
	}
}

// disabledBeforeFirstAlive records that the producer was disabled after the start and before
// its first alive, or before the start and still at it: a reading of its state found it
// disabled, or found a change since the last reading. The SDK cannot place that disable on
// the producer's clock until its first alive shows that clock, and a producer whose clock runs
// behind the SDK's stamps what it sent after the disable, which the sessions dropped, before
// the SDK's time of it, by however far behind it runs. So until that alive no point is safe
// for a client that restarts, a start the client set before the disable by the SDK's clock
// included: publishResumePoints publishes a full snapshot. before is a reading of the SDK's
// clock no later than the disable, when known (the clock read before the last good reading
// of the producer's state, or at the start): that alive takes what the lanes hold back to the
// producer's now then (clockDisable). A producer the machine learns after the start has no
// such reading; its lanes are placed where the sessions registered (learnedLate), which that
// alive takes back to the producer's clock (clockLanes). The first reading known is kept: it
// is no later than any disable since.
func (m *machine) disabledBeforeFirstAlive(t *track, before Stamp, known bool) {
	if !m.started || t.hasAlive {
		return
	}
	t.disabledUnclocked = true
	if known && !t.disabledAtSet {
		t.disabledAt, t.disabledAtSet = before, true
	}
}

// clockDisable takes what each lane of the producer holds after the producer's now at the
// reading no later than a disable read before its first alive (disabledBeforeFirstAlive) back
// to it, never raising anything: a start the client set by the SDK's clock may lie after what
// the producer sent once disabled, by its own clock, and the sessions dropped. The disabled
// starts go back with the rest. As clockLanes, the machine does so at each alive it handles
// until the first recovery is asked for, the first one included.
func (m *machine) clockDisable(t *track) {
	if !t.disabledAtSet {
		return
	}
	point := t.pointNow(t.disabledAt)
	m.holdLanesAt(t, point)
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && l.disabledSet && l.disabledFrom.After(point) {
			l.disabledFrom = point
		}
	}
}

// earlierThanCheckpoints finds, for each session that awaits the recovery a, why it
// starts before that session's checkpoint now, when it does.
func (m *machine) earlierThanCheckpoints(t *track, a *active) map[uuid.UUID]string {
	if a.netAfter.IsZero() {
		return nil
	}
	var earlier map[uuid.UUID]string
	for _, s := range m.sessions {
		l := s.lane(t.id)
		if l == nil || !a.awaited[s.id] || !a.netAfter.Before(l.checkpoint) {
			continue
		}
		// the start is the oldest gap of the producer, whichever lane or alive opened it:
		// this session's own late start is named only when it accounts for it
		why := "an earlier gap of the producer"
		lateGap := l.gap != nil && l.gap.fromLate && !l.gap.lateFrom.After(a.netAfter)
		if lateGap || (l.lateSet && !l.lateFrom.After(a.netAfter)) {
			why = whyFirstFoundLate
		}
		// a client's rewind earlier than the checkpoint is named wherever it lies against
		// the recovery's start: the recovery replays it before the checkpoint, from its start
		// or from a start clamped for an older gap (the session's late start, say) to the
		// window's start plus edgeMargin, before or after the rewind, and the check at
		// the last acceptance looks at it as at any rewind
		if t.rewind != nil && t.rewind.from.Before(l.checkpoint) {
			why = "a client's rewind"
		}
		if earlier == nil {
			earlier = make(map[uuid.UUID]string)
		}
		earlier[s.id] = why
	}
	return earlier
}

func fromWhere(after time.Time) string {
	if after.IsZero() {
		return "as a full snapshot"
	}
	return "from " + after.UTC().Format(time.RFC3339Nano)
}

// clamped logs a recovery asked for from after, inside the producer's stateful recovery
// window, no later than its start plus edgeMargin, not from gapStart, the earliest start the
// recovery needs (the oldest gap's start, lowered by the starts a gap asks again for), before
// the window: what the producer sent between them is not recovered. judged is the window's
// start. A warning the first time for that gap; the re-issues of the same request, with the
// window moving on, are debug.
func (m *machine) clamped(t *track, requestID int, gapStart, judged, after time.Time) {
	msg := fmt.Sprintf("Recovery %d of producer %d: the recovery needs to start at %s, before the producer's stateful recovery window of %d minutes;"+
		" asking from %s, no later than the window's start plus a margin, so %s of what the producer sent is not recovered, %s of it from before the window",
		requestID, t.id, gapStart.UTC().Format(time.RFC3339Nano), t.producer.StatefulRecoveryWindowInMinutes(),
		after.UTC().Format(time.RFC3339Nano), after.Sub(gapStart), judged.Sub(gapStart))
	if !t.clampWarnedFrom.Equal(gapStart) {
		t.clampWarnedFrom = gapStart
		m.log.Warnf("%s", msg)
	} else {
		m.log.Debugf("%s", msg)
	}
}

// nextSeq numbers a request about to be sent.
func (m *machine) nextSeq() uint64 {
	m.seq++
	return m.seq
}

// maxIDDraws is how many ids newRequestID draws before it stops trusting its
// source and counts up from the last one.
const maxIDDraws = 1000

// newRequestID draws a request id that is not 0, which stands for a live message
// in processed, and not one a snapshot_complete could take for another request:
// one in flight, or one of a recovery or an event recovery that ended without
// completing and is still remembered, whose late snapshot_complete may yet
// come. It draws again; a source that keeps giving taken ids is left after
// maxIDDraws of them, and the id is the next free one above the last drawn.
func (m *machine) newRequestID() int {
	id := 0
	for range maxIDDraws {
		if id = m.nextID(); m.free(id) {
			return id
		}
	}
	for {
		id++
		if id < 1 || id > maxRequestID {
			id = 1
		}
		if m.free(id) {
			return id
		}
	}
}

// free reports whether a request can take the id: it is not 0, and no request
// in flight, waiting or remembered as ended has it.
func (m *machine) free(requestID int) bool {
	if requestID == 0 || m.inFlight(requestID) {
		return false
	}
	for _, t := range m.tracks {
		if slices.ContainsFunc(t.ended, func(e ended) bool { return e.requestID == requestID }) ||
			slices.ContainsFunc(t.endedEvents, func(e ended) bool { return e.requestID == requestID }) {
			return false
		}
	}
	return true
}

// inFlight reports whether a recovery or an event recovery of this request id has
// not ended, or an event recovery of it waits for a channel.
func (m *machine) inFlight(requestID int) bool {
	if _, ok := m.eventRecoveries[requestID]; ok {
		return true
	}
	if slices.ContainsFunc(m.deferred, func(d deferredEvent) bool { return d.requestID == requestID }) {
		return true
	}
	for _, t := range m.tracks {
		if t.active != nil && t.active.requestID == requestID {
			return true
		}
	}
	return false
}

// oldestGap is the start of the oldest gap of the producer, or of any of its
// lanes, the rewind's included. It is the zero time for none, which asks for a
// full snapshot.
func (m *machine) oldestGap(t *track) time.Time {
	var oldest time.Time
	found := false
	consider := func(g *gap) {
		if g != nil && (!found || g.from.Before(oldest)) {
			oldest, found = g.from, true
		}
	}
	consider(t.gap)
	consider(t.rewind)
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil {
			consider(l.gap)
		}
	}
	return oldest
}

// oldestAskedGap is oldestGap lowered by the earliest timed start the gaps it reads ask for
// again (gap.asked) and by their repeat (gap.repeat): the start a recovery of them must reach
// back to, as gap.start reads it, as far as the producer's window still holds it.
func (m *machine) oldestAskedGap(t *track, oldestGap time.Time) time.Time {
	oldest := oldestGap
	consider := func(g *gap) {
		if g == nil {
			return
		}
		if at, ok := g.asked.earliestTimed(); ok {
			oldest = earlierOf(oldest, at)
		}
		if g.repeat.set {
			oldest = earlierOf(oldest, g.repeat.at)
		}
	}
	consider(t.gap)
	consider(t.rewind)
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil {
			consider(l.gap)
		}
	}
	return oldest
}

// after is where a recovery starts: the oldest open gap, clamped to the producer's stateful
// recovery window and capped at the producer's now; the zero time asks for a full snapshot.
// The window's start is read on the earliest clock the alives of the last minute show
// (earliestNow): one alive stamped ahead, the last, say, does not move it forward, so a gap
// inside the window is asked for from where it began, and the cap holds, as it holds the
// points. A start inside the window keeps it, however near the edge: moved, it would skip what
// the API still holds, and the snapshot_complete would close the gap over it.
//
// A start before the window's start goes edgeMargin after it, but never past the earliest
// start inside the window of another gap of the producer, or of a recovery that a gap asks for
// again (earliestInWindow): the margin is the cost of a gap older than the window alone. A
// gap whose own start is inside the window, but that asks again for a recovery that began
// before it, is clamped the same once that earlier start has left the window (oldestAskedGap):
// the request goes before the window's edge, not from the gap's own start, or it would skip
// what the window still holds of that earlier recovery. That
// start is not capped: it lies before the producer's now as the cap places it, but for a
// producer whose clock every alive of the minute shows ahead of the SDK's by about its window
// or more, where the cap at the SDK's clock would ask from before the window, which the API
// refuses; the window's start and the margin after it, as those alives place them, are all
// there is to ask for then.
//
// With an alive delayed in transit the window's start reads early, and a start within the
// delay of the window's true start goes out and is refused. So once the API has refused a
// recovery of the streak (track.refused), its re-issues read the window's start on the latest
// clock of the minute (latestNow), but no more than edgeMargin past the earliest reading: a
// refusal says the start likely lay before the API's window, and that reading, an alive on
// time among the minute's, places the window's start where the API does for an alive delayed
// by up to the margin, so the first re-issue asks from inside it. The bound holds what an
// alive stamped ahead in the minute moves with it to the margin, whatever its lead, and any
// failure of the request counts as a refusal: the error is not parsed. One refusal is the
// cost, where a start moved inside the window loses what it skips for certain. The first
// request of a streak keeps the earliest reading, which an alive stamped ahead does not move.
//
// judged is the start without the margin, the gap's start clamped to the window's start: what
// the safety net judges the recovery's start by (netAfter), so the margin makes none of its
// checks less cautious.
func (m *machine) after(t *track, oldestGap time.Time) (after, judged time.Time) {
	after, judged, _ = m.afterClamp(t, oldestGap)
	return after, judged
}

// afterClamp is after, and beforeWindow says the effective start (oldestAskedGap) lay before
// the window the request was clamped to (judged, netAfter), even when the start selected
// equals the window's start (earliestInWindow).
func (m *machine) afterClamp(t *track, oldestGap time.Time) (after, judged time.Time, beforeWindow bool) {
	if m.asksFullSnapshot(t) {
		return time.Time{}, time.Time{}, false
	}
	window := time.Duration(t.producer.StatefulRecoveryWindowInMinutes()) * time.Minute
	if window <= 0 || oldestGap.IsZero() {
		// with no window to count from, every start asked for again is asked from
		after = m.capped(t, m.oldestAskedGap(t, oldestGap))
		return after, after, false
	}
	now := m.clock.Now()
	low := t.earliestNow(now).Add(-window)
	if t.refused {
		// a re-issue after the API refused the start: it likely lay before the API's window,
		// so the window's start is read on the latest clock of the minute, the reading that
		// errs toward where the API places it, but no more than the margin past the earliest
		low = earlierOf(t.latestNow(now).Add(-window), low.Add(edgeMargin(t)))
	}
	if !m.oldestAskedGap(t, oldestGap).Before(low) {
		// a start a gap asks for again that lies inside the window before the gap's own (never
		// later than the oldest gap's: earliestInWindow reads those too): the recovery asks from it,
		// as the resume point does (gap.start)
		if at, ok := m.earliestInWindow(t, low); ok {
			oldestGap = at
		}
		after = m.capped(t, oldestGap)
		return after, after, false
	}
	after = low.Add(edgeMargin(t))
	if at, ok := m.earliestInWindow(t, low); ok {
		// a gap that began inside the window, or a recovery a gap asks for again whose start
		// is still inside it, what a session dropped or may have lost: the edge would skip
		// its start. A gap whose own start is inside the window but that asks again for a
		// recovery that began before it is clamped to the edge once that start has left the
		// window (oldestAskedGap), and to the earliest start still inside it otherwise
		after = earlierOf(after, at)
	}
	return after, low, true
}

// asksFullSnapshot says a gap of the producer, its own, the rewind's or a lane's, asks for a
// recovery that was a full snapshot again (gap.asked): a timed start cannot give what the
// full snapshot carried, state older than the start, so that session would miss it. The gap's
// own start stays where it is, but the resume point published to the client is the zero time
// while this holds (publishResumePoints): the same predicate decides the request and the
// restart, so a client that restarts from the point asks for the full snapshot too.
func (m *machine) asksFullSnapshot(t *track) bool {
	if t.gap != nil && t.gap.asked.fullSnapshot() || t.rewind != nil && t.rewind.asked.fullSnapshot() {
		return true
	}
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && l.gap != nil && (l.gap.asked.fullSnapshot() || l.missedFull) {
			return true
		}
	}
	return false
}

// owesFullSnapshot says the resume point published to the client is the zero time: the
// producer asks a full snapshot again (asksFullSnapshot), or one is owed that the next request
// does not ask for yet. A full snapshot in flight that a gap's renumbering took the zero from
// (gap.renumberedFrom) is no snapshot complete for anyone until it completes: the zero is
// still owed, and settleDeferredZero puts it back or closes it at the end of the recovery. A
// late lane's lateAsked holding the zero, of a full snapshot that did not reach the lane, is
// what the lane's gap would ask for if the late spell became one, so the point stays the zero
// too: at worst one needless full snapshot after a restart, never a loss. asksFullSnapshot
// itself stays as it is, as it decides the request: a request made while the snapshot is in
// flight asks a timed start for the rest of the gap.
//
// Once the close has settled (settleAtClose: every fact handled, every held late alive
// judged) the point also keeps the zero where the machine, left running, could still come to
// ask a full snapshot over the state it is in, which no request asks for yet:
//   - a lane that missed a full snapshot (missedFull) and is late (late, lateSet: a late start
//     becomes a gap when the lane is on time again), is held for the producer's disabled period
//     (disabledSet: the enable opens a gap): every gap of such a lane asks a full snapshot. A lane that is none of these,
//     the session that merely opened while the first full snapshot was in flight, keeps the
//     timed point;
//   - the safety net could reset the session (netResetAsksZero: an enabled lane of it is above) and the
//     gap its reset would open for the producer's lane, disabled producer or not, asks the zero (netGapAsksZero): the lane missed a full snapshot, or
//     holds one through a completion's jump or a recovery that ended undelivered;
//
// A recovery still in flight at the close was ended first, as the running machine ends one it
// gives up (settleAtClose), so what its gaps and late lanes would ask for again is in the state.
func (m *machine) owesFullSnapshot(t *track) bool {
	if m.asksFullSnapshot(t) {
		return true
	}
	if t.gap != nil && t.gap.renumberedFrom != nil || t.rewind != nil && t.rewind.renumberedFrom != nil {
		return true
	}
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil {
			if l.gap != nil && l.gap.renumberedFrom != nil || l.lateSet && l.lateAsked.fullSnapshot() {
				return true
			}
			for _, h := range l.held {
				for _, j := range l.jumps {
					if j.at > h.at && j.unfinished.fullSnapshot() {
						return true
					}
				}
			}
			if m.settled {
				late := l.late || l.lateSet
				if l.missedFull && (late || l.disabledSet) || m.netResetAsksZero(s, t, l) {
					return true
				}
			}
		}
	}
	return false
}

// netResetAsksZero says the safety net could still reset the session, and the gap its reset
// opens for the lane asks the zero time (netGapAsksZero). The net could reset it when an enabled
// lane of it is above the stale limit (above): the reset (reset) opens a gap for every lane of
// the session, a disabled producer's included (loseLane for each), whichever lane was stale, so
// the session may be reset on an enabled lane's account and then every lane of it counts. Or
// when the net reached a reset while the feed was closing that only the closing refused
// (wouldReset): the running machine would have made it then, with the gaps read at that time
// (lane.resetAsksZero), which a later fresh sample does not undo.
func (m *machine) netResetAsksZero(s *session, t *track, l *lane) bool {
	if s.wouldReset && l.resetNoted {
		return l.resetAsksZero
	}
	return m.netMayReset(s) && m.netGapAsksZero(s, t, l)
}

// netMayReset reports whether the safety net could still reset the session: an enabled lane of
// it is above the stale limit.
func (m *machine) netMayReset(s *session) bool {
	return slices.ContainsFunc(s.lanes, func(o *lane) bool { return o.above && m.catalog.enabled(o.producer) })
}

// netGapAsksZero says the gap the safety net's reset would open for the lane asks the zero
// time, as trigger builds it: from the lane's start, with the starts the lane holds
// (laneHeldAsked), and a lane that missed a full snapshot.
func (m *machine) netGapAsksZero(s *session, t *track, l *lane) bool {
	return l.missedFull || m.resetAsked(t, s, l).fullSnapshot()
}

// resetAsked are the starts the gap of the safety net's reset carries for the lane, besides its
// own start: what the lane's queue holds the recoveries of (laneHeldAsked) from the lane's start.
func (m *machine) resetAsked(t *track, s *session, l *lane) starts {
	return m.laneHeldAsked(t, s, l, l.start())
}

// earliestInWindow is the earliest time at or after low among the starts of the producer's
// gap, the client's rewind and its lanes' gaps, the starts of the recoveries that its lanes'
// gaps ask for again (gap.asked) and their repeat (gap.repeat), and whether there is one. The
// producer's own gap asks for the recovery it covered that was given up (askedAgainFrom); one
// a session dropped is that lane's gap from then on (retryWhatWasDropped).
func (m *machine) earliestInWindow(t *track, low time.Time) (time.Time, bool) {
	var earliest time.Time
	found := false
	consider := func(at time.Time, ok bool) {
		if ok && !at.Before(low) && (!found || at.Before(earliest)) {
			earliest, found = at, true
		}
	}
	if t.gap != nil {
		consider(t.gap.from, true)
		consider(t.gap.asked.earliestFrom(low))
		if t.gap.repeat.set {
			consider(t.gap.repeat.at, true)
		}
	}
	if t.rewind != nil {
		consider(t.rewind.from, true)
		consider(t.rewind.asked.earliestFrom(low))
		if t.rewind.repeat.set {
			consider(t.rewind.repeat.at, true)
		}
	}
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && l.gap != nil {
			consider(l.gap.from, true)
			consider(l.gap.asked.earliestFrom(low))
			if l.gap.repeat.set {
				consider(l.gap.repeat.at, true)
			}
		}
	}
	return earliest, found
}

// windowEdgeMargin is how far after the window's start (earliestNow less the window) a
// recovery's start goes at most when it lies before that start and is clamped (edgeMargin). The earliest clock the alives of the last minute show reads
// early by the transit of an alive that was delayed, and the API refuses a start before its
// window: clamped to the window's start read so, every retry would be refused for as long
// as delayed alives keep arriving. The margin keeps a clamped start inside the window for a
// delay of up to a minute. A gap that began inside the window is asked for from where it
// began, however near the edge; one older than the window loses up to the margin at its
// edge, past what the window already cut from it.
const windowEdgeMargin = time.Minute

// edgeMargin is the margin after the producer's window start that a recovery's start
// before the window is clamped to at most: windowEdgeMargin, at most a
// quarter of the window. A full minute of a short window would reach the producer's now
// (for a window of a minute, with alives on time), and a gap older than the window would
// be asked for from the producer's now, past everything the window still holds of it; a
// quarter skips at most a quarter of the window, and covers a delayed alive of up to that.
func edgeMargin(t *track) time.Duration {
	window := time.Duration(t.producer.StatefulRecoveryWindowInMinutes()) * time.Minute
	return min(windowEdgeMargin, window/4)
}

// windowStart is the earliest start a recovery of the producer may have now: the
// producer's now less its stateful recovery window, by the producer's clock, as the
// gaps' starts are. Not ok when the producer has no window. It reads the latest
// producer's clock the alives of the last minute show (latestNow): the safety net's
// window checks take it so, as it places the window's start no earlier than the
// earliest reading (earliestNow) that a recovery's start is clamped with (after; its
// re-issues after a refusal read no later than this, and at most edgeMargin past the
// earliest), and a
// reset is refused, never made, when the two disagree. Each side errs the safe way: the
// clamp asks for more, the net resets less. The last alive's clock alone would not do:
// an alive delayed in transit reads it early, and the window's start with it, so a
// reset would pass whose follow-up, clamped once that alive has left the minute and
// on-time alives place the window's start later, skips what lies after the checkpoint.
func (m *machine) windowStart(t *track) (time.Time, bool) {
	window := time.Duration(t.producer.StatefulRecoveryWindowInMinutes()) * time.Minute
	if window <= 0 {
		return time.Time{}, false
	}
	return t.latestNow(m.clock.Now()).Add(-window), true
}

// capped is point, but no later than the producer's now as a point may be placed
// at it (pointNow): a timestamp from the producer's future, a component's fast
// clock, an alive stamped ahead or a bad value, moves neither a recovery nor a
// resume point past what the producer has sent. The zero time, a full snapshot,
// stays as it is.
func (m *machine) capped(t *track, point time.Time) time.Time {
	if point.IsZero() {
		return point
	}
	return earlierOf(point, t.pointNow(m.clock.Now()))
}

// accepted says the API took the request; arrived is when it did, on the monotonic
// clock, which an answer handled later makes earlier than now: it is the recovery's
// acceptedAt, and nothing else. Everything the acceptance decides, the reset, the
// cancellation's backoff, the pruning, is judged at the actor's own time.
func (m *machine) accepted(t *track, a *active, arrived time.Duration) {
	mono := m.mono()
	for _, s := range m.sessions {
		if p := s.pending; p != nil && p.asked[t.id] == a {
			// a is not marked accepted yet: it counts among the recoveries awaited
			m.cancelResetWaitingForDisabledProducer(s, mono)
		}
	}
	a.accepted = true
	a.acceptedAt = arrived
	m.publishInfo(t, a, true)
	for _, s := range m.sessions {
		if p := s.pending; p != nil && p.asked[t.id] == a && p.allAccepted() {
			m.lastAcceptance(s, p, mono)
		}
	}
	if t.active == a && len(a.awaited) == 0 {
		// no session is left to take the snapshot_complete: nothing would ever complete it
		m.complete(t, a, mono)
	}
}

// lastAcceptance says the API has accepted every recovery the reset asked for. The
// reset is made from what holds now, not from what held when the net asked: every
// producer of the session that the catalog has enabled must have, as its recovery in
// flight, the one the net asked for, accepted (one enabled since has none that
// covers what the reset drops), and no other session's queue may be missing, nor
// a backlog reach past a recovery window.
func (m *machine) lastAcceptance(s *session, p *pendingReset, mono time.Duration) {
	// the catalog changes while the actor runs: every check below is made on this one
	// reading of it, which reconciles the enable epoch first (seeEnabling): a disable and an
	// enable since the last reading open the gap of the disabled period, which the net's
	// recovery in flight does not cover, and the open-gap check below vetoes the reset. A
	// producer enabled after it is treated as one enabled during the reset: reset marks it
	// down, its lane has the reset's gap, and its recovery is asked for once the reset is done.
	enabledAt := make(map[int]bool, len(s.lanes))
	for _, l := range s.lanes {
		enabledAt[l.producer] = m.seeEnabling(m.byID[l.producer])
	}
	enabled := func(id int) bool { return enabledAt[id] }
	for _, l := range s.lanes {
		if !enabled(l.producer) {
			if p.asked[l.producer] != nil {
				// the net asked for it, so its queue holds what it sent while it was enabled,
				// which no check below covers once it is skipped
				m.resetNotMadeForDisabledProducer(s, l.producer, mono)
				return
			}
			continue
		}
		t := m.byID[l.producer]
		// asked == nil is a producer enabled since; the other two are guards no sequence
		// reaches, since a recovery that ends cancels the reset before anything else runs
		if asked := p.asked[l.producer]; asked == nil || t.active != asked || !asked.accepted {
			m.resetNotMadeForChangedProducer(s, l.producer, mono)
			return
		}
		if !m.askable(t, mono) {
			// silent, say, since it was accepted: its follow-up would wait with the queue gone
			m.resetNotMadeForProducerThatCannotBeAsked(s, l.producer, mono)
			return
		}
		if !m.offsetFresh(t, mono) {
			// the offset the stale samples were measured with has lapsed since: the
			// age they said is not one the net would act on now
			m.resetNotMadeForOffsetThatLapsed(s, l.producer, mono)
			return
		}
		if m.hasDownGaps(t) {
			// a gap opened since the net asked, with the recovery still in flight (an
			// unsubscribed alive before the API accepted it, say): that recovery does not
			// cover it, and the producer's ordinary recovery goes first
			m.resetNotMadeForOpenGap(s, l.producer, mono)
			return
		}
	}
	if id, ok := m.awaitsOtherSessionsChannel(s, enabled); ok {
		m.resetNotMadeForOtherChannel(s, id, mono)
		return
	}
	if id, ok := m.checkpointAhead(s, enabled); ok {
		m.resetNotMadeForCheckpointAhead(s, id, mono)
		return
	}
	if id, ok := m.producerOutsideWindow(s, enabled); ok {
		m.resetNotMadeOutsideWindow(s, id, mono)
		return
	}
	if id, why, ok := m.askedFromTheWindowEdge(s, p, enabled); ok {
		m.resetNotMadeForRecoveryFromTheWindowEdge(s, id, why, mono)
		return
	}
	m.reset(s, p)
}

// askedFromTheWindowEdge finds, among the enabled producers the net asked for, one
// whose recovery started (a.netAfter, as it went out, less edgeMargin when it
// took that) before the producer's window start now plus the reserve (resetReserve). The check at the start of the net looks at the checkpoint
// alone, but a recovery starts at the earlier of the client's pending rewind and the
// checkpoint, clamped to the window then: what it replays of the rewind from before
// the checkpoint can only be in the old queue, and the follow-up after the reset
// starts at the window as it is by then, later. A full snapshot (the zero time)
// starts nowhere and is never at risk. Only a recovery that started before the
// session's checkpoint, as it was when the recovery was asked for, is looked at: one
// that started at the checkpoint covers what lies after it, and what the session
// processed meanwhile is a duplicate at most; why it started earlier (a client's rewind,
// an earlier gap of the producer) is what the warning says. One that started earlier only
// for the session's own late start is not looked at either: what the queue's limit may
// have dropped from there is gone or delivered, reset or not, the reset drops nothing of
// it that the old queue would still deliver for certain (the replay goes behind a backlog
// at the limit), and the follow-up starts at the late start, clamped to the window then;
// without the reset, the session lags, and the late start is asked for only once the lane
// is on time again, from a window that has moved on. A client's rewind earlier than the
// session's checkpoint is named rather than the late start (earlierThanCheckpoints),
// before or after where the recovery started, and looked at.
func (m *machine) askedFromTheWindowEdge(s *session, p *pendingReset, enabled func(int) bool) (int, string, bool) {
	for _, l := range s.lanes {
		a := p.asked[l.producer]
		if a == nil || a.netAfter.IsZero() || !enabled(l.producer) {
			continue
		}
		why, earlier := a.earlier[s.id]
		if !earlier || why == whyFirstFoundLate {
			// it started at the session's checkpoint then: what lies between that and the
			// checkpoint now was processed meanwhile, and the follow-up starts at the
			// checkpoint, which the window check at the start of the net looked at; or at
			// the session's own late start (above)
			continue
		}
		t := m.byID[l.producer]
		if start, ok := m.windowStart(t); ok && a.netAfter.Before(start.Add(resetReserve(t))) {
			return l.producer, why, true
		}
	}
	return 0, "", false
}

// resetNotMadeForRecoveryFromTheWindowEdge cancels a reset whose recovery of the
// net's started so near the window's edge that the window would move past the start
// before the follow-up: the accepted recoveries finish on the queue as it is.
func (m *machine) resetNotMadeForRecoveryFromTheWindowEdge(s *session, producerID int, why string, mono time.Duration) {
	m.resetNotMade(s, mono, "The safety net did not reset session %s: its recovery of producer %d starts so near the edge of the producer's recovery window of %d minutes"+
		" (%s) that a recovery after the reset could not repeat what it replays",
		s.id, producerID, m.byID[producerID].producer.StatefulRecoveryWindowInMinutes(), why)
}

func (m *machine) publishInfo(t *track, a *active, successful bool) {
	m.out.recoveryInfo(t.id, newRecoveryInfoImpl(a.after, a.issuedWall, a.requestID, successful, m.settings.nodeID))
}

// complete says every awaited session has seen the snapshot_complete: the gaps
// it covers are closed. With gaps left that opened since, one more recovery;
// with none, the producer is up.
//
// A pending reset of another session is left as it is: a session's reset is
// cancelled only by its own snapshot_complete, the one evidence that its backlog
// was replaced; a recovery cannot complete before that session has seen it, so a
// reset that waited for it is cancelled by then. A session whose reset is under way is awaited too, and its
// snapshot_completes are ignored, so no recovery of a producer it receives completes
// for it while it is; one it dropped, and is taken out of, may complete for the others.
// Either way the gap the reset opened has a number later than the recovery covers, and
// stays until the recovery asked for after it.
func (m *machine) complete(t *track, a *active, mono time.Duration) {
	if len(a.awaited) == 0 && a.closedUnsettled && !a.delivered {
		// every way the awaited set empties ends here: the last session left after taking the
		// marker without settling through it (closed, or the others dropped the recovery
		// first), and no other delivered. Nothing witnesses that the replay arrived, so the
		// producer does not come up for it; the gaps stay open and are asked for again
		m.giveUp(t, mono, "the last session closed after it took the snapshot_complete and before it settled through it", true)
		return
	}
	// before the checkpoints move and the producer can come up: a disable since the last
	// reading is a gap this recovery, asked before it, does not cover
	m.seeEnabling(t)
	t.active = nil
	repeat := m.repeatFor(t, a)
	m.settleDeferredZero(t, a, false, repeat)
	t.pausedUntil = mono
	m.out.requestEnded(a.requestID)
	m.out.finished(m.endOfRecovery(RequestEnd{ProducerID: t.id, RequestID: a.requestID, Completed: true}, a.awaited, a.takenOut))
	if a.dropped {
		// what it sent may still be on its way to a session that dropped it, ahead of the
		// snapshot_complete of the recovery that replaces it, whatever completed it: it is
		// remembered as one that ended without reaching that session
		m.remember(t, m.endedOf(t, a))
	}
	for _, s := range m.sessions {
		l := s.lane(t.id)
		if l == nil {
			continue
		}
		if a.seen[s.id] {
			// the lane has what the recovery sent: the starts the recovery stands for are
			// settled, and where it closed a gap the next recovery asks from once. A start to
			// repeat goes when the recovery was asked for with it (active.leftToRepeat)
			l.repeat = a.leftToRepeat(s, l.repeat)
			var kept starts
			for _, at := range l.lateAsked {
				if a.standsFor(at) {
					if l.lateSet && !at.IsZero() && at.After(a.after) {
						l.repeat = l.repeat.earlier(repeatStart{at: at, set: true})
					}
					continue
				}
				kept = kept.with(at)
			}
			l.lateAsked = kept
			if l.lateSet {
				l.repeat = l.repeat.earlier(repeat)
				// a late start from nothing is no reason for a second full snapshot once one
				// has completed for the lane: it becomes the snapshot's asOf
				if a.after.IsZero() && l.lateFrom.IsZero() {
					l.lateFrom = a.asOf
				}
			}
			// the starts the recovery stands for leave the unfinished starts of the jumps the
			// lane still keeps, as they leave lateAsked: a zero of a full snapshot that was
			// given up is not read again when the lane turns quiet after this completion
			for i := range l.jumps {
				j := &l.jumps[i]
				j.repeat = a.leftToRepeat(s, j.repeat)
				// a lane that had finished nothing at the given up one is late from no earlier
				// than the snapshot that completed, as lateFrom above
				if a.after.IsZero() && j.from.IsZero() {
					j.from = a.asOf
				}
				var kept starts
				changed := false
				for _, at := range j.unfinished {
					if a.standsFor(at) {
						changed = true
						if !at.IsZero() && at.After(a.after) {
							j.repeat = j.repeat.earlier(repeatStart{at: at, set: true})
						}
						continue
					}
					kept = kept.with(at)
				}
				if changed {
					j.unfinished = kept
				}
			}
			// the snapshot is as of the request, and what came after was in the queue before it.
			// A lane whose checkpoint was the zero time had nothing finished before the snapshot,
			// and the jump says it moved from the snapshot's asOf, not from the zero time.
			before := l.checkpoint
			from := before
			if a.after.IsZero() && from.IsZero() {
				from = a.asOf
			}
			l.jump(mono, starts(nil).with(a.after), nil, repeat, from, before, a.beforeWindow || a.after.After(a.netAfter))
		} else if l.lateSet {
			// a lane that did not see the marker keeps the recovery's start as one that has
			// not reached it
			l.lateAsked = l.lateAsked.with(a.after)
		}
		// a full snapshot closes a gap whatever it starts at, with the start the gap has to
		// repeat: the state it gives stands for both. A lane still late keeps its late start
		// and its start to repeat alike
		if l.gap != nil && l.gap.seq <= a.covers {
			l.gap = nil
			l.hasLoss = false
		}
		if a.seen[s.id] {
			// only the full snapshot gives what the lane missed of it; a timed recovery's
			// complete, issued for other lanes' gaps, does not
			if a.after.IsZero() {
				l.missedFull = false
			}
			l.checkpoint = laterOf(l.checkpoint, a.asOf)
		}
	}
	if t.gap != nil && t.gap.seq <= a.covers {
		t.gap = nil
	}
	if t.rewind != nil && t.rewind.seq <= a.covers {
		t.rewind = nil
	}
	t.rearm()
	m.counters.completed++
	if m.witnessed(a) {
		t.everRecovered = true
	}
	m.log.Infof("Recovery %d of producer %d completed in %d ms, for %v",
		a.requestID, t.id, (mono - a.issuedMono).Milliseconds(), a.causes)
	if !m.hasDownGaps(t) {
		m.bringUp(t, causeRecoveryCompleted)
	}
	// the gaps left, and those of a disabled period that the reading of the bring-up found
	if m.hasDownGaps(t) {
		m.maybeRequest(t, mono)
	}
}

// repeatFor is the start a completed recovery a hands on: none when a was a full snapshot;
// else the earliest of the starts of the gaps it closed, the producer's, the client's rewind
// and the lanes', that it covered and that lateness alone did not open. A gap's start is its
// own, or earlier the earliest timed start it asks for again (gap.asked); its repeat hands on
// nothing, nor does a start asked for again that is no earlier than the repeat, as a recovery
// from the repeat that ended without completing leaves one: a slow session the net resets again and again would ask from it for ever, as the
// net's recovery before each reset is given up by it.
//
// The gap that lateness opened is left out on purpose, also the first time: each
// longer replay makes a slow session late again, and in a simulation of one, repeating that
// start once lost more messages than it saved with a queue of 5,000. A gap the recovery was clamped for is repeated from where the recovery asked from
// when that lies after the gap's start, as what the gap began at was outside the window. A gap
// that a later client start renumbered while the recovery was in flight (gap.reseededBy) is
// repeated from where the recovery asked from too. It is read before settleDeferredZero takes
// that mark off.
func (m *machine) repeatFor(t *track, a *active) repeatStart {
	if a.after.IsZero() {
		return repeatStart{}
	}
	clamped := a.beforeWindow || a.after.After(a.netAfter)
	var repeat repeatStart
	consider := func(g *gap) {
		if g != nil && g.reseededBy == a {
			repeat = repeat.earlier(repeatStart{at: a.after, set: true})
			return
		}
		if g == nil || g.seq > a.covers || g.onlyLate || g.from.IsZero() {
			return
		}
		at := g.from
		if earliest, ok := g.asked.earliestTimed(); ok && (!g.repeat.set || earliest.Before(g.repeat.at)) {
			at = earlierOf(at, earliest)
		}
		if clamped && a.after.After(at) {
			at = a.after
		}
		repeat = repeat.earlier(repeatStart{at: at, set: true})
	}
	consider(t.gap)
	consider(t.rewind)
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil {
			consider(l.gap)
		}
	}
	return repeat
}

// retryRangeOf is what a session that drops the recovery asks for again: from where the
// recovery started (the zero time, a full snapshot, is the earliest of all), and from where
// the producer's own gap started when the recovery covered it. It is taken while the
// recovery is in flight, or as it ends, before what it covers is closed.
func (m *machine) retryRangeOf(t *track, a *active) retryRange {
	r := retryRange{after: a.after, from: a.from}
	if t.gap != nil && t.gap.seq <= a.covers {
		r.outage, r.hasOutage = t.gap.from, true
	}
	return r
}

// retryWhatWasDropped leaves the lane with a gap that asks for the recovery again: from the
// earliest of the range's starts and where the lane's own gap started. The gap is merged
// with the lane's, so the earlier start is kept, and it has a new number, later than
// anything the recovery covers, so it stays open when the recovery ends.
//
// What the lane's gap carries is kept: a reset's mark (the producer stays down for it
// until a recovery has reached the session) and where a loss of the queue began (a start
// the client sets later never replaces that). The producer's own gap, when the recovery
// covered it, is a loss of the lane's from then on: what the producer did not send is
// missing whatever the start, as it was while the gap was the producer's. A pending
// reset's mark is cleared, as the gap now stands for a recovery that is missing, not for
// a reset not made yet.
func (m *machine) retryWhatWasDropped(l *lane, r retryRange) {
	from := r.after
	if from.IsZero() {
		// a full snapshot asked for what the gap's start would not: the gap still starts
		// where the work it stands for does (the resume point), the zero is in gap.asked
		from = r.from
	}
	if r.hasOutage {
		from = earlierOf(from, r.outage)
		// the producer's gap, which a start the client sets never moved, is the lane's now
		l.lose(r.outage)
	}
	m.renumbering(m.byID[l.producer], l.gap)
	l.gap = m.openGap(l.gap, from, false, causeRecoveryDiscarded)
	// clamped to the window again a moment later, the gap's start would ask from past where
	// the recovery it repeats asked: what lies between would never be asked for
	l.gap.addAsked(starts{r.after})
}

// witnessed reports whether a session still open saw the recovery's
// snapshot_complete. Only then did the snapshot reach a queue that is still
// there; a recovery whose every witness closed since leaves the producer as
// never recovered, so a session opened next starts from the client's seed.
func (m *machine) witnessed(a *active) bool {
	for id := range a.seen {
		if m.session(id) != nil {
			return true
		}
	}
	return false
}

// failed says the API did not accept the recovery, or it timed out: it is asked
// for again after the backoff. Once it has failed more often in a row than it is
// re-issued, the producer stays down and it is asked for at a slow, steady pace.
func (m *machine) failed(t *track, a *active, mono time.Duration, reason, how string) {
	if how == endedTimedOut || a.after.IsZero() {
		// no snapshot complete in time, nor the maximum recovery time: what it sent may be
		// on its way, and its start may be inside the window still, so the recovery that asks
		// again asks from no later than it did, as one given up does (askedAgainFrom). A
		// refusal, or an error of the API that may have applied it, of a full snapshot does
		// the same: it covered gaps of lanes whose own need was only the zero of the lane
		// that forced it, which is gone with that lane, and no timed retry makes it up. A
		// timed request that is refused keeps its own rule: the start likely lay before the
		// API's window
		m.askedAgainFrom(t, a)
	}
	m.ended(t, a, mono, how, false)
	m.publishInfo(t, a, false)
	m.counters.failed++
	if !m.hasGaps(t) {
		// nothing is missing, so nothing is asked for again, and nothing failed in a row
		t.failures, t.refused = 0, false
		m.upIfNothingMissing(t)
		return
	}
	if how == endedRefused {
		// the start was likely before the API's window: the re-issues clamp on the latest
		// clock of the minute (after)
		t.refused = true
	}
	m.escalate(t, mono, fmt.Sprintf("Recovery %d of producer %d failed, %s", a.requestID, t.id, reason))
}

// escalate counts one more failure in a row of the producer's recoveries: the
// next is asked for after a backoff, and once there have been more in a row than
// are re-issued the producer stays down and it is asked for at a slow, steady pace.
// what says what failed, for the log.
func (m *machine) escalate(t *track, mono time.Duration, what string) {
	t.failures++
	if t.failures > recoveryReissues {
		t.retryAt = mono + slowRetryInterval
		// the first of the streak that reaches the slow pace is a warning; the
		// rest, one per producer per interval for as long as it lasts, are debug
		msg := fmt.Sprintf("%s; %d in a row, so the producer stays down and it is asked for every %s",
			what, t.failures, slowRetryInterval)
		if t.failures == recoveryReissues+1 {
			m.log.Warnf("%s", msg)
		} else {
			m.log.Debugf("%s", msg)
		}
		m.markDown(t, causeRecoveryFailed)
		return
	}
	t.retryAt = mono + backoff(firstReissueBackoff, t.failures)
	// the first failure of a streak is a warning; the rest, until a recovery ends it, are debug
	msg := fmt.Sprintf("%s; asked for again in %s", what, t.retryAt-mono)
	if t.failures == 1 {
		m.log.Warnf("%s", msg)
	} else {
		m.log.Debugf("%s", msg)
	}
}

// backoff is the pause before the attempt-th re-issue: first, doubled for each
// next one.
func backoff(first time.Duration, attempt int) time.Duration {
	return first << min(max(attempt-1, 0), 20)
}

// giveUp says the recovery's snapshot will not come, through no fault of the
// request: lost with a queue, or by the producer. It is no longer waited for, its
// gaps stay open, and no failure is counted. lost says a queue or the connection
// took it, which is no failure of the net's: a reset waiting for it is cancelled
// without the net's backoff.
func (m *machine) giveUp(t *track, mono time.Duration, reason string, lost bool) {
	a := t.active
	if a == nil {
		return
	}
	how := endedGivenUp
	if lost {
		how = endedLost
	}
	m.askedAgainFrom(t, a)
	m.ended(t, a, mono, how, lost)
	m.counters.abandoned++
	m.log.Infof("Recovery %d of producer %d given up: %s", a.requestID, t.id, reason)
}

// askedAgainFrom has the gaps the recovery a covers, the producer's and the lanes', ask for
// it again from no later than it asked (gap.asked) while that is inside the window: asked for
// from the window's edge as it is then, a recovery clamped to the window would never ask for
// what lies between its start and the edge. A gap that needs nothing from so early leaves the
// start to the gap that does (gap.askedForAnother). Before the recovery is ended, and before an alive
// or the silence opens the producer's gap anew, past what the recovery covers.
func (m *machine) askedAgainFrom(t *track, a *active) {
	again := func(g *gap) {
		if g != nil && (g.seq <= a.covers || g.renumberedFrom == a) && !g.askedForAnother(a) {
			g.asked = g.asked.with(a.after)
		}
	}
	again(t.gap)
	again(t.rewind)
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil {
			again(l.gap)
		}
	}
}

// settleDeferredZero settles what renumbering (renumbering) deferred for the recovery a: the
// full snapshot's start it took off the gaps the recovery covered. A recovery that ended without
// completing (restore: refused, not accepted, timed out, given up, lost with a queue or the
// connection) never gave the session its snapshot, so the zero is put back and the next recovery
// asks for it again. A completion closes what the recovery covered and leaves no zero. A timed
// start a later client start replaced while the recovery was in flight (gap.reseededBy) is kept
// for a retry when it ends without completing, and goes with a completion. A start a gap took
// only because a lane was late while the recovery was in flight (gap.lateOver) is taken off
// when the recovery completes for a lane that saw its marker, and the gap takes the start to
// repeat that the recovery hands on; otherwise the mark alone goes and the start stays. Every end goes
// through here, by way of ended and complete.
func (m *machine) settleDeferredZero(t *track, a *active, restore bool, repeat repeatStart) {
	settle := func(g *gap) {
		if g != nil && g.renumberedFrom == a {
			if restore {
				g.asked = g.asked.with(time.Time{})
			}
			g.renumberedFrom = nil
		}
	}
	settle(t.gap)
	settle(t.rewind)
	for _, s := range m.sessions {
		l := s.lane(t.id)
		if l == nil {
			continue
		}
		settle(l.gap)
		if g := l.gap; g != nil && g.reseededBy == a {
			if !restore {
				// the recovery completed: what it replayed is from its start on, the start
				// the client replaced included, so no retry needs it
				g.asked = g.asked.without(a.after)
			}
			g.reseededBy = nil
		}
		if g := l.gap; g != nil && g.lateOver == a {
			if !restore && a.seen[s.id] {
				g.asked = g.asked.without(a.after)
				// a start to repeat that the lane brought into the gap goes as one the lane still
				// holds (complete); a queue lost since has taken the mark off
				g.repeat = a.leftToRepeat(s, g.repeat).earlier(repeat)
			}
			g.lateOver = nil
		}
	}
}

// How a recovery ended, as the net's warning says it.
const (
	endedRefused  = "refused by the API"
	endedTimedOut = "timed out"
	endedGivenUp  = "given up"
	endedLost     = "lost with a queue or the connection"
)

// jumpOverUnfinished gives every lane that saw the marker of a recovery that ends without
// completing the jump a completion would give it: what the recovery sent into the lane's queue
// ahead of the marker may be lost to a delivery the lane took meanwhile and has not handled
// yet (a held late alive, a queued sample), whichever way the recovery ended. The checkpoint
// stays where it is, since nothing says the replay arrived; the jump keeps the start asked (a
// zero for a full snapshot) as both asked and unfinished, and no repeat, and the settle forgets it
// as it forgets a completion's. The lanes that did not see the marker are covered by the
// recovery's record of what it did not deliver (ended.undelivered).
func (m *machine) jumpOverUnfinished(t *track, a *active, mono time.Duration) {
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && a.seen[s.id] {
			l.jump(mono, starts(nil).with(a.after), starts(nil).with(a.after), repeatStart{}, l.checkpoint, l.checkpoint,
				a.beforeWindow || a.after.After(a.netAfter))
		}
	}
}

// ended says the recovery is no longer waited for, without completing: what it
// sent may still be on its way, ahead of the snapshot of the next one asked for.
// Whichever way a recovery ends, a reset that asked for it is cancelled: the
// session's backlog would be dropped with nothing sure to repeat it. The net's
// backoff starts unless a lost queue or connection ended it.
//
// how is one of the fixed classifications below, never text that came from the API:
// it is what the net's warning says.
func (m *machine) ended(t *track, a *active, mono time.Duration, how string, lost bool) {
	t.active = nil
	m.settleDeferredZero(t, a, true, repeatStart{})
	m.lateOverRecovery(t, a)
	m.jumpOverUnfinished(t, a, mono)
	t.pausedUntil = mono
	m.out.requestEnded(a.requestID)
	m.out.finished(m.endOfRecovery(RequestEnd{ProducerID: t.id, RequestID: a.requestID}, a.awaited, a.takenOut))
	m.remember(t, m.endedOf(t, a))
	m.cancelResetsAskedFor(t, a, mono, how, lost)
}

// cancelResetsAskedFor cancels every pending reset whose preflight recovery of the
// producer is a; the number of resets cancelled.
func (m *machine) cancelResetsAskedFor(t *track, a *active, mono time.Duration, how string, lost bool) int {
	n := 0
	for _, s := range m.sessions {
		if s.pending == nil || s.pending.asked[t.id] != a {
			continue
		}
		n++
		switch {
		case lost:
			// a loss of a queue or the connection is no failure of the net's: no backoff,
			// nothing counted
			m.dropPending(s)
		case how == endedRefused || how == endedTimedOut:
			m.resetNotMade(s, mono, "The safety net did not reset session %s: recovery %d of producer %d ended before it: %s",
				s.id, a.requestID, t.id, how)
		default:
			// given up: the net waits, and counts only a producer disabled meanwhile
			m.cancelResetQuietly(s, mono)
		}
	}
	return n
}

// ---- event recoveries

var (
	// errEventRecoveryConnectionDown is why an event recovery is refused while the
	// connection is down: its snapshot would go to queues that are gone, or not bound
	// yet, and nothing would give it up. The transport tells the machine nothing
	// about the connection as a whole: the actor reports it up at the start, and what
	// a drop loses is told per session, as a lost channel. The refusal stays for a
	// transport that reports the connection as a whole.
	errEventRecoveryConnectionDown = errors.New("recovery: the connection is not up")
	// errFeedClosing is why an event recovery is refused once the feed is
	// closing, and why one in flight ends when the feed closes.
	errFeedClosing = errors.New("recovery: the feed is closing")
	// errLostQueue is why an event recovery is given up: its snapshot went with a
	// queue that was lost.
	errLostQueue = errors.New("its snapshot went with a lost queue")
	// errDiscarded is why an event recovery ends as failed: what it sent was dropped
	// because the client had the producer disabled.
	errDiscarded = errors.New("its messages were dropped because the producer was disabled")
	// errNotAwaited is why an event recovery ends failed, not completed, when no session
	// awaits its snapshot_complete and none saw it: the last that received the event closed
	// before it arrived.
	errNotAwaited = errors.New("no session that receives the event is left, so nothing says its snapshot complete arrived")
	// errNoReceiver is why an event recovery that waited for a channel ends failed: the
	// sessions that received the event closed meanwhile.
	errNoReceiver = errors.New("no session that receives the event is left")
)

// recoverEvent asks for one event's messages again, odds or stateful, and
// answers with the request id it will run under, or why it is refused: the feed
// is closing or closed, the producer is not known, the connection is down, or
// the producer has maxPendingEventRecoveries in flight. A producer the catalog
// has disabled is not refused: the request is the client's, whatever the
// producer's state. A request for an event and kind that is
// in flight, or waiting for a channel, is that one: it gets its id, unless no session
// awaits the one in flight any more and none saw its snapshot_complete. The
// outcome comes through the outbox, whenever it is: a refusal here is no
// outcome, the caller has no recovery.
func (m *machine) recoverEvent(producerID int, eventID types.URN, stateful bool) (int, error) {
	if m.closing || m.closed {
		return 0, errFeedClosing
	}
	t := m.known(producerID)
	if t == nil {
		return 0, fmt.Errorf("recovery: unknown producer %d", producerID)
	}
	for _, e := range m.eventRecoveries {
		// one no session awaits any more, and none saw, is not joined: its snapshot may have
		// gone before a session opened since was bound, and it ends failed (eventNotAwaited);
		// the ask is a new request, which the sessions that receive the producer now await
		if e.producerID == producerID && e.eventID == eventID && e.stateful == stateful &&
			len(e.awaited) > 0 {
			return e.requestID, nil
		}
	}
	for _, d := range m.deferred {
		if d.producerID == producerID && d.eventID == eventID && d.stateful == stateful {
			return d.requestID, nil
		}
	}
	if !m.connected {
		m.counters.eventRefused++
		m.log.Debugf("Event recovery of %s not accepted: the connection is not up", eventID.ToString())
		return 0, errEventRecoveryConnectionDown
	}
	if len(m.eventReceivers(t, eventID)) == 0 {
		// nobody could receive what it sends, or its snapshot_complete: refused before any
		// request, and nothing is tracked or counted against the producer's slots
		m.counters.eventRefused++
		m.counters.eventNoReceiver++
		if n := m.counters.eventNoReceiver; n == 1 || n%1000 == 0 {
			m.log.Warnf("Event recovery of %s of producer %d not accepted: no session receives it, %d refused so far", eventID.ToString(), producerID, n)
		} else {
			m.log.Debugf("Event recovery of %s of producer %d not accepted: no session receives it", eventID.ToString(), producerID)
		}
		return 0, fmt.Errorf("recovery: producer %d, event %s: %w", producerID, eventID.ToString(), ErrNoEventReceiver)
	}
	if n := m.pendingEvents(producerID); n >= maxPendingEventRecoveries {
		m.counters.eventRefused++
		m.log.Debugf("Event recovery of %s not accepted: %d in flight for producer %d", eventID.ToString(), n, producerID)
		return 0, fmt.Errorf("recovery: producer %d has %d pending event recoveries: %w",
			producerID, n, ErrTooManyPendingEventRecoveries)
	}
	requestID := m.newRequestID()
	if m.awaitsChannelForEvent(t, eventID) {
		// a session that receives it has lost its channel: its snapshot could go to
		// either queue, or to none
		m.log.Debugf("Event recovery of %s waits for a session's channel", eventID.ToString())
		m.deferred = append(m.deferred, deferredEvent{
			requestID: requestID, producerID: producerID, eventID: eventID, stateful: stateful, deferredAt: m.mono(),
		})
		return requestID, nil
	}
	m.issueEvent(t, requestID, eventID, stateful, m.mono())
	return requestID, nil
}

// pendingEvents is how many event recoveries of the producer are in flight or
// waiting for a channel.
func (m *machine) pendingEvents(producerID int) int {
	n := 0
	for _, e := range m.eventRecoveries {
		if e.producerID == producerID {
			n++
		}
	}
	for _, d := range m.deferred {
		if d.producerID == producerID {
			n++
		}
	}
	return n
}

// issueEvent sends the event recovery to a REST worker, to be awaited by the
// sessions that receive the producer now. askedMono is when it was asked for:
// the reading its maximum recovery time counts from, earlier than now for one
// that waited for a channel.
func (m *machine) issueEvent(t *track, requestID int, eventID types.URN, stateful bool, askedMono time.Duration) {
	now := m.clock.Now()
	m.eventRecoveries[requestID] = &eventActive{
		requestID:   requestID,
		producerID:  t.id,
		eventID:     eventID,
		stateful:    stateful,
		askedMono:   askedMono,
		seq:         m.nextSeq(),
		requestedAt: t.producerNow(now),
		awaited:     m.awaitedEvent(t, eventID),
		seen:        make(map[uuid.UUID]bool),
		heardAt:     now.mono,
	}
	m.counters.eventRequested++
	m.out.eventRequest(eventRequest{
		producerID: t.id,
		producer:   t.producer.Name(),
		requestID:  requestID,
		eventID:    eventID,
		stateful:   stateful,
	})
}

// releaseDeferred asks for the event recoveries that waited for a channel, once
// no session that receives their producer waits for one. With the connection
// down by then they are refused, as one asked for then is; with the feed
// closing they end as the feed's closing ends them, and are not sent; one that
// waited longer than the maximum recovery time ends as it does when it expires.
func (m *machine) releaseDeferred() {
	var waiting []deferredEvent
	mono := m.mono()
	for _, d := range m.deferred {
		t := m.byID[d.producerID]
		switch {
		case m.closing:
			m.failDeferred(d, errFeedClosing)
		case len(m.eventReceivers(t, d.eventID)) == 0:
			// the sessions that received it are gone: nothing it sends would reach one
			m.counters.eventAbandoned++
			m.failDeferred(d, errNoReceiver)
		case m.awaitsChannelForEvent(t, d.eventID):
			waiting = append(waiting, d)
		case !m.connected:
			m.counters.eventRefused++
			m.out.eventEnded(eventOutcome{
				producerID: d.producerID, requestID: d.requestID, eventID: d.eventID,
				status: types.RecoveryStatusFailed, err: errEventRecoveryConnectionDown,
			})
		case mono-d.deferredAt > m.settings.maxRecoveryTime:
			m.expireDeferred(d)
		default:
			m.issueEvent(t, d.requestID, d.eventID, d.stateful, d.deferredAt)
		}
	}
	m.deferred = waiting
}

// failDeferred reports an event recovery that waited for a channel as failed.
// The caller takes it out of m.deferred.
func (m *machine) failDeferred(d deferredEvent, err error) {
	m.out.eventEnded(eventOutcome{
		producerID: d.producerID, requestID: d.requestID, eventID: d.eventID,
		status: types.RecoveryStatusFailed, err: err,
	})
}

// expireDeferred reports an event recovery that waited for a channel longer
// than the maximum recovery time as timed out. The caller takes it out of
// m.deferred.
func (m *machine) expireDeferred(d deferredEvent) {
	m.counters.eventExpired++
	why := "waited for a session's channel longer than " + m.settings.maxRecoveryTime.String()
	if n := m.counters.eventExpired; n == 1 || n%1000 == 0 {
		m.log.Warnf("Event recovery of %s %s, %d expired so far", d.eventID.ToString(), why, n)
	} else {
		m.log.Debugf("Event recovery of %s %s", d.eventID.ToString(), why)
	}
	m.out.eventEnded(eventOutcome{
		producerID: d.producerID, requestID: d.requestID, eventID: d.eventID,
		status: types.RecoveryStatusTimedOut, err: errors.New(why),
	})
}

// eventAnswered is the API's answer to an event recovery: accepted when err is
// nil, which puts the deadline for its snapshot_complete off, or refused, which
// ends it. An answer after a marker already said the API took the request
// changes nothing.
func (m *machine) eventAnswered(e *eventActive, err error, mono time.Duration) {
	switch {
	case e.accepted:
		// a snapshot_complete came first and said the API took it: the answer changes nothing
		m.log.Debugf("Event recovery request %d answered after a snapshot complete of it", e.requestID)
	case err == nil:
		e.accepted = true
		e.heardAt = mono
		if len(e.awaited) == 0 {
			// no session takes its snapshot_complete: nothing says its snapshot reached
			// the client, and nothing would ever complete it
			m.eventNoneAwaited(e)
		}
	default:
		m.counters.eventRefused++
		if n := m.counters.eventRefused; n == 1 || n%1000 == 0 {
			m.log.Warnf("Event recovery request %d not accepted: %s, %d refused so far", e.requestID, err, n)
		} else {
			m.log.Debugf("Event recovery request %d not accepted: %s", e.requestID, err)
		}
		m.failEvent(e, types.RecoveryStatusFailed, fmt.Errorf("the API did not accept it: %w", err))
	}
}

// eventCompleted says every awaited session has seen the event recovery's
// snapshot_complete.
func (m *machine) eventCompleted(e *eventActive) {
	m.log.Infof("Event recovery %d of %s completed", e.requestID, e.eventID.ToString())
	if t := m.byID[e.producerID]; t != nil && len(e.discarded) > 0 {
		// what it sent may still be on its way to a session that dropped it, ahead of a
		// recovery asked for later: it is remembered as one that did not reach that session
		t.rememberEvent(ended{requestID: e.requestID, seq: e.seq})
	}
	m.endEvent(e, types.RecoveryStatusCompleted, nil)
}

// eventNotAwaited ends the event recovery the API accepted that no session awaits and
// none saw: failed, not completed, as nothing says its snapshot reached the client. It
// was asked for, and its caller had its request id.
func (m *machine) eventNotAwaited(e *eventActive) {
	m.counters.eventAbandoned++
	m.log.Infof("Event recovery %d of %s ended, not completed: %s", e.requestID, e.eventID.ToString(), errNotAwaited)
	m.failEvent(e, types.RecoveryStatusFailed, errNotAwaited)
}

// failEvent ends the event recovery without completing: what it sent may still
// be ahead of a recovery asked for later.
func (m *machine) failEvent(e *eventActive, status types.RecoveryRequestStatus, err error) {
	if t := m.byID[e.producerID]; t != nil {
		t.rememberEvent(ended{requestID: e.requestID, seq: e.seq})
	}
	m.endEvent(e, status, err)
}

// endEvent takes the event recovery out of flight and reports how it ended.
func (m *machine) endEvent(e *eventActive, status types.RecoveryRequestStatus, err error) {
	delete(m.eventRecoveries, e.requestID)
	// out of the actor's in-flight registry before the end cancels the settlements waiting
	// for it: a late receipt that found it there would register one nobody cancels
	m.out.requestEnded(e.requestID)
	m.out.finished(m.endOfRecovery(RequestEnd{
		ProducerID: e.producerID, RequestID: e.requestID, Event: true,
		Completed: status == types.RecoveryStatusCompleted,
	}, e.awaited, e.discarded))
	m.out.eventEnded(eventOutcome{
		producerID: e.producerID, requestID: e.requestID, eventID: e.eventID, status: status, err: err,
	})
}

// giveUpEvents gives up the event recoveries whose snapshot_complete went with a
// lost queue: every one for a session nil, the connection's, else those still
// waiting for that session's. A queue lost is all that gives one up: the producer
// going down for any other cause, late or silent or unsubscribed, leaves them.
func (m *machine) giveUpEvents(lost *session) {
	for _, e := range m.sortedEvents() {
		if lost != nil && (!e.awaited[lost.id] || e.seen[lost.id]) {
			continue
		}
		m.counters.eventAbandoned++
		m.log.Debugf("Event recovery %d of %s given up: its snapshot went with a lost queue", e.requestID, e.eventID.ToString())
		m.failEvent(e, types.RecoveryStatusFailed, errLostQueue)
	}
}

// sortedEvents are the event recoveries in flight, the earliest asked for first,
// so what is reported of several does not depend on the map's order. The slice
// is the caller's to end them while it walks it.
func (m *machine) sortedEvents() []*eventActive {
	out := make([]*eventActive, 0, len(m.eventRecoveries))
	for _, e := range m.eventRecoveries {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b *eventActive) int {
		return cmp.Compare(a.seq, b.seq)
	})
	return out
}

// ---- gaps and checkpoints

// openGap opens a gap from from, joined with the one open: the earlier start,
// and a new number, since what is missing now is missing after any recovery
// already asked for. From the zero time, with an initial snapshot interval set,
// the gap is fixed at now less the interval, so asking again does not move it.
// pendingReset marks a gap the safety net opens for a reset it has not made yet; a
// gap joined with another that is not the net's is not the net's.
func (m *machine) openGap(open *gap, from time.Time, pendingReset bool, cause statusCause) *gap {
	if from.IsZero() && m.settings.initialSnapshot > 0 {
		from = m.clock.Now().wall.Add(-m.settings.initialSnapshot)
	}
	m.gapSeq++
	if open == nil {
		return &gap{from: from, seq: m.gapSeq, pendingReset: pendingReset, cause: cause}
	}
	open.from = earlierOf(open.from, from)
	open.seq = m.gapSeq
	open.cause = cause
	open.pendingReset = open.pendingReset && pendingReset
	open.onlyLate = false
	return open
}

// openProducerGap says the producer stopped sending: every session misses what
// came after its last subscribed alive, or, with none, after the earlier of
// fallback and the first alive's point (producerGapStart). Without either,
// nothing was received to miss.
func (m *machine) openProducerGap(t *track, fallback time.Time, cause statusCause) {
	from := t.producerGapStart(fallback)
	if !from.IsZero() {
		t.gap = m.openGap(t.gap, from, false, cause)
	}
}

// producerGapStart is where a gap of a producer that stopped sending starts: at
// its last subscribed alive (safePoint), or, with none, at fallback or at the
// first alive's point when that is earlier and a valid stamp. The alive that
// opens the gap may come after a completed recovery, and the producer may have
// stopped sending at any time since its first alive, so the start does not move
// with the alive that says so. A first point before 1970, which a producer's
// clock near 1970 can give, is no start to ask from. A zero fallback stays zero:
// no alive was handled, nothing was received to miss.
func (t *track) producerGapStart(fallback time.Time) time.Time {
	if !t.safePoint.IsZero() {
		return t.safePoint
	}
	if fallback.IsZero() {
		return time.Time{}
	}
	if validStamp(t.firstPoint) {
		return earlierOf(fallback, t.firstPoint)
	}
	return fallback
}

// resumePoint is where a recovery of the producer would have to start now for no
// session to miss anything: the oldest of the open gaps' starts (the producer's,
// the rewind's and the sessions'), of the starts and repeats a late lane keeps, and
// of the checkpoints of the sessions that receive it, since a session with no gap
// still has what it has not processed only in its queue. It is unclamped, so a client
// that resumes from it misses nothing, and not ok when no session receives the producer.
func (m *machine) resumePoint(t *track) (time.Time, bool) {
	var point time.Time
	found := false
	consider := func(at time.Time) {
		if !found || at.Before(point) {
			point, found = at, true
		}
	}
	if t.gap != nil {
		consider(t.gap.start())
	}
	if t.rewind != nil {
		consider(t.rewind.start())
	}
	received := false
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil {
			received = true
			consider(l.start())
			for _, h := range l.held {
				for _, j := range l.jumps {
					if j.at > h.at {
						if at, ok := j.unfinished.earliestTimed(); ok {
							consider(at)
						}
						if j.repeat.set {
							consider(j.repeat.at)
						}
					}
				}
				if at, ok := h.jumped.unfinished.earliestTimed(); ok {
					consider(at)
				}
				if h.jumped.repeat.set {
					consider(h.jumped.repeat.at)
				}
			}
			if l.lateSet {
				if at, ok := l.lateAsked.earliestTimed(); ok {
					// the late start asks for the recoveries its queue may have lost again
					// (lateAsked), as the delay recovery of the gap it becomes does (after)
					consider(at)
				}
				if l.repeat.set {
					// and the next recovery asks once from where a completed one closed a gap
					// while the lane was late
					consider(l.repeat.at)
				}
			}
			if l.gap != nil {
				consider(l.gap.start())
			}
			if l.disabledSet {
				consider(l.disabledFrom)
			}
			if s.wouldReset && l.resetNoted {
				consider(l.resetFrom)
			}
		}
	}
	return point, received
}

// publishResumePoints publishes each producer's resume point that moved: the
// actor calls it after every fact. Nothing before the start, when the client's
// own start stands; a producer no session receives keeps what it had; once the
// feed is closing, only a point that goes back (and a gap of the producer's
// opened after its last session closed still takes it back). Each is capped at
// the producer's now, so a client that persists it never resumes from the
// producer's future. A producer disabled before its first alive publishes a full
// snapshot until that alive, whatever the client's start, or, with an initial snapshot
// interval, the start a cold start asks from (disabledBeforeFirstAlive, coldStart).
func (m *machine) publishResumePoints() {
	if !m.started {
		return
	}
	for _, t := range m.tracks {
		point, ok := m.resumePoint(t)
		if !ok && m.closing && t.gap != nil && t.published != nil {
			// every session closed at shutdown, before what the producer's gap says
			// they missed: the point the client keeps goes back to its start all the
			// same; one never published stays so
			point, ok = earlierOf(*t.published, t.gap.from), true
		}
		if !ok {
			continue
		}
		if t.disabledUnclocked && !t.hasAlive {
			// a disable not placed on the producer's clock yet: no point is safe but a full
			// snapshot (disabledBeforeFirstAlive). With an initial snapshot interval the
			// zero time is no full snapshot to a restart but a cold start, which asks the
			// interval back from its own now, after what was dropped in the first part of it:
			// the start a cold start asked from at the feed's start is published instead,
			// or the point itself where that is earlier (coldStart)
			point = earlierOf(point, t.coldStart)
		}
		if m.owesFullSnapshot(t) {
			// a full snapshot is owed for the producer, the one the next request asks for
			// (after) or one a gap's renumbering deferred, or a late lane may have lost: a
			// timed point would restart without it, and a restart from the point would miss
			// the state older than it. The zero time is the full snapshot.
			point = time.Time{}
		}
		point = m.capped(t, point)
		moved := t.published == nil || !point.Equal(*t.published)
		goesBack := !m.closing || t.published == nil || point.Before(*t.published)
		if moved && goesBack {
			t.published = &point
			m.out.resumePoint(t.id, point)
		}
	}
}

// seed is the client's recovery start, or the zero time for a full snapshot, as a
// lane takes it: clientStart capped at the producer's now (capped), so that no lane
// holds a point in the producer's future, however far ahead the client set it.
func (m *machine) seed(t *track) time.Time {
	return m.capped(t, m.clientStart(t))
}

// seedAt is the start a lane opened at the reading at takes of a producer that has not
// recovered: the client's start capped at the producer's now then (pointNow), the reading
// the session took before its queue was bound, however late the open is handled; with
// none, and an initial snapshot interval, that interval counted back from the producer's
// now then, not from the SDK's clock, which a producer behind by more than the interval
// would leave in its future. The zero time, a full snapshot, stays as it is.
func (m *machine) seedAt(t *track, at Stamp) time.Time {
	from := m.clientStart(t)
	switch {
	case !from.IsZero():
		return earlierOf(from, t.pointNow(at))
	case m.settings.initialSnapshot > 0:
		return t.pointNow(at).Add(-m.settings.initialSnapshot)
	default:
		return from
	}
}

// clientStart is the start the client set: before the feed opened, or since while
// the producer had not recovered; the zero time for a full snapshot.
func (m *machine) clientStart(t *track) time.Time {
	if t.seeded != nil {
		return *t.seeded
	}
	return m.catalog.recoveryFrom(t.id)
}

// hasGaps reports whether the producer or any of its lanes has a gap open. The
// rewind is not one: it triggers no request.
func (m *machine) hasGaps(t *track) bool {
	if t.gap != nil {
		return true
	}
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && l.gap != nil {
			return true
		}
	}
	return false
}

// hasDownGaps reports whether the producer has a gap that keeps it down: every gap
// but those of a reset the safety net has not made yet.
func (m *machine) hasDownGaps(t *track) bool {
	if t.gap != nil {
		return true
	}
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && l.gap != nil && !l.gap.pendingReset {
			return true
		}
	}
	return false
}

// ---- the safety net

// downWhileResetting puts a producer down that is up while a session that receives it
// has a reset under way: one enabled meanwhile was skipped by the reset's own
// markDown, and its lane has the reset's gap, so the status must say so until the
// recovery asked for after the reset has completed.
//
// One that is down for a processing delay is put down for the reset as well: the delay
// check would bring it up as soon as a session is on time, before the reset is done
// and the recovery asked for after it has completed.
//
// So is one enabled after the reset is done, with the reset's gap still open: its
// recovery is asked for as it is enabled, and it must not report up meanwhile.
func (m *machine) downWhileResetting(t *track) {
	if (!t.down || t.cause == causeProcessingDelay) && m.catalog.enabled(t.id) && (m.underwayFor(t) || m.hasResetGap(t)) {
		m.markDown(t, causeSafetyNetReset)
	}
}

// hasResetGap reports whether a session's lane of the producer has a gap a reset opened.
func (m *machine) hasResetGap(t *track) bool {
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && l.gap != nil && l.gap.afterReset {
			return true
		}
	}
	return false
}

// clearStaleWindows forgets the stale window of every session's lane of the producer.
func (m *machine) clearStaleWindows(t *track) {
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil {
			l.above, l.aboveSince = false, 0
		}
	}
}

// behind reports whether an enabled lane of the session is still behind: above the
// limit, or with a last age over it though a sample taken during a recovery cleared
// its flag, while its producer's clock offset is fresh. A lane whose offset lapsed has
// no age and counts as not behind.
func (m *machine) behind(s *session) bool {
	mono := m.mono()
	return slices.ContainsFunc(s.lanes, func(l *lane) bool {
		return m.catalog.enabled(l.producer) && m.offsetFresh(m.byID[l.producer], mono) &&
			(l.above || (l.hasAge && l.age > m.settings.staleLimit))
	})
}

// producerDisabled is called on the tick that first sees the producer disabled: a session
// that lagged for it has caught up unless an enabled lane of its own is still behind. A
// lane is behind when it is above the limit or its last age says so, though a sample
// taken during a recovery cleared its flag; one whose offset lapsed has no age, and
// counts as not behind: the session then catches up here, and lags again at the next
// trigger if that lane still is.
func (m *machine) producerDisabled(t *track) {
	for _, s := range m.sessions {
		if s.lane(t.id) == nil || !s.lagging {
			continue
		}
		if !m.behind(s) {
			s.lagging = false
			m.log.Infof("Session %s caught up", s.id)
		}
	}
}

// seeEnabling reads the producer's enabled state and its enable epoch in one reading and
// acts on a change since the last one: the machine sees no event when the client disables or
// enables a producer, but the epoch counts every change, so a disable and an enable between
// two readings show as well. It is read first by every fact that moves a lane's checkpoint (a
// message or an alive a session finished, a completion, which also brings the producer up,
// and a start the client sets, which can move the seed), by every request, so that none goes
// out without the gap it has to cover, by every bring-up (markUp), so that the producer is not
// told up with a disabled period not recovered, by an alive of the alive channel, before it
// tells the status of the gaps, so that the producer is told down once for them, by the safety
// net's trigger and its last acceptance, so that the gap of a disabled period holds the net back
// and vetoes the reset as any open gap does, by a session's open, whose
// new lanes it judges against the reading taken as the session registered (missedToggle), and
// by the tick, at least once a second. So the lanes' starts at a change are where they were when
// the client made it, or earlier: whatever moved them since the last reading was taken before
// the change.
//
// A reading that fails after the start says nothing of a change, and may come after one: each
// lane remembers its start then as at a disable, before whatever read it moves the lane, and
// the next reading that does not fail decides. A change since the last good reading keeps the
// earlier start for the gap of the enable; no change forgets the starts remembered for the
// failure, unless the producer was disabled at that reading (forgetUnreadStarts).
//
// A change, or a reading that finds the producer disabled, before the producer's first alive
// is a disable the SDK cannot place on the producer's clock yet (disabledBeforeFirstAlive).
//
// A change to disabled remembers each lane's disabled start (rememberDisabledStarts); a
// change to enabled remembers them as well (a disable and an enable between two readings)
// and gives each lane its gap (enabledAgain). The first reading is where the count starts,
// and so is every reading before the start: the lanes have nothing yet, and the start gives
// them their seed. After the start, every reading that finds the producer disabled gives each
// lane that has no disabled start yet its start as one (rememberMissingDisabledStarts): the
// first reading after the start of a producer disabled before it, and the first after a lane
// opened while it is disabled. That reading comes before whatever can move the lane (a start
// the client sets reads first, and moves the seed, which is the lane's start until a first
// recovery completes): what the session drops meanwhile is missing from where it was, whatever
// start the client sets later.
//
// It returns whether the producer is enabled as that reading found it, false for a reading
// that fails: a caller decides on the same reading that reconciled the epoch, not on another
// that may already see a change this one did not act on.
func (m *machine) seeEnabling(t *track) bool {
	var readAt Stamp
	if m.started {
		// before the reading: no later than a change it finds after this one
		readAt = m.clock.Now()
	}
	enabled, epoch := m.catalog.enableState(t.id)
	if epoch == unknownEpoch {
		if m.started {
			// a disable may have come since the last reading, and what read this moves the lanes
			m.rememberDisabledStarts(t)
			t.epochUnread = true
		}
		return false
	}
	unread := t.epochUnread
	t.epochUnread = false
	changed := t.epochKnown && epoch != t.epochSeen
	t.epochKnown, t.epochSeen, t.enabledSeen = true, epoch, enabled
	if !m.started {
		return enabled
	}
	// a change this reading finds came after the last good one, and after the clock read before it
	before, beforeSet := t.readAt, t.readAtSet
	t.readAt, t.readAtSet = readAt, true
	switch {
	case changed:
		m.disabledBeforeFirstAlive(t, before, beforeSet)
		m.rememberDisabledStarts(t)
		if enabled {
			m.enabledAgain(t)
		}
	case !enabled:
		m.disabledBeforeFirstAlive(t, before, beforeSet)
		// disabled since the last reading, or before the start: a lane with no disabled start
		// yet gets one before anything can move it
		m.rememberMissingDisabledStarts(t)
	case unread:
		m.forgetUnreadStarts(t)
	}
	return enabled
}

// rememberDisabledStarts remembers, for each lane of the producer, where the session had got
// to as the client disabled it: the lane's start, the checkpoint or the earlier point it was
// late from, and, after a disable already remembered, the earlier of the two. A gap the lane
// has open keeps its own earlier start: the gap of the disabled period joins it at the enable.
func (m *machine) rememberDisabledStarts(t *track) {
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil {
			l.disabledSet, l.disabledFrom = true, l.disabledStart()
		}
	}
}

// rememberMissingDisabledStarts gives each lane of the producer that has no disabled start its
// start as one, and leaves the others as they are: the producer is disabled, and the session
// misses what it drops from there.
func (m *machine) rememberMissingDisabledStarts(t *track) {
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && !l.disabledSet {
			l.disabledSet, l.disabledFrom = true, l.start()
		}
	}
}

// forgetUnreadStarts forgets the starts the lanes remembered for readings that failed, the
// next good one showing the producer enabled with no change since the last: it was enabled
// all along. One disabled all along keeps them (seeEnabling): no later than where the lanes
// were at its disable, they are where its enable asks from.
func (m *machine) forgetUnreadStarts(t *track) {
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil {
			l.disabledSet, l.disabledFrom = false, time.Time{}
		}
	}
}

// disabledStart is the lane's start, or the disabled start it remembers when that is earlier.
func (l *lane) disabledStart() time.Time {
	if l.disabledSet {
		return earlierOf(l.start(), l.disabledFrom)
	}
	return l.start()
}

// enabledAgain says the client enabled the producer again after a disable: every session
// dropped what it sent meanwhile, and misses it from its disabled start, which for a session
// opened while the producer was disabled is where it opened, or from its start now when that
// is earlier. Each lane gets a gap from there,
// joined with the one it has open, which keeps the earlier start, and with a new number, so a
// recovery in flight, asked before the disable and as of its request, does not cover it. A
// start the client sets later never moves the gap past it, as for a lost queue. The producer
// is down for it, and its recovery is asked for through the ordinary request
// path, so the limits, the backoff and the window's clamp apply; it is up when that recovery
// completes. Its silence counts from now: its alives were dropped while it was disabled, and
// it is no more silent for that.
func (m *machine) enabledAgain(t *track) {
	t.enabledAt = m.mono()
	lanes := 0
	for _, s := range m.sessions {
		l := s.lane(t.id)
		if l == nil {
			continue
		}
		from := l.disabledStart()
		l.disabledSet, l.disabledFrom = false, time.Time{}
		m.renumbering(t, l.gap)
		l.gap = m.openGap(l.gap, from, false, causeEnabledAgain)
		l.lose(from)
		if l.lateSet && l.genuine {
			// a genuine late start kept through the disable joins the gap, which starts no later
			// than it already (disabledStart): its recovery covers what the lateness may have
			// dropped too, and counts as the producer's recovery of it (request). A lane late
			// again after the enable takes a new late start, as any
			lateFrom := l.lateFrom
			if l.gap.fromLate {
				lateFrom = earlierOf(lateFrom, l.gap.lateFrom)
			}
			l.gap.fromLate, l.gap.lateFrom = true, lateFrom
			l.gap.repeat = l.gap.repeat.earlier(l.repeat)
			// with where the recoveries it reaches back past asked from, whose messages the
			// queue's limit may have dropped (lane.lateAsked), and its repeat: the recovery of
			// the gap asks from no later than the earliest still inside the window
			hadOver := t.active != nil && slices.Contains(l.gap.asked, t.active.after)
			l.gap.asked = l.gap.asked.withAll(l.lateAsked)
			if a := t.active; a != nil {
				// and the one in flight at the enable, asked after the late start was set: it
				// is in neither lateAsked nor the gap's asked once the late start is cleared
				// (loseLane takes it through heldAsked)
				marked := l.gap.lateOver == a
				l.gap.addAsked(starts{a.after})
				if !hadOver || marked {
					l.gap.lateOver = a
				}
			}
			l.lateSet, l.lateFrom, l.genuine, l.lateAsked, l.repeat = false, time.Time{}, false, nil, repeatStart{}
		}
		lanes++
	}
	if lanes == 0 {
		// no session receives it: nothing was dropped that a session misses
		return
	}
	m.log.Infof("Producer %d enabled again: what it sent while it was disabled is asked for", t.id)
	// down for the gaps as any gap puts it down (gapCause): for being enabled again, the cause
	// of the joined gaps, but for a reset of a session's queue, which stands until a recovery
	// has reached the session, or for the producer's own gap (silent or unsubscribed before
	// the disable)
	m.markDown(t, m.gapCause(t))
}

// trigger says the session has been too far behind the producer for the window: a
// recovery for every producer it receives that the catalog has enabled first, the
// reset once the API has accepted them all. With the net's resets spent the session
// is lagging instead.
//
// It starts only when every one of those producers can be asked for now: none has a
// recovery in flight, none is in backoff or waiting for its slow retry, silent or
// waiting for an alive, its clock offset is fresh by the rule of the stale samples, no
// session that receives one has no queue bound, and none has
// a gap open (its own recovery starts at that older gap, not at the checkpoint the
// window check compares, and goes first). A reset drops the backlog of every producer the session receives, and the
// recovery of one that could not be asked for now would start later, from a window
// that has moved on, and repeat nothing of it. So the net waits, with no request,
// gap, lagging or backoff, and tries again at a later stale sample. Not once the
// feed is closing: a reset then drops what the shutdown is about to settle.
//
// It decides on one reading of each producer the session receives, which reconciles its enable
// epoch first (seeEnabling): a disable and an enable since the last reading give the lane the gap
// of the disabled period, which holds the net back as any open gap does, rather than being opened
// by the net's own request after the selection and vetoing the reset at its last acceptance.
func (m *machine) trigger(s *session, t *track, age time.Duration, mono time.Duration) {
	enabledAt := make(map[int]bool, len(s.lanes))
	for _, l := range s.lanes {
		enabledAt[l.producer] = m.seeEnabling(m.byID[l.producer])
	}
	enabled := func(id int) bool { return enabledAt[id] }
	if !enabled(t.id) {
		// a client callback disabled it on this very sample: nothing of it counts
		return
	}
	m.pruneResets(s, mono)
	if len(s.resets) >= safetyNetResets {
		if !s.lagging {
			s.lagging = true
			m.counters.lagging++
			m.log.Warnf("Session %s is %s behind producer %d, with the safety net's %d resets spent: it lags",
				s.id, age, t.id, safetyNetResets)
		}
		return
	}
	if mono < s.nextResetAt || m.closed || s.underway != 0 {
		return
	}
	var asked []*track
	for _, l := range s.lanes {
		if other := m.byID[l.producer]; enabled(other.id) {
			if !m.canRequest(other, mono) || !m.offsetFresh(other, mono) || m.hasGaps(other) {
				return
			}
			asked = append(asked, other)
		}
	}
	if len(asked) == 0 {
		return
	}
	if _, ahead := m.checkpointAhead(s, enabled); ahead {
		// the producer's clock stepped back: a recovery capped at its now would skip
		// what the reset drops between; the net waits for the clock to catch up
		return
	}
	if id, outside := m.producerOutsideWindow(s, enabled); outside {
		if !s.lagging {
			s.lagging = true
			m.counters.lagging++
			m.log.Warnf("Session %s is %s behind producer %d and its backlog of producer %d reaches back past the producer's recovery window of %d minutes:"+
				" the safety net does not reset it, as a recovery could not repeat what the reset would drop; it lags",
				s.id, age, t.id, id, m.byID[id].producer.StatefulRecoveryWindowInMinutes())
		}
		return
	}
	if m.closing {
		// every condition the reset needs holds, and only the closing refuses it: a reset
		// drops what the shutdown is about to settle. The running machine would have made it,
		// and a later fresh sample does not take that back (owesFullSnapshot, netMayReset). What
		// each lane's gap would ask is read now, as the reset reads it: a later delivery may
		// settle the jump that holds a lane's full snapshot, which the reset would already have
		// copied into the gap. The first such decision stands.
		m.noteWouldReset(s)
		return
	}
	for _, other := range asked {
		l := s.lane(other.id)
		// from where the lane may have lost messages while it was late, when it was
		l.gap = m.openGap(l.gap, l.start(), true, causeSafetyNetReset)
		l.gap.repeat = l.gap.repeat.earlier(l.repeat)
		// what the reset drops carries the recoveries the queue may hold: the one before it
		// asks for them as the one after does (loseLane)
		l.gap.asked = l.gap.asked.withAll(m.resetAsked(other, s, l))
	}
	m.resetSeq++
	p := &pendingReset{
		asked:      make(map[int]*active, len(asked)),
		producerID: t.id,
		age:        age,
		number:     m.resetSeq,
	}
	s.pending = p
	m.log.Warnf("Session %s is %s behind producer %d: the safety net asks for recoveries before it resets", s.id, age, t.id)
	for _, other := range asked {
		m.maybeRequest(other, mono)
		if s.pending != p {
			// a request of the net's was answered, or lost, at once
			return
		}
		if other.active == nil {
			// disabled since the selection: no request, and none will answer for it
			m.resetNotMadeForDisabledProducer(s, other.id, mono)
			return
		}
		p.asked[other.id] = other.active
	}
}

// noteWouldReset records that the net would reset the session, and what each lane's gap would
// ask: the first reading stands.
func (m *machine) noteWouldReset(s *session) {
	if s.wouldReset {
		return
	}
	s.wouldReset = true
	for _, l := range s.lanes {
		l.resetAsksZero = m.netGapAsksZero(s, m.byID[l.producer], l)
		// where the reset would open the lane's gap: its start is the earliest of where a loss
		// of the queue starts (it can reach back past the checkpoint through a completion's jump
		// the lane has not settled) and the start the gap the net opens asks from, which the
		// timed starts and the repeat the lane holds move earlier (gap.start)
		held := gap{from: l.start(), asked: m.resetAsked(m.byID[l.producer], s, l), repeat: l.repeat}
		l.resetFrom = earlierOf(m.lossStart(s, l), held.start())
		l.resetNoted = true
	}
}

// cancelResetsWaitingForDisabledProducers gives up the resets that wait for a
// recovery of a producer that has since been disabled: it would wait for ever.
func (m *machine) cancelResetsWaitingForDisabledProducers(mono time.Duration) {
	for _, s := range m.sessions {
		m.cancelResetWaitingForDisabledProducer(s, mono)
	}
}

// cancelResetWaitingForDisabledProducer gives up the session's pending reset when a
// producer it asked a recovery of has been disabled, accepted or not: what the queue
// holds of it from while it was enabled is covered by no check once it is skipped;
// whether it did.
func (m *machine) cancelResetWaitingForDisabledProducer(s *session, mono time.Duration) bool {
	if s.pending == nil {
		return false
	}
	if id, ok := m.disabledAmongAsked(s.pending); ok {
		m.resetNotMadeForDisabledProducer(s, id, mono)
		return true
	}
	return false
}

// windowMargin is how far inside the producer's recovery window a checkpoint must
// lie for a reset: resetWindowMargin, at most half the window.
func windowMargin(t *track) time.Duration {
	window := time.Duration(t.producer.StatefulRecoveryWindowInMinutes()) * time.Minute
	return min(resetWindowMargin, window/2)
}

// resetReserve is how far after the producer's window start now what a reset drops must
// start for the net to make it: windowMargin, for the window moving on before the
// recovery after the reset, and edgeMargin, since that recovery's start, once the window has
// passed it, is clamped to the window's start plus that margin (after), past what lies
// between: the net keeps that margin clear past its own. For a window of four
// minutes or less that is three quarters of the window (half plus a quarter), so a
// backlog of such a producer is reset only when it began within the last quarter of the
// window before the producer's now: 15 seconds for a window of a minute, 30 for two, 45
// for three, a minute for four.
func resetReserve(t *track) time.Duration {
	return windowMargin(t) + edgeMargin(t)
}

// producerOutsideWindow finds, among the producers the session receives that the
// catalog has enabled, one whose checkpoint for the session lies before where a
// recovery of it would start now, clamped to its stateful recovery window, plus the
// reserve (resetReserve): the window moves on before the recovery asked into the new
// queue, and a checkpoint at its edge would be outside it by then, and that recovery's
// start, outside the window, goes edgeMargin after the window's start, past what lies
// between. A reset
// replaces the whole queue, so it drops the backlog of every producer of the
// session, and a recovery starts from the checkpoint, clamped just the same: what
// lies before the window is out of reach. A lane with no checkpoint is asked for from
// the start, which is not clamped.
func (m *machine) producerOutsideWindow(s *session, enabled func(int) bool) (int, bool) {
	for _, l := range s.lanes {
		from := m.dropStart(s, l)
		if !enabled(l.producer) || from.IsZero() {
			continue
		}
		t := m.byID[l.producer]
		if m.holdsFullSnapshot(t, s, l) || m.asksFullSnapshot(t) {
			// the recovery asked would be a full snapshot whatever the checkpoint: the lane's
			// held starts, or a full snapshot the producer's gap, the rewind's or a lane's
			// already requires (a zero a timeout or give-up left, the owning session closed)
			continue
		}
		if start, ok := m.windowStart(t); ok && from.Before(start.Add(resetReserve(t))) {
			return l.producer, true
		}
	}
	return 0, false
}

// checkpointAhead finds, among the producers the session receives that the catalog
// has enabled, one whose checkpoint for the session lies after the producer's now,
// as a recovery is capped at it (see capped): after a step back of the producer's
// clock the queue may hold messages stamped between, which a recovery asked for from
// the producer's now would not repeat.
func (m *machine) checkpointAhead(s *session, enabled func(int) bool) (int, bool) {
	for _, l := range s.lanes {
		// a lane with no checkpoint (the zero time) is never after a producer's now
		if !enabled(l.producer) {
			continue
		}
		if l.checkpoint.After(m.byID[l.producer].producerNow(m.clock.Now())) {
			return l.producer, true
		}
	}
	return 0, false
}

// resetNotMadeForCheckpointAhead cancels a reset whose recoveries were accepted, but
// whose session's checkpoint of the producer lies after the producer's now.
func (m *machine) resetNotMadeForCheckpointAhead(s *session, producerID int, mono time.Duration) {
	m.resetNotMade(s, mono, "The safety net did not reset session %s: its checkpoint of producer %d lies after the producer's clock, where a recovery could not repeat what the reset would drop",
		s.id, producerID)
}

// resetNotMadeForOffsetThatLapsed cancels a reset whose recoveries were accepted, but
// whose producer's clock offset is no longer fresh by the rule the stale samples use.
func (m *machine) resetNotMadeForOffsetThatLapsed(s *session, producerID int, mono time.Duration) {
	m.resetNotMade(s, mono, "The safety net did not reset session %s: the clock offset of producer %d has lapsed since the net asked",
		s.id, producerID)
}

// resetNotMadeForOpenGap cancels a reset whose recoveries were accepted, but a producer
// of whose has a gap open that the net did not open. The net waits before it tries
// again, as for every cancellation at the last acceptance.
func (m *machine) resetNotMadeForOpenGap(s *session, producerID int, mono time.Duration) {
	m.resetNotMade(s, mono, "The safety net did not reset session %s: producer %d has a gap open that its recovery of the net's does not cover",
		s.id, producerID)
}

// resetNotMadeForProducerThatCannotBeAsked cancels a reset whose recoveries were
// accepted, but whose producer could not be asked for again once the queue is gone.
func (m *machine) resetNotMadeForProducerThatCannotBeAsked(s *session, producerID int, mono time.Duration) {
	m.resetNotMade(s, mono, "The safety net did not reset session %s: producer %d could not be asked for again after the reset",
		s.id, producerID)
}

// resetNotMadeOutsideWindow cancels a reset whose recoveries were accepted, but
// whose session's backlog of the producer has meanwhile reached past the window.
func (m *machine) resetNotMadeOutsideWindow(s *session, producerID int, mono time.Duration) {
	m.resetNotMade(s, mono, "The safety net did not reset session %s: its backlog of producer %d reaches back past the producer's recovery window of %d minutes,"+
		" where a recovery could not repeat what the reset would drop",
		s.id, producerID, m.byID[producerID].producer.StatefulRecoveryWindowInMinutes())
}

// awaitsOtherChannel reports whether a session other than s that receives the
// producer has no bound queue: the producer cannot be asked for until it has.
func (m *machine) awaitsOtherChannel(s *session, t *track) bool {
	for _, other := range m.sessions {
		if other != s && (other.underway != 0 || other.lost) && other.lane(t.id) != nil {
			return true
		}
	}
	return false
}

// awaitsOtherSessionsChannel finds, among the enabled producers the session
// receives, one that awaitsOtherChannel: a reset drops the session's backlog of it,
// and its recovery cannot be asked for until the other queue is back, by when the
// recovery window may have moved past the checkpoint.
func (m *machine) awaitsOtherSessionsChannel(s *session, enabled func(int) bool) (int, bool) {
	for _, l := range s.lanes {
		if enabled(l.producer) && m.awaitsOtherChannel(s, m.byID[l.producer]) {
			return l.producer, true
		}
	}
	return 0, false
}

// resetNotMadeForOtherChannel cancels a reset whose recoveries were accepted, but
// whose producer's recovery now waits for another session's queue.
func (m *machine) resetNotMadeForOtherChannel(s *session, producerID int, mono time.Duration) {
	m.resetNotMade(s, mono, "The safety net did not reset session %s: another session that receives producer %d has no queue to send to, so a recovery of it could not repeat what the reset would drop",
		s.id, producerID)
}

// resetNotMadeForChangedProducer cancels a reset whose last acceptance finds a producer
// of the session enabled that has not the recovery the net asked for: one enabled
// since, which no recovery of the net's covers.
func (m *machine) resetNotMadeForChangedProducer(s *session, producerID int, mono time.Duration) {
	m.resetNotMade(s, mono, "The safety net did not reset session %s: producer %d has no accepted recovery of the net's, since it was enabled after the net asked",
		s.id, producerID)
}

func (m *machine) resetNotMadeForDisabledProducer(s *session, producerID int, mono time.Duration) {
	m.cancelReset(s, mono)
	m.counters.resetRequestsFailed++
	m.log.Warnf("The safety net did not reset session %s: producer %d was disabled after the net asked for its recovery",
		s.id, producerID)
}

// resetNotMade cancels the session's pending reset for a reason the net counts: its failure
// counter, one warning. A producer the net asked for that has been disabled is what it is
// reported for, whichever path noticed: the reason then is that producer, not the path's own.
func (m *machine) resetNotMade(s *session, mono time.Duration, format string, args ...any) {
	if id, ok := m.disabledAmongAsked(s.pending); ok {
		m.resetNotMadeForDisabledProducer(s, id, mono)
		return
	}
	m.cancelReset(s, mono)
	m.counters.resetRequestsFailed++
	m.log.Warnf(format, args...)
}

// cancelResetQuietly cancels the session's pending reset with the net's backoff, for a
// reason that is no failure of the net's (the session has what the recovery sent, a
// recovery given up): counted and warned for only when a producer the net asked for has
// been disabled.
func (m *machine) cancelResetQuietly(s *session, mono time.Duration) {
	if id, ok := m.disabledAmongAsked(s.pending); ok {
		m.resetNotMadeForDisabledProducer(s, id, mono)
		return
	}
	m.cancelReset(s, mono)
}

// disabledAmongAsked finds, among the producers the pending reset asked a recovery of,
// accepted or not, one the catalog has disabled since; the lowest id, so the report does
// not depend on the map's order.
func (m *machine) disabledAmongAsked(p *pendingReset) (int, bool) {
	if p == nil {
		return 0, false
	}
	found := false
	var first int
	for id := range p.asked {
		if !m.catalog.enabled(id) && (!found || id < first) {
			first, found = id, true
		}
	}
	return first, found
}

// reset says the API has accepted every recovery the reset waited for: the session's
// channel is replaced, and its producers are down for it. The reset stays under way
// until the transport reports it done, and meanwhile the session's
// snapshot_completes are ignored: they come from the queue being replaced. Its
// producers' recoveries are in flight all the while, so nothing more is asked for
// them.
func (m *machine) reset(s *session, p *pendingReset) {
	s.pending = nil
	s.underway = p.number
	s.underwayProducer = p.producerID
	s.underwayAge = p.age
	for _, l := range s.lanes {
		// what the reset drops starts here, before any sample of the new channel
		// moves the checkpoint; the gap, with its earlier start kept, is a new one,
		// so a recovery asked before the reset (one of a producer the net did not ask
		// for, say) does not cover it and cannot bring the producer up while the
		// queue is replaced
		m.loseLane(s, l, causeSafetyNetReset, s.gen)
		l.gap.afterReset = true
	}
	m.log.Warnf("The safety net resets session %s, %s behind producer %d", s.id, p.age, p.producerID)
	// down before the transport is told: it may replace the queue at once, and the
	// session must not deliver from the new one with a producer still up
	for _, l := range s.lanes {
		m.markDown(m.byID[l.producer], causeSafetyNetReset)
	}
	m.out.reset(s.id, p.number)
}

// cancelReset says a reset will not be made: the gaps it opened close, and the net
// waits before it tries again, as long as after the resets already made.
func (m *machine) cancelReset(s *session, mono time.Duration) {
	m.dropPending(s)
	m.pruneResets(s, mono)
	s.nextResetAt = mono + backoff(firstResetBackoff, len(s.resets)+1)
}

// dropPending cancels the session's pending reset without the net's backoff: the
// gaps it opened close. For a loss of a queue or the connection, which is no failure
// of the net's.
func (m *machine) dropPending(s *session) {
	s.pending = nil
	for _, l := range s.lanes {
		g := l.gap
		if g == nil || !g.pendingReset {
			continue
		}
		l.gap = nil
		t := m.byID[l.producer]
		if !g.fromLate || t == nil {
			continue
		}
		// a genuine late start the lane folded into the net's gap (lateAgain) is evidence of
		// its own, which a reset not made does not take back. While the net's preflight that
		// covers it is in flight (a marker of it cancelled the reset, say), it stays that
		// recovery's gap, which its completion closes; else it goes back into the lane's late
		// start, the earliest kept, asked for as any once the lane is on time (the lane may be
		// late again meanwhile, and a gap would go out into its backlog)
		if a := t.active; a != nil && g.seq <= a.covers {
			g.pendingReset, g.onlyLate = false, true
			l.gap = g
			continue
		}
		l.lateAsked = l.lateAsked.withAll(g.asked)
		l.repeat = l.repeat.earlier(g.repeat)
		m.lateFound(t, s, l, g.lateFrom, l.lateAt, true)
	}
}

// underwayFor reports whether a session that receives the producer has a reset with
// the transport.
func (m *machine) underwayFor(t *track) bool {
	for _, s := range m.sessions {
		if s.underway != 0 && s.lane(t.id) != nil {
			return true
		}
	}
	return false
}

// ---- producer status

// upIfNothingMissing brings a producer back that is down only for gaps that went
// away with a closed session, or for a lost connection that no session it has now
// missed anything of. Not once the feed is closing: a request refused or a
// connection back then recovered nothing.
//
// The tick calls it for every enabled producer too: what would have brought a
// producer up, its recovery completing or its channel back, may have come while
// the client had it disabled, and the status of a disabled producer is left alone.
// Enabling is no event of the machine's, so the tick, which walks the enabled
// producers, is where it is seen.
//
// Not before an alive received since the producer was last disabled says it is
// subscribed: nothing missing says nothing of whether it sends, and the alives of a
// disabled producer are dropped before they reach the machine. An alive counts only
// in the enable epoch it was received in, so no disabling, whoever saw it or not,
// lets one from before it count. A recovery that completes is what brings it up
// otherwise, whatever the alive that asked for it said.
func (m *machine) upIfNothingMissing(t *track) {
	if m.closing {
		// the state moves as the running machine's does (the backoff is cleared, the producer
		// is up); what the outside would hear of it is not sent
		out := m.out
		m.out = quietOutbox{out}
		defer func() { m.out = out }()
	}
	if t.down &&
		m.connected &&
		t.everRecovered &&
		t.active == nil &&
		t.cause != causeProcessingDelay &&
		!m.hasDownGaps(t) &&
		m.subscribedNow(t) {
		// nothing is missing: what failed before does not count against what comes next
		t.rearm()
		m.bringUp(t, causeRecoveryCompleted)
	}
}

// subscribedNow reports whether the last alive read of the producer says it is
// subscribed and was received in the producer's enable epoch as it is now.
func (m *machine) subscribedNow(t *track) bool {
	return t.subscribed && t.subscribedEpoch != unknownEpoch && t.subscribedEpoch == m.catalog.enableEpoch(t.id)
}

// unknownEpoch is an enable epoch that could not be read: it is no producer's.
const unknownEpoch = ^uint64(0)

// bringUp says nothing is missing any more: the producer is up, unless a session
// processes it late, or keeps where it was late from (a late delivery since the last
// tick, a clock offset that lapsed), which holds it down for that until the session is
// on time again and what its queue may have lost is recovered. Every way up but the delay
// check's own, which reads the same, goes through here. Taking it down for the delay, it
// tells whether a session is late now, not the flag of the last tick.
func (m *machine) bringUp(t *track, cause statusCause) {
	if t.delayed || m.anyLateStart(t) {
		m.markDownWithDelayed(t, causeProcessingDelay, m.anyLate(t, m.mono()))
	} else {
		m.markUp(t, cause)
	}
}

// markDown puts the producer down for cause, telling the delayed flag of the last tick;
// markDownWithDelayed tells the flag it is given. It is reported at the cause's level when
// the producer was up or down for another cause, and as a public change only when
// it was up or down for another public reason.
func (m *machine) markDown(t *track, cause statusCause) {
	m.markDownWithDelayed(t, cause, t.delayed)
}

func (m *machine) markDownWithDelayed(t *track, cause statusCause, delayed bool) {
	if !m.catalog.enabled(t.id) || (t.down && t.cause == cause) {
		return
	}
	if a := t.active; a != nil {
		a.causes = append(a.causes, cause)
	}
	public := !t.down || t.cause.reason() != cause.reason()
	t.down = true
	t.cause = cause
	m.log.Infof("Producer %d down: %s", t.id, cause)
	m.tell(t, cause, public, delayed)
}

// markUp puts the producer up for cause; the first time since the feed opened,
// whatever brought it up, it is up for its first recovery, which the client
// hears of once per producer.
//
// It decides on one reading of the producer's enabled state, acted on first (seeEnabling): a
// disable and an enable since the last reading leave the lanes the gaps of the disabled
// period, and a producer with a gap that keeps it down is not told up.
func (m *machine) markUp(t *track, given statusCause) {
	if !m.seeEnabling(t) || !t.down || m.hasDownGaps(t) {
		return
	}
	cause := given
	if !t.reportedUp {
		cause = causeFirstRecoveryCompleted
	}
	t.reportedUp = true
	t.down = false
	t.cause = cause
	m.log.Infof("Producer %d up: %s", t.id, cause)
	m.tell(t, cause, true, t.delayed)
}

// tell reports a status change: the cause-level change always, flagged public
// when the down flag or the public reason changed. toldDelayed is the flag the client
// last heard: it is set when the status is public, and on the producer's first status,
// public or not; a later status that is not public leaves it.
func (m *machine) tell(t *track, cause statusCause, public, delayed bool) {
	if public || !t.told {
		t.toldDelayed = delayed
	}
	t.told = true
	m.out.status(statusChange{
		producerID: t.id,
		down:       t.down,
		delayed:    delayed,
		cause:      cause,
		at:         m.clock.Now().wall,
		public:     public,
	})
}

// ---- small things

// awaitsChannel reports whether a session that receives the producer has no
// bound queue to send to yet: its reset is with the transport, or its lost
// channel has not been opened again.
func (m *machine) awaitsChannel(t *track) bool {
	for _, s := range m.sessions {
		if (s.underway != 0 || s.lost) && s.lane(t.id) != nil {
			return true
		}
	}
	return false
}

// awaitsChannelForEvent is awaitsChannel for the sessions that receive the event: a session
// that cannot receive it, whatever its channel, holds nothing of its recovery back.
func (m *machine) awaitsChannelForEvent(t *track, event types.URN) bool {
	for _, s := range m.eventReceivers(t, event) {
		if s.underway != 0 || s.lost {
			return true
		}
	}
	return false
}

func (m *machine) aliveRecent(t *track, mono time.Duration) bool {
	return t.hasAlive && !t.inactive && mono-t.lastAliveAt <= m.settings.maxInactivity
}

// offsetFresh reports whether the offset is recent enough to correct ages with:
// an alive within two intervals.
func (m *machine) offsetFresh(t *track, mono time.Duration) bool {
	return t.hasAlive && mono-t.lastAliveAt <= 2*t.aliveInterval
}

// receivers is how many sessions receive the producer.
func (m *machine) receivers(t *track) int {
	n := 0
	for _, s := range m.sessions {
		if s.lane(t.id) != nil {
			n++
		}
	}
	return n
}

// awaited are the sessions a recovery of the producer waits for: every session
// that receives it. Every session with a lane takes snapshot_complete.
func (m *machine) awaited(t *track) map[uuid.UUID]bool {
	awaited := make(map[uuid.UUID]bool)
	for _, s := range m.sessions {
		if s.lane(t.id) != nil {
			awaited[s.id] = true
		}
	}
	return awaited
}

// eventKey identifies an event by its prefix, type and number: the key of a queue binding, or
// the key the SDK matches a specified-events subscription against for an event recovery. The
// two are not interchangeable: a session's queue is bound to the URN as subscribed, while the
// SDK matches receivers on the canonical "od:" key of the event (prefix "od", a competitor read
// as a tournament). Prefix and type are compared as text; the number is compared as an int
// (types.URN.ID), so od:match:01 and od:match:1 are the same key.
type eventKey struct {
	prefix string
	typ    string
	id     int
}

// keyOfEvent is the key the SDK matches receivers of an event recovery on: prefix "od",
// "competitor" read as "tournament", the same number (u.ID, an int). The REST request sends
// the event URN as given, so use a tournament URN for a tournament recovery; the mapping is
// only for matching a specified-events subscription.
func keyOfEvent(u types.URN) eventKey {
	typ := u.Type
	if typ == competitorEventType {
		typ = string(types.TournamentEventType)
	}
	return eventKey{prefix: canonicalEventPrefix, typ: typ, id: u.ID}
}

const (
	competitorEventType = "competitor"
	// canonicalEventPrefix is the prefix the SDK matches a receiver's event binding on.
	canonicalEventPrefix = "od"
)

// literalEventKey is the eventKey of an event URN as written: prefix and type as subscribed,
// and the number as the int u.ID (leading zeros in a parsed URN are already gone), what a
// session's queue is bound to, since the transport binds each subscribed URN literally.
func literalEventKey(u types.URN) eventKey {
	return eventKey{prefix: u.Prefix, typ: u.Type, id: u.ID}
}

// eventKeysOf is the set of literalEventKeys of the events a session is bound to: the keys its
// queue is actually bound to.
func eventKeysOf(events map[types.URN]struct{}) map[eventKey]struct{} {
	if events == nil {
		return nil
	}
	keys := make(map[eventKey]struct{}, len(events))
	for u := range events {
		keys[literalEventKey(u)] = struct{}{}
	}
	return keys
}

// receivesEvent reports whether the session can receive the messages of the event: a
// session bound to specific events (the specified-events interest) only those of its events;
// a session of any other interest receives its producers whole, whatever events it carries.
// That holds for a session bound to one priority only (hi.* or lo.* keys) too. Such a session
// counts as a receiver of every event of its producers, which is not exact: an odds event
// recovery replays the open markets as odds_change, high priority, and a stateful one
// settlements and cancels, low priority, so a session bound to the other priority receives
// none of its messages. It still takes the snapshot_complete, which has no priority, so a
// low-priority-only session alone can complete an odds event recovery with nothing delivered,
// and a lost queue of the one that gets no message fails a recovery the other received whole.
// Counting a priority-only session as a receiver for the matching kind only is not done here.
// The specified-events interest differs because its set of events is known up front. The
// requested event is matched on its canonical replay key (keyOfEvent: prefix "od", a
// competitor as a tournament, same number) against the session's events taken literally as
// its queue is bound (literalEventKey): prefix and type are compared as text while the number
// is compared as an int (types.URN.ID), so od:match:01 and od:match:1 are the same key. The
// replay is published only under that canonical key, so a session bound to another prefix or
// type would take its snapshot_complete but never the replay.
func (s *session) receivesEvent(event types.URN) bool {
	if s.interest != types.SpecifiedMatchesOnlyMessageInterest {
		return true
	}
	_, ok := s.eventKeys[keyOfEvent(event)]
	return ok
}

// eventReceivers are the sessions that can receive the messages of the event of the producer:
// those with a lane of the producer that receive the event. Every one takes snapshot_complete
// (an alive-only session has no lane), so they are also the sessions an event recovery waits
// for.
func (m *machine) eventReceivers(t *track, event types.URN) []*session {
	var out []*session
	for _, s := range m.sessions {
		if s.lane(t.id) != nil && s.receivesEvent(event) {
			out = append(out, s)
		}
	}
	return out
}

// awaitedEvent are the sessions an event recovery waits for: the receivers of the event.
func (m *machine) awaitedEvent(t *track, event types.URN) map[uuid.UUID]bool {
	awaited := make(map[uuid.UUID]bool)
	for _, s := range m.eventReceivers(t, event) {
		awaited[s.id] = true
	}
	return awaited
}

// known is the track of a producer; one the machine has not seen before is
// added from the catalog, its lanes starting now (learn), and one the catalog does
// not have is counted and ignored.
func (m *machine) known(producerID int) *track {
	if t := m.byID[producerID]; t != nil {
		return t
	}
	return m.learn(producerID, m.clock.Now())
}

// learn adds the track of a producer the machine has not seen before from the catalog, its
// lanes starting at the reading at (addTrack), taken before the machine reads anything for
// it; one the catalog does not have is counted and ignored.
func (m *machine) learn(producerID int, at Stamp) *track {
	if producer, ok := m.catalog.producer(producerID); ok {
		return m.addTrack(producer, at)
	}
	m.counters.unknownProducers++
	// the first, then one in a thousand: a feed of such a producer would flood the log
	if n := m.counters.unknownProducers; n == 1 || n%1000 == 0 {
		m.log.Warnf("A fact about producer %d, which the producer list does not have, is ignored, %d so far", producerID, n)
	}
	return nil
}

// addTrack starts tracking a producer, and gives every session that receives it
// a lane.
//
// After the start, the lanes go by one reading of the producer's enabled state and epoch,
// taken after the reading of the clock they start at, at: the first reading, where the count
// starts, which acts on no lane yet. Each lane is then judged against the reading its
// session took as it registered (learnedLate). A session already open has its queue bound:
// the lane starts at at, the reading taken before the producer's state and before anything
// the machine is handling of the producer, so nothing the session drops after that reading
// is before the lane. With no alive of the producer yet, the lane is placed at the SDK's
// clock at at (pointNow), which the producer's first alive takes back to its own
// (placedUnclocked).
func (m *machine) addTrack(producer types.Producer, at Stamp) *track {
	t := &track{
		id:            producer.ID(),
		producer:      producer,
		down:          true,
		cause:         causeStarting,
		aliveInterval: expectedAliveInterval,
		createdAt:     m.mono(),
	}
	m.tracks = append(m.tracks, t)
	m.byID[t.id] = t
	enabled := false
	if m.started {
		m.setColdStart(t)
		enabled = m.seeEnabling(t)
	}
	for _, s := range m.sessions {
		if hasLane(s.interest) && s.interest.IsProducerInScope(producer) {
			l := m.addLane(s, t, at)
			if m.started {
				m.placedUnclocked(t, l, at, l.start())
			}
			m.learnedLate(t, s, l, enabled)
		}
	}
	return t
}

// learnedLate judges a lane the session gets when the machine learns its producer, after the
// session registered. The session took nothing of the producer the machine has heard of, but
// it may have dropped what the producer sent while the client had it disabled: a dropped
// delivery reaches the machine as no fact, and the machine had no track to give a gap to.
// The lane starts no later than where the session registered (its openedAt, as a point may
// be placed at it), unless the reading the session took as it registered and the machine's
// reading now (enabled, the one addTrack took) show the producer enabled all along: both read
// enabled, with the same epoch. Then the session dropped nothing, and the lane keeps the seed
// it got, as any lane of a producer that has not recovered: a session registered long before
// is not asked from its registration for every producer the machine learns late.
//
// A producer the registration has no reading of, or whose reading failed then or now, may have
// been disabled since: the lane starts from where the session registered. A producer that
// reads disabled, or whose reading failed, gives the lane its start as its disabled start, as
// rememberMissingDisabledStarts and rememberDisabledStarts would, and the enable asks from it.
// The start is a loss (lose): a start the client sets before the first recovery does not
// move it. Before the producer's first alive the machine places the registration at the SDK's
// clock, and keeps the reading: the producer's clock, once known, takes the lane back to its
// now at the registration should it run behind the SDK's (placedUnclocked); until then the
// published resume point is a full snapshot, as for a disable the machine read before that
// alive (disabledBeforeFirstAlive).
//
// Before the start, nothing: the start gives every lane its seed, and the first reading after
// it the disabled start of a producer disabled, as for the lanes of every producer.
func (m *machine) learnedLate(t *track, s *session, l *lane, enabled bool) {
	if !m.started {
		return
	}
	registered, read := s.registered[t.id]
	throughout := read && registered.enabled && registered.epoch != unknownEpoch &&
		enabled && t.epochKnown && !t.epochUnread && t.epochSeen == registered.epoch
	if !throughout && l.gap != nil {
		// the lane has the gap of a producer that has not recovered (addLane), from its seed
		from := earlierOf(l.start(), t.pointNow(s.openedAt))
		m.placedUnclocked(t, l, s.openedAt, from)
		// the session may have dropped what the producer sent while disabled: a full snapshot
		// is published until its first alive, as for a disable the machine read
		m.disabledBeforeFirstAlive(t, Stamp{}, false)
		l.checkpoint = earlierOf(l.checkpoint, from)
		l.gap.from = earlierOf(l.gap.from, from)
		l.lose(from)
		m.log.Infof("Producer %d learned after session %s registered: what the session may have dropped since is asked for", t.id, s.id)
	}
	if !enabled {
		l.disabledSet, l.disabledFrom = true, l.start()
	}
}

// laneOf is the session, the track and the session's lane of a producer, nil for
// any that does not exist.
func (m *machine) laneOf(id uuid.UUID, producerID int) (*session, *track, *lane) {
	t := m.known(producerID)
	s := m.session(id)
	if t == nil || s == nil {
		return nil, nil, nil
	}
	return s, t, s.lane(t.id)
}

func (m *machine) session(id uuid.UUID) *session {
	for _, s := range m.sessions {
		if s.id == id {
			return s
		}
	}
	return nil
}

func (m *machine) removeSession(id uuid.UUID) *session {
	for i, s := range m.sessions {
		if s.id == id {
			m.sessions = append(m.sessions[:i], m.sessions[i+1:]...)
			return s
		}
	}
	return nil
}

// mono is the reading of the monotonic clock: for every duration between two
// local events, never published.
func (m *machine) mono() time.Duration { return m.clock.Now().mono }

// validStamp reports whether a timestamp is a time at all: a message or alive
// stamped with none, or with a time before the epoch, moves nothing.
func validStamp(at time.Time) bool { return at.UnixMilli() > 0 }

// farBehind is how far behind the SDK's clock an alive may be stamped and still show
// the producer's clock: a day. Beyond, the stamp is a bad value, as one at the epoch is.
const farBehind = 24 * time.Hour

// clockSample reports whether an alive generated at generatedAt and received at
// received shows the producer's clock by the SDK's clock alone: its stamp is a time
// (validStamp), and no more than farBehind behind the SDK's clock at its receipt. One
// that is more than that behind is judged against the producer's clock as its alives
// showed it, and a run of them that moves on with the time (farClocks.clock); one that
// is no clock enters no offset, so the points ignore it, and it moves nothing else.
func clockSample(generatedAt time.Time, received Stamp) bool {
	return validStamp(generatedAt) && received.wall.Sub(generatedAt) <= farBehind
}

// futureSkew is how far ahead of the SDK's wall clock a timestamp may be and
// still count as the producer's clock being a little fast.
const futureSkew = time.Minute

// aliveMark is the mark of an alive generated at generatedAt and received at
// received: what the safe point and a checkpoint are taken from. It is
// generatedAt, unless that is further ahead of the SDK's clock than futureSkew
// (a bad value, or a producer far off): then it is the SDK's reading, so one
// such alive cannot move a point past what the producer has sent.
func aliveMark(generatedAt time.Time, received Stamp) time.Time {
	if generatedAt.After(received.wall.Add(futureSkew)) {
		return received.wall
	}
	return generatedAt
}

// markOf is the mark of a message of the producer generated at generatedAt and
// taken by a session at the reading at: generatedAt, but no later than the
// producer's now at that reading as a point may be placed at it (pointNow). The
// checkpoint is a running maximum, so a timestamp ahead of the producer's clock
// would hold it ahead of everything the producer sends for good, and a loss would
// start its gap there. A producer the machine does not know has aliveMark's bound.
func (m *machine) markOf(producerID int, generatedAt time.Time, at Stamp) time.Time {
	t := m.byID[producerID]
	if t == nil {
		return aliveMark(generatedAt, at)
	}
	return earlierOf(generatedAt, t.pointNow(at))
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func earlierOf(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// ---- the state

// track is one producer, as the machine tracks it.
type track struct {
	// disabledSeen says a tick has seen the producer disabled and not enabled since.
	disabledSeen bool
	id           int
	producer     types.Producer
	// createdAt is when the machine learned of the producer, on the monotonic
	// clock: its inactivity counts from then, or from the start if that is later.
	createdAt time.Duration

	down          bool
	cause         statusCause
	delayed       bool
	everRecovered bool
	// fullAsked says a full snapshot has been asked for since the feed started: what the
	// close's fallback (unhandledAtClose) cannot reason about is then zero.
	fullAsked bool
	// reportedUp says it has been reported up since the feed opened.
	reportedUp bool

	// hasAlive says an alive has arrived; lastAliveAt is when, on the monotonic clock.
	hasAlive    bool
	lastAliveAt time.Duration
	// lastAliveMark is the last alive's mark: the fallback start of a gap for a
	// producer that has no safe point (producerGapStart).
	lastAliveMark time.Time
	// safePoint is the last subscribed alive's mark: the producer has sent
	// everything before it.
	safePoint time.Time
	// subscribed says the last alive read said the producer is subscribed;
	// subscribedEpoch is the producer's enable epoch when that alive was received.
	subscribed      bool
	subscribedEpoch uint64
	// epochSeen is the producer's enable epoch as the machine last read it (seeEnabling),
	// when epochKnown, and enabledSeen the state that reading found; epochUnread says a
	// reading has failed since. enabledAt is when, on the monotonic clock, it last read the
	// producer enabled again after a disable: its silence counts from then at the earliest,
	// since a disabled producer's alives are dropped.
	epochSeen   uint64
	epochKnown  bool
	enabledSeen bool
	epochUnread bool
	enabledAt   time.Duration
	// offset is the producer's clock against the SDK's, measured on the last alive.
	offset clockOffset
	// recentOffsets are the offsets measured on the alives of the last offsetWindow,
	// the last one always among them, oldest first: what pointNow reads. Those received
	// while the client had the producer disabled are among them (keepOffset).
	recentOffsets []measuredOffset
	// firstClock is when the SDK received the first alive of the producer it read, and
	// firstPoint the producer's now then, as a point may be placed at it, as the offsets
	// known last placed it: until the first recovery is asked for, an alive that places it
	// earlier takes the lanes back to it. With no subscribed alive it also is where the
	// producer's gap starts when it is earlier than the alive that opens it (producerGapStart).
	firstClock Stamp
	firstPoint time.Time
	// aliveInterval is how often the producer sends an alive, a moving average.
	aliveInterval time.Duration
	// inactive says the producer went too long without an alive, and no alive has
	// come since.
	inactive bool
	// awaitsAlive says an unsubscribed alive gave the last recovery up, and no
	// alive has come since.
	awaitsAlive bool

	// gap is what every session misses because the producer stopped sending; nil
	// for nothing.
	gap *gap
	// rewind is the client's rewind of the recovery timestamp: a gap that
	// triggers no request.
	rewind *gap
	// told says a status of the producer has been told; toldDelayed is the delayed
	// flag the client last heard: the last public status's, or the first status's when
	// that was not public.
	told        bool
	toldDelayed bool
	// clampWarnedFrom is the start of the gap whose recovery was last clamped to
	// the stateful window and warned of.
	clampWarnedFrom time.Time
	// seeded is the start the client set after the feed opened, which replaced the
	// seed of a producer that had not recovered; nil for none.
	seeded *time.Time
	// readAt is a reading of the SDK's clock, when readAtSet, no later than any change of the
	// producer's enabled state the machine has not read yet: taken at the start and before
	// each good reading since (seeEnabling).
	readAt    Stamp
	readAtSet bool
	// disabledUnclocked says the producer was disabled after the start and before its first
	// alive, or before the start and still at it (disabledBeforeFirstAlive): until that alive
	// the published resume point is a full snapshot. disabledAt is a reading of the SDK's
	// clock no later than that disable, when disabledAtSet, which the producer's alives place
	// on its clock (clockDisable).
	disabledUnclocked bool
	disabledAt        Stamp
	disabledAtSet     bool
	// coldStart is the start a cold start asks from, taken at the feed's start (also for a producer
	// learned later): the initial snapshot interval counted back from it; the zero time, a full snapshot, with no interval.
	// What is published before the first alive of a producer disabled before it (disabledBeforeFirstAlive).
	coldStart time.Time
	// published is the resume point last published, nil for none.
	published *time.Time

	active *active
	// ended are the recoveries that failed or were given up, or completed after a
	// session dropped them, newest first, at most endedRemembered: what they sent may
	// still be ahead of the one in flight.
	ended []ended
	// endedEvents are the event recoveries that failed, expired or were given
	// up, or completed after a session dropped them, newest first, at most
	// endedRemembered: what they sent may still be ahead of a recovery or an event
	// recovery asked for later.
	endedEvents []ended

	// asked says a recovery of the producer has been asked for: a cold start's full snapshot
	// that was asked is owed until one completes, whatever start the client sets later (reseed).
	asked bool

	// failures is how many recoveries failed in a row; retryAt is the monotonic
	// time before which the next is not asked for.
	failures int
	retryAt  time.Duration
	// refused says the API refused a recovery of the failures in a row: their re-issues
	// read the window's start on the latest clock of the minute, not the earliest
	// (machine.after). It goes with the streak (rearm).
	refused bool
	// pausedUntil is the monotonic time up to which the samples taken are not the
	// safety net's: a recovery of the producer was in flight until then. Zero for
	// none; the monotonic clock never reads zero.
	pausedUntil time.Duration
	// delayNotBefore is the monotonic time before which no recovery of what a lane's
	// lateness may have dropped is asked for: one is asked for at most once for each
	// delayRecoveryEvery, from when the last was sent, whatever became of it. Zero for none.
	delayNotBefore time.Duration
}

// rearm forgets the failures in a row, any refusal among them and any backoff: the next
// recovery goes out at once, clamped on the earliest clock of the minute.
func (t *track) rearm() {
	t.failures = 0
	t.retryAt = 0
	t.refused = false
}

// endedOf is what is remembered of a recovery as it ends: its id and number, what a
// session that drops it later asks for again, and the sessions it still awaited that had
// not seen its snapshot_complete, whose report of a drop still counts.
func (m *machine) endedOf(t *track, a *active) ended {
	e := ended{requestID: a.requestID, seq: a.seq, retry: m.retryRangeOf(t, a)}
	for id := range a.awaited {
		if !a.seen[id] {
			if e.undelivered == nil {
				e.undelivered = make(map[uuid.UUID]bool)
			}
			e.undelivered[id] = true
		}
	}
	return e
}

// remember keeps the recovery among the last that ended without reaching every session.
func (m *machine) remember(t *track, e ended) {
	list := append([]ended{e}, t.ended...)
	if len(list) > endedRemembered {
		// the record that goes is the only one of what it did not deliver to a lane that
		// never saw its marker: the lane keeps what it owes, a full snapshot as missedFull and a
		// timed start as owed, until a recovery reaches it
		for _, gone := range list[endedRemembered:] {
			for id := range gone.undelivered {
				if s := m.session(id); s != nil {
					if l := s.lane(t.id); l != nil {
						if gone.retry.after.IsZero() {
							l.missedFull = true
						} else {
							l.owed = l.owed.with(gone.retry.after)
						}
					}
				}
			}
		}
		list = list[:endedRemembered]
	}
	t.ended = list
}

// rememberEvent keeps the event recovery among the last that ended without
// reaching every session.
func (t *track) rememberEvent(e ended) {
	t.endedEvents = remembered(t.endedEvents, e)
}

// remembered is the list with e first, and no more than endedRemembered of them.
func remembered(list []ended, e ended) []ended {
	list = append([]ended{e}, list...)
	if len(list) > endedRemembered {
		list = list[:endedRemembered]
	}
	return list
}

// producerNow is the producer's clock at a reading: the SDK's wall clock less
// the offset as of that reading. Before the first alive there is no measure to
// correct, and the producer's clock reads as the SDK's.
func (t *track) producerNow(at Stamp) time.Time {
	return at.wall.Add(-t.offsetAt(at))
}

// pointNow is the producer's clock at a reading as far as the SDK has evidence
// for it: what a request's time, a checkpoint and a resume point are placed at,
// never producerNow when that runs ahead. It is the earliest of the producer's
// clock as each alive of the last offsetWindow shows it, the last alive's always
// among them, each with a producer's clock ahead of the SDK's taken as the SDK's
// (clockOffset.notAhead). So an alive stamped ahead moves no point forward by
// itself, the alives before it hold it, and a producer's clock that runs ahead of
// the SDK's places no point there: the SDK's clock is the one it trusts for that.
// An alive stamped more than farBehind behind the SDK's clock and the producer's is no
// clock (farClocks.clock), but for a run of them that moves on with the time, and never
// among them: a bad value, it would rest the points there for the whole of offsetWindow.
// Ages and lateness are judged by producerNow, the producer's clock as its last alive
// shows it, not by this: they compare two readings of that one clock. Before the first alive it is the SDK's wall clock.
func (t *track) pointNow(at Stamp) time.Time {
	if !t.hasAlive {
		return at.wall
	}
	offset := t.offset.notAhead(at)
	for _, o := range t.recentOffsets {
		if at.mono-o.at <= offsetWindow {
			offset = max(offset, o.offset.notAhead(at))
		}
	}
	return at.wall.Add(-offset)
}

// earliestNow is the earliest producer's clock the alives of the last offsetWindow
// show at a reading, the last alive's among them: pointNow without the SDK's clock
// as its bound, so a producer's clock that every one of them shows ahead of the
// SDK's is read as it is. Before the first alive it is the SDK's wall clock.
func (t *track) earliestNow(at Stamp) time.Time {
	if !t.hasAlive {
		return at.wall
	}
	offset := t.offset.at(at)
	for _, o := range t.recentOffsets {
		if at.mono-o.at <= offsetWindow {
			offset = max(offset, o.offset.at(at))
		}
	}
	return at.wall.Add(-offset)
}

// latestNow is the latest producer's clock the alives of the last offsetWindow show at
// a reading, the last alive's among them: the counterpart of earliestNow, what the
// safety net's window checks read (windowStart). An alive delayed in transit reads the
// producer's clock early, and the alives on time of the same minute read it as it is.
// Before the first alive it is the SDK's wall clock.
func (t *track) latestNow(at Stamp) time.Time {
	if !t.hasAlive {
		return at.wall
	}
	offset := t.offset.at(at)
	for _, o := range t.recentOffsets {
		if at.mono-o.at <= offsetWindow {
			offset = min(offset, o.offset.at(at))
		}
	}
	return at.wall.Add(-offset)
}

// offsetWindow is how long an offset measured on an alive holds the producer's now
// back for the points (pointNow).
const offsetWindow = time.Minute

// maxRecentOffsets bounds the offsets kept for offsetWindow. Beyond it the oldest go:
// a producer sends an alive every few seconds, far fewer than this in the window.
const maxRecentOffsets = 64

// measuredOffset is an offset and when its alive was received, on the monotonic clock.
type measuredOffset struct {
	at     time.Duration
	offset clockOffset
}

// recentOffsets is list with the offset measured at at, and without those measured
// more than offsetWindow before it or beyond maxRecentOffsets. An alive is in it once: the
// actor records the clock of every alive it joined (clockSeen) before it hands over those
// the machine needs (alive), and one handed over is the same reading, not a second one.
func recentOffsets(list []measuredOffset, offset clockOffset, at time.Duration) []measuredOffset {
	list = slices.DeleteFunc(list, func(o measuredOffset) bool { return at-o.at > offsetWindow })
	m := measuredOffset{at: at, offset: offset}
	if slices.Contains(list, m) {
		return list
	}
	// by receipt: an alive recorded late (two goroutines stamp and record, in either order) is
	// placed where it was received, so that a read by the latest receipt and the bound that drops
	// the oldest see the order of the receipts
	i, _ := slices.BinarySearchFunc(list, m.at, func(o measuredOffset, at time.Duration) int { return cmp.Compare(o.at, at) })
	list = slices.Insert(list, i, m)
	if len(list) > maxRecentOffsets {
		list = slices.Delete(list, 0, len(list)-maxRecentOffsets)
	}
	return list
}

// offsetAt is the offset of the producer's clock as of a reading.
func (t *track) offsetAt(at Stamp) time.Duration {
	if !t.hasAlive {
		return 0
	}
	return t.offset.at(at)
}

// session is one session of the client, as the machine tracks it.
type session struct {
	id       uuid.UUID
	interest types.MessageInterest
	// events are the events a session of the specified-events interest is bound to: the only
	// events whose messages it receives. Of no concern to a session of any other interest.
	events map[types.URN]struct{}
	// eventKeys are the same events by literalEventKey, the keys its queue is bound to, what
	// receivesEvent matches the canonical replay key against.
	eventKeys map[eventKey]struct{}
	// openedAt is the reading of the clock the session took as it registered, before its queue
	// was bound, and registered the reading of each producer's enabled state it took then: what
	// a lane it gets later, when the machine learns its producer (addTrack), is judged by
	// (learnedLate).
	openedAt   Stamp
	registered map[int]enableReading
	// lanes are the producers it receives.
	lanes []*lane
	// lost says its channel was lost, or has not been bound yet, and no queue
	// is bound.
	lost bool
	// gen is the newest generation of a queue the machine was told is bound, 0 for
	// none; deadGen the newest it was told is gone. A delivery is evidence of the
	// current queue by its generation against them (see current).
	gen, deadGen uint64
	// processing says a message of the client is in processing in the session,
	// since processingSince on the monotonic clock.
	processing      bool
	processingSince time.Duration

	// pending is the reset the safety net waits for the API to make: it asked for
	// recoveries first. underway is the number of the reset the transport is
	// making, 0 for none, with the producer whose messages were too old and how
	// old they were.
	pending          *pendingReset
	underway         uint64
	underwayProducer int
	underwayAge      time.Duration
	// resets are when the net reset the session, within the cool-down, oldest
	// first, on the monotonic clock; nextResetAt is when it may reset it next.
	resets      []time.Duration
	nextResetAt time.Duration
	// lagging says the session is too far behind and the net's resets are spent.
	lagging bool
	// wouldReset says that, while the feed was closing, the safety net met every condition of a
	// reset (trigger) and only the closing refused it. The running machine would have reset the
	// session then, and the later samples the close handles do not take that back.
	wouldReset bool
	// replayed is the time the session spent on replayed messages: what excuses a late
	// delivery for the part of its wait it explains.
	replayed replayTime
	// settled is a take time, on the monotonic clock, before which the machine has handled
	// every delivery the session took: the session hands its messages to the client in
	// the order it took them and reports each once it settled, and it reports an alive
	// as it takes it, held while a message handed over has not settled. So a message's
	// report, or an alive's that is not held, comes after the reports of everything taken
	// before it, in the one queue of the samples. A sample the full queue dropped is
	// never handled; settled passes it all the same.
	settled time.Duration
}

// start is where a recovery of the lane's producer would have to start for the
// lane to miss nothing: its checkpoint, or the earlier point where it was first
// found late and has not been on time since, genuine or not, or that a late alive
// held and not judged yet would make it.
func (l *lane) start() time.Time {
	start := l.checkpoint
	if l.lateSet {
		start = earlierOf(start, l.lateFrom)
	}
	for _, h := range l.held {
		// not judged yet: as far back as it may be, with the completions it was the first
		// take after (h.jumped)
		start = earlierOf(start, h.jumped.startOf(l.checkpointAt(h.at)))
	}
	return start
}

func (s *session) lane(producerID int) *lane {
	for _, l := range s.lanes {
		if l.producer == producerID {
			return l
		}
	}
	return nil
}

// lane is one session's view of one producer.
type lane struct {
	producer int
	// checkpoint is the running maximum of what it finished, zero for nothing.
	checkpoint time.Time
	gap        *gap
	// disabledSet says the client has disabled the producer and the machine has not read it
	// enabled again since, and disabledFrom is the lane's disabled start: its start when the
	// machine first read the producer disabled (the checkpoint, or the earlier point it was
	// late from), the earliest when it read a disable again before an enable. The session
	// drops the producer's messages meanwhile, so it misses them from there: at the enable
	// the lane gets a gap from it, and until then it holds the resume point back. A reading
	// of the producer's state that failed sets it too, as a disable may have come before it,
	// until a reading shows whether one did (seeEnabling).
	disabledSet  bool
	disabledFrom time.Time
	// hasLoss says a loss opened the lane's gap, and lossFrom is where the earliest began: a
	// loss of the session's queue, at the checkpoint it had then, or the producer's own gap,
	// which a recovery the session dropped had covered. A start the client sets never moves
	// the gap past it.
	hasLoss  bool
	lossFrom time.Time
	// unclocked says a point of the lane was placed at the SDK's clock at a reading taken before
	// the producer's clock was known (placedUnclocked): unclockedAt is the earliest such reading,
	// unclockedTo the latest point placed so. The producer's alives take what the lane holds
	// in between back to the producer's now at unclockedAt (clockLanes).
	unclocked   bool
	unclockedAt Stamp
	unclockedTo time.Time
	// age is the last sample's age, when hasAge.
	age    time.Duration
	hasAge bool
	// lastAt is when the session last took a message or an alive of the producer, on
	// the monotonic clock, when taken.
	lastAt time.Duration
	taken  bool
	// above says the samples have been over the stale limit since aboveSince, on
	// the monotonic clock.
	above      bool
	aboveSince time.Duration
	// sampledAt is the newest take time, on the monotonic clock, a sample of the lane
	// has been judged at, when sampled.
	sampledAt time.Duration
	sampled   bool
	// late says the delay check found the session processing the producer late, as
	// of the last time it judged: what the producer's status says, on every sample.
	late bool
	// lateSet says lateFrom is set: where the lane's queue may have lost messages to
	// a queue length limit while it was late, the checkpoint the session had before the
	// first delivery that it took late (a live message or an alive older than the maximum
	// inactivity), or that a quiet lane on a bound queue had at its last take; the zero
	// time for everything. The earliest is kept. No gap is open for it, and nothing is
	// asked, until the lane is on time again, on the evidence of a sample.
	lateSet  bool
	lateFrom time.Time
	// lateAsked are where the recoveries asked from whose messages the lane's queue may have
	// held while it was late, and a queue length limit may have dropped with the rest, that
	// have not reached the lane: the recoveries the late start reaches back past as it is set
	// or moved back (lateHeldStarts), those that ended without completing while it is kept
	// (lateOverRecovery), and those of a gap it takes back. Every gap the late start goes into
	// takes them (gap.asked); they are cleared with it.
	lateAsked starts
	// repeat is where a recovery that completed while the lane was late closed a gap from, for
	// one more recovery to ask from; set only while lateSet. It is never merged into lateFrom
	// or lateAsked: a completed recovery is not repeated again after the one that asks from it
	// for this session (active.leftToRepeat).
	repeat repeatStart
	// missedFull says the session opened while a full snapshot of the producer was in flight
	// that did not wait for it: it never sees that snapshot, and what it misses of it, state
	// older than any timed start, only a full snapshot gives. Every gap of the lane asks for
	// one (asksFullSnapshot) until the session has seen the snapshot_complete of a full snapshot.
	missedFull bool
	// genuine says a delivery of the spell waited longer than the limit with the time the
	// session spent on replayed messages taken out (see replayTime), or a quiet spell
	// outlasted the limit so: the queue was behind on its own, and may have dropped what a
	// recovery from lateFrom brings back. Without it, every late delivery of the spell was
	// explained by replay traffic, and the start is dropped once the lane is on time again.
	// It is never cleared but with the start, when the start goes into a gap.
	genuine bool
	// held are the late alives the session took while a message it handed to the client
	// had not settled, not judged yet: the messages taken before them, which may be
	// replayed, are still to be reported. Each is judged once the session reports
	// something taken after it (settle), at most maxHeld of them.
	held []heldLate
	// lateAt is when, on the monotonic clock, the lane was last found late: an on-time
	// sample taken after it is the evidence that it is on time again, one measured
	// before it is not.
	lateAt time.Duration
	// evGen is the newest generation of a queue the lane took a delivery from as
	// evidence: what a queue that ends later than that says nothing of it.
	evGen uint64
	// resetAsksZero says the gap the reset the closing refused (session.wouldReset) would have
	// opened for the lane asked the zero time, as read when the net came to it.
	resetAsksZero bool
	// resetFrom is where the loseLane of that reset would have opened the lane's gap
	// (lossStart), read with resetAsksZero: the resume point is no later than it.
	resetFrom time.Time
	// resetNoted says the lane was in the session when the would-be reset was recorded, so
	// resetAsksZero and resetFrom hold a decision (a zero is a valid one); a lane that joined
	// later has none and follows its own rule.
	resetNoted bool
	// owed are the starts of the recoveries that ended without reaching the lane, whose record
	// (ended.undelivered) was forgotten for the later ones (remembered): the lane's queue may
	// still hold their replay, so a recovery that asks for it again asks from them too
	// (heldAsked). A recovery that reaches the lane from no later than one of them clears it
	// (reachedBy).
	owed starts
	// jumps are the checkpoints the completions of the lane's recoveries moved, oldest
	// first, each with when it moved, on the monotonic clock: a delivery taken before a
	// completion and handled after it, after several perhaps, started from the checkpoint
	// the earliest of them moved (checkpointAt). One is kept until the session has handled
	// every delivery it took before it (session.settled) and the lane has taken something
	// after it (lastAt): a quiet lane starts at the checkpoint of its last take.
	jumps []jump
}

// heldLate is a late alive not judged yet: when the session took it, on the monotonic
// clock, and how old it was then, with the jumps it was the first take after (lane.jumpedBy):
// an earlier delivery's settle may forget them before it is judged.
type heldLate struct {
	at, age time.Duration
	jumped  priorJumps
}

// maxHeld bounds the late alives a lane keeps for judging. Beyond it the oldest is judged
// at once, as if nothing it waited behind was replayed: one recovery more at most.
const maxHeld = 4

// jump is a checkpoint a completion moved, or left where it was when the recovery ended without
// completing (jumpOverUnfinished), and when, on the monotonic clock, with where the
// recovery that completed asked from, split by what became of it: asked is every start the
// recovery asked from, completed or not, which a loss of the queue may take with it
// (heldAsked); unfinished are the starts of recoveries that ended without completing, which a
// late lane keeps (lateHeldStarts); repeat is the start to repeat of a completed recovery, for
// one more recovery to ask from. from is the checkpoint the jump moved the lane from, which a
// completed full snapshot over a lane that had finished nothing says is its asOf; before is
// the checkpoint the lane had before the completion, which a loss of the queue still starts
// from (checkpointBefore). clamped says the recovery asked from after the gap it covered
// began, the window's start and a margin (active.netAfter): what the producer sent between is
// not recovered, and what the recovery sent is all the lane has of that time.
type jump struct {
	at         time.Duration
	from       time.Time
	before     time.Time
	asked      starts
	unfinished starts
	repeat     repeatStart
	clamped    bool
}

// maxJumps bounds the jumps a lane keeps while its session settles nothing. Beyond it the
// two oldest are joined, the earlier checkpoint with the later time and each part of the
// starts of both on its own: a delivery taken between them starts further back, which repeats
// what it had finished. The starts are the bounded set (starts, maxStarts): joining them can
// fill it and evict a middle start (compacted), so a retry can skip what the evicted start
// covered.
const maxJumps = 8

// jump says a completion at at, of a recovery that asked from asked and unfinished, with repeat as
// its start to repeat, moves the lane's checkpoint on from from, the checkpoint the lane had
// before the completion being before.
func (l *lane) jump(at time.Duration, asked, unfinished starts, repeat repeatStart, from, before time.Time, clamped bool) {
	l.jumps = append(l.jumps, jump{at: at, from: from, before: before, asked: asked, unfinished: unfinished, repeat: repeat, clamped: clamped})
	if len(l.jumps) > maxJumps {
		l.jumps[1].from = l.jumps[0].from
		l.jumps[1].before = l.jumps[0].before
		l.jumps[1].asked = l.jumps[1].asked.withAll(l.jumps[0].asked)
		l.jumps[1].unfinished = l.jumps[1].unfinished.withAll(l.jumps[0].unfinished)
		l.jumps[1].repeat = l.jumps[1].repeat.earlier(l.jumps[0].repeat)
		l.jumps[1].clamped = l.jumps[1].clamped || l.jumps[0].clamped
		l.jumps = slices.Delete(l.jumps, 0, 1)
	}
}

// priorJumps is what the clamped recoveries whose completions' jumps the lane keeps, and that a
// delivery was the first take after, say of where it began: where they asked from, and the
// checkpoint the lane had before them, with the jumps' asked and unfinished starts and repeat. The
// replay of such a recovery lay in the queue ahead of the delivery, and a queue length limit
// may have dropped it with the rest, what it asked from and the clamp left outside the window
// being all the lane has of that time: a delivery that is late is late from the checkpoint
// before the completion then, not from the one the completion moved, which would skip the
// replay.
type priorJumps struct {
	set        bool
	from       time.Time
	asked      starts
	unfinished starts
	repeat     repeatStart
}

// jumpedBy reads the jumps of the clamped completions handled by the time of a delivery the
// lane took at taken, on the monotonic clock, that the lane has taken nothing after: the ones
// after its last take. It reads them before the take, which moves lastAt, and before the
// settle, which forgets them once the lane has taken something after them. A lane with no
// checkpoint before a completion had nothing to start from, and the starts of a recovery that
// were no later than that checkpoint skipped nothing (heldAsked keeps the starts after the
// checkpoint alike). A recovery that was not clamped started where the gap it covered began:
// the checkpoint it moved the lane to is the start. The from it sets is over the asked starts;
// the unfinished starts and the repeat are taken when they lie after it.
func (l *lane) jumpedBy(taken time.Duration) priorJumps {
	var r priorJumps
	for _, j := range l.jumps {
		if !j.clamped || j.at > taken || (l.taken && j.at <= l.lastAt) {
			continue
		}
		for _, at := range j.asked {
			if !at.After(j.from) {
				continue
			}
			r.asked = r.asked.with(at)
			if j.from.IsZero() {
				continue
			}
			if r.set {
				r.from = earlierOf(r.from, j.from)
			} else {
				r.from, r.set = j.from, true
			}
		}
		for _, at := range j.unfinished {
			if !at.After(j.from) {
				continue
			}
			r.unfinished = r.unfinished.with(at)
		}
		if j.repeat.set && j.repeat.at.After(j.from) {
			r.repeat = r.repeat.earlier(j.repeat)
		}
	}
	return r
}

// checkpointAt is the checkpoint the lane had when it took a delivery at taken, on the
// monotonic clock, as far as completions moved it since: the one the earliest completion
// after taken moved, since a checkpoint only moves on.
func (l *lane) checkpointAt(taken time.Duration) time.Time {
	for _, j := range l.jumps {
		if taken < j.at {
			return earlierOf(l.checkpoint, j.from)
		}
	}
	return l.checkpoint
}

// checkpointBefore is checkpointAt for where a loss of the queue drops itself starts: the
// checkpoint the lane had before the completions, as the jump recorded it before a completed
// full snapshot over a lane that had finished nothing was moved to its asOf for the late start.
func (l *lane) checkpointBefore(taken time.Duration) time.Time {
	for _, j := range l.jumps {
		if taken < j.at {
			return earlierOf(l.checkpoint, j.before)
		}
	}
	return l.checkpoint
}

// gap is what a session misses of a producer, from from; the zero time for
// everything.
type gap struct {
	from time.Time
	// seq is the gap's number: a recovery covers the gaps numbered up to the last
	// at its start.
	seq uint64
	// pendingReset says the safety net opened it for a reset it has not made yet.
	pendingReset bool
	// afterReset says a reset of the session's queue opened it, or joined it: its producer
	// is down for the reset until a recovery of it completes, whether or not the catalog
	// had it enabled when the reset was made.
	afterReset bool
	// cause is what opened it, the latest when several joined: the cause the producer is
	// put down for when it is found up with the gap open.
	cause statusCause
	// fromLate says a lane that was late and is on time again opened it, or joined
	// it: the recovery that covers it recovers what a queue length limit may have
	// dropped while the lane was late, from lateFrom, the earliest late start it took.
	fromLate bool
	lateFrom time.Time
	// onlyLate says nothing but a lane that was late and is on time again opened it:
	// a lane that turns late again before it is asked for takes it back into its late
	// start, since a recovery sent into the renewed backlog could be cut from the
	// queue with it. A gap joined with any other is not, and is asked for as it is.
	onlyLate bool
	// asked are where the recoveries asked from whose messages the session dropped or lost,
	// or its queue may have dropped while it was late, and that this gap asks for again
	// (retryWhatWasDropped, heldAsked, lane.lateAsked, askedAgainFrom), each on its own: a
	// lane's gap has them, and the producer's gap has those of the recoveries it covered that
	// were given up (askedAgainFrom). They are starts of recoveries that did not reach the
	// lane or were not completed; the start to repeat of a completed timed recovery is kept
	// apart, in repeat. A recovery of the gap asks from no later than the earliest of them
	// still inside the window, and once one has left the window, from the window's edge as any
	// start before the window is (after, oldestAskedGap, earliestInWindow): clamped to the
	// window's edge as it is then, it would skip the start of what that recovery sent.
	asked starts
	// repeat is where a recovery that completed while the lane was late closed a gap from, for
	// one more recovery to ask from; never merged into from or asked. The completion that closes
	// the gap drops it, so it is asked from once.
	repeat repeatStart
	// lateOver is the recovery in flight whose start was added to asked only because a lane was
	// late while it was in flight (lateAgain, enabledAgain): a completion for a lane that saw
	// its marker takes the start off again, and a timed one hands the gap its repeat
	// (settleDeferredZero). addAsked by anybody else with that start clears the mark.
	lateOver *active
	// renumberedFrom is the full snapshot in flight that covered the gap when it was joined
	// with another start and renumbered (renumbering): the part it covered is closed when it
	// completes, and the rest asks a timed start. Asked again as a full snapshot only if it is
	// given up (askedAgainFrom).
	renumberedFrom *active
	// reseededBy is the timed recovery in flight whose start the client's later start replaced
	// (reseed): the start is in asked for a retry should the recovery fail, and a completion
	// takes it off (settleDeferredZero).
	reseededBy *active
}

// askedForAnother says the timed recovery a asked from before all the gap itself asks for, so
// it started there for another gap, which asks for that again. Kept here too, the start would be
// handed on as this gap's (machine.repeatFor) and go from one slow session to the other for ever.
// A capped recovery (active.capped) started before every gap, so it says nothing of the kind.
func (g *gap) askedForAnother(a *active) bool {
	if a.after.IsZero() || a.capped || g.reseededBy == a || !a.after.Before(g.from) {
		return false
	}
	if g.repeat.set && !a.after.Before(g.repeat.at) {
		return false
	}
	at, ok := g.asked.earliestTimed()
	return !ok || a.after.Before(at)
}

// addAsked has the gap ask again for more, on its own account: a loss of a queue, a lateness, a
// reset, a recovery a session dropped. A start of the recovery in flight that a client start
// replaced (reseededBy), or that the gap took only because a lane was late (lateOver), that is
// among them is needed whatever the completion does with it, so the marker goes: only a start
// that nothing but the reseed or the lateness asked for is taken off when the recovery
// completes (settleDeferredZero).
func (g *gap) addAsked(more starts) {
	g.asked = g.asked.withAll(more)
	if r := g.reseededBy; r != nil && slices.Contains(more, r.after) {
		g.reseededBy = nil
	}
	if r := g.lateOver; r != nil && slices.Contains(more, r.after) {
		g.lateOver = nil
	}
}

// start is where a recovery of the gap starts before the window clamps it: its own start, or
// earlier the earliest timed start it asks for again (gap.asked: a recovery given up, one a
// session dropped, one its queue evicted undelivered) or its repeat (gap.repeat: where a
// completed recovery closed a gap while the lane was late). The zero time of a full snapshot is
// not one: the request and the resume point read it from asked itself.
func (g *gap) start() time.Time {
	start := g.from
	if at, ok := g.asked.earliestTimed(); ok {
		start = earlierOf(start, at)
	}
	if g.repeat.set {
		start = earlierOf(start, g.repeat.at)
	}
	return start
}

// repeatStart is where a recovery that completed closed a gap from. For a lane that was late then,
// or is found late by what it took before, one more recovery asks from there, and then the starts
// move on. Unset for none, since the
// zero time is a full snapshot's start.
type repeatStart struct {
	at  time.Time
	set bool
}

// earlier is the earlier of the two that are set.
func (r repeatStart) earlier(o repeatStart) repeatStart {
	switch {
	case !r.set:
		return o
	case !o.set:
		return r
	case o.at.Before(r.at):
		return o
	default:
		return r
	}
}

// starts are where recoveries asked from (active.after), each on its own, ascending: a
// recovery that asks for their messages again asks from no later than the earliest still
// inside the window, and once one has left the window it is clamped to the edge as any
// start before the window is; one that has left the window hides none of the later ones. At
// most maxStarts: past them a middle one goes (compacted), the earliest stays as the lower boundary. A value is
// never changed in place, so gaps and lanes may share one.
type starts []time.Time

// maxStarts is more than a lane's queue holds the recoveries of, or a gap asks again for,
// but for a flood.
const maxStarts = 8

// with is the starts and at. A full snapshot's start, the zero time, is kept and is the
// earliest of all: a gap that has it asks for a full snapshot again (fullSnapshot), however
// many timed starts come after, and the memory never forgets it.
func (ss starts) with(at time.Time) starts {
	i, found := slices.BinarySearchFunc(ss, at, time.Time.Compare)
	if found {
		return ss
	}
	all := make(starts, 0, len(ss)+1)
	all = append(all, ss[:i]...)
	all = append(all, at)
	all = append(all, ss[i:]...)
	if len(all) > maxStarts {
		all = all.compacted()
	}
	return all
}

// compacted is the starts with one less: the one in the middle whose removal skips the least,
// never the zero time, the earliest timed start (the lower boundary: what a recovery that asks
// again reaches back to, whatever the later ones do) or the latest. Should the earliest leave
// the window, the next one stands in for it, and what lies between it and the one dropped is
// what a recovery then skips, so the one dropped is the one closest to the start after it.
func (ss starts) compacted() starts {
	lo := 0
	if ss.fullSnapshot() {
		lo = 1
	}
	drop := lo + 1
	for i := lo + 2; i < len(ss)-1; i++ {
		if ss[i+1].Sub(ss[i]) < ss[drop+1].Sub(ss[drop]) {
			drop = i
		}
	}
	return slices.Delete(slices.Clone(ss), drop, drop+1)
}

// withoutFullSnapshot is the starts but a full snapshot's.
func (ss starts) withoutFullSnapshot() starts {
	if !ss.fullSnapshot() {
		return ss
	}
	return slices.Clone(ss[1:])
}

// without is the starts but at.
func (ss starts) without(at time.Time) starts {
	i, found := slices.BinarySearchFunc(ss, at, time.Time.Compare)
	if !found {
		return ss
	}
	return slices.Delete(slices.Clone(ss), i, i+1)
}

// fullSnapshot says one of the starts is a full snapshot's.
func (ss starts) fullSnapshot() bool {
	return len(ss) > 0 && ss[0].IsZero()
}

// withAll is the starts and every one of more.
func (ss starts) withAll(more starts) starts {
	for _, at := range more {
		ss = ss.with(at)
	}
	return ss
}

// earliestTimed is the earliest start that is no full snapshot's, and whether there is one.
func (ss starts) earliestTimed() (time.Time, bool) {
	for _, at := range ss {
		if !at.IsZero() {
			return at, true
		}
	}
	return time.Time{}, false
}

// earliestFrom is the earliest start at or after floor, and whether there is one.
func (ss starts) earliestFrom(floor time.Time) (time.Time, bool) {
	for _, at := range ss {
		if !at.IsZero() && !at.Before(floor) {
			return at, true
		}
	}
	return time.Time{}, false
}

// active is a producer's recovery in flight.
type active struct {
	requestID int
	// after is where it starts, the zero time for a full snapshot.
	after time.Time
	// from is where the earliest work it was asked for started (oldestGap), whatever it asks
	// from: a full snapshot asked again for a timed gap still starts the gap there.
	from time.Time
	// netAfter is after without edgeMargin, the window's start where a start before it was
	// clamped, the gap's start otherwise: what the safety net judges the start by
	// (earlierThanCheckpoints, askedFromTheWindowEdge), as cautious as without the margin.
	netAfter time.Time
	// beforeWindow says the recovery's effective start (oldestAskedGap) lay before the
	// producer's stateful recovery window when it was issued, so the request was clamped to
	// the window's edge (netAfter), even when the start it asks from equals the window's
	// start (earliestInWindow): reachedBy retires the timed starts before netAfter then.
	beforeWindow bool
	// capped says a timed recovery's effective start lay in the producer's future, so it asked
	// from the producer's now instead (machine.capped), before every gap it was asked for.
	capped bool
	// issuedWall is when it was asked for by the SDK's wall clock: what the
	// recovery info publishes; issuedMono, on the monotonic clock: what its
	// deadlines count from.
	issuedWall time.Time
	issuedMono time.Duration
	// seq is its sequence number: what orders it among the requests sent.
	seq uint64
	// requestedAt is when it was asked for, by the producer's clock: what orders the
	// messages a session takes against it.
	requestedAt time.Time
	// asOf is when it was asked for, by the producer's clock as a point may be placed
	// at it (pointNow): what the checkpoint of a session that saw it moves to.
	asOf time.Time
	// covers is the number of the last gap it covers.
	covers uint64
	// earlier says, for each session that awaits it, why it asked for history from
	// before that session's checkpoint then (a client's rewind, a start where the
	// session was first late, an older gap), when it did: only then can what it replays
	// of that history lie in the old queue alone. Absent for a session whose checkpoint
	// it started at, or after.
	earlier map[uuid.UUID]string
	// awaited are the sessions whose snapshot_complete it waits for.
	awaited map[uuid.UUID]bool
	// seen are the sessions that took the snapshot_complete: what the acceptance and the
	// deadline go by.
	seen map[uuid.UUID]bool
	// repeatedFor are the sessions whose own gap, with a start to repeat, it was asked for.
	repeatedFor map[uuid.UUID]bool
	// settled are the sessions that have also settled through it: every message they handed
	// to their subscription before it is admitted. It completes when every awaited session
	// has seen it and settled (ready).
	settled map[uuid.UUID]bool
	// causes are why it was asked for, and what joined it since.
	causes []statusCause
	// dropped says a session was taken out of it because it dropped what it sent.
	dropped bool
	// takenOut are those sessions: they left awaited, but still hold what it replayed to
	// them, so the end of the recovery is told to them too, as failed (RequestEnd.Dropped).
	takenOut map[uuid.UUID]bool
	// delivered says a session that took the snapshot_complete and settled through it has
	// closed since: what the recovery replayed reached a subscription's buffer.
	delivered bool
	// closedUnsettled says a session closed after it took the snapshot_complete and before it
	// settled through it: its replay may have been discarded, so it witnesses nothing.
	closedUnsettled bool

	accepted bool
	// acceptedAt is when the API accepted it, or a snapshot_complete said so, on
	// the monotonic clock.
	acceptedAt time.Duration
	// heardAt is when a session that awaits it last took something that says it
	// is on its way, or when it was asked for: its snapshot_complete is waited
	// for this long after, at most.
	heardAt time.Duration
}

// allSeen reports whether every awaited session has seen the snapshot_complete.
func (a *active) allSeen() bool { return allSeen(a.awaited, a.seen) }

// receivedByAll reports whether sessions await the recovery and every one has taken its
// snapshot_complete: nothing of it is missing any more, whether or not they have settled.
func (a *active) receivedByAll() bool { return len(a.awaited) > 0 && a.allSeen() }

// ready reports whether the recovery may complete: every awaited session has seen the
// snapshot_complete and settled through it.
func (a *active) ready() bool { return a.allSeen() && allSeen(a.awaited, a.settled) }

// allSeen reports whether every awaited session is among those that have seen it.
func allSeen(awaited, seen map[uuid.UUID]bool) bool {
	for id := range awaited {
		if !seen[id] {
			return false
		}
	}
	return true
}

// ended is a recovery that ended without reaching every session: its id, and its
// sequence number. For a recovery of the producer's, also what a session that drops it
// asks for again, and the sessions it still awaited when it ended that had not seen its
// snapshot_complete: a report that one of them dropped it still counts, until a later
// recovery of the producer reaches that session.
type ended struct {
	requestID   int
	seq         uint64
	retry       retryRange
	undelivered map[uuid.UUID]bool
}

// retryRange is what a session that dropped a recovery asks for again: from after, where
// the recovery started, and from outage, where the producer's own gap the recovery covered
// started, when hasOutage.
type retryRange struct {
	after time.Time
	// from is where the gaps the recovery covered started, the earliest of them
	from      time.Time
	outage    time.Time
	hasOutage bool
}

// eventActive is an event recovery in flight.
type eventActive struct {
	requestID  int
	producerID int
	eventID    types.URN
	// stateful says it asks for the event's stateful messages, not only its odds.
	stateful bool
	// askedMono is when it was asked for, on the monotonic clock: what its maximum
	// recovery time counts from, also for one that waited for a channel before it
	// was sent. seq is its sequence number: what orders it among the requests
	// sent. requestedAt is when it was sent, by the producer's clock.
	askedMono   time.Duration
	seq         uint64
	requestedAt time.Time
	// awaited are the sessions whose snapshot_complete it waits for.
	awaited map[uuid.UUID]bool
	seen    map[uuid.UUID]bool
	// settled: see active.settled.
	settled map[uuid.UUID]bool
	// discarded are the sessions taken out of it because they dropped its messages, kept
	// after they left awaited: that nobody received it is told the same whichever of a
	// drop and a close comes first. delivered says a session that had an accepted receipt of its
	// snapshot_complete and settled through it has closed since: the only witness of delivery.
	discarded map[uuid.UUID]bool
	delivered bool
	// accepted says the API took it, or a snapshot_complete said so.
	accepted bool
	// heardAt is when the API accepted it, or a session that awaits it last took
	// something of it or queued ahead of it, or its first snapshot_complete: its
	// snapshot_complete is waited for this long after, at most, once accepted.
	heardAt time.Duration
}

// allSeen reports whether every awaited session has seen the snapshot_complete.
func (e *eventActive) allSeen() bool { return allSeen(e.awaited, e.seen) }

// receivedByAll: see active.receivedByAll.
func (e *eventActive) receivedByAll() bool { return len(e.awaited) > 0 && e.allSeen() }

// ready: see active.ready.
func (e *eventActive) ready() bool { return e.allSeen() && allSeen(e.awaited, e.settled) }

// pendingReset is a reset the safety net waits for the API to make: once made it
// is the session's underway. asked is, by producer, the recovery the net asked for:
// every producer of the session the catalog had enabled. A recovery that ends before
// the reset is made cancels it.
type pendingReset struct {
	asked map[int]*active
	// producerID is the producer whose messages were too old, and age how old.
	producerID int
	age        time.Duration
	number     uint64
}

// allAccepted reports whether the API has accepted every recovery asked for.
func (p *pendingReset) allAccepted() bool {
	for _, a := range p.asked {
		if !a.accepted {
			return false
		}
	}
	return true
}

// deferredEvent is an event recovery waiting for a session's channel.
type deferredEvent struct {
	requestID  int
	producerID int
	eventID    types.URN
	stateful   bool
	// deferredAt is when it was asked for, on the monotonic clock.
	deferredAt time.Duration
}

// current reports whether a delivery of the generation gen is evidence of the session's
// current queue: it is of a queue not known to be gone, and while a reset is under way
// of one later than the newest the machine has been told bound, the replacement, since
// the one it knows is the queue being replaced. What a queue that is gone had in
// flight is handled all the same, for the checkpoint and for the recovery it hears,
// but says nothing of the queue that took its place; the generation says which queue it
// is of, in whatever order the facts are handled.
func (m *machine) current(s *session, gen uint64) bool {
	return gen > s.deadGen && (s.underway == 0 || gen > s.gen)
}

// bound reports whether the session has a queue bound now: the channel is not lost and
// no reset is replacing it.
func (m *machine) bound(s *session) bool {
	return !s.lost && s.underway == 0
}

// startOf is the late start of a delivery whose checkpoint was found to be at: the earlier of
// it and the checkpoint the lane had before the completions it is the first take after.
func (j priorJumps) startOf(at time.Time) time.Time {
	if j.set {
		return earlierOf(at, j.from)
	}
	return at
}

// endOfRecovery fills in who is told the end: the sessions still awaited, and those taken out
// of it, which are told it failed whatever became of it (Dropped). A session taken out that
// has departed since (closed) is told nothing: its subscription is gone or ending, and a
// marker queued for it would have no sender.
func (m *machine) endOfRecovery(e RequestEnd, awaited, takenOut map[uuid.UUID]bool) RequestEnd {
	all := make(map[uuid.UUID]bool, len(awaited)+len(takenOut))
	for id := range awaited {
		all[id] = true
	}
	here := make(map[uuid.UUID]bool, len(takenOut))
	for id := range takenOut {
		if m.session(id) != nil {
			all[id] = true
			here[id] = true
		}
	}
	e.Sessions = sortedIDs(all)
	e.Dropped = sortedIDs(here)
	return e
}

// sortedIDs are the sessions of the set, in the order of their ids, so what is reported of
// several does not depend on the map's order.
func sortedIDs(set map[uuid.UUID]bool) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	slices.SortFunc(out, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return out
}
