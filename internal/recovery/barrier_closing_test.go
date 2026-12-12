package recovery

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A manager that has started to close is not one that has finished handing the ends of
// recoveries over: a barrier must not say "closed" while a handler call that began before
// the close is still running, or the caller flushes before the marker it queues.
func TestManager_BarrierOfAClosingManagerWaitsForTheEndHandlerInFlight(t *testing.T) {
	m := &Manager{logger: newDiscardLogger()}
	m.state.Store(mgrStateOpen)
	entered := make(chan struct{})
	release := make(chan struct{})
	m.SetRequestEndHandler(func(RequestEnd) {
		close(entered)
		<-release
	})
	emitted := make(chan struct{})
	go func() {
		defer close(emitted)
		m.emitRequestEnd(RequestEnd{ProducerID: 1, RequestID: 1})
	}()
	<-entered
	m.CloseCtx(t.Context())

	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := m.Barrier(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("barrier while the handler is in flight = %v, want the context's deadline", err)
	}

	got := make(chan error, 1)
	go func() { got <- m.Barrier(t.Context()) }()
	select {
	case err := <-got:
		t.Fatalf("barrier returned %v before the handler did", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	<-emitted
	select {
	case err := <-got:
		if !errors.Is(err, ErrManagerClosed) {
			t.Fatalf("barrier after the handler returned = %v, want ErrManagerClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("barrier did not return after the handler did")
	}
}

// With nothing in flight a closed manager answers at once, and an end told after the close
// is not handed over.
func TestManager_BarrierOfAClosedManagerWithNothingInFlightReturnsAtOnce(t *testing.T) {
	m := &Manager{logger: newDiscardLogger()}
	m.state.Store(mgrStateOpen)
	called := false
	m.SetRequestEndHandler(func(RequestEnd) { called = true })
	m.CloseCtx(t.Context())
	m.emitRequestEnd(RequestEnd{ProducerID: 1, RequestID: 1})
	if called {
		t.Fatal("an end told after the close was handed over")
	}
	if err := m.Barrier(t.Context()); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("barrier = %v, want ErrManagerClosed", err)
	}
}
