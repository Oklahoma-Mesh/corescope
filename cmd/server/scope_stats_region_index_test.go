package main

import (
	"io"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/meshcore-analyzer/pgconn"
)

// /api/scope-stats took 2.6 s on average on a production instance (17.7 s
// max). Four of its five queries take 10-100 ms there; the per-region count
// took 2.5-2.9 s for every window, even 1h, because SQLite chose
// idx_tx_scope_name (scope_name > '') and walked every scoped transmission in
// the database (45 days of them), filtering by first_seen afterwards. The
// window is the selective condition, so the query must stay on
// idx_transmissions_first_seen.

// scopeStatsFixtureDB builds a database with the real schema (both indexes)
// holding numTx transmissions spread over 45 days, a quarter of them
// transport-scoped with a named region, as on the production instance.
func scopeStatsFixtureDB(tb testing.TB, numTx int) *DB {
	tb.Helper()
	log.SetOutput(io.Discard)
	tb.Cleanup(func() { log.SetOutput(os.Stderr) })
	dsn := testSchemaDSN(tb)
	rw, err := pgconn.Open(dsn)
	if err != nil {
		tb.Fatal(err)
	}
	defer rw.Close()
	// Row i is i steps of 45 days / numTx before now; every fourth row is
	// TRANSPORT_FLOOD with a named region, the rest FLOOD (unscoped by protocol).
	if _, err := rw.Exec(`INSERT INTO transmissions (raw_hex, hash, first_seen, route_type, payload_type, scope_name)
		SELECT 'aa', 'h' || lpad(i::text, 8, '0'),
			to_char(now() AT TIME ZONE 'UTC' - i * (interval '45 days' / ?), 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
			CASE WHEN i % 4 = 0 THEN 0 ELSE 1 END, 5,
			CASE WHEN i % 4 = 0 THEN (ARRAY['#be', '#be-van', '#be-ant', '#be-gnt', '#be-lge', '#nl', '#nl-ams', '#de'])[i % 8 + 1] END
		FROM generate_series(0, ? - 1) AS i`, numTx, numTx); err != nil {
		tb.Fatal(err)
	}
	if _, err := rw.Exec("ANALYZE transmissions"); err != nil { // autoanalyze would, given time
		tb.Fatal(err)
	}
	return openTestDBAt(tb, dsn)
}

func TestScopeStatsByRegion_UsesFirstSeenIndex(t *testing.T) {
	db := scopeStatsFixtureDB(t, 40000)
	since := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	rows, err := db.conn.Query("EXPLAIN "+scopeStatsByRegionQuery(db.dialect), since)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	got := strings.Join(plan, "\n")
	if !strings.Contains(got, "idx_transmissions_first_seen") || strings.Contains(got, "idx_tx_scope_name") || strings.Contains(got, "Seq Scan") {
		t.Fatalf("per-region scope count must search the window on idx_transmissions_first_seen, plan:\n%s", got)
	}
}

func TestScopeStatsByRegion_CountsMatchWindow(t *testing.T) {
	db := scopeStatsFixtureDB(t, 4000)
	resp, err := db.GetScopeStats("24h")
	if err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	var want int
	if err := db.conn.QueryRow(`SELECT COUNT(*) FROM transmissions WHERE route_type IN (0,3)
		AND scope_name IS NOT NULL AND scope_name != '' AND first_seen >= ?`, since).Scan(&want); err != nil {
		t.Fatal(err)
	}
	got := 0
	for _, rc := range resp.ByRegion {
		got += rc.Count
	}
	if got != want || want == 0 {
		t.Fatalf("byRegion sums to %d, window holds %d named-region transport transmissions", got, want)
	}
}

// BenchmarkGetScopeStats24h: the full /api/scope-stats query set for the 24h
// window on 300k transmissions over 45 days.
func BenchmarkGetScopeStats24h(b *testing.B) {
	db := scopeStatsFixtureDB(b, 300000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := db.GetScopeStats("24h"); err != nil {
			b.Fatal(err)
		}
	}
}
