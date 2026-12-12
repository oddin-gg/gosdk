package gosdk

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/api"
	"github.com/oddin-gg/gosdk/internal/feed"
	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/internal/recovery"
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

func betStopOf(requestID *int) *feedXML.BetStop {
	return &feedXML.BetStop{MessageAttributes: feedXML.MessageAttributes{Product: 1, RequestID: requestID}}
}

func discard(t *testing.T, o *oddsFeedSessionImpl, wire types.BasicMessage) (acks int) {
	t.Helper()
	mi := types.AllMessageInterest
	o.processMessage(t.Context(), feed.QueueEnvelope{Msg: deliveryOf(wire), Ack: func() { acks++ }}, &mi, false)
	if len(o.msgCh) != 0 {
		t.Fatalf("the client was handed %d envelopes of a disabled producer", len(o.msgCh))
	}
	return acks
}

// The snapshot_complete of a request, the producer disabled: the recovery is told the
// session dropped it, the discard first and the completion after, so the recovery does not
// count as delivered; the delivery is acked, and the client receives nothing.
func TestSession_SnapshotCompleteOfADisabledProducerIsReportedAsDiscardedThenAsComplete(t *testing.T) {
	proc := &fakeSnapshotProcessor{}
	o := disabledProducerSession(t, proc)
	acks := discard(t, o, &feedXML.SnapshotComplete{ProductID: 1, RequestID: 42})
	if acks != 1 {
		t.Fatalf("acks = %d, want 1", acks)
	}
	want := [3]any{o.sessionID, 1, 42}
	if len(proc.discards) != 1 || proc.discards[0] != want {
		t.Fatalf("discards = %v, want one, of the session, producer 1 and request 42", proc.discards)
	}
	if len(proc.completes) != 1 || proc.completes[0] != want {
		t.Fatalf("completions = %v, want one, of the session, producer 1 and request 42", proc.completes)
	}
	if got := proc.order; len(got) != 2 || got[0] != "discarded" || got[1] != "complete" {
		t.Fatalf("order = %v, want the discard before the completion", got)
	}
}

// Not admitted, either of the two, the marker stays unacked for redelivery.
func TestSession_SnapshotCompleteOfADisabledProducerNotAdmittedIsNotAcked(t *testing.T) {
	for name, proc := range map[string]*fakeSnapshotProcessor{
		"completion":  {err: errors.New("recovery manager closed")},
		"the discard": {discardErr: errors.New("recovery manager closed")},
	} {
		t.Run(name, func(t *testing.T) {
			o := disabledProducerSession(t, proc)
			if acks := discard(t, o, &feedXML.SnapshotComplete{ProductID: 1, RequestID: 42}); acks != 0 {
				t.Fatalf("acks = %d, want 0", acks)
			}
		})
	}
}

// A message of a recovery, which carries its request id, is reported once per request, however
// many follow; the next request is reported again; a live message carries none and says
// nothing. Every one is acked and none reaches the client.
func TestSession_RecoveryMessagesOfADisabledProducerAreReportedOncePerRequest(t *testing.T) {
	proc := &fakeSnapshotProcessor{}
	o := disabledProducerSession(t, proc)
	id42, id43, zero := 42, 43, 0
	acks := 0
	for _, id := range []*int{&id42, &id42, &id42, nil, &zero, &id43, &id43} {
		acks += discard(t, o, betStopOf(id))
	}
	if acks != 7 {
		t.Fatalf("acks = %d, want 7", acks)
	}
	if len(proc.discards) != 2 || proc.discards[0] != [3]any{o.sessionID, 1, 42} || proc.discards[1] != [3]any{o.sessionID, 1, 43} {
		t.Fatalf("discards = %v, want requests 42 and 43, once each", proc.discards)
	}
	if proc.calls.Load() != 0 {
		t.Fatal("a completion was reported for messages that are no snapshot_complete")
	}
}

// Messages that alternate two request ids are reported once for each, not on every switch.
func TestSession_AlternatingRequestIdsOfADisabledProducerAreReportedOnceEach(t *testing.T) {
	proc := &fakeSnapshotProcessor{}
	o := disabledProducerSession(t, proc)
	id42, id43 := 42, 43
	for i := range 10_000 {
		id := &id42
		if i%2 == 1 {
			id = &id43
		}
		discard(t, o, betStopOf(id))
	}
	if len(proc.discards) != 2 {
		t.Fatalf("%d reports for 10000 messages of two requests, want 2", len(proc.discards))
	}
}

func TestSession_LiveMessageOfADisabledProducerSaysNothingToTheRecovery(t *testing.T) {
	proc := &fakeSnapshotProcessor{}
	o := disabledProducerSession(t, proc)
	if acks := discard(t, o, betStopOf(nil)); acks != 1 || len(proc.discards) != 0 || proc.calls.Load() != 0 {
		t.Fatalf("acks = %d, discards = %v, completions = %d, want 1, none, 0", acks, proc.discards, proc.calls.Load())
	}
}

