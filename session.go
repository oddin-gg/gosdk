package gosdk

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/cache"
	"github.com/oddin-gg/gosdk/internal/factory"
	"github.com/oddin-gg/gosdk/internal/feed"
	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/internal/utils"
	"github.com/oddin-gg/gosdk/types"
)

// errFeedMessageDecode is the cause reported to a Subscription terminated
// under StrategyThrow when the in-band failure was an XML/decode error
// surfaced by the channel consumer (the underlying parser's error stays
// in the logs).
var errFeedMessageDecode = errors.New("gosdk: feed message decode failed")

// sdkOddsFeedSession is the internal interface the legacy session impl
// satisfies. It used to embed a public types.OddsFeedSession; that
// public interface was retired alongside the manager-of-managers shape.
// sessionEnvelope pairs a public SessionMessage with the broker ack of
// the AMQP delivery it was built from. The ack is non-nil only on the
// FINAL envelope produced for a delivery (an extended-data RawFeedMessage
// preceding a parsed message rides with a nil ack); the subscription pump
// fires it after the message lands in the public buffer — completing the
// NEXT.md §0.6 contract that deliveries are acked only after admission to
// the subscription buffer.
//
// settled, when set, is the session's fact that the delivery is finished
// with: the pump runs it once the ack has run, so what the recovery manager
// records as processed is a message the client holds and whose ack has run
// (an ack error is logged and the fact is posted all the same). It is set
// on the same final envelope as ack, and only for a message handed to the
// client.
type sessionEnvelope struct {
	msg     types.SessionMessage
	ack     func()
	settled func()
}

// runAck fires a possibly-nil ack closure. Session/pump code paths call
// this at every point that terminally handles a delivery.
func runAck(ack func()) {
	if ack != nil {
		ack()
	}
}

type sdkOddsFeedSession interface {
	ID() uuid.UUID
	RespCh() <-chan sessionEnvelope
	Open(
		ctx context.Context,
		routingKeys []string,
		messageInterest *types.MessageInterest,
		reportExtendedData bool,
	) error
	Close(ctx context.Context)
	// CloseGraceful stops AMQP intake, lets the in-flight delivery
	// finish its decode+admit+ack cycle, and drains already-admitted
	// messages through to RespCh before closing it. ctx is the drain
	// deadline; on expiry it falls back to the abrupt path. Shares
	// idempotence with Close — whichever runs first wins.
	//
	// Returns whether the drain FULLY completed: every delivery the
	// feed layer handed downstream reached its terminal disposition
	// (acked on public-buffer admission, drop-acked, or nacked) and the
	// session loop exited, all within ctx. false means at least one
	// delivery was abandoned undelivered — teardown of the exclusive
	// autoDelete queue forfeits its redelivery — so the caller must
	// report the drain deadline, never a clean close. An empty public
	// buffer is NOT sufficient proof of a clean drain.
	CloseGraceful(ctx context.Context) bool
	IsReplay() bool
	// Err returns a terminal error captured by the session — non-nil only
	// when the session terminated under StrategyThrow due to a build/decode
	// failure. nil for graceful close or under StrategyCatch.
	Err() error
}

// cacheNotifier is the slice of *cache.Manager that the session uses to
// auto-invalidate cached fixture/match/tournament/status entries when
// matching feed messages arrive. Extracted as an interface so the
// replay-isolation gate (see processFeedMessage) is unit-testable
// without spinning up a full cache.Manager.
type cacheNotifier interface {
	OnFeedMessageReceived(feedMessage *types.FeedMessage)
}

// messageBuilder is the slice of *factory.FeedMessageFactory the session
// uses to translate raw feed messages into typed public messages.
// Extracted as an interface so processFeedMessage's recovery-cursor
// dispatch is unit-testable with canned messages.
type messageBuilder interface {
	BuildMessage(ctx context.Context, feedMessage *types.FeedMessage) (any, error)
	BuildUnparsableMessage(ctx context.Context, feedMessage *types.FeedMessage) types.UnparsableMessage
}

// recoveryMessageProcessor is the session→recovery seam: the hooks the
// message pump drives on the recovery manager (a *recovery.Manager in
// production, a dummy for replay sessions). Internal wiring only — no
// consumer implements or receives it, which is why it lives unexported
// here rather than in the public types/ package (v1.0.0 surface pass).
type recoveryMessageProcessor interface {
	// OnFeedChannelLost reports that the session's consumer channel, and
	// with it its exclusive, auto-delete queue, was lost: every message
	// published until the consumer re-binds is gone from the broker. The
	// recovery manager takes the producers the session receives down and
	// recovers what it missed once the queue is back, whatever order the
	// alives around the loss arrive in. Raised at the moment of loss, before
	// the rebind. gen is the generation of the queue that was lost: the
	// consumer's own count of the channels it bound, which every delivery
	// carries (see feed.QueueEnvelope.Gen).
	OnFeedChannelLost(session uuid.UUID, gen uint64)
	// OnFeedChannelRestored reports that the session's queue is bound: after
	// its first open, and after a loss, when the consumer has re-declared and
	// re-bound it. Nothing is asked for the session's producers before. gen is
	// the generation of the queue that is bound.
	OnFeedChannelRestored(session uuid.UUID, gen uint64)
	// OnFeedSessionGone reports that the session's consumer has exited
	// for good, or never opened; it needs no queue and must not hold
	// recoveries back.
	OnFeedSessionGone(session uuid.UUID)
	// RegisterSessionResetter gives the recovery manager the handle that
	// resets the session's channel; OnFeedSessionGone drops it.
	RegisterSessionResetter(session uuid.UUID, resetter recovery.Resetter)
	// OnFeedChannelResetDone reports the end of a reset the handle was asked
	// for, with the number it was given: replaced when the channel was
	// closed and a new one is bound, and not when there was none to close.
	// ended is the generation of the queue the reset closed and gen that of the
	// queue bound now: they differ by one when replaced, and are the same
	// generation when it was not.
	OnFeedChannelResetDone(session uuid.UUID, number uint64, replaced bool, ended, gen uint64)
	// OnClientSessionOpened reports a session of the client about to
	// consume with the given interest; OnFeedSessionGone ends it. openedAt is
	// a reading of the clock taken before the session's queue is bound, so no
	// message in the queue is older than it.
	OnClientSessionOpened(session uuid.UUID, messageInterest types.MessageInterest, openedAt recovery.Stamp)
	// OnMessageProcessingStarted / OnMessageProcessingEnded bracket the
	// processing of ONE message of a session of the client, strictly
	// paired; taken is when the session began it. The SDK's own alive-only
	// session does not report them.
	OnMessageProcessingStarted(sessionID uuid.UUID, producerID int, taken recovery.Stamp)
	OnMessageProcessingEnded(sessionID uuid.UUID, producerID int, timestamp time.Time)
	// OnMessageProcessed reports that the session has finished with a
	// message of the producer: the client holds it and its ack has run. It
	// is run by the pump when the delivery's ack has settled. generatedAt is the
	// message's timestamp by the producer's clock, taken the instant the
	// session began processing it (both clock readings: its age includes
	// the time it waited in the broker's queue), requestID the recovery it
	// belongs to, 0 for a live message. gen is the generation of the queue the
	// delivery was taken from. Posted once per message handed to
	// the client; nothing for an alive, a snapshot_complete, an unparsable
	// message, or the SDK's own alive session.
	//
	// An alive is acknowledged by the session itself, not by the pump, so
	// it may be reported before the message handed over just before it has
	// been acknowledged. The session counts the messages it handed to the pump
	// that have not settled, and an alive reported meanwhile says so (held):
	// it counts as heard, but it moves no checkpoint past the message.
	OnMessageProcessed(sessionID uuid.UUID, producerID int, generatedAt time.Time, taken recovery.Stamp, gen uint64, requestID int)
	// OnSessionAlive reports an alive that a session of the client has
	// handled, with the instant it was taken and the generation of the queue it
	// was taken from. held says a message of the session
	// handed to the client has not settled yet: the alive is heard as usual, but it
	// moves no checkpoint. The alives of the alive-only
	// interest (the SDK's own alive session, or a client subscription of
	// that interest) are not the session's: they go to OnAliveReceived.
	OnSessionAlive(sessionID uuid.UUID, producerID int, generatedAt time.Time, taken recovery.Stamp, gen uint64, isSubscribed, held bool)
	// OnAliveReceived reports an alive of the SDK's own alive channel, taken
	// by the session at received. enableEpoch is the producer's enable epoch,
	// read with the enabled check that let the alive through.
	OnAliveReceived(producerID int, timestamp types.MessageTimestamp, received recovery.Stamp, isSubscribed bool, enableEpoch uint64)
	// OnDisabledAlive reports an alive of the alive-only interest that the session
	// received at received while the client had the producer disabled, and drops:
	// generatedAt is its timestamp. It tells the producer's clock alone, nothing of
	// its status.
	OnDisabledAlive(producerID int, generatedAt time.Time, received recovery.Stamp)
	// OnRecoveryDiscarded reports that the session dropped, for a producer
	// the client has disabled, a message of the recovery requestID or its
	// snapshot-complete: what the recovery sent did not reach the client, so
	// it must not count as delivered to the session. Once per request for the
	// messages, always for the snapshot-complete, which is followed by
	// OnSnapshotCompleteReceived. A non-nil error says the manager is closed.
	OnRecoveryDiscarded(ctx context.Context, sessionID uuid.UUID, producerID int, requestID int) error
	// OnSnapshotCompleteReceived admits a snapshot-complete to the recovery
	// actor. Unlike the lossy observability events above, this is a
	// CORRECTNESS event: a lost snapshot-complete strands a recovery until
	// its deadline. It returns a non-nil error when the completion could NOT
	// be admitted (the recovery manager is closed); the caller must then
	// leave the AMQP delivery UNACKED so the broker redelivers. A nil error
	// means the completion was admitted and the delivery may be acked. taken is
	// when the session took the marker: the replay it ends is over from then,
	// whenever the recovery handles the fact. awaitsSettlement says the recovery waits for
	// the session's settlement through the marker (OnSnapshotCompleteSettled): false for a
	// marker of another client's request, of one never asked for or one that has ended, which
	// is acked with nothing owed, so the session registers no settlement for it.
	OnSnapshotCompleteReceived(ctx context.Context, sessionID uuid.UUID, producerID int, requestID int, taken recovery.Stamp) (awaitsSettlement bool, err error)
	// OnSnapshotCompleteSettled tells the recovery that the session has settled through the
	// snapshot-complete it took: every message the session handed to its subscription before
	// it has been admitted to the subscription's buffer (and, with extended data, the
	// snapshot-complete's own raw envelope). The receipt above is what the recovery's
	// acceptance and deadline go by; the recovery completes, and the producer comes up, only
	// when every session that awaits it has reported both. It is posted off the session's
	// and the pump's goroutines, in the order of the snapshot_completes; a non-nil error
	// says the manager is closed, and nothing more is owed.
	OnSnapshotCompleteSettled(ctx context.Context, sessionID uuid.UUID, producerID int, requestID int) error
}

