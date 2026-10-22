// Package nodestore owns the SQL against nodes and inactive_nodes, for both
// SQLite and Postgres (see docs/postgres-migration.md, D13).
//
// nodes is the node directory: one row per public key, fed by adverts and
// kept fresh by observed traffic. Retention moves rows not seen for a while
// into inactive_nodes, which has the same columns in the same order. Only
// cmd/ingestor writes either table (#1283).
//
// last_seen and the other time columns are RFC 3339 TEXT (D3), compared as
// text; on Postgres that needs the database's "C" collation (D15).
package nodestore

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/meshcore-analyzer/store/dialect"
	"github.com/meshcore-analyzer/store/pgcopy"
)

// Columns lists the node columns in table order. nodes and inactive_nodes
// share it, so a row moves between them column for column.
const Columns = "public_key, name, role, lat, lon, last_seen, first_seen, advert_count, battery_mv, " +
	"temperature_c, foreign_advert, default_scope, multibyte_sup, multibyte_evidence, configured_scope, configured_scope_at"

// columnKinds are Columns' pgcopy kinds.
const columnKinds = "sssffssiifisisss"

// Upsert is one advert's view of a node.
type Upsert struct {
	PubKey, Name, Role string
	Lat, Lon           *float64
	// SeenAt is the advert's time; IngestNow is the ingestor's clock. A stored
	// last_seen later than IngestNow (a clock in the future) is pulled back to
	// it before SeenAt is applied, so a bad clock cannot pin a node "alive".
	SeenAt, IngestNow string
}

// Writer runs the node writes. Only cmd/ingestor builds one (#1283).
type Writer struct {
	db                               *sql.DB
	d                                dialect.Dialect
	upsert, touch, advert, telemetry *sql.Stmt
}

// NewWriter prepares the statements the ingest path runs on every packet.
func NewWriter(db *sql.DB, d dialect.Dialect) (*Writer, error) {
	w := &Writer{db: db, d: d}
	// SQLite's two-argument MIN/MAX are LEAST/GREATEST on Postgres. They
	// differ only for NULL arguments (SQLite returns NULL, Postgres skips
	// it), and none of these can be NULL: the stored value is COALESCEd and
	// both parameters are always set.
	lastSeen := "MAX(MIN(COALESCE(last_seen, ''), ?), ?)"
	if d == dialect.Postgres {
		lastSeen = "GREATEST(LEAST(COALESCE(nodes.last_seen, ''), ?), ?)"
	}
	var err error
	prep := func(q string) *sql.Stmt {
		if err != nil {
			return nil
		}
		var st *sql.Stmt
		st, err = db.Prepare(d.Rebind(q))
		return st
	}
	w.upsert = prep(`
		INSERT INTO nodes (public_key, name, role, lat, lon, last_seen, first_seen)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(public_key) DO UPDATE SET
			name = COALESCE(?, nodes.name),
			role = COALESCE(?, nodes.role),
			lat = COALESCE(?, nodes.lat),
			lon = COALESCE(?, nodes.lon),
			last_seen = ` + lastSeen)
	w.touch = prep(`UPDATE nodes SET last_seen = ? WHERE public_key = ? AND (last_seen IS NULL OR last_seen < ?)`)
	w.advert = prep(`UPDATE nodes SET advert_count = advert_count + 1 WHERE public_key = ?`)
	w.telemetry = prep(`UPDATE nodes SET
			battery_mv = COALESCE(?, battery_mv),
			temperature_c = COALESCE(?, temperature_c)
		WHERE public_key = ?`)
	if err != nil {
		w.Close()
		return nil, err
	}
	return w, nil
}

// Close releases the prepared statements.
func (w *Writer) Close() error {
	for _, st := range []*sql.Stmt{w.upsert, w.touch, w.advert, w.telemetry} {
		if st != nil {
			st.Close()
		}
	}
	return nil
}

// Upsert inserts a node or refreshes it. A non-NULL name, role, lat or lon
// replaces the stored one (an empty string is not NULL and does replace it);
// last_seen moves to max(min(stored, IngestNow), SeenAt).
func (w *Writer) Upsert(u Upsert) error {
	_, err := w.upsert.Exec(
		u.PubKey, u.Name, u.Role, u.Lat, u.Lon, u.SeenAt, u.SeenAt,
		u.Name, u.Role, u.Lat, u.Lon, u.IngestNow, u.SeenAt)
	return err
}

