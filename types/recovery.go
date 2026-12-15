package types

import (
	"time"
)

// RecoveryMessage is pipeline wiring between the recovery manager and
// the client's event pump. Exported for cross-package plumbing only —
// NOT part of the supported v1 API (consumers receive
// gosdk.RecoveryEvent); it may change or move under internal/ in any
// release.
type RecoveryMessage struct {
	ProducerStatus       ProducerStatus
	EventRecoveryMessage EventRecoveryMessage
}

// EventRecoveryMessage carries the per-event recovery completion
// payload published on RecoveryEvents() when a SnapshotComplete
// arrives for a request initiated via Client.RecoverEventOdds /
// RecoverEventStateful.
type EventRecoveryMessage interface {
	Message
	EventID() URN
	RequestID() int
}

// RecoveryRequestStatus is the terminal state of a per-request recovery.
type RecoveryRequestStatus int

const (
	// RecoveryStatusPending is the initial state — the API request was
	// accepted but no SnapshotComplete has arrived yet.
	RecoveryStatusPending RecoveryRequestStatus = iota
	// RecoveryStatusCompleted means SnapshotComplete arrived; recovery succeeded.
	RecoveryStatusCompleted
	// RecoveryStatusFailed means a downstream error or the producer was
	// flagged-down before recovery completed.
	RecoveryStatusFailed
	// RecoveryStatusTimedOut means the configured MaxRecoveryExecution
	// elapsed before the corresponding SnapshotComplete arrived.
	RecoveryStatusTimedOut
)

// String returns a stable human-readable label.
func (s RecoveryRequestStatus) String() string {
	switch s {
	case RecoveryStatusPending:
		return "pending"
	case RecoveryStatusCompleted:
		return "completed"
	case RecoveryStatusFailed:
		return "failed"
	case RecoveryStatusTimedOut:
		return "timed_out"
	default:
		return "unknown"
	}
}

// RecoveryResult is the outcome of a single recovery request.
type RecoveryResult struct {
	RequestID  int
	ProducerID int
	EventID    URN
	Status     RecoveryRequestStatus
	Err        error
	StartedAt  time.Time
	EndedAt    time.Time
}

// The session→recovery processing hooks (formerly
// types.RecoveryMessageProcessor) live unexported in the gosdk root
// package as of v1.0.0 — internal wiring, not consumer surface.

// RecoveryMarkerKind says what a RecoveryMarker ended.
type RecoveryMarkerKind int

const (
	// RecoveryMarkerSnapshot is the end of the snapshot recovery of a producer: the
	// one that brings it back up.
	RecoveryMarkerSnapshot RecoveryMarkerKind = iota + 1
	// RecoveryMarkerEvent is the end of an event recovery asked for with
	// Client.RecoverEventOdds or Client.RecoverEventStateful.
	RecoveryMarkerEvent
)

// String renders the kind for logs.
func (k RecoveryMarkerKind) String() string {
	switch k {
	case RecoveryMarkerSnapshot:
		return "Snapshot"
	case RecoveryMarkerEvent:
		return "Event"
	default:
		return "Unknown"
	}
}

// RecoveryMarkerOutcome is how the recovery a RecoveryMarker reports ended.
type RecoveryMarkerOutcome int

const (
	// RecoveryMarkerCompleted: every session that awaited the recovery took all of
	// its replay messages. A consumer that buffers live messages while the recovery
	// runs may apply them from here on.
	RecoveryMarkerCompleted RecoveryMarkerOutcome = iota + 1
	// RecoveryMarkerFailed: the recovery ended without reaching the session (refused
	// by the API, timed out, given up or lost with a queue). Its replay messages that
	// came are not the whole of what was asked for; the SDK asks again where it can.
	// More replay messages of it may still arrive after this marker, as ordinary
	// messages carrying its RequestID.
	RecoveryMarkerFailed
)

// String renders the outcome for logs.
func (o RecoveryMarkerOutcome) String() string {
	switch o {
	case RecoveryMarkerCompleted:
		return "Completed"
	case RecoveryMarkerFailed:
		return "Failed"
	default:
		return "Unknown"
	}
}

// RecoveryMarker is the end of a recovery, put into the stream of every session that
// awaited it (SessionMessage.RecoveryMarker), when the client was built with
// WithRecoveryMarkers(true). It comes after every replay message of the recovery that
// the session was handed, so a consumer reading Messages() in order knows the replay
// is over for it when it reads the marker.
//
// That holds for the replay received before the request's snapshot_complete. The feed can
// send a snapshot_complete when the recovery's deadline passes, or when part of it failed,
// while replay of that request is still on its way or is missing; the SDK cannot tell it
// from a full one, and replay that comes after it arrives as ordinary messages, before or after the marker (the
// marker is queued when the whole recovery has ended, not at this session's snapshot_complete).
// A failed marker says the SDK stopped waiting for the
// recovery, not that the broker stopped sending it: replay messages of it that are
// delivered afterwards are valid feed data, are not dropped, and arrive as ordinary
// messages after the marker (they carry RequestID where the message type has one). The
// recovery the SDK asks for next has its own marker, which comes after its own replay.
type RecoveryMarker struct {
	// Producer is the producer the recovery was for; nil when the SDK could not
	// look it up.
	Producer Producer
	// RequestID is the id of the recovery request, the one the replay messages
	// of the recovery carry.
	RequestID int
	Kind      RecoveryMarkerKind
	Outcome   RecoveryMarkerOutcome
}