type oddsFeedSessionImpl struct {
	// events are the events a session of the specified-events interest is bound to (see
	// bindToEvents); nil for any other.
	events          map[types.URN]struct{}
	channelConsumer *feed.ChannelConsumer
	producerManager *producer.Manager
	// discardTold is, by producer, the recent recoveries whose discarded messages were
	// reported: the session's loop is the only one to touch it.
	discardTold              map[int]*recentRequests
	cacheManager             cacheNotifier
	feedMessageFactory       messageBuilder
	recoveryMessageProcessor recoveryMessageProcessor
	exchangeName             string
	sportIDPrefix            string
	sessionID                uuid.UUID
	// clock stamps the facts the session posts; nil reads the system's.
	clock             recovery.Clock
	logger            *log.Logger
	exceptionStrategy ExceptionStrategy

	closeFn context.CancelFunc
	msgCh   chan sessionEnvelope
	// gone tells the recovery of the session's end; nil for a replay session.
	gone      *sessionGone
	done      chan struct{} // closed by goroutine after it exits
	closeOnce sync.Once
	isReplay  bool
	// gracefulSettled records CloseGraceful's result; written once
	// inside closeOnce, read by every CloseGraceful caller (the Once
	// provides the happens-before). Stays false when the abrupt Close
	// consumed the Once first — an abrupt close is never a settled drain.
	gracefulSettled bool

	// unsettled counts the envelopes handed to the subscription pump with a
	// settled func that has not run: incremented before the hand-over, decremented
	// when settled runs, or at once when the envelope is not handed over (a
	// cancelled send). An envelope the pump drops on its stop is never settled, and
	// stays counted: its delivery is not acked, so no checkpoint passes it.
	unsettled atomic.Int64

	// gate counts the messages handed to the pump and the ones settled: what the
	// settlement of a snapshot_complete and the recovery markers wait behind.
	gate completionGate
	// notices holds the ends of recoveries, told from other goroutines, until the loop
	// handles them between two deliveries (see afterHandedSettled).
	notices endNotices
	// notes posts the settlements to the recovery, in order, off every other goroutine.
	notes noteQueue
	// pending holds the requests whose settlement waits in the gate.
	pending pendingSettlements

	errMu sync.RWMutex
	err   error
	// errSig is closed when the first terminal error is set; created on first use.
	errSig chan struct{}
}

// stamp reads the session's clock: the system's unless one was set.
func (o *oddsFeedSessionImpl) stamp() recovery.Stamp {
	if o.clock == nil {
		return recovery.SystemClock().Now()
	}
	return o.clock.Now()
}

func (o *oddsFeedSessionImpl) RespCh() <-chan sessionEnvelope {
	return o.msgCh
}

// pumpAttach says the subscription pump is about to read RespCh: the session's end waits for
// pumpFinished. Only the pump says it; the SDK's own alive session, whose stream the client
// drains, has no pump to wait for.
func (o *oddsFeedSessionImpl) pumpAttach() { o.gone.pumpAttach() }

// pumpFinished says the pump that reads RespCh has returned: nothing handed to it will be
// settled any more, so the session's end may be told (see sessionGone).
func (o *oddsFeedSessionImpl) pumpFinished() {
	o.releaseSettlements()
	o.gone.pumpExited()
}

func (o *oddsFeedSessionImpl) IsReplay() bool {
	return o.isReplay
}

func (o *oddsFeedSessionImpl) Err() error {
	o.errMu.RLock()
	defer o.errMu.RUnlock()
	return o.err
}

func (o *oddsFeedSessionImpl) setErr(err error) {
	o.errMu.Lock()
	if o.err == nil {
		o.err = err
		if o.errSig == nil {
			o.errSig = make(chan struct{})
		}
		close(o.errSig)
	}
	o.errMu.Unlock()
}

// terminal is closed once the session has a terminal error (StrategyThrow), whatever the
// pump is doing: a pump blocked on a full Messages() cannot be what tells it.
func (o *oddsFeedSessionImpl) terminal() <-chan struct{} {
	o.errMu.Lock()
	defer o.errMu.Unlock()
	if o.errSig == nil {
		o.errSig = make(chan struct{})
	}
	return o.errSig
}

// awaitRecoveryFacts returns once what the session told the recovery has been handled by it,
// and the markers of the ends that told are queued. The pump calls it when the stream has
// ended, before the last flush of the markers, so that a marker owed is not left without a
// sender. In order:
//
//  1. the settlements posted to the recovery have reached its actor (notes);
//  2. the session's departure is told (it follows the last settlement, for the pump has
//     nothing left to settle) and the actor has handled it: a recovery that ends afterwards
//     no longer awaits this session, so it owes this subscription no marker, and one that
//     ended before queued its marker already;
//  3. the actor has handled everything told before (a barrier), the ends of the recoveries
//     those told included.
//
// It gives up when stop closes or limit has passed, and then reports false: a marker may be
// lost. A recovery that is closed owes nothing, which is true.
func (o *oddsFeedSessionImpl) awaitRecoveryFacts(stop <-chan struct{}, limit time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	told := make(chan struct{})
	o.notes.post(func() { close(told) })
	select {
	case <-told:
	case <-ctx.Done():
		return false
	}
	if o.gone != nil {
		// the stream has ended: the pump settles nothing more, so the departure may be told now
		// (it waits for the consumer and the loop too); the actor handles it before the barrier
		o.gone.pumpExited()
		select {
		case <-o.gone.toldCh():
		case <-ctx.Done():
			return false
		}
	}
	if b, ok := o.recoveryMessageProcessor.(interface{ Barrier(context.Context) error }); ok {
		if err := b.Barrier(ctx); err != nil {
			return errors.Is(err, recovery.ErrManagerClosed)
		}
	}
	return true
}

// eventBoundProcessor is what a recovery processor that tells the sessions of the
// specified-events interest by the events they are bound to implements, beside
// recoveryMessageProcessor.
type eventBoundProcessor interface {
	OnClientSessionOpenedFor(session uuid.UUID, messageInterest types.MessageInterest, events map[types.URN]struct{}, openedAt recovery.Stamp)
}

