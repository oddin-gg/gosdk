package recovery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/api"
	"github.com/oddin-gg/gosdk/internal/config"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/types"
)

// recoveryActor is the goroutine that owns the recovery machine, and so every
// producer's recovery state. Nobody else touches that state, so it needs no
// lock: whoever has something to tell puts a fact in a queue and returns, never
// waiting. One actor serves every producer.
//
// Three queues. The essential facts (sessions opening and closing, the start, the
// alives, snapshot_completes, lost and reopened channels, the API's answers, a
// recovery start the client sets) are never dropped, since losing one would
// leave the state wrong for good: an unsubscribed alive is the only word of a
// gap. They keep their order. That queue has no capacity of its own: what fills
// it is bounded by what the feed does and by the producers' own pace, since
// the alives of a producer wait in one fact until another essential fact is posted
// (so a producer costs one fact between two other essential facts, however many
// alives it sends) and a snapshot_complete of a request the feed never asked for is
// dropped as it is posted. The commands, the
// client's requests for an event recovery, are bounded, and one with no room is
// refused. The samples, the messages and alives a session finished, are many and
// each worth little: they are bounded too, and a full queue drops one. The actor
// takes the essential facts first, then the commands, then the samples, and the
// two lesser queues yield as soon as an essential fact waits, so nothing posted
// after an essential fact is handled before it, and a flood of samples holds up
// nothing else.
//
// The actor looks at the clock once a second, whatever else it is doing: the
// ticker counts on the monotonic clock, so a step of the wall clock neither
// stops the ticks nor makes them come in a burst. It handles the samples already
// queued first, a turn of them at most, so that the look sees a late one that waits.
//
// The REST requests run on goroutines of their own, bounded by the actor's
// lifetime, never here, and their outcomes come back as facts.
//
// Safe for concurrent use.
type recoveryActor struct {
	cfg    config.Config
	api    *api.Client
	pm     *producer.Manager
	mgr    actorManagerOps
	logger *log.Logger
	clock  Clock
	// ctx is the manager's lifetime: the REST requests are bounded by it.
	ctx context.Context

	machine *machine
	catalog *actorCatalog

	// essential is the queue of the facts that are never dropped, and closed says
	// the actor has taken what it holds for good: both guarded by essentialMu, so
	// a fact either is in the queue when the actor closes, to be handled, or
	// sees the close and is refused.
	essentialMu sync.Mutex
	essential   []fact
	closed      bool
	// stopRequested says the close has been signalled: the ordinary drain takes no
	// essential fact from then on, and what is queued is the close's. Set, together
	// with the close of shutdown, under essentialMu, so a take either happened
	// before the close was signalled or sees it. Guarded by essentialMu.
	stopRequested bool
	// wake nudges the actor's goroutine: one pending nudge says there is something to take.
	wake     chan struct{}
	commands chan *recoverEventCommand
	samples  chan fact
	// takenAtClose are the samples the actor took off their queue just as the close was
	// signalled, before it handled them: the close reads them with those still queued.
	// Only the actor's goroutine touches it.
	takenAtClose []fact
	// staleAtClose are the samples read at the close that met a stale clock offset of their
	// producer: read again after each essential fact the close handles (rereadStaleSamplesAtClose),
	// the first fresh alive judging them; judged at their session's closure, or at the end.
	staleAtClose []fact
	// judgedAtClose are the samples read at the close against a fresh offset, and offsetsAtLook
	// the count of offsets (machine.offsetMoves) they were read against: the running actor handles
	// the essential facts before the samples, so a queued alive that moves the producer's offset
	// is handled ahead of them, and these are read again once one has (rereadStaleSamplesAtClose).
	judgedAtClose []fact
	offsetsAtLook uint64

	// openAlives is, per producer, the last alives fact queued for it, and otherSeq
	// counts the essential facts that are not alives: an alive joins its producer's
	// fact while it waits in the queue and no other essential fact was posted after
	// it. Guarded by essentialMu.
	openAlives map[int]*factAlives
	otherSeq   uint64
	// clockOnly are, per producer, the alives of the disabled time posted and not handled yet,
	// the newest maxRecentOffsets of them: handle tells their offsets to the machine before any
	// fact that is not an alives fact (tellClockOnly). Guarded by essentialMu.
	clockOnly map[int][]aliveSeen
	// far judges whether each alive of the alive channel shows the producer's clock.
	far farClocks

	// issued are the request ids the actor has asked for: a snapshot_complete of
	// any other is of a request this feed never made (another instance's, which
	// the broker routes here too). The ids of the requests in flight are all
	// kept, so a snapshot_complete that comes hours after its request is not
	// taken for a stray; the ids of the requests that ended are a bounded
	// memory, endedOrder the oldest first, issuedKept of them at most. Each id has
	// the producer it was asked for.
	issuedMu sync.Mutex
	issued   map[int]int
	// inFlight is, by request id, the producer of each request in flight; discardQueued
	// is, by request id, the sessions whose report of dropped messages has been queued:
	// one per session and request, kept until the id is forgotten or asked for again.
	inFlight      map[int]int
	discardQueued map[int]map[uuid.UUID]struct{}
	endedOrder    []int
	issuedKept    int
	strayTold     atomic.Bool

	shutdown     chan struct{}
	shutdownOnce sync.Once
	done         chan struct{}
	// closing is the same as closed, read without the queue's lock.
	closing atomic.Bool
	// closeBy is the deadline of the close, by the wall clock: what the actor
	// spends on the facts queued when it closes ends there, or at finishWait.
	closeBy    atomic.Pointer[time.Time]
	finishWait time.Duration
	// now is the clock the drain at the close counts its deadline by (time.Now; tests
	// set another).
	now       func() time.Time
	tickEvery time.Duration
	// detached tracks the REST requests' goroutines. Adds happen on the actor's
	// goroutine only, so the join after it exits never races an Add.
	detached sync.WaitGroup

	// snapshotCancels and eventCancels stop a request that is superseded or has
	// ended. The actor's goroutine only.
	snapshotCancels map[int]context.CancelFunc
	eventCancels    map[int]context.CancelFunc
	// snapshotByRequest holds the cancel of each snapshot request in flight, by
	// request id, under issuedMu: the machine giving a request up (requestEnded)
	// ends its REST call, which may be waiting to retry after a Retry-After and
	// must not send again for a request nothing tracks.
	snapshotByRequest map[int]*snapshotCall

	statusMu sync.RWMutex
	statuses map[int]*producerStatusImpl

	counters actorCounters
	// failures bounds the log line of a fact the actor failed on.
	failures *log.Throttle

	// beforeHandle, when set, runs inside the handling of each fact, with the
	// fact. Tests only.
	beforeHandle atomic.Pointer[func(fact)]
	// beforeSample, when set, runs before each take from the samples, after the
	// look at the essential queue. Tests only; set before the actor runs.
	beforeSample func()
	// beforeCommand is beforeSample for the commands.
	beforeCommand func()
	// beforeEssential is the same before each take from the essential queue.
	beforeEssential func()
	// afterEssentialCheck runs in the ordinary drain between its look at the close
	// and its take from the essential queue. Tests only; set before the actor runs.
	afterEssentialCheck func()
}

