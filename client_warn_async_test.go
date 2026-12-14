package gosdk

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/types"
)

// blockingHandler is a user logger that does not return until released.
type blockingHandler struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func newBlockingHandler() *blockingHandler {
	return &blockingHandler{entered: make(chan struct{}, 16), release: make(chan struct{})}
}

func (h *blockingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *blockingHandler) Handle(context.Context, slog.Record) error {
	h.calls.Add(1)
	h.entered <- struct{}{}
	<-h.release
	return nil
}
func (h *blockingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *blockingHandler) WithGroup(string) slog.Handler      { return h }

// The overflow warnings are told to the user's logger off the path of whoever pushed the event:
// a logger that blocks must not hold the event lock (the shutdown takes it for writing) nor the
// pusher, which is the recovery's goroutine for the recovery events.
func TestWarnAsync_ABlockingLoggerHoldsNeitherThePusherNorTheShutdown(t *testing.T) {
	cases := map[string]func(c *Client){
		"recovery": func(c *Client) {
			c.recvQueue.maxCompletions = 1
			for i := range 50 {
				c.pushRecovery(RecoveryEvent{Kind: RecoveryEventKindEventRecovery, EventRecovery: fakeEventRecovery{requestID: i + 1}})
			}
		},
		"connection": func(c *Client) {
			for range cap(c.connEvents) + 2 {
				c.emitConn(ConnectionConnected, nil)
			}
		},
	}
	for name, overflow := range cases {
		t.Run(name, func(t *testing.T) {
			h := newBlockingHandler()
			c := &Client{
				logger:     log.New(slog.New(h)),
				connEvents: make(chan ConnectionEvent, 2),
				recvEvents: make(chan RecoveryEvent), // nobody reads: the queue overflows
				apiEvents:  make(chan APIEvent, 2),
			}
			c.recvQueue.onDrop = c.warnRecoveryDrop
			t.Cleanup(c.recvQueue.close)
			pushed := make(chan struct{})
			go func() {
				defer close(pushed)
				overflow(c)
			}()
			select {
			case <-pushed:
			case <-time.After(5 * time.Second):
				t.Fatal("the pusher was blocked by the user's logger")
			}
			locked := make(chan struct{})
			go func() {
				c.eventsMu.Lock() // what the shutdown does
				c.eventsClosed = true
				c.eventsMu.Unlock()
				close(locked)
			}()
			select {
			case <-locked:
			case <-time.After(5 * time.Second):
				t.Fatal("the event lock is held by the user's logger")
			}
			// the warning is still told, once the logger returns
			select {
			case <-h.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the overflow was never logged")
			}
			close(h.release)
		})
	}
}

// A warning of a channel whose previous warning is still in the logger is not told: a logger
// that never returns holds one goroutine per channel, not one per interval.
func TestWarnAsync_AtMostOneWarningPerChannelIsInTheLogger(t *testing.T) {
	c := &Client{}
	var told atomic.Int32
	var second atomic.Bool
	release := make(chan struct{})
	entered := make(chan struct{})
	c.warnAsync(&c.lastDropWarnAPI, func() { told.Add(1); close(entered); <-release })
	<-entered
	if c.warnAsync(&c.lastDropWarnAPI, func() { second.Store(true) }) {
		t.Fatal("a second warning of the channel was started while the first was in the logger")
	}
	done := make(chan struct{})
	c.warnAsync(&c.lastDropWarnConn, func() { told.Add(1); close(done) }) // another channel is its own
	<-done
	close(release)
	waitFor(t, func() bool { return !c.warnBusyAPI.Load() }, "the first warning to end")
	again := make(chan struct{})
	c.warnAsync(&c.lastDropWarnAPI, func() { told.Add(1); close(again) })
	<-again
	// the second of the API's was refused while the first was in the logger
	waitFor(t, func() bool { return told.Load() >= 3 }, "the warnings to be told")
	if second.Load() {
		t.Fatal("a second warning of the channel was told while the first was in the logger")
	}
}

// The slow-consumer warning of a blocked public-buffer send is told off the pump's path: a
// logger that blocks must not keep the pump from stopping (it owns the close of Messages()).
func TestSendToPublic_ABlockingLoggerDoesNotHoldThePumpPastItsStop(t *testing.T) {
	old := slowConsumerWarnInterval
	slowConsumerWarnInterval = 5 * time.Millisecond
	t.Cleanup(func() { slowConsumerWarnInterval = old })

	h := newBlockingHandler()
	c := &Client{logger: log.New(slog.New(h))}
	sub := &Subscription{messages: make(chan types.SessionMessage, 1), pumpStop: make(chan struct{})}
	sub.messages <- types.SessionMessage{} // full: the send blocks

	result := make(chan bool, 1)
	go func() { result <- c.sendToPublic(sub, types.SessionMessage{}) }()
	select {
	case <-h.entered: // the warning is in the user's logger, which does not return
	case <-time.After(5 * time.Second):
		t.Fatal("the slow-consumer warning was never told")
	}
	close(sub.pumpStop)
	select {
	case ok := <-result:
		if ok {
			t.Fatal("the send reported success after the stop")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pump is held by the user's logger")
	}
	close(h.release)
}