// bindToEvents tells the session the events its routing keys are bound to, before Open: the
// recovery then waits for it only for those events. Called for the specified-events interest
// only.
func (o *oddsFeedSessionImpl) bindToEvents(events map[types.URN]struct{}) {
	o.events = maps.Clone(events)
}

func (o *oddsFeedSessionImpl) Open(
	ctx context.Context,
	routingKeys []string,
	messageInterest *types.MessageInterest,
	reportExtendedData bool) error {
	if o.closeFn != nil {
		return errors.New("gosdk: session: open called twice")
	}

	// Registered before the consumer starts, so its exit cannot come first
	// and leave a closed session registered. Replay sessions (no hooks)
	// are not part of the live feed.
	if !o.isReplay {
		o.recoveryMessageProcessor.RegisterSessionResetter(o.sessionID, o.channelConsumer)
		if p, ok := o.recoveryMessageProcessor.(eventBoundProcessor); ok && *messageInterest == types.SpecifiedMatchesOnlyMessageInterest {
			p.OnClientSessionOpenedFor(o.sessionID, *messageInterest, o.events, o.stamp())
		} else {
			o.recoveryMessageProcessor.OnClientSessionOpened(o.sessionID, *messageInterest, o.stamp())
		}
	}
	ch, err := o.channelConsumer.Open(ctx, routingKeys, messageInterest)
	if err != nil {
		if !o.isReplay {
			o.recoveryMessageProcessor.OnFeedSessionGone(o.sessionID)
		}
		return fmt.Errorf("gosdk: session: channel consumer open (interest=%s, keys=%d): %w", *messageInterest, len(routingKeys), err)
	}

	// Loop ctx must outlive the caller's Open ctx (which only bounds the
	// consumer's queue declaration). WithoutCancel propagates caller
	// metadata while severing the cancellation chain; closeFn cancels at
	// Close() time.
	loopCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	o.closeFn = cancel
	o.done = make(chan struct{})

	go o.loop(loopCtx, ch, messageInterest, reportExtendedData)

	return nil
}

// loop is the session's goroutine: it processes what the channel consumer hands
// over, in order, until the consumer closes ch or loopCtx ends.
func (o *oddsFeedSessionImpl) loop(loopCtx context.Context, ch <-chan feed.QueueEnvelope, messageInterest *types.MessageInterest, reportExtendedData bool) {
	// The goroutine owns msgCh: it's the sole sender and the sole
	// closer. Close() signals exit via loopCtx; this defer guarantees
	// msgCh is closed exactly once after the last send completes.
	o.notices.begin()
	defer func() {
		// the ends told while the loop ran, and not handled yet, go through the gate before
		// the stream closes: the pump flushes its markers when the stream ends
		o.notices.finish(o.runNotice)
		close(o.msgCh)
		// after everything the consumer handed over: a snapshot_complete taken
		// above is posted before the session's end; and before done, so a close
		// that waited for the loop returns with the end told, once the consumer
		// has exited too
		o.gone.loopExited()
		close(o.done)
	}()
	for {
		// Non-blocking cancellation pre-check: the select below picks
		// uniformly among READY arms, so after StrategyThrow's
		// terminal error (emitUnparsable cancels loopCtx and returns)
		// a continuously-ready delivery channel could keep winning —
		// the session would keep processing and ACKING deliveries
		// AFTER its terminal error. Checking ctx first makes the
		// Throw exit deterministic: at most the envelope already in
		// flight when the error fired is processed, never a
		// successor.
		if loopCtx.Err() != nil {
			return
		}
		select {
		case <-loopCtx.Done():
			return
		case <-o.notices.wake:
			// only here, between two deliveries, never inside one: what the loop had
			// started is handed over (and counted) before an end told meanwhile is looked at
			o.notices.run(o.runNotice)
		case env, ok := <-ch:
			if !ok {
				// Channel consumer closed its outgoing channel — final
				// shutdown signal. Exit; defer closes msgCh + done.
				return
			}
			o.processMessage(loopCtx, env, messageInterest, reportExtendedData)
		}
	}
}

// Close tears down the session in the correct order to avoid
// send-on-closed-channel and nil-deref panics:
//  1. Cancel loopCtx — signals the goroutine to exit; in-flight sends
//     observe ctx.Done() and bail.
//  2. Wait for the goroutine to confirm exit (bounded by ctx).
//  3. Close the channel consumer (idempotent; safe regardless).
//
// NOTE: cache manager lifecycle is owned by *Client* (one cache shared
// across every session). Sessions deliberately do NOT close it here —
// closing would tear down the cache for every other in-flight
// subscription on the same Client.
//
// The goroutine itself owns msgCh and closes it on exit — never Close().
// Idempotent via sync.Once.
func (o *oddsFeedSessionImpl) Close(ctx context.Context) {
	o.closeOnce.Do(func() {
		if o.closeFn != nil {
			o.closeFn()
		}
		if o.done != nil {
			select {
			case <-o.done:
			case <-ctx.Done():
				// ctx expired; goroutine still draining. Continue with
				// downstream close — channelConsumer.Close also bounds
				// itself by ctx.
			}
		}
		_ = o.channelConsumer.Close(ctx)
		// NOTE: cacheManager is OWNED BY *Client* and shared across
		// every session. Do NOT close it here — Subscription.Close
		// would otherwise tear the cache down for the whole client
		// (and every other in-flight subscription). Cache lifecycle
		// is solely Client.Close's responsibility.
	})
}

// CloseGraceful is the drain-first variant of Close (NEXT.md §8
// Subscriptions, graceful path). Ordering:
//  1. Gracefully close the channel consumer — intake stops, the
//     in-flight delivery completes decode + admit + ack, and the
//     consumer's outgoing channel closes once every admitted message
//     was handed to this session's loop.
//  2. Wait (bounded by ctx) for the loop goroutine to pump the
//     remaining consumer messages through msgCh and exit via its
//     channel-closed branch — it closes msgCh + done on the way out.
//  3. Release the loop ctx: pure hygiene after a completed drain; on
//     deadline expiry it aborts the in-flight send so the goroutine
//     can't stay blocked forever.
func (o *oddsFeedSessionImpl) CloseGraceful(ctx context.Context) bool {
	o.closeOnce.Do(func() {
		settled := o.channelConsumer.CloseGraceful(ctx)
		loopDrained := true
		if o.done != nil {
			select {
			case <-o.done:
			case <-ctx.Done():
				loopDrained = false
			}
		}
		if o.closeFn != nil {
			o.closeFn()
		}
		// Settled only when the feed layer saw every delivery reach a
		// terminal disposition AND the loop pumped everything through.
		// A loop that missed the deadline still holds envelopes in
		// msgCh whose acks will never fire — that is a discard, not a
		// drain, and the caller must report it as such.
		o.gracefulSettled = settled && loopDrained
	})
	return o.gracefulSettled
}

func (o *oddsFeedSessionImpl) ID() uuid.UUID {
	return o.sessionID
}

