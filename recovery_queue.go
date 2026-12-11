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
//   - an event recovery completion always waits for its turn. The number of them
//     is bounded by the requests the recovery lets out.
//
// A goroutine runs only while something waits: it hands the events over in order,
// blocking on the channel when the consumer is behind, and stamps each with the
// next sequence number. The zero value is ready to use.
type recoveryQueue struct {
	mu      sync.Mutex
	items   []RecoveryEvent
	running bool
	stopped bool
	stop    chan struct{}
	seq     uint64
	wg      sync.WaitGroup
}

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
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stopped {
		return
	}
	if ev.Kind == RecoveryEventKindProducerStatus {
		if id, ok := statusProducerID(ev); ok {
			q.items = slices.DeleteFunc(q.items, func(w RecoveryEvent) bool {
				wid, wok := statusProducerID(w) // only a status has a producer
				return wok && wid == id
			})
		}
	}
	q.items = append(q.items, ev)
	if q.running {
		return
	}
	q.running = true
	q.wg.Add(1)
	stop := q.stopCh()
	go q.drain(out, stop)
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
