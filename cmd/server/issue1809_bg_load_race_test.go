package main

// Test for issue #1809 — background load fails almost immediately because
// `loadBackgroundChunks` is spawned at FirstChunkReady (chunk #1 merged)
// while `LoadChunked` is still merging the remainder of the hot window.
// At that moment `s.oldestLoaded` is still "" (only set at the end of
// LoadChunked), so the bg loader sees empty oldest → breaks immediately →
// coverage = 0 → `backgroundLoadFailed=true`.
//
// The fix extracts a `RunStartupLoad` helper that runs LoadChunked first
// and only then spawns the background loader. This test calls the helper
// directly and asserts the post-load state.
//
// PR #1811 round-1 fixture rewrite (B1 — tautology trap): the original
// fixture put all 100 rows inside the 1h hot window, so LoadChunked alone
// produced coverage=1.0 and the test passed even if loadBackgroundChunks
// was a no-op. We now spread rows across 14 days with hotStartupHours=24,
// so a no-op bg loader leaves a deliberately incomplete store and the
// assertions fail. The original red-commit assertions
// (oldestLoaded != "", !backgroundLoadFailed, backgroundLoadDone) are
// kept intact; we add the coverage assertions on top.

import (
	"fmt"
	"testing"
	"time"
)

// Test1809_StartupLoad_BgLoaderSeesOldestLoaded confirms that after
// RunStartupLoad returns, oldestLoaded is set and backgroundLoadFailed
// is false. The pre-fix code (spawn bg loader at FirstChunkReady)
// produces backgroundLoadFailed=true deterministically because the bg
// loader reads oldestLoaded="" and bails.
func Test1809_StartupLoad_BgLoaderSeesOldestLoaded(t *testing.T) {
	nowSec := time.Now().UTC().Unix()
	// Seed 100 rows spread over 14 days with last_seen also spread, so
	// hotStartupHours=24 picks up only ~24/(14*24) ≈ 7 rows in the hot
	// window. The remaining ~93 rows MUST be loaded by the background
	// loader; if it is a no-op the post-load len(packets) and
	// oldestLoaded will betray the regression.
	const totalRows = 100
	const spanDays = 14
	f := createTestDBSpreadOverDays(t, totalRows, spanDays, nowSec)

	db := f.open(t)

	store := NewPacketStore(db, &PacketStoreConfig{
		RetentionHours:  float64(spanDays * 24), // cover the full seed span
		HotStartupHours: 24,                     // hot window = 1 day
	})

	if err := store.RunStartupLoad(500); err != nil {
		t.Fatalf("RunStartupLoad: %v", err)
	}

	// --- original red-commit assertions: KEEP INTACT ---
	if store.oldestLoaded == "" {
		t.Fatalf("oldestLoaded is empty after RunStartupLoad; bg loader would bail")
	}
	if store.backgroundLoadFailed.Load() {
		t.Fatalf("backgroundLoadFailed=true after RunStartupLoad; "+
			"bg loader fired before LoadChunked set oldestLoaded "+
			"(error=%q, loaded=%d, oldest=%q)",
			store.BackgroundLoadError(), len(store.packets), store.oldestLoaded)
	}
	if !store.backgroundLoadDone.Load() {
		t.Fatalf("backgroundLoadDone=false after RunStartupLoad; expected true on success")
	}

	// --- B1 anti-tautology assertions: bg loader actually did work ---

	// Bound the rows the hot window alone could have loaded. The seeder
	// places rows evenly across spanDays so the hot window (24h) catches
	// at most ~totalRows/spanDays + a small fudge for boundary edge.
	hotOnlyMax := (totalRows/spanDays)*2 + 5
	if len(store.packets) <= hotOnlyMax {
		t.Fatalf("len(packets)=%d after RunStartupLoad — bg loader appears to be a no-op "+
			"(hot window alone caps at ~%d rows for %d rows spread over %d days). "+
			"Coverage = backgroundLoadDone may have flipped without bg work.",
			len(store.packets), hotOnlyMax, totalRows, spanDays)
	}

	// oldestLoaded must be older than the hot cutoff after the bg loader
	// has retreated through the retention window. Pre-fix it would equal
	// the hot cutoff (or empty), proving bg loader never advanced.
	oldest, err := time.Parse(time.RFC3339, store.oldestLoaded)
	if err != nil {
		t.Fatalf("oldestLoaded=%q is not RFC3339: %v", store.oldestLoaded, err)
	}
	hotCutoff := time.Unix(nowSec, 0).UTC().Add(-24 * time.Hour)
	// Allow a small margin since the bg loader chunks daily; oldest
	// should be at least one full day before the hot cutoff.
	if !oldest.Before(hotCutoff.Add(-12 * time.Hour)) {
		t.Fatalf("oldestLoaded=%s is not materially older than hot cutoff %s — "+
			"bg loader did not advance through the retention window",
			oldest.Format(time.RFC3339), hotCutoff.Format(time.RFC3339))
	}
}

// createTestDBSpreadOverDays seeds a DB with rows whose first_seen +
// last_seen are evenly spread across `spanDays` ending at `nowSec`.
//
// Implemented in terms of seedTestDBRows (adv #2 DRY).
func createTestDBSpreadOverDays(t *testing.T, numTx, spanDays int, nowSec int64) *fixtureDB {
	t.Helper()
	spanSeconds := int64(spanDays) * 86400
	return seedTestDBRows(t, numTx, 1, func(i int) (firstSeenStr string, lastSeenUnix int64) {
		ago := spanSeconds * int64(numTx-i) / int64(numTx) // newest at i==numTx → 0s ago
		u := nowSec - ago
		return time.Unix(u, 0).UTC().Format(time.RFC3339), u
	})
}

// seedTestDBRows populates `numTx` transmissions with `obsPerTx`
// observations each, heard by distinct observers one minute apart ending
// at the row's last_seen. rowTimes(i) returns the (first_seen string,
// last_seen unix) for transmission #i (1-indexed).
//
// adv #2 (PR #1811): the prior code duplicated the fixture between
// createTestDBWithLastSeen and createTestDBSpreadOverDays. This helper
// is the single source of truth.
func seedTestDBRows(t *testing.T, numTx, obsPerTx int, rowTimes func(i int) (string, int64)) *fixtureDB {
	t.Helper()
	f := newFixtureDB(t)
	for j := 1; j <= obsPerTx; j++ {
		f.observer(t, j, fmt.Sprintf("obs%d", j), fmt.Sprintf("Obs%d", j), "")
	}
	f.fill(t, func(w *fixtureWriter) {
		for i := 1; i <= numTx; i++ {
			firstSeenStr, lastSeenUnix := rowTimes(i)
			w.tx(fixtureTx{ID: i, RawHex: "aabb", Hash: fmt.Sprintf("h%06d", i), FirstSeen: firstSeenStr,
				PayloadType: 4, PayloadVersion: 1, Decoded: "{}", LastSeen: lastSeenUnix})
			for j := 0; j < obsPerTx; j++ {
				w.obs(fixtureObs{TxID: i, Observer: j + 1, Direction: "RX", SNR: -10, RSSI: -80, Score: 5, Path: "[]",
					Timestamp: lastSeenUnix - int64(j)*60})
			}
		}
	})
	return f
}
