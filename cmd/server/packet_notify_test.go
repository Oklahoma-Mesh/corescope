package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/meshcore-analyzer/pgconn"
)

// With an hour-long tick, a packet can only reach the client in time through
// the commit notification.
func TestPollerBroadcastsOnCommit(t *testing.T) {
	dsn := testSchemaDSN(t)
	w, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	db, err := OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	roDSN, err := pgReadOnlyDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}

	hub := NewHub()
	client := &Client{send: make(chan []byte, 16)}
	hub.mu.Lock()
	hub.clients[client] = true
	hub.mu.Unlock()
	poller := NewPoller(db, hub, time.Hour)
	poller.notifyDSN = roDSN
	go poller.Start()
	t.Cleanup(poller.Stop)

	expect := func(hash string) {
		t.Helper()
		if _, err := w.Exec(`INSERT INTO transmissions (raw_hex, hash, first_seen, route_type, payload_type)
			VALUES ('EEFF', ?, '2026-10-24T10:00:00Z', 1, 4)`, hash); err != nil {
			t.Fatal(err)
		}
		deadline := time.After(5 * time.Second)
		for {
			select {
			case msg := <-client.send:
				var m struct {
					Type string
					Data struct{ Hash string }
				}
				if err := json.Unmarshal(msg, &m); err != nil {
					t.Fatal(err)
				}
				if m.Type == "packet" && m.Data.Hash == hash {
					return
				}
			case <-deadline:
				t.Fatalf("%s not broadcast within 5 s of commit", hash)
			}
		}
	}
	// The first may land before LISTEN is in place: the wakeup on connect
	// reads it. The second goes through a notification.
	expect("notifyhash000001")
	expect("notifyhash000002")
}

// A dropped listen connection is re-established, and reconnecting wakes the
// poller to read what was committed meanwhile.
func TestPacketListenerReconnects(t *testing.T) {
	dsn := testSchemaDSN(t)
	app := fmt.Sprintf("corescope-test-listen-%d", rand.Int63())
	listenDSN, err := pgconn.WithParam(dsn, "application_name", app)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })

	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go listenForPackets(ctx, listenDSN, wake)

	waitWake := func(what string) {
		t.Helper()
		select {
		case <-wake:
		case <-time.After(10 * time.Second):
			t.Fatalf("no wakeup: %s", what)
		}
	}
	waitWake("on connect")
	var killed bool
	if err := admin.QueryRow(`SELECT COALESCE(bool_or(pg_terminate_backend(pid)), false)
		FROM pg_stat_activity WHERE application_name = ?`, app).Scan(&killed); err != nil || !killed {
		t.Fatalf("terminating the listen connection: killed=%v err=%v", killed, err)
	}
	waitWake("on reconnect")
	// The channel is database-wide, so that wakeup could be another test's
	// insert: the new connection must exist too.
	var n int
	if err := admin.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE application_name = ?`, app).Scan(&n); err != nil || n != 1 {
		t.Fatalf("listen connections after reconnecting: %d (%v)", n, err)
	}
	if _, err := admin.Exec(`INSERT INTO transmissions (raw_hex, hash, first_seen) VALUES ('01', 'afterreconnect01', '2026-10-24T10:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	waitWake("on a commit after reconnecting")
}
