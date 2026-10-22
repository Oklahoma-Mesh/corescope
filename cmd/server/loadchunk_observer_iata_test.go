package main

import (
	"testing"
	"time"
)

// The background loader (loadChunk) fills in days 2-7 of the retention
// window after the hot startup window. Its query left out the observer's
// IATA code, so packets older than the hot window lost observer_iata in the
// packets API and the iata filter (#1188), while Load and ingest kept it.
func TestLoadChunkKeepsObserverIATA(t *testing.T) {
	f := createTestDBAt(t, 20)
	f.exec(t, `UPDATE observers SET iata = 'SJC' WHERE id = 'obs1'`)
	db := f.open(t)
	store := NewPacketStore(db, &PacketStoreConfig{})
	from := time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)
	if err := store.loadChunk(from, from.Add(72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	if len(store.packets) == 0 {
		t.Fatal("loadChunk loaded nothing")
	}
	for _, tx := range store.packets {
		for _, o := range tx.Observations {
			if o.ObserverIATA != "SJC" {
				t.Fatalf("tx %d: observation IATA = %q, want SJC", tx.ID, o.ObserverIATA)
			}
		}
		if tx.ObserverIATA != "SJC" {
			t.Fatalf("tx %d: IATA = %q, want SJC", tx.ID, tx.ObserverIATA)
		}
	}
}
