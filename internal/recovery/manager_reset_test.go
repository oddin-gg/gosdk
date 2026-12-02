package recovery

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// fakeResetter is a session's handle: it records the numbers it was asked to
// reset with, and can hold the reset the way a broker round trip does.
type fakeResetter struct {
	mu      sync.Mutex
	numbers []uint64
	hold    chan struct{}
	started chan struct{}
}

func (f *fakeResetter) Reset(number uint64) {
	f.mu.Lock()
	f.numbers = append(f.numbers, number)
	f.mu.Unlock()
	if f.started != nil {
		f.started <- struct{}{}
	}
	if f.hold != nil {
		<-f.hold
	}
}

func (f *fakeResetter) asked() []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uint64(nil), f.numbers...)
}

// The outbox's reset reaches the consumer of the session it names and no other,
// and it does not hold up the actor while the reset waits for the broker.
func TestManager_ResetRunsTheRightSessionsHandleOffTheActorsGoroutine(t *testing.T) {
	r := newRig(t)
	r.open()
	s1, s2 := uuid.New(), uuid.New()
	h1 := &fakeResetter{hold: make(chan struct{}), started: make(chan struct{}, 1)}
	h2 := &fakeResetter{}
	r.mgr.RegisterSessionResetter(s1, h1)
	r.mgr.RegisterSessionResetter(s2, h2)
	r.openSession(s1, types.AllMessageInterest)
	r.openSession(s2, types.AllMessageInterest)

	// the actor runs the outbox call: from a fact handled on its goroutine
	a := r.mgr.actor()
	called := make(chan struct{})
	a.setBeforeHandle(func(f fact) {
		if b, ok := f.(factBarrier); ok {
			a.reset(s1, 4)
			close(called)
			close(b.done)
		}
	})
	a.postEssential(factBarrier{make(chan struct{})})
	<-called
	select {
	case <-h1.started:
	case <-time.After(3 * time.Second):
		t.Fatal("the session's handle was not asked to reset")
	}
	// the held reset does not stop the actor taking facts
	a.setBeforeHandle(func(f fact) {
		if b, ok := f.(factBarrier); ok {
			close(b.done)
		}
	})
	r.sync()
	if got := h1.asked(); len(got) != 1 || got[0] != 4 {
		t.Fatalf("session 1 was asked %v, want [4]", got)
	}
	if got := h2.asked(); len(got) != 0 {
		t.Fatalf("session 2 was asked %v, want nothing", got)
	}
	close(h1.hold)
}

