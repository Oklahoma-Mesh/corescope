package main

import (
	"database/sql"
	"testing"

	"github.com/meshcore-analyzer/pgconn"
)

// The loader tests fill an analyzer schema before the server opens it, the
// way the ingestor leaves it: observations name their observer by
// observers.idx, carry unix-second timestamps, and each transmission's
// last_seen is its latest observation's time.

// fixtureDB is a fresh analyzer schema (testSchemaDSN) with a writable
// connection to fill it. open gives the server's *DB on it; a test may open
// it more than once (a restart).
type fixtureDB struct {
	dsn string
	w   *sql.DB
}

func newFixtureDB(tb testing.TB) *fixtureDB {
	tb.Helper()
	dsn := testSchemaDSN(tb)
	w, err := pgconn.Open(dsn)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { w.Close() })
	return &fixtureDB{dsn: dsn, w: w}
}

func (f *fixtureDB) open(tb testing.TB) *DB {
	tb.Helper()
	return openTestDBAt(tb, f.dsn)
}

func (f *fixtureDB) exec(tb testing.TB, q string, args ...interface{}) {
	tb.Helper()
	if _, err := f.w.Exec(q, args...); err != nil {
		tb.Fatalf("fixture: %v\nSQL: %s", err, q)
	}
}

// observer adds an observer under the given idx (what observations.observer_idx
// points at).
func (f *fixtureDB) observer(tb testing.TB, idx int, id, name, iata string) {
	tb.Helper()
	f.exec(tb, `INSERT INTO observers (idx, id, name, iata) VALUES (?, ?, ?, NULLIF(?, ''))`, idx, id, name, iata)
}

// fixtureTx is a transmissions row. LastSeen 0 means the latest observation's
// timestamp, as the ingestor keeps it.
type fixtureTx struct {
	ID                                     int
	RawHex, Hash, FirstSeen                string
	RouteType, PayloadType, PayloadVersion int
	Decoded                                string
	LastSeen                               int64
}

// fixtureObs is an observations row; empty RawHex and ResolvedPath are NULL.
type fixtureObs struct {
	TxID, Observer       int
	Direction            string
	SNR, RSSI            float64
	Score                int
	Path                 string
	Timestamp            int64
	RawHex, ResolvedPath string
}

type fixtureWriter struct {
	tb          testing.TB
	insTx, insO *sql.Stmt
}

func (w *fixtureWriter) tx(r fixtureTx) {
	w.tb.Helper()
	if _, err := w.insTx.Exec(r.ID, r.RawHex, r.Hash, r.FirstSeen, r.RouteType, r.PayloadType, r.PayloadVersion, r.Decoded, r.LastSeen); err != nil {
		w.tb.Fatalf("fixture transmission %d: %v", r.ID, err)
	}
}

func (w *fixtureWriter) obs(o fixtureObs) {
	w.tb.Helper()
	if _, err := w.insO.Exec(o.TxID, o.Observer, o.Direction, o.SNR, o.RSSI, o.Score, o.Path, o.Timestamp, o.RawHex, o.ResolvedPath); err != nil {
		w.tb.Fatalf("fixture observation of %d: %v", o.TxID, err)
	}
}

// fill writes rows in one transaction, then sets each transmission's
// last_seen from its observations where the row left it 0, and moves the
// id sequences past the explicit ids.
func (f *fixtureDB) fill(tb testing.TB, rows func(w *fixtureWriter)) {
	tb.Helper()
	tx, err := f.w.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback()
	w := &fixtureWriter{tb: tb}
	if w.insTx, err = tx.Prepare(`INSERT INTO transmissions (id, raw_hex, hash, first_seen, route_type, payload_type, payload_version, decoded_json, last_seen)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`); err != nil {
		tb.Fatal(err)
	}
	if w.insO, err = tx.Prepare(`INSERT INTO observations (transmission_id, observer_idx, direction, snr, rssi, score, path_json, timestamp, raw_hex, resolved_path)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''))`); err != nil {
		tb.Fatal(err)
	}
	rows(w)
	for _, q := range []string{
		`UPDATE transmissions t SET last_seen = o.ts
			FROM (SELECT transmission_id, MAX(timestamp) AS ts FROM observations GROUP BY transmission_id) o
			WHERE o.transmission_id = t.id AND t.last_seen = 0`,
		`SELECT setval(pg_get_serial_sequence('transmissions', 'id'), GREATEST(MAX(id), 1)) FROM transmissions`,
		`SELECT setval(pg_get_serial_sequence('observations', 'id'), GREATEST(MAX(id), 1)) FROM observations`,
		`SELECT setval(pg_get_serial_sequence('observers', 'idx'), GREATEST(MAX(idx), 1)) FROM observers`,
	} {
		if _, err := tx.Exec(q); err != nil {
			tb.Fatalf("fixture: %v\nSQL: %s", err, q)
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
}