// A discarded message whose report is not admitted is acked all the same: it is dropped either
// way, and the report is tried again with the next message of the request.
func TestSession_DiscardedMessageWhoseReportIsNotAdmittedIsAckedAndReportedAgain(t *testing.T) {
	proc := &fakeSnapshotProcessor{discardErr: errors.New("recovery manager closed")}
	o := disabledProducerSession(t, proc)
	id := 42
	if acks := discard(t, o, betStopOf(&id)) + discard(t, o, betStopOf(&id)); acks != 2 {
		t.Fatalf("acks = %d, want 2", acks)
	}
	if len(proc.discards) != 2 {
		t.Fatalf("reports = %d, want a report with each message while none is admitted", len(proc.discards))
	}
}

// callLog is a recovery processor that records every call that reaches the recovery, whatever it is.
type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (c *callLog) add(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, name)
}

func (c *callLog) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

func (c *callLog) OnFeedChannelLost(uuid.UUID, uint64)                  { c.add("channel lost") }
func (c *callLog) OnFeedChannelRestored(uuid.UUID, uint64)              { c.add("channel restored") }
func (c *callLog) OnFeedSessionGone(uuid.UUID)                          { c.add("session gone") }
func (c *callLog) RegisterSessionResetter(uuid.UUID, recovery.Resetter) { c.add("resetter") }
func (c *callLog) OnFeedChannelResetDone(uuid.UUID, uint64, bool, uint64, uint64) {
	c.add("reset done")
}
func (c *callLog) OnClientSessionOpened(uuid.UUID, types.MessageInterest, recovery.Stamp) {
	c.add("session opened")
}
func (c *callLog) OnMessageProcessingStarted(uuid.UUID, int, recovery.Stamp) {
	c.add("processing started")
}
func (c *callLog) OnMessageProcessingEnded(uuid.UUID, int, time.Time) { c.add("processing ended") }
func (c *callLog) OnMessageProcessed(uuid.UUID, int, time.Time, recovery.Stamp, uint64, int) {
	c.add("processed")
}
func (c *callLog) OnSessionAlive(uuid.UUID, int, time.Time, recovery.Stamp, uint64, bool, bool) {
	c.add("session alive")
}
func (c *callLog) OnAliveReceived(int, types.MessageTimestamp, recovery.Stamp, bool, uint64) {
	c.add("alive")
}
func (c *callLog) OnDisabledAlive(int, time.Time, recovery.Stamp) { c.add("alive clock") }
func (c *callLog) OnRecoveryDiscarded(context.Context, uuid.UUID, int, int) error {
	c.add("discarded")
	return nil
}
func (c *callLog) OnSnapshotCompleteReceived(context.Context, uuid.UUID, int, int, recovery.Stamp) (bool, error) {
	c.add("snapshot complete")
	return true, nil
}

func (c *callLog) OnSnapshotCompleteSettled(context.Context, uuid.UUID, int, int) error { return nil }

// Everything else of a disabled producer is dropped and acked, nothing told to the recovery of
// its status: the machine ignores the alives of a disabled producer, and a lane whose checkpoint
// stays where it was only makes the recovery after enabling start earlier. The alive of the
// SDK's own alive session and of a session of the client are both dropped; the first tells the
// recovery its clock alone, as the producer's clock runs whatever the client's state of it.
func TestSession_AliveOfADisabledProducerIsAckedAndTellsTheRecoveryItsClockAlone(t *testing.T) {
	for mi, want := range map[types.MessageInterest][]string{
		types.AllMessageInterest: nil,
		types.SystemAliveOnly:    {"alive clock"},
	} {
		calls := &callLog{}
		o := disabledProducerSession(t, &fakeSnapshotProcessor{})
		o.recoveryMessageProcessor = calls
		subscribed := 1
		acks := 0
		o.processMessage(t.Context(), feed.QueueEnvelope{
			Msg: deliveryOf(&feedXML.Alive{ProductID: 1, Subscribed: &subscribed}),
			Ack: func() { acks++ },
		}, &mi, false)
		if got := calls.all(); !slices.Equal(got, want) || acks != 1 || len(o.msgCh) != 0 {
			t.Fatalf("%s: calls = %v, acks = %d, envelopes = %d, want %v, 1, 0", mi, got, acks, len(o.msgCh), want)
		}
	}
}

// The control: the same alive of an enabled producer does reach the recovery, so the log sees it.
func TestSession_AliveOfAnEnabledProducerReachesTheRecovery(t *testing.T) {
	calls := &callLog{}
	o := disabledProducerSession(t, &fakeSnapshotProcessor{})
	if err := o.producerManager.SetProducerState(t.Context(), 1, true); err != nil {
		t.Fatal(err)
	}
	o.recoveryMessageProcessor = calls
	mi := types.SystemAliveOnly
	subscribed := 1
	o.processMessage(t.Context(), feed.QueueEnvelope{
		Msg: deliveryOf(&feedXML.Alive{ProductID: 1, Subscribed: &subscribed}),
		Ack: func() {},
	}, &mi, false)
	if got := calls.all(); len(got) != 1 || got[0] != "alive" {
		t.Fatalf("calls = %v, want the alive", got)
	}
}
