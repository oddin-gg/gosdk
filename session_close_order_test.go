package gosdk

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/oddin-gg/gosdk/internal/api"
	"github.com/oddin-gg/gosdk/internal/factory"
	"github.com/oddin-gg/gosdk/internal/feed"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// closeOrderProcessor tells the test when the session hands it a snapshot_complete, and
// holds it until released; and the session's end, held the same way. It records what
// reached it, in order.
type closeOrderProcessor struct {
	fakeSnapshotProcessor
	markerTaken, markerRelease chan struct{}
	goneTaken, goneRelease     chan struct{}
	mu                         sync.Mutex
	order                      []string
}

func (p *closeOrderProcessor) OnSnapshotCompleteReceived(context.Context, uuid.UUID, int, int, recovery.Stamp) (bool, error) {
	close(p.markerTaken)
	<-p.markerRelease
	p.record("snapshot_complete")
	return true, nil
}

func (p *closeOrderProcessor) OnSnapshotCompleteSettled(context.Context, uuid.UUID, int, int) error {
	return nil
}

func (p *closeOrderProcessor) OnFeedSessionGone(uuid.UUID) {
	p.record("gone")
	close(p.goneTaken)
	<-p.goneRelease
}

func (p *closeOrderProcessor) record(what string) {
	p.mu.Lock()
	p.order = append(p.order, what)
	p.mu.Unlock()
}

func (p *closeOrderProcessor) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.order...)
}

// ackCounter acknowledges a delivery without a broker.
type ackCounter struct{}

func (ackCounter) Ack(uint64, bool) error        { return nil }
func (ackCounter) Nack(uint64, bool, bool) error { return nil }
func (ackCounter) Reject(uint64, bool) error     { return nil }

// A subscription closed gracefully while its session's loop holds a snapshot_complete: the
// channel consumer, wired as a session wires it, exits first, and the session's end
// reaches the recovery after the snapshot_complete; the close returns only once that end
// has been told, so a client that opens another subscription and asks again finds the
// first one gone.
func TestSession_GracefulCloseTellsTheEndAfterTheSnapshotCompleteItDrainsAndBeforeItReturns(t *testing.T) {
	cfg := &fakeOFC{}
	srv := catalogFixtureServer(t)
	defer srv.Close()
	apiClient := api.New(cfg)
	apiClient.SetHTTPClient(newTestHTTPClient(srv))
	pm := producer.NewManager(cfg, apiClient, log.New(nil))
	if err := pm.Open(t.Context()); err != nil {
		t.Fatalf("producer manager open: %v", err)
	}
	proc := &closeOrderProcessor{
		markerTaken: make(chan struct{}), markerRelease: make(chan struct{}),
		goneTaken: make(chan struct{}), goneRelease: make(chan struct{}),
	}
	deliveries := make(chan amqp.Delivery, 1)
	deliveries <- amqp.Delivery{
		Acknowledger: ackCounter{},
		RoutingKey:   "-.-.-.snapshot_complete.-.-.-.1",
		Body:         []byte(`<snapshot_complete product="1" request_id="42" timestamp="1700000000000"/>`),
	}
	logger := discardLogger()
	consumer := feed.NewChannelConsumer(feed.DeliveriesOpener{Deliveries: deliveries}, &factory.FeedMessageFactory{}, logger, "ex", "od:sport:", 0)
	s := newSessionOver(consumer, pm, &spyCacheNotifier{}, nil, proc, "ex", "od:sport:", false, logger, StrategyCatch)
	impl := s.(*oddsFeedSessionImpl)
	interest := types.AllMessageInterest
	if err := s.Open(t.Context(), []string{"-.-.-.snapshot_complete.-.-.-.1"}, &interest, false); err != nil {
		t.Fatalf("open: %v", err)
	}
	pumpReturned := make(chan struct{})
	impl.pumpAttach() // as the subscription pump does, before the close can look for it
	go func() {
		for range impl.RespCh() {
		}
		impl.pumpFinished()
		close(pumpReturned)
	}()
	select {
	case <-proc.markerTaken:
	case <-time.After(5 * time.Second):
		t.Fatal("the session took no snapshot_complete")
	}

	closed := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.CloseGraceful(ctx)
		close(closed)
	}()
	// the consumer exits while the loop holds the marker
	for deadline := time.Now().Add(5 * time.Second); ; {
		impl.gone.mu.Lock()
		exited := impl.gone.consumer
		impl.gone.mu.Unlock()
		if exited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the consumer did not exit")
		}
		time.Sleep(time.Millisecond)
	}
	if got := proc.seen(); len(got) != 0 {
		t.Fatalf("told %v while the loop holds the snapshot_complete", got)
	}
	close(proc.markerRelease)
	select {
	case <-proc.goneTaken:
	case <-time.After(5 * time.Second):
		t.Fatal("the session's end was not told")
	}
	if got := proc.seen(); len(got) != 2 || got[0] != "snapshot_complete" || got[1] != "gone" {
		t.Fatalf("told %v, want the snapshot_complete, then the session's end", got)
	}
	// the end is told only once the consumer, the loop and the pump have all exited, whichever
	// of the last two arrived last (and so is the one blocked in telling it)
	impl.gone.mu.Lock()
	consumerDone, loopDone, pumpDone := impl.gone.consumer, impl.gone.loopDone, impl.gone.pumpDone
	impl.gone.mu.Unlock()
	if !consumerDone || !loopDone || !pumpDone {
		t.Fatalf("the end was told with consumer=%v loop=%v pump=%v exited, want all three", consumerDone, loopDone, pumpDone)
	}
	close(proc.goneRelease)
	select {
	case <-pumpReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("the pump did not return")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the close did not return")
	}
}