// processMessage terminally handles ONE AMQP delivery: exactly one of the
// following happens to env.Ack — it rides the final sessionEnvelope sent
// to msgCh (the pump acks after public-buffer admission), it fires here
// at an intentional-drop point (alive/snapshot handling, disabled or
// out-of-scope producer, nil payload), or it is deliberately NOT fired
// (StrategyThrow termination, ctx-cancelled send) so the broker
// redelivers/releases the unacked delivery.
func (o *oddsFeedSessionImpl) processMessage(ctx context.Context, env feed.QueueEnvelope, messageInterest *types.MessageInterest, reportExtendedData bool) {
	msg := env.Msg
	// Defensive: msg should never be nil here (loop already filtered ok),
	// but a future channel-shape change shouldn't panic the goroutine.
	// Nothing to deliver == intentional drop: ack.
	if msg == nil {
		runAck(env.Ack)
		return
	}

	emitRaw := reportExtendedData && msg.RawFeedMessage != nil

	if msg.UnparsableMessage != nil {
		o.emitUnparsable(ctx, msg.UnparsableMessage, errFeedMessageDecode, env.Ack, emitRaw, msg.RawFeedMessage)
		return
	}

	if msg.FeedMessage == nil {
		// No parsed message will be built, so there is no shared-state
		// race with a downstream parse. The raw side-channel, if any, is
		// the delivery's only output and carries the ack.
		o.dropDelivery(ctx, emitRaw, msg.RawFeedMessage, env.Ack)
		return
	}

	// FeedMessage != nil: the raw and parsed envelopes share the decoded
	// message, the routing-key pointer, and the byte slice — all publicly
	// mutable. So the raw side-channel is NOT published here: publishing
	// it before the SDK finishes reading that shared state (producer
	// checks, cache invalidation, OnAlive/OnSnapshot, BuildMessage) would
	// let a consumer mutate it mid-parse and corrupt the built event.
	// Instead each disposition below publishes the raw only AFTER its
	// reads complete and BEFORE the envelope that carries the ack (via
	// sendRawSideChannel / dropDelivery / emitUnparsable) — so, on the
	// FIFO o.msgCh, the raw is admitted to the public buffer before the
	// ack fires: never mutated mid-parse, never acked-then-lost.
	producerID := msg.FeedMessage.Message.Product()
	// Producers map is populated at SDK startup; these are in-memory
	// cache reads after init, but ctx is still propagated so any future
	// I/O fallback or instrumentation hooks observe the loop ctx.
	//
	// On any producer-lookup failure, we MUST stop processing this
	// message — pre-fix, the session continued with a zero-value
	// producerData, which silently mis-filtered messages under the
	// scope check below. The error is also surfaced via the
	// UnparsableMessage envelope so the consumer can react (Throw
	// strategy will set Subscription.Err; Catch strategy delivers
	// the unparsable as a normal message).
	producerData, err := o.producerManager.GetProducer(ctx, producerID)
	if err != nil {
		o.logger.WithError(err).WithField("producer_id", producerID).Error("session: get producer failed; dropping message")
		unparsableMsg := o.feedMessageFactory.BuildUnparsableMessage(ctx, msg.FeedMessage)
		o.emitUnparsable(ctx, unparsableMsg, fmt.Errorf("gosdk: session: get producer %d: %w", producerID, err), env.Ack, emitRaw, msg.RawFeedMessage)
		return
	}

	// the enabled state and its epoch in one reading: an alive passed on carries the epoch
	// of the check that let it through, so a disabling after it is later than the alive
	isProducerEnabled, enableEpoch, err := o.producerManager.ProducerEnableEpoch(ctx, producerID)
	switch {
	case err != nil:
		o.logger.WithError(err).WithField("producer_id", producerID).Error("session: is-producer-enabled failed; dropping message")
		unparsableMsg := o.feedMessageFactory.BuildUnparsableMessage(ctx, msg.FeedMessage)
		o.emitUnparsable(ctx, unparsableMsg, fmt.Errorf("gosdk: session: is producer enabled %d: %w", producerID, err), env.Ack, emitRaw, msg.RawFeedMessage)
		return
	case !isProducerEnabled:
		if _, alive := msg.FeedMessage.Message.(*feedXML.Alive); alive && *messageInterest == types.SystemAliveOnly {
			// the producer's clock runs whatever the client's state of it: the alive tells
			// the recovery its clock alone, and its delivery is dropped as any other
			o.recoveryMessageProcessor.OnDisabledAlive(producerID, msg.FeedMessage.Timestamp.Created, o.stamp())
		}
		if !o.reportDiscard(ctx, producerID, msg.FeedMessage) {
			return // not admitted: left unacked for redelivery
		}
		o.dropDelivery(ctx, emitRaw, msg.RawFeedMessage, env.Ack)
		return
	case !messageInterest.IsProducerInScope(producerData):
		o.dropDelivery(ctx, emitRaw, msg.RawFeedMessage, env.Ack)
		return
	}

	o.processFeedMessage(ctx, msg.FeedMessage, *messageInterest, env.Ack, emitRaw, msg.RawFeedMessage, enableEpoch, env.Gen)
}

// reportDiscard tells the recovery what the session drops of a producer the client has
// disabled: the recovery's messages and its snapshot_complete never reach the client,
// so the recovery must not count as delivered. A message that carries a request id is
// reported once per request, whatever number of them follow; a live one, with none,
// not at all. The snapshot_complete is the SDK's own protocol message and always goes
// through, the discard first and the completion after it, and is acked only once
// admitted, as for an enabled producer. A discarded message is acked all the same when
// the report is not admitted: it is dropped either way, and the manager is closed.
// It reports whether the delivery may be acked.
func (o *oddsFeedSessionImpl) reportDiscard(ctx context.Context, producerID int, feedMessage *types.FeedMessage) bool {
	if complete, ok := feedMessage.Message.(*feedXML.SnapshotComplete); ok {
		// the replay the marker ends is over from when the session took it
		taken := o.stamp()
		// Every snapshot_complete of a disabled producer is forwarded, a repeat of a request
		// id seen before included: the machine ignores one it has not in flight or has seen,
		// but each forwarded marker takes a place in the recovery actor's queue. Anyone able to
		// publish to the feed exchange could fill it with them, as it could with any other
		// message. That is accepted: the feed is trusted, and the same is true of the markers
		// of an enabled producer.
		if err := o.recoveryMessageProcessor.OnRecoveryDiscarded(ctx, o.sessionID, producerID, complete.RequestID); err != nil {
			o.logSnapshotNotAdmitted(err, producerID, complete.RequestID)
			return false
		}
		if _, err := o.recoveryMessageProcessor.OnSnapshotCompleteReceived(ctx, o.sessionID, producerID, complete.RequestID, taken); err != nil {
			o.logSnapshotNotAdmitted(err, producerID, complete.RequestID)
			return false
		}
		return true
	}
	requestID, ok := recoveryRequestID(feedMessage.Message)
	if !ok || requestID == 0 || o.discardTold[producerID].has(requestID) {
		return true
	}
	if err := o.recoveryMessageProcessor.OnRecoveryDiscarded(ctx, o.sessionID, producerID, requestID); err != nil {
		o.logger.WithError(err).WithField("producer_id", producerID).WithField("request_id", requestID).
			Debug("session: discard of a recovery message of a disabled producer not reported")
		return true
	}
	if o.discardTold == nil {
		o.discardTold = make(map[int]*recentRequests)
	}
	if o.discardTold[producerID] == nil {
		o.discardTold[producerID] = new(recentRequests)
	}
	o.discardTold[producerID].add(requestID)
	return true
}

// recentRequestsKept is how many request ids a session remembers it reported, per producer.
const recentRequestsKept = 8

// recentRequests is a ring of the last request ids reported: a message that alternates two
// of them is reported once for each, not on every switch. The zero value is empty; an id of
// zero is never stored (no request has it).
type recentRequests struct {
	ids  [recentRequestsKept]int
	next int
}

// has reports whether the id is among those remembered. A nil ring remembers none.
func (r *recentRequests) has(id int) bool {
	return r != nil && slices.Contains(r.ids[:], id)
}

// add remembers the id, forgetting the oldest once the ring is full.
func (r *recentRequests) add(id int) {
	r.ids[r.next] = id
	r.next = (r.next + 1) % recentRequestsKept
}

func (o *oddsFeedSessionImpl) logSnapshotNotAdmitted(err error, producerID, requestID int) {
	o.logger.WithError(err).
		WithField("producer_id", producerID).
		WithField("request_id", requestID).
		Warn("session: snapshot_complete of a disabled producer not admitted to recovery; leaving delivery unacked for redelivery")
}

