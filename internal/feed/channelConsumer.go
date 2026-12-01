package feed

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/oddin-gg/gosdk/internal/factory"
	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/utils"
	"github.com/oddin-gg/gosdk/types"
)

const (
	emptyPosition = "-"

	// defaultPrefetch caps the unacked-deliveries window per consumer. With
	// auto-ack the broker considered every delivery acked instantly, so this
	// had no effect. With manual-ack (Phase 4 §0.6), this is the real
	// backpressure knob — beyond this, the broker stops delivering until the
	// consumer drains and acks.
	defaultPrefetch = 1000

	// oversizedRetainBytes bounds how much of a payload REJECTED for
	// exceeding feedXML.MaxFeedMessageBytes is retained on the resulting
	// UnparsableMessage — enough prefix for diagnosis; the full body is
	// deliberately not kept (see the decode-failure branch in
	// processDelivery).
	oversizedRetainBytes = 64 << 10
)

// QueueEnvelope pairs a decoded message with the ack for the AMQP
// delivery it came from. Ack ownership travels WITH the message down the
// pipeline (consumer → session → subscription pump): the broker is
// acknowledged only by whichever stage terminally handles the message —
// the pump, after the message lands in the public subscription buffer,
// or the session, when it intentionally consumes/drops it (alive
// handling, out-of-scope filtering). A delivery abandoned mid-pipeline
// by an abrupt shutdown is simply never acked — and never redelivered
// either: the queue is exclusive and auto-delete, so it dies with the
// channel and takes every unacked and not-yet-delivered message with
// it. That gap is closed by snapshot recovery (see onChannelLost), not
// by the broker.
type QueueEnvelope struct {
	Msg *types.QueueMessage
	// Gen is the generation of the queue the delivery was taken from: 1 for the
	// first channel the consumer bound, and one more for each channel that
	// replaced a lost or reset one. It is the consumer's own count, and says
	// which queue the delivery is evidence of whatever order it is handled in.
	Gen uint64
	// Ack acknowledges the underlying delivery (idempotence is NOT
	// provided — call at most once). Errors are logged inside; nil only
	// in tests that fabricate envelopes.
	Ack func()
}

// channelOpener is the narrow surface ChannelConsumer needs from the
// feed Client: create an AMQP channel with the queue declared, routing
// keys bound, and consumption started. *Client satisfies it; the seam
// keeps the consumer unit-testable without a live broker.
type channelOpener interface {
	CreateChannel(ctx context.Context, routingKeys []string, exchangeName string, prefetch int) (<-chan amqp.Delivery, amqpChannel, error)
}

// amqpChannel is the narrow surface the consumer needs from an AMQP
// channel: closing it (which also deletes the exclusive autoDelete
// queue) and being told when the broker or the connection closed it or
// cancelled the consumer (which is how a lost queue is detected without
// depending on the consume loop's progress — see watchChannel).
// *amqp.Channel satisfies it; the seam lets tests observe Close ordering
// and inject a loss without standing up a live broker. A nil interface
// (no channel) is tolerated everywhere.
type amqpChannel interface {
	Close() error
	NotifyClose(chan *amqp.Error) chan *amqp.Error
	NotifyCancel(chan string) chan string
}

// ChannelConsumer drains AMQP deliveries, decodes them, and admits decoded
// messages into an outgoing channel under ctx-cancellable backpressure.
// It does NOT ack on admission — the ack closure rides the envelope and
// fires only when the message reaches the public subscription buffer (or
// is intentionally dropped downstream). On connection drops the AMQP
// delivery channel closes; the consumer loop transparently waits for the
// Client to reconnect and re-creates its consumer channel.
type ChannelConsumer struct {
	client             channelOpener
	feedMessageFactory *factory.FeedMessageFactory
	logger             *log.Logger
	exchangeName       string
	sportIDPrefix      string

	prefetch int

	// onChannelLost, when set, is called exactly once per lost channel,
	// with this consumer's message interest and the instant the loss was
	// detected. It fires the moment the loss is seen — from the channel
	// watcher on NotifyClose/NotifyCancel, or from run() when the
	// deliveries channel closes, whichever is first — for any reason
	// other than drain/ctx, BEFORE the channel is torn down and BEFORE
	// the reopen starts. The exclusive auto-delete queue died with the
	// channel and everything published until the rebind is lost; the
	// recovery layer takes the producers this consumer serves down and
	// recovers from what the session had finished, so no alive processed
	// after the loss can move the recovery past the gap.
	// gen is the generation of the channel that was lost.
	onChannelLost func(mi types.MessageInterest, lostAt time.Time, gen uint64)

	// onChannelRestored, when set, is called from run() right after a
	// lost channel has been re-declared and re-bound — before any
	// delivery on it is processed. The recovery layer holds a snapshot
	// recovery back until every lost consumer in the producer's scope
	// has reported this: a replay published before the queue exists
	// routes nowhere, and its snapshot_complete with it.
	// gen is the generation of the replacement.
	onChannelRestored func(gen uint64)

	// onChannelBound, when set, is called once from Open, after the first
	// channel is created and before the loop that can lose it starts: the
	// queue is bound, and no loss is reported before this returns.
	// gen is the generation of the first channel.
	onChannelBound func(gen uint64)

	// onConsumerGone, when set, is called once when run() exits for
	// good (close, drain, or a reopen abandoned on ctx). A consumer that
	// is gone needs no queue, so it must stop holding recoveries back.
	onConsumerGone func()

	// onResetDone, when set, is called once for every Reset, with the
	// number it was given. replaced is true when the channel was closed
	// and a new one is declared and bound, and false when there was no
	// channel to close (never opened, closed, shutting down or draining),
	// in which case nothing was reopened. For true it runs on run()'s
	// goroutine after the queue is bound again and before the new
	// channel's watcher is armed; for false it runs on Reset's caller. ended is
	// the generation of the channel the reset closed and gen the generation of
	// the channel that is bound now: for replaced they differ by one, and for a
	// reset that replaced nothing both are the generation current then (0 when no
	// channel was ever bound).
	onResetDone func(number uint64, replaced bool, ended, gen uint64)

	// Channel-loss log throttle, guarded by lossMu (the watcher and run
	// goroutines both report). A peer that cancels the consumer as fast
	// as it is re-declared would otherwise drive one Warn per round
	// trip; the hook itself stays unconditional (the recovery side
	// coalesces).
	lossMu           sync.Mutex
	lastLossWarnAt   time.Time
	suppressedLosses int

	// gone is set just before the consumer-gone report; a loss reported
	// afterwards would re-enter the manager's ledger with nothing left
	// to settle it. run joins the watcher before setting this, so the
	// flag only guards paths that could be added later.
	gone atomic.Bool

	mu              sync.Mutex
	outgoing        chan QueueEnvelope
	closeFn         context.CancelFunc
	messageInterest *types.MessageInterest
	routingKeys     []string
	loopCtx         context.Context
	closeOnce       sync.Once
	closed          chan struct{}
	wg              sync.WaitGroup

	// opening is non-nil while Open runs and closes when Open returns.
	// A Close that arrives meanwhile waits for it, so the shutdown sees
	// the loop Open started and tears down the channel Open created.
	// Guarded by mu.
	opening chan struct{}

	// cancelOpen cancels the context Open derived for the initial channel
	// setup. Close's shutdown calls it before waiting on opening, so an
	// Open parked in CreateChannel cannot hold the shutdown. Set with
	// opening, guarded by mu.
	cancelOpen context.CancelFunc

	// current is the AMQP channel the loop consumes from, nil while it is
	// being replaced. Reset closes it. Guarded by mu.
	current amqpChannel

	// resetting holds the numbers of the resets under way, oldest first;
	// empty when none is. While it is not empty the closing of the channel
	// is the consumer's own: neither the watcher nor run() reports it as a
	// loss, and run() reopens without the dwell backoff. run() empties it
	// once the replacement is bound. Guarded by mu.
	resetting []uint64

	// resetEpoch counts the channels Reset closed. A delivery remembers the
	// count of the channel generation it came from: its late ack on a closed
	// channel is expected when the count has moved. Atomic.
	resetEpoch atomic.Uint64

	// chanEpoch is the value of resetEpoch when the current channel was
	// installed. Every delivery of that channel carries it, also one taken
	// while a Reset is closing the channel, after the Reset moved resetEpoch.
	// Guarded by mu.
	chanEpoch uint64

	// gen is the generation of the current channel: 1 once the first is bound,
	// and one more at each install of a replacement, a loss's or a reset's. Every
	// delivery of a channel carries the generation it was installed with, and the
	// hooks of its loss, its restoring and the reset that replaced it report it.
	// Guarded by mu.
	gen uint64

	// resetSig is closed by the Reset that begins a round, and replaced
	// (by nil, made again on demand) when that round's replacement is
	// installed. It belongs to one channel generation: a handoff of a
	// delivery of that channel that is still parked when it closes is
	// dropped, so run() can go on to bind the replacement. Guarded by mu.
	resetSig chan struct{}

	// shutdown is set, under mu, when Close's shutdown begins. An Open
	// that finds it set creates no channel and starts no loop. Guarded
	// by mu.
	shutdown bool

	// drainCh implements graceful close (NEXT.md §8 Subscriptions):
	// closing it stops INTAKE — consume() returns at its next select
	// iteration, so the delivery currently being processed completes
	// its full decode + admit cycle first (processing is
	// synchronous within one loop iteration) — and run() exits instead
	// of re-opening the AMQP channel. Contrast with closeFn (abrupt):
	// cancelling the loop ctx aborts the in-flight admit and Nacks.
	drainOnce sync.Once
	drainCh   chan struct{}

	// Settlement accounting: unsettledN counts deliveries handed to the
	// session whose terminal disposition (ack on public-buffer
	// admission, drop-ack, or nack) has not yet fired. Graceful close
	// waits (bounded) for it to reach zero BEFORE the AMQP channel —
	// and with it the exclusive autoDelete queue — is torn down:
	// closing earlier forfeited redelivery for anything still unacked,
	// so a delivery stuck behind a full public buffer at drain time was
	// silently lost.
	//
	// Counter + broadcast channel rather than a sync.WaitGroup: a
	// WaitGroup can only be waited from a dedicated blocked goroutine,
	// which leaked forever whenever the pipeline abandoned a delivery
	// undelivered (its disposition then never fires — e.g. the public
	// pump exits on pumpStop while holding an envelope, or envelopes
	// remain queued between session and pump at teardown). The counter
	// lets CloseGraceful select on settledSignal() bounded by ctx and
	// report an honest not-settled result with nothing left behind.
	settleMu   sync.Mutex
	unsettledN int
	settleCh   chan struct{} // non-nil while a waiter is registered; closed + cleared when unsettledN hits 0

	// gracefulCh holds the AMQP channel across a graceful drain: run()
	// hands it over instead of closing it, and runShutdown closes it
	// after serializing against any in-flight Ack. Guarded by mu.
	gracefulCh amqpChannel

	// ackMu serializes a delivery's d.Ack against the graceful-teardown
	// gch.Close so the two never run concurrently on the same
	// *amqp.Channel (amqp091 does NOT mutually serialize Close and Ack —
	// Close's send path does not take the channel mutex that Ack takes).
	// chClosed, set under ackMu once the graceful channel is closed, tells
	// a late ack to skip d.Ack: the exclusive autoDelete queue is already
	// gone, so the ack would only return ErrClosed, and skipping keeps it
	// off a closed channel. This lets teardown key the close on "is an Ack
	// genuinely executing" (holds ackMu) rather than "have all deliveries
	// settled" — abandoned envelopes whose ack closure will NEVER run no
	// longer block the close, so the channel + queue can't leak.
	ackMu    sync.Mutex
	chClosed bool
}

