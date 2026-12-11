package gosdk

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// openingSession is a session whose Open and Close run test hooks.
type openingSession struct {
	id      uuid.UUID
	onOpen  func() error
	onClose func()
}

func (s *openingSession) ID() uuid.UUID                  { return s.id }
func (s *openingSession) RespCh() <-chan sessionEnvelope { return nil }
func (s *openingSession) Open(context.Context, []string, *types.MessageInterest, bool) error {
	return s.onOpen()
}
func (s *openingSession) Close(context.Context) {
	if s.onClose != nil {
		s.onClose()
	}
}
func (s *openingSession) CloseGraceful(context.Context) bool { return true }
func (s *openingSession) IsReplay() bool                     { return false }
func (s *openingSession) Err() error                         { return nil }

func (c *Client) openingOf(id uuid.UUID) *Subscription {
	c.subsMu.Lock()
	defer c.subsMu.Unlock()
	return c.opening[id]
}

// The subscription is registered as opening before the session opens (a recovery may end for
// the session as soon as it opens), is still there when the open has returned and the
// admission rolls back, and is gone on success, on a failed open and after a rolled-back
// admission.
func TestSubscribe_OpeningRegistrationBeforeOpenAndRemovedOnEveryPath(t *testing.T) {
	newClient := func() *Client {
		return &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger(), cfg: Config{shutdownTimeout: time.Second}}
	}
	mi := types.AllMessageInterest

	t.Run("success", func(t *testing.T) {
		c := newClient()
		sub := &Subscription{id: uuid.New()}
		sess := &openingSession{id: uuid.New()}
		var during *Subscription
		sess.onOpen = func() error { during = c.openingOf(sess.id); return nil }
		if err := c.openAndAdmit(t.Context(), sess, sub, nil, &mi); err != nil {
			t.Fatal(err)
		}
		if during != sub {
			t.Fatalf("the subscription found while the session opens = %v, want it registered before Open", during)
		}
		if c.openingOf(sess.id) != nil {
			t.Fatal("still registered as opening after the subscription was admitted")
		}
		if c.subs[sub.id] != sub {
			t.Fatal("the subscription was not admitted")
		}
	})

	t.Run("open fails", func(t *testing.T) {
		c := newClient()
		sub := &Subscription{id: uuid.New()}
		sess := &openingSession{id: uuid.New(), onOpen: func() error { return errors.New("no broker") }}
		if err := c.openAndAdmit(t.Context(), sess, sub, nil, &mi); err == nil {
			t.Fatal("no error from a failed open")
		}
		if c.openingOf(sess.id) != nil {
			t.Fatal("a failed open left the subscription registered as opening")
		}
		if len(c.subs) != 0 {
			t.Fatal("a failed open admitted the subscription")
		}
	})

	t.Run("admission rolled back", func(t *testing.T) {
		c := newClient()
		c.mode = modeClosing // Close raced the subscribe
		sub := &Subscription{id: uuid.New()}
		sess := &openingSession{id: uuid.New(), onOpen: func() error { return nil }}
		var duringRollback *Subscription
		sess.onClose = func() { duringRollback = c.openingOf(sess.id) }
		if err := c.openAndAdmit(t.Context(), sess, sub, nil, &mi); !errors.Is(err, ErrAlreadyClosed) {
			t.Fatalf("err = %v, want ErrAlreadyClosed", err)
		}
		if duringRollback != sub {
			t.Fatal("the subscription was unregistered before the rollback finished: it stays findable until the attempt ends")
		}
		if c.openingOf(sess.id) != nil {
			t.Fatal("a rolled-back admission left the subscription registered as opening")
		}
	})
}

// A subscription the way Subscribe builds it (newSubscription, then openAndAdmit, then the
// pump) has a marker wake: a marker enqueued on an idle subscription reaches Messages()
// with no other stream event.
func TestSubscribe_BuiltSubscriptionWakesAnIdlePumpForAMarker(t *testing.T) {
	c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger(), cfg: Config{shutdownTimeout: time.Second, subscriptionBuffer: 4, recoveryMarkers: true}}
	respCh := make(chan sessionEnvelope)
	sess := &wakeSession{openingSession: openingSession{id: uuid.New(), onOpen: func() error { return nil }}, respCh: respCh}
	sub := c.newSubscription(sess)
	if sub.markerWake == nil || cap(sub.markerWake) != 1 {
		t.Fatalf("markerWake = %v, want a channel of capacity 1", sub.markerWake)
	}
	if cap(sub.messages) != 4 {
		t.Fatalf("buffer = %d, want the configured 4", cap(sub.messages))
	}
	mi := types.AllMessageInterest
	if err := c.openAndAdmit(t.Context(), sess, sub, nil, &mi); err != nil {
		t.Fatal(err)
	}
	go c.pumpSubscription(sub)
	t.Cleanup(func() {
		close(sub.pumpStop)
		<-sub.pumpDone
	})
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 5, Kind: types.RecoveryMarkerSnapshot, Outcome: types.RecoveryMarkerCompleted})
	if m := readMessage(t, sub); m.RecoveryMarker == nil || m.RecoveryMarker.RequestID != 5 {
		t.Fatalf("message = %+v, want the marker of request 5", m)
	}
}

// wakeSession is an openingSession with a stream.
type wakeSession struct {
	openingSession
	respCh chan sessionEnvelope
}

func (s *wakeSession) RespCh() <-chan sessionEnvelope { return s.respCh }