// processFeedMessage hands a message of an enabled producer in scope on; enableEpoch is the
// producer's enable epoch, read with the enabled check of the delivery, and gen the
// generation of the queue it was taken from, which the facts about it carry to the recovery.
func (o *oddsFeedSessionImpl) processFeedMessage(ctx context.Context, feedMessage *types.FeedMessage, messageInterest types.MessageInterest, ack func(), emitRaw bool, rawMsg *types.RawFeedMessage, enableEpoch, gen uint64) {
	producerID := feedMessage.Message.Product()
	// The alive-only session is the SDK's own (it feeds the recovery state
	// machine, nothing reaches the client through it), so its messages are
	// not the client's processing: reporting them would advance the
	// processed cursor and keep the processing guard "busy" with every
	// alive, whatever the client's own sessions are doing. The sessions of
	// the client bind the alive key as well, so a healthy client still
	// advances the cursor with the alives it processes.
	reportsProcessing := messageInterest != types.SystemAliveOnly
	// Stamped when processing starts and posted at the end: the age of a
	// message counts from the moment the session took it.
	taken := o.stamp()
	if reportsProcessing {
		// The producer's clock as the alive channel knows it now goes with the stamp to the
		// sample, which is posted when the delivery settles, long after if the client is slow.
		if c, ok := o.recoveryMessageProcessor.(interface {
			WithClock(producerID int, taken recovery.Stamp) recovery.Stamp
		}); ok {
			taken = c.WithClock(producerID, taken)
		}
		o.recoveryMessageProcessor.OnMessageProcessingStarted(o.sessionID, producerID, taken)
	}
	requestID, hasRequestID := recoveryRequestID(feedMessage.Message)

	// Pair every OnMessageProcessingStarted with exactly one
	// OnMessageProcessingEnded. Pre-v2.24 the BuildMessage failure
	// path and the unrecognized-built-type default branch returned
	// without calling End — the recovery manager tracked active
	// processing per session and never cleared those entries, so
	// each failed message leaked one stale "in-flight" record.
	// endProcessing is idempotent so success paths still call it
	// explicitly with the real message-gen timestamp; the deferred
	// fallback fires only when none of the success branches did,
	// using time.Time{} (no cursor advance — same convention the
	// SnapshotComplete branch uses).
	processingEnded := !reportsProcessing
	endProcessing := func(messageGenTs time.Time) {
		if processingEnded {
			return
		}
		processingEnded = true
		o.recoveryMessageProcessor.OnMessageProcessingEnded(o.sessionID, producerID, messageGenTs)
	}
	defer endProcessing(time.Time{})

	// Replay sessions share the live Client's cache manager (one cache
	// per Client across all sessions, by design — see Client.Replay()).
	// We deliberately skip cache invalidation for replay traffic so a
	// historical fixture_change / bet_settlement / odds_change can't
	// invalidate or mutate live cache entries that real-time consumers
	// rely on. Mirrors the .NET ReplayFeed isolation pattern. Replay
	// consumers still receive every message via msgCh — only the
	// cache-side bookkeeping is gated.
	if !o.isReplay {
		o.cacheManager.OnFeedMessageReceived(feedMessage)
	}

	switch msg := feedMessage.Message.(type) {
	case *feedXML.Alive:
		subscribed := msg.Subscribed != nil && *msg.Subscribed == 1
		if messageInterest == types.SystemAliveOnly {
			// The alive channel of the SDK: bound to no session, so it
			// posts no fact of a session's.
			o.recoveryMessageProcessor.OnAliveReceived(producerID, feedMessage.Timestamp, taken, subscribed, enableEpoch)
		} else {
			// A message handed to the pump that has not settled is not acked
			// yet: the alive must not carry the checkpoint past it. Read
			// without a lock; an alive that sees it unsettled a moment before
			// it settles only leaves the checkpoint to the next one.
			held := o.unsettled.Load() > 0
			o.recoveryMessageProcessor.OnSessionAlive(o.sessionID, producerID, feedMessage.Timestamp.Created, taken, gen, subscribed, held)
		}
		endProcessing(feedMessage.Timestamp.Created)
		// Terminal handling: consumed by the recovery machinery, never
		// forwarded — intentional drop. The reads of feedMessage are done,
		// so the raw side-channel (if any) can now carry the ack.
		o.dropDelivery(ctx, emitRaw, rawMsg, ack)
		return
	case *feedXML.SnapshotComplete:
		// snapshot_complete is a correctness event: admit it to the
		// recovery actor with backpressure and ack ONLY if admitted. A
		// dropped completion strands recovery until MaxRecoveryExecution
		// (default 6h), so if admission fails (ctx cancelled / recovery
		// manager shutting down) we leave the delivery unacked and let
		// the broker redeliver.
		// The receipt is told at once, whatever the consumer is doing: the recovery's
		// acceptance and its deadline go by it, so a consumer that is slow to read Messages()
		// cannot make a snapshot that arrived in time look lost. That the replay before it
		// has reached the subscriptions is a second fact (settled, below), which the
		// recovery waits for before it completes and the producer comes up.
		// The request is reserved before the receipt is told: the end of its recovery may
		// come the moment the receipt has been handled, and must find it.
		key := settlementKey{producerID, msg.RequestID}
		reserved := o.pending.reserve(key)
		settle, err := o.recoveryMessageProcessor.OnSnapshotCompleteReceived(ctx, o.sessionID, producerID, msg.RequestID, taken)
		if err != nil {
			if reserved {
				o.pending.release(key)
			}
			o.logger.WithError(err).
				WithField("producer_id", producerID).
				WithField("request_id", msg.RequestID).
				Warn("session: snapshot_complete not admitted to recovery; leaving delivery unacked for redelivery")
			endProcessing(time.Time{})
			return
		}
		endProcessing(time.Time{})
		// Reads of feedMessage are done; raw side-channel may carry the ack. The raw
		// envelope is handed over like a message of the stream: it counts for the gate, so
		// the settlement below waits for its admission too (and its ack, which fires on
		// admission, never precedes it).
		o.settleThroughMarker(ctx, producerID, msg.RequestID, settle, reserved, emitRaw, rawMsg, ack)
		return
	}

	message, err := o.feedMessageFactory.BuildMessage(ctx, feedMessage)
	if err != nil {
		// Bounded diagnostics only: %v of the FeedMessage expanded the
		// embedded RawMessage byte slice wholesale (unbounded, upstream-
		// controlled). Log route + bounded payload preview instead.
		route := ""
		if feedMessage.RoutingKey != nil {
			route = feedMessage.RoutingKey.FullRoutingKey
		}
		o.logger.WithError(err).Errorf("failed to build message from feed message route %s %s", utils.RoutePreview(route), utils.PayloadPreview(feedMessage.RawMessage))
		unparsableMsg := o.feedMessageFactory.BuildUnparsableMessage(ctx, feedMessage)
		o.emitUnparsable(ctx, unparsableMsg, fmt.Errorf("gosdk: build message: %w", err), ack, emitRaw, rawMsg)
		return // deferred endProcessing fires
	}

	// BuildMessage is the SDK's last read of the shared decoded message —
	// the built message (and any unparsable below) is an independent value.
	// Publish the raw side-channel now (nil ack) so it is enqueued on the
	// FIFO o.msgCh BEFORE the parsed/unparsable envelope that carries the
	// ack; the ack, fired on that later envelope's admission, can never
	// precede the raw. Mark it consumed so no disposition below re-emits.
	// If raw admission FAILED (ctx cancelled mid-shutdown), abort without
	// sending the ack-bearing parsed envelope — a racing receiver could
	// still admit it and ack a delivery whose required raw was dropped.
	// Unacked, the broker redelivers the whole delivery.
	if emitRaw {
		if !o.sendRawSideChannel(ctx, rawMsg) {
			return // deferred endProcessing fires; delivery stays unacked
		}
		emitRaw = false
	}

	// Recovery cursor: advance from the upstream gen-timestamp so any
	// successfully-built message updates LastProcessedMessageGenTimestamp
	// for this producer. Pre-fix only OddsChange/BetStop carried a
	// non-zero timestamp through (the actor ignores zero), so a stream
	// dominated by BetCancel / BetSettlement / FixtureChange / Rollback*
	// could leave the cursor stale and drive false producer-down /
	// processing-queue-delay decisions.
	var settled func()
	if reportsProcessing {
		generatedAt := feedMessage.Timestamp.Created
		reqID := 0
		if hasRequestID {
			reqID = requestID
		}
		settled = func() {
			o.recoveryMessageProcessor.OnMessageProcessed(o.sessionID, producerID, generatedAt, taken, gen, reqID)
		}
	}
	var admitted bool
	switch msg := message.(type) {
	case types.OddsChange:
		admitted = o.sendFinal(ctx, sessionEnvelope{msg: types.SessionMessage{EventMessage: types.EventMessage{OddsChange: msg}}, ack: ack, settled: settled})
	case types.BetStop:
		admitted = o.sendFinal(ctx, sessionEnvelope{msg: types.SessionMessage{EventMessage: types.EventMessage{BetStop: msg}}, ack: ack, settled: settled})
	case types.BetCancel:
		admitted = o.sendFinal(ctx, sessionEnvelope{msg: types.SessionMessage{EventMessage: types.EventMessage{BetCancel: msg}}, ack: ack, settled: settled})
	case types.BetSettlement:
		admitted = o.sendFinal(ctx, sessionEnvelope{msg: types.SessionMessage{EventMessage: types.EventMessage{BetSettlement: msg}}, ack: ack, settled: settled})
	case types.FixtureChangeMessage:
		admitted = o.sendFinal(ctx, sessionEnvelope{msg: types.SessionMessage{EventMessage: types.EventMessage{FixtureChange: msg}}, ack: ack, settled: settled})
	case types.RollbackBetSettlement:
		admitted = o.sendFinal(ctx, sessionEnvelope{msg: types.SessionMessage{EventMessage: types.EventMessage{RollbackBetSettlement: msg}}, ack: ack, settled: settled})
	case types.RollbackBetCancel:
		admitted = o.sendFinal(ctx, sessionEnvelope{msg: types.SessionMessage{EventMessage: types.EventMessage{RollbackBetCancel: msg}}, ack: ack, settled: settled})
	default:
		// Unrecognized built type: treat as unparsable and DO NOT
		// advance the cursor — we can't claim we processed a message
		// we can't categorize. Deferred endProcessing fires with
		// time.Time{}, matching the BuildMessage-failure shape.
		unparsableMsg := o.feedMessageFactory.BuildUnparsableMessage(ctx, feedMessage)
		o.emitUnparsable(ctx, unparsableMsg, errFeedMessageDecode, ack, emitRaw, rawMsg)
		return
	}

	// Advance LastProcessedMessageGenTimestamp ONLY when the message was
	// actually admitted downstream. A ctx-cancelled send (graceful-close
	// deadline, shutdown) delivered NOTHING and acked NOTHING, so claiming
	// its gen-timestamp as "processed" would falsely advance the cursor —
	// calculateTiming would then see a spuriously recent processed cursor
	// and could delay or suppress processing-queue-delay recovery. On a
	// failed send the deferred endProcessing(time.Time{}) fires instead
	// (no cursor advance), matching the BuildMessage-failure convention.
	if admitted {
		endProcessing(feedMessage.Timestamp.Created)
	}
}

