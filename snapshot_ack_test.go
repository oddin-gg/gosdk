package gosdk

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// fakeSnapshotProcessor is a recoveryMessageProcessor whose
// OnSnapshotCompleteReceived returns a configurable error, to drive the
// session's ack-only-when-admitted branch.
type fakeSnapshotProcessor struct {
	err   error
	calls atomic.Int32
	// discards are the reports of dropped recovery messages, as session, producer and request id.
	discardMu sync.Mutex
	discards  [][3]any
	// completes are the completions, as session, producer and request id.
	completes [][3]any
	// order is the calls in the order they came: "discarded" and "complete".
	order []string
	// discardErr is what OnRecoveryDiscarded answers.
	discardErr error
}

func (f *fakeSnapshotProcessor) OnRecoveryDiscarded(_ context.Context, s uuid.UUID, p, req int) error {
	f.discardMu.Lock()
	defer f.discardMu.Unlock()
	f.discards = append(f.discards, [3]any{s, p, req})
	f.order = append(f.order, "discarded")
	return f.discardErr
}

func (f *fakeSnapshotProcessor) OnMessageProcessingStarted(uuid.UUID, int, recovery.Stamp) {}
func (f *fakeSnapshotProcessor) OnMessageProcessingEnded(uuid.UUID, int, time.Time)        {}
func (f *fakeSnapshotProcessor) OnAliveReceived(int, types.MessageTimestamp, recovery.Stamp, bool, uint64) {
}
func (*fakeSnapshotProcessor) OnDisabledAlive(int, time.Time, recovery.Stamp) {}
func (f *fakeSnapshotProcessor) OnSnapshotCompleteReceived(_ context.Context, s uuid.UUID, p, req int, _ recovery.Stamp) (bool, error) {
	f.calls.Add(1)
	f.discardMu.Lock()
	f.completes = append(f.completes, [3]any{s, p, req})
	f.order = append(f.order, "complete")
	f.discardMu.Unlock()
	return f.err == nil, f.err
}

func (f *fakeSnapshotProcessor) OnSnapshotCompleteSettled(context.Context, uuid.UUID, int, int) error {
	return nil
}

func (f *fakeSnapshotProcessor) OnFeedChannelLost(uuid.UUID, uint64)                            {}
func (f *fakeSnapshotProcessor) OnFeedChannelRestored(uuid.UUID, uint64)                        {}
func (f *fakeSnapshotProcessor) RegisterSessionResetter(uuid.UUID, recovery.Resetter)           {}
func (f *fakeSnapshotProcessor) OnFeedChannelResetDone(uuid.UUID, uint64, bool, uint64, uint64) {}
func (f *fakeSnapshotProcessor) OnFeedSessionGone(uuid.UUID)                                    {}
func (f *fakeSnapshotProcessor) OnClientSessionOpened(uuid.UUID, types.MessageInterest, recovery.Stamp) {
}

// TestSession_SnapshotComplete_AckOnlyWhenAdmitted pins the High-finding
// fix: a snapshot_complete delivery is acked ONLY when the recovery
// actor admits it. If admission fails (ctx cancelled / recovery manager
// shutting down), the delivery must stay UNACKED so the broker
// redelivers — a dropped-then-acked completion would strand recovery
// until MaxRecoveryExecution.
func TestSession_SnapshotComplete_AckOnlyWhenAdmitted(t *testing.T) {
	newFM := func() *types.FeedMessage {
		return &types.FeedMessage{
			BasicFeedMessage: types.BasicFeedMessage{
				Timestamp: types.MessageTimestamp{Created: time.Now()},
			},
			Message: &feedXML.SnapshotComplete{ProductID: 1, RequestID: 42},
		}
	}

	t.Run("admitted -> acked", func(t *testing.T) {
		proc := &fakeSnapshotProcessor{err: nil}
		o := &oddsFeedSessionImpl{
			cacheManager:             &spyCacheNotifier{},
			recoveryMessageProcessor: proc,
			logger:                   discardLogger(),
			msgCh:                    make(chan sessionEnvelope, 1),
			sessionID:                uuid.New(),
		}
		var acked atomic.Int32
		o.processFeedMessage(t.Context(), newFM(), types.AllMessageInterest, func() { acked.Add(1) }, false, nil, 0, 1)
		if proc.calls.Load() != 1 {
			t.Fatalf("OnSnapshotCompleteReceived calls = %d, want 1", proc.calls.Load())
		}
		if acked.Load() != 1 {
			t.Fatalf("admitted snapshot_complete acks = %d, want 1", acked.Load())
		}
	})

	t.Run("not admitted -> not acked", func(t *testing.T) {
		proc := &fakeSnapshotProcessor{err: errors.New("recovery manager closed")}
		o := &oddsFeedSessionImpl{
			cacheManager:             &spyCacheNotifier{},
			recoveryMessageProcessor: proc,
			logger:                   discardLogger(),
			msgCh:                    make(chan sessionEnvelope, 1),
			sessionID:                uuid.New(),
		}
		var acked atomic.Int32
		o.processFeedMessage(t.Context(), newFM(), types.AllMessageInterest, func() { acked.Add(1) }, false, nil, 0, 1)
		if proc.calls.Load() != 1 {
			t.Fatalf("OnSnapshotCompleteReceived calls = %d, want 1", proc.calls.Load())
		}
		if acked.Load() != 0 {
			t.Fatalf("un-admitted snapshot_complete acks = %d, want 0 (must be redelivered)", acked.Load())
		}
	})
}
