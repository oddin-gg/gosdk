package gosdk

import (
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

func statusEvent(prod int, down bool) RecoveryEvent {
	return RecoveryEvent{Kind: RecoveryEventKindProducerStatus, ProducerStatus: fakeStatus{down: down, prod: prod}, At: time.Now()}
}

func completionEvent(req int) RecoveryEvent {
	return RecoveryEvent{Kind: RecoveryEventKindEventRecovery, EventRecovery: fakeEventRecovery{requestID: req}, At: time.Now()}
}

func recv(t *testing.T, ch <-chan RecoveryEvent) RecoveryEvent {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no recovery event")
		return RecoveryEvent{}
	}
}

// With nobody reading, the statuses of one producer pile up: only the latest of each is
// delivered, in the order they were last published, and every completion stays.
func TestRecoveryQueue_CoalescesStatusPerProducerAndKeepsCompletions(t *testing.T) {
	var q recoveryQueue
	out := make(chan RecoveryEvent) // unbuffered: the queue holds everything until read
	t.Cleanup(q.close)

	q.push(completionEvent(1), out) // taken in hand by the goroutine, blocked on the send
	q.push(statusEvent(1, true), out)
	q.push(statusEvent(2, true), out)
	q.push(completionEvent(2), out)
	q.push(statusEvent(1, false), out) // replaces producer 1's down, goes behind completion 2
	q.push(statusEvent(2, false), out) // replaces producer 2's down

	type seen struct {
		kind RecoveryEventKind
		prod int
		down bool
		req  int
	}
	want := []seen{
		{kind: RecoveryEventKindEventRecovery, req: 1},
		{kind: RecoveryEventKindEventRecovery, req: 2},
		{kind: RecoveryEventKindProducerStatus, prod: 1, down: false},
		{kind: RecoveryEventKindProducerStatus, prod: 2, down: false},
	}
	for i, w := range want {
		ev := recv(t, out)
		got := seen{kind: ev.Kind}
		if ev.Kind == RecoveryEventKindEventRecovery {
			got.req = ev.EventRecovery.RequestID()
		} else {
			got.prod, got.down = ev.ProducerStatus.Producer().ID(), ev.ProducerStatus.IsDown()
		}
		if got != w {
			t.Fatalf("event %d = %+v, want %+v", i, got, w)
		}
		if ev.Seq != uint64(i+1) {
			t.Fatalf("event %d has Seq %d, want %d", i, ev.Seq, i+1)
		}
	}
	select {
	case ev := <-out:
		t.Fatalf("extra event %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
}

// Seq rises by one with every event across bursts, also when the queue went idle between.
func TestRecoveryQueue_SeqRisesByOneAcrossIdlePeriods(t *testing.T) {
	var q recoveryQueue
	out := make(chan RecoveryEvent, 4)
	t.Cleanup(q.close)
	var next uint64 = 1
	for round := range 3 {
		for i := range 3 {
			q.push(completionEvent(round*10+i), out)
		}
		for range 3 {
			if ev := recv(t, out); ev.Seq != next {
				t.Fatalf("Seq = %d, want %d", ev.Seq, next)
			}
			next++
		}
	}
}

// A consumer that never reads cannot hold the close: it returns, and a push after it is ignored.
func TestRecoveryQueue_CloseReturnsWithABlockedSend(t *testing.T) {
	var q recoveryQueue
	out := make(chan RecoveryEvent)
	q.push(completionEvent(1), out)
	q.push(completionEvent(2), out)
	waitFor(t, q.handedOne, "the goroutine to take the first event") // blocked sending it from here on
	done := make(chan struct{})
	go func() { q.close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("close did not return while the consumer was not reading")
	}
	q.mu.Lock()
	before := len(q.items)
	q.mu.Unlock()
	q.push(completionEvent(3), out) // no panic, no goroutine
	q.mu.Lock()
	after, running := len(q.items), q.running
	q.mu.Unlock()
	if running {
		t.Fatal("a push after close started the drain")
	}
	if after != before {
		t.Fatalf("%d events kept after close, had %d", after, before)
	}
	select {
	case ev := <-out:
		t.Fatalf("event %+v delivered after close", ev)
	case <-time.After(50 * time.Millisecond):
	}
}

// A status that carries no producer is queued as it is, never coalesced with another.
func TestRecoveryQueue_StatusWithoutProducerIsNotCoalesced(t *testing.T) {
	var q recoveryQueue
	out := make(chan RecoveryEvent)
	t.Cleanup(q.close)
	nameless := RecoveryEvent{Kind: RecoveryEventKindProducerStatus, ProducerStatus: namelessStatus{}}
	q.push(completionEvent(1), out)
	q.push(nameless, out)
	q.push(nameless, out)
	for range 3 {
		recv(t, out)
	}
}

type namelessStatus struct{ fakeStatus }

func (namelessStatus) Producer() types.Producer { return nil }

// Once close has returned the queue sends nothing: the caller may close the channel at once.
func TestRecoveryQueue_CloseJoinsTheGoroutineBeforeTheChannelIsClosed(t *testing.T) {
	for range 200 {
		var q recoveryQueue
		out := make(chan RecoveryEvent)
		q.push(completionEvent(1), out) // the goroutine blocks on the send
		q.push(completionEvent(2), out)
		waitFor(t, q.handedOne, "the goroutine to take the first event")
		q.close()
		close(out) // a send still in flight would panic
	}
}

// handedOne reports whether the goroutine has taken its first event.
func (q *recoveryQueue) handedOne() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.seq >= 1
}

// With nobody reading, completions past the cap drop the OLDEST one, never silently: Seq
// skips its number, and onDrop is told. Statuses are never dropped.
func TestRecoveryQueue_CompletionCapDropsTheOldestAndSeqShowsTheGap(t *testing.T) {
	var q recoveryQueue
	q.maxCompletions = 3
	drops := 0
	q.onDrop = func(n int) { drops += n }
	out := make(chan RecoveryEvent) // nobody reads: everything waits
	t.Cleanup(q.close)

	q.push(completionEvent(1), out) // in the goroutine's hand: no longer waiting
	waitFor(t, q.handedOne, "the goroutine to take the first completion")
	for i := 2; i <= 6; i++ { // 5 waiting completions against a cap of 3: 2 and 3 go
		q.push(completionEvent(i), out)
	}
	q.push(statusEvent(1, false), out)
	if drops != 2 {
		t.Fatalf("onDrop told of %d drops, want 2", drops)
	}
	wantReq := []int{1, 4, 5, 6}
	seqs := make([]uint64, 0, len(wantReq))
	for _, w := range wantReq {
		ev := recv(t, out)
		if ev.EventRecovery.RequestID() != w {
			t.Fatalf("completion %d, want %d", ev.EventRecovery.RequestID(), w)
		}
		seqs = append(seqs, ev.Seq)
	}
	// the drops bump the counter when they happen, so the first delivered after them
	// jumps over two numbers
	if seqs[0] != 1 || seqs[1] != 4 || seqs[2] != 5 || seqs[3] != 6 {
		t.Fatalf("Seq = %v, want a gap of 2 after the first", seqs)
	}
	if ev := recv(t, out); ev.Kind != RecoveryEventKindProducerStatus || ev.Seq != 7 {
		t.Fatalf("status %+v, want the status kept, Seq 7", ev)
	}
}

// The cap counts waiting completions only: statuses do not use it, and what was read frees
// room.
func TestRecoveryQueue_CompletionCapCountsOnlyWaitingCompletions(t *testing.T) {
	var q recoveryQueue
	q.maxCompletions = 2
	drops := 0
	q.onDrop = func(n int) { drops += n }
	out := make(chan RecoveryEvent)
	t.Cleanup(q.close)
	for i := range 50 {
		q.push(statusEvent(i, true), out)
	}
	q.push(completionEvent(1), out)
	q.push(completionEvent(2), out)
	if drops != 0 {
		t.Fatalf("%d drops with statuses and two completions against a cap of 2", drops)
	}
	for range 52 { // 50 statuses + 2 completions
		recv(t, out)
	}
	q.push(completionEvent(3), out)
	q.push(completionEvent(4), out)
	if drops != 0 {
		t.Fatalf("%d drops after the queue was read empty", drops)
	}
}

// Closing releases what waits, and a push after it is not kept.
func TestRecoveryQueue_CloseClearsWhatWaits(t *testing.T) {
	var q recoveryQueue
	out := make(chan RecoveryEvent)
	for i := range 10 {
		q.push(completionEvent(i), out)
	}
	q.close()
	q.mu.Lock()
	n, c := len(q.items), q.completions
	q.mu.Unlock()
	if n != 0 || c != 0 {
		t.Fatalf("%d items, %d completions kept after close", n, c)
	}
	q.push(completionEvent(99), out)
	q.mu.Lock()
	n = len(q.items)
	q.mu.Unlock()
	if n != 0 {
		t.Fatal("a push after close was kept")
	}
}