// errConsumerClosed is what Open returns after Close's shutdown has begun.
// No consumer started, so no consumer-gone report follows: the caller that
// sees the error owns the cleanup for its own registration.
var errConsumerClosed = errors.New("feed: consumer closed")

// SetChannelLostHook installs the callback invoked once per lost
// consumer channel (see onChannelLost). The callback receives this
// consumer's message interest, so the recovery layer can scope its
// reaction to the producers this consumer serves, and the instant the
// loss was detected. Must be called before Open.
func (c *ChannelConsumer) SetChannelLostHook(fn func(mi types.MessageInterest, lostAt time.Time, gen uint64)) {
	c.onChannelLost = fn
}

// SetChannelRestoredHook installs the callback run() invokes after a
// lost channel has been re-declared and re-bound (see onChannelRestored).
// Must be called before Open.
func (c *ChannelConsumer) SetChannelRestoredHook(fn func(gen uint64)) { c.onChannelRestored = fn }

// ReportChannelBound tells the bound hook that the consumer's queue is bound. Open
// calls it once; it is exported so the session's wiring can be exercised without a
// broker.
func (c *ChannelConsumer) ReportChannelBound() {
	if c.onChannelBound == nil || c.gone.Load() {
		return
	}
	c.mu.Lock()
	gen := c.gen
	c.mu.Unlock()
	c.onChannelBound(gen)
}

// ReportChannelRestored tells the restored hook that a new channel's queue is bound in
// place of a lost one, with the current generation, as run() does; exported so the
// session's wiring can be exercised without a broker.
func (c *ChannelConsumer) ReportChannelRestored() {
	if c.onChannelRestored == nil || c.gone.Load() {
		return
	}
	c.mu.Lock()
	gen := c.gen
	c.mu.Unlock()
	c.onChannelRestored(gen)
}

// ReportResetDone tells the reset-done hook that a reset ended, as Reset does; exported so
// the session's wiring can be exercised without a broker.
func (c *ChannelConsumer) ReportResetDone(number uint64, replaced bool, ended, gen uint64) {
	c.reportResetDone(number, replaced, ended, gen)
}

// SetGeneration sets the generation of the current channel, which a channel installed
// sets: for the session's wiring to be exercised without a broker.
func (c *ChannelConsumer) SetGeneration(gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen = gen
}

// SetChannelBoundHook installs the callback Open invokes once the first
// channel's queue is declared and bound, before the loop that can report its
// loss starts. Must be called before Open.
func (c *ChannelConsumer) SetChannelBoundHook(fn func(gen uint64)) { c.onChannelBound = fn }

// SetConsumerGoneHook installs the callback run() invokes once on its
// final exit (see onConsumerGone). Must be called before Open.
func (c *ChannelConsumer) SetConsumerGoneHook(fn func()) { c.onConsumerGone = fn }

// SetChannelResetDoneHook installs the callback that reports the end of a
// Reset (see onResetDone). Must be called before Open.
func (c *ChannelConsumer) SetChannelResetDoneHook(fn func(number uint64, replaced bool, ended, gen uint64)) {
	c.onResetDone = fn
}

// ChannelLostHookInstalled reports whether a channel-lost hook is set —
// the one seam between a lost queue and the recovery that closes its gap.
func (c *ChannelConsumer) ChannelLostHookInstalled() bool { return c.onChannelLost != nil }

// ChannelLifecycleHooksInstalled reports whether the restored and gone
// hooks are set alongside the lost hook.
func (c *ChannelConsumer) ChannelLifecycleHooksInstalled() (restored, gone bool) {
	return c.onChannelRestored != nil, c.onConsumerGone != nil
}

// ReportChannelLost is the single entry point through which a lost
// channel reaches the hook: it logs the loss (throttled) and invokes the
// hook with this consumer's interest. run() and the channel watcher call
// it through a per-channel once; it is exported so the session's wiring
// can be exercised without a broker.
func (c *ChannelConsumer) ReportChannelLost(lostAt time.Time) {
	if c.onChannelLost == nil || c.gone.Load() {
		return
	}
	mi := types.AllMessageInterest
	c.mu.Lock()
	if c.messageInterest != nil {
		mi = *c.messageInterest
	}
	// the channel lost is the one installed: its replacement is installed after
	// the watcher is joined, which is after this report
	gen := c.gen
	c.mu.Unlock()

	c.lossMu.Lock()
	now := time.Now()
	if c.lastLossWarnAt.IsZero() || now.Sub(c.lastLossWarnAt) >= channelLossWarnInterval {
		log := c.logger.WithField("interest", string(mi))
		if c.suppressedLosses > 0 {
			log = log.WithField("suppressed_losses", c.suppressedLosses)
		}
		log.Warn("feed: consumer channel lost; queue and everything published until rebind are gone — recovery will close the gap")
		c.lastLossWarnAt = now
		c.suppressedLosses = 0
	} else {
		c.suppressedLosses++
	}
	c.lossMu.Unlock()

	c.onChannelLost(mi, lostAt, gen)
}

// minChannelDwell is how long a freshly (re)opened channel must have
// lived for the next loss to be treated as a fresh incident. A channel
// that dies faster than this is being cancelled as fast as it is
// re-declared (queue policy, operator, failover loop): the reopen backs
// off channelReopenBackoff instead of spinning at the broker's round-trip
// rate. channelLossWarnInterval bounds the Warn for the same reason.
var (
	minChannelDwell         = 10 * time.Second
	channelReopenBackoff    = 500 * time.Millisecond
	channelLossWarnInterval = 30 * time.Second
	// channelReopenRetry is the pause between failed attempts to reopen.
	channelReopenRetry = 500 * time.Millisecond
)

