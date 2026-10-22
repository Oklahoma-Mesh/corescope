package dbschema

import (
	"database/sql"
	"fmt"
)

// The hop index on Postgres (D19): the same tables, coverage mark and
// triggers as on SQLite (observation_hops.go), so the ingestor's backfill and
// trim and the server's reader work unchanged.
//
// observation_hops_tokens(path_json) is json_each's part: the distinct
// upper-cased strings of a JSON array, nothing for NULL, invalid JSON, or
// anything but an array (the ingestor only ever writes arrays). The cast
// follows the CASE, not the branch: the planner folds a constant argument
// (an INSERT's literal) into the inlined function, and a cast inside the
// branch would then fail on invalid JSON before the test runs. upper() is
// ASCII-only like SQLite's UPPER because the database collation is C (D15).
// IS JSON needs Postgres 16.
//
// One PL/pgSQL function serves the three triggers. Like SQLite's WHEN
// clauses, it indexes nothing below the coverage mark, and a missing
// coverage row (NULL) indexes nothing at all.
var postgresHopsDDL = []string{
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

func postgresHopsTriggers() []string {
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

// ensureObservationHopsPostgres is EnsureObservationHopsSchema on Postgres.
func ensureObservationHopsPostgres(rw *sql.DB, logf Logger) error {
	tx, err := rw.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, s := range append(append([]string{}, postgresHopsDDL...), postgresHopsTriggers()...) {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("observation_hops schema: %w", err)
		}
	}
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

// dropObservationHopsPostgres is DropObservationHopsSchema on Postgres.
func dropObservationHopsPostgres(rw *sql.DB) (bool, error) {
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

const postgresIndexHopsSQL = `
	INSERT INTO observation_hops (hop, timestamp, observation_id)
	SELECT t, o.timestamp, o.id
	FROM observations o, observation_hops_tokens(o.path_json) AS t
	WHERE o.timestamp >= ? AND o.timestamp < ?
	ON CONFLICT DO NOTHING`

const postgresUnindexHopsSQL = `
	DELETE FROM observation_hops WHERE (hop, timestamp, observation_id) IN (
		SELECT t, o.timestamp, o.id
		FROM observations o, observation_hops_tokens(o.path_json) AS t
		WHERE o.timestamp >= ? AND o.timestamp < ?)`
