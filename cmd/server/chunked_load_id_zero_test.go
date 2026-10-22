package main

// Regression for PR #1596 / issue #1486 e2e: LoadChunked uses
// `cursorID = 0` with a `t2.id > cursorID` predicate, which silently
// excludes any transmission with id=0. The e2e seed for #1486 inserts
// the grouped-packet row with id=0 (so it sorts LAST in the default
// packets view), and the page deep-links to /packets?hash=<seed>.
// With the chunked loader skipping id=0, the in-memory store never
// learns about the row; QueryGroupedPackets returns 0; the page
// renders no `tr[data-hash]` and the e2e times out at 12s.
//
// Legacy Load() walked all transmissions unconditionally (no id
// cursor) and therefore included id=0. Restoring that semantic — by
// using a non-existent sentinel (-1) on the first iteration, or by
// switching the predicate to `>=` for the initial pass — fixes the
// regression.
//
// This test inserts a transmission with id=0 plus a handful of
// id>=1 transmissions and asserts that LoadChunked loads the id=0
// row into s.byHash.

import (
	"fmt"
	"testing"
	"time"
)

func createTestDBWithIDZero(tb testing.TB, extraTx int) *fixtureDB {
	tb.Helper()
	f := newFixtureDB(tb)
	f.observer(tb, 1, "obs1", "Obs1", "")
	now := time.Now().UTC().Truncate(time.Second)
	f.fill(tb, func(w *fixtureWriter) {
		// id=0: the #1486-style seed row, within retention window.
		w.tx(fixtureTx{ID: 0, RawHex: "1500", Hash: "fae0c9e6d357a814", FirstSeen: now.Add(-1 * time.Minute).Format(time.RFC3339),
			RouteType: 1, PayloadType: 5, Decoded: `{"type":"CHAN"}`})
		w.obs(fixtureObs{TxID: 0, Observer: 1, Direction: "rx", SNR: 5, RSSI: -95, Path: `["AA"]`, Timestamp: now.Add(-1 * time.Minute).Unix()})

		for i := 1; i <= extraTx; i++ {
			at := now.Add(-time.Duration(i+1) * time.Minute)
			w.tx(fixtureTx{ID: i, RawHex: "aabb", Hash: fmt.Sprintf("h%04d", i), FirstSeen: at.Format(time.RFC3339),
				PayloadType: 4, PayloadVersion: 1, Decoded: fmt.Sprintf(`{"pubKey":"pk%04d"}`, i)})
			w.obs(fixtureObs{TxID: i, Observer: 1, Direction: "rx", SNR: -10, RSSI: -80, Score: 5, Path: `["aa","bb"]`, Timestamp: at.Unix()})
		}
	})
	return f
}

// TestLoadChunked_IncludesIDZero: LoadChunked must load transmissions
// with id=0. The legacy Load() (since-replaced by LoadChunked) walked
// transmissions unconditionally; LoadChunked uses an id-cursor that
// starts at 0 with a strict `t2.id > cursorID` predicate, so id=0
// rows are silently dropped. This breaks the #1486 e2e fixture seed
// which uses id=0 to sort the grouped row last in the default view.
func TestLoadChunked_IncludesIDZero(t *testing.T) {
	db := createTestDBWithIDZero(t, 10).open(t)
	cfg := &PacketStoreConfig{}
	store := NewPacketStore(db, cfg)

	if err := store.LoadChunked(5); err != nil {
		t.Fatalf("LoadChunked: %v", err)
	}

	if _, ok := store.byHash["fae0c9e6d357a814"]; !ok {
		t.Fatalf("LoadChunked dropped the id=0 transmission: "+
			"byHash[fae0c9e6d357a814] missing; loaded %d packets total "+
			"(id-cursor starts at 0 with strict `t2.id > cursorID`, "+
			"so id=0 is excluded — this is the #1486 e2e regression)",
			len(store.packets))
	}
}
