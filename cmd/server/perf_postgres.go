package main

import (
	"database/sql"
	"math"
	"time"
)

// perfTopTables is how many tables, largest first, /api/perf lists.
const perfTopTables = 8

// GetPostgresStats returns the Postgres database as /api/perf reports it:
// its size, the shared-buffer hit rate, connections and transaction counters
// from pg_stat_database, the largest tables with their dead rows and last
// autovacuum, and the cached row counts. Each probe is a catalog read of a
// few microseconds; a probe that fails leaves its fields zero.
func (db *DB) GetPostgresStats() DatabaseStats {
	st := DatabaseStats{Backend: "postgres", SizeMB: db.postgresSizeMB()}

	var hit, read int64
	var reset sql.NullTime
	if err := db.conn.QueryRow(`
		SELECT numbackends, xact_commit, xact_rollback, deadlocks, temp_bytes,
		       blks_hit, blks_read, stats_reset,
		       current_setting('max_connections')::int
		FROM pg_stat_database WHERE datname = current_database()`).Scan(
		&st.Connections, &st.Commits, &st.Rollbacks, &st.Deadlocks, &st.TempBytes,
		&hit, &read, &reset, &st.MaxConnections); err == nil {
		if hit+read > 0 {
			st.CacheHitRate = math.Round(float64(hit)/float64(hit+read)*10000) / 10000
		}
		st.StatsReset = formatPgTime(reset)
	}

	st.Tables = []PgTableStats{}
	rows, err := db.conn.Query(`
		SELECT relname, n_live_tup, n_dead_tup, pg_total_relation_size(relid),
		       GREATEST(last_vacuum, last_autovacuum), GREATEST(last_analyze, last_autoanalyze)
		FROM pg_stat_user_tables
		WHERE schemaname = current_schema()
		ORDER BY pg_total_relation_size(relid) DESC, relname
		LIMIT ?`, perfTopTables)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var t PgTableStats
			var size int64
			var vac, an sql.NullTime
			if err := rows.Scan(&t.Name, &t.LiveRows, &t.DeadRows, &size, &vac, &an); err != nil {
				break
			}
			t.SizeMB = math.Round(float64(size)/1048576*10) / 10
			t.LastVacuum = formatPgTime(vac)
			t.LastAnalyze = formatPgTime(an)
			st.Tables = append(st.Tables, t)
		}
	}

	st.Rows = db.cachedRowCounts()
	return st
}

// formatPgTime is an RFC 3339 UTC time, or "" for NULL.
func formatPgTime(t sql.NullTime) string {
	if !t.Valid {
		return ""
	}
	return t.Time.UTC().Format(time.RFC3339)
}