// setBeforeHandle sets what runs inside the handling of each fact. Tests only.
func (a *recoveryActor) setBeforeHandle(fn func(fact)) { a.beforeHandle.Store(&fn) }

// actorCounters count what happened, for logs and tests.
type actorCounters struct {
	samplesDropped    atomic.Uint64
	commandsRefused   atomic.Uint64
	factsFailed       atomic.Uint64
	strayCompletions  atomic.Uint64
	unhandledAtClose  atomic.Uint64
	factsHandledTotal atomic.Uint64
	// alivesRefused counts the alives of the alive channel that show no producer's
	// clock (farClocks.clock).
	alivesRefused atomic.Uint64
}

const (
	// tickPeriod is how often the actor looks at the clock at least.
	tickPeriod = time.Second
	// sampleCapacity and commandCapacity bound the lesser queues.
	sampleCapacity  = 10_000
	commandCapacity = 10_000
	// samplesPerTurn and commandsPerTurn bound what the actor takes from a lesser
	// queue before it looks at the clock and the other queues again.
	samplesPerTurn  = 1_000
	commandsPerTurn = 1_000
	// issuedKept is how many ids of requests that ended the actor remembers, for
	// a snapshot_complete that is late. The ids of the requests in flight are
	// kept for as long as they are, and are not counted.
	issuedKept = 10_000
	// finishWait is how long the actor waits for the next essential fact queued when it
	// closes to be handled: the deadline of the drain moves on with each fact handled.
	finishWait = 2 * time.Second
)

// maxPendingEventRecoveries bounds the event recoveries pending per producer:
// generous for a burst of requests after an outage, small enough that a caller
// flooding distinct events against a slow recovery API cannot grow handles,
// goroutines and map entries until the maximum recovery time. Identical requests
// (event and kind) coalesce onto one handle and take no extra slot.
const maxPendingEventRecoveries = 128

// ErrTooManyPendingEventRecoveries is returned by RecoverEventOdds /
// RecoverEventStateful when the producer already has
// maxPendingEventRecoveries recoveries awaiting snapshot_complete.
// Retryable once earlier recoveries complete or time out.
var ErrTooManyPendingEventRecoveries = errors.New("recovery: too many pending event recoveries for producer")

// errCommandsFull is why an event recovery is refused when the actor's queue of
// requests has no room: the call fails at once, and can be retried.
var errCommandsFull error = queueFullError{}

// queueFullError is errCommandsFull: its own text, since the queue is the actor's and
// no producer's cap, and it matches ErrTooManyPendingEventRecoveries inside the module
// (both are refusals that are retried once there is room).
type queueFullError struct{}

func (queueFullError) Error() string {
	return "recovery: the request queue of the recovery actor is full; the request was not accepted, retry it"
}

func (queueFullError) Is(target error) bool { return target == ErrTooManyPendingEventRecoveries }

// actorManagerOps is the narrow surface the actor needs back into the
// Manager. Limiting it makes the dependency explicit and keeps test
// doubles simple.
type actorManagerOps interface {
	registerHandle(*Handle)
	completeHandle(requestID int, status types.RecoveryRequestStatus, err error) *Handle
	LookupHandle(requestID int) (*Handle, bool)
	nextRequestID() int
	emitRecoveryMessage(types.RecoveryMessage)
	// emitRequestEnd tells the end of a recovery to the sessions that awaited it.
	emitRequestEnd(RequestEnd)
	// processingSince is the sessions with a message of the client in processing
	// now, and since when, on the monotonic clock.
	processingSince() map[uuid.UUID]time.Duration
	// gcHandles forgets the handles that ended long enough ago.
	gcHandles(now Stamp)
	// resetterOf is the handle a session registered to reset its channel
	// through, nil for none.
	resetterOf(session uuid.UUID) Resetter
}

// newRecoveryActor builds the actor and its machine, over the producers the
// catalog has now. It runs nothing: run and start do.
func newRecoveryActor(
	ctx context.Context,
	cfg config.Config,
	apiClient *api.Client,
	pm *producer.Manager,
	mgr actorManagerOps,
	logger *log.Logger,
	clock Clock,
	producers []types.Producer,
	initialSnapshotTime time.Duration,
) *recoveryActor {
	if clock == nil {
		clock = SystemClock()
	}
	a := &recoveryActor{
		cfg:             cfg,
		api:             apiClient,
		pm:              pm,
		mgr:             mgr,
		logger:          logger,
		clock:           clock,
		ctx:             ctx,
		wake:            make(chan struct{}, 1),
		commands:        make(chan *recoverEventCommand, commandCapacity),
		samples:         make(chan fact, sampleCapacity),
		openAlives:      make(map[int]*factAlives),
		clockOnly:       make(map[int][]aliveSeen),
		issued:          make(map[int]int),
		inFlight:        make(map[int]int),
		discardQueued:   make(map[int]map[uuid.UUID]struct{}),
		issuedKept:      issuedKept,
		shutdown:        make(chan struct{}),
		done:            make(chan struct{}),
		finishWait:      finishWait,
		now:             time.Now,
		tickEvery:       tickPeriod,
		snapshotCancels: make(map[int]context.CancelFunc),
		eventCancels:    make(map[int]context.CancelFunc),

		snapshotByRequest: make(map[int]*snapshotCall),
		statuses:          make(map[int]*producerStatusImpl),
		failures:          log.NewThrottle(time.Minute, nil),
	}
	a.catalog = newActorCatalog(a, producers)
	a.machine = newMachine(a.catalog, settingsOf(cfg, initialSnapshotTime), a, clock, logger, mgr.nextRequestID)
	return a
}

