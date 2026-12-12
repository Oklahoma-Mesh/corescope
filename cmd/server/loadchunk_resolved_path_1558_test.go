package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// createTestDBWithRelays creates a fixture DB containing numTx old
// transmissions (48h ago, outside any default hot window), each observed over
// the given repeaters. It returns the database's DSN (other fixtures build on
// it).
func createTestDBWithRelays(t *testing.T, numTx int, relayPubkeys []string) string {
	t.Helper()
	f := newFixtureDB(t)
	f.observer(t, 1, "obs1", "Obs1", "")

	hops := make([]string, len(relayPubkeys))
	for i, pk := range relayPubkeys {
		f.exec(t, `INSERT INTO nodes (public_key, name, role) VALUES (?, ?, 'repeater')`, pk, fmt.Sprintf("Relay %d", i))
		hops[i] = strings.ToUpper(pk[:4])
	}
	pathJSON, err := json.Marshal(hops)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	f.fill(t, func(w *fixtureWriter) {
		for i := 0; i < numTx; i++ {
			at := now.Add(-48 * time.Hour).Add(time.Duration(i) * time.Second)
			w.tx(fixtureTx{ID: i + 1, RawHex: "aa", Hash: fmt.Sprintf("hash1558_%d", i), FirstSeen: at.Format(time.RFC3339),
				PayloadType: 4, PayloadVersion: 1, Decoded: `{}`})
			w.obs(fixtureObs{TxID: i + 1, Observer: 1, Direction: "RX", SNR: -10, RSSI: -80, Score: 5, Path: string(pathJSON),
				Timestamp: at.Unix()})
		}
	})
	return f.dsn
}

// Issue #1558: loadChunk must index the relay hops of the transmissions it
// backfills as Load does. Without it the per-node stats collapse after a
// restart for any node that appears as a relay rather than as an endpoint.
func TestLoadChunk_IndexesRelayHops_Issue1558(t *testing.T) {
	// Neither relay is an endpoint pubkey in decoded_json.
	relayPK1 := "1111111111111111111111111111111111111111111111111111111111111111"
	relayPK2 := "2222222222222222222222222222222222222222222222222222222222222222"

	db := openTestDBAt(t, createTestDBWithRelays(t, 3, []string{relayPK1, relayPK2}))

	store := NewPacketStore(db, &PacketStoreConfig{
		RetentionHours:  72,
		HotStartupHours: 1, // initial Load should NOT pick up 48h-old fixture rows
	})
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	// Confirm the fixture rows are outside the hot window — Load() must
	// not have already populated byNode for the relay pubkeys; otherwise
	// the test would not actually be exercising loadChunk.
	if len(store.byNode[relayPK1]) != 0 {
		t.Fatalf("setup: Load() unexpectedly picked up 48h-old rows; "+
			"byNode[relayPK1]=%d entries (expected 0)", len(store.byNode[relayPK1]))
	}

	// Trigger background backfill of the 48h-old window via loadChunk —
	// this is the code path under test.
	chunkStart := time.Now().UTC().Add(-72 * time.Hour)
	chunkEnd := time.Now().UTC().Add(-1 * time.Hour)
	if err := store.loadChunk(chunkStart, chunkEnd); err != nil {
		t.Fatalf("loadChunk failed: %v", err)
	}

	// Sanity: loadChunk did merge the transmissions into the slice.
	if len(store.packets) != 3 {
		t.Fatalf("loadChunk should have merged 3 transmissions; got %d", len(store.packets))
	}

	for _, relayPK := range []string{relayPK1, relayPK2} {
		got := len(store.byNode[relayPK])
		if got != 3 {
			t.Errorf("byNode[%s]: got %d transmissions, want 3 — "+
				"loadChunk dropped the relay hops "+
				"(issue #1558)",
				relayPK, got)
		}
	}
}
