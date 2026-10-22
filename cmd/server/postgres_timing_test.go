package main

import (
	"os"
	"testing"
	"time"
)

// TestPostgresStartupLoadTiming measures the server's startup load (the
// persisted neighbour graph, then LoadChunked) on the production copy in
// each database, three times each, and logs the times (D14). It asserts
// nothing about speed: the numbers go into docs/postgres-migration.md.
// Needs CORESCOPE_REHEARSAL_DB, CORESCOPE_TEST_PG_DSN and CORESCOPE_TIMINGS=1.
func TestPostgresStartupLoadTiming(t *testing.T) {
	if os.Getenv("CORESCOPE_TIMINGS") == "" {
		t.Skip("CORESCOPE_TIMINGS not set")
	}
	lite, pg := openParityPair(t)
	for _, side := range []struct {
		name string
		db   *DB
	}{{"sqlite", lite}, {"postgres", pg}} {
		var times []time.Duration
		for i := 0; i < 3; i++ {
			st := NewPacketStore(side.db, nil)
			start := time.Now()
			st.graph.Store(loadNeighborEdgesFromDB(side.db.conn))
			if err := st.LoadChunked(10000); err != nil {
				t.Fatal(err)
			}
			times = append(times, time.Since(start).Round(time.Millisecond))
		}
		t.Logf("%-8s startup load: %v", side.name, times)
	}
}
