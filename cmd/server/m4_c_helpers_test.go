package main

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/meshcore-analyzer/pgconn"
)

// openTestDBWithWriter is setupTestDB plus a second writable connection to
// the same schema, playing the ingestor in tests that change the database
// under a running server.
func openTestDBWithWriter(t testing.TB) (*DB, *sql.DB) {
	t.Helper()
	dsn := testSchemaDSN(t)
	w, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return openTestDBAt(t, dsn), w
}

// seedRelayedTx writes one ADVERT transmission (id 1) heard once by obs1,
// whose observation resolved to relay: the shape the advert-evidence and
// rewrite-feed fixtures start from.
func seedRelayedTx(t testing.TB, w *sql.DB, relay string) {
	t.Helper()
	for _, s := range []string{
		`INSERT INTO observers (id, name, iata) VALUES ('obs1', 'Obs1', '')`,
		`INSERT INTO transmissions (id, raw_hex, hash, first_seen, route_type, payload_type, payload_version, decoded_json)
			VALUES (1, 'aa', 'relayed-tx-1', '2026-01-01T00:00:00Z', 0, 4, 1, '{}')`,
		`INSERT INTO observations (id, transmission_id, observer_idx, direction, snr, rssi, score, path_json, timestamp, raw_hex, resolved_path)
			SELECT 1, 1, idx, 'RX', -10, -80, 5, '[]', 0, '', '["` + relay + `"]' FROM observers WHERE id = 'obs1'`,
	} {
		if _, err := w.Exec(s); err != nil {
			t.Fatalf("seed: %v\nSQL: %s", err, s)
		}
	}
}

// explainPlan returns Postgres's EXPLAIN output for q as one string.
func explainPlan(t testing.TB, conn *sql.DB, q string, args ...interface{}) string {
	t.Helper()
	rows, err := conn.Query("EXPLAIN "+q, args...)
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
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(plan, "\n")
}
