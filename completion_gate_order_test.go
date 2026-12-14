package gosdk

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// A waiter made ready by a settlement runs before a function the loop asks for afterwards:
// while the pump is running the ready batch, an after() that finds the gate settled does not
// overtake it, it goes behind.
func TestCompletionGate_AnImmediateAfterDoesNotOvertakeARunningReadyBatch(t *testing.T) {
	var g completionGate
	var mu sync.Mutex
	var order []string
	note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }

	g.handOver()
	started, release := make(chan struct{}), make(chan struct{})
	g.after(func() {
		close(started)
		<-release
		note("W1")
	}, func() {}, func() {})

	settled := make(chan struct{})
	go func() { g.settle(); close(settled) }()
	<-started // the pump is inside W1, which the settlement made ready

	g.after(func() { note("W2") }, func() {}, func() {})
	mu.Lock()
	early := slices.Clone(order)
	mu.Unlock()
	if len(early) != 0 {
		t.Fatalf("ran %v while the ready batch was still running: the later function overtook it", early)
	}
	close(release)
	select {
	case <-settled:
	case <-time.After(5 * time.Second):
		t.Fatal("settle did not return")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(order, []string{"W1", "W2"}) {
		t.Fatalf("order = %v, want [W1 W2]", order)
	}
}

// With nothing running, after() on a settled gate runs at once, on the caller.
func TestCompletionGate_AnIdleGateRunsAtOnce(t *testing.T) {
	var g completionGate
	ran := false
	g.after(func() { ran = true }, func() {}, func() {})
	if !ran {
		t.Fatal("not run at once on an idle gate")
	}
}

// A function queued behind the batch is run by the batch's runner, and the release of the
// waiters still follows each function.
func TestCompletionGate_ReleaseFollowsEachFunction(t *testing.T) {
	var g completionGate
	var order []string
	g.handOver()
	g.after(func() { order = append(order, "fn") }, func() { order = append(order, "hold") }, func() { order = append(order, "release") })
	g.settle()
	if !slices.Equal(order, []string{"hold", "fn", "release"}) {
		t.Fatalf("order = %v, want [hold fn release]", order)
	}
}
