// resume restores a persisted resume point, falls back to a start of no
// point of its own (a full snapshot, or the WithInitialSnapshotTime interval)
// when it is older than the producer's recovery window, and connects so the
// first recovery of the producer starts from it.
//
// Env: TOKEN (required), PRODUCER_ID (required), RESUME_FROM (RFC 3339, the
// value saved from Producer.TimestampForRecovery on the last run).
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/oddin-gg/gosdk"
	"github.com/oddin-gg/gosdk/types"
)

func main() {
	token := os.Getenv("TOKEN")
	id, err := strconv.Atoi(os.Getenv("PRODUCER_ID"))
	if token == "" || err != nil {
		log.Fatal("TOKEN and PRODUCER_ID required")
	}
	var saved time.Time
	if raw := os.Getenv("RESUME_FROM"); raw != "" {
		if saved, err = time.Parse(time.RFC3339, raw); err != nil {
			log.Fatalf("RESUME_FROM: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := gosdk.New(ctx, gosdk.NewConfig(token, types.IntegrationEnvironment))
	if err != nil {
		log.Fatalf("gosdk.New: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	// Restore the point before Connect. A start older than the producer's
	// recovery window is rejected; start from zero (a full snapshot) then.
	err = c.SetProducerRecoveryFromTimestamp(ctx, id, saved)
	if errors.Is(err, gosdk.ErrRecoveryStartTooOld) {
		log.Printf("resume point %s is too old, taking a full snapshot", saved.Format(time.RFC3339))
		err = c.SetProducerRecoveryFromTimestamp(ctx, id, time.Time{})
	}
	if err != nil {
		log.Fatalf("set recovery start: %v", err)
	}

	if err := c.Connect(ctx); err != nil {
		log.Fatalf("connect: %v", err)
	}
	log.Println("connected")

	// Subscribing opens the feed; the first recovery of the producer asks
	// from the point set above. Subscribe's ctx bounds setup only.
	subCtx, cancelSub := context.WithTimeout(context.Background(), 30*time.Second)
	sub, err := c.Subscribe(subCtx, gosdk.WithMessageInterest(types.AllMessageInterest))
	cancelSub()
	if err != nil {
		log.Fatalf("subscribe: %v", err)
	}
	consumed := make(chan struct{})
	go func() {
		defer close(consumed)
		for range sub.Messages() {
		}
	}()
	log.Println("subscribed")

	// The producer's accessors read its live state, so this handle still
	// reports the resume point after the client is closed.
	prod, err := c.Producer(ctx, id)
	if err != nil {
		log.Fatalf("producer: %v", err)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh

	// Shut down with Client.Close: it freezes the resume point before it
	// closes the subscriptions. Do not close the subscription first: one
	// that is behind at its close can move the point forward. What the
	// subscription admitted stays readable, so wait (bounded) until the
	// consumer above has read Messages() to its end. Persist the point only
	// after a Close that returned nil: after an error or a timeout the
	// shutdown may not have finished, and the point is not safe to keep.
	closeCtx, cancelClose := context.WithTimeout(context.Background(), 30*time.Second)
	closeErr := c.Close(closeCtx)
	cancelClose()
	select {
	case <-consumed:
	case <-time.After(10 * time.Second):
		log.Print("the consumer did not finish reading; not persisting a resume point")
		return
	}
	if closeErr != nil {
		log.Printf("close: %v; not persisting a resume point", closeErr)
		return
	}
	log.Printf("persist this resume point: %s", prod.TimestampForRecovery().Format(time.RFC3339))
}