// channelWatch is the per-channel loss detector: a goroutine parked on
// the channel's NotifyClose/NotifyCancel that reports the loss the
// instant the broker (or the connection) takes the channel away — even
// while run() is parked in admit behind a slow session or reader — plus
// a once that makes the report idempotent between the watcher and run().
type channelWatch struct {
	once sync.Once
	// told is set once the watcher or run() has reported the loss.
	told atomic.Bool
	stop chan struct{}
	// done closes when the watcher goroutine has returned — after any
	// report it was already making has completed. stopAndJoin waits on
	// it so the consumer-gone report can never overtake a loss report
	// (the manager's ledger is keyed by session: a loss landing after
	// gone would stay there forever, deferring every future recovery
	// for the producers that session served).
	done chan struct{}
}

// report reports the loss exactly once per channel. The caller has checked
// that no reset is under way.
func (w *channelWatch) report(c *ChannelConsumer, lostAt time.Time) {
	w.once.Do(func() {
		w.told.Store(true)
		c.ReportChannelLost(lostAt)
	})
}

// stopAndJoin signals the watcher and waits for it to return. Safe on a
// nil watch; must not be called twice for the same watch (run clears
// its reference after the in-loop stop).
func (w *channelWatch) stopAndJoin() {
	if w == nil {
		return
	}
	close(w.stop)
	<-w.done
}

// watchChannel starts the watcher for ch. Drain, ctx and a reset suppress the
// report (a close we initiated is not a loss); a wake-up that races
// either re-checks them before reporting. Returns nil when there is no
// channel to watch or no hook to report to.
func (c *ChannelConsumer) watchChannel(ctx context.Context, ch amqpChannel) *channelWatch {
	if ch == nil || c.onChannelLost == nil {
		return nil
	}
	w := &channelWatch{stop: make(chan struct{}), done: make(chan struct{})}
	closed := ch.NotifyClose(make(chan *amqp.Error, 1))
	cancelled := ch.NotifyCancel(make(chan string, 1))
	c.wg.Go(func() {
		defer close(w.done)
		select {
		case <-w.stop:
			return
		case <-ctx.Done():
			return
		case <-c.drainCh:
			return
		case <-closed: //nolint:errcheck // wake-up signal only; the close reason is not needed, the loop re-checks state below
		case <-cancelled:
		}
		if ctx.Err() != nil || c.draining() {
			return
		}
		if c.isResetting() {
			// The close is the reset's: run() reopens and reports the
			// reset done, and the replacement gets a watcher of its own.
			return
		}
		w.report(c, time.Now())
	})
	return w
}

// NewChannelConsumer constructs an unstarted consumer. Call Open to begin.
// prefetch ≤ 0 falls back to the package default.
func NewChannelConsumer(
	client channelOpener,
	feedMessageFactory *factory.FeedMessageFactory,
	logger *log.Logger,
	exchangeName string,
	sportIDPrefix string,
	prefetch int,
) *ChannelConsumer {
	if prefetch <= 0 {
		prefetch = defaultPrefetch
	}
	return &ChannelConsumer{
		client:             client,
		feedMessageFactory: feedMessageFactory,
		logger:             logger,
		exchangeName:       exchangeName,
		sportIDPrefix:      sportIDPrefix,
		prefetch:           prefetch,
		closed:             make(chan struct{}),
		drainCh:            make(chan struct{}),
	}
}

// Open subscribes to the configured routing keys and starts the consumer
// loop. The returned channel emits decoded messages until Close cancels.
//
// On AMQP-level reconnect (handled by Client) the consumer re-creates its
// channel transparently — callers don't need to react.
func (c *ChannelConsumer) Open(ctx context.Context, routingKeys []string, messageInterest *types.MessageInterest) (<-chan QueueEnvelope, error) {
	c.mu.Lock()
	if c.outgoing != nil {
		c.mu.Unlock()
		return nil, errors.New("feed: consumer already opened")
	}
	if c.shutdown {
		c.mu.Unlock()
		return nil, errConsumerClosed
	}
	c.routingKeys = append([]string(nil), routingKeys...)
	c.messageInterest = messageInterest
	opening := make(chan struct{})
	c.opening = opening
	// The setup runs under its own cancellable context, so Close's
	// shutdown can cut it short. The loop context below derives from the
	// caller's ctx, not from this one, so releasing it on return does not
	// touch the consume loop.
	setupCtx, cancelSetup := context.WithCancel(ctx)
	c.cancelOpen = cancelSetup
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.opening = nil
		c.cancelOpen = nil
		c.mu.Unlock()
		cancelSetup()
		close(opening)
	}()

	// Create the FIRST AMQP channel SYNCHRONOUSLY — declare the queue,
	// bind the routing keys, and start consuming BEFORE Open returns.
	// This makes the caller's ctx bound queue declaration and, crucially,
	// surfaces permanent exchange/permission/topology errors to the
	// caller (and, up the stack, to Connect / Subscribe / Subscription)
	// instead of retrying them forever inside run(). Nothing is committed
	// to the struct on failure, so a fresh Open can retry. Reconnect
	// after a LATER connection drop is still handled asynchronously by
	// run() (transient errors retried there).
	deliveries, ch, err := c.client.CreateChannel(setupCtx, c.routingKeys, c.exchangeName, c.prefetch)
	if err != nil {
		// A setup cut short by Close's shutdown is a refused Open. The
		// caller's own cancellation still surfaces as its context error.
		if ctx.Err() == nil && setupCtx.Err() != nil {
			c.mu.Lock()
			shutdown := c.shutdown
			c.mu.Unlock()
			if shutdown {
				return nil, errConsumerClosed
			}
		}
		return nil, fmt.Errorf("feed: open consumer channel (interest=%s, keys=%d): %w", *messageInterest, len(routingKeys), err)
	}

	c.mu.Lock()
	// UNBUFFERED on purpose: elastic buffering lives solely in the
	// subscription's configured public channel — a hidden staging queue
	// here would hold messages that are invisible to the consumer and
	// dropped on abrupt close. Broker-side prefetch absorbs bursts;
	// deliveries stay UNACKED until the pump lands them in the public
	// buffer (the envelope carries the ack), so nothing parked in this
	// pipeline is ever falsely acknowledged.
	c.outgoing = make(chan QueueEnvelope)
	c.current = ch
	c.chanEpoch = c.resetEpoch.Load()
	c.gen++

	// Loop ctx must outlive the caller's Open ctx (which bounded the
	// first channel setup only). WithoutCancel propagates caller metadata
	// while severing the cancellation chain; closeFn cancels at Close() time.
	loopCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c.loopCtx = loopCtx
	c.closeFn = cancel
	out := c.outgoing
	c.mu.Unlock()

	// Told before the loop starts: a loss of this channel is then reported after
	// the queue was, never before.
	c.ReportChannelBound()
	c.wg.Go(func() { c.run(loopCtx, deliveries, ch) })
	return out, nil
}

// CloseGraceful stops intake without aborting the in-flight delivery:
// the consumer loop finishes the current decode + admit cycle,
// stops pulling further deliveries, and the outgoing channel closes
// once every admitted message has been handed over. Waits for the loop
// to exit bounded by ctx; on deadline expiry it falls back to the
// abrupt path (loop-ctx cancel → Nack on the in-flight delivery).
// Idempotent, and composes with Close — whichever runs first wins.
//
// Returns whether the drain FULLY completed: the loop exited AND every
// handed-over delivery reached its terminal disposition within ctx.
// false means the deadline expired with work outstanding — the closing
// teardown then deletes the exclusive autoDelete queue and forfeits
// redelivery for anything still unacked, so callers MUST surface the
// deadline as the terminal cause rather than reporting a clean drain.
func (c *ChannelConsumer) CloseGraceful(ctx context.Context) bool {
	c.drainOnce.Do(func() { close(c.drainCh) })

	loopDone := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(loopDone)
	}()
	loopExited := false
	select {
	case <-loopDone:
		loopExited = true
	case <-ctx.Done():
		// Drain deadline expired — the loop is stuck (stalled consumer
		// chain or a broker wait). Fall through to the hard path.
	}
	settled := false
	if loopExited {
		// Per-delivery settlement: wait (bounded) until every handed-
		// over delivery reached its terminal disposition before Close
		// tears down the AMQP channel + exclusive autoDelete queue —
		// see the unsettledN field. Only after loop exit, so the wait
		// never races a consume-side addUnsettled. On deadline expiry
		// we close anyway: that is the documented discard path — but
		// it is reported to the caller, never masked.
		select {
		case <-c.settledSignal():
			settled = true
		case <-ctx.Done():
		}
	}
	_ = c.Close(ctx)
	return loopExited && settled
}

// addUnsettled records one delivery handed downstream whose terminal
// disposition is still pending. Paired with settleOne.
func (c *ChannelConsumer) addUnsettled() {
	c.settleMu.Lock()
	c.unsettledN++
	c.settleMu.Unlock()
}

// settleOne records a terminal disposition (ack, drop-ack, or nack) and
// wakes the graceful-close waiter when the last one lands.
func (c *ChannelConsumer) settleOne() {
	c.settleMu.Lock()
	c.unsettledN--
	if c.unsettledN == 0 && c.settleCh != nil {
		close(c.settleCh)
		c.settleCh = nil
	}
	c.settleMu.Unlock()
}

