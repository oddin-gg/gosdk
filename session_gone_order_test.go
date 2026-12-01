package gosdk

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/api"
	"github.com/oddin-gg/gosdk/internal/feed"
	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	"github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// goneOrderProcessor records the snapshot_completes and the session's end in the order
// they reach the recovery; a snapshot_complete waits for release before it is taken in.
type goneOrderProcessor struct {
	fakeSnapshotProcessor
	release chan struct{}
	mu      sync.Mutex
	order   []string
}

func (p *goneOrderProcessor) OnSnapshotCompleteReceived(context.Context, uuid.UUID, int, int, recovery.Stamp) error {
	<-p.release
	p.record("snapshot_complete")
	return nil
}

func (p *goneOrderProcessor) OnFeedSessionGone(uuid.UUID) { p.record("gone") }

func (p *goneOrderProcessor) record(what string) {
	p.mu.Lock()
	p.order = append(p.order, what)
	p.mu.Unlock()
}

func (p *goneOrderProcessor) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.order...)
}

// A graceful close stops the channel consumer first and the session's loop drains what
// it was handed after: a snapshot_complete the loop is still on when the consumer exits
// reaches the recovery before the session's end, so a recovery that waits only for this
// session is not ended without it.
func TestSession_EndIsToldAfterTheSnapshotCompleteTheLoopStillHolds(t *testing.T) {
	cfg := &fakeOFC{}
	srv := catalogFixtureServer(t)
	defer srv.Close()
	apiClient := api.New(cfg)
	apiClient.SetHTTPClient(newTestHTTPClient(srv))
	pm := producer.NewManager(cfg, apiClient, log.New(nil))
	if err := pm.Open(t.Context()); err != nil {
		t.Fatalf("producer manager open: %v", err)
	}
	proc := &goneOrderProcessor{release: make(chan struct{})}
	id := uuid.New()
	o := &oddsFeedSessionImpl{
		producerManager:          pm,
		cacheManager:             &spyCacheNotifier{},
		recoveryMessageProcessor: proc,
		logger:                   discardLogger(),
		msgCh:                    make(chan sessionEnvelope, 1),
		sessionID:                id,
		done:                     make(chan struct{}),
		gone:                     &sessionGone{post: func() { proc.OnFeedSessionGone(id) }},
	}
	ch := make(chan feed.QueueEnvelope, 1)
	ch <- feed.QueueEnvelope{Gen: 1, Msg: &types.QueueMessage{FeedMessage: &types.FeedMessage{
		BasicFeedMessage: types.BasicFeedMessage{Timestamp: types.MessageTimestamp{Created: time.Now()}},
		Message:          &feedXML.SnapshotComplete{ProductID: 1, RequestID: 42},
	}}}
	interest := types.AllMessageInterest
	go o.loop(t.Context(), ch, &interest, false)

	// the loop holds the marker; the consumer exits and closes what it hands over
	time.Sleep(20 * time.Millisecond)
	o.gone.consumerExited()
	close(ch)
	time.Sleep(20 * time.Millisecond)
	if got := proc.seen(); len(got) != 0 {
		t.Fatalf("told %v while the loop still holds the snapshot_complete", got)
	}
	close(proc.release)
	select {
	case <-o.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not exit")
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(proc.seen()) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := proc.seen(); len(got) != 2 || got[0] != "snapshot_complete" || got[1] != "gone" {
		t.Fatalf("told %v, want the snapshot_complete, then the session's end", got)
	}
}

// Either order of the two exits tells the end once, after both.
func TestSessionGone_TellsOnceAfterBothExits(t *testing.T) {
	for _, consumerFirst := range []bool{true, false} {
		n := 0
		g := &sessionGone{post: func() { n++ }}
		first, second := g.loopExited, g.consumerExited
		if consumerFirst {
			first, second = g.consumerExited, g.loopExited
		}
		first()
		if n != 0 {
			t.Fatalf("consumer first %v: told after one exit", consumerFirst)
		}
		second()
		if n != 1 {
			t.Fatalf("consumer first %v: told %d times after both, want once", consumerFirst, n)
		}
	}
	var none *sessionGone
	none.consumerExited()
	none.loopExited()
}
