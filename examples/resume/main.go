// resume restores a persisted resume point, falls back to a start just inside
// the producer's recovery window when it is older than the window, and connects
// so the first recovery of the producer starts from it. The fallback is for a
// consumer that keeps its own state: the zero time would ask without a start,
// which recovers only the matches that are not closed or cancelled, so it is
// for a fresh start only.
//
// Env: TOKEN (required), PRODUCER_ID (required), ENV (integration, test or
// production; default integration), RESUME_FROM (RFC 3339, the value saved
// from Producer.TimestampForRecovery on the last run).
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

func env() types.Environment {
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

	// A fresh bounded context per operation, so a slow step does not eat the
	// budget of the next.
	op := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 30*time.Second)
	}

	ctx, cancel := op()
	c, err := gosdk.New(ctx, gosdk.NewConfig(token, env()))
	cancel()
	if err != nil {
		log.Fatalf("gosdk.New: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	// Restore the point before Connect (after it a retry with the zero time
	// does nothing). A start older than the producer's recovery window is
	// rejected; take a start just inside the window then: the window back
	// from now plus the SDK's edge margin (one minute, at most a quarter of
	// the window). It still covers a match that closed during the downtime,
	// which the zero time (no start) would not, so the zero time is for a
	// fresh start only.
	ctx, cancel = op()
	err = c.SetProducerRecoveryFromTimestamp(ctx, id, saved)
	cancel()
	if errors.Is(err, gosdk.ErrRecoveryStartTooOld) {
		ctx, cancel = op()
		prod, perr := c.Producer(ctx, id)
		cancel()
		if perr != nil {
			log.Fatalf("producer: %v", perr)
		}
		window := time.Duration(prod.StatefulRecoveryWindowInMinutes()) * time.Minute
		inside := time.Now().Add(-window + min(time.Minute, window/4))
		log.Printf("resume point %s is too old, resuming from %s, just inside the window",
			saved.Format(time.RFC3339), inside.Format(time.RFC3339))
		ctx, cancel = op()
		err = c.SetProducerRecoveryFromTimestamp(ctx, id, inside)
		cancel()
	}
	if err != nil {
		log.Fatalf("set recovery start: %v", err)
	}

	ctx, cancel = op()
	err = c.Connect(ctx)
	cancel()
	if err != nil {
		log.Fatalf("connect: %v", err)
	}
	log.Println("connected")

	// Subscribing opens the feed; the first recovery of the producer asks
	// from the point set above. Subscribe's ctx bounds setup only.
	ctx, cancel = op()
	sub, err := c.Subscribe(ctx, gosdk.WithMessageInterest(types.AllMessageInterest))
	cancel()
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
	ctx, cancel = op()
	prod, err := c.Producer(ctx, id)
	cancel()
	if err != nil {
		log.Fatalf("producer: %v", err)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	// A signal is a clean stop. Messages() closing first means the
	// subscription ended on its own (for example under StrategyThrow): report
	// sub.Err() and persist no point after a failed run.
	var runErr error
	select {
	case <-sigCh:
	case <-consumed:
		// Err is set once Done is closed.
		select {
		case <-sub.Done():
		case <-time.After(5 * time.Second):
		}
		runErr = sub.Err()
		if runErr == nil {
			runErr = errors.New("the subscription ended")
		}
		log.Printf("subscription ended: %v", runErr)
	}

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
	if runErr != nil {
		log.Print("the run failed; not persisting a resume point")
		return
	}
	log.Printf("persist this resume point: %s", prod.TimestampForRecovery().Format(time.RFC3339))
}
