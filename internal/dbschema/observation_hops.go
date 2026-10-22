package dbschema

import (
	"database/sql"
	"fmt"

	"github.com/meshcore-analyzer/store/dialect"
)

// observation_hops is an inverted index over observations.path_json: one row
// per (hop token, observation). It exists so "which observations relayed
// through hop X in the last N days" is an index range seek instead of a
// substring scan of path_json over every observation in the window.
//
// The reach endpoint was the motivating reader: on a multi-GB DB the LIKE scan
// reads gigabytes of observations from a cold page cache and outlives the HTTP
// WriteTimeout, so the request 500s and nothing is ever cached.
//
// Layout:
//
//	observation_hops(hop, timestamp, observation_id)  PRIMARY KEY
//
// The PK leads with hop so a token lookup is a seek, then timestamp so the
// window bound is a range on the same b-tree, then observation_id to make the
// row unique.
//
// Maintenance is by trigger, not by writer code, so every path that touches
// observations.path_json keeps the index in step and the prune/purge paths need
// no changes: the delete trigger removes exactly the rows the insert trigger
// created, by primary key (hop, timestamp, observation_id), never a scan.
//
// Opt-in: none of this is part of the ingestor's schema. The ingestor installs
// it only when retention.hopIndexDays > 0 (EnsureObservationHopsSchema) and
// removes it when the setting is 0 or unset (DropObservationHopsSchema), so an
// install that never sets the key has no table, no triggers and no per-insert
// cost.
//
// Invariant: observation_hops holds rows for exactly the observations with
// timestamp >= observation_hops_coverage.since, and none below it. Real paths
// average 10 to 12 hops, so the index holds that many rows (roughly 200 bytes)
// per observation and cannot be kept for the full packet retention on a large
// instance; the ingestor therefore bounds it to a window (see
// cmd/ingestor/observation_hops_backfill.go) and the triggers ignore anything
// below the mark.
//
// Case: hops are stored upper-cased and readers upper-case their tokens the
// same way, so a lookup matches exactly what the case-insensitive
// LIKE "%\"TOK\"%" scan matches. upper() is ASCII-only because the database
// collation is C (D15). The decoder already writes upper-case hex; this makes
// the two paths equal by construction, not by habit.
//
// Coverage: the index is only trustworthy for timestamps at or above
// observation_hops_coverage.since. A fresh install of the triggers sets since to
// "now" (only new inserts are indexed); a chunked backfill then walks backwards
// and lowers since as each chunk commits. Readers MUST fall back to the
// substring scan for windows that start before since.
//
// The server never asserts this schema (see AssertReadyDialect): it is an
// optional accelerator, and a server whose DB has no index simply uses the
// slow path.

// ObservationHopsCoverageTable is read by cmd/server to decide whether the
// index may answer a query window.
const ObservationHopsCoverageTable = "observation_hops_coverage"

// observationHopsTriggers lists the triggers EnsureObservationHopsSchema
// creates and DropObservationHopsSchema removes.
var observationHopsTriggers = []string{"trg_observation_hops_ai", "trg_observation_hops_ad", "trg_observation_hops_au"}

// The hop index's tables and functions (D19).
//
// observation_hops_tokens(path_json) yields the distinct upper-cased strings
// of a JSON array, nothing for NULL, invalid JSON, or anything but an array
// (the ingestor only ever writes arrays). The cast follows the CASE, not the
// branch: the planner folds a constant argument (an INSERT's literal) into the
// inlined function, and a cast inside the branch would then fail on invalid
// JSON before the test runs. IS JSON needs Postgres 16.
//
// One PL/pgSQL function serves the three triggers. It indexes nothing below
// the coverage mark, and a missing coverage row (NULL) indexes nothing at all.
var hopsDDL = []string{
	`CREATE TABLE IF NOT EXISTS observation_hops (
		hop            TEXT   NOT NULL,
		timestamp      BIGINT NOT NULL,
		observation_id BIGINT NOT NULL,
		PRIMARY KEY (hop, timestamp, observation_id)
	)`,
	`CREATE TABLE IF NOT EXISTS ` + ObservationHopsCoverageTable + ` (
		id    INTEGER PRIMARY KEY CHECK (id = 1),
		since BIGINT NOT NULL
	)`,
	`CREATE OR REPLACE FUNCTION observation_hops_tokens(p TEXT) RETURNS SETOF TEXT
	LANGUAGE sql IMMUTABLE AS $$
		SELECT DISTINCT upper(e #>> '{}')
		FROM json_array_elements((CASE WHEN p IS JSON ARRAY THEN p ELSE '[]' END)::json) AS e
		WHERE json_typeof(e) = 'string'
	$$`,
	`CREATE OR REPLACE FUNCTION observation_hops_sync() RETURNS trigger
	LANGUAGE plpgsql AS $$
	DECLARE
		mark BIGINT;
	BEGIN
		SELECT since INTO mark FROM ` + ObservationHopsCoverageTable + ` WHERE id = 1;
		IF TG_OP <> 'INSERT' AND OLD.timestamp >= mark THEN
			DELETE FROM observation_hops
			WHERE observation_id = OLD.id AND timestamp = OLD.timestamp
			  AND hop IN (SELECT observation_hops_tokens(OLD.path_json));
		END IF;
		IF TG_OP <> 'DELETE' AND NEW.timestamp >= mark THEN
			INSERT INTO observation_hops (hop, timestamp, observation_id)
			SELECT t, NEW.timestamp, NEW.id FROM observation_hops_tokens(NEW.path_json) AS t
			ON CONFLICT DO NOTHING;
		END IF;
		RETURN NULL;
	END
	$$`,
}

