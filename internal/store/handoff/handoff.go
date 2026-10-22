// Package handoff holds what the server and the ingestor hand each other on
// Postgres, in tables instead of the files they share on SQLite (M3):
//
//   - prune_requests: a confirmed geo-prune, from the server; the ingestor
//     deletes the nodes and records the result (internal/prunequeue's files).
//   - mbcap_snapshot: the multi-byte capability the server derives in its
//     analytics cycle, which the ingestor writes to nodes (internal/mbcapqueue).
//   - ingestor_stats: the ingestor's counters, read by the server's perf and
//     health endpoints (the stats file in /tmp).
//   - settings: values an admin changes at run time, read by both: the
//     geo_filter the server used to write back into config.json.
//
// With these in the database neither binary needs a volume, so the server
// can run as several pods beside the one ingestor.
//
// The server writes only prune_requests, mbcap_snapshot and settings, through
// a connection of its own (cmd/server's handoffWriter); its analyzer sessions
// stay read-only and it never writes measurement data (#1283).
package handoff

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// The statements are Postgres only, so they use $n placeholders.

// PostgresDDL creates the handoff tables. Times are timestamptz: nothing
// else reads them, and none of them comes from a SQLite file.
const PostgresDDL = `
CREATE TABLE IF NOT EXISTS prune_requests (
	id           TEXT PRIMARY KEY,
	requested_at TIMESTAMPTZ NOT NULL,
	reason       TEXT NOT NULL DEFAULT '',
	pubkeys      TEXT NOT NULL,
	completed_at TIMESTAMPTZ,
	deleted      BIGINT,
	error        TEXT
);
CREATE INDEX IF NOT EXISTS idx_prune_requests_pending ON prune_requests (requested_at) WHERE completed_at IS NULL;
CREATE TABLE IF NOT EXISTS mbcap_snapshot (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	written_at TIMESTAMPTZ NOT NULL,
	entries    TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS ingestor_stats (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	sampled_at TIMESTAMPTZ NOT NULL,
	stats      TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS settings (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL
);
`

// PruneResultsKept is how long a finished prune request stays answerable.
const PruneResultsKept = 7 * 24 * time.Hour

// PruneRequest is a confirmed geo-prune: the nodes to delete, verbatim.
type PruneRequest struct {
	ID          string
	RequestedAt time.Time
	Reason      string
	Pubkeys     []string
}

// PruneResult is the ingestor's answer to a PruneRequest.
type PruneResult struct {
	ID          string
	RequestedAt time.Time
	CompletedAt time.Time
	Deleted     int64
	Error       string
}

// Execer is *sql.DB or *sql.Tx.
type Execer interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}

// Querier is *sql.DB or *sql.Tx.
type Querier interface {
	QueryRow(query string, args ...interface{}) *sql.Row
	Query(query string, args ...interface{}) (*sql.Rows, error)
}

// EnqueuePrune records a prune request for the ingestor.
func EnqueuePrune(db Execer, r PruneRequest) error {
	keys, err := json.Marshal(r.Pubkeys)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO prune_requests (id, requested_at, reason, pubkeys) VALUES ($1, $2, $3, $4)`,
		r.ID, r.RequestedAt.UTC(), r.Reason, string(keys))
	return err
}

// PruneStatus returns the result of request id, or pending true while the
// ingestor has not run it. Neither means the id is unknown (or its result
// has expired).
func PruneStatus(db Querier, id string) (res *PruneResult, pending bool, err error) {
	var r PruneResult
	var done sql.NullTime
	var deleted sql.NullInt64
	var errText sql.NullString
	err = db.QueryRow(`SELECT id, requested_at, completed_at, deleted, error FROM prune_requests WHERE id = $1`, id).
		Scan(&r.ID, &r.RequestedAt, &done, &deleted, &errText)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !done.Valid {
		return nil, true, nil
	}
	r.RequestedAt = r.RequestedAt.UTC()
	r.CompletedAt = done.Time.UTC()
	r.Deleted = deleted.Int64
	r.Error = errText.String
	return &r, false, nil
}

// PendingPrunes lists the requests the ingestor has not run, oldest first.
func PendingPrunes(db Querier) ([]PruneRequest, error) {
	rows, err := db.Query(`SELECT id, requested_at, reason, pubkeys FROM prune_requests
		WHERE completed_at IS NULL ORDER BY requested_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PruneRequest
	for rows.Next() {
		var r PruneRequest
		var keys string
		if err := rows.Scan(&r.ID, &r.RequestedAt, &r.Reason, &keys); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(keys), &r.Pubkeys); err != nil {
			return nil, err
		}
		r.RequestedAt = r.RequestedAt.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// CompletePrune records the result of a request and drops the results
// older than PruneResultsKept.
func CompletePrune(db Execer, r PruneResult) error {
	var errText interface{}
	if r.Error != "" {
		errText = r.Error
	}
	if _, err := db.Exec(`UPDATE prune_requests SET completed_at = $1, deleted = $2, error = $3 WHERE id = $4`,
		r.CompletedAt.UTC(), r.Deleted, errText, r.ID); err != nil {
		return err
	}
	_, err := db.Exec(`DELETE FROM prune_requests WHERE completed_at < $1`, r.CompletedAt.Add(-PruneResultsKept).UTC())
	return err
}

// PublishMbcap replaces the multi-byte capability snapshot; entries is its
// JSON array.
func PublishMbcap(db Execer, writtenAt time.Time, entries []byte) error {
	_, err := db.Exec(`INSERT INTO mbcap_snapshot (id, written_at, entries) VALUES (1, $1, $2)
		ON CONFLICT (id) DO UPDATE SET written_at = EXCLUDED.written_at, entries = EXCLUDED.entries`,
		writtenAt.UTC(), string(entries))
	return err
}

// Mbcap returns the current snapshot's JSON entries, ok false before the
// server's first publish.
func Mbcap(db Querier) (writtenAt time.Time, entries []byte, ok bool, err error) {
	var s string
	err = db.QueryRow(`SELECT written_at, entries FROM mbcap_snapshot WHERE id = 1`).Scan(&writtenAt, &s)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil, false, nil
	}
	if err != nil {
		return time.Time{}, nil, false, err
	}
	return writtenAt.UTC(), []byte(s), true, nil
}

// WriteIngestorStats replaces the ingestor's stats document.
func WriteIngestorStats(db Execer, sampledAt time.Time, stats []byte) error {
	_, err := db.Exec(`INSERT INTO ingestor_stats (id, sampled_at, stats) VALUES (1, $1, $2)
		ON CONFLICT (id) DO UPDATE SET sampled_at = EXCLUDED.sampled_at, stats = EXCLUDED.stats`,
		sampledAt.UTC(), string(stats))
	return err
}

// IngestorStats returns the ingestor's stats document, ok false before its
// first sample.
func IngestorStats(db Querier) (stats []byte, ok bool, err error) {
	var s string
	err = db.QueryRow(`SELECT stats FROM ingestor_stats WHERE id = 1`).Scan(&s)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return []byte(s), true, nil
}

// Setting keys.
const SettingGeoFilter = "geo_filter"

// SaveSetting stores a setting's JSON value.
func SaveSetting(db Execer, key string, value []byte, at time.Time) error {
	_, err := db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, $3)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
		key, string(value), at.UTC())
	return err
}

// Setting returns a setting's JSON value, ok false when it was never saved.
func Setting(db Querier, key string) (value []byte, ok bool, err error) {
	var s string
	err = db.QueryRow(`SELECT value FROM settings WHERE key = $1`, key).Scan(&s)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return []byte(s), true, nil
}