// settledSignal returns a channel that is closed once every handed-over
// delivery has settled — already closed if nothing is outstanding.
func (c *ChannelConsumer) settledSignal() <-chan struct{} {
	c.settleMu.Lock()
	defer c.settleMu.Unlock()
	if c.unsettledN == 0 {
		done := make(chan struct{})
		close(done)
		return done
	}
	if c.settleCh == nil {
		c.settleCh = make(chan struct{})
	}
	return c.settleCh
}

// Close terminates the consumer loop, waits for it to exit, and closes the
// outgoing channel. Idempotent. Cap the wait via the supplied ctx. A Close
// that arrives while Open is running waits for Open to return and then
// closes the channel and loop Open created. An Open after Close's shutdown
// began returns errConsumerClosed and creates nothing.
func (c *ChannelConsumer) Close(ctx context.Context) error {
	c.closeOnce.Do(func() { go c.runShutdown() })

	select {
	case <-c.closed:
		return nil
	default:
	}
	select {
	case <-c.closed:
		return nil
	case <-ctx.Done():
		select {
		case <-c.closed:
			return nil
		default:
			return ctx.Err()
		}
	}
}

func (c *ChannelConsumer) runShutdown() {
	c.mu.Lock()
	c.shutdown = true
	opening := c.opening
	cancelOpen := c.cancelOpen
	c.mu.Unlock()
	if opening != nil {
		// Cut the running Open's channel setup short before waiting for it.
		if cancelOpen != nil {
			cancelOpen()
		}
		<-opening
	}
	c.mu.Lock()
	cancel := c.closeFn
	c.closeFn = nil
	out := c.outgoing
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.wg.Wait()
	// Close the channel a graceful drain stashed.
	c.mu.Lock()
	gch := c.gracefulCh
	c.gracefulCh = nil
	c.mu.Unlock()
	if gch != nil {
		c.closeGracefulChannel(gch)
	}
	if out != nil {
		close(out)
	}
	close(c.closed)
}

// closeGracefulChannel tears down the AMQP channel (and with it the
// exclusive autoDelete queue) that a graceful drain stashed, serialized
// against any in-flight delivery Ack so Close and Ack never run
// concurrently on the same non-thread-safe *amqp.Channel.
//
// The wait is keyed on "is an Ack GENUINELY executing" (an ack holds
// ackMu around its d.Ack), NOT on "has every handed-over delivery
// settled". The distinction is the whole fix: on the drain DEADLINE path
// envelopes are routinely abandoned mid-pipeline (session send aborted on
// ctx cancel, pump abandonment on pumpStop) — their ack closure will
// NEVER run, so unsettledN never returns to 0. Waiting for full
// settlement here left gch.Close blocked forever on a reaper; if only the
// subscription closed while the parent Client stayed alive, the exclusive
// queue was never deleted, stayed bound to its routing keys, and
// accumulated feed messages unboundedly (prefetch caps unacked
// deliveries, not queue depth), leaking one goroutine per timed-out close.
//
// TryLock succeeds whenever no ack is mid-flight — the common case, since
// abandoned envelopes never take ackMu — so the channel closes promptly.
// It only fails when an ack is genuinely wedged in a network write on a
// stalled transport; then a detached reaper waits for that single ack to
// finish (bounded by the connection teardown that fails a wedged write —
// the amqp091 heartbeat monitor tears the connection down after ~2 missed
// intervals even if the parent Client never closes) and closes afterward
// with no concurrent method in flight.
func (c *ChannelConsumer) closeGracefulChannel(gch amqpChannel) {
	if c.ackMu.TryLock() {
		c.chClosed = true
		_ = gch.Close()
		c.ackMu.Unlock()
		return
	}
	go func() {
		c.ackMu.Lock()
		c.chClosed = true
		_ = gch.Close()
		c.ackMu.Unlock()
	}()
}

// closeLostChannel closes a channel whose delivery stream ended while the
// consumer keeps running (a broker cancel or a connection loss), serialized
// against an in-flight delivery Ack on ackMu as closeGracefulChannel does.
// It deliberately leaves chClosed alone: that flag is consumer-wide, and the
// loop goes on to reopen a channel whose acks must still run. A late ack on
// this channel then reaches a closed channel and fails, which is harmless:
// its exclusive queue is gone with it. When an ack is mid-flight the close
// is left to a goroutine, so a wedged ack cannot hold up the reopen.
func (c *ChannelConsumer) closeLostChannel(ch amqpChannel) {
	if c.ackMu.TryLock() {
		_ = ch.Close()
		c.ackMu.Unlock()
		return
	}
	go func() {
		c.ackMu.Lock()
		_ = ch.Close()
		c.ackMu.Unlock()
	}()
}

// isResetting reports whether a Reset is under way.
func (c *ChannelConsumer) isResetting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.resetting) > 0
}

// Reset replaces the consumer's AMQP channel, and with it the exclusive
// auto-delete queue and what the queue held: the channel is closed through the
// ack-safe path, and run() declares and binds a new one. The close is the
// consumer's own, so it reports no loss and the reopen skips the dwell backoff.
// The end is reported through the reset-done hook, with number, once: after the
// replacement is bound, or at once with replaced=false when there was no
// channel to close because the consumer is not open, is closed or shutting down,
// or is draining; nothing is reopened then.
//
// A Reset while another is under way joins it: the channel is replaced once
// and each number is reported done, replaced=true, when it is. A real loss of
// the channel during the reset is still the reset. A reopen that fails is
// retried as for a loss, and the report waits for it. A consumer that exits
// meanwhile reports gone and no reset done.
//
// Reset closes the channel, which talks to the broker: call it from a
// goroutine that may wait for that.
func (c *ChannelConsumer) Reset(number uint64) {
	c.mu.Lock()
	if c.outgoing == nil || c.shutdown || c.gone.Load() || c.draining() {
		gen := c.gen
		c.mu.Unlock()
		c.reportResetDone(number, false, gen, gen)
		return
	}
	joined := len(c.resetting) > 0
	c.resetting = append(c.resetting, number)
	ch := c.current
	if !joined {
		c.resetEpoch.Add(1)
		close(c.resetSignalLocked())
	}
	c.mu.Unlock()
	if joined {
		return
	}
	// The mark is set before the close, so a wake-up the close causes finds it.
	// With no channel the loop is already replacing one, and that reopen ends
	// the reset.
	if ch != nil {
		c.closeLostChannel(ch)
	}
}

// resetSignalLocked returns the reset signal of the current channel
// generation, made on demand. Call with mu held.
func (c *ChannelConsumer) resetSignalLocked() chan struct{} {
	if c.resetSig == nil {
		c.resetSig = make(chan struct{})
	}
	return c.resetSig
}

// resetSignal is the reset signal of the current channel generation.
func (c *ChannelConsumer) resetSignal() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resetSignalLocked()
}

func (c *ChannelConsumer) reportResetDone(number uint64, replaced bool, ended, gen uint64) {
	if c.onResetDone != nil {
		c.onResetDone(number, replaced, ended, gen)
	}
}

