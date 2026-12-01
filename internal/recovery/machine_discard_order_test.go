package recovery

import (
	"testing"
)

// What a recovery dropped for a disabled producer leaves does not depend on the order in which
// the machine learns the facts around it: the drop, the producer enabled again, the end of the
// recovery, a lost channel, a tick, or a start the client sets.

// The producer is up while the net asks for its recovery; its snapshot is dropped while it is
// disabled, and it is enabled again before anything asks the replacement. The replacement does
// not go out while the producer still says it is up, whichever of the acceptance and an alive
// asks it.
func TestDiscardOrder_ReplacementGoesOutOnlyWithTheProducerDown(t *testing.T) {
	for _, acceptedFirst := range []bool{true, false} {
		name := "dropped before the acceptance"
		if acceptedFirst {
			name = "dropped after the acceptance"
		}
		t.Run(name, func(t *testing.T) {
			f := netWithResetPending(t)
			r := f.lastSnapshot(live)
			expectDown(t, f.feed, live, false, "the live producer during the preflight")
			f.cat.disabled[live] = true
			if acceptedFirst {
				f.accept(r)
			}
			f.m.recoveryDiscarded(sid(1), live, r.requestID)
			delete(f.cat.disabled, live)
			var upAtRequest []bool
			f.out.onRequest = func(c snapshotRequest) {
				if c.producerID == live {
					upAtRequest = append(upAtRequest, !f.isDown(live))
				}
			}
			if acceptedFirst {
				f.alive(live)
			} else {
				f.accept(r)
			}
			if len(upAtRequest) == 0 {
				t.Fatal("no replacement was asked for")
			}
			expect(t, upAtRequest[0], false, "the live producer up as its replacement went out")
			f.complete(f.lastSnapshot(live), 1)
			expectDown(t, f.feed, live, false, "the live producer once the replacement completed")
			down := false
			for _, c := range f.statusesOf(live) {
				down = down || (c.down && c.cause == causeRecoveryDiscarded)
			}
			expect(t, down, true, "the live producer told down for the dropped recovery")
		})
	}
}
