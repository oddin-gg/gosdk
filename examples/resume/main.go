// resume restores a persisted resume point and falls back to a full
// snapshot when it is older than the producer's recovery window.
//
// Env: TOKEN (required), PRODUCER_ID (required), RESUME_FROM (RFC 3339, the
// value saved from Producer.TimestampForRecovery on the last run).
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"strconv"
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
}
