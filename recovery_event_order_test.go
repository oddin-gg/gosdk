package gosdk

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// The ordering between a recovery's replay messages on Subscription.Messages() and its
// completion, or a producer status, on Client.RecoveryEvents(). A consumer that buffers
// live messages while a recovery runs flushes them when it sees the completion; these
// tests state the invariant such a consumer needs: what it can observe on RecoveryEvents()
// is not ahead of what it has been handed on Messages(). They describe the intended
// behaviour and fail on the current code.

// completingProcessor stands for the recovery actor: when the session takes a
// snapshot_complete it publishes the completion of that request at once, as the actor does
// (the machine does not wait for the session's earlier messages to be admitted to the
// public buffer; see machine.snapshotComplete).
type completingProcessor struct {
	*factLog
	out chan<- types.RecoveryMessage
}

func (p completingProcessor) OnSnapshotCompleteReceived(ctx context.Context, s uuid.UUID, prod, req int, taken recovery.Stamp) error {
	if err := p.factLog.OnSnapshotCompleteReceived(ctx, s, prod, req, taken); err != nil {
		return err
	}
	p.out <- types.RecoveryMessage{EventRecoveryMessage: fakeEventRecovery{requestID: req}}
	return nil
}

type fakeEventRecovery struct {
	types.Message
	requestID int
}

func (fakeEventRecovery) EventID() types.URN { return types.URN{} }
func (f fakeEventRecovery) RequestID() int   { return f.requestID }

type fakeStatus struct {
	types.Message
	down bool
	prod int
}

// fakeProducer is a producer with an id and nothing else.
type fakeProducer struct {
	types.Producer
	id int
}

func (p fakeProducer) ID() int { return p.id }

func (f fakeStatus) Producer() types.Producer { return fakeProducer{id: f.prod} }

func (f fakeStatus) IsDown() bool                                   { return f.down }
func (fakeStatus) IsDelayed() bool                                  { return false }
func (fakeStatus) ProducerStatusReason() types.ProducerStatusReason { return 0 }

// orderHarness is a real session loop entry (processFeedMessage), a real pump onto a
// subscription buffer of the given size, and the client's real recovery pump onto
// RecoveryEvents().
func orderHarness(t *testing.T, buffer int) (*oddsFeedSessionImpl, *factLog, *Client, *Subscription) {
	t.Helper()
	l := &factLog{}
	rec := make(chan types.RecoveryMessage, 1024)
	o := factSession(l, &stepClock{})
	o.recoveryMessageProcessor = completingProcessor{factLog: l, out: rec}
	o.msgCh = make(chan sessionEnvelope) // as in production: a rendezvous with the pump
	c := &Client{
		subs:       map[uuid.UUID]*Subscription{},
		logger:     discardLogger(),
		recvEvents: make(chan RecoveryEvent, recoveryEventBuffer),
		cfg:        Config{recoveryMarkers: true},
	}
	sub := &Subscription{
		id:              uuid.New(),
		messages:        make(chan types.SessionMessage, buffer),
		closed:          make(chan struct{}),
		underlying:      &pumpFakeSession{respCh: o.msgCh, of: o},
		client:          c,
		pumpDone:        make(chan struct{}),
		pumpStop:        make(chan struct{}),
		markerWake:      make(chan struct{}, 1),
		shutdownTimeout: time.Second,
	}
	c.subs[sub.id] = sub
	c.wg.Add(1)
	go c.pumpSubscription(sub)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.pumpRecovery(ctx, rec) }()
	t.Cleanup(func() {
		cancel()
		<-done
		close(sub.pumpStop)
		<-sub.pumpDone
	})
	return o, l, c, sub
}

func takeSnapshotComplete(t *testing.T, o *oddsFeedSessionImpl, req int) {
	t.Helper()
	o.processFeedMessage(t.Context(), &types.FeedMessage{
		Message: &feedXML.SnapshotComplete{ProductID: 3, RequestID: req},
	}, types.AllMessageInterest, nil, false, nil, 0, 1)
}

func waitEvent(t *testing.T, c *Client) RecoveryEvent {
	t.Helper()
	select {
	case ev := <-c.RecoveryEvents():
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no recovery event")
		return RecoveryEvent{}
	}
}

