package main

import (
	"context"
	"os"
	"testing"
	"time"
)

// newPostgresTestStore is newTestStore on a fresh schema of
// CORESCOPE_TEST_PG_DSN; it skips without the variable.
func newPostgresTestStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("CORESCOPE_TEST_PG_DSN not set")
	}
	return openPostgresParityStore(t, dsn)
}

// The hop index on Postgres (D19): backfill, triggers, trim and removal keep
// the same invariant as on SQLite (checkHopIndex).
func TestHopIndexPostgres_BackfillTriggersTrim(t *testing.T) {
	fastHopBackfill(t, 3600) // the trim walks two days
	now := time.Now().Unix()
	s := seedLegacy(t, newPostgresTestStore(t), 14,
		ob{`["AA","BB"]`, now - 1000},
		ob{`["BB"]`, now - 800},
		ob{`not json`, now - 600},
		ob{`["cc","AA"]`, now - 400},
		ob{`["OLD"]`, now - 17*day},
	)
	if err := s.backfillObservationHops(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := hopRows(s); n != 5 {
		t.Fatalf("hop rows = %d, want 5", n)
	}
	assertNear(t, "coverage", hopCoverage(s), now-14*day)
	checkHopIndex(t, s)

	// The triggers keep new, rewritten and deleted rows in step.
	insertObs(t, s, ob{`["dd","EE","dd"]`, now - 10})
	if _, err := s.db.Exec(`UPDATE observations SET path_json = '["FF"]' WHERE path_json = '["BB"]'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DELETE FROM observations WHERE path_json = '["AA","BB"]'`); err != nil {
		t.Fatal(err)
	}
	checkHopIndex(t, s)

	// Lowering the window trims the rows below it and raises the mark.
	insertObs(t, s, ob{`["GG"]`, now - 3*day})
	restart(t, s, 1)
	assertNear(t, "coverage after trim", hopCoverage(s), now-day)
	checkHopIndex(t, s)

	if _, err := s.db.Exec(`DELETE FROM observations`); err != nil {
		t.Fatal(err)
	}
	if n := hopRows(s); n != 0 {
		t.Fatalf("%d hop rows left after deleting every observation", n)
	}
}

func TestHopIndexPostgres_OffRemovesEverything(t *testing.T) {
	s := seedLegacy(t, newPostgresTestStore(t), 7, ob{`["AA"]`, time.Now().Unix()})
	if err := s.ConfigureObservationHops(0); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := s.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM pg_class WHERE relnamespace = current_schema()::regnamespace AND relname LIKE 'observation_hops%')
		+ (SELECT COUNT(*) FROM pg_trigger WHERE tgname LIKE 'trg_observation_hops%')
		+ (SELECT COUNT(*) FROM pg_proc WHERE pronamespace = current_schema()::regnamespace AND proname LIKE 'observation_hops%')`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d hop index objects left with the index off", left)
	}
	insertObs(t, s, ob{`["BB"]`, time.Now().Unix()})
}
