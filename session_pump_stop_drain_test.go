package gosdk

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// A graceful drain whose stream has ended while the pump is stopped: the select of the pump
// may pick either, and either way the marker the recovery may still owe has no sender, so
// Close must not report a clean drain. The pump starts with both ready; the choice is
// repeated so that both orders are met.
func TestPumpStop_AGracefulDrainStoppedAtTheEndOfTheStreamIsNeverClean(t *testing.T) {
	for i := range 60 {
		l := &factLog{}
		o := factSession(l, &stepClock{})
		o.msgCh = make(chan sessionEnvelope)
		c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger(), cfg: Config{recoveryMarkers: true}}
		o.recoveryMessageProcessor = &delayedActor{factLog: l, c: c, release: make(chan struct{})} // never catches up
		sub := &Subscription{
			id: uuid.New(), messages: make(chan types.SessionMessage, 4), closed: make(chan struct{}),
			underlying: &pumpFakeSession{respCh: o.msgCh, of: o}, client: c, pumpDone: make(chan struct{}),
			pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: time.Second,
		}
		c.subs[sub.id] = sub
		sub.graceful.Store(true)
		close(o.msgCh)
		close(sub.pumpStop)
		c.wg.Add(1)
		c.pumpSubscription(sub)
		if !sub.markersLost.Load() {
			t.Fatalf("round %d: the pump left with the recovery barrier undone and no loss recorded", i)
		}
	}
}