// The safety net's settings for a configuration that does not carry them.
const (
	defaultStaleMessageLimit  = 2 * time.Minute
	defaultStaleMessageWindow = time.Minute
)

// settingsOf is the client's settings the recovery rules use. The deadline for a
// snapshot_complete is never above the maximum recovery time, which it
// subdivides.
func settingsOf(cfg config.Config, initialSnapshotTime time.Duration) recoverySettings {
	timeout := cfg.SnapshotCompleteDeadline()
	if maxTime := cfg.MaxRecoveryExecution(); maxTime > 0 && (timeout <= 0 || timeout > maxTime) {
		timeout = maxTime
	}
	limit, window := defaultStaleMessageLimit, defaultStaleMessageWindow
	if stale, ok := cfg.(config.StaleMessages); ok {
		limit, window = stale.StaleMessageLimit(), stale.StaleMessageWindow()
	}
	return recoverySettings{
		staleLimit:              limit,
		staleWindow:             window,
		maxInactivity:           cfg.MaxInactivity(),
		maxRecoveryTime:         cfg.MaxRecoveryExecution(),
		snapshotCompleteTimeout: timeout,
		initialSnapshot:         initialSnapshotTime,
		nodeID:                  cfg.SdkNodeID(),
	}
}

// ---- posting

// postEssential queues a fact that is never dropped, and nudges the actor; false
// when the actor has closed, which is the only reason one is refused.
func (a *recoveryActor) postEssential(f fact) bool {
	a.essentialMu.Lock()
	if a.closed {
		a.essentialMu.Unlock()
		return false
	}
	a.essential = append(a.essential, f)
	a.otherSeq++
	a.essentialMu.Unlock()
	a.signal()
	return true
}

// postSample queues a sample, never waiting; one with no room is dropped and
// counted.
func (a *recoveryActor) postSample(f fact) {
	if a.closing.Load() {
		return
	}
	select {
	case a.samples <- f:
		a.signal()
	default:
		n := a.counters.samplesDropped.Add(1)
		// the first, then one in a thousand: a full queue is a wedged actor
		if n == 1 || n%1000 == 0 {
			a.logger.Warnf("The recovery actor's sample queue is full; %d dropped so far", n)
		}
	}
}

// postCommand queues an event recovery request, never waiting. A nil error says
// the actor will answer on the command's reply, or fail it at the close.
func (a *recoveryActor) postCommand(ctx context.Context, c *recoverEventCommand) error {
	// Fast-fail on an already-cancelled ctx before admission: a cancelled ctx
	// racing a free slot must not start a recovery the caller is told did not
	// happen.
	if err := ctx.Err(); err != nil {
		return err
	}
	a.essentialMu.Lock()
	defer a.essentialMu.Unlock()
	if a.closed {
		return ErrManagerClosed
	}
	select {
	case a.commands <- c:
		a.signal()
		return nil
	default:
		a.counters.commandsRefused.Add(1)
		return errCommandsFull
	}
}

// signal nudges the actor's goroutine; a nudge already pending is enough.
func (a *recoveryActor) signal() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// isClosed reports whether the actor has closed.
func (a *recoveryActor) isClosed() bool { return a.closing.Load() }

// ---- the facts of the feed, as the manager gets them

// start posts the opening of the feed.
func (a *recoveryActor) start() { a.postEssential(factStart{}) }

// onAlive posts an alive of the SDK's alive channel, never dropped. An alive joins
// the fact its producer's earlier alives wait in as long as no essential fact other
// than an alive was posted after that fact, so a flood of alives costs one fact per
// producer; an essential fact that is not an alive ends the sharing, so no alive is
// ever handled before such a fact posted before it. The alives of one producer keep
// their order; the alives of different producers, which touch no common state, may
// be handled in another order than they were posted.
//
// An alive that shows no producer's clock (farClocks.clock) is refused here, counted and
// logged: as the producer's clock it would put the producer's now that far back, and
// joined in a slot as its latest it would take the place of an alive the machine needs.
// The machine takes the alives handed over for clocks.
func (a *recoveryActor) onAlive(producerID int, generatedAt time.Time, received Stamp, subscribed bool, epoch uint64) {
	a.joinAlive(producerID, aliveSeen{generatedAt: generatedAt, received: received, subscribed: subscribed, epoch: epoch})
}

// onAliveClock posts an alive of the SDK's alive channel that the session received while
// the client had the producer disabled, and dropped: the producer's clock runs whatever the
// client's state of it, so the alive tells its offset (machine.offsetSeen), and nothing of the
// producer's status. It joins its producer's slot as onAlive's alives do, refused as they are,
// and takes no place among the alives the machine is given.
func (a *recoveryActor) onAliveClock(producerID int, generatedAt time.Time, received Stamp) {
	a.joinAlive(producerID, aliveSeen{generatedAt: generatedAt, received: received, clockOnly: true})
}

// joinAlive is onAlive and onAliveClock: the alive joins its producer's slot, or one is
// posted for it.
func (a *recoveryActor) joinAlive(producerID int, alive aliveSeen) {
	generatedAt, received := alive.generatedAt, alive.received
	if !a.far.clock(producerID, generatedAt, received) {
		n := a.counters.alivesRefused.Add(1)
		// the first, then one in a thousand: a producer whose clock is off sends one every few seconds
		if n == 1 || n%1000 == 0 {
			a.logger.WithField("producer_id", producerID).Warnf(
				"An alive stamped %s, received at %s, shows no producer's clock and is ignored; %d so far",
				generatedAt.UTC().Format(time.RFC3339Nano), received.wall.UTC().Format(time.RFC3339Nano), n)
		}
		return
	}
	a.essentialMu.Lock()
	if a.closed {
		a.essentialMu.Unlock()
		return
	}
	if alive.clockOnly {
		list := a.clockOnly[producerID]
		list = append(list, alive)
		if len(list) > maxRecentOffsets {
			list = slices.Delete(list, 0, len(list)-maxRecentOffsets)
		}
		a.clockOnly[producerID] = list
	}
	if open := a.openAlives[producerID]; open != nil && !open.taken && open.after == a.otherSeq {
		open.slot.add(alive)
		a.essentialMu.Unlock()
		return
	}
	f := &factAlives{producer: producerID, after: a.otherSeq}
	f.slot.add(alive)
	a.openAlives[producerID] = f
	a.essential = append(a.essential, f)
	a.essentialMu.Unlock()
	a.signal()
}

