package main

import (
	"fmt"
	"testing"
	"time"
)

// createTestDB creates a test database with N transmissions (1 obs each).
func createTestDB(t *testing.T, numTx int) *fixtureDB {
	t.Helper()
	return createTestDBAt(t, numTx)
}

// loadStore creates a PacketStore from a test DB with given maxMemoryMB.
func loadStore(t *testing.T, f *fixtureDB, maxMemMB int) *PacketStore {
	t.Helper()
	db := f.open(t)
	cfg := &PacketStoreConfig{MaxMemoryMB: maxMemMB}
	store := NewPacketStore(db, cfg)
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestBoundedLoad_LimitedMemory(t *testing.T) {
	f := createTestDB(t, 5000)

	// Use 1MB budget — should load far fewer than 5000 packets
	store := loadStore(t, f, 1)

	loaded := len(store.packets)
	if loaded >= 5000 {
		t.Errorf("expected bounded load to limit packets, got %d/5000", loaded)
	}
	if loaded < 1000 {
		t.Errorf("expected at least 1000 packets (minimum), got %d", loaded)
	}
	t.Logf("Loaded %d/5000 packets with 1MB budget", loaded)
}

func TestBoundedLoad_NewestFirst(t *testing.T) {
	f := createTestDB(t, 5000)

	store := loadStore(t, f, 1)

	loaded := len(store.packets)
	if loaded >= 5000 {
		t.Skip("all packets loaded, can't verify newest-first")
	}

	// The newest packet in DB has first_seen based on minute 5000.
	// The loaded packets should be the newest ones.
	// Last packet in store (sorted ASC) should be the newest in DB.
	last := store.packets[loaded-1]
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newestExpected := base.Add(5000 * time.Minute).Format(time.RFC3339)
	if last.FirstSeen != newestExpected {
		t.Errorf("expected last packet to be newest (%s), got %s", newestExpected, last.FirstSeen)
	}

	// First packet should NOT be the oldest in the DB (minute 1)
	first := store.packets[0]
	oldestAll := base.Add(1 * time.Minute).Format(time.RFC3339)
	if first.FirstSeen == oldestAll {
		t.Errorf("first loaded packet should not be the absolute oldest when bounded")
	}
}

func TestBoundedLoad_OldestLoadedSet(t *testing.T) {
	f := createTestDB(t, 5000)

	store := loadStore(t, f, 1)

	if store.oldestLoaded == "" {
		t.Fatal("oldestLoaded should be set after bounded load")
	}
	if len(store.packets) > 0 && store.oldestLoaded != store.packets[0].FirstSeen {
		t.Errorf("oldestLoaded (%s) should match first packet (%s)", store.oldestLoaded, store.packets[0].FirstSeen)
	}
	t.Logf("oldestLoaded = %s", store.oldestLoaded)
}

func TestBoundedLoad_UnlimitedWithZero(t *testing.T) {
	f := createTestDB(t, 200)

	store := loadStore(t, f, 0)

	if len(store.packets) != 200 {
		t.Errorf("expected all 200 packets with maxMemoryMB=0, got %d", len(store.packets))
	}
}

func TestBoundedLoad_AscendingOrder(t *testing.T) {
	f := createTestDB(t, 3000)

	store := loadStore(t, f, 1)

	// Verify packets are in ascending first_seen order
	for i := 1; i < len(store.packets); i++ {
		if store.packets[i].FirstSeen < store.packets[i-1].FirstSeen {
			t.Fatalf("packets not in ascending order at index %d: %s < %s",
				i, store.packets[i].FirstSeen, store.packets[i-1].FirstSeen)
		}
	}
}

// loadStoreWithRetention creates a PacketStore with retentionHours set.
func loadStoreWithRetention(t *testing.T, f *fixtureDB, retentionHours float64) *PacketStore {
	t.Helper()
	db := f.open(t)
	cfg := &PacketStoreConfig{RetentionHours: retentionHours}
	store := NewPacketStore(db, cfg)
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	return store
}

// createTestDBWithAgedPackets inserts numRecent packets with timestamps within
// the last hour and numOld packets with timestamps 48 hours ago, all heard
// by observer obs1.
func createTestDBWithAgedPackets(t *testing.T, numRecent, numOld int) *fixtureDB {
	t.Helper()
	f := newFixtureDB(t)
	f.observer(t, 1, "obs1", "Obs1", "")

	now := time.Now().UTC()
	f.fill(t, func(w *fixtureWriter) {
		id := 1
		add := func(hash string, rawHex string, at time.Time) {
			w.tx(fixtureTx{ID: id, RawHex: rawHex, Hash: hash, FirstSeen: at.Format(time.RFC3339), PayloadType: 4, PayloadVersion: 1, Decoded: `{}`})
			w.obs(fixtureObs{TxID: id, Observer: 1, Direction: "RX", SNR: -10, RSSI: -80, Score: 5, Path: `[]`, Timestamp: at.Unix()})
			id++
		}
		// Old packets (48 hours ago)
		for i := 0; i < numOld; i++ {
			add(fmt.Sprintf("old%d", i), "aa", now.Add(-48*time.Hour).Add(time.Duration(i)*time.Second))
		}
		// Recent packets (within last hour)
		for i := 0; i < numRecent; i++ {
			add(fmt.Sprintf("new%d", i), "bb", now.Add(-30*time.Minute).Add(time.Duration(i)*time.Second))
		}
	})
	return f
}

func TestRetentionLoad_OnlyLoadsRecentPackets(t *testing.T) {
	f := createTestDBWithAgedPackets(t, 50, 100)

	// retention = 2 hours — should load only the 50 recent packets, not the 100 old ones
	store := loadStoreWithRetention(t, f, 2)

	if len(store.packets) != 50 {
		t.Errorf("expected 50 recent packets, got %d (old packets should be excluded by retentionHours)", len(store.packets))
	}
}

func TestRetentionLoad_ZeroRetentionLoadsAll(t *testing.T) {
	f := createTestDBWithAgedPackets(t, 50, 100)

	// retention = 0 (unlimited) — should load all 150 packets
	store := loadStoreWithRetention(t, f, 0)

	if len(store.packets) != 150 {
		t.Errorf("expected all 150 packets with retentionHours=0, got %d", len(store.packets))
	}
}

func TestEstimateStoreTxBytesTypical(t *testing.T) {
	est := estimateStoreTxBytesTypical(10)
	if est < 1000 {
		t.Errorf("typical estimate too low: %d", est)
	}
	// Should be roughly proportional to observation count
	est1 := estimateStoreTxBytesTypical(1)
	est20 := estimateStoreTxBytesTypical(20)
	if est20 <= est1 {
		t.Errorf("estimate should grow with observations: 1obs=%d, 20obs=%d", est1, est20)
	}
	t.Logf("Typical estimate: 1obs=%d, 10obs=%d, 20obs=%d bytes", est1, est, est20)
}

func benchmarkLoad(b *testing.B, f *fixtureDB, maxMemMB int) {
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		db := f.open(b)
		store := NewPacketStore(db, &PacketStoreConfig{MaxMemoryMB: maxMemMB})
		store.Load()
		db.Close()
	}
}