// run is the single consumer goroutine. It consumes the initial channel
// (created synchronously in Open), and on delivery-channel close
// (connection drop) reopens a fresh channel — retrying transient errors —
// until ctx is cancelled or a graceful drain is requested. Permanent
// topology/permission errors are NOT retried here: they already surfaced
// synchronously from Open, so the initial channel is known-good.
func (c *ChannelConsumer) run(ctx context.Context, deliveries <-chan amqp.Delivery, ch amqpChannel) {
	opened := time.Now()
	watch := c.watchChannel(ctx, ch)
	stopWatch := func() { watch.stopAndJoin() }
	defer func() {
		// Join the watcher BEFORE reporting gone: a loss it was already
		// reporting must be ordered ahead of the gone that settles the
		// session, or the manager's session-keyed ledger keeps the
		// session as lost forever and defers every later recovery for
		// the producers it served.
		stopWatch()
		c.gone.Store(true)
		if c.onConsumerGone != nil {
			c.onConsumerGone()
		}
	}()
	for {
		c.consume(ctx, deliveries, ch)

		// consume returned: ctx cancelled, graceful drain, or delivery
		// channel closed.
		select {
		case <-c.drainCh:
			// GRACEFUL drain: hand the channel to shutdown WITHOUT
			// closing it. Closing here deleted the exclusive autoDelete
			// queue while admitted-but-unacked deliveries were still
			// being disposed downstream — a delivery stuck behind a full
			// public buffer became unacked AND unredeliverable (silent
			// loss). CloseGraceful waits for settlement; runShutdown
			// closes the stashed channel afterwards.
			//
			// Stash only a non-nil channel: assigning a nil *amqp.Channel
			// into the amqpChannel interface would yield a non-nil
			// interface wrapping a nil pointer, and runShutdown would then
			// call Close on it (panic). A nil ch (only in tests that drive
			// run without a real channel) leaves gracefulCh nil so teardown
			// skips the close.
			c.mu.Lock()
			if ch != nil {
				c.gracefulCh = ch
			}
			c.mu.Unlock()
			return
		default:
		}
		if ctx.Err() != nil {
			// Terminal: no channel is reopened after this, so go through
			// the same ackMu/chClosed discipline as the graceful path. A
			// delivery ack still in flight on another goroutine must not
			// run d.Ack concurrently with Close on the same
			// non-thread-safe channel.
			if ch != nil {
				c.closeGracefulChannel(ch)
			}
			return
		}

		// The channel is gone and so is its exclusive queue: every
		// message published until the reopen below re-binds is lost.
		// Report NOW (once per channel — the watcher may already have) —
		// before ch.Close(), which on a broker-initiated cancel is a real
		// blocking RPC during which a sibling channel on the same
		// connection can still deliver an alive, and before any delivery
		// on the new channel can be processed (see onChannelLost).
		c.mu.Lock()
		resetNow := len(c.resetting) > 0
		c.current = nil
		c.mu.Unlock()
		switch {
		case resetNow:
			// The consumer closed this channel itself: not a loss. One the
			// watcher told before the reset began stays told.
		case watch != nil:
			watch.report(c, time.Now())
		case c.onChannelLost != nil:
			c.ReportChannelLost(time.Now())
		}
		stopWatch()
		// Read after the join: the watcher may have been mid-report. Without
		// a watcher the loss is run()'s to tell, unless this is a reset.
		lossTold := !resetNow
		if watch != nil {
			lossTold = watch.told.Load()
		}
		watch = nil // stopped; the deferred stopWatch must not close it again
		// Serialized against an in-flight ack like the other closes: the
		// delivery channel also closes on a broker consumer cancel, which
		// leaves the AMQP channel itself open, so Close is a real RPC that
		// must not run while d.Ack runs on the same channel. Unlike them it
		// does not set chClosed (see closeLostChannel).
		if ch != nil {
			c.closeLostChannel(ch)
		}

		// A channel that died within its dwell is being cancelled as fast
		// as it is re-declared: back off before re-declaring so the loop
		// cannot spin at the broker's round-trip rate. Drain/ctx-aware.
		if !resetNow && time.Since(opened) < minChannelDwell {
			select {
			case <-ctx.Done():
				return
			case <-c.drainCh:
				return
			case <-time.After(channelReopenBackoff):
			}
		}

		// Connection dropped mid-consume — reopen. Transient failures
		// (brief disconnect window) are retried; the loop ctx bounds it.
		// EVERY stage of the reopen is drain-aware: pre-fix, drainCh was
		// checked exactly once above, so a graceful close arriving while
		// the reopen was parked (a CreateChannel wait or the retry
		// backoff) consumed the whole drain deadline and degraded to the
		// abrupt path. attemptCtx relays a drain request into the
		// in-flight CreateChannel, the backoff selects on drainCh, and a
		// channel that lands after drain was requested is closed and
		// discarded rather than consumed.
		attemptCtx, cancelAttempt := context.WithCancel(ctx)
		relayDone := make(chan struct{})
		go func() {
			defer close(relayDone)
			select {
			case <-c.drainCh:
				cancelAttempt()
			case <-attemptCtx.Done():
			}
		}()
		reopen := func() (reopened bool) {
			defer cancelAttempt()
			for {
				select {
				case <-c.drainCh:
					return false
				default:
				}
				var err error
				deliveries, ch, err = c.client.CreateChannel(attemptCtx, c.routingKeys, c.exchangeName, c.prefetch)
				if err == nil {
					select {
					case <-c.drainCh:
						// Drain raced the successful open — reject the
						// late channel instead of consuming from it.
						_ = ch.Close()
						return false
					default:
					}
					return true
				}
				if ctx.Err() != nil || attemptCtx.Err() != nil {
					return false
				}
				c.logger.WithError(err).Warn("feed: reopen consumer channel failed; retrying")
				select {
				case <-ctx.Done():
					return false
				case <-c.drainCh:
					return false
				case <-time.After(channelReopenRetry):
				}
			}
		}
		ok := reopen()
		<-relayDone // join the relay so it never outlives the loop
		if !ok {
			return
		}
		opened = time.Now()
		// The replacement is installed, and the resets that waited for it are
		// taken, in one step: a Reset that comes later closes this channel and
		// is the next round's. Whether a Close has begun is read in the same
		// step: shutdown is set under mu before the loop context is cancelled,
		// so a replacement that lands in between must not be reported as a
		// success. It is closed, and the consumer exits through its gone path
		// with no reset done.
		c.mu.Lock()
		if c.shutdown || ctx.Err() != nil {
			c.resetting = nil
			c.mu.Unlock()
			c.closeGracefulChannel(ch)
			return
		}
		c.current = ch
		c.chanEpoch = c.resetEpoch.Load()
		c.gen++
		gen := c.gen
		finished := c.resetting
		c.resetting = nil
		c.resetSig = nil
		c.mu.Unlock()
		// A drain that overtook the reopen drops the reset too: the consumer
		// exits and reports gone, and shutdown closes the replacement.
		if c.draining() {
			finished = nil
		}
		// The replacement queue is declared and bound: whatever is
		// published from now on reaches this consumer, so a recovery held
		// back for it may start. Report that BEFORE arming the
		// replacement's watcher: the loss bookkeeping is keyed by
		// session, not by channel generation, so a replacement that dies
		// at once must not have its loss reported ahead of this restore
		// — the restore would then erase the newer loss and the
		// per-channel once would keep run() from reporting it again.
		// Arming late loses nothing: NotifyClose on an already-closed
		// channel is signalled immediately, and run() reports too.
		// A reset alone told no loss, so there is nothing to restore; its own
		// report follows the same rule.
		if lossTold && c.onChannelRestored != nil {
			c.onChannelRestored(gen)
		}
		for _, number := range finished {
			c.reportResetDone(number, true, gen-1, gen)
		}
		watch = c.watchChannel(ctx, ch)
	}
}

// consume drives a single AMQP-channel session. Returns when the delivery
// channel closes (typical reason: connection drop) or ctx cancels.
func (c *ChannelConsumer) consume(ctx context.Context, deliveries <-chan amqp.Delivery, ch amqpChannel) {
	// The epoch of this channel generation, fixed while it is consumed: a
	// Reset moves resetEpoch before the close of the channel returns, and
	// the deliveries taken meanwhile still belong to the closed channel.
	c.mu.Lock()
	epoch := c.chanEpoch
	gen := c.gen
	c.mu.Unlock()
	for {
		// Hard bound on post-drain intake: in the main select below,
		// drainCh and deliveries can BOTH be ready, and Go picks
		// uniformly — under a continuous delivery stream the drain
		// signal could keep losing the race with no upper bound. This
		// non-blocking pre-check runs every iteration, so once drain is
		// signalled at most ONE further delivery (the one already
		// racing the signal inside the select) is processed.
		select {
		case <-c.drainCh:
			return
		default:
		}
		select {
		case <-ctx.Done():
			return
		case <-c.drainCh:
			// Graceful drain: stop pulling new deliveries. The
			// previously in-flight delivery already completed its
			// decode + admit — processing is synchronous within
			// one loop iteration, so reaching this select means the
			// cycle finished. No Nack (NEXT.md §8 graceful close).
			return
		case d, ok := <-deliveries:
			if !ok {
				// Channel closed (connection drop or broker close).
				return
			}
			// processDelivery always returns a non-nil *QueueMessage
			// — every branch (parse error, empty body, decode error,
			// successful decode) builds and returns one. It does NOT
			// touch the AMQP Acknowledger; ack ownership travels with
			// the envelope, nack on abort is admit's responsibility.
			sig := c.resetSignal()
			qm := c.processDelivery(ctx, d)

			// Manual ack semantics (NEXT.md §0.6 / §8): the delivery is
			// acked only after the message is admitted to the PUBLIC
			// subscription buffer — the envelope carries the ack closure
			// downstream. If ctx cancels mid-handoff, Nack(requeue=false)
			// — recovery handles the gap.
			//
			// Settlement accounting: Add BEFORE the handoff (the ack can
			// fire the instant the session receives the envelope); the
			// not-admitted paths settle explicitly below since their ack
			// closure never fires.
			c.addUnsettled()
			if !c.admit(ctx, sig, d, QueueEnvelope{Msg: qm, Gen: gen, Ack: c.ackFunc(d, epoch)}) {
				c.settleOne()
				return
			}
		}
	}
}

