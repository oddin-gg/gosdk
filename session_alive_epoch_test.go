package gosdk

import (
	"testing"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/api"
	"github.com/oddin-gg/gosdk/internal/feed"
	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// togglingCacheNotifier is the client disabling and enabling producer 1 again while the
// session handles a delivery, after its enabled check.
type togglingCacheNotifier struct {
	t  *testing.T
	pm *producer.Manager
}

func (c togglingCacheNotifier) OnFeedMessageReceived(*types.FeedMessage) {
	for _, enabled := range []bool{false, true} {
		if err := c.pm.SetProducerState(c.t.Context(), 1, enabled); err != nil {
			c.t.Fatal(err)
		}
	}
}

// aliveEpochLog records the enable epoch each alive of the alive channel carries.
type aliveEpochLog struct {
	noopRecoveryProcessor
	epochs []uint64
}

func (l *aliveEpochLog) OnAliveReceived(_ int, _ types.MessageTimestamp, _ recovery.Stamp, _ bool, epoch uint64) {
	l.epochs = append(l.epochs, epoch)
}

// An alive of the alive channel carries the enable epoch read with the enabled check that let
// it through: a disabling and enabling after the check, while the session handles it, is
// later than the alive, which must not count as one received since. The producer was
// disabled and enabled once before, so the epoch of the check is not the first, 0.
func TestSession_AliveCarriesTheEnableEpochOfTheCheckThatLetItThrough(t *testing.T) {
	cfg := &fakeOFC{}
	srv := catalogFixtureServer(t)
	t.Cleanup(srv.Close)
	apiClient := api.New(cfg)
	apiClient.SetHTTPClient(newTestHTTPClient(srv))
	pm := producer.NewManager(cfg, apiClient, log.New(nil))
	if err := pm.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		if err := pm.SetProducerState(t.Context(), 1, enabled); err != nil {
			t.Fatal(err)
		}
	}
	_, checked, err := pm.ProducerEnableEpoch(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("the enable epoch is still the first after a disabling and an enabling")
	}
	l := &aliveEpochLog{}
	o := &oddsFeedSessionImpl{
		producerManager:          pm,
		cacheManager:             togglingCacheNotifier{t: t, pm: pm},
		recoveryMessageProcessor: l,
		logger:                   discardLogger(),
		msgCh:                    make(chan sessionEnvelope, 4),
		sessionID:                uuid.New(),
	}
	one := 1
	mi := types.SystemAliveOnly
	o.processMessage(t.Context(), feed.QueueEnvelope{Msg: deliveryOf(&feedXML.Alive{ProductID: 1, Subscribed: &one}), Ack: func() {}}, &mi, false)
	if len(l.epochs) != 1 {
		t.Fatalf("alives reported = %d, want 1", len(l.epochs))
	}
	if l.epochs[0] != checked {
		t.Fatalf("the alive carries enable epoch %d, want %d, the one of the enabled check", l.epochs[0], checked)
	}
}
