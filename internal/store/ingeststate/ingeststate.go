// Package ingeststate owns the ingestor's own bookkeeping tables: the
// scope-match tally (scope_match_totals), the key backfill's progress
// (key_backfill_state, key_backfill_done), the catalogue key tier's evidence
// (catalog_keys, #2107) and the migration records
// (_migrations, _async_migrations). Nothing else reads them; the server never
// does. Their statements are plain SQL except the two below.
package ingeststate

// StartKeyBackfillSQL starts a key backfill run for a kind, replacing any
// previous run of that kind (every column takes the new row's value,
// started_at its default). Arguments: kind, run_fp, upper.
const StartKeyBackfillSQL = `INSERT INTO key_backfill_state(kind, run_fp, cursor, upper, rewritten) VALUES(?,?,0,?,0)
	ON CONFLICT(kind) DO UPDATE SET
		run_fp = excluded.run_fp, cursor = excluded.cursor, upper = excluded.upper,
		rewritten = excluded.rewritten, started_at = excluded.started_at`

// KeyBackfillDoneSQL records that a key has had a complete pass, once.
// Arguments: kind, key_fp.
const KeyBackfillDoneSQL = `INSERT INTO key_backfill_done(kind, key_fp) VALUES(?,?) ON CONFLICT DO NOTHING`

// PostgresDDL creates the bookkeeping tables. Integer seconds are BIGINT;
// _async_migrations keeps the "YYYY-MM-DD HH:MM:SS" text form of migrated rows.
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
CREATE TABLE IF NOT EXISTS catalog_keys (
	kind       TEXT NOT NULL CHECK (kind IN ('channel', 'region')),
	name       TEXT NOT NULL,
	key_hex    TEXT NOT NULL,
	status     TEXT NOT NULL CHECK (status IN ('proposed', 'promoted', 'rejected')),
	hits       BIGINT NOT NULL DEFAULT 0,
	threshold  BIGINT NOT NULL DEFAULT 0,
	window_n   BIGINT NOT NULL DEFAULT 0,
	candidates BIGINT NOT NULL DEFAULT 0,
	first_seen BIGINT NOT NULL DEFAULT (extract(epoch FROM now())::bigint),
	updated_at BIGINT NOT NULL DEFAULT (extract(epoch FROM now())::bigint),
	PRIMARY KEY (kind, name)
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