// recoveryRequestID returns the recovery request id a feed message
// carries: only the replay of a recovery sets it (live messages have none).
func recoveryRequestID(msg types.BasicMessage) (int, bool) {
	var id *int
	switch m := msg.(type) {
	case *feedXML.OddsChange:
		id = m.RequestID
	case *feedXML.BetSettlement:
		id = m.RequestID
	case *feedXML.FixtureChange:
		id = m.RequestID
	case *feedXML.BetStop:
		id = m.RequestID
	case *feedXML.BetCancel:
		id = m.RequestID
	case *feedXML.RollbackBetSettlement:
		id = m.RequestID
	case *feedXML.RollbackBetCancel:
		id = m.RequestID
	}
	if id == nil {
		return 0, false
	}
	return *id, true
}

// send pushes a sessionEnvelope to the output channel under ctx-bounded
// backpressure. Replaces the bare `o.msgCh <- ...` pattern that risks
// panicking on a closed channel during shutdown. On ctx cancellation the
// envelope — and its ack — is dropped undelivered: the broker releases
// the unacked delivery when the AMQP channel closes. Reports whether the
// envelope was admitted; callers whose ack rides THIS envelope may
// ignore the result (a failed send simply never acks), but callers that
// send a FOLLOW-UP ack-bearing envelope must abort when an earlier
// required envelope (the raw side-channel) failed admission.
func (o *oddsFeedSessionImpl) send(ctx context.Context, env sessionEnvelope) bool {
	select {
	case o.msgCh <- env:
		return true
	case <-ctx.Done():
		return false
	}
}

// sendFinal is send for the envelope that ends a delivery: while one with a
// settled func is on its way to the client and not settled, it is counted in
// unsettled, which the alives the session reports read.
func (o *oddsFeedSessionImpl) sendFinal(ctx context.Context, env sessionEnvelope) bool {
	if env.settled == nil {
		return o.send(ctx, env)
	}
	o.unsettled.Add(1)
	o.gate.handOver()
	settled := env.settled
	env.settled = func() {
		defer o.unsettled.Add(-1)
		settled()
		// after the fact of the message: a completion that waited for it goes after it
		o.gate.settle()
	}
	if o.send(ctx, env) {
		return true
	}
	o.unsettled.Add(-1)
	o.gate.handBack()
	return false
}

// settlementKey identifies the recovery request a session's settlement is for: the
// producer that owns the request and its id. The ids of two producers, or of another
// client's request, may coincide; they are never one request.
type settlementKey struct{ producerID, requestID int }

// pendingEntry is the state of one request's settlement: reserved before the receipt is
// told, then the gate's waiter once the delivery is handed over.
type pendingEntry struct {
	waiter uint64 // the gate's id of the waiter, 0 while none is registered
	ended  bool   // the recovery ended before the waiter was registered
}

// pendingSettlements are the requests whose settlement through a snapshot_complete is
// reserved or registered with the gate and not posted yet, at most one each. A request is
// reserved before its receipt is told, so the end of the recovery (which may come the
// moment the receipt has been handled) always finds it; and when the recovery ends, or the
// session stops, its waiter leaves the gate: a subscriber that is stalled cannot make the
// gate grow with the settlements of recoveries that are over.
type pendingSettlements struct {
	mu  sync.Mutex
	ids map[settlementKey]*pendingEntry
	// closed says the session has stopped: nothing is reserved any more.
	closed bool
}

// reserve registers the request and reports whether it was not registered already.
func (p *pendingSettlements) reserve(k settlementKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	if _, dup := p.ids[k]; dup {
		return false
	}
	if p.ids == nil {
		p.ids = make(map[settlementKey]*pendingEntry)
	}
	p.ids[k] = &pendingEntry{}
	return true
}

// release drops the reservation of a request that is not awaited after all.
func (p *pendingSettlements) release(k settlementKey) {
	p.mu.Lock()
	delete(p.ids, k)
	p.mu.Unlock()
}

// attach is called with the gate's id of the request's waiter. It reports false when the
// recovery ended meanwhile (the reservation is gone: the waiter is to be cancelled).
func (p *pendingSettlements) attach(k settlementKey, waiter uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.ids[k]
	if e == nil || e.ended {
		delete(p.ids, k)
		return false
	}
	e.waiter = waiter
	return true
}

// begin reports whether the registration of the request's waiter may go on: false when the
// recovery has ended (or the session stopped) since it was reserved; the reservation is
// then dropped.
func (p *pendingSettlements) begin(k settlementKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.ids[k]
	if e == nil || e.ended {
		delete(p.ids, k)
		return false
	}
	return true
}

func (p *pendingSettlements) remove(k settlementKey) {
	p.mu.Lock()
	delete(p.ids, k)
	p.mu.Unlock()
}

// end takes the request out: it returns the waiter to cancel (0 for none). A request still
// reserved without a waiter is marked ended, and begin or attach then refuses it.
func (p *pendingSettlements) end(k settlementKey) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.ids[k]
	if e == nil {
		return 0
	}
	if e.waiter == 0 {
		e.ended = true
		return 0
	}
	delete(p.ids, k)
	return e.waiter
}

// closeAll stops the reservations and returns every waiter still registered.
func (p *pendingSettlements) closeAll() []uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	var ws []uint64
	for _, e := range p.ids {
		if e.waiter != 0 {
			ws = append(ws, e.waiter)
		}
	}
	p.ids = nil
	return ws
}

// requestEnded is told that the recovery of the request is over, however it ended: the
// settlement the session still holds for it is cancelled, for nothing awaits it.
func (o *oddsFeedSessionImpl) requestEnded(producerID, requestID int) {
	if w := o.pending.end(settlementKey{producerID, requestID}); w != 0 {
		o.gate.cancel(w)
	}
}

// releaseSettlements cancels the settlements still waiting in the gate: the session stops,
// and the pump settles nothing more.
func (o *oddsFeedSessionImpl) releaseSettlements() {
	for _, w := range o.pending.closeAll() {
		o.gate.cancel(w)
	}
	o.gate.stop() // the waiters of the recovery's ends go with them
}

// settleThroughMarker finishes the delivery of a snapshot_complete whose receipt was told: it
// hands over the raw envelope (extended data), which carries the ack, as a message of the
// stream, or acks at once without one; then, once every message handed to the pump up to and
// including it has been admitted to the subscription's buffer, it has the recovery told that
// the session has settled through the marker. That is posted from the session's ordered
// worker, never from the pump's goroutine, which it must not be able to wedge (see notes).
func (o *oddsFeedSessionImpl) settleThroughMarker(ctx context.Context, producerID, requestID int, settle, reserved, emitRaw bool, rawMsg *types.RawFeedMessage, ack func()) {
	if emitRaw {
		raw := sessionEnvelope{msg: types.SessionMessage{RawFeedMessage: cloneRawEnvelope(rawMsg)}, ack: ack, settled: func() {}}
		if !o.sendFinal(ctx, raw) {
			if reserved {
				o.pending.release(settlementKey{producerID, requestID})
			}
			return // shutdown: delivery stays unacked and the marker unsettled; the session is going
		}
	} else {
		runAck(ack)
	}
	// a settlement is registered only for a request the recovery awaits, and once per request
	// while it is pending: a marker of another client's request, or a repeat, changes
	// nothing, and cannot grow the gate behind a slow subscriber
	key := settlementKey{producerID, requestID}
	if !settle || !reserved || !o.pending.begin(key) {
		if reserved && !settle {
			o.pending.release(key)
		}
		return
	}
	id := o.gate.after(func() {
		o.notes.post(func() {
			defer o.pending.remove(key)
			if err := o.recoveryMessageProcessor.OnSnapshotCompleteSettled(ctx, o.sessionID, producerID, requestID); err != nil {
				o.logger.WithError(err).
					WithField("producer_id", producerID).
					WithField("request_id", requestID).
					Debug("session: settlement of a snapshot_complete not admitted to recovery")
			}
		})
	}, func() {}, func() {})
	if !o.pending.attach(key, id) {
		o.gate.cancel(id) // the recovery ended while the waiter was being registered
	}
}

