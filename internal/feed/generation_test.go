package feed

import (
	"sync"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/internal/factory"
	"github.com/oddin-gg/gosdk/types"
)

// genEvents records the generations the consumer's hooks report, in order.
type genEvents struct {
	mu     sync.Mutex
	events []string
	gens   []uint64
	ended  []uint64
	wake   chan struct{}
}

func newGenEvents() *genEvents { return &genEvents{wake: make(chan struct{}, 64)} }

func (g *genEvents) add(kind string, ended, gen uint64) {
	g.mu.Lock()
	g.events = append(g.events, kind)
	g.ended = append(g.ended, ended)
	g.gens = append(g.gens, gen)
	g.mu.Unlock()
	g.wake <- struct{}{}
}

// wait waits for n events in all.
func (g *genEvents) wait(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		g.mu.Lock()
		have := len(g.events)
		g.mu.Unlock()
		if have >= n {
			return
		}
		select {
		case <-g.wake:
		case <-deadline:
			t.Fatalf("%d hook calls, want %d: %v", have, n, g.events)
		}
	}
}

func (g *genEvents) at(i int) (kind string, ended, gen uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.events[i], g.ended[i], g.gens[i]
}

func (g *genEvents) install(c *ChannelConsumer) {
	c.SetChannelBoundHook(func(gen uint64) { g.add("bound", 0, gen) })
	c.SetChannelLostHook(func(_ types.MessageInterest, _ time.Time, gen uint64) { g.add("lost", gen, gen) })
	c.SetChannelRestoredHook(func(gen uint64) { g.add("restored", 0, gen) })
	c.SetChannelResetDoneHook(func(_ uint64, replaced bool, ended, gen uint64) {
		if replaced {
			g.add("reset", ended, gen)
		} else {
			g.add("reset-not-made", ended, gen)
		}
	})
}

func expectHook(t *testing.T, g *genEvents, i int, kind string, ended, gen uint64) {
	t.Helper()
	k, e, n := g.at(i)
	if k != kind || n != gen || (ended != 0 && e != ended) {
		t.Fatalf("hook call %d = %s ended %d gen %d, want %s ended %d gen %d", i, k, e, n, kind, ended, gen)
	}
}

func expectGen(t *testing.T, env QueueEnvelope, want uint64, what string) {
	t.Helper()
	if env.Gen != want {
		t.Fatalf("%s: generation %d, want %d", what, env.Gen, want)
	}
	env.Ack()
}

// A delivery carries the generation of the channel it was taken from: the first channel is
// 1, the channel that replaces a lost one 2, the one a reset installs the next. The hooks of
// the bound queue, of the loss, of the restored queue and of the reset report the
// generation they end or begin.
func TestGeneration_DeliveriesAndHooksCarryTheGenerationOfTheirChannel(t *testing.T) {
	o := newResetOpener()
	c, p := newResetConsumer(t, o, nil)
	_ = p
	minChannelDwell, channelReopenBackoff = time.Nanosecond, time.Nanosecond
	g := newGenEvents()
	g.install(c)
	out := openResetConsumer(t, c)
	g.wait(t, 1)
	expectHook(t, g, 0, "bound", 0, 1)

	expectGen(t, sendDelivery(t, o.channel(0), out, &countingAcknowledger{}), 1, "the first channel")

	// the broker takes the channel: the loss is of generation 1, the replacement is 2
	o.channel(0).fireBrokerClose()
	g.wait(t, 3)
	expectHook(t, g, 1, "lost", 1, 1)
	expectHook(t, g, 2, "restored", 0, 2)
	expectGen(t, sendDelivery(t, o.channel(1), out, &countingAcknowledger{}), 2, "the channel after a loss")

	// a reset closes generation 2 and binds 3, and tells no loss
	c.Reset(9)
	g.wait(t, 4)
	expectHook(t, g, 3, "reset", 2, 3)
	expectGen(t, sendDelivery(t, o.channel(2), out, &countingAcknowledger{}), 3, "the channel after a reset")

	closeNow(t, c)
}

// A reset of a consumer with no channel to close replaces nothing: it reports the
// generation current then as both the ended and the bound one, 0 for a consumer never opened.
func TestGeneration_ResetThatReplacedNothingReportsTheCurrentGeneration(t *testing.T) {
	o := newResetOpener()
	c := NewChannelConsumer(o, &factory.FeedMessageFactory{}, discardConsumerLogger(), "ex", "od:sport:", 0)
	g := newGenEvents()
	g.install(c)
	c.Reset(4)
	g.wait(t, 1)
	expectHook(t, g, 0, "reset-not-made", 0, 0)
	if _, e, n := g.at(0); e != 0 || n != 0 {
		t.Fatalf("a consumer never opened: ended %d gen %d, want 0 and 0", e, n)
	}
}
