package recovery

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// The actor's ends towards the world: the catalog the machine reads, and the
// outbox it writes to. Both are called on the actor's goroutine. What takes
// time, the REST requests, runs on goroutines of its own, and its outcome comes
// back as a fact.

// actorCatalog is the machine's view of the producer manager.
type actorCatalog struct {
	a *recoveryActor
	// list is the producers the catalog had when the feed opened, by id.
	list []types.Producer
	// seeds are the recovery starts the client had set when the feed opened, and of
	// a producer learned later when it was first read: what a lane of a producer
	// that has not recovered starts from, whatever the client clears later. Actor
	// goroutine only, after the feed opens.
	seeds map[int]time.Time
}

func newActorCatalog(a *recoveryActor, producers []types.Producer) *actorCatalog {
	list := slices.Clone(producers)
	slices.SortFunc(list, func(x, y types.Producer) int { return x.ID() - y.ID() })
	c := &actorCatalog{a: a, list: list, seeds: make(map[int]time.Time)}
	// what the client set before the feed opened is where a producer that has not
	// recovered starts from, whatever it sets later: read as the feed opens
	for _, p := range list {
		c.recoveryFrom(p.ID())
	}
	return c
}

func (c *actorCatalog) producers() []types.Producer { return slices.Clone(c.list) }

func (c *actorCatalog) producer(id int) (types.Producer, bool) {
	p, err := c.a.pm.GetProducer(c.a.ctx, id)
	if err != nil {
		return nil, false
	}
	return p, true
}

// enabled reports whether the producer is enabled; a catalog that cannot answer
// says it is not, so nothing is asked for what may be switched off.
func (c *actorCatalog) enabled(id int) bool {
	enabled, err := c.a.pm.IsProducerEnabled(c.a.ctx, id)
	if err != nil {
		c.a.logger.WithError(err).WithField("producer_id", id).
			Warn("recovery: the producer's state is unavailable; treating it as disabled")
		return false
	}
	return enabled
}

func (c *actorCatalog) enableEpoch(id int) uint64 {
	_, epoch, err := c.a.pm.ProducerEnableEpoch(c.a.ctx, id)
	if err != nil {
		return unknownEpoch
	}
	return epoch
}

func (c *actorCatalog) enableState(id int) (bool, uint64) {
	enabled, epoch, err := c.a.pm.ProducerEnableEpoch(c.a.ctx, id)
	if err != nil {
		return false, unknownEpoch
	}
	return enabled, epoch
}

// enableReadings reads the enabled state of every producer of the interest, as a session of
// it registers: off the actor's goroutine, from the producer manager only. Every producer of
// the catalog, not only those active when the feed opened: the machine tracks one it learns
// later all the same (known). An entry whose scope the SDK does not know is left out of the
// listing, and the others are read: the machine can track no such producer. A catalog not
// opened yet leaves the readings of the producers active at the open; the machine judges a
// producer it has no reading of by its own reading alone at the open (missedToggle), and from
// where the session registered when it learns the producer later (learnedLate).
func (c *actorCatalog) enableReadings(interest types.MessageInterest) map[int]enableReading {
	list := c.list
	if all, err := c.a.pm.AvailableProducersCached(); err == nil {
		list = slices.Collect(maps.Values(all))
	}
	readings := make(map[int]enableReading, len(list))
	for _, p := range list {
		if interest.IsProducerInScope(p) {
			enabled, epoch := c.enableState(p.ID())
			readings[p.ID()] = enableReading{enabled: enabled, epoch: epoch}
		}
	}
	return readings
}

func (c *actorCatalog) recoveryFrom(id int) time.Time {
	if at, ok := c.seeds[id]; ok {
		return at
	}
	at, err := c.a.pm.RecoveryFromTimestamp(id)
	if err != nil {
		return time.Time{}
	}
	// wall time only, as every time the machine compares (stampOf)
	at = at.Round(0)
	c.seeds[id] = at
	return at
}

// errNotAccepted is the answer of a request the API did not accept, with no
// error of its own.
var errNotAccepted = errors.New("the API did not accept the request")

// answerOf is what a REST worker tells the machine of its request's outcome.
func answerOf(success bool, err error) error {
	switch {
	case err != nil:
		return err
	case !success:
		return errNotAccepted
	}
	return nil
}

// ---- the outbox