// afterHandedSettled runs fn once every message the session handed to the pump up to the
// time fn is handled has been admitted to the public buffer and acked: the recovery markers
// are queued by it, so a marker never overtakes a message of the stream that was handed over
// before the recovery's end was known. It holds no delivery (nothing is acked later because
// of it). fn must not block.
//
// While the session's loop runs, the end is handled on the loop between two deliveries, not
// at once on the caller's goroutine: a message the loop is building when the end is told is
// counted (handed over) before the end is looked at, so no replay message the session took
// can come after the marker. With no loop running (it exited, or the session is a test's) fn
// is handled directly.
func (o *oddsFeedSessionImpl) afterHandedSettled(fn func()) {
	if o.notices.add(fn) {
		return
	}
	o.runNotice(fn)
}

// runNotice handles an end: fn runs now when nothing is waiting, else on the pump's goroutine
// after the last message handed over so far.
func (o *oddsFeedSessionImpl) runNotice(fn func()) {
	o.gate.after(fn, func() {}, func() {})
}

// endNotices passes the ends of recoveries to the session's loop.
type endNotices struct {
	mu      sync.Mutex
	running bool
	pending []func()
	// wake tells an idle loop there is something to handle; created by begin.
	wake chan struct{}
}

// begin says the loop is running.
func (q *endNotices) begin() {
	q.mu.Lock()
	q.running = true
	q.wake = make(chan struct{}, 1)
	q.mu.Unlock()
}

// add queues fn for the loop and reports true, or false when no loop is running.
func (q *endNotices) add(fn func()) bool {
	q.mu.Lock()
	if !q.running {
		q.mu.Unlock()
		return false
	}
	q.pending = append(q.pending, fn)
	wake := q.wake
	q.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
	return true
}

// run handles what is queued, in order.
func (q *endNotices) run(handle func(func())) {
	q.mu.Lock()
	fns := q.pending
	q.pending = nil
	q.mu.Unlock()
	for _, fn := range fns {
		handle(fn)
	}
}

// finish handles what is left and stops accepting: later ends are handled by their callers.
// An end told while the batch is being handed over is queued behind it and handled here too:
// the queue stops accepting only when it is seen empty under its lock, so no end of a caller
// can get ahead of one that was told before it.
func (q *endNotices) finish(handle func(func())) {
	for {
		q.mu.Lock()
		fns := q.pending
		q.pending = nil
		if len(fns) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		q.mu.Unlock()
		for _, fn := range fns {
			handle(fn)
		}
	}
}

// noteQueue runs functions one after the other, in the order they were posted, on a goroutine
// that exists only while something waits. post never blocks, so it is safe to call from the
// subscription pump, which a blocked call (the recovery's inbox full) must not wedge.
type noteQueue struct {
	mu      sync.Mutex
	pending []func()
	running bool
}

func (q *noteQueue) post(fn func()) {
	q.mu.Lock()
	q.pending = append(q.pending, fn)
	if q.running {
		q.mu.Unlock()
		return
	}
	q.running = true
	q.mu.Unlock()
	go q.run()
}

func (q *noteQueue) run() {
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		fn := q.pending[0]
		q.pending[0] = nil
		q.pending = q.pending[1:]
		q.mu.Unlock()
		fn()
	}
}

// completionGate counts the messages a session hands to the pump and the ones that
// settled. The pump settles them in the order they were handed, so "the first n have
// settled" is a count.
//
// What waits for a count runs in one order: the waiters a settlement makes ready run on the
// pump's goroutine, one after the other, and a function asked for while that runs, even one
// the gate would run at once, goes behind them, run by the same goroutine. Nothing overtakes
// a waiter that was ready first.
type completionGate struct {
	mu      sync.Mutex
	handed  uint64
	settled uint64
	waiting []gateWaiter
	nextID  uint64
	// runq is what is to run, in order; running says a goroutine is running it.
	runq    []gateWaiter
	running bool
	// stopped is set once the pump that settles is gone: nothing settles any more.
	stopped bool
}

type gateWaiter struct {
	id    uint64
	until uint64
	fn    func()
	done  func()
}

func (g *completionGate) handOver() {
	g.mu.Lock()
	g.handed++
	g.mu.Unlock()
}

// handBack takes back a message that was not handed over after all (a cancelled send).
func (g *completionGate) handBack() {
	g.mu.Lock()
	g.handed--
	g.mu.Unlock()
}

func (g *completionGate) settle() {
	g.mu.Lock()
	g.settled++
	for len(g.waiting) > 0 && g.waiting[0].until <= g.settled {
		g.runq = append(g.runq, g.waiting[0])
		g.waiting = g.waiting[1:]
	}
	g.drain()
}

// after runs fn once every message handed over so far has settled. It returns the id the
// waiter can be cancelled by, 0 when fn is ready at once (it is queued to run, not
// cancellable).
//
// hold runs when the waiter is kept, and release when it is done (it ran, or was cancelled).
// Both production calls pass no-ops: they are seams for the tests of the gate's bookkeeping.
func (g *completionGate) after(fn func(), hold, release func()) uint64 {
	g.mu.Lock()
	if g.settled >= g.handed {
		g.runq = append(g.runq, gateWaiter{fn: fn, done: func() {}})
		g.drain()
		return 0
	}
	if g.stopped {
		g.mu.Unlock() // nothing settles it any more: it is not kept
		return 0
	}
	hold()
	g.nextID++
	id := g.nextID
	g.waiting = append(g.waiting, gateWaiter{id: id, until: g.handed, fn: fn, done: release})
	g.mu.Unlock()
	return id
}

// cancel takes the waiter that has not become ready out: fn never runs, release does. It
// reports whether the waiter was still waiting.
func (g *completionGate) cancel(id uint64) bool {
	if id == 0 {
		return false
	}
	g.mu.Lock()
	i := slices.IndexFunc(g.waiting, func(w gateWaiter) bool { return w.id == id })
	if i < 0 {
		g.mu.Unlock()
		return false
	}
	w := g.waiting[i]
	g.waiting = slices.Delete(g.waiting, i, i+1)
	g.mu.Unlock()
	w.done()
	return true
}

// stop is told that the pump is gone: what still waits for a settlement is dropped, fn
// never runs and release does, and what is asked for later and would have to wait is not
// kept. Without it the waiters of a subscription that ended (a marker overflow, an abort)
// stay in the gate of a session nobody runs any more.
func (g *completionGate) stop() {
	g.mu.Lock()
	g.stopped = true
	ws := g.waiting
	g.waiting = nil
	g.mu.Unlock()
	for _, w := range ws {
		w.done()
	}
}

// drain runs what is queued, in order, unless another goroutine already does; g.mu is held on
// entry and released on return.
func (g *completionGate) drain() {
	if g.running {
		g.mu.Unlock()
		return
	}
	g.running = true
	for len(g.runq) > 0 {
		w := g.runq[0]
		g.runq[0] = gateWaiter{}
		g.runq = g.runq[1:]
		g.mu.Unlock()
		w.fn()
		w.done()
		g.mu.Lock()
	}
	g.running = false
	g.mu.Unlock()
}

// sendRawSideChannel publishes the extended-data raw envelope with a nil
// ack, reporting whether it was admitted. Callers invoke it AFTER the SDK
// has finished reading the shared decoded message (BuildMessage /
// recovery handlers) — the raw envelope exposes that same memory to
// consumers — and BEFORE sending the parsed or unparsable envelope that
// carries the delivery ack. o.msgCh is FIFO, so the raw is admitted to
// the public buffer first and the ack (fired on the later envelope's
// admission) can never precede it. On a false return the caller MUST NOT
// send the ack-bearing envelope: acking a delivery whose required raw
// was never admitted would break the raw-before-parsed half of the
// NEXT.md §0.6 contract — leaving the delivery unacked hands it back to
// the broker for redelivery instead.
func (o *oddsFeedSessionImpl) sendRawSideChannel(ctx context.Context, rawMsg *types.RawFeedMessage) bool {
	return o.send(ctx, sessionEnvelope{msg: types.SessionMessage{RawFeedMessage: cloneRawEnvelope(rawMsg)}})
}

