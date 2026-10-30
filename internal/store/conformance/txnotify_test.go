package conformance

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/meshcore-analyzer/store/txstore"
)

// The server reads new packets when NotifyChannel fires (its poll is only a
// fallback), so every insert into transmissions or observations must notify.
func TestTxInsertsNotify(t *testing.T) {
	eachTxBackend(t, func(t *testing.T, b backend, w *txstore.Writer) {
		ctx := context.Background()
		l, err := pgx.Connect(ctx, os.Getenv("CORESCOPE_TEST_PG_DSN"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close(ctx) })
		if _, err := l.Exec(ctx, "LISTEN "+txstore.NotifyChannel); err != nil {
			t.Fatal(err)
		}
		// The channel is database-wide: other tests' inserts may notify too,
		// so drain before each step and only require a notification after it.
		expect := func(what string, insert func() error) {
			t.Helper()
			for {
				c, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
				_, err := l.WaitForNotification(c)
				cancel()
				if err != nil {
					break
				}
			}
			if err := insert(); err != nil {
				t.Fatal(err)
			}
			c, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			n, err := l.WaitForNotification(c)
			if err != nil {
				t.Fatalf("%s: no notification: %v", what, err)
			}
			if n.Channel != txstore.NotifyChannel || n.Payload != "" {
				t.Fatalf("%s: got %q %q", what, n.Channel, n.Payload)
			}
		}
		var id int64
		expect("transmission", func() (err error) {
			id, err = w.Insert(txstore.Tx{RawHex: "01", Hash: "aa", FirstSeen: "2026-10-24T01:00:00Z", PayloadType: 4, DecodedJSON: "{}"})
			return err
		})
		expect("observation", func() error {
			_, err := w.InsertObservation(txstore.Obs{TxID: id, PathJSON: "[]", Timestamp: 1_800_000_000})
			return err
		})
	})
}