// outbox is the machine's outbox: the REST requests run on detached goroutines
// bounded by the actor's lifetime, the status and the resume points go to the
// producer manager, and what the client hears goes to the manager's stream and
// handles.

func (a *recoveryActor) request(r snapshotRequest) {
	a.remember(r.requestID, r.producerID)
	if a.isClosed() {
		return
	}
	// a request superseded by the next one for the producer is not retried beside it
	if cancel := a.snapshotCancels[r.producerID]; cancel != nil {
		cancel()
	}
	ctx, cancel := context.WithCancel(a.ctx)
	a.snapshotCancels[r.producerID] = cancel
	call := &snapshotCall{cancel: cancel}
	a.issuedMu.Lock()
	a.snapshotByRequest[r.requestID] = call
	a.issuedMu.Unlock()
	nodeID := a.cfg.SdkNodeID()
	a.detached.Add(1) // joined (bounded) by stopBounded
	go func() {
		defer a.detached.Done()
		defer cancel()
		defer func() {
			a.issuedMu.Lock()
			if a.snapshotByRequest[r.requestID] == call {
				delete(a.snapshotByRequest, r.requestID)
			}
			a.issuedMu.Unlock()
		}()
		success, err := a.api.PostRecovery(ctx, r.producer, r.requestID, nodeID, r.after)
		a.answer(ctx, r.requestID, success, err)
	}()
}

func (a *recoveryActor) eventRequest(r eventRequest) {
	a.remember(r.requestID, r.producerID)
	if a.isClosed() {
		return
	}
	ctx, cancel := context.WithCancel(a.ctx)
	a.eventCancels[r.requestID] = cancel
	nodeID := a.cfg.SdkNodeID()
	a.detached.Add(1) // joined (bounded) by stopBounded
	go func() {
		defer a.detached.Done()
		defer cancel()
		var (
			success bool
			err     error
		)
		if r.stateful {
			success, err = a.api.PostEventStatefulRecovery(ctx, r.producer, r.eventID, r.requestID, nodeID)
		} else {
			success, err = a.api.PostEventOddsRecovery(ctx, r.producer, r.eventID, r.requestID, nodeID)
		}
		a.answer(ctx, r.requestID, success, err)
	}()
}

// reset hands the session's channel reset to a goroutine of its own: closing a
// channel talks to the broker, which the actor's goroutine never waits for. The
// end of the reset comes back as a fact: from the session's consumer, or from
// here, not replaced, when the session has no consumer to reset. It is not once
// in every case: a consumer that closes or drains during the reset reports gone
// and no done, and a reset that reaches a consumer already gone is reported not
// replaced. That report and the session's close fact can arrive in either order:
// the consumer is marked gone before the hook that posts the close runs, so a
// reset worker may post its report first. A reader must not rely on one report
// per reset, nor on an order against the close.
func (a *recoveryActor) reset(session uuid.UUID, number uint64) {
	if a.isClosed() || a.stopping() {
		// the close is signalled, or about to be: a reset now would delete a queue the
		// feed's shutdown is settling, and the follow-up could not be asked for
		return
	}
	r := a.mgr.resetterOf(session)
	a.detached.Add(1) // joined (bounded) by stopBounded
	go func() {
		defer a.detached.Done()
		if r == nil {
			a.postEssential(factResetDone{session: session, number: number})
			return
		}
		// the close may have been signalled since the check above: no reset is started
		// then. This narrows the window, it does not close it: a reset that meets the
		// consumer's own close is ended by the consumer as a close.
		if a.isClosed() || a.stopping() {
			return
		}
		r.Reset(number)
	}()
}

// answer hands the machine a request's outcome. A request that was cancelled
// (the close, the next request for the producer, or the end of its event
// recovery) has no outcome: its error is the cancellation, no refusal by the API,
// and the machine has already dealt with what it was for.
func (a *recoveryActor) answer(ctx context.Context, requestID int, success bool, err error) {
	if ctx.Err() != nil {
		return
	}
	a.postAnswer(requestID, answerOf(success, err))
}

// postAnswer posts the answer to a request, stamped with when it arrived.
func (a *recoveryActor) postAnswer(requestID int, err error) {
	a.postEssential(factAnswered{at: a.clock.Now(), requestID: requestID, err: err})
}