// TouchLastSeen moves an existing node's last_seen forward to stamp, never
// back. It never inserts. Returns the rows changed (0 or 1).
func (w *Writer) TouchLastSeen(pubKey, stamp string) (int64, error) {
	res, err := w.touch.Exec(stamp, pubKey, stamp)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// IncrementAdvertCount adds one to a node's advert_count.
func (w *Writer) IncrementAdvertCount(pubKey string) error {
	_, err := w.advert.Exec(pubKey)
	return err
}

// UpdateTelemetry stores whichever of battery and temperature are given.
func (w *Writer) UpdateTelemetry(pubKey string, batteryMv *int, temperatureC *float64) error {
	var bv, tc interface{}
	if batteryMv != nil {
		bv = *batteryMv
	}
	if temperatureC != nil {
		tc = *temperatureC
	}
	_, err := w.telemetry.Exec(bv, tc, pubKey)
	return err
}

// MarkForeign flags a node whose advert placed it outside the geofilter (#730).
func (w *Writer) MarkForeign(pubKey string) error {
	_, err := w.db.Exec(w.d.Rebind(`UPDATE nodes SET foreign_advert = 1 WHERE public_key = ?`), pubKey)
	return err
}

// SetDefaultScope stores a node's default scope, in whichever of nodes and
// inactive_nodes holds it (retention may have just moved it). A scope already
// stored is not rewritten.
func (w *Writer) SetDefaultScope(pubKey, scope string) error {
	var cur sql.NullString
	if w.db.QueryRow(w.d.Rebind(`SELECT default_scope FROM nodes WHERE public_key = ?`), pubKey).Scan(&cur) == nil &&
		cur.Valid && cur.String == scope {
		return nil
	}
	if _, err := w.db.Exec(w.d.Rebind(`UPDATE nodes SET default_scope = ? WHERE public_key = ?`), scope, pubKey); err != nil {
		return err
	}
	_, err := w.db.Exec(w.d.Rebind(`UPDATE inactive_nodes SET default_scope = ? WHERE public_key = ?`), scope, pubKey)
	return err
}

// SetConfiguredScope stores a node's confirmed scope list with the time it was
// reported, last write wins: a report not newer than the stored one is
// ignored. An empty reportedAt skips the check. Mirrored to inactive_nodes.
func (w *Writer) SetConfiguredScope(pubKey, scope, reportedAt string) error {
	if reportedAt != "" {
		var curAt sql.NullString
		if w.db.QueryRow(w.d.Rebind(`SELECT configured_scope_at FROM nodes WHERE public_key = ?`), pubKey).Scan(&curAt) == nil &&
			curAt.Valid && curAt.String != "" && curAt.String >= reportedAt {
			return nil
		}
	}
	if _, err := w.db.Exec(w.d.Rebind(`UPDATE nodes SET configured_scope = ?, configured_scope_at = ? WHERE public_key = ?`),
		scope, reportedAt, pubKey); err != nil {
		return err
	}
	_, err := w.db.Exec(w.d.Rebind(`UPDATE inactive_nodes SET configured_scope = ?, configured_scope_at = ? WHERE public_key = ?`),
		scope, reportedAt, pubKey)
	return err
}

// MoveStale moves nodes with last_seen before cutoff into inactive_nodes,
// replacing any row already there for the same key, in one transaction.
// Returns the nodes moved.
func (w *Writer) MoveStale(cutoff string) (int64, error) {
	copySQL := `INSERT OR REPLACE INTO inactive_nodes SELECT * FROM nodes WHERE last_seen < ?`
	if w.d == dialect.Postgres {
		// OR REPLACE replaces the whole row; so does updating every column
		// from EXCLUDED (D5). Columns are named, not positional (D13).
		var set []string
		for _, c := range strings.Split(Columns, ", ")[1:] {
			set = append(set, c+" = EXCLUDED."+c)
		}
		copySQL = `INSERT INTO inactive_nodes (` + Columns + `) SELECT ` + Columns + ` FROM nodes WHERE last_seen < ?
			ON CONFLICT (public_key) DO UPDATE SET ` + strings.Join(set, ", ")
	}
	tx, err := w.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(w.d.Rebind(copySQL), cutoff); err != nil {
		return 0, fmt.Errorf("insert inactive: %w", err)
	}
	res, err := tx.Exec(w.d.Rebind(`DELETE FROM nodes WHERE last_seen < ?`), cutoff)
	if err != nil {
		return 0, fmt.Errorf("delete stale: %w", err)
	}
	moved, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return moved, nil
}

// DeleteKeys deletes the nodes with these public keys (one batch: the caller
// keeps each batch under SQLite's variable limit). Returns the rows deleted.
func (w *Writer) DeleteKeys(keys []string) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	args := make([]interface{}, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	res, err := w.db.Exec(w.d.Rebind("DELETE FROM nodes WHERE public_key IN ("+strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")+")"), args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// MultibyteBatch applies multi-byte capability results inside the caller's
// transaction, each to whichever of nodes / inactive_nodes holds the key.
type MultibyteBatch struct {
	active, inactive, probe *sql.Stmt
}

// BeginMultibyte prepares a MultibyteBatch on tx. Close it before committing.
func (w *Writer) BeginMultibyte(tx *sql.Tx) (*MultibyteBatch, error) {
	b := &MultibyteBatch{}
	var err error
	if b.active, err = tx.Prepare(w.d.Rebind(`UPDATE nodes SET multibyte_sup=?, multibyte_evidence=? WHERE public_key=?`)); err != nil {
		return nil, err
	}
	if b.inactive, err = tx.Prepare(w.d.Rebind(`UPDATE inactive_nodes SET multibyte_sup=?, multibyte_evidence=? WHERE public_key=?`)); err != nil {
		b.Close()
		return nil, err
	}
	if b.probe, err = tx.Prepare(w.d.Rebind(`SELECT 1 FROM nodes WHERE public_key=? LIMIT 1`)); err != nil {
		b.Close()
		return nil, err
	}
	return b, nil
}

// Apply stores one result. One indexed probe decides the table, so the
// guaranteed-miss UPDATE on the other is never issued. Returns whether the
// key was in nodes, and the rows changed.
func (b *MultibyteBatch) Apply(pubKey string, sup int, evidence string) (active bool, changed int64, err error) {
	var hit int
	st := b.inactive
	if b.probe.QueryRow(pubKey).Scan(&hit) == nil {
		st, active = b.active, true
	}
	res, err := st.Exec(sup, evidence, pubKey)
	if err != nil {
		return active, 0, err
	}
	changed, _ = res.RowsAffected()
	return active, changed, nil
}

// Close releases the batch's statements.
func (b *MultibyteBatch) Close() {
	for _, st := range []*sql.Stmt{b.active, b.inactive, b.probe} {
		if st != nil {
			st.Close()
		}
	}
}

// Reader runs the ingestor's read-only node queries.
type Reader struct {
	db *sql.DB
	d  dialect.Dialect
}

func NewReader(db *sql.DB, d dialect.Dialect) *Reader { return &Reader{db: db, d: d} }

// PublicKeys returns every node's public key.
func (r *Reader) PublicKeys() ([]string, error) {
	rows, err := r.db.Query(`SELECT public_key FROM nodes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var pk string
		if err := rows.Scan(&pk); err != nil {
			return nil, err
		}
		out = append(out, pk)
	}
	return out, rows.Err()
}

// ScopeReport is a node's confirmed scope list and when it was reported.
type ScopeReport struct{ Scope, ReportedAt string }

// ConfiguredScopes returns every node's non-empty confirmed scope list.
func (r *Reader) ConfiguredScopes() ([]ScopeReport, error) {
	rows, err := r.db.Query(`
		SELECT COALESCE(configured_scope, ''), COALESCE(configured_scope_at, '')
		FROM nodes
		WHERE configured_scope IS NOT NULL AND configured_scope != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScopeReport
	for rows.Next() {
		var s ScopeReport
		if err := rows.Scan(&s.Scope, &s.ReportedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// tableDDL is the Postgres column list both tables share (D13).
const tableDDL = `(
	public_key          TEXT PRIMARY KEY,
	name                TEXT,
	role                TEXT,
	lat                 DOUBLE PRECISION,
	lon                 DOUBLE PRECISION,
	last_seen           TEXT,
	first_seen          TEXT,
	advert_count        INTEGER DEFAULT 0,
	battery_mv          INTEGER,
	temperature_c       DOUBLE PRECISION,
	foreign_advert      INTEGER DEFAULT 0,
	default_scope       TEXT DEFAULT NULL,
	multibyte_sup       INTEGER NOT NULL DEFAULT 0,
	multibyte_evidence  TEXT,
	configured_scope    TEXT DEFAULT NULL,
	configured_scope_at TEXT DEFAULT NULL
)`

// PostgresDDL creates nodes and inactive_nodes on Postgres from one column
// list, with the indexes the SQLite schema has.
const PostgresDDL = `
CREATE TABLE IF NOT EXISTS nodes ` + tableDDL + `;
CREATE INDEX IF NOT EXISTS idx_nodes_last_seen ON nodes (last_seen);
CREATE INDEX IF NOT EXISTS idx_nodes_foreign_advert ON nodes (foreign_advert) WHERE foreign_advert = 1;
CREATE TABLE IF NOT EXISTS inactive_nodes ` + tableDDL + `;
CREATE INDEX IF NOT EXISTS idx_inactive_nodes_last_seen ON inactive_nodes (last_seen);
`

// CopyToPostgres copies nodes and inactive_nodes from a SQLite analyzer DB
// into empty Postgres tables created from PostgresDDL. Returns the rows copied.
func CopyToPostgres(src, dst *sql.DB) (int64, error) {
	tx, err := dst.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var total int64
	for _, table := range []string{"nodes", "inactive_nodes"} {
		n, err := pgcopy.Table(src, tx, table, Columns, columnKinds, "public_key")
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, tx.Commit()
}