// onDiscarded posts that a session dropped, for a producer the client has disabled, a
// message of a recovery or its snapshot_complete. A request this feed never asked for, or
// one it has forgotten, or one of another producer, is of no concern: the report is dropped
// here and never queued, and so is a second one of the same session for the same request.
// A request that has ended is still of concern: the session may have dropped the delivery
// before the machine ended the request, and the machine still remembers which sessions it
// did not reach. The actor keeps the requests in flight under its own lock,
// so the machine is not touched from this goroutine. ErrManagerClosed says it was not
// taken in.
func (a *recoveryActor) onDiscarded(session uuid.UUID, producerID, requestID int) error {
	if a.isClosed() {
		return ErrManagerClosed
	}
	if !a.admitDiscard(session, producerID, requestID) {
		return nil
	}
	if !a.postEssential(factDiscarded{session: session, producer: producerID, requestID: requestID}) {
		return ErrManagerClosed
	}
	return nil
}

// onSnapshotComplete posts a snapshot_complete a session took. A nil error says
// it was taken in, or is of a request this feed never asked for, which completes
// nothing; the delivery may be acked either way. ErrManagerClosed says it was
// not: the delivery must stay unacked for the broker to redeliver. awaitsSettlement says the
// request is one in flight, whose recovery waits for the session's settlement through it.
func (a *recoveryActor) onSnapshotComplete(session uuid.UUID, producerID, requestID int, taken Stamp) (awaitsSettlement bool, err error) {
	if a.isClosed() {
		return false, ErrManagerClosed
	}
	if !a.wasIssued(producerID, requestID) {
		// not a completion of this feed's, but the session took it: its take may end the
		// time of a replayed message before it (another client's replay), a sample like any
		a.postSample(factForeignMarker{session: session, taken: taken})
		n := a.counters.strayCompletions.Add(1)
		a.logger.Debugf("A snapshot complete of request %d, which this feed did not ask for, is dropped, %d so far", requestID, n)
		if a.strayTold.CompareAndSwap(false, true) {
			a.logger.Infof("A snapshot complete of request %d arrived which this feed did not ask for: another instance "+
				"asked for it, and the broker routes it here too. Give each instance its own node id. "+
				"They are dropped and counted, and logged at debug", requestID)
		}
		return false, nil
	}
	if !a.postEssential(factSnapshotComplete{session: session, producer: producerID, requestID: requestID, taken: taken}) {
		return false, ErrManagerClosed
	}
	return a.isInFlight(producerID, requestID), nil
}

// onMarkerSettled posts that a session has settled through the snapshot_complete it took
// of a request. A request this feed did not ask for has nothing to settle. A non-nil
// error says the manager is closed.
func (a *recoveryActor) onMarkerSettled(session uuid.UUID, producerID, requestID int) error {
	if a.isClosed() {
		return ErrManagerClosed
	}
	if !a.wasIssued(producerID, requestID) {
		return nil
	}
	if !a.postEssential(factMarkerSettled{session: session, producer: producerID, requestID: requestID}) {
		return ErrManagerClosed
	}
	return nil
}

