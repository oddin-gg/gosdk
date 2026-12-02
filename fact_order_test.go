package gosdk

import (
	"math/rand"
	"testing"
	"time"

	"github.com/google/uuid"

	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	"github.com/oddin-gg/gosdk/types"
)

// The order in which a session's facts reach the recovery: the recovery's rules about a
// session's queue read the facts of its messages in the order the session took them, and
// its alives as it takes them. A session takes its deliveries on one goroutine, hands its
// messages to the subscription's pump in that order through one channel, and the pump
// reports each once it is admitted and its ack has run, one at a time, whatever the ack
// costs and however slowly the client reads. An alive is reported by the session as it
// takes it: held when a message taken before it has not been reported yet, which can then
// be reported after the alive.
func TestFactOrder_MessagesAreReportedInTakeOrderAndAlivesWhenTaken(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.msgCh = make(chan sessionEnvelope)
	c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger()}
	sub := &Subscription{
		id:              uuid.New(),
		messages:        make(chan types.SessionMessage, 2),
		closed:          make(chan struct{}),
		underlying:      &pumpFakeSession{respCh: o.msgCh},
		client:          c,
		pumpDone:        make(chan struct{}),
		pumpStop:        make(chan struct{}),
		shutdownTimeout: time.Second,
	}
	c.subs[sub.id] = sub
	c.wg.Add(1)
	go c.pumpSubscription(sub)
	t.Cleanup(func() {
		close(sub.pumpStop)
		<-sub.pumpDone
	})
	// a client that reads slowly, at an uneven pace
	stopReading := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		rnd := rand.New(rand.NewSource(2))
		for {
			select {
			case <-sub.Messages():
				time.Sleep(time.Duration(rnd.Intn(300)) * time.Microsecond)
			case <-stopReading:
				return
			}
		}
	}()

	rnd := rand.New(rand.NewSource(1))
	at := func(n int) time.Time { return time.Unix(1_699_000_000+int64(n), 0) }
	subscribed := 1
	var takenMessages, takenAlives []time.Time
	for n := range 400 {
		if rnd.Intn(4) == 0 {
			o.processFeedMessage(t.Context(), &types.FeedMessage{
				BasicFeedMessage: types.BasicFeedMessage{Timestamp: types.MessageTimestamp{Created: at(n)}},
				Message:          &feedXML.Alive{ProductID: 3, Subscribed: &subscribed},
			}, types.AllMessageInterest, nil, false, nil, 0, 1)
			takenAlives = append(takenAlives, at(n))
			// reported as it was taken, before the session takes anything else
			if got := l.of("session-alive"); len(got) != len(takenAlives) || !got[len(got)-1].generatedAt.Equal(at(n)) {
				t.Fatalf("delivery %d: the alive was not reported when it was taken", n)
			}
			continue
		}
		var requestID *int
		if rnd.Intn(3) == 0 {
			id := 1 + rnd.Intn(5)
			requestID = &id
		}
		// an ack that runs on its own goroutine and takes its time
		cost := time.Duration(rnd.Intn(200)) * time.Microsecond
		o.processFeedMessage(t.Context(), oddsChangeFM(at(n), requestID), types.AllMessageInterest,
			func() { time.Sleep(cost) }, false, nil, 0, 1)
		takenMessages = append(takenMessages, at(n))
	}
	waitFor(t, func() bool { return len(l.of("processed")) == len(takenMessages) }, "every message reported")
	close(stopReading)
	<-readerDone

	processed := l.of("processed")
	for i, e := range processed {
		if !e.generatedAt.Equal(takenMessages[i]) {
			t.Fatalf("processed fact %d is of the message taken as %v, want %v: not in take order", i, e.generatedAt, takenMessages[i])
		}
		if i > 0 && e.taken.Mono() <= processed[i-1].taken.Mono() {
			t.Fatalf("processed fact %d carries a take stamp not after the one before it", i)
		}
	}
	alives := l.of("session-alive")
	for i, e := range alives {
		if !e.generatedAt.Equal(takenAlives[i]) {
			t.Fatalf("alive fact %d is not in take order", i)
		}
	}

	// an alive reported as not held follows the reports of every message taken before
	// it; a held one may come before some of them, and does here
	l.mu.Lock()
	events := append([]factEvent(nil), l.events...)
	l.mu.Unlock()
	reported := 0
	overtook := 0
	for _, e := range events {
		switch e.kind {
		case "processed":
			reported++
		case "session-alive":
			before := 0
			for _, m := range takenMessages {
				if m.Before(e.generatedAt) {
					before++
				}
			}
			if !e.held && reported < before {
				t.Fatalf("alive %v not held was reported before %d messages taken ahead of it", e.generatedAt, before-reported)
			}
			if e.held && reported < before {
				overtook++
			}
		}
	}
	if overtook == 0 {
		t.Fatalf("no held alive was reported ahead of a message taken before it: the case this test pins did not occur")
	}
}
