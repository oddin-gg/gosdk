package gosdk

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/api"
	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// departedHarness is a client with two sessions on a real recovery manager, each with its own
// subscription and pump.
type departedHarness struct {
	c     *Client
	mgr   *recovery.Manager
	pm    *producer.Manager
	o     [2]*oddsFeedSessionImpl
	sub   [2]*Subscription
	first int
}

func newDepartedHarness(t *testing.T) *departedHarness {
	t.Helper()
	cfg := &fakeOFC{}
	api0 := newRecoveryAPI(t)
	apiClient := api.New(cfg)
	apiClient.SetHTTPClient(newTestHTTPClient(api0.srv))
	pm := producer.NewManager(cfg, apiClient, log.New(nil))
	mgr := recovery.NewManager(cfg, pm, apiClient, log.New(nil), 0)
	h := &departedHarness{pm: pm, mgr: mgr}
	h.c = &Client{subs: map[uuid.UUID]*Subscription{}, opening: map[uuid.UUID]*Subscription{}, logger: discardLogger(), cfg: Config{recoveryMarkers: true}}
	mgr.SetRequestEndHandler(h.c.onRequestEnd)
	if _, err := mgr.Open(t.Context()); err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(mgr.Close)
	for i := range h.o {
		o := &oddsFeedSessionImpl{
			producerManager: pm, cacheManager: &spyCacheNotifier{}, recoveryMessageProcessor: mgr,
			logger: discardLogger(), msgCh: make(chan sessionEnvelope), sessionID: uuid.New(),
		}
		o.gone = &sessionGone{post: o.postGone}
		mgr.OnClientSessionOpened(o.sessionID, types.AllMessageInterest, o.stamp())
		mgr.OnFeedChannelRestored(o.sessionID, 0)
		sub := &Subscription{
			id: uuid.New(), messages: make(chan types.SessionMessage, 4), closed: make(chan struct{}),
			underlying: &pumpFakeSession{respCh: o.msgCh, of: o}, client: h.c, pumpDone: make(chan struct{}),
			pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: 10 * time.Second,
		}
		h.c.subs[sub.id] = sub
		h.c.opening[o.sessionID] = sub
		h.c.wg.Add(1)
		go h.c.pumpSubscription(sub)
		h.o[i], h.sub[i] = o, sub
	}
	now := h.o[0].stamp()
	_, epoch, _ := pm.ProducerEnableEpoch(t.Context(), 1)
	mgr.OnAliveReceived(1, types.MessageTimestamp{Created: now.Wall(), Received: now.Wall()}, now, true, epoch)
	waitUntil(t, "the first recovery", func() bool { return len(api0.requests()) == 1 })
	h.first = api0.requests()[0]
	return h
}

// A session the recovery dropped (the producer was disabled while its replay arrived) is
// closed gracefully and its pump has finished, while its buffer still holds an unread message
// and the close waits for the consumer. The other session settles afterwards and the recovery
// ends: no marker is queued for the subscription whose pump is gone, and the close reports a
// clean drain once the consumer has read the message.
func TestDeparted_ADroppedSessionThatClosedGetsNoMarkerWhenTheRecoveryEnds(t *testing.T) {
	h := newDepartedHarness(t)
	if err := h.pm.SetProducerState(t.Context(), 1, false); err != nil {
		t.Fatal(err)
	}
	if err := h.mgr.OnRecoveryDiscarded(t.Context(), h.o[0].sessionID, 1, h.first); err != nil {
		t.Fatal(err)
	}
	if err := h.pm.SetProducerState(t.Context(), 1, true); err != nil {
		t.Fatal(err)
	}
	h.sub[0].messages <- types.SessionMessage{} // an admitted message nobody has read

	closeErr := make(chan error, 1)
	go func() { closeErr <- h.sub[0].Close(t.Context()) }()
	waitFor(t, func() bool { return h.sub[0].graceful.Load() }, "the graceful drain")
	close(h.o[0].msgCh)
	h.o[0].gone.consumerExited()
	h.o[0].gone.loopExited()
	select {
	case <-h.sub[0].pumpDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the pump of the closed session did not finish")
	}

	// the other session takes the snapshot_complete and settles: the recovery ends
	h.o[1].processFeedMessage(t.Context(), &types.FeedMessage{
		Message: &feedXML.SnapshotComplete{ProductID: 1, RequestID: h.first},
	}, types.AllMessageInterest, nil, false, nil, 0, 1)
	m := readMessage(t, h.sub[1])
	if m.RecoveryMarker == nil || m.RecoveryMarker.RequestID != h.first {
		t.Fatalf("session 2 got %+v, want the marker of request %d", m, h.first)
	}
	if h.sub[0].markersQueued() || h.sub[0].markersOutstanding.Load() != 0 {
		t.Fatalf("a marker was queued for the subscription whose pump is gone (queued=%v, outstanding=%d)", h.sub[0].markersQueued(), h.sub[0].markersOutstanding.Load())
	}
	<-h.sub[0].messages // the consumer reads what was buffered
	select {
	case err := <-closeErr:
		if err != nil {
			t.Fatalf("Close = %v, want a clean drain", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
}