// ackFunc builds the envelope's ack closure for one delivery. Ack errors
// are logged, not propagated — by the time the ack fires the message has
// already been handed to the consumer (or intentionally dropped); a
// failed ack leaves it unacked on an exclusive auto-delete queue, which
// is deleted with the channel, so nothing is redelivered and the
// consumer already holds the message.
//
// Late-ack after teardown: the ack and the graceful-teardown Close are
// serialized on ackMu (see closeGracefulChannel), so they never run
// concurrently on the same channel. In the normal path the ack fires
// before teardown; on the drain DEADLINE path teardown may win and set
// chClosed, in which case the ack skips d.Ack — the queue is exclusive +
// autoDelete on this channel and was deleted on close, so nothing is
// redelivered, and the message itself was already admitted to the public
// buffer. If instead the ack was already mid-flight when teardown ran,
// Close waited for it; a wedged write is failed with ErrClosed by the
// connection teardown, which is benign for the same reason. Logged at
// Debug (not Warn) so clean shutdowns stay quiet.
//
// epoch is the reset count of the channel generation the delivery came from:
// a Reset that closes that channel, also while the delivery is in hand, moves
// the count past it.
//
// The closure holds only the acknowledger, the delivery tag and the routing
// key, never the delivery: the received body stays out of reach of an
// envelope that waits in the subscription buffer, however large it is.
func (c *ChannelConsumer) ackFunc(delivered amqp.Delivery, epoch uint64) func() {
	d := amqp.Delivery{
		Acknowledger: delivered.Acknowledger,
		DeliveryTag:  delivered.DeliveryTag,
		RoutingKey:   delivered.RoutingKey,
	}
	return func() {
		defer c.settleOne() // settle: terminal disposition reached
		// Serialize against the graceful-teardown Close (see ackMu). If
		// teardown already closed the channel, skip the Ack entirely: the
		// exclusive autoDelete queue is gone, the delivery was already
		// admitted to the public buffer, and issuing d.Ack now would both
		// return ErrClosed and touch a channel we must stay off.
		c.ackMu.Lock()
		defer c.ackMu.Unlock()
		if c.chClosed {
			return
		}
		err := d.Ack(false)
		if err == nil {
			return
		}
		log := c.logger.WithError(err).
			WithField("routing_key", utils.RoutePreview(d.RoutingKey)).
			WithField("delivery_tag", d.DeliveryTag)
		if c.draining() && errors.Is(err, amqp.ErrClosed) {
			log.Debug("feed: ack after graceful drain raced channel close (benign; exclusive queue already deleted)")
			return
		}
		if errors.Is(err, amqp.ErrClosed) && c.resetEpoch.Load() != epoch {
			log.Debug("feed: ack after a channel reset hit the closed channel (benign; its exclusive queue is deleted)")
			return
		}
		log.Warn("feed: ack failed")
	}
}

// draining reports whether graceful drain has been signalled.
func (c *ChannelConsumer) draining() bool {
	select {
	case <-c.drainCh:
		return true
	default:
		return false
	}
}

// admit blocks until env is handed to the session loop or ctx cancels
// (then Nacks the in-hand delivery). Returns false when the consume
// loop must exit. No ack happens here — a stalled downstream simply
// leaves the delivery unacked, and broker prefetch provides the
// backpressure; the slow-consumer warning is emitted by the
// subscription pump, which watches the actual public-buffer send.
//
// reset is the signal of the channel the delivery came from: when a Reset
// closes it while the handoff is parked, the envelope is dropped. It was not
// delivered and is not acked; its channel is closed and with it the queue,
// and the recovery that follows the reset repeats it. The caller leaves the
// loop, which then reopens and reports the reset done.
func (c *ChannelConsumer) admit(ctx context.Context, reset <-chan struct{}, d amqp.Delivery, env QueueEnvelope) bool {
	select {
	case c.outgoing <- env:
		return true
	case <-reset:
		return false
	case <-ctx.Done():
		if err := d.Nack(false, false); err != nil {
			c.logger.WithError(err).
				WithField("routing_key", utils.RoutePreview(d.RoutingKey)).
				WithField("delivery_tag", d.DeliveryTag).
				Debug("feed: nack on shutdown")
		}
		return false
	}
}

// retainedBody returns the bytes to keep on an UnparsableMessage for a
// delivery that will NOT be decoded (malformed route, decode failure,
// route/payload identity or required-attribute rejection). It is the
// single body-retention boundary shared by every unparsable path.
//
// A body within feedXML.MaxFeedMessageBytes is returned as-is (the valid
// decode path keeps the full body too). A body OVER the cap is truncated
// to a COPIED oversizedRetainBytes prefix: the copy both bounds retention
// and severs the (possibly multi-megabyte, upstream-controlled) backing
// array, so that nothing the envelope holds - not its ack closure either,
// which keeps only the acknowledger, tag and route - reaches it, and it is
// garbage-collectable even though RawMessage() clones per call. The malformed-route path reaches this BEFORE feedXML.Decode's
// size gate, so without the explicit length check an oversized body there
// would bypass the 8 MiB robustness boundary entirely.
func retainedBody(body []byte) []byte {
	if len(body) > feedXML.MaxFeedMessageBytes {
		return append([]byte(nil), body[:min(len(body), oversizedRetainBytes)]...)
	}
	return body
}

// deliveryBody returns the bytes of a delivery that everything after it
// parses: the body as it is, or - for the content encoding gzip - the
// decoded body (see feedXML.GunzipBody).
//
// rawOnError is what an unparsable envelope keeps when the body cannot be
// used. Without an error it is body bounded by retainedBody. For a gzip
// body that cannot be decoded it is the bytes as received, bounded the same
// way; for a gzip body whose decoded size is over the cap it is the
// retained prefix of the decoded bytes, exactly what the plain twin of that
// body retains.
func (c *ChannelConsumer) deliveryBody(d amqp.Delivery) (body, rawOnError []byte, err error) {
	if len(d.Body) == 0 || !feedXML.IsGzipEncoding(d.ContentEncoding) {
		return d.Body, retainedBody(d.Body), nil
	}
	decoded, err := feedXML.GunzipBody(d.Body)
	switch {
	case err == nil:
		return decoded, retainedBody(decoded), nil
	case errors.Is(err, feedXML.ErrPayloadTooLarge) && len(decoded) > 0:
		// Decoded over the limit: body is the decoded prefix (limit+1
		// bytes), which the caller previews in its log like a plain body.
		return decoded, retainedBody(decoded), err
	default:
		return d.Body, retainedBody(d.Body), err
	}
}

