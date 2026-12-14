package feed

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// expiryChannel plays a broker channel: it records the declare arguments and
// fails or blocks the step the test picks.
type expiryChannel struct {
	brokerChannel
	queueName  string
	bindErr    error
	consumeErr error
	block      chan struct{} // Consume parks until it is closed
	declared   chan amqp.Table
	closed     chan struct{}
}

func newExpiryChannel() *expiryChannel {
	return &expiryChannel{
		queueName: "amq.gen-x",
		declared:  make(chan amqp.Table, 1),
		closed:    make(chan struct{}),
	}
}

func (f *expiryChannel) Qos(int, int, bool) error { return nil }
func (f *expiryChannel) Close() error {
	select {
	case <-f.closed:
	default:
		close(f.closed)
	}
	return nil
}

func (f *expiryChannel) QueueDeclare(_ string, _, _, _, _ bool, args amqp.Table) (amqp.Queue, error) {
	f.declared <- args
	return amqp.Queue{Name: f.queueName}, nil
}

func (f *expiryChannel) QueueBind(string, string, string, bool, amqp.Table) error { return f.bindErr }
func (f *expiryChannel) Consume(string, string, bool, bool, bool, bool, amqp.Table) (<-chan amqp.Delivery, error) {
	if f.block != nil {
		<-f.block
	}
	return nil, f.consumeErr
}

func expiryClient(ch *expiryChannel) *Client {
	c := NewClient(dialTestConfig{token: "dummy-secret-0000"}, dialTestProbe{}, newJSONLogger(&strings.Builder{}))
	c.conn.Store(&amqp.Connection{})
	c.openChannel = func(*amqp.Connection) (brokerChannel, error) { return ch, nil }
	return c
}

// The declare carries x-expires (10 minutes), so the broker removes the
// queue of a setup that never got a consumer.
func TestSubscriptionQueueIsDeclaredWithExpiry(t *testing.T) {
	ch := newExpiryChannel()
	ch.bindErr = errors.New("bind refused") // fail after the declare
	c := expiryClient(ch)
	if _, _, err := c.CreateChannel(t.Context(), []string{"k"}, "ex", 0); err == nil {
		t.Fatal("CreateChannel succeeded")
	}
	args := <-ch.declared
	got, ok := args["x-expires"]
	if !ok {
		t.Fatalf("declare arguments %v carry no x-expires", args)
	}
	// The literal on purpose: a wrong constant must fail here. The broker
	// takes x-expires in milliseconds as an integer (10 minutes).
	if v, isInt32 := got.(int32); !isInt32 || v != 600000 {
		t.Errorf("x-expires = %#v, want int32(600000)", got)
	}
}

// A bind or consume failure after the declare returns the error and closes
// the channel; the broker's expiry, not the client, removes the queue.
func TestSetupFailureAfterDeclareReturnsTheError(t *testing.T) {
	cases := map[string]func(*expiryChannel){
		"bind":    func(f *expiryChannel) { f.bindErr = errors.New("bind refused") },
		"consume": func(f *expiryChannel) { f.consumeErr = errors.New("consume refused") },
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			ch := newExpiryChannel()
			set(ch)
			c := expiryClient(ch)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, _, err := c.CreateChannel(ctx, []string{"k"}, "ex", 0)
			if err == nil || !strings.Contains(err.Error(), "refused") {
				t.Fatalf("err = %v, want the broker error", err)
			}
			select {
			case <-ch.closed:
			case <-time.After(5 * time.Second):
				t.Fatal("the channel was not closed")
			}
		})
	}
}

// A setup cancelled while the consume is parked returns at once and closes the
// channel.
func TestSetupCancelledAfterDeclareDoesNotHang(t *testing.T) {
	ch := newExpiryChannel()
	ch.block = make(chan struct{})
	defer close(ch.block)
	c := expiryClient(ch)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, _, err := c.CreateChannel(ctx, []string{"k"}, "ex", 0)
		done <- err
	}()
	<-ch.declared
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CreateChannel hung after cancel")
	}
	select {
	case <-ch.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the channel was not closed")
	}
}

// A declare that returns no queue name fails the setup before any bind.
func TestEmptyQueueNameFailsTheSetup(t *testing.T) {
	ch := newExpiryChannel()
	ch.queueName = ""
	ch.bindErr = errors.New("must not be reached")
	c := expiryClient(ch)
	_, _, err := c.CreateChannel(t.Context(), []string{"k"}, "ex", 0)
	if err == nil || !strings.Contains(err.Error(), "empty queue name") {
		t.Fatalf("err = %v, want the empty-name error", err)
	}
}