// TestRecoveryOrder_CompletionObservedWhileReplayIsQueuedInMessages: the last replay message
// of request 7 is admitted into Messages() (unread) when the completion of 7 is read from
// RecoveryEvents(). Admitted is what the completion waits for, not read: the consumer that
// needs the order inside its own loop asks for the markers (see the marker tests).
func TestRecoveryOrder_CompletionObservedWhileReplayIsQueuedInMessages(t *testing.T) {
	o, l, c, sub := orderHarness(t, 8)
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(time.Unix(1_700_000_000, 0), &req),
		types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)

	ev := waitEvent(t, c)
	if ev.Kind != RecoveryEventKindEventRecovery || ev.EventRecovery.RequestID() != req {
		t.Fatalf("event = %+v, want the completion of request %d", ev, req)
	}
	if n := len(sub.Messages()); n != 1 {
		t.Fatalf("completion of request %d observed with %d messages admitted to Messages(), want its 1 replay message", req, n)
	}
	if n := len(l.of("processed")); n != 1 {
		t.Fatalf("completion observed with %d processed facts, want the replay message's", n)
	}
}

// TestRecoveryOrder_CompletionObservedBeforeReplayIsAdmitted: with the public buffer full the
// pump holds the last replay message of request 7 in its hand: not in Messages(), not acked,
// not reported processed. The session loop has already moved on and taken the
// snapshot_complete, and the completion is on RecoveryEvents(). The channel between the
// session and the pump is a rendezvous, so "handed to the pump" is not "delivered".
func TestRecoveryOrder_CompletionObservedBeforeReplayIsAdmitted(t *testing.T) {
	o, l, c, sub := orderHarness(t, 1)
	t0 := time.Unix(1_700_000_000, 0)
	o.processFeedMessage(t.Context(), oddsChangeFM(t0, nil), types.AllMessageInterest, nil, false, nil, 0, 1) // fills the buffer
	req := 7
	o.processFeedMessage(t.Context(), oddsChangeFM(t0.Add(time.Second), &req), types.AllMessageInterest, nil, false, nil, 0, 1)
	takeSnapshotComplete(t, o, req)

	// A completion must not show up here while the message is in the pump's hand. Reading
	// the channel is bounded: an implementation that holds the completion back until the
	// replay is delivered passes after the wait.
	select {
	case ev := <-c.RecoveryEvents():
		for _, e := range l.of("processed") {
			if e.requestID == req {
				t.Fatalf("test setup: the replay message was admitted (event %+v)", ev)
			}
		}
		if len(sub.Messages()) != 1 {
			t.Fatalf("test setup: buffer holds %d, want the 1 filler", len(sub.Messages()))
		}
		t.Fatalf("event %+v observed while the last replay message of request %d is not yet admitted to Messages()", ev, req)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestRecoveryOrder_ProducerUpSurvivesABurstOfCompletions: the consumer has seen the producer
// go down and is slow while a burst of event-recovery completions (more than the buffer
// holds) arrives after the producer came back up. The up must still be there: the last
// status the consumer reads is the producer's current one.
func TestRecoveryOrder_ProducerUpSurvivesABurstOfCompletions(t *testing.T) {
	_, _, c, _ := orderHarness(t, 1)
	send := func(m types.RecoveryMessage) {
		c.pushRecovery(RecoveryEvent{Kind: kindOf(m), ProducerStatus: m.ProducerStatus, EventRecovery: m.EventRecoveryMessage, At: time.Now()})
	}
	send(types.RecoveryMessage{ProducerStatus: fakeStatus{down: true}})
	if ev := waitEvent(t, c); ev.Kind != RecoveryEventKindProducerStatus || !ev.ProducerStatus.IsDown() {
		t.Fatalf("setup: first event = %+v, want producer down", ev)
	}
	send(types.RecoveryMessage{ProducerStatus: fakeStatus{down: false}}) // up
	burst := recoveryEventBuffer + 100
	for i := range burst {
		send(types.RecoveryMessage{EventRecoveryMessage: fakeEventRecovery{requestID: i + 1}})
	}
	var last types.ProducerStatus
	completions := 0
	for completions < burst {
		ev := waitEvent(t, c)
		switch ev.Kind {
		case RecoveryEventKindProducerStatus:
			last = ev.ProducerStatus
		case RecoveryEventKindEventRecovery:
			completions++
		case RecoveryEventKindUnknown:
			t.Fatalf("unknown kind: %+v", ev)
		}
	}
	if last == nil {
		t.Fatal("the producer-up event was lost: the consumer never sees the producer come back")
	}
	if last.IsDown() {
		t.Fatal("last status seen is down")
	}
}

func kindOf(m types.RecoveryMessage) RecoveryEventKind {
	if m.EventRecoveryMessage != nil {
		return RecoveryEventKindEventRecovery
	}
	return RecoveryEventKindProducerStatus
}