// barrier waits until the actor has handled every essential fact posted before the call, the
// ends of recoveries those told included (they are handed to the end handler on the actor's
// goroutine). It returns ErrManagerClosed when the actor is closed, or ctx's error.
func (a *recoveryActor) barrier(ctx context.Context) error {
	f := factSync{done: make(chan struct{})}
	if !a.postEssential(f) {
		return ErrManagerClosed
	}
	select {
	case <-f.done:
		return nil
	case <-a.done:
		return ErrManagerClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// remember notes a request id the actor asked for. It is kept until the request
// ends, and then as long as it is among the last issuedKept that ended.
func (a *recoveryActor) remember(requestID, producerID int) {
	a.issuedMu.Lock()
	defer a.issuedMu.Unlock()
	a.issued[requestID] = producerID
	a.inFlight[requestID] = producerID
	// an id asked for again is a new request: the reports of the old one are no concern of it
	delete(a.discardQueued, requestID)
}

// requestEnded says the request is no longer in flight: its id moves to the
// bounded memory of ended ones, and the oldest of those is forgotten past
// issuedKept. An id that was never remembered is ignored.
func (a *recoveryActor) requestEnded(requestID int) {
	a.issuedMu.Lock()
	call := a.snapshotByRequest[requestID]
	delete(a.snapshotByRequest, requestID)
	a.issuedMu.Unlock()
	if call != nil {
		// a request given up does not go on: a retry waiting for the API's
		// Retry-After ends, and never sends the old request
		call.cancel()
	}
	a.issuedMu.Lock()
	defer a.issuedMu.Unlock()
	if _, ok := a.inFlight[requestID]; !ok {
		return
	}
	delete(a.inFlight, requestID)
	a.endedOrder = append(a.endedOrder, requestID)
	for len(a.endedOrder) > a.issuedKept {
		oldest := a.endedOrder[0]
		a.endedOrder = a.endedOrder[1:]
		// the machine asks for an id again only once it has forgotten it, so the
		// id may be in flight again by now: that one stays
		if _, live := a.inFlight[oldest]; !live {
			delete(a.issued, oldest)
			delete(a.discardQueued, oldest)
		}
	}
}

// admitDiscard reports whether a report that the session dropped messages of the request
// for the producer is to be queued: the actor must have asked for the request, of that
// producer, and remember it, in flight or ended, and the session's report of it must not
// have been queued already. What the report says is said once.
func (a *recoveryActor) admitDiscard(session uuid.UUID, producerID, requestID int) bool {
	a.issuedMu.Lock()
	defer a.issuedMu.Unlock()
	if p, ok := a.issued[requestID]; !ok || p != producerID {
		return false
	}
	told := a.discardQueued[requestID]
	if _, dup := told[session]; dup {
		return false
	}
	if told == nil {
		told = make(map[uuid.UUID]struct{})
		a.discardQueued[requestID] = told
	}
	told[session] = struct{}{}
	return true
}

// isInFlight reports whether the request is one in flight for the producer: the id alone
// is not enough, another client's marker may carry it.
func (a *recoveryActor) isInFlight(producerID, requestID int) bool {
	a.issuedMu.Lock()
	defer a.issuedMu.Unlock()
	p, ok := a.inFlight[requestID]
	return ok && p == producerID
}

// wasIssued reports whether the actor asked for the request, of that producer, and still
// remembers it.
func (a *recoveryActor) wasIssued(producerID, requestID int) bool {
	a.issuedMu.Lock()
	defer a.issuedMu.Unlock()
	p, ok := a.issued[requestID]
	return ok && p == producerID
}

// ---- the loop

// run is the actor's goroutine.
func (a *recoveryActor) run() {
	defer close(a.done)
	ticker := time.NewTicker(a.tickEvery)
	defer ticker.Stop()
	for {
		// a close takes precedence over whatever else is ready
		select {
		case <-a.shutdown:
			a.finish()
			return
		default:
		}
		select {
		case <-a.shutdown:
			a.finish()
			return
		case <-a.wake:
		case <-ticker.C:
			a.tickTurn()
		}
		a.drain()
	}
}

// tickTurn is the actor's turn at a tick of its clock. The essential facts already queued
// when the tick fired are handled first: they happened before it, and a deadline must not be
// judged without them (a recovery timed out whose report of dropped messages was waiting,
// say, would tell the producer up and count a failure). Only those: a fact posted while they
// are handled waits for the drain after the tick, so a stream of them cannot hold the tick
// back. The tick waits for at most the facts queued when it fired, which the drain after it
// would have handled at once anyway. A close signalled meanwhile stops that drain, and the
// tick is not handled: the facts left are the close's, and no deadline is judged without them.
//
// The samples already queued are handled next, before the look at the clock: a late one that
// is queued must not let a delay recovery go out into the backlog it shows. They yield to an
// essential fact as everywhere, so none is handled before one posted earlier and none when an
// essential fact waits, and a turn bounds them, so a flood of samples cannot hold the tick
// back. A sample posted after this look at the queue is the machine's to meet after the tick.
func (a *recoveryActor) tickTurn() {
	a.drainEssentialUpTo(a.essentialQueued())
	if a.stopping() {
		return
	}
	a.drainSamples()
	if a.stopping() {
		return
	}
	a.handle(factTick{})
}

// essentialQueued is how many essential facts are queued now.
func (a *recoveryActor) essentialQueued() int {
	a.essentialMu.Lock()
	defer a.essentialMu.Unlock()
	return len(a.essential)
}

// drain takes what is queued, the essential facts first, then the commands, then
// the samples; a lesser queue gives up its turn as soon as an essential fact
// waits. A queue not emptied within its turn nudges the actor again, so the
// clock is looked at between the turns.
func (a *recoveryActor) drain() {
	a.drainEssential()
	more := a.drainCommands()
	more = a.drainSamples() || more
	if more || a.hasEssential() {
		a.signal()
	}
}

// takeEssential takes the next essential fact for the ordinary drain; none once
// the close is signalled, the check and the take being one hold of the lock.
func (a *recoveryActor) takeEssential() (fact, bool) {
	a.essentialMu.Lock()
	defer a.essentialMu.Unlock()
	if a.stopRequested || len(a.essential) == 0 {
		return nil, false
	}
	f := a.essential[0]
	if alives, ok := f.(*factAlives); ok {
		alives.taken = true
	}
	a.essential[0] = nil
	a.essential = a.essential[1:]
	if len(a.essential) == 0 {
		a.essential = nil
	}
	return f, true
}

func (a *recoveryActor) hasEssential() bool {
	a.essentialMu.Lock()
	defer a.essentialMu.Unlock()
	return len(a.essential) > 0
}

// signalStop signals the close: the flag and the close of shutdown are one hold
// of the lock, so no ordinary take follows the flag, and the channel is closed
// whenever the flag is seen.
func (a *recoveryActor) signalStop() {
	a.essentialMu.Lock()
	defer a.essentialMu.Unlock()
	a.stopRequested = true
	a.shutdownOnce.Do(func() { close(a.shutdown) })
}

// stopping reports whether the close has been signalled. Only an early exit for
// the drains of the commands and the samples: what the essential queue yields
// rests on the flag takeEssential reads.
func (a *recoveryActor) stopping() bool {
	select {
	case <-a.shutdown:
		return true
	default:
		return false
	}
}

// drainEssential handles the essential facts queued, until the close is
// signalled: what is left then is the close's to handle, once the machine knows
// the feed is closing. A session's closure handled before that would take the
// slowest session out and move a resume point forward, which the close cannot
// take back.
func (a *recoveryActor) drainEssential() {
	a.drainEssentialUpTo(-1)
}

// drainEssentialUpTo is drainEssential for at most limit facts, every one for a limit
// below zero.
func (a *recoveryActor) drainEssentialUpTo(limit int) {
	for n := 0; limit < 0 || n < limit; n++ {
		if a.beforeEssential != nil {
			a.beforeEssential()
		}
		if a.stopping() {
			return
		}
		if a.afterEssentialCheck != nil {
			a.afterEssentialCheck()
		}
		f, ok := a.takeEssential()
		if !ok {
			return
		}
		a.handle(f)
	}
}

// drainCommands takes up to commandsPerTurn requests, yielding to the essential
// facts; it reports whether it stopped with more waiting. Once the close is
// signalled it takes no more: the close refuses what is queued.
func (a *recoveryActor) drainCommands() bool {
	for n := 0; n < commandsPerTurn; n++ {
		if a.stopping() {
			return false
		}
		if a.hasEssential() {
			return true
		}
		if a.beforeCommand != nil {
			a.beforeCommand()
		}
		select {
		case c := <-a.commands:
			// what was posted before this request is handled before it
			a.drainEssential()
			if a.stopping() {
				// the facts before it are the close's now, so it is refused, as the
				// ones still queued are
				c.reply <- recoverEventReply{err: ErrManagerClosed}
				return false
			}
			a.handle(c)
		default:
			return false
		}
	}
	return len(a.commands) > 0
}

// drainSamples is drainCommands for the samples. The essential queue is looked at
// after a sample is taken, not only before: whoever posted an essential fact and
// then this sample put the essential fact in first, so once the sample is taken,
// that fact is there to see. A sample from a new channel cannot move a
// checkpoint before the loss of the old one is known.
func (a *recoveryActor) drainSamples() bool {
	for n := 0; n < samplesPerTurn; n++ {
		if a.stopping() {
			return false
		}
		if a.hasEssential() {
			return true
		}
		if a.beforeSample != nil {
			a.beforeSample()
		}
		select {
		case f := <-a.samples:
			a.drainEssential()
			if a.stopping() {
				// the close's, as the samples still queued are
				a.takenAtClose = append(a.takenAtClose, f)
				return false
			}
			a.handle(f)
		default:
			return false
		}
	}
	return len(a.samples) > 0
}

// handle takes one fact to the end, and publishes the resume points it moved,
// even those of a fact that failed part way. A fact that fails, even with a panic,
// is counted and logged, and the actor goes on: one bad fact must not end the
// recovery of every producer.
func (a *recoveryActor) handle(f fact) {
	a.counters.factsHandledTotal.Add(1)
	defer a.publishResumePoints(f)
	defer func() {
		if r := recover(); r != nil {
			a.failed(f, r)
		}
	}()
	if hook := a.beforeHandle.Load(); hook != nil {
		(*hook)(f)
	}
	m := a.machine
	if _, alives := f.(*factAlives); !alives {
		a.tellClockOnly()
	}
	switch f := f.(type) {
	case factOpened:
		m.sessionOpening(f.session, f.interest, f.at, f.registered)
	case factClosed:
		m.sessionClosed(f.session)
	case factStart:
		for _, p := range a.catalog.producers() {
			// every producer starts down, whatever an earlier feed left in the producer manager
			if err := a.pm.SetProducerDown(p.ID(), true); err != nil {
				a.logger.WithError(err).WithField("producer_id", p.ID()).Error("recovery: set producer down at start")
			}
		}
		m.start()
		// the transport reports no connection of its own: a session's queue is
		// bound or lost, and each says so
		m.connectionUp()
	case *factAlives:
		a.takeAlives(f)
	case factProcessed:
		m.processed(f.session, f.gen, f.producer, f.generatedAt, m.markOf(f.producer, f.generatedAt, f.taken), f.taken, f.requestID)
	case factForeignMarker:
		m.foreignMarker(f.session, f.taken)
	case factSessionAlive:
		m.sessionAlive(f.session, f.gen, f.producer, f.generatedAt, m.markOf(f.producer, f.generatedAt, f.taken), f.taken, f.subscribed, f.held)
	case factSnapshotComplete:
		m.snapshotComplete(f.session, f.producer, f.requestID, f.taken)
	case factMarkerSettled:
		m.markerSettled(f.session, f.producer, f.requestID)
	case factSync:
		close(f.done)
	case factDiscarded:
		m.recoveryDiscarded(f.session, f.producer, f.requestID)
	case factChannelLost:
		m.channelLost(f.session, f.gen)
	case factChannelReopened:
		m.channelReopened(f.session, f.gen)
	case factResetDone:
		m.resetDone(f.session, f.number, f.replaced, f.ended, f.gen)
	case factAnswered:
		m.answeredAt(f.requestID, f.err, f.at.mono)
	case factRewind:
		switch {
		case f.to.IsZero():
			// the zero time does nothing: what was set before stays the seed
		case !m.started:
			// before the feed starts the last start the client set is the seed
			a.catalog.seeds[f.producer] = f.to
		default:
			m.rewind(f.producer, f.to, f.at)
		}
	case *recoverEventCommand:
		a.recoverEvent(f)
	case factTick:
		m.processing(a.mgr.processingSince())
		m.tick()
		a.mgr.gcHandles(a.clock.Now())
	}
}

// tellClockOnly hands the machine the offsets of the alives of the disabled time that wait
// in a fact queued after the one being handled, ahead of it. Such an alive tells the producer's
// clock alone, which runs whatever the client's state of the producer, so it has no place to
// keep among the facts: a fact queued before it, a tick say, that finds the producer enabled
// again asks for the recovery of the disabled time, and the window the stateful recovery is
// clamped to is read on the offsets the machine has, which must include the alive's, or an
// alive stamped ahead that came before it would move the window's start past the producer's
// clock. Told again with its own fact, an offset is kept once (recentOffsets).
func (a *recoveryActor) tellClockOnly() {
	a.essentialMu.Lock()
	if len(a.clockOnly) == 0 {
		a.essentialMu.Unlock()
		return
	}
	waiting := a.clockOnly
	a.clockOnly = make(map[int][]aliveSeen)
	a.essentialMu.Unlock()
	for producer, alives := range waiting {
		for _, alive := range alives {
			a.machine.offsetSeen(producer, alive.generatedAt, alive.received)
		}
	}
}

// takeAlives hands the machine the alives of the fact: first the clock each of them
// showed, then the alives the machine needs.
func (a *recoveryActor) takeAlives(f *factAlives) {
	for _, alive := range f.slot.clocks {
		if alive.clockOnly {
			a.machine.offsetSeen(f.producer, alive.generatedAt, alive.received)
			continue
		}
		a.machine.clockSeen(f.producer, alive.generatedAt, alive.received)
	}
	for _, alive := range f.slot.inOrder() {
		a.machine.aliveOfEpoch(f.producer, alive.generatedAt, aliveMark(alive.generatedAt, alive.received), alive.received, alive.subscribed, alive.epoch)
	}
}

// recoverEvent asks the machine for one event recovery and answers the caller
// with its handle: registered before the answer, so whatever the recovery ends
// by finds it. The answer for a request already in flight is that one's handle.
func (a *recoveryActor) recoverEvent(c *recoverEventCommand) {
	id, err := a.machine.recoverEvent(c.producerID, c.eventID, c.stateful)
	if err != nil {
		if errors.Is(err, errFeedClosing) {
			err = ErrManagerClosed
		}
		c.reply <- recoverEventReply{err: err}
		return
	}
	h, ok := a.mgr.LookupHandle(id)
	if !ok {
		h = NewHandle(id, c.producerID, c.eventID, a.clock.Now().wall)
		a.mgr.registerHandle(h)
	}
	c.reply <- recoverEventReply{handle: h}
}

// failed counts a fact the actor failed on.
func (a *recoveryActor) failed(f fact, why any) {
	a.counters.factsFailed.Add(1)
	l := a.logger.WithField("fact", fmt.Sprintf("%T", f))
	if suppressed, ok := a.failures.Allow(); ok {
		if suppressed > 0 {
			l = l.WithField("suppressed", suppressed)
		}
		l.Errorf("recovery: the actor failed on a fact and goes on with the next: %v", why)
		return
	}
	l.Debugf("recovery: the actor failed on a fact and goes on with the next: %v", why)
}

// publishResumePoints publishes the points the fact moved.
func (a *recoveryActor) publishResumePoints(f fact) {
	defer func() {
		if r := recover(); r != nil {
			a.failed(f, r)
		}
	}()
	a.machine.publishResumePoints()
}

// ---- the end

// finish is the actor's end, on its goroutine: the machine is told the feed is
// closing, the essential facts queued when the close came are handled and the
// resume points they move published (a session's close among them moves none
// forward; one of them can open a gap that takes a point back, and the client
// reads the point at shutdown to resume from), within finishWait and the
// close's deadline. The lanes that have turned quiet are looked at as the close begins and
// again after each fact handled (machine.quietLanesAtClose). What is left takes the points
// back to where it could have taken them at the furthest: a start the client set, an
// alive's mark and where a lane it makes quiet was late from, and where a queue's loss would
// open its lanes' gaps. The requests nobody has answered yet are refused, the machine is
// closed, and nothing posted after is taken.
//
// A sample that meets a stale clock offset of its producer is read again after each fact
// handled, a fresh alive among them (rereadStaleSamplesAtClose): the first fresh alive judges
// it, as a later, delayed one would make a late sample look on time. What stays stale is judged
// by the closure of its session (readStaleSamplesBeforeClosure) or by the end
// (judgeStaleSamplesAtEnd).
//
// Every way out of the close passes the looks: with all the facts handled, the last look
// follows the last fact; with facts left, the ones handled were each followed by one, and an
// alive left takes the point back as handling it and the look after it would have; with the
// deadline past before the first, the look at the start is the one.
func (a *recoveryActor) finish() {
	a.essentialMu.Lock()
	a.closed = true
	pending := a.essential
	a.essential = nil
	a.essentialMu.Unlock()
	a.closing.Store(true)

	a.machine.beginClosing()
	// the enable epochs first: a SetProducerEnabled since the last tick is read as the tick
	// reads it, so that the facts below are handled with the disabled period it opened
	a.guard(a.machine.reconcileEnabling)
	// the samples are read first only so that a session's closure among the essential facts
	// below does not take its lane, and with it the checkpoint a late sample of it would take the
	// point back to, before they are looked at. The running loop handles the essential facts
	// before the samples, so a sample is judged after the alives queued ahead of it have moved
	// the producer's clock: each sample is read again after every fact handled that moved an
	// offset (rereadStaleSamplesAtClose), as the running machine would have judged it after them
	a.readSamplesAtClose()
	if left := a.finishEssential(pending); len(left) > 0 {
		a.counters.unhandledAtClose.Add(1)
		backTo := make(map[int]time.Time)
		earliest := func(producer int, at time.Time) {
			if cur, set := backTo[producer]; !set || at.Before(cur) {
				backTo[producer] = at
			}
		}
		for _, f := range left {
			switch f := f.(type) {
			case factRewind:
				// the start the client set is the one thing the machine cannot guess
				if !f.to.IsZero() {
					earliest(f.producer, f.to)
				}
			case *factAlives:
				for _, alive := range f.slot.inOrder() {
					earliest(f.producer, aliveMark(alive.generatedAt, alive.received))
					a.machine.quietStartsWithAlive(f.producer, alive.received.mono, earliest)
				}
			case factChannelLost:
				a.lossStartsOf(f.session, earliest)
			case factResetDone:
				if f.replaced {
					a.lossStartsOf(f.session, earliest)
				}
			}
		}
		a.guard(func() {
			a.machine.unhandledAtClose(backTo)
			a.machine.publishResumePoints()
		})
	}
	a.closeMachine()
}

// lossStartsOf tells earliest where a loss of the session's queue would open each of its
// lanes' gaps (machine.lossStart): a loss left unhandled at the close takes the point back
// there, as handling it would, before the published point and the last subscribed alive
// when a completion has moved the checkpoint past a delivery not reported yet.
func (a *recoveryActor) lossStartsOf(session uuid.UUID, earliest func(int, time.Time)) {
	s := a.machine.session(session)
	if s == nil {
		return
	}
	for _, l := range s.lanes {
		earliest(l.producer, a.machine.lossStart(s, l))
	}
}

// finishEssential handles the queued essential facts, each followed by a look at the lanes
// that have turned quiet, whose points are published before the next fact can close their
// session; it returns the ones it did not get to. The deadline is progress-based: finishWait
// from the start and from each fact handled, never past the close's deadline (closeBy), so a
// long queue that keeps being handled is drained whole inside the shared shutdown budget, and
// one that stops being handled is left to the fallback (machine.unhandledAtClose).
func (a *recoveryActor) finishEssential(pending []fact) []fact {
	by := a.closeBy.Load()
	deadline := func() time.Time {
		d := a.now().Add(a.finishWait)
		if by != nil && by.Before(d) {
			return *by
		}
		return d
	}
	until := deadline()
	for i, f := range pending {
		if !a.now().Before(until) {
			return pending[i:]
		}
		if c, ok := f.(factClosed); ok {
			a.readStaleSamplesBeforeClosure(c.session)
		}
		a.handle(f)
		pending[i] = nil
		a.rereadStaleSamplesAtClose()
		a.guard(func() {
			a.machine.quietLanesAtClose()
			a.machine.publishResumePoints()
		})
		until = deadline()
	}
	return nil
}

// closeMachine ends the machine: whoever waits for an event recovery is refused,
// the event recoveries in flight have failed, and what is queued is dropped. A sample
// still queued is not handled, but a late one takes the resume point back before what its
// session's queue may have dropped (machine.sampleAtClose): an essential fact handled
// ahead of it, a completion, may have moved the point past that.
func (a *recoveryActor) closeMachine() {
	for len(a.commands) > 0 {
		(<-a.commands).reply <- recoverEventReply{err: ErrManagerClosed}
	}
	a.readSamplesAtClose()
	a.judgeStaleSamplesAtEnd()
	a.essentialMu.Lock()
	clear(a.openAlives)
	a.essentialMu.Unlock()
	// everything the actor was given is handled or judged: the last point is the one the
	// machine would ask from over the settled state (machine.settleAtClose)
	a.guard(a.machine.settleAtClose)
	a.guard(a.machine.publishResumePoints)
	a.guard(a.machine.close)
	for _, cancel := range a.snapshotCancels {
		cancel()
	}
	for _, cancel := range a.eventCancels {
		cancel()
	}
}

// readSamplesAtClose reads the samples the actor holds as it closes, the one it took off
// the queue as the close was signalled and those still queued, for a late delivery that
// takes a resume point back (machine.sampleAtClose), and publishes the points.
func (a *recoveryActor) readSamplesAtClose() {
	for _, f := range a.takenAtClose {
		a.readSampleAtClose(f)
	}
	a.takenAtClose = nil
	for len(a.samples) > 0 {
		a.readSampleAtClose(<-a.samples)
	}
	a.offsetsAtLook = a.machine.offsetMoves
	a.guard(a.machine.publishResumePoints)
}

// readSampleAtClose reads a sample for a late delivery, and keeps it for another look when its
// producer's clock offset is stale (machine.sampleAtClose).
func (a *recoveryActor) readSampleAtClose(f fact) {
	a.guard(func() {
		stale, judged := a.machine.sampleAtClose(f)
		switch {
		case stale:
			a.staleAtClose = append(a.staleAtClose, f)
		case judged:
			a.judgedAtClose = append(a.judgedAtClose, f)
		}
	})
}

// rereadStaleSamplesAtClose reads again the samples that met a stale clock offset: a fresh
// alive handled since makes it fresh, and the sample, queued ahead of the alive, is judged by
// it, the first fresh alive after it and not a later, delayed one that the end would judge it
// by (its offset makes a late sample look on time).
func (a *recoveryActor) rereadStaleSamplesAtClose() {
	moved := a.machine.offsetMoves != a.offsetsAtLook
	a.offsetsAtLook = a.machine.offsetMoves
	stale := a.staleAtClose
	a.staleAtClose = nil
	for _, f := range stale {
		a.readSampleAtClose(f)
	}
	if !moved {
		return
	}
	judged := a.judgedAtClose
	a.judgedAtClose = nil
	for _, f := range judged {
		a.readSampleAtClose(f)
	}
}

// sampleSession is the session a sample was taken on.
func sampleSession(f fact) uuid.UUID {
	switch f := f.(type) {
	case factProcessed:
		return f.session
	case factSessionAlive:
		return f.session
	}
	return uuid.Nil
}

// judgeStaleSamplesAtEnd judges the samples that still met a stale clock offset as the actor
// ends: nothing is left to judge them, so each counts as late when the offset is still stale
// (machine.sampleBeforeClosure), erring earlier. The caller publishes the points.
func (a *recoveryActor) judgeStaleSamplesAtEnd() {
	for _, f := range a.staleAtClose {
		a.guard(func() { a.machine.sampleBeforeClosure(f) })
	}
}

// readStaleSamplesBeforeClosure judges the samples of the session that still met a stale
// clock offset as its closure is about to take their lane: a fresh alive queued behind the
// closure cannot judge them any more (machine.sampleBeforeClosure).
func (a *recoveryActor) readStaleSamplesBeforeClosure(session uuid.UUID) {
	var rest []fact
	for _, f := range a.staleAtClose {
		var id uuid.UUID
		switch f := f.(type) {
		case factProcessed:
			id = f.session
		case factSessionAlive:
			id = f.session
		}
		if id != session {
			rest = append(rest, f)
			continue
		}
		a.guard(func() { a.machine.sampleBeforeClosure(f) })
	}
	a.staleAtClose = rest
	// the lane goes with the closure: what was judged on time stays judged
	a.judgedAtClose = slices.DeleteFunc(a.judgedAtClose, func(f fact) bool { return sampleSession(f) == session })
	a.guard(a.machine.publishResumePoints)
}

// guard runs fn, counting a panic as a failed fact instead of ending the actor.
func (a *recoveryActor) guard(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			a.failed(nil, r)
		}
	}()
	fn()
}

