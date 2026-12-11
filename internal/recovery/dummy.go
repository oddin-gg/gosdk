package recovery

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// DummyManager ...
type DummyManager struct {
}

// OnMessageProcessingStarted ...
func (d DummyManager) OnMessageProcessingStarted(sessionID uuid.UUID, producerID int, taken Stamp) {
}

// OnMessageProcessingEnded ...
func (d DummyManager) OnMessageProcessingEnded(sessionID uuid.UUID, producerID int, timestamp time.Time) {
}

// OnAliveReceived ...
func (d DummyManager) OnAliveReceived(producerID int, timestamp types.MessageTimestamp, received Stamp, isSubscribed bool, enableEpoch uint64) {
}

// OnDisabledAlive ...
func (d DummyManager) OnDisabledAlive(int, time.Time, Stamp) {}

// OnRecoveryDiscarded ...
func (d DummyManager) OnRecoveryDiscarded(ctx context.Context, session uuid.UUID, producerID int, requestID int) error {
	return nil
}

// OnSnapshotCompleteReceived ...
func (d DummyManager) OnSnapshotCompleteReceived(ctx context.Context, session uuid.UUID, producerID int, requestID int, taken Stamp) (bool, error) {
	return false, nil
}

// OnSnapshotCompleteSettled ...
func (d DummyManager) OnSnapshotCompleteSettled(ctx context.Context, session uuid.UUID, producerID int, requestID int) error {
	return nil
}

// OnMessageProcessed ...
func (d DummyManager) OnMessageProcessed(uuid.UUID, int, time.Time, Stamp, uint64, int) {}

// OnSessionAlive ...
func (d DummyManager) OnSessionAlive(uuid.UUID, int, time.Time, Stamp, uint64, bool, bool) {
}

// OnFeedChannelLost ...
func (d DummyManager) OnFeedChannelLost(uuid.UUID, uint64) {}

func (d DummyManager) OnFeedChannelRestored(uuid.UUID, uint64) {}

// RegisterSessionResetter ...
func (d DummyManager) RegisterSessionResetter(uuid.UUID, Resetter) {}

// OnFeedChannelResetDone ...
func (d DummyManager) OnFeedChannelResetDone(uuid.UUID, uint64, bool, uint64, uint64) {}

func (d DummyManager) OnFeedSessionGone(uuid.UUID) {}

func (d DummyManager) OnClientSessionOpened(uuid.UUID, types.MessageInterest, Stamp) {}
