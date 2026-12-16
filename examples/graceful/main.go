// graceful demonstrates a clean shutdown that keeps the resume point safe:
// on SIGINT close the client (it freezes the point before it closes the
// subscription), then wait up to a deadline for the consumer to read what the
// subscription had admitted. Closing the subscription first would take it out of
// the point and could move the point forward past what it missed, so this
// example does not. The subscription surfaces termination via Done()+Err().
//
// Env: TOKEN, ENV.
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/oddin-gg/gosdk"
	"github.com/oddin-gg/gosdk/types"
)

const drainDeadline = 10 * time.Second

func main() {
	token := os.Getenv("TOKEN")
	if token == "" {
		log.Fatal("TOKEN not set")
	}
	cfg := gosdk.NewConfig(token, parseEnv(),
		gosdk.WithMaxInactivity(20*time.Second),
		// WithShutdownTimeout is the budget of the shutdown work (the ctx passed
		// to Client.Close bounds only the caller's wait) — raise it to the
		// window this example advertises, or it is capped at the 5s default.
		gosdk.WithShutdownTimeout(drainDeadline),
	)

	bootCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	c, err := gosdk.New(bootCtx, cfg)
	cancel()
	if err != nil {
		log.Fatalf("gosdk.New: %v", err)
	}

	// Subscribe's ctx bounds SETUP only (lazy-connect dial, queue
	// topology); the subscription's lifetime is governed by client.Close
	// below.
	subCtx, cancelSub := context.WithTimeout(context.Background(), 30*time.Second)
	sub, err := c.Subscribe(subCtx,
		gosdk.WithMessageInterest(types.AllMessageInterest),
	)
	cancelSub()
	if err != nil {
		log.Fatalf("subscribe: %v", err)
	}

	consumed := make(chan struct{})
	go func() {
		defer close(consumed)
		for msg := range sub.Messages() {
			handle(msg)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh
	log.Println("signal received — closing")

	// client.Close freezes the resume point, then aborts the subscription:
	// no new deliveries are pumped, and what it already admitted stays
	// readable in Messages() until the consumer has read it.
	closeCtx, cancel := context.WithTimeout(context.Background(), drainDeadline)
	defer cancel()
	if err := c.Close(closeCtx); err != nil {
		log.Printf("client close: %v", err)
	}

	// Wait for the consumer to read the admitted rest, BOUNDED: what is not
	// read before the process ends is lost, and the resume point does not
	// cover it. After a successful Close Messages() is closed, so the range
	// loop ends once the buffer is empty.
	select {
	case <-consumed:
	case <-time.After(drainDeadline):
		log.Println("consumer did not read everything within the deadline")
	}

	if subErr := sub.Err(); subErr != nil && !expectedAtClose(subErr) {
		log.Printf("subscription terminated abruptly: %v", subErr)
	} else {
		log.Println("subscription closed with the client")
	}
}

// expectedAtClose reports whether err is only what a client close leaves in
// sub.Err(): ErrAlreadyClosed or a cancellation. Terminal errors can be joined
// (errors.Join), and errors.Is would hide a genuine failure joined with the
// sentinel, so every joined part must be expected on its own.
func expectedAtClose(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			if !expectedAtClose(e) {
				return false
			}
		}
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, gosdk.ErrAlreadyClosed)
}

func handle(msg types.SessionMessage) {
	switch {
	case msg.UnparsableMessage != nil:
		log.Println("unparsable message")
	case msg.OddsChange != nil:
		log.Printf("odds change: event=%v", msg.OddsChange.Event())
	case msg.BetStop != nil:
		log.Printf("bet stop: event=%v", msg.BetStop.Event())
	case msg.BetSettlement != nil:
		log.Printf("settlement: event=%v", msg.BetSettlement.Event())
	case msg.BetCancel != nil:
		log.Printf("cancel: event=%v", msg.BetCancel.Event())
	case msg.FixtureChange != nil:
		log.Printf("fixture change: event=%v", msg.FixtureChange.Event())
	case msg.RollbackBetSettlement != nil:
		log.Printf("rollback settlement: event=%v", msg.RollbackBetSettlement.Event())
	case msg.RollbackBetCancel != nil:
		log.Printf("rollback cancel: event=%v", msg.RollbackBetCancel.Event())
	}
}

func parseEnv() types.Environment {
	switch v := os.Getenv("ENV"); v {
	case "production":
		return types.ProductionEnvironment
	case "test":
		return types.TestEnvironment
	case "integration", "":
		return types.IntegrationEnvironment
	default:
		log.Fatalf("ENV=%q not recognized (want production / test / integration)", v)
		return types.UnknownEnvironment // unreachable
	}
}
