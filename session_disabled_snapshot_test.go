package gosdk

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/api"
	"github.com/oddin-gg/gosdk/internal/feed"
	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/types"
)

// disabledProducerSession is a session whose producer 1 the client has disabled.
func disabledProducerSession(t *testing.T, proc *fakeSnapshotProcessor) *oddsFeedSessionImpl {
	t.Helper()
	cfg := &fakeOFC{}
	srv := catalogFixtureServer(t)
	t.Cleanup(srv.Close)
	apiClient := api.New(cfg)
	apiClient.SetHTTPClient(newTestHTTPClient(srv))
	pm := producer.NewManager(cfg, apiClient, log.New(nil))
	if err := pm.Open(t.Context()); err != nil {
		t.Fatalf("producer manager open: %v", err)
	}
	if err := pm.SetProducerState(t.Context(), 1, false); err != nil {
		t.Fatalf("disable producer: %v", err)
	}
	return &oddsFeedSessionImpl{
		producerManager:          pm,
		cacheManager:             &spyCacheNotifier{},
		recoveryMessageProcessor: proc,
		logger:                   discardLogger(),
		msgCh:                    make(chan sessionEnvelope, 4),
		sessionID:                uuid.New(),
	}
}

func deliveryOf(wire types.BasicMessage) *types.QueueMessage {
	basic := types.BasicFeedMessage{
		RawMessage: []byte("<m/>"),
		RoutingKey: &types.RoutingKeyInfo{FullRoutingKey: "-.-.-.m.1.-.-.-"},
	}
	return &types.QueueMessage{FeedMessage: &types.FeedMessage{BasicFeedMessage: basic, Message: wire}}
}

// The snapshot_complete of a recovery is the SDK's own protocol message: the recovery
// in flight waits for it whether or not the client has the producer enabled at the
// moment it arrives. It reaches the recovery actor, is acked once, and the client
// receives nothing of the disabled producer.
func TestSession_SnapshotCompleteOfADisabledProducerReachesTheRecoveryActor(t *testing.T) {
	proc := &fakeSnapshotProcessor{}
	o := disabledProducerSession(t, proc)
	mi := types.AllMessageInterest
	acks := 0
	o.processMessage(t.Context(), feed.QueueEnvelope{
		Msg: deliveryOf(&feedXML.SnapshotComplete{ProductID: 1, RequestID: 42}),
		Ack: func() { acks++ },
	}, &mi, false)
	if proc.calls.Load() != 1 {
		t.Fatalf("OnSnapshotCompleteReceived calls = %d, want 1", proc.calls.Load())
	}
	if acks != 1 {
		t.Fatalf("acks = %d, want 1", acks)
	}
	if len(o.msgCh) != 0 {
		t.Fatalf("the client was handed %d envelopes of a disabled producer", len(o.msgCh))
	}
}

// Not admitted to the recovery actor, the completion stays unacked for redelivery, as
// it does for an enabled producer.
func TestSession_SnapshotCompleteOfADisabledProducerNotAdmittedIsNotAcked(t *testing.T) {
	proc := &fakeSnapshotProcessor{err: errors.New("recovery manager closed")}
	o := disabledProducerSession(t, proc)
	mi := types.AllMessageInterest
	acks := 0
	o.processMessage(t.Context(), feed.QueueEnvelope{
		Msg: deliveryOf(&feedXML.SnapshotComplete{ProductID: 1, RequestID: 42}),
		Ack: func() { acks++ },
	}, &mi, false)
	if proc.calls.Load() != 1 || acks != 0 {
		t.Fatalf("calls = %d, acks = %d, want 1 and 0", proc.calls.Load(), acks)
	}
}

// Everything else of a disabled producer is dropped and acked, nothing told to the actor:
// the machine ignores the alives of a disabled producer, and a lane whose checkpoint stays
// where it was only makes the recovery after enabling start earlier.
func TestSession_AliveOfADisabledProducerIsAckedAndTellsTheActorNothing(t *testing.T) {
	proc := &fakeSnapshotProcessor{}
	o := disabledProducerSession(t, proc)
	mi := types.AllMessageInterest
	acks := 0
	subscribed := 1
	o.processMessage(t.Context(), feed.QueueEnvelope{
		Msg: deliveryOf(&feedXML.Alive{ProductID: 1, Subscribed: &subscribed}),
		Ack: func() { acks++ },
	}, &mi, false)
	if proc.calls.Load() != 0 || acks != 1 || len(o.msgCh) != 0 {
		t.Fatalf("snapshot calls = %d, acks = %d, envelopes = %d, want 0, 1, 0", proc.calls.Load(), acks, len(o.msgCh))
	}
}
