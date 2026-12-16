package gosdk

import (
	"context"
	"maps"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/oddin-gg/gosdk/internal/factory"
	"github.com/oddin-gg/gosdk/internal/feed"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// What an event recovery waits for is told by the subscription's events, which must agree with
// the routing keys it is bound to: the specified-events interest binds the keys of its events
// alone; any other interest receives its producers whole, whatever events it carries.

// eventKeys are the events the keys bind to, by prefix, type and id: "#.od:match.42".
func eventKeys(keys []string) map[types.URN]struct{} {
	re := regexp.MustCompile(`^#\.([^:.]+):([^:.]+)\.(\d+)(\.|$)`)
	out := make(map[types.URN]struct{})
	for _, k := range keys {
		if m := re.FindStringSubmatch(k); m != nil {
			var id int
			for _, c := range m[3] {
				id = id*10 + int(c-'0')
			}
			out[types.URN{Prefix: m[1], Type: m[2], ID: id}] = struct{}{}
		}
	}
	return out
}

type eventBindingSession struct {
	sdkOddsFeedSession
	bound map[types.URN]struct{}
	calls int
}

func (s *eventBindingSession) bindToEvents(events map[types.URN]struct{}) {
	s.calls++
	s.bound = maps.Clone(events)
}

func TestSubscribe_SpecifiedEventsSessionIsBoundToExactlyTheEventsOfItsRoutingKeys(t *testing.T) {
	c := newTestClient(t)
	events := []types.URN{{Prefix: "od", Type: "match", ID: 42}, {Prefix: "od", Type: "stage", ID: 7}}
	cfg := resolveSubscribeConfig(WithSpecificEvents(events...))
	keys, err := c.routingKeys(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := &eventBindingSession{}
	bindSessionToEvents(s, cfg)
	if s.calls != 1 {
		t.Fatalf("bound %d times, want once", s.calls)
	}
	want := eventKeys(keys)
	if len(want) != 2 || !maps.Equal(s.bound, want) {
		t.Fatalf("session bound to %v, routing keys bind %v", s.bound, want)
	}
}

func TestSubscribe_SessionOfAnotherInterestIsNotBoundToEventsItCarries(t *testing.T) {
	c := newTestClient(t)
	event := types.URN{Prefix: "od", Type: "match", ID: 42}
	for _, mi := range []types.MessageInterest{types.AllMessageInterest, types.LiveOnlyMessageInterest, types.PrematchOnlyMessageInterest} {
		cfg := resolveSubscribeConfig(WithMessageInterest(mi), WithSpecificEvents(event))
		keys, err := c.routingKeys(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := eventKeys(keys); len(got) != 0 {
			t.Fatalf("%q: routing keys bind events %v, want the producers whole", mi, got)
		}
		s := &eventBindingSession{}
		bindSessionToEvents(s, cfg)
		if s.calls != 0 {
			t.Fatalf("%q: session bound to the events it carries", mi)
		}
	}
}

// openRecorder records which of the two ways a session tells the recovery it opened.
type openRecorder struct {
	fakeSnapshotProcessor
	mu       sync.Mutex
	plain    int
	forEvent []map[types.URN]struct{}
}

func (p *openRecorder) OnClientSessionOpened(uuid.UUID, types.MessageInterest, recovery.Stamp) {
	p.mu.Lock()
	p.plain++
	p.mu.Unlock()
}

func (p *openRecorder) OnClientSessionOpenedFor(_ uuid.UUID, _ types.MessageInterest, events map[types.URN]struct{}, _ recovery.Stamp) {
	p.mu.Lock()
	p.forEvent = append(p.forEvent, events)
	p.mu.Unlock()
}

func openedWith(t *testing.T, interest types.MessageInterest, events map[types.URN]struct{}) *openRecorder {
	t.Helper()
	proc := &openRecorder{}
	logger := discardLogger()
	consumer := feed.NewChannelConsumer(feed.DeliveriesOpener{Deliveries: make(chan amqp.Delivery)}, &factory.FeedMessageFactory{}, logger, "ex", "od:sport:", 0)
	s := newSessionOver(consumer, nil, &spyCacheNotifier{}, nil, proc, "ex", "od:sport:", false, logger, StrategyCatch)
	if events != nil {
		s.(*oddsFeedSessionImpl).bindToEvents(events)
	}
	if err := s.Open(t.Context(), []string{"#"}, &interest, false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.Close(ctx)
	return proc
}

func TestSession_SpecifiedEventsSessionTellsTheRecoveryItsEvents(t *testing.T) {
	events := map[types.URN]struct{}{{Prefix: "od", Type: "match", ID: 1}: {}}
	p := openedWith(t, types.SpecifiedMatchesOnlyMessageInterest, events)
	if p.plain != 0 || len(p.forEvent) != 1 || !maps.Equal(p.forEvent[0], events) {
		t.Fatalf("plain = %d, with events = %v, want its events once", p.plain, p.forEvent)
	}
}

func TestSession_SessionOfAnotherInterestTellsTheRecoveryNoEvents(t *testing.T) {
	p := openedWith(t, types.AllMessageInterest, nil)
	if p.plain != 1 || len(p.forEvent) != 0 {
		t.Fatalf("plain = %d, with events = %v, want the plain report", p.plain, p.forEvent)
	}
}