func BenchmarkLoad_Bounded(b *testing.B) {
	benchmarkLoad(b, createTestDBAt(b, 5000), 1)
}

func BenchmarkLoad_Unlimited(b *testing.B) {
	benchmarkLoad(b, createTestDBAt(b, 5000), 0)
}

// BenchmarkLoad_30K_Bounded benchmarks bounded Load() with 30K transmissions
// and realistic observation counts (1–5 per transmission).
func BenchmarkLoad_30K_Bounded(b *testing.B) {
	benchmarkLoad(b, createTestDBWithObs(b, 30000), 50)
}

// BenchmarkLoad_30K_Unlimited benchmarks unlimited Load() with 30K transmissions
// and realistic observation counts (1–5 per transmission).
func BenchmarkLoad_30K_Unlimited(b *testing.B) {
	benchmarkLoad(b, createTestDBWithObs(b, 30000), 0)
}

// createTestDBAt creates a test database with numTx ADVERT transmissions one
// minute apart from 2026-01-01, each heard once by observer obs1 (no IATA).
func createTestDBAt(tb testing.TB, numTx int) *fixtureDB {
	tb.Helper()
	f := newFixtureDB(tb)
	f.observer(tb, 1, "obs1", "Obs1", "")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.fill(tb, func(w *fixtureWriter) {
		for i := 1; i <= numTx; i++ {
			at := base.Add(time.Duration(i) * time.Minute)
			w.tx(fixtureTx{ID: i, RawHex: "aabb", Hash: fmt.Sprintf("h%04d", i), FirstSeen: at.Format(time.RFC3339),
				PayloadType: 4, PayloadVersion: 1, Decoded: fmt.Sprintf(`{"pubKey":"pk%04d"}`, i)})
			w.obs(fixtureObs{TxID: i, Observer: 1, Direction: "RX", SNR: -10, RSSI: -80, Score: 5, Path: `["aa","bb"]`, Timestamp: at.Unix()})
		}
	})
	return f
}

// createTestDBWithObs creates a test DB with realistic observation counts (1–5 per tx).
func createTestDBWithObs(tb testing.TB, numTx int) *fixtureDB {
	tb.Helper()
	f := newFixtureDB(tb)
	for j, name := range []string{"Alpha", "Bravo", "Charlie", "Delta", "Echo"} {
		f.observer(tb, j+1, fmt.Sprintf("obs%d", j+1), name, "")
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.fill(tb, func(w *fixtureWriter) {
		for i := 1; i <= numTx; i++ {
			at := base.Add(time.Duration(i) * time.Minute)
			w.tx(fixtureTx{ID: i, RawHex: "aabb", Hash: fmt.Sprintf("h%06d", i), FirstSeen: at.Format(time.RFC3339),
				PayloadType: 4, PayloadVersion: 1, Decoded: fmt.Sprintf(`{"pubKey":"pk%06d"}`, i)})
			nObs := (i % 5) + 1 // 1–5 observations per transmission
			for j := 0; j < nObs; j++ {
				w.obs(fixtureObs{TxID: i, Observer: j + 1, Direction: "RX", SNR: -5.0 + float64(j)*2.5, RSSI: -90.0 + float64(j)*5.0,
					Score: 5 - j, Path: `["aa","bb"]`, Timestamp: at.Unix()})
			}
		}
	})
	return f
}
