package gosdk

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/api"
	"github.com/oddin-gg/gosdk/internal/config"
	"github.com/oddin-gg/gosdk/internal/feed"
	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// recoveryAPI is the catalog fixture, which also takes the recovery requests and remembers
// their request ids.
type recoveryAPI struct {
	srv *httptest.Server
	mu  sync.Mutex
	ids []int
}

func newRecoveryAPI(t *testing.T) *recoveryAPI {
	t.Helper()
	catalog := catalogFixtureServer(t)
	t.Cleanup(catalog.Close)
	r := &recoveryAPI{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.Contains(req.URL.Path, "/recovery/initiate_request") {
			id, _ := strconv.Atoi(req.URL.Query().Get("request_id"))
			r.mu.Lock()
			r.ids = append(r.ids, id)
			r.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<?xml version="1.0"?><response response_code="ACCEPTED" message="ok"/>`)
			return
		}
		catalog.Config.Handler.ServeHTTP(w, req)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *recoveryAPI) requests() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.ids...)
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// disabledProducerFixture is a session on a real recovery manager, its first recovery of
// producer 1 asked for; alive tells the manager the producer sent an alive.
type disabledProducerFixture struct {
	api   *recoveryAPI
	pm    *producer.Manager
	mgr   *recovery.Manager
	o     *oddsFeedSessionImpl
	alive func()
	first int
}

func newDisabledProducerFixture(t *testing.T) *disabledProducerFixture {
	t.Helper()
	return newProducerFixtureCfg(t, &fakeOFC{})
}

// shortDeadlineOFC is fakeOFC with a snapshot-complete deadline of its own.
type shortDeadlineOFC struct {
	fakeOFC
	deadline time.Duration
}

func (c *shortDeadlineOFC) SnapshotCompleteDeadline() time.Duration { return c.deadline }

func newProducerFixtureCfg(t *testing.T, cfg config.Config) *disabledProducerFixture {
	t.Helper()
	api0 := newRecoveryAPI(t)
	apiClient := api.New(cfg)
	apiClient.SetHTTPClient(newTestHTTPClient(api0.srv))
	pm := producer.NewManager(cfg, apiClient, log.New(nil))
	mgr := recovery.NewManager(cfg, pm, apiClient, log.New(nil), 0)
	if _, err := mgr.Open(t.Context()); err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(mgr.Close)

	o := &oddsFeedSessionImpl{
		producerManager:          pm,
		cacheManager:             &spyCacheNotifier{},
		recoveryMessageProcessor: mgr,
		logger:                   discardLogger(),
		msgCh:                    make(chan sessionEnvelope, 4),
		sessionID:                uuid.New(),
	}
	mgr.OnClientSessionOpened(o.sessionID, types.AllMessageInterest, o.stamp())
	// the queue bound is of the generation the deliveries below carry, the zero one
	mgr.OnFeedChannelRestored(o.sessionID, 0)
	alive := func() {
		now := o.stamp()
		// as the session reads it with its enabled check
		_, epoch, _ := pm.ProducerEnableEpoch(t.Context(), 1)
		mgr.OnAliveReceived(1, types.MessageTimestamp{Created: now.Wall(), Received: now.Wall()}, now, true, epoch)
	}
	alive()
	waitUntil(t, "the first recovery", func() bool { return len(api0.requests()) == 1 })
	return &disabledProducerFixture{api: api0, pm: pm, mgr: mgr, o: o, alive: alive, first: api0.requests()[0]}
}

// sendMessage hands the session a message as the broker delivers it.
func (f *disabledProducerFixture) sendMessage(t *testing.T, wire types.BasicMessage) (acks int) {
	t.Helper()
	mi := types.AllMessageInterest
	f.o.processMessage(t.Context(), feed.QueueEnvelope{Msg: deliveryOf(wire), Ack: func() { acks++ }}, &mi, false)
	return acks
}

func (f *disabledProducerFixture) setEnabled(t *testing.T, enabled bool) {
	t.Helper()
	if err := f.pm.SetProducerState(t.Context(), 1, enabled); err != nil {
		t.Fatalf("set producer state: %v", err)
	}
}

func (f *disabledProducerFixture) isDown() bool {
	status, ok := f.mgr.ProducerStatus(1)
	return !ok || status.IsDown()
}

// secondRequest waits for the recovery asked for after the first one, an alive each second
// keeping the producer askable while the actor's own ticks run, and answers its request id.
func (f *disabledProducerFixture) secondRequest(t *testing.T) int {
	t.Helper()
	waitUntil(t, "the replacement recovery", func() bool {
		f.alive()
		return len(f.api.requests()) >= 2
	})
	second := f.api.requests()[1]
	if second == f.first {
		t.Fatal("the recovery was asked for again under the same request id")
	}
	return second
}

// A snapshot_complete that arrives for a disabled producer goes through the session to a
// real recovery manager: it is acknowledged, the session is taken out of the recovery, and
// once the producer is enabled a replacement recovery goes out and brings the producer up
// when it completes.
func TestSession_DisabledMarkerTakesTheSessionOutOfTheRecoveryAndAReplacementBringsTheProducerUp(t *testing.T) {
	f := newDisabledProducerFixture(t)
	f.setEnabled(t, false)
	if acks := discard(t, f.o, &feedXML.SnapshotComplete{ProductID: 1, RequestID: f.first}); acks != 1 {
		t.Fatalf("acks = %d, want the marker acknowledged", acks)
	}
	f.setEnabled(t, true)
	second := f.secondRequest(t)
	if !f.isDown() {
		t.Fatal("the producer is up before the replacement recovery completed")
	}
	// through the session: the receipt, then the settlement from its worker
	f.sendMessage(t, &feedXML.SnapshotComplete{ProductID: 1, RequestID: second})
	waitUntil(t, "the producer up", func() bool { return !f.isDown() })
}

// A message of the recovery dropped while the producer was disabled takes the session out of
// the recovery; the client enables the producer before the marker, which then arrives for an
// enabled producer and completes nothing for that session. The recovery's snapshot did not
// reach the client, so the producer stays down until a replacement recovery has.
func TestSession_RecoveryMessageDroppedWhileDisabledAndMarkerAfterEnablingDoesNotBringTheProducerUp(t *testing.T) {
	f := newDisabledProducerFixture(t)
	f.setEnabled(t, false)
	id := f.first
	if acks := discard(t, f.o, betStopOf(&id)); acks != 1 {
		t.Fatalf("acks = %d, want the dropped message acknowledged", acks)
	}
	f.setEnabled(t, true)
	f.sendMessage(t, &feedXML.SnapshotComplete{ProductID: 1, RequestID: f.first})
	second := f.secondRequest(t)
	if !f.isDown() {
		t.Fatal("the producer is up on a recovery whose messages were dropped")
	}
	// through the session: the receipt, then the settlement from its worker
	f.sendMessage(t, &feedXML.SnapshotComplete{ProductID: 1, RequestID: second})
	waitUntil(t, "the producer up", func() bool { return !f.isDown() })
}

// The marker dropped while disabled, and the producer never enabled again: no replacement is
// asked for and the producer is not up.
func TestSession_DisabledMarkerAndNoEnablingAsksForNothingAndLeavesTheProducerDown(t *testing.T) {
	f := newDisabledProducerFixture(t)
	f.setEnabled(t, false)
	if acks := discard(t, f.o, &feedXML.SnapshotComplete{ProductID: 1, RequestID: f.first}); acks != 1 {
		t.Fatalf("acks = %d, want the marker acknowledged", acks)
	}
	for range 3 {
		f.alive()
		time.Sleep(1100 * time.Millisecond)
	}
	if n := len(f.api.requests()); n != 1 {
		t.Fatalf("%d recoveries asked for while the producer is disabled, want only the first", n)
	}
	if !f.isDown() {
		t.Fatal("the producer is up though it was never recovered")
	}
}

// A consumer that is blocked (the subscription pump does not settle the replay message) for
// longer than the snapshot-complete deadline must not make the recovery look lost: the
// snapshot_complete was received in time, so the real recovery manager asks for nothing
// again and does not fail it, the producer stays down while the replay waits, and it comes up
// once the consumer drains.
func TestSession_ConsumerBlockedLongerThanTheSnapshotDeadlineTimesNothingOutAndTheProducerComesUpWhenItDrains(t *testing.T) {
	f := newProducerFixtureCfg(t, &shortDeadlineOFC{deadline: 2 * time.Second})
	f.o.feedMessageFactory = &fakeMessageBuilder{builtMessage: oddsChangeStub{}}
	req := f.first
	mi := types.AllMessageInterest
	replay := &feedXML.OddsChange{ProductID: 1, EventID: "od:match:1", RequestID: &req}
	f.o.processMessage(t.Context(), feed.QueueEnvelope{Msg: deliveryOf(replay), Ack: func() {}}, &mi, false)
	if len(f.o.msgCh) != 1 {
		t.Fatalf("%d envelopes handed to the pump, want the replay message", len(f.o.msgCh))
	}
	f.sendMessage(t, &feedXML.SnapshotComplete{ProductID: 1, RequestID: f.first}) // received; the consumer is blocked
	// more than the deadline, with the producer alive throughout
	for range 6 {
		f.alive()
		time.Sleep(time.Second)
	}
	if n := len(f.api.requests()); n != 1 {
		t.Fatalf("%d recoveries asked for while the consumer was only slow, want the first alone", n)
	}
	if !f.isDown() {
		t.Fatal("the producer is up while the replay is not admitted")
	}
	(<-f.o.msgCh).settled() // the consumer drains
	waitUntil(t, "the producer up after the consumer drained", func() bool { return !f.isDown() })
	if n := len(f.api.requests()); n != 1 {
		t.Fatalf("%d recoveries asked for in all, want 1", n)
	}
}
