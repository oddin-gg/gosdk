package types

import (
	"slices"
	"time"
)

// ProducerScope identifies the market phase a producer serves. It is a
// typed string whose values match the feed's wire representation, so a
// scope is self-describing in logs and JSON and maps trivially from the
// producer catalog. A producer may serve more than one scope (see
// Producer.ProducerScopes and the ProducerHasScope helper).
type ProducerScope string

// ProducerScopes
const (
	LiveProducerScope     ProducerScope = "live"
	PrematchProducerScope ProducerScope = "prematch"
)

// RecoveryInfo ...
//
// v2.29 reshape: NodeID() migrated from *int to Optional[int].
type RecoveryInfo interface {
	After() time.Time
	Timestamp() time.Time
	RequestID() int
	Successful() bool
	NodeID() Optional[int]
}

// Producer ...
type Producer interface {
	ID() int
	Name() string
	Description() string
	LastMessageTimestamp() time.Time
	IsAvailable() bool
	IsEnabled() bool
	IsFlaggedDown() bool
	APIEndpoint() string
	// ProducerScopes returns every market phase this producer serves.
	ProducerScopes() []ProducerScope
	LastProcessedMessageGenTimestamp() time.Time
	ProcessingQueDelay() time.Duration
	// TimestampForRecovery is the point a client that restarts resumes from:
	// the oldest time any subscription may still be missing messages of this
	// producer from, as the recovery of the feed knows it. Before the feed has
	// connected it is the start set with SetProducerRecoveryFromTimestamp. It
	// can move back as a loss opens a gap, and forward as a recovery closes it.
	// A producer disabled before the SDK has had an alive of it, also one disabled
	// before the feed opened and never enabled since, has the zero time, a full
	// snapshot, until that alive, whatever start was set: the SDK cannot place the
	// disable on the producer's clock before the alive shows that clock. The zero
	// time also stands while a gap that needs a full snapshot is outstanding
	// (one asked and not completed, or one a subscription that opened during it
	// missed and that has a gap of its own to recover): a time would restart
	// without it, and the zero time means that nothing older is safe to resume
	// from, a full snapshot, until one completes. A quiet subscription that
	// merely opened during a full snapshot, with no gap and not late, keeps a
	// timed point.
	//
	// After Client.Close returns nil the point is safe for a restart: a client
	// started from it asks no recovery that starts later than the running client
	// would have asked after handling every fact posted before Close began, and
	// where the running client could still come to ask a full snapshot for a
	// subscription that was open at Close, the point is the zero time: a
	// subscription that missed a full snapshot and is late or whose producer is
	// disabled, a subscription the safety net could still reset whose gap would ask
	// one, and a full snapshot in flight with a late subscription. A zero
	// that was not needed costs one extra full snapshot after the restart. Close
	// settles the point before it publishes it: it reads the enabled state of the
	// producers, handles the events it was already given, and judges what is
	// still waiting; with facts left when the shutdown budget runs out, the point
	// is the zero time for a producer that has had a full snapshot asked since
	// the client started or whose first recovery is still to complete. Not
	// covered: a producer enabled or disabled after Close began, and what the
	// connection reports once Close has started closing it (the loss of a queue
	// caused by Close itself); a process that is killed; and a Close that
	// returns an error, whose point must not be persisted. A Close during the
	// first full snapshot, or with a subscription idle for longer than
	// WithMaxInactivity that missed a full snapshot, gives the zero time.
	// A point that has already fallen out of the producer's recovery window
	// is not recoverable beyond the window's start: messages older than the
	// window are lost to any request; none inside it are, with two exceptions.
	// A gap older than the window is requested from the window's start plus an
	// edge margin (a minute, at most a quarter of the window), unless a start
	// still inside the window makes the request earlier, so the messages within
	// that margin of the window's start can be lost. And
	// a gap that began inside the window and asks again for a recovery that
	// began before it, once that earlier start has left the window, is
	// requested from the earliest start still inside the window (a gap's own
	// start, or a recovery's start a gap asks again for), not from the
	// window's start, so the part of that earlier recovery's replay between
	// the window's start and that start, still inside the window, is skipped.
	// The client's own
	// setter, SetProducerRecoveryFromTimestamp, does not accept such a point:
	// it returns an error and sets nothing (and the same for a producer whose
	// window is zero and any point in the past). The caller then decides: the
	// zero time, which asks a full snapshot, or a point inside the window,
	// accepting the loss of what lies before it.
	//
	// The SDK acks a message when it enters the subscription's buffer, and the
	// point counts it from then on, whether or not the client has read it. After
	// a Client.Close that completed (it returned nil: the recovery has stopped
	// and every subscription has ended) and whose consumers read what the
	// subscriptions had admitted, resuming from the point (pass it to
	// SetProducerRecoveryFromTimestamp) misses nothing. A Close that returned an
	// error or timed out has not frozen the point for good. When
	// the process ends before the client has read them, the messages still in a subscription's
	// buffer are lost, and the point does not cover them: they lie before it.
	// Client.Close freezes the point before it closes the subscriptions, so the
	// point only moves back from then on; subscriptions closed one by one before
	// it can move the point forward past what one that is behind missed.
	TimestampForRecovery() time.Time
	StatefulRecoveryWindowInMinutes() int
	RecoveryInfo() *RecoveryInfo
}

