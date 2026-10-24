package main

import (
	"context"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/meshcore-analyzer/store/txstore"
)

// The ingestor's inserts notify txstore.NotifyChannel (a trigger in the
// schema). listenForPackets keeps one connection listening on it and wakes the
// poller on every notification, so a new packet reaches WebSocket clients as
// soon as it is committed instead of on the next poll tick. The tick stays:
// while the connection is down the feed falls back to polling, and this
// reconnects with backoff.

const (
	notifyRetryMin = time.Second
	notifyRetryMax = 30 * time.Second
)

// listenForPackets runs until ctx is cancelled. dsn should be read-only
// (LISTEN needs no write access).
func listenForPackets(ctx context.Context, dsn string, wake chan<- struct{}) {
	retry := notifyRetryMin
	for {
		err := listenOnce(ctx, dsn, wake, func() { retry = notifyRetryMin })
		if ctx.Err() != nil {
			return
		}
		log.Printf("[notify] listen connection lost (%v); polling only, retrying in %v", err, retry)
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
		if retry *= 2; retry > notifyRetryMax {
			retry = notifyRetryMax
		}
	}
}

// listenOnce listens on one connection until it fails. connected runs once
// LISTEN is in place.
func listenOnce(ctx context.Context, dsn string, wake chan<- struct{}, connected func()) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+txstore.NotifyChannel); err != nil {
		return err
	}
	connected()
	log.Printf("[notify] listening on %s: new packets are broadcast on commit", txstore.NotifyChannel)
	// Packets committed while no one was listening are read now, not on the
	// next tick.
	poke(wake)
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return err
		}
		poke(wake)
	}
}

// poke wakes the poller without blocking. wake holds one pending wakeup, so
// notifications arriving during a poll fold into the next one.
func poke(wake chan<- struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}
