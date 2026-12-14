package gosdk

import (
	"fmt"
	"slices"
	"sync/atomic"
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

// handedOne reports whether the goroutine has taken its first head in hand.
func (q *recoveryQueue) handedOne() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.picks >= 1
}

// With nobody reading, completions past the cap drop the OLDEST one waiting, never
// silently: Seq skips its number, and onDrop is told. Statuses are never dropped. The
// completion the goroutine holds blocked on the channel counts toward the cap, but it is
// committed: it is never the one dropped, so it is delivered with its own Seq.
func TestRecoveryQueue_CompletionCapDropsTheOldestWaitingAndSeqShowsTheGap(t *testing.T) {
	var q recoveryQueue
	q.maxCompletions = 3
	drops := 0
	q.onDrop = func(n int) { drops += n }
	out := make(chan RecoveryEvent) // nobody reads: everything waits
	t.Cleanup(q.close)

	q.push(completionEvent(1), out) // the goroutine's head, blocked on the send
	waitFor(t, q.handedOne, "the goroutine to take the first completion")
	for i := 2; i <= 6; i++ { // 6 completions against a cap of 3: 2, 3 and 4 go
		q.push(completionEvent(i), out)
		q.mu.Lock()
		head := q.items[0].ev.EventRecovery.RequestID()
		q.mu.Unlock()
		if head != 1 {
			t.Fatalf("after push %d the committed head is completion %d, want 1: it was evicted", i, head)
		}
	}
	q.push(statusEvent(1, false), out)
	if drops != 3 {
		t.Fatalf("onDrop told of %d drops, want 3", drops)
	}
	wantReq := []int{1, 5, 6}
	wantSeq := []uint64{1, 5, 6} // 2, 3 and 4 are the gap behind the head
	for i, w := range wantReq {
		ev := recv(t, out)
		if ev.EventRecovery.RequestID() != w || ev.Seq != wantSeq[i] {
			t.Fatalf("completion %d Seq %d, want completion %d Seq %d", ev.EventRecovery.RequestID(), ev.Seq, w, wantSeq[i])
		}
	}
	if ev := recv(t, out); ev.Kind != RecoveryEventKindProducerStatus || ev.Seq != 7 {
		t.Fatalf("status %+v, want the status kept, Seq 7", ev)
	}
}

// A completion that overflows the cap evicts the oldest completion, also when a producer
// status was queued after it: the status is never the one dropped, and Seq shows the gap.
func TestRecoveryQueue_CompletionOverflowEvictsPastAQueuedProducerStatus(t *testing.T) {
	var q recoveryQueue
	q.maxCompletions = 2
	drops := 0
	q.onDrop = func(n int) { drops += n }
	out := make(chan RecoveryEvent) // nobody reads: everything waits
	t.Cleanup(q.close)

	q.push(completionEvent(1), out) // the goroutine's head, blocked on the send
	waitFor(t, q.handedOne, "the goroutine to take the first completion")
	q.push(statusEvent(1, false), out) // queued ahead of the oldest waiting completion
	q.push(completionEvent(2), out)
	q.push(completionEvent(3), out) // over the cap: completion 2 goes, the status stays
	if drops != 1 {
		t.Fatalf("onDrop told of %d drops, want 1", drops)
	}
	first := recv(t, out)
	if first.Kind != RecoveryEventKindEventRecovery || first.EventRecovery.RequestID() != 1 || first.Seq != 1 {
		t.Fatalf("first %+v, want completion 1 with Seq 1", first)
	}
	st := recv(t, out)
	if st.Kind != RecoveryEventKindProducerStatus || st.Seq != 3 {
		t.Fatalf("second %+v, want the producer status (kept) with Seq 3 (2 is the gap)", st)
	}
	last := recv(t, out)
	if last.Kind != RecoveryEventKindEventRecovery || last.EventRecovery.RequestID() != 3 || last.Seq != 4 {
		t.Fatalf("third %+v, want completion 3 with Seq 4", last)
	}
}