// processDelivery decodes a single AMQP delivery into a *types.QueueMessage.
// On decode failure OR routing-key parse failure it returns an unparsable
// message — the caller admits it to the outgoing buffer, then acks. Acking
// is the caller's responsibility; processDelivery does NOT ack on error
// paths. Returns nil only when there's nothing meaningful to admit.
//
// Pre-v2.23 the routing-key parse failure branch acked-and-dropped the
// delivery instead of admitting it as UnparsableMessage. The function
// contract said "admitted on parse failure"; the implementation
// disagreed. v2.23 honors the contract: malformed routes are admitted
// with a minimal RoutingKeyInfo carrying just the raw route (EventID
// and SportID nil — BuildUnparsableMessage nil-checks both).
func (c *ChannelConsumer) processDelivery(ctx context.Context, d amqp.Delivery) *types.QueueMessage {
	// Timestamp semantics follow Java/.NET feature parity:
	//   - Created  = XML message timestamp (when the feed produced the
	//                event; populated below after a successful decode).
	//   - Sent     = AMQP delivery timestamp (when the broker dispatched).
	//   - Received = local time when this consumer dequeued.
	//   - Published= local time after successful decode (set later).
	//
	// On a successful decode, Created is set from message.Timestamp().
	// If AMQP delivery had no timestamp (d.Timestamp.IsZero()), Sent
	// falls back to Created — avoiding a zero "Sent" that downstream
	// consumers would mistake for "unknown".
	timestamp := types.MessageTimestamp{
		Sent:     d.Timestamp,
		Received: time.Now(),
	}

	// A body marked gzip is decoded here, before anything reads it: every
	// delivery of the feed consumer passes through this function, and
	// everything below (the XML decoder, the raw message on the public
	// envelopes, replay) works on body. A body that cannot be decoded keeps
	// the bytes as received (bodyErr is set, see below).
	body, rawOnError, bodyErr := c.deliveryBody(d)
	// What a log line says about a body that was read: the bounded escaped
	// prefix of the (decoded) body, as for a plain body; a gzip delivery adds
	// the size received.
	bodyLog := func() string { return utils.PayloadPreview(body) }
	if len(d.Body) > 0 && feedXML.IsGzipEncoding(d.ContentEncoding) {
		bodyLog = func() string {
			return utils.PayloadPreview(body) + fmt.Sprintf(" gzip received=%d", len(d.Body))
		}
	}

	routingKeyInfo, err := c.parseRoute(d.RoutingKey)
	if err != nil {
		c.logger.WithError(err).Errorf("failed to parse route %s", utils.RoutePreview(d.RoutingKey))
		// Admit as UnparsableMessage so consumers see the malformed
		// delivery. Minimal RoutingKeyInfo carries just the raw
		// route — EventID and SportID stay nil, and
		// BuildUnparsableMessage nil-checks both (v2.19 / v2.20 / v2.21
		// hardening) before dereferencing. Caller acks after admission.
		//
		// Bound the retained body: route parsing runs BEFORE feedXML.Decode,
		// so this path never passed the MaxFeedMessageBytes gate. Pre-fix a
		// malformed route carrying a multi-megabyte body retained the whole
		// thing on the envelope (and RawMessage() cloned it per call) — with
		// the default 256-slot buffer that let a misbehaving broker pin
		// gigabytes, defeating the 8 MiB robustness boundary the decode path
		// enforces. retainedBody truncates + copies an oversized body so the
		// large backing array stays garbage-collectable.
		return &types.QueueMessage{
			UnparsableMessage: c.feedMessageFactory.BuildUnparsableMessage(ctx, &types.FeedMessage{
				BasicFeedMessage: types.BasicFeedMessage{
					RawMessage: rawOnError,
					RoutingKey: &types.RoutingKeyInfo{FullRoutingKey: d.RoutingKey},
					Timestamp:  timestamp,
				},
			}),
		}
	}

	queueMessage := &types.QueueMessage{}

	if bodyErr != nil {
		// Bounded diagnostics. Same event, level and ack behaviour as an
		// unparsable plain body.
		if errors.Is(bodyErr, feedXML.ErrPayloadTooLarge) && len(d.Body) <= feedXML.MaxFeedMessageBytes {
			// Decoded over the limit: what the plain path logs for a body
			// over the limit - the bounded preview - of the decoded prefix.
			c.logger.WithField("err", utils.ErrorPreview(bodyErr)).Errorf("failed to unmarshall route %s %s", utils.RoutePreview(d.RoutingKey), bodyLog())
		} else {
			// Could not be decoded: reason, route and size only, nothing
			// of the body.
			c.logger.WithField("err", utils.ErrorPreview(bodyErr)).Errorf("failed to decode gzip body route %s (%d bytes received)", utils.RoutePreview(d.RoutingKey), len(d.Body))
		}
		queueMessage.UnparsableMessage = c.feedMessageFactory.BuildUnparsableMessage(ctx, &types.FeedMessage{
			BasicFeedMessage: types.BasicFeedMessage{
				RawMessage: rawOnError,
				RoutingKey: routingKeyInfo,
				Timestamp:  timestamp,
			},
		})
		return queueMessage
	}

	if len(body) == 0 {
		c.logger.Warnf("received message without proper body from %s", utils.RoutePreview(d.RoutingKey))
		// No XML to read Created from; leave it zero. Sent stays as the
		// AMQP delivery timestamp (or zero if the broker didn't supply one).
		queueMessage.UnparsableMessage = c.feedMessageFactory.BuildUnparsableMessage(ctx, &types.FeedMessage{
			BasicFeedMessage: types.BasicFeedMessage{
				RawMessage: body,
				RoutingKey: routingKeyInfo,
				Timestamp:  timestamp,
			},
		})
		return queueMessage
	}

	message, err := feedXML.Decode(body)
	if err != nil {
		// Bounded diagnostics only — the body is untrusted and unbounded
		// (see utils.PayloadPreview); the full bytes stay available to
		// consumers on the UnparsableMessage below.
		switch {
		case errors.Is(err, feedXML.ErrUnknownMessage):
			c.logger.Errorf("unknown message - route %s %s", utils.RoutePreview(d.RoutingKey), bodyLog())
		default:
			c.logger.WithField("err", utils.ErrorPreview(err)).Errorf("failed to unmarshall route %s %s", utils.RoutePreview(d.RoutingKey), bodyLog())
		}
		// Decode failed — XML timestamp unavailable. Same shape as the
		// empty-body branch. retainedBody truncates + copies an oversized
		// body (ErrPayloadTooLarge is rejected before parsing) so the
		// multi-megabyte backing array is garbage-collectable rather than
		// pinned on the envelope and re-cloned by every RawMessage() call;
		// the diagnostic log above already records the full length.
		queueMessage.UnparsableMessage = c.feedMessageFactory.BuildUnparsableMessage(ctx, &types.FeedMessage{
			BasicFeedMessage: types.BasicFeedMessage{
				RawMessage: retainedBody(body),
				RoutingKey: routingKeyInfo,
				Timestamp:  timestamp,
			},
		})
		return queueMessage
	}

	// Cross-check the two independent identities the delivery carries
	// BEFORE anything downstream consumes them: the routing key (used to
	// build the public event) and the XML payload (used for cache
	// invalidation). Pre-fix they were never compared — a payload for
	// event B on event A's route mutated B's caches while being
	// delivered as an event for A, and an event payload on a system
	// route could reach cache hooks before being reported unparsable.
	// Mismatches become unparsable envelopes with NO decoded Message
	// attached, so cache invalidation and event enrichment never run
	// under the wrong identity.
	if verr := validateRouteIdentity(routingKeyInfo, message); verr != nil {
		c.logger.WithField("err", utils.ErrorPreview(verr)).Errorf("route/payload identity mismatch - route %s %s", utils.RoutePreview(d.RoutingKey), bodyLog())
		queueMessage.UnparsableMessage = c.feedMessageFactory.BuildUnparsableMessage(ctx, &types.FeedMessage{
			BasicFeedMessage: types.BasicFeedMessage{
				RawMessage: retainedBody(body),
				RoutingKey: routingKeyInfo,
				Timestamp:  timestamp,
			},
		})
		return queueMessage
	}

	// Required-attribute validation: XML decode only checks syntax, so a
	// MISSING attribute silently becomes a zero value that downstream
	// state/cache/recovery processing then acts on: a
	// zero-request_id snapshot_complete would be ACKed as an unknown
	// completion (real recovery stays pending), an absent `subscribed`
	// would read as "not subscribed" and could mark the producer down,
	// and an empty/unparseable event id would be delivered under routing
	// identity while cache invalidation silently skipped it. A message
	// that fails these checks becomes an UnparsableMessage — admitted +
	// ACKed (never redelivered) but carrying NO decoded Message, so none
	// of that processing runs under an unvalidated identity/payload.
	if verr := validateDecodedMessage(routingKeyInfo, message); verr != nil {
		c.logger.WithField("err", utils.ErrorPreview(verr)).Errorf("feed message failed required-attribute validation - route %s %s", utils.RoutePreview(d.RoutingKey), bodyLog())
		queueMessage.UnparsableMessage = c.feedMessageFactory.BuildUnparsableMessage(ctx, &types.FeedMessage{
			BasicFeedMessage: types.BasicFeedMessage{
				RawMessage: retainedBody(body),
				RoutingKey: routingKeyInfo,
				Timestamp:  timestamp,
			},
		})
		return queueMessage
	}

	// XML decoded — populate Created from the message's own timestamp,
	// matching Java/.NET. If the broker omitted a delivery timestamp,
	// fall back so Sent is at least as authoritative as Created.
	timestamp.Created = message.Timestamp()
	if timestamp.Sent.IsZero() {
		timestamp.Sent = timestamp.Created
	}
	timestamp.Published = time.Now()
	basicMessage := types.BasicFeedMessage{
		RawMessage: body,
		RoutingKey: routingKeyInfo,
		Timestamp:  timestamp,
	}

	queueMessage.RawFeedMessage = &types.RawFeedMessage{
		BasicFeedMessage: basicMessage,
		Message:          message,
		MessageInterest:  *c.messageInterest,
	}
	queueMessage.FeedMessage = &types.FeedMessage{
		BasicFeedMessage: basicMessage,
		Message:          message,
	}
	return queueMessage
}

// validateRouteIdentity cross-checks message kind and event identity
// between the parsed routing key and the decoded XML payload — see the
// call site in processDelivery for the failure modes this closes.
func validateRouteIdentity(rk *types.RoutingKeyInfo, msg types.BasicMessage) error {
	if rk == nil {
		return nil
	}
	_, isAlive := msg.(*feedXML.Alive)
	_, isSnapshot := msg.(*feedXML.SnapshotComplete)
	systemKind := isAlive || isSnapshot
	if rk.IsSystemRoutingKey != systemKind {
		if systemKind {
			return fmt.Errorf("system message %T arrived on an event route", msg)
		}
		return fmt.Errorf("event message %T arrived on a system route", msg)
	}
	if systemKind {
		return nil
	}
	// Event route + event payload: compare event ids when both sides
	// carry one (some message kinds have no event id attribute; an
	// empty XML id stays tolerated as absent).
	type eventIDer interface{ GetEventID() string }
	if em, ok := msg.(eventIDer); ok && rk.EventID != nil {
		if got := em.GetEventID(); got != "" {
			// Compare URN VALUES, not serialized text. ParseURN
			// canonicalizes (leading zeros: "od:match:007" → "od:match:7")
			// and the route id arrives already canonical, so a raw-string
			// compare spuriously rejected a payload that spelled a valid id
			// non-canonically. A payload id that does not parse cannot match
			// the parsed route id and is a genuine mismatch (validateDecoded-
			// Message rejects unparseable event ids on their own merits too).
			gotURN, perr := parseEventID(got)
			if perr != nil || gotURN.ToString() != rk.EventID.ToString() {
				return fmt.Errorf("payload event id %s does not match route event id %q", utils.IdentifierPreview(got), rk.EventID.ToString())
			}
		}
	}
	return nil
}

