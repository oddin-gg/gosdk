package gosdk

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/internal/feed"
	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	"github.com/oddin-gg/gosdk/types"
)

// blockingBuilder holds BuildMessage until released: the session is "building" a message.
type blockingBuilder struct {
	fakeMessageBuilder
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (b *blockingBuilder) BuildMessage(ctx context.Context, m *types.FeedMessage) (any, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return b.fakeMessageBuilder.BuildMessage(ctx, m)
}

// startLoop runs the session's real loop over a channel the test feeds.
func startLoop(t *testing.T, f *disabledProducerFixture) chan<- feed.QueueEnvelope {
	t.Helper()
	ch := make(chan feed.QueueEnvelope)
	ctx, cancel := context.WithCancel(t.Context())
	mi := types.AllMessageInterest
	f.o.done = make(chan struct{})
	go f.o.loop(ctx, ch, &mi, false)
	waitFor(t, func() bool { f.o.notices.mu.Lock(); defer f.o.notices.mu.Unlock(); return f.o.notices.running }, "the loop to begin")
	t.Cleanup(func() {
		cancel()
		<-f.o.done
	})
	return ch
}

// The end of a recovery arrives while the session is building a replay message of it, before
// the message was handed to the pump: what the end triggers (the marker) must come after that
// message, so the end is handled on the session's own goroutine between deliveries, and the
// message it had started is counted first.
func TestRecoveryNotice_EndArrivingWhileASessionBuildsAReplayMessageWaitsForIt(t *testing.T) {
	f := newDisabledProducerFixture(t)
	b := &blockingBuilder{entered: make(chan struct{}), release: make(chan struct{})}
	b.builtMessage = oddsChangeStub{}
	f.o.feedMessageFactory = b
	ch := startLoop(t, f)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(b.release) }) }
	t.Cleanup(release) // runs before the loop is joined

	req := f.first
	ch <- feed.QueueEnvelope{Msg: deliveryOf(&feedXML.OddsChange{ProductID: 1, EventID: "od:match:1", RequestID: &req}), Ack: func() {}}
	<-b.entered // the session is building the replay message

	var mu sync.Mutex
	var order []string
	note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
	got := func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), order...) }

	f.o.afterHandedSettled(func() { note("end") })
	if g := got(); len(g) != 0 {
		t.Fatalf("the end was handled (%v) while the session was still building a replay message", g)
	}
	release()
	env := <-f.o.msgCh // handed over
	time.Sleep(30 * time.Millisecond)
	if g := got(); len(g) != 0 {
		t.Fatalf("the end was handled (%v) before the replay message was admitted", g)
	}
	env.settled() // the pump admitted it
	waitFor(t, func() bool { return len(got()) == 1 }, "the end after the message settled")
}

// With the loop idle the end is handled at once (nothing is being built), and after the loop
// exited it is handled directly, so nothing is stranded.
func TestRecoveryNotice_EndIsHandledWhenTheLoopIsIdleAndAfterItExited(t *testing.T) {
	f := newDisabledProducerFixture(t)
	startLoop(t, f)
	done := make(chan struct{})
	f.o.afterHandedSettled(func() { close(done) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the end of an idle session was not handled")
	}

	g := newDisabledProducerFixture(t)
	ch := startLoop(t, g)
	close(ch) // the consumer closed: the loop exits
	<-g.o.done
	ran := false
	g.o.afterHandedSettled(func() { ran = true })
	if !ran {
		t.Fatal("the end after the loop exited was not handled at once")
	}
}

// What is queued when the loop stops is handled by the loop's exit, in order, and an end told
// after it is refused (its caller handles it).
func TestRecoveryNotice_FinishHandlesWhatIsQueuedAndRefusesLaterEnds(t *testing.T) {
	var q endNotices
	if q.add(func() {}) {
		t.Fatal("an end was accepted before the loop began")
	}
	q.begin()
	var got []int
	for i := range 3 {
		if !q.add(func() { got = append(got, i) }) {
			t.Fatal("an end was refused while the loop runs")
		}
	}
	q.finish(func(fn func()) { fn() })
	if len(got) != 3 || got[0] != 0 || got[1] != 1 || got[2] != 2 {
		t.Fatalf("handled %v, want 0 1 2 in order", got)
	}
	if q.add(func() {}) {
		t.Fatal("an end was accepted after the loop finished")
	}
}

// An end told while the loop's exit is still handing over the ends queued before it goes
// behind them: it is not handled directly ahead of the rest of the batch.
func TestRecoveryNotice_AnEndToldWhileTheLoopExitsStaysBehindTheQueuedOnes(t *testing.T) {
	var q endNotices
	q.begin()
	var got []string
	var handle func(fn func())
	late := false
	handle = func(fn func()) {
		fn()
		if !late {
			late = true
			// told by another goroutine's recovery, in the middle of the exit's hand-over
			if !q.add(func() { got = append(got, "late") }) {
				got = append(got, "late") // refused: its caller handles it directly, now
			}
		}
	}
	q.add(func() { got = append(got, "a") })
	q.add(func() { got = append(got, "b") })
	q.finish(handle)
	want := []string{"a", "late", "b"}
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "late" {
		t.Fatalf("handled %v, want a b late (not %v)", got, want)
	}
	if q.add(func() {}) {
		t.Fatal("an end was accepted after the loop finished")
	}
}
