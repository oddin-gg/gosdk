package gosdk

import (
	"slices"
	"sync"
)

// recoveryQueue sits between what the recovery publishes and the channel behind
// Client.RecoveryEvents(). It never drops what matters:
//
//   - a producer status replaces the status of the same producer that is still
//     waiting, so the latest status of a producer is always delivered, and an
//     outdated one never is;
//   - an event recovery completion waits for its turn. At most maxPendingCompletions
//     of them wait for the consumer: past that the OLDEST waiting completion is
//     dropped, never silently: Seq skips its number (a gap the consumer sees), and
//     onDrop is told. A consumer that never reads RecoveryEvents() cannot make the
//     client's memory grow without bound this way; the handle of an event recovery
//     still ends on its own, so the channel is not the only source of the outcome.
//
// A goroutine runs only while something waits: it hands the events over in order,
// blocking on the channel when the consumer is behind, and stamps each with the
// next sequence number. The zero value is ready to use.
type recoveryQueue struct {
	mu    sync.Mutex
	items []RecoveryEvent
	// completions is how many of items are completions.
	completions int
	// maxCompletions is the cap on waiting completions; zero means maxPendingCompletions.
	maxCompletions int
	// onDrop is told, outside the lock, how many completions a push dropped (always 1).
	onDrop  func(dropped int)
	running bool
	stopped bool
	stop    chan struct{}
	seq     uint64
	wg      sync.WaitGroup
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
	if ev.Kind == RecoveryEventKindProducerStatus {
		if id, ok := statusProducerID(ev); ok {
			q.items = slices.DeleteFunc(q.items, func(w RecoveryEvent) bool {
				wid, wok := statusProducerID(w) // only a status has a producer
				return wok && wid == id
			})
		}
	}
	if ev.Kind == RecoveryEventKindEventRecovery {
		limit := q.maxCompletions
		if limit <= 0 {
			limit = maxPendingCompletions
		}
		if q.completions >= limit {
			if i := slices.IndexFunc(q.items, func(w RecoveryEvent) bool { return w.Kind == RecoveryEventKindEventRecovery }); i >= 0 {
				q.items = slices.Delete(q.items, i, i+1)
				q.completions--
				q.seq++ // its number is never delivered: the consumer sees the gap
				dropped = true
			}
		}
		q.completions++
	}
	q.items = append(q.items, ev)
	if q.running {
		return dropped
	}
	q.running = true
	q.wg.Add(1)
	stop := q.stopCh()
	go q.drain(out, stop)
	return dropped
}

// drain hands the queued events to out, in order, until the queue is empty or the
// queue is closed.
func (q *recoveryQueue) drain(out chan<- RecoveryEvent, stop <-chan struct{}) {
	defer q.wg.Done()
	for {
		q.mu.Lock()
		if len(q.items) == 0 || q.stopped {
			q.running = false
			q.mu.Unlock()
			return
		}
		ev := q.items[0]
		if ev.Kind == RecoveryEventKindEventRecovery {
			q.completions--
		}
		q.items[0] = RecoveryEvent{}
		q.items = q.items[1:]
		q.seq++
		ev.Seq = q.seq
		q.mu.Unlock()
		select {
		case out <- ev:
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
