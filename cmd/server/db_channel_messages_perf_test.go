package main

import (
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// TestGetChannelMessagesPerfLargeChannel asserts that fetching a small page
// (limit=50) from a channel with many observations does not scan the full
// observation set. Regression guard for issue #1225 where the query loaded
// every observation row for the channel and deduped/paginated in Go memory.
//
// Dataset: 1500 transmissions in #perf, each with 50 observations
// (75K obs total). Same shape as staging where #wardriving had ~5.7K tx
// and ~275K obs — fewer rows are enough to demonstrate that the broken
// impl (which loads/dedups every observation in Go) blows the budget,
// while keeping setup fast enough for slower CI runners.
//
// On the broken implementation this takes multiple seconds (>2s on dev,
// ~6–9s on GitHub-hosted CI). With SQL-level pagination over
// transmissions it must complete well under the 1.5s budget
// (~sub-100ms observed on dev).
func TestGetChannelMessagesPerfLargeChannel(t *testing.T) {
	if testing.Short() {
		t.Skip("perf test")
	}
	db := setupTestDB(t)
	defer db.Close()

	const numTx = 1500
	const obsPerTx = 50

	// One observer per observation of a packet: idx_observations_dedup
	// keeps one row per (packet, observer, path).
	if _, err := db.conn.Exec(`INSERT INTO observers (id, name, iata, last_seen, first_seen, packet_count)
		SELECT 'obs_perf' || o, 'PerfObs' || o, 'SJC', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 0
		FROM generate_series(1, ?::int) o`, obsPerTx); err != nil {
		t.Fatal(err)
	}

	tx, err := db.conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	txStmt, err := tx.Prepare(`INSERT INTO transmissions (raw_hex, hash, first_seen, route_type, payload_type, decoded_json, channel_hash)
		VALUES (?, ?, ?, 1, 5, ?, '#perf')`)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-24 * time.Hour)
	for i := 0; i < numTx; i++ {
		ts := base.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
		hash := fmt.Sprintf("perfhash%08d", i)
		body := fmt.Sprintf(`{"type":"CHAN","channel":"#perf","text":"Sender%d: msg %d","sender":"Sender%d"}`, i%10, i, i%10)
		if _, err := txStmt.Exec(fmt.Sprintf("%04X", i), hash, ts, body); err != nil {
			t.Fatal(err)
		}
	}
	// Observation o of packet i is heard at base + i*100 + o; i is the
	// hash's numeric suffix.
	if _, err := tx.Exec(`INSERT INTO observations (transmission_id, observer_idx, snr, rssi, path_json, timestamp)
		SELECT t.id, o + 1, 10.0, -90, '[]', ?::bigint + substr(t.hash, 9)::bigint * 100 + o
		FROM transmissions t CROSS JOIN generate_series(0, ?::int - 1) o
		WHERE t.channel_hash = '#perf'`, base.Unix(), obsPerTx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Planner statistics, as autovacuum keeps them on a live database.
	if _, err := db.conn.Exec(`ANALYZE transmissions, observations`); err != nil {
		t.Fatal(err)
	}

	// Warm-up call to amortize first-run prepare cost.
	if _, _, err := db.GetChannelMessages("#perf", 50, 0); err != nil {
		t.Fatal(err)
	}

	// Clear the results cache so the timed call below still measures the
	// real SQL path rather than a cache hit — this test's whole point is
	// catching a regression in that query.
	db.msgCacheMu.Lock()
	db.msgCache = nil
	db.msgCacheMu.Unlock()

	start := time.Now()
	msgs, total, err := db.GetChannelMessages("#perf", 50, 0)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if total != numTx {
		t.Errorf("total: got %d want %d", total, numTx)
	}
	if len(msgs) != 50 {
		t.Errorf("page size: got %d want 50", len(msgs))
	}
	const budget = 1500 * time.Millisecond
	if elapsed > budget {
		t.Fatalf("GetChannelMessages too slow for #1225: %v (budget %v) on %d tx × %d obs",
			elapsed, budget, numTx, obsPerTx)
	}

	// Postgres reads the whole observation set well inside that budget, so
	// also compare with doing so, which the #1225 implementation did before
	// its in-Go dedup: the page must cost a fraction of it.
	scan := readChannelObservations(t, db, "#perf")
	t.Logf("page %v, reading all %d observations %v", elapsed, numTx*obsPerTx, scan)
	if elapsed > scan/2 {
		t.Fatalf("GetChannelMessages took %v, reading every observation of the channel takes %v: is it scanning them (#1225)?",
			elapsed, scan)
	}
}

// readChannelObservations times reading every observation of a channel's
// messages with its transmission, as the pre-#1225 query did.
func readChannelObservations(t *testing.T, db *DB, channel string) time.Duration {
	t.Helper()
	start := time.Now()
	rows, err := db.conn.Query(`SELECT t.id, t.hash, t.first_seen, t.decoded_json, o.id, obs.id, obs.name, o.snr, o.rssi, o.path_json, o.timestamp
		FROM transmissions t
		JOIN observations o ON o.transmission_id = t.id
		LEFT JOIN observers obs ON obs.idx = o.observer_idx
		WHERE t.channel_hash = ? AND t.payload_type = 5
		ORDER BY t.first_seen DESC`, channel)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var txID, obsID, ts int64
		var hash, firstSeen, decoded, path string
		var observer, name sql.NullString
		var snr, rssi sql.NullFloat64
		if err := rows.Scan(&txID, &hash, &firstSeen, &decoded, &obsID, &observer, &name, &snr, &rssi, &path, &ts); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return time.Since(start)
}
