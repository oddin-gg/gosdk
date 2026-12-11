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
// What waits includes the event the goroutine is trying to hand over: it stays in the
// queue, replaceable and evictable like any other, until the channel accepts it, and it
// counts toward the completion cap. Only what the public channel has already accepted
// (its buffer) is out of the queue's reach: that is delivered, in Seq order, and a newer
// status of the same producer follows it.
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
	// wake tells the goroutine, blocked on the channel, that the head it holds was
	// replaced or dropped and it must pick the head again.
	wake chan struct{}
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

// wakeCh returns the wake channel, created on first use. Called with mu held.
func (q *recoveryQueue) wakeCh() chan struct{} {
	if q.wake == nil {
		q.wake = make(chan struct{}, 1)
	}
	return q.wake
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
	var headID uint64 // the head the goroutine may hold in its hand
	if len(q.items) > 0 {
		headID = q.items[0].id
	}
	if ev.Kind == RecoveryEventKindProducerStatus {
		if id, ok := statusProducerID(ev); ok {
			q.items = slices.DeleteFunc(q.items, func(w queuedEvent) bool {
				wid, wok := statusProducerID(w.ev) // only a status has a producer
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
			if i := slices.IndexFunc(q.items, func(w queuedEvent) bool { return w.ev.Kind == RecoveryEventKindEventRecovery }); i >= 0 {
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
	if q.running {
		if headID != 0 && q.items[0].id != headID {
			select { // the goroutine holds a head that is gone: it picks again
			case q.wakeCh() <- struct{}{}:
			default:
			}
		}
		return dropped
	}
	q.running = true
	q.wg.Add(1)
	go q.drain(out, q.stopCh(), q.wakeCh())
	return dropped
}

// drain hands the queued events to out, in order, until the queue is empty or the
// queue is closed. The head stays in the queue while the send blocks: a newer status
// of its producer, or the eviction of the oldest completion, replaces it, and the
// goroutine then picks the new head.
func (q *recoveryQueue) drain(out chan<- RecoveryEvent, stop <-chan struct{}, wake <-chan struct{}) {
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
		ev := head.ev
		ev.Seq = q.seq + owed + 1
		q.mu.Unlock()
		select {
		case out <- ev:
			q.mu.Lock()
			if !q.stopped {
				if len(q.items) > 0 && q.items[0].id == head.id {
					if head.ev.Kind == RecoveryEventKindEventRecovery {
						q.completions--
					}
					q.items[0] = queuedEvent{}
					q.items = q.items[1:]
				}
				q.seq = ev.Seq
				q.gaps -= owed // the gaps owed before the send are in ev.Seq; later ones stay
			}
			q.mu.Unlock()
		case <-wake:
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