// ProducerHasScope reports whether the producer serves the given scope.
// It is a free function rather than a Producer method on purpose: the
// result is fully derivable from ProducerScopes(), so adding it to the
// interface would force every consumer mock / fake of Producer to
// implement it for no benefit. Consumers who want the membership check
// call this; the SDK uses it internally too.
//
// A nil producer has no scopes — fail closed rather than panic, matching
// MessageInterest.IsProducerInterested's nil handling.
func ProducerHasScope(p Producer, scope ProducerScope) bool {
	if p == nil {
		return false
	}
	return slices.Contains(p.ProducerScopes(), scope)
}

// ProducerStatus is the producer-side payload published on
// RecoveryEvents() whenever the producer's status changes: when it goes
// up or down, and also when only IsDelayed flips while it stays up or
// down. A down status can therefore repeat with the same reason; compare
// IsDown and ProducerStatusReason with the previous status rather than
// counting statuses as up/down transitions. v2.33 relocated from
// types/message.go (the interface is a producer-state concept, not a
// message concept).
type ProducerStatus interface {
	Message
	IsDown() bool
	IsDelayed() bool
	ProducerStatusReason() ProducerStatusReason
}

// RecoveryState is the per-producer recovery state-machine label —
// distinct from RecoveryRequestStatus (per-request terminal state).
// v2.33 relocated from types/recovery.go.
type RecoveryState int

// RecoveryStates
const (
	DefaultRecoveryState     RecoveryState = 0
	NotStartedRecoveryState  RecoveryState = 1
	StartedRecoveryState     RecoveryState = 2
	CompletedRecoveryState   RecoveryState = 3
	InterruptedRecoveryState RecoveryState = 4
	ErrorRecoveryState       RecoveryState = 5
)

// ProducerStatusReason is the reason behind a producer status
// transition (paired with a Up/Down direction). v2.33 relocated
// from types/recovery.go.
type ProducerStatusReason int

// ProducerStatusReasons
const (
	ErrorProducerStatusReason                          ProducerStatusReason = 0
	FirstRecoveryCompletedProducerStatusReason         ProducerStatusReason = 1
	ProcessingQueueDelayStabilizedProducerStatusReason ProducerStatusReason = 2
	ReturnedFromInactivityProducerStatusReason         ProducerStatusReason = 3
	AliveIntervalViolationProducerStatusReason         ProducerStatusReason = 4
	ProcessingQueueDelayViolationProducerStatusReason  ProducerStatusReason = 5
	OtherProducerStatusReason                          ProducerStatusReason = 6
	// ConnectionDownProducerStatusReason: a subscription's consumer
	// channel was lost — with the whole AMQP connection, or alone on a
	// channel-level exception. The subscription queues are exclusive and
	// auto-delete, so the queue died with the channel and everything
	// published until the SDK re-binds is gone from the broker. Raised
	// at the moment of loss, before any reconnect, for the producers the
	// lost subscription served; once the subscription's queue is bound again
	// a snapshot recovery reaching back to what the subscription had finished
	// follows.
	ConnectionDownProducerStatusReason ProducerStatusReason = 7
)

// ProducerDownReason narrows the reason for a producer-down
// transition. v2.33 relocated from types/recovery.go.
type ProducerDownReason int

// ProducerDownReasons
const (
	DefaultProducerDownReason                       ProducerDownReason = 0
	AliveInternalViolationProducerDownReason        ProducerDownReason = 1
	ProcessingQueueDelayViolationProducerDownReason ProducerDownReason = 2
	// ConnectionDownProducerDownReason is raised the moment a consumer
	// channel is lost; see ConnectionDownProducerStatusReason.
	ConnectionDownProducerDownReason ProducerDownReason = 3
	OtherProducerDownReason          ProducerDownReason = 6
)

// ToProducerStatusReason maps a producer-down reason to the broader
// ProducerStatusReason space.
func (p ProducerDownReason) ToProducerStatusReason() ProducerStatusReason {
	switch p {
	case AliveInternalViolationProducerDownReason:
		return AliveIntervalViolationProducerStatusReason
	case ProcessingQueueDelayViolationProducerDownReason:
		return ProcessingQueueDelayViolationProducerStatusReason
	case ConnectionDownProducerDownReason:
		return ConnectionDownProducerStatusReason
	case OtherProducerDownReason:
		return OtherProducerStatusReason
	default:
		return ErrorProducerStatusReason
	}
}

// ProducerUpReason narrows the reason for a producer-up transition.
// v2.33 relocated from types/recovery.go.
type ProducerUpReason int

// ProducerUpReasons
const (
	DefaultProducerUpReason                        ProducerUpReason = 0
	FirstRecoveryCompletedProducerUpReason         ProducerUpReason = 1
	ProcessingQueueDelayStabilizedProducerUpReason ProducerUpReason = 2
	ReturnedFromInactivityProducerUpReason         ProducerUpReason = 3
)

// ToProducerStatusReason maps a producer-up reason to the broader
// ProducerStatusReason space.
func (p ProducerUpReason) ToProducerStatusReason() ProducerStatusReason {
	switch p {
	case FirstRecoveryCompletedProducerUpReason:
		return FirstRecoveryCompletedProducerStatusReason
	case ProcessingQueueDelayStabilizedProducerUpReason:
		return ProcessingQueueDelayStabilizedProducerStatusReason
	case ReturnedFromInactivityProducerUpReason:
		return ReturnedFromInactivityProducerStatusReason
	default:
		return ErrorProducerStatusReason
	}
}