// cloneRawEnvelope decouples the raw envelope handed to consumers from
// the SDK's backing payload buffer. types.RawFeedMessage exposes the
// bytes as a public FIELD (BasicFeedMessage.RawMessage), while the
// parsed/unparsable message built from the same delivery retains the
// original slice — its RawMessage() accessor clones on READ, which
// protects nothing when the backing store itself is mutable through the
// raw envelope. Without this copy, a consumer writing to
// raw.RawMessage would tamper with what the later parsed message's
// RawMessage() returns, and could race its readers. One copy per
// delivery, paid only when extended-data reporting is enabled. The
// embedded RoutingKey pointer and decoded Message stay shared — those
// are read-only by contract; the finding is the byte buffer.
func cloneRawEnvelope(rawMsg *types.RawFeedMessage) *types.RawFeedMessage {
	cp := *rawMsg
	cp.RawMessage = append([]byte(nil), rawMsg.RawMessage...)
	return &cp
}

// dropDelivery terminally handles a delivery that yields NO parsed
// envelope (nil FeedMessage, alive, disabled/out-of-scope producer,
// admitted snapshot_complete). With extended-data reporting on, the raw
// envelope is the delivery's only output and carries the ack, so it fires
// only once the raw is admitted to the public buffer — never
// acked-then-lost; otherwise it is a bare ack.
func (o *oddsFeedSessionImpl) dropDelivery(ctx context.Context, emitRaw bool, rawMsg *types.RawFeedMessage, ack func()) {
	if emitRaw {
		o.send(ctx, sessionEnvelope{msg: types.SessionMessage{RawFeedMessage: cloneRawEnvelope(rawMsg)}, ack: ack})
		return
	}
	runAck(ack)
}

// emitUnparsable handles in-band parse/build failures per the configured
// ExceptionStrategy. Under StrategyCatch (default) it emits an
// UnparsableMessage to the consumer, the delivery's ack riding the
// envelope; when extended-data reporting is on it publishes the raw
// side-channel FIRST (nil ack) so the raw is admitted before the ack
// fires. Under StrategyThrow it records the cause and triggers shutdown
// (the goroutine exits, msgCh closes, the pump observes Err() and aborts
// the subscription) — the delivery stays unacked on purpose (the session
// terminated without handling it) and the raw is deliberately NOT emitted,
// since the unacked delivery will be redelivered and re-reported.
func (o *oddsFeedSessionImpl) emitUnparsable(ctx context.Context, unparsable types.UnparsableMessage, cause error, ack func(), emitRaw bool, rawMsg *types.RawFeedMessage) {
	if o.exceptionStrategy == StrategyThrow {
		o.setErr(cause)
		if o.closeFn != nil {
			o.closeFn()
		}
		return
	}
	if emitRaw {
		if !o.sendRawSideChannel(ctx, rawMsg) {
			// Raw admission failed (shutdown): do NOT send the
			// ack-bearing unparsable envelope — see sendRawSideChannel.
			return
		}
	}
	// counted like any message the client is handed: a snapshot_complete taken after it
	// waits for it, as it does for a replay message that could be parsed
	o.sendFinal(ctx, sessionEnvelope{msg: types.SessionMessage{UnparsableMessage: unparsable}, ack: ack, settled: func() {}})
}

func newSession(
	rabbitMQClient *feed.Client,
	producerManager *producer.Manager,
	cacheManager *cache.Manager,
	feedMessageFactory *factory.FeedMessageFactory,
	recoverMessageProcessor recoveryMessageProcessor,
	exchangeName string,
	sportIDPrefix string,
	isReplay bool,
	logger *log.Logger,
	exceptionStrategy ExceptionStrategy,
	amqpPrefetch int,
) sdkOddsFeedSession {
	consumer := feed.NewChannelConsumer(
		rabbitMQClient,
		feedMessageFactory,
		logger,
		exchangeName,
		sportIDPrefix,
		amqpPrefetch,
	)
	return newSessionOver(consumer, producerManager, cacheManager, feedMessageFactory, recoverMessageProcessor,
		exchangeName, sportIDPrefix, isReplay, logger, exceptionStrategy)
}

// newSessionOver is a session over the channel consumer, wired to the recovery as
// newSession wires it.
func newSessionOver(
	consumer *feed.ChannelConsumer,
	producerManager *producer.Manager,
	cacheManager cacheNotifier,
	feedMessageFactory *factory.FeedMessageFactory,
	recoverMessageProcessor recoveryMessageProcessor,
	exchangeName string,
	sportIDPrefix string,
	isReplay bool,
	logger *log.Logger,
	exceptionStrategy ExceptionStrategy,
) sdkOddsFeedSession {
	sessionID := uuid.New()
	var gone *sessionGone
	if !isReplay {
		// A lost channel loses the exclusive queue and everything
		// published until the rebind; the recovery manager closes that
		// gap once the queue is back. Replay traffic is historical — a
		// replay queue loss has no live gap to recover, so replay
		// sessions stay silent.
		consumer.SetChannelLostHook(func(_ types.MessageInterest, _ time.Time, gen uint64) {
			recoverMessageProcessor.OnFeedChannelLost(sessionID, gen)
		})
		consumer.SetChannelBoundHook(func(gen uint64) { recoverMessageProcessor.OnFeedChannelRestored(sessionID, gen) })
		consumer.SetChannelRestoredHook(func(gen uint64) { recoverMessageProcessor.OnFeedChannelRestored(sessionID, gen) })
		gone = &sessionGone{}
		consumer.SetConsumerGoneHook(gone.consumerExited)
		consumer.SetChannelResetDoneHook(func(number uint64, replaced bool, ended, gen uint64) {
			recoverMessageProcessor.OnFeedChannelResetDone(sessionID, number, replaced, ended, gen)
		})
	}
	impl := &oddsFeedSessionImpl{
		channelConsumer:          consumer,
		producerManager:          producerManager,
		cacheManager:             cacheManager,
		feedMessageFactory:       feedMessageFactory,
		recoveryMessageProcessor: recoverMessageProcessor,
		exchangeName:             exchangeName,
		sportIDPrefix:            sportIDPrefix,
		sessionID:                sessionID,
		isReplay:                 isReplay,
		logger:                   logger,
		exceptionStrategy:        exceptionStrategy,
		msgCh:                    make(chan sessionEnvelope),
		gone:                     gone,
	}
	if gone != nil {
		gone.post = impl.postGone
	}
	return impl
}

// postGone tells the recovery the session's end, through the ordered worker: a settlement
// the pump's last deliveries posted reaches the recovery before it. It returns when the end
// is told, as the end always was: a close that waited for the loop or the pump returns
// with it told.
func (o *oddsFeedSessionImpl) postGone() {
	done := make(chan struct{})
	o.notes.post(func() {
		defer close(done)
		o.recoveryMessageProcessor.OnFeedSessionGone(o.sessionID)
	})
	<-done
}

// sessionGone tells the recovery that a session has ended once its channel consumer has
// exited, its loop has processed what the consumer handed over, and the pump that reads
// the stream (if one does) has returned: a graceful close stops the consumer first, the
// loop drains after it and the pump after the loop, and a snapshot_complete among what
// they drain must reach the recovery, together with the settlement through it, before
// the end, or a recovery that waits only for the session would end without it, or take a
// close for a delivery it was not. nil does nothing: a replay session tells nothing.
type sessionGone struct {
	mu                 sync.Mutex
	consumer, loopDone bool
	pump, pumpDone     bool
	posted             bool
	post               func()
	// told is closed once the end has been told (post returned); created on first use.
	told chan struct{}
}

// toldCh is closed when the end has been told to the recovery.
func (g *sessionGone) toldCh() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.told == nil {
		g.told = make(chan struct{})
	}
	return g.told
}

// consumerExited says the channel consumer has exited for good.
func (g *sessionGone) consumerExited() { g.arrive(func() { g.consumer = true }) }

// loopExited says the session's loop has exited.
func (g *sessionGone) loopExited() { g.arrive(func() { g.loopDone = true }) }

// pumpAttach says a pump reads the stream: the end waits for it to return. A session no
// pump reads (one whose subscription was never admitted) has nothing to settle.
func (g *sessionGone) pumpAttach() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.pump = true
	g.mu.Unlock()
}

// pumpExited says the pump has returned.
func (g *sessionGone) pumpExited() { g.arrive(func() { g.pumpDone = true }) }

func (g *sessionGone) arrive(mark func()) {
	if g == nil {
		return
	}
	g.mu.Lock()
	mark()
	both := g.consumer && g.loopDone && (!g.pump || g.pumpDone) && !g.posted
	if both {
		g.posted = true
	}
	g.mu.Unlock()
	if both {
		g.post()
		g.mu.Lock()
		if g.told == nil {
			g.told = make(chan struct{})
		}
		close(g.told)
		g.mu.Unlock()
	}
}