// validateDecodedMessage enforces required attributes that XML syntax
// validation alone cannot: an absent attribute decodes to a zero value
// that downstream processing would act on. See the call site for the
// consequences each check closes.
func validateDecodedMessage(rk *types.RoutingKeyInfo, msg types.BasicMessage) error {
	// Common required attributes on EVERY decoded feed message, system or
	// event. A missing product/timestamp XML attribute decodes to a zero
	// value downstream processing would act on: a zero product resolves to
	// the unknown-producer sentinel, and a zero timestamp yields a zero
	// Created that stalls monotonic processing/recovery cursors — which is
	// reachable for alive and snapshot_complete too, and they drive the
	// recovery state machine (a timestamp-less alive would record a zero
	// valid-alive generation / mis-compute the recovery range).
	if msg.Product() <= 0 {
		return fmt.Errorf("%T: non-positive product %d", msg, msg.Product())
	}
	if msg.Timestamp().IsZero() {
		return fmt.Errorf("%T: missing required timestamp", msg)
	}
	switch m := msg.(type) {
	case *feedXML.Alive:
		// subscribed must be EXPLICIT and boolean-valued: a missing
		// attribute (nil) read as false could mark the producer down.
		if m.Subscribed == nil {
			return fmt.Errorf("alive: missing required subscribed attribute")
		}
		if v := *m.Subscribed; v != 0 && v != 1 {
			return fmt.Errorf("alive: subscribed=%d out of range {0,1}", v)
		}
	case *feedXML.SnapshotComplete:
		// request_id identifies the recovery being completed; ids are
		// positive, so a zero (absent) id would falsely ACK an unknown
		// completion and strand the real recovery.
		if m.RequestID <= 0 {
			return fmt.Errorf("snapshot_complete: non-positive request_id %d", m.RequestID)
		}
	case *feedXML.OddsChange:
		if err := validateEventID(rk, m); err != nil {
			return err
		}
		return validateOutcomeMarkets("odds_change", m.Odds.Markets)
	case *feedXML.BetSettlement:
		if err := validateEventID(rk, m); err != nil {
			return err
		}
		return validateOutcomeMarkets("bet_settlement", m.Markets.Markets)
	case *feedXML.BetCancel:
		if err := validateEventID(rk, m); err != nil {
			return err
		}
		for _, mk := range m.Markets {
			if mk == nil {
				return fmt.Errorf("bet_cancel: nil market entry")
			}
			if mk.ID <= 0 {
				return fmt.Errorf("bet_cancel: non-positive market id %d", mk.ID)
			}
		}
	case *feedXML.RollbackBetSettlement:
		if err := validateEventID(rk, m); err != nil {
			return err
		}
		for _, mk := range m.Markets {
			if mk.ID <= 0 {
				return fmt.Errorf("rollback_bet_settlement: non-positive market id %d", mk.ID)
			}
		}
	case *feedXML.RollbackBetCancel:
		if err := validateEventID(rk, m); err != nil {
			return err
		}
		for _, mk := range m.Markets {
			if mk.ID <= 0 {
				return fmt.Errorf("rollback_bet_cancel: non-positive market id %d", mk.ID)
			}
		}
	case *feedXML.BetStop:
		return validateEventID(rk, m)
	case *feedXML.FixtureChange:
		return validateEventID(rk, m)
	default:
		// Fallback for any future event-addressed kind: it must carry a
		// nonempty, parseable event id — a missing/empty one is delivered
		// under routing identity while cache invalidation silently skips it
		// (ParseURN("") fails). Only checked for event routes (rk carries an
		// event id); system messages are handled by the cases above.
		type eventIDer interface{ GetEventID() string }
		if em, ok := msg.(eventIDer); ok && rk != nil && !rk.IsSystemRoutingKey {
			got := em.GetEventID()
			if got == "" {
				return fmt.Errorf("%T: missing required event_id", msg)
			}
			if _, err := parseEventID(got); err != nil {
				return fmt.Errorf("%T: unparseable event_id %s", msg, utils.IdentifierPreview(got))
			}
		}
	}
	return nil
}

// maxEventIDBytes bounds a payload event id before it is parsed. A genuine
// URN is a few dozen bytes, but the payload value is publisher-controlled and
// may be up to the feed message size limit, and ParseURN formats the whole
// value into its error: a longer id is rejected without parsing, so a flood
// of such messages costs no allocation the size of each id.
const maxEventIDBytes = 128

var errEventIDTooLong = errors.New("event id too long")

// parseEventID parses a payload event id, rejecting one longer than
// maxEventIDBytes before ParseURN sees it.
func parseEventID(id string) (*types.URN, error) {
	if len(id) > maxEventIDBytes {
		return nil, errEventIDTooLong
	}
	return types.ParseURN(id)
}

// eventBasicMessage is the shared surface of every event-addressed feed
// message: the BasicMessage attributes plus the payload event id.
type eventBasicMessage interface {
	types.BasicMessage
	GetEventID() string
}

// validateEventID enforces that an event-addressed message carries a
// nonempty, parseable event id. A missing/empty one is delivered under
// routing identity while cache invalidation silently skips it
// (ParseURN("") fails). Scoped to event routes (rk carries an event id);
// product and timestamp are validated commonly in validateDecodedMessage.
func validateEventID(rk *types.RoutingKeyInfo, msg eventBasicMessage) error {
	if rk != nil && !rk.IsSystemRoutingKey {
		got := msg.GetEventID()
		if got == "" {
			return fmt.Errorf("%T: missing required event_id", msg)
		}
		// The id is publisher-controlled and up to the message size limit,
		// and processDelivery logs this error per delivery: neither the
		// value nor ParseURN's own error (which embeds it) may be echoed whole.
		if _, err := parseEventID(got); err != nil {
			return fmt.Errorf("%T: unparseable event_id %s", msg, utils.IdentifierPreview(got))
		}
	}
	return nil
}

// validateOutcomeMarkets checks per-market and per-outcome identities for
// the message kinds that carry outcomes (odds_change, bet_settlement):
// market ids are positive and outcome ids nonempty. A missing id decodes
// to 0 / "" — a betting identity consumers must never act on, and one
// description enrichment silently drops.
func validateOutcomeMarkets(kind string, markets []*feedXML.MarketWithOutcome) error {
	for _, mk := range markets {
		if mk == nil {
			return fmt.Errorf("%s: nil market entry", kind)
		}
		if mk.ID <= 0 {
			return fmt.Errorf("%s: non-positive market id %d", kind, mk.ID)
		}
		for i := range mk.Outcomes {
			if mk.Outcomes[i].ID == "" {
				return fmt.Errorf("%s: market %d has an outcome with an empty id", kind, mk.ID)
			}
		}
	}
	return nil
}

func (c *ChannelConsumer) parseRoute(route string) (*types.RoutingKeyInfo, error) {
	parts := strings.Split(route, ".")
	if len(parts) != 8 {
		return nil, fmt.Errorf("incorrect route %s", utils.RoutePreview(route))
	}

	sportID := parts[4]
	eventID := parts[6]
	hasID := sportID != emptyPosition || eventID != emptyPosition
	if !hasID {
		return &types.RoutingKeyInfo{
			FullRoutingKey:     route,
			IsSystemRoutingKey: true,
		}, nil
	}

	var (
		err      error
		sportURN *types.URN
		eventURN *types.URN
	)
	if sportID != emptyPosition {
		sportURN, err = types.ParseURN(c.sportIDPrefix + sportID)
		if err != nil {
			// ParseURN's error embeds the raw value, and this error is
			// logged: name the route by its bounded preview instead.
			return nil, fmt.Errorf("incorrect route %s: unparseable sport id", utils.RoutePreview(route))
		}
	}

	eventType := parts[5]
	if eventType != emptyPosition && eventID != emptyPosition {
		eventURN, err = types.ParseURN(eventType + ":" + eventID)
		if err != nil {
			return nil, fmt.Errorf("incorrect route %s: unparseable event id", utils.RoutePreview(route))
		}
	}

	return &types.RoutingKeyInfo{
		FullRoutingKey:     route,
		SportID:            sportURN,
		EventID:            eventURN,
		IsSystemRoutingKey: false,
	}, nil
}
