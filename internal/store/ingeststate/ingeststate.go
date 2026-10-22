// Package ingeststate owns the ingestor's own bookkeeping tables on both
// databases: the scope-match tally (scope_match_totals), the key backfill's
// progress (key_backfill_state, key_backfill_done) and the migration records
// (_migrations, _async_migrations). Nothing else reads them; the server never
// does. Their statements differ only in placeholders except the two below.
package ingeststate

import (
	"database/sql"

	"github.com/meshcore-analyzer/store/pgcopy"
)

// StartKeyBackfillSQL starts a key backfill run for a kind, replacing any
// previous run of that kind (INSERT OR REPLACE's effect: every column takes
// the new row's value, started_at its default). Arguments: kind, run_fp,
// upper. The same statement on both databases.
const StartKeyBackfillSQL = `INSERT INTO key_backfill_state(kind, run_fp, cursor, upper, rewritten) VALUES(?,?,0,?,0)
	ON CONFLICT(kind) DO UPDATE SET
		run_fp = excluded.run_fp, cursor = excluded.cursor, upper = excluded.upper,
		rewritten = excluded.rewritten, started_at = excluded.started_at`

// KeyBackfillDoneSQL records that a key has had a complete pass, once.
// Arguments: kind, key_fp. The same statement on both databases.
const KeyBackfillDoneSQL = `INSERT INTO key_backfill_done(kind, key_fp) VALUES(?,?) ON CONFLICT DO NOTHING`

// PostgresDDL creates the bookkeeping tables. Integer seconds are BIGINT;
// _async_migrations keeps SQLite's datetime('now') text form.
const PostgresDDL = `
CREATE TABLE IF NOT EXISTS scope_match_totals (
	id                    INTEGER PRIMARY KEY CHECK (id = 1),
	since_unix            BIGINT NOT NULL,
	unique_matches        BIGINT NOT NULL,
	explicit_over_derived BIGINT NOT NULL,
	ambiguous             BIGINT NOT NULL,
	none_matches          BIGINT NOT NULL,
	updated_unix          BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS key_backfill_state (
	kind       TEXT PRIMARY KEY CHECK (kind IN ('channel', 'region')),
	run_fp     TEXT NOT NULL,
	cursor     BIGINT NOT NULL DEFAULT 0,
	upper      BIGINT NOT NULL DEFAULT 0,
	rewritten  BIGINT NOT NULL DEFAULT 0,
	started_at BIGINT NOT NULL DEFAULT (extract(epoch FROM now())::bigint)
);
CREATE TABLE IF NOT EXISTS key_backfill_done (
	kind    TEXT NOT NULL,
	key_fp  TEXT NOT NULL,
	done_at BIGINT NOT NULL DEFAULT (extract(epoch FROM now())::bigint),
	PRIMARY KEY (kind, key_fp)
);
CREATE TABLE IF NOT EXISTS _migrations (
	name TEXT PRIMARY KEY
);
CREATE TABLE IF NOT EXISTS _async_migrations (
	name       TEXT PRIMARY KEY,
	status     TEXT NOT NULL,
	started_at TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS'),
	ended_at   TEXT,
	error      TEXT
);
`

// CopyToPostgres copies the five tables from a SQLite analyzer DB into empty
// Postgres tables created from PostgresDDL. A table the source lacks (an
// older database) is skipped. Returns the rows copied.
func CopyToPostgres(src, dst *sql.DB) (int64, error) {
	tx, err := dst.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var total int64
	for _, t := range []struct{ table, cols, kinds, order string }{
		{"scope_match_totals", "id, since_unix, unique_matches, explicit_over_derived, ambiguous, none_matches, updated_unix", "iiiiiii", "id"},
		{"key_backfill_state", "kind, run_fp, cursor, upper, rewritten, started_at", "ssiiii", "kind"},
		{"key_backfill_done", "kind, key_fp, done_at", "ssi", "kind, key_fp"},
		{"_migrations", "name", "s", "name"},
		{"_async_migrations", "name, status, started_at, ended_at, error", "sssss", "name"},
	} {
		var present int
		if err := src.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, t.table).Scan(&present); err != nil {
			return total, err
		}
		if present == 0 {
			continue
		}
		n, err := pgcopy.Table(src, tx, t.table, t.cols, t.kinds, t.order)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, tx.Commit()
}
