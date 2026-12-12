package gosdk

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// A graceful drain whose pump is stopped while it delivers a message, in the wait for the
// buffer or in the wait for the acknowledgement, leaves without the recovery barrier and the
// last flush: like any stop before them, it records the loss, so Close does not report a
// clean drain.
func TestPumpStop_AGracefulDrainStoppedWhileDeliveringIsNeverClean(t *testing.T) {
	type mode struct {
		inAck, graceful bool
	}
	for _, md := range []mode{{false, true}, {true, true}, {false, false}, {true, false}} {
		inAck := md.inAck
		name := "buffer"
		if inAck {
			name = "ack"
		}
		if !md.graceful {
			name += "/marker queued"
		}
		t.Run(name, func(t *testing.T) {
			l := &factLog{}
			o := factSession(l, &stepClock{})
			o.msgCh = make(chan sessionEnvelope)
			c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger(), cfg: Config{recoveryMarkers: true}}
			o.recoveryMessageProcessor = &delayedActor{factLog: l, c: c, release: make(chan struct{})}
			sub := &Subscription{
				id: uuid.New(), messages: make(chan types.SessionMessage, 1), closed: make(chan struct{}),
				underlying: &pumpFakeSession{respCh: o.msgCh, of: o}, client: c, pumpDone: make(chan struct{}),
				pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: time.Second,
			}
			c.subs[sub.id] = sub
			sub.graceful.Store(md.graceful)
			if !md.graceful {
				sub.markers = []types.SessionMessage{{RecoveryMarker: &types.RecoveryMarker{}}} // owed, no wake
			}
			inAckWait := make(chan struct{})
			never := make(chan struct{})
			env := sessionEnvelope{}
			if inAck {
				env.ack = func() { close(inAckWait); <-never }
			} else {
				sub.messages <- types.SessionMessage{} // full: the send waits for the consumer
			}
			c.wg.Add(1)
			done := make(chan struct{})
			go func() { defer close(done); c.pumpSubscription(sub) }()
			o.msgCh <- env
			if inAck {
				<-inAckWait
			}
			close(sub.pumpStop)
			<-done
			close(never)
			if !sub.markersLost.Load() {
				t.Fatal("the pump left while it delivered, with the recovery barrier undone and no loss recorded")
			}
		})
	}
}
