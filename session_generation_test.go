package gosdk

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/api"
	"github.com/oddin-gg/gosdk/internal/feed"
	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/types"
)

// The generation of the queue a delivery was taken from reaches the recovery processor on
// every fact about the delivery: the message processed and the alive, whichever way the
// envelope came in.
func TestSession_GenerationOfTheEnvelopeReachesTheDeliveryFacts(t *testing.T) {
	cfg := &fakeOFC{}
	srv := catalogFixtureServer(t)
	defer srv.Close()
	apiClient := api.New(cfg)
	apiClient.SetHTTPClient(newTestHTTPClient(srv))
	pm := producer.NewManager(cfg, apiClient, log.New(nil))
	if err := pm.Open(t.Context()); err != nil {
		t.Fatalf("producer manager open: %v", err)
	}
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.producerManager = pm

	mi := types.AllMessageInterest
	subscribed := 1
	created := time.Unix(1_699_999_000, 0)
	basic := types.BasicFeedMessage{
		Timestamp:  types.MessageTimestamp{Created: created},
		RoutingKey: &types.RoutingKeyInfo{FullRoutingKey: "hi.pre.-.odds_change.1.123.-.-.-"},
	}
	bet := &feedXML.BetStop{MessageAttributes: feedXML.MessageAttributes{Product: 1}}
	alive := &feedXML.Alive{ProductID: 1, Subscribed: &subscribed}

	o.processMessage(t.Context(), feed.QueueEnvelope{Gen: 7, Msg: &types.QueueMessage{FeedMessage: &types.FeedMessage{BasicFeedMessage: basic, Message: bet}}}, &mi, false)
	(<-o.msgCh).settled()
	o.processMessage(t.Context(), feed.QueueEnvelope{Gen: 8, Msg: &types.QueueMessage{FeedMessage: &types.FeedMessage{BasicFeedMessage: basic, Message: alive}}}, &mi, false)

	if got := l.of("processed"); len(got) != 1 || got[0].gen != 7 {
		t.Fatalf("processed = %+v, want one of generation 7", got)
	}
	if got := l.of("session-alive"); len(got) != 1 || got[0].gen != 8 {
		t.Fatalf("session alive = %+v, want one of generation 8", got)
	}
}

// A snapshot_complete reaches the recovery processor with the stamp the session took it
// at, the one reading of its clock at the start of processing, not a later one.
func TestSession_SnapshotCompleteCarriesTheStampItWasTakenAt(t *testing.T) {
	l := &factLog{}
	clk := &stepClock{}
	o := factSession(l, clk)
	o.sessionID = uuid.New()
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: &feedXML.SnapshotComplete{ProductID: 3, RequestID: 5}}, types.AllMessageInterest, nil, false, nil, 0, 1)
	got := l.of("snapshot-complete")
	if len(got) != 1 {
		t.Fatalf("snapshot-complete facts = %d, want 1", len(got))
	}
	if got[0].taken.Mono() != time.Millisecond {
		t.Fatalf("taken = %v, want the first reading of the clock (1ms)", got[0].taken.Mono())
	}
	if clk.reads() != 1 {
		t.Fatalf("clock read %d times, want 1", clk.reads())
	}
}