// The completion the goroutine holds is never delivered after the queue dropped it, and
// every Seq is either delivered or reported to onDrop: a stale head cannot be sent while
// the consumer reads at random moments (run under -race).
func TestRecoveryQueue_DroppedCompletionIsNeverDeliveredAndSeqHasNoStrayGap(t *testing.T) {
	for range 100 {
		var q recoveryQueue
		q.maxCompletions = 2
		var drops atomic.Int64
		q.onDrop = func(n int) { drops.Add(int64(n)) }
		out := make(chan RecoveryEvent)
		const n = 40
		done := make(chan struct{})
		quit := make(chan struct{})
		var got []RecoveryEvent
		go func() {
			defer close(done)
			for {
				select {
				case ev := <-out:
					got = append(got, ev)
				case <-quit:
					return
				}
			}
		}()
		for i := range n {
			q.push(completionEvent(i), out)
			if i%7 == 0 {
				time.Sleep(time.Microsecond)
			}
		}
		// the barrier: the queue is empty once the channel has accepted every event it kept
		waitFor(t, func() bool {
			q.mu.Lock()
			defer q.mu.Unlock()
			return len(q.items) == 0
		}, "the queue to be drained")
		close(quit)
		<-done
		q.mu.Lock()
		waiting := len(q.items)
		q.mu.Unlock()
		q.close()
		seen := map[int]bool{}
		var prev uint64
		for _, ev := range got {
			id := ev.EventRecovery.RequestID()
			if seen[id] || ev.Seq <= prev {
				t.Fatalf("completion %d seen twice or Seq %d not above %d", id, ev.Seq, prev)
			}
			seen[id], prev = true, ev.Seq
		}
		// Everything pushed was delivered, reported dropped, or is still waiting: no
		// event is counted twice or lost without a report.
		if int64(len(got))+drops.Load()+int64(waiting) != n {
			t.Fatalf("delivered %d + dropped %d + waiting %d != %d pushed", len(got), drops.Load(), waiting, n)
		}
		if prev > uint64(len(got))+uint64(drops.Load()) {
			t.Fatalf("last Seq %d is above delivered %d + dropped %d: a number was skipped for a loss that did not happen", prev, len(got), drops.Load())
		}
	}
}

// A status the goroutine already holds, blocked on a full channel, is committed: a newer
// status of the same producer is queued behind it, never ahead.
func TestRecoveryQueue_BlockedStatusIsDeliveredBeforeTheNewerOne(t *testing.T) {
	var q recoveryQueue
	out := make(chan RecoveryEvent)
	t.Cleanup(q.close)
	q.push(statusEvent(1, true), out) // the head: down, blocked on the send
	waitFor(t, q.handedOne, "the goroutine to take the first status")
	q.push(statusEvent(1, false), out) // up waits behind it
	q.push(statusEvent(1, true), out)  // and replaces the up that waited
	a, b := recv(t, out), recv(t, out)
	if !a.ProducerStatus.IsDown() || a.Seq != 1 || !b.ProducerStatus.IsDown() || b.Seq != 2 {
		t.Fatalf("got down=%v Seq %d then down=%v Seq %d, want down 1 then the newest (down) 2", a.ProducerStatus.IsDown(), a.Seq, b.ProducerStatus.IsDown(), b.Seq)
	}
	select {
	case ev := <-out:
		t.Fatalf("a replaced status was delivered too: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

// What waits behind the committed head keeps its order; a newer status of the head's
// producer goes to the back.
func TestRecoveryQueue_StatusBehindTheCommittedHeadKeepsTheOrder(t *testing.T) {
	var q recoveryQueue
	out := make(chan RecoveryEvent)
	t.Cleanup(q.close)
	q.push(statusEvent(1, true), out)
	waitFor(t, q.handedOne, "the goroutine to take the first status")
	q.push(completionEvent(7), out)
	q.push(statusEvent(2, true), out)
	q.push(statusEvent(1, false), out)
	var got []string
	for range 4 {
		ev := recv(t, out)
		if ev.Kind == RecoveryEventKindEventRecovery {
			got = append(got, "c7")
		} else {
			got = append(got, fmt.Sprintf("s%d/%v", ev.ProducerStatus.Producer().ID(), ev.ProducerStatus.IsDown()))
		}
		if ev.Seq != uint64(len(got)) {
			t.Fatalf("Seq %d for event %d", ev.Seq, len(got))
		}
	}
	if want := []string{"s1/true", "c7", "s2/true", "s1/false"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// With the head blocked, the waiting completions (the head included) never exceed the cap.
func TestRecoveryQueue_BlockedHeadCountsTowardTheCompletionCap(t *testing.T) {
	var q recoveryQueue
	q.maxCompletions = 4
	out := make(chan RecoveryEvent)
	t.Cleanup(q.close)
	q.push(completionEvent(0), out)
	waitFor(t, q.handedOne, "the goroutine to take the first completion")
	for i := 1; i <= 20; i++ {
		q.push(completionEvent(i), out)
		q.mu.Lock()
		n := q.completions
		items := len(q.items)
		q.mu.Unlock()
		if n > 4 || items > 4 {
			t.Fatalf("after push %d: %d completions waiting, %d items, cap 4", i, n, items)
		}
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
	waitFor(t, func() bool { // the last one read leaves the queue a moment after the channel took it
		q.mu.Lock()
		defer q.mu.Unlock()
		return len(q.items) == 0
	}, "the queue to be empty")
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