// stopBounded signals shutdown and joins the actor's goroutine and its REST
// requests, BOUNDED by ctx; its deadline is also the close's: the facts queued are
// handled until then at most. Reports whether everything actually ended; on false
// the stragglers leak harmlessly until what they wait on unwinds, since the
// manager's lifetime context was cancelled before stop was called.
func (a *recoveryActor) stopBounded(ctx context.Context) bool {
	if deadline, ok := ctx.Deadline(); ok {
		a.closeBy.CompareAndSwap(nil, &deadline)
	}
	a.signalStop()
	select {
	case <-a.done:
	case <-ctx.Done():
		// Completion-first accounting: with both arms ready the select picks
		// uniformly, so an exited actor could be reported as a straggler.
		select {
		case <-a.done:
		default:
			return false
		}
	}
	// Join the REST requests' goroutines too (bounded). The API's in-flight slot
	// is released when the response body closes, before the goroutine's tail, so
	// without this join Close could return while one still runs. Adds happen only
	// on the actor goroutine, which has exited by this point, so this Wait cannot race an Add.
	detachedDone := make(chan struct{})
	go func() {
		a.detached.Wait()
		close(detachedDone)
	}()
	select {
	case <-detachedDone:
		return true
	case <-ctx.Done():
		select {
		case <-detachedDone:
			return true
		default:
			return false
		}
	}
}

// snapshotCall is one snapshot request's REST call: a pointer, so that the
// worker removes its own entry and never one of a later request with the id.
type snapshotCall struct{ cancel context.CancelFunc }
