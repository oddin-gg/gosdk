package gosdk

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// A reader of RespCh that is no subscription pump (the SDK's own alive session is drained by
// the client) does not hold the session's end back: reading the stream attaches no pump.
func TestSessionGone_ReadingRespChAttachesNoPump(t *testing.T) {
	var told atomic.Int32
	o := &oddsFeedSessionImpl{msgCh: make(chan sessionEnvelope), gone: &sessionGone{post: func() { told.Add(1) }}}
	_ = o.RespCh()
	o.gone.consumerExited()
	o.gone.loopExited()
	if n := told.Load(); n != 1 {
		t.Fatalf("end told %d times, want once: the alive session has no pump to wait for", n)
	}
}

// The subscription pump is what attaches: the end waits for it to return.
func TestSessionGone_TheSubscriptionPumpAttachesAndTheEndWaitsForIt(t *testing.T) {
	var told atomic.Int32
	o := &oddsFeedSessionImpl{msgCh: make(chan sessionEnvelope), gone: &sessionGone{post: func() { told.Add(1) }}}
	c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger()}
	sub := &Subscription{
		id: uuid.New(), messages: make(chan types.SessionMessage, 4), closed: make(chan struct{}),
		underlying: &pumpFakeSession{respCh: o.msgCh, of: o}, client: c, pumpDone: make(chan struct{}),
		pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: time.Second,
	}
	c.wg.Add(1)
	go c.pumpSubscription(sub)
	waitFor(t, func() bool { o.gone.mu.Lock(); defer o.gone.mu.Unlock(); return o.gone.pump }, "the pump attached")
	o.gone.consumerExited()
	o.gone.loopExited()
	if n := told.Load(); n != 0 {
		t.Fatalf("end told %d times before the pump returned", n)
	}
	close(o.msgCh)
	<-sub.pumpDone
	if n := told.Load(); n != 1 {
		t.Fatalf("end told %d times after the pump returned, want once", n)
	}
}
