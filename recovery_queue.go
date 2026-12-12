package gosdk

import (
	"slices"
	"sync"
)

// recoveryQueue sits between what the recovery publishes and the channel behind
// Client.RecoveryEvents(). It never drops what matters:
//
//   - a producer status replaces the status of the same producer that is still
//     waiting, so the latest status of a producer is always delivered after any
//     older one of it, and an outdated one is never delivered after a newer one;
//   - an event recovery completion waits for its turn. At most maxPendingCompletions
//     of them wait for the consumer: past that the OLDEST waiting completion is
//     dropped, never silently: Seq skips its number (a gap the consumer sees), and
//     onDrop is told. A consumer that never reads RecoveryEvents() cannot make the
//     client's memory grow without bound this way; the handle of an event recovery
//     still ends on its own, so the channel is not the only source of the outcome.
//
// The event the goroutine is trying to hand over is committed: the moment it takes the
// head in hand it is out of reach of the replacement and of the eviction, because a send
// that blocks on the channel cannot be withdrawn atomically with a change of the queue. It
// still counts toward the completion cap, but an eviction takes the oldest completion
// behind it, and a newer status of its producer is queued behind it. So an event the queue
// reported dropped or replaced is never delivered, and Seq skips only numbers that were
// really lost. What the public channel has already accepted (its buffer) is delivered in
// Seq order the same way.
//
// A goroutine runs only while something waits: it hands the events over in order,
// blocking on the channel when the consumer is behind, and stamps each with the
// next sequence number. The zero value is ready to use.
type recoveryQueue struct {
	mu    sync.Mutex
	items []queuedEvent
	// completions is how many of items are completions.
	completions int
	// maxCompletions is the cap on waiting completions; zero means maxPendingCompletions.
	maxCompletions int
	// onDrop is told, outside the lock, how many completions a push dropped (always 1).
	onDrop  func(dropped int)
	running bool
	stopped bool
	stop    chan struct{}
	// pinned is true while the goroutine holds items[0] for a send: it is committed.
	pinned bool
	// seq is the Seq of the last event the channel accepted; gaps is how many numbers the
	// dropped completions still owe the stream: the next event skips them.
	seq    uint64
	gaps   uint64
	nextID uint64
	// picks counts the times the goroutine took a head in hand; tests wait on it.
	picks uint64
	wg    sync.WaitGroup
}

// queuedEvent is a waiting event with the identity the goroutine recognises it by.
type queuedEvent struct {
	ev RecoveryEvent
	id uint64
}

// maxPendingCompletions is the number of event-recovery completions that may wait
// for a consumer that does not read RecoveryEvents(). A completion is a few words, so
// the cap holds the memory of an unread channel to a fixed, small size, and it is far
// above what a consumer that reads, however slowly, ever leaves waiting.
const maxPendingCompletions = 4096

// stopCh is closed by close; created on first use so the zero value works.
// Called with mu held.
func (q *recoveryQueue) stopCh() chan struct{} {
	if q.stop == nil {
		q.stop = make(chan struct{})
	}
	return q.stop
}

// push queues ev for out. A producer status takes the place of the one of the same
// producer still waiting: it goes to the back of the queue, behind what happened
// before it.
func (q *recoveryQueue) push(ev RecoveryEvent, out chan<- RecoveryEvent) {
	dropped := q.add(ev, out)
	if dropped && q.onDrop != nil {
		q.onDrop(1)
	}
}

// add queues ev and starts the goroutine when it is not running; it reports whether the
// oldest waiting completion had to be dropped for it.
func (q *recoveryQueue) add(ev RecoveryEvent, out chan<- RecoveryEvent) (dropped bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stopped {
		return false
	}
	// The head the goroutine holds for a send is committed: only what is behind it can
	// be replaced or dropped.
	first := 0
	if q.pinned {
		first = 1
	}
	if ev.Kind == RecoveryEventKindProducerStatus {
		if id, ok := statusProducerID(ev); ok {
			pid := q.pinnedID()
			q.items = slices.DeleteFunc(q.items, func(w queuedEvent) bool {
				wid, wok := statusProducerID(w.ev) // only a status has a producer
				return wok && wid == id && w.id != pid
			})
		}
	}
	if ev.Kind == RecoveryEventKindEventRecovery {
		limit := q.maxCompletions
		if limit <= 0 {
			limit = maxPendingCompletions
		}
		if q.completions >= limit {
			i := slices.IndexFunc(q.items[first:], func(w queuedEvent) bool { return w.ev.Kind == RecoveryEventKindEventRecovery })
			if i >= 0 {
				i += first
				q.items = slices.Delete(q.items, i, i+1)
				q.completions--
				q.gaps++ // its number is never delivered: the consumer sees the gap
				dropped = true
			}
		}
		q.completions++
	}
	q.nextID++
	q.items = append(q.items, queuedEvent{ev: ev, id: q.nextID})
	if !q.running {
		q.running = true
		q.wg.Add(1)
		go q.drain(out, q.stopCh())
	}
	return dropped
}

// pinnedID is the id of the committed head, or 0 when there is none. Called with mu held.
func (q *recoveryQueue) pinnedID() uint64 {
	if q.pinned && len(q.items) > 0 {
		return q.items[0].id
	}
	return 0
}

// drain hands the queued events to out, in order, until the queue is empty or the
// queue is closed. The head is committed while the send blocks (see recoveryQueue): it
// leaves the queue when the channel accepts it.
func (q *recoveryQueue) drain(out chan<- RecoveryEvent, stop <-chan struct{}) {
	defer q.wg.Done()
	for {
		q.mu.Lock()
		if len(q.items) == 0 || q.stopped {
			q.running = false
			q.mu.Unlock()
			return
		}
		head := q.items[0]
		owed := q.gaps
		q.picks++
		q.pinned = true
		ev := head.ev
		ev.Seq = q.seq + owed + 1
		q.mu.Unlock()
		select {
		case out <- ev:
			q.mu.Lock()
			if !q.stopped {
				if head.ev.Kind == RecoveryEventKindEventRecovery {
					q.completions--
				}
				q.items[0] = queuedEvent{}
				q.items = q.items[1:]
				q.pinned = false
				q.seq = ev.Seq
				q.gaps -= owed // the gaps owed before the send are in ev.Seq; later ones stay
			}
			q.mu.Unlock()
		case <-stop:
			q.mu.Lock()
			q.running = false
			q.mu.Unlock()
			return
		}
	}
}

// close stops the queue and waits for its goroutine: nothing is sent to the
// channel afterwards, so the caller may close it.
func (q *recoveryQueue) close() {
	q.mu.Lock()
	if !q.stopped {
		q.stopped = true
		// nothing is delivered after the close: what waits is released, not kept alive
		q.items, q.completions = nil, 0
		close(q.stopCh())
	}
	q.mu.Unlock()
	q.wg.Wait()
}

// statusProducerID is the id of the producer a status event is about.
func statusProducerID(ev RecoveryEvent) (int, bool) {
	if ev.ProducerStatus == nil {
		return 0, false
	}
	p := ev.ProducerStatus.Producer()
	if p == nil {
		return 0, false
	}
	return p.ID(), true
}