// A session with no handle cannot be reset: the reset ends at once, not replaced.
func TestManager_ResetOfASessionWithoutAHandleEndsNotReplaced(t *testing.T) {
	r := newRig(t)
	r.open()
	a := r.mgr.actor()
	got := make(chan factResetDone, 4)
	a.setBeforeHandle(func(f fact) {
		switch f := f.(type) {
		case factBarrier:
			close(f.done)
		case factResetDone:
			got <- f
		}
	})
	s := uuid.New()
	a.reset(s, 11)
	select {
	case f := <-got:
		if f.session != s || f.number != 11 || f.replaced {
			t.Fatalf("fact = %+v, want session %s number 11 not replaced", f, s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no reset-done fact")
	}
}

// The consumer's done-report is posted to the actor as an essential fact, and a
// session that is gone drops its handle.
func TestManager_ResetDoneReachesTheActorAsAFactAndAGoneSessionDropsItsHandle(t *testing.T) {
	r := newRig(t)
	r.open()
	a := r.mgr.actor()
	got := make(chan factResetDone, 4)
	a.setBeforeHandle(func(f fact) {
		switch f := f.(type) {
		case factBarrier:
			close(f.done)
		case factResetDone:
			got <- f
		}
	})
	s := uuid.New()
	r.mgr.OnFeedChannelResetDone(s, 8, true, 1, 2)
	select {
	case f := <-got:
		if f != (factResetDone{session: s, number: 8, replaced: true, ended: 1, gen: 2}) {
			t.Fatalf("fact = %+v", f)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the done-report did not reach the actor")
	}

	r.mgr.RegisterSessionResetter(s, &fakeResetter{})
	if r.mgr.resetterOf(s) == nil {
		t.Fatal("the handle was not kept")
	}
	r.mgr.OnFeedSessionGone(s)
	if r.mgr.resetterOf(s) != nil {
		t.Fatal("a gone session keeps its handle")
	}
}

// A reset the machine asks for once the close is signalled is not handed to the
// session's consumer. The actor's loop is not running, so its own closing flag is not
// set: only the signal is what stops the reset.
func TestActor_ResetAfterTheCloseIsSignalledIsNotHandedToTheConsumer(t *testing.T) {
	r := newActorRig(t)
	s1 := uuid.New()
	h := &fakeResetter{}
	r.ops.resetters = map[uuid.UUID]Resetter{s1: h}
	r.a.signalStop()
	expectNotClosed := r.a.isClosed()
	expect(t, expectNotClosed, false, "the actor's closing flag")
	r.a.reset(s1, 5)
	r.a.detached.Wait()
	if got := h.asked(); len(got) != 0 {
		t.Fatalf("the consumer was asked to reset %v after the close was signalled", got)
	}
}

// The close is signalled after the actor has looked up the session's handle and before
// its worker starts: the worker does not start the reset either.
func TestActor_CloseSignalledBetweenTheLookupAndTheWorkerStartsNoReset(t *testing.T) {
	r := newActorRig(t)
	s1 := uuid.New()
	h := &fakeResetter{}
	r.ops.resetters = map[uuid.UUID]Resetter{s1: h}
	r.ops.onResetterOf = r.a.signalStop
	r.a.reset(s1, 6)
	r.a.detached.Wait()
	if got := h.asked(); len(got) != 0 {
		t.Fatalf("the consumer was asked to reset %v after the close was signalled", got)
	}
}

// Every fact the transport reports reaches the actor with the generation it ends or begins,
// and every delivery fact with the generation of its queue.
func TestManager_GenerationsReachTheActorOnEveryFact(t *testing.T) {
	r := newRig(t)
	r.open()
	a := r.mgr.actor()
	var mu sync.Mutex
	var got []fact
	a.setBeforeHandle(func(f fact) {
		switch f := f.(type) {
		case factBarrier:
			close(f.done)
		case factChannelLost, factChannelReopened, factProcessed, factSessionAlive:
			mu.Lock()
			got = append(got, f)
			mu.Unlock()
		}
	})
	s := uuid.New()
	now := r.clock.Now()
	r.mgr.OnFeedChannelLost(s, 3)
	r.mgr.OnFeedChannelRestored(s, 4)
	r.mgr.OnMessageProcessed(s, liveID, now.Wall(), now, 4, 0)
	r.mgr.OnSessionAlive(s, liveID, now.Wall(), now, 5, true, false)
	eventually(t, "the four facts", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 4
	})
	mu.Lock()
	defer mu.Unlock()
	want := []fact{
		factChannelLost{session: s, gen: 3},
		factChannelReopened{session: s, gen: 4},
		factProcessed{session: s, producer: liveID, generatedAt: now.Wall(), taken: now, gen: 4},
		factSessionAlive{session: s, producer: liveID, generatedAt: now.Wall(), taken: now, gen: 5, subscribed: true},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("fact %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// The actor gives the machine the generations of the facts it handles: the queue lost, the
// queue bound, the reset's two, and each delivery's own.
func TestActor_GenerationsOfTheFactsReachTheMachine(t *testing.T) {
	r := newActorRig(t)
	r.startWith(types.AllMessageInterest, 1)
	m := r.a.machine
	s := m.session(sid(1))
	l := s.lane(liveID)
	now := r.stamp()
	r.a.handle(factChannelLost{session: sid(1), gen: 4})
	expect(t, s.deadGen, uint64(4), "the queue lost")
	r.a.handle(factChannelReopened{session: sid(1), gen: 5})
	expect(t, s.gen, uint64(5), "the queue bound")
	s.underway = 3
	r.a.handle(factResetDone{session: sid(1), number: 3, replaced: true, ended: 5, gen: 6})
	expect(t, s.deadGen, uint64(5), "the queue the reset closed")
	expect(t, s.gen, uint64(6), "the queue the reset bound")
	r.a.handle(factProcessed{session: sid(1), producer: liveID, generatedAt: now.Wall(), taken: now, gen: 5})
	expect(t, l.evGen, uint64(0), "a message of a queue that is gone is no evidence")
	r.a.handle(factProcessed{session: sid(1), producer: liveID, generatedAt: now.Wall(), taken: now, gen: 6})
	expect(t, l.evGen, uint64(6), "a message of the current queue is")
	r.a.handle(factSessionAlive{session: sid(1), producer: liveID, generatedAt: now.Wall(), taken: now, gen: 5, subscribed: true})
	expect(t, l.evGen, uint64(6), "an alive of a queue that is gone is none")
	r.a.handle(factSessionAlive{session: sid(1), producer: liveID, generatedAt: now.Wall(), taken: now, gen: 7, subscribed: true})
	expect(t, l.evGen, uint64(7), "an alive of the current queue is")
}