func (a *recoveryActor) recoveryInfo(producerID int, info types.RecoveryInfo) {
	if err := a.pm.SetProducerRecoveryInfo(producerID, info); err != nil {
		a.logger.WithError(err).WithField("producer_id", producerID).
			WithField("request_id", info.RequestID()).
			Error("recovery: set producer recovery info")
	}
}

func (a *recoveryActor) resumePoint(producerID int, point time.Time) {
	if err := a.pm.SetProducerResumePoint(producerID, point); err != nil {
		a.logger.WithError(err).WithField("producer_id", producerID).
			Error("recovery: set producer resume point")
	}
}

func (a *recoveryActor) status(c statusChange) {
	if err := a.pm.SetProducerDown(c.producerID, c.down); err != nil {
		a.logger.WithError(err).WithField("producer_id", c.producerID).
			Error("recovery: set producer down")
		return
	}
	if !c.public {
		return
	}
	prod, err := a.pm.GetProducer(a.ctx, c.producerID)
	if err != nil {
		a.logger.WithError(err).WithField("producer_id", c.producerID).
			Warn("recovery: publish producer status")
		return
	}
	impl := &producerStatusImpl{
		producer: prod,
		timestamp: types.MessageTimestamp{
			Created: c.at, Sent: c.at, Received: c.at, Published: c.at,
		},
		isDown:               c.down,
		isDelayed:            c.delayed,
		producerStatusReason: c.reason(),
	}
	a.statusMu.Lock()
	a.statuses[c.producerID] = impl
	a.statusMu.Unlock()
	a.mgr.emitRecoveryMessage(types.RecoveryMessage{ProducerStatus: impl})
}

// finished hands the end of a recovery to the manager, with the producer, for the
// sessions that awaited it. One that no session awaited is handed over too, with no sessions
// and no producer: a session that was not named (opened after the request was issued) may
// hold a settlement for it, and only the end cancels that.
func (a *recoveryActor) finished(e RequestEnd) {
	if len(e.Sessions) == 0 {
		a.mgr.emitRequestEnd(e)
		return
	}
	if prod, err := a.pm.GetProducer(a.ctx, e.ProducerID); err == nil {
		e.Producer = prod
	} else {
		a.logger.WithError(err).WithField("producer_id", e.ProducerID).
			WithField("request_id", e.RequestID).
			Warn("recovery: the producer of a finished recovery is unavailable")
	}
	a.mgr.emitRequestEnd(e)
}

func (a *recoveryActor) eventEnded(o eventOutcome) {
	a.requestEnded(o.requestID)
	if cancel := a.eventCancels[o.requestID]; cancel != nil {
		// a recovery that ended, by expiry say, does not keep its request running
		cancel()
		delete(a.eventCancels, o.requestID)
	}
	err := o.err
	switch {
	case err == nil:
	case errors.Is(err, errFeedClosing):
		err = ErrManagerClosed
	default:
		err = fmt.Errorf("recovery: producer %d req=%d event recovery: %w", o.producerID, o.requestID, err)
	}
	if o.status == types.RecoveryStatusCompleted {
		a.emitEventRecovered(o)
	}
	// even if the stream drops the message, the handle ends and Done() unblocks
	a.mgr.completeHandle(o.requestID, o.status, err)
}

// emitEventRecovered publishes the event recovery's completion on the stream.
func (a *recoveryActor) emitEventRecovered(o eventOutcome) {
	prod, err := a.pm.GetProducer(a.ctx, o.producerID)
	if err != nil {
		a.logger.WithError(err).WithField("producer_id", o.producerID).
			WithField("request_id", o.requestID).
			Error("recovery: event recovery finished, but its producer is unavailable")
		return
	}
	now := a.clock.Now().wall
	a.mgr.emitRecoveryMessage(types.RecoveryMessage{
		EventRecoveryMessage: &eventRecoveryMessageImpl{
			eventID:   o.eventID,
			requestID: o.requestID,
			producer:  prod,
			timestamp: types.MessageTimestamp{
				Created: now, Sent: now, Received: now, Published: now,
			},
		},
	})
}

// currentStatus is the most recent status published for the producer, nil for
// none. Safe from any goroutine.
func (a *recoveryActor) currentStatus(producerID int) types.ProducerStatus {
	a.statusMu.RLock()
	defer a.statusMu.RUnlock()
	if s := a.statuses[producerID]; s != nil {
		return s
	}
	return nil
}