func hopsTriggers() []string {
	stmts := make([]string, 0, 6)
	for _, name := range observationHopsTriggers {
		stmts = append(stmts, `DROP TRIGGER IF EXISTS `+name+` ON observations`)
	}
	return append(stmts,
		`CREATE TRIGGER trg_observation_hops_ai AFTER INSERT ON observations
			FOR EACH ROW EXECUTE FUNCTION observation_hops_sync()`,
		`CREATE TRIGGER trg_observation_hops_ad AFTER DELETE ON observations
			FOR EACH ROW EXECUTE FUNCTION observation_hops_sync()`,
		// The path-repair pass in the ingestor rewrites path_json in place.
		`CREATE TRIGGER trg_observation_hops_au AFTER UPDATE OF path_json ON observations
			FOR EACH ROW WHEN (OLD.path_json IS DISTINCT FROM NEW.path_json)
			EXECUTE FUNCTION observation_hops_sync()`,
	)
}

// EnsureObservationHopsSchema installs the index tables and functions and
// (re)creates its triggers. The triggers are dropped and created on every
// call, so a changed definition reaches an existing install; the tables and
// the coverage mark are kept. Called by the ingestor when
// retention.hopIndexDays > 0, and by tests that build minimal fixture DBs.
// d is always dialect.Postgres.
func EnsureObservationHopsSchema(rw *sql.DB, d dialect.Dialect, logf Logger) error {
	if logf == nil {
		logf = func(string, ...interface{}) {}
	}
	tx, err := rw.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// PREFLIGHT: async=false reason="creates empty tables and triggers only — no row scan or rewrite of observations; the backfill is a separate chunked, resumable pass run after the ingest gate (ScheduleObservationHopsBackfill)"
	for _, s := range append(append([]string{}, hopsDDL...), hopsTriggers()...) {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("observation_hops schema: %w", err)
		}
	}
	// Seed coverage only if absent. From this instant the triggers index every
	// new row, so "now" is the correct starting claim; the backfill lowers it.
	res, err := tx.Exec(`INSERT INTO ` + ObservationHopsCoverageTable +
		` (id, since) VALUES (1, extract(epoch FROM now())::bigint) ON CONFLICT DO NOTHING`)
	if err != nil {
		return fmt.Errorf("seed observation_hops coverage: %w", err)
	}
	seeded, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return err
	}
	if seeded > 0 {
		logf("[dbschema] observation_hops installed; backfill pending")
	}
	return nil
}

// DropObservationHopsSchema removes the index: its triggers first (so no insert
// touches a half-dropped table), then its functions and both tables. Reports
// whether anything was there. Called by the ingestor when
// retention.hopIndexDays is 0 or unset, so switching the setting off leaves
// nothing behind; it is also the documented step before rolling back to a
// version that does not know this setting. d is always dialect.Postgres.
func DropObservationHopsSchema(rw *sql.DB, d dialect.Dialect) (bool, error) {
	var present bool
	if err := rw.QueryRow(`SELECT to_regclass('observation_hops') IS NOT NULL
		OR to_regclass('` + ObservationHopsCoverageTable + `') IS NOT NULL
		OR to_regproc('observation_hops_sync') IS NOT NULL`).Scan(&present); err != nil {
		return false, err
	}
	if !present {
		return false, nil
	}
	tx, err := rw.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	stmts := []string{}
	for _, name := range observationHopsTriggers {
		stmts = append(stmts, `DROP TRIGGER IF EXISTS `+name+` ON observations`)
	}
	stmts = append(stmts,
		`DROP FUNCTION IF EXISTS observation_hops_sync()`,
		`DROP FUNCTION IF EXISTS observation_hops_tokens(TEXT)`,
		`DROP TABLE IF EXISTS observation_hops`,
		`DROP TABLE IF EXISTS `+ObservationHopsCoverageTable)
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return false, fmt.Errorf("drop observation_hops: %w", err)
		}
	}
	return true, tx.Commit()
}

// Execer is satisfied by *sql.DB and *sql.Tx.
type Execer interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}

// IndexObservationHops adds the hop rows of the observations with
// lo <= timestamp < hi, the same rows the insert trigger writes. Used by the
// ingestor's backfill, one chunk per writer transaction. Returns rows added.
// d is always dialect.Postgres.
func IndexObservationHops(ex Execer, d dialect.Dialect, lo, hi int64) (int64, error) {
	res, err := ex.Exec(`
		INSERT INTO observation_hops (hop, timestamp, observation_id)
		SELECT t, o.timestamp, o.id
		FROM observations o, observation_hops_tokens(o.path_json) AS t
		WHERE o.timestamp >= ? AND o.timestamp < ?
		ON CONFLICT DO NOTHING`, lo, hi)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// UnindexObservationHops deletes the hop rows of the observations with
// lo <= timestamp < hi, by primary key. Used by the ingestor's trim. Returns
// rows deleted. d is always dialect.Postgres.
func UnindexObservationHops(ex Execer, d dialect.Dialect, lo, hi int64) (int64, error) {
	res, err := ex.Exec(`
		DELETE FROM observation_hops WHERE (hop, timestamp, observation_id) IN (
			SELECT t, o.timestamp, o.id
			FROM observations o, observation_hops_tokens(o.path_json) AS t
			WHERE o.timestamp >= ? AND o.timestamp < ?)`, lo, hi)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
