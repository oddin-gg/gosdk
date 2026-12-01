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

// A snapshot_complete that arrives for a disabled producer goes through the session to a
// real recovery manager: it is acknowledged, the session is taken out of the recovery, and
// once the producer is enabled a replacement recovery goes out and brings the producer up
// when it completes.
func TestSession_DisabledMarkerTakesTheSessionOutOfTheRecoveryAndAReplacementBringsTheProducerUp(t *testing.T) {
	cfg := &fakeOFC{}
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
	mgr.OnFeedChannelRestored(o.sessionID)
	alive := func() {
		now := o.stamp()
		mgr.OnAliveReceived(1, types.MessageTimestamp{Created: now.Wall(), Received: now.Wall()}, now, true)
	}
	alive()
	waitUntil(t, "the first recovery", func() bool { return len(api0.requests()) == 1 })
	first := api0.requests()[0]

	if err := pm.SetProducerState(t.Context(), 1, false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if acks := discard(t, o, &feedXML.SnapshotComplete{ProductID: 1, RequestID: first}); acks != 1 {
		t.Fatalf("acks = %d, want the marker acknowledged", acks)
	}
	if err := pm.SetProducerState(t.Context(), 1, true); err != nil {
		t.Fatalf("enable: %v", err)
	}
	// an alive each second keeps the producer askable while the actor's own ticks run
	waitUntil(t, "the replacement recovery", func() bool {
		alive()
		return len(api0.requests()) >= 2
	})
	second := api0.requests()[1]
	if second == first {
		t.Fatal("the recovery was asked for again under the same request id")
	}
	if status, ok := mgr.ProducerStatus(1); ok && !status.IsDown() {
		t.Fatal("the producer is up before the replacement recovery completed")
	}
	if err := mgr.OnSnapshotCompleteReceived(t.Context(), o.sessionID, 1, second); err != nil {
		t.Fatalf("complete: %v", err)
	}
	waitUntil(t, "the producer up", func() bool {
		status, ok := mgr.ProducerStatus(1)
		return ok && !status.IsDown()
	})
}
