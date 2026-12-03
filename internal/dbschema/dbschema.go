// Package dbschema holds the read-side schema assertion for the CoreScope
// analyzer database and the opt-in hop index. Per issue #1287 the writer
// (cmd/ingestor) owns ALL CREATE/ALTER/INSERT/UPDATE/DELETE on schema
// objects; the server (cmd/server) only ASSERTS that the schema is in
// the expected shape and refuses to start otherwise.
//
// The ingestor creates the tables (migrate.PostgresSchema) when it opens the
// database. AssertReady runs from the server at startup and returns an
// error listing every missing column/table.
package dbschema

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Logger is the minimal logging surface used by EnsureObservationHopsSchema.
// cmd/ingestor satisfies it with the stdlib `log` package's Printf.
type Logger func(format string, args ...interface{})

// TableExistsSQL is a query with one placeholder, a table name, returning a
// row when that table exists in the current schema.
const TableExistsSQL = "SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = ?"

// columnNamesSQL is a query with one placeholder, a table name, returning the
// name of each of its columns; no rows when the table does not exist.
const columnNamesSQL = "SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = ?"

// AssertReady verifies the schema is in the expected shape. The server
// calls this at startup; if it returns non-nil, the server MUST fatal-log and
// exit. The ingestor creates the whole schema at once (D16), so a miss means
// the ingestor has not run against this database yet.
func AssertReady(ro *sql.DB) error {
	var missing []string

	columns := map[string]map[string]bool{}
	mustCol := func(table, col string) {
		cols, ok := columns[table]
		if !ok {
			rows, err := ro.Query(columnNamesSQL, table)
			if err != nil {
				missing = append(missing, fmt.Sprintf("%s.%s (probe error: %v)", table, col, err))
				return
			}
			cols = map[string]bool{}
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err == nil {
					cols[name] = true
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				missing = append(missing, fmt.Sprintf("%s.%s (probe error: %v)", table, col, err))
				return
			}
			columns[table] = cols
		}
		if !cols[col] {
			missing = append(missing, fmt.Sprintf("%s.%s", table, col))
		}
	}
	mustTable := func(name string) {
		var n int
		err := ro.QueryRow(TableExistsSQL, name).Scan(&n)
		if errors.Is(err, sql.ErrNoRows) {
			missing = append(missing, "table:"+name)
		} else if err != nil {
			missing = append(missing, fmt.Sprintf("table:%s (probe error: %v)", name, err))
		}
	}

	mustTable("neighbor_edges")
	mustCol("observations", "resolved_path")
	mustCol("observers", "inactive")
	mustCol("observers", "last_packet_at")
	mustCol("observers", "iata")
	mustCol("nodes", "foreign_advert")
	mustCol("inactive_nodes", "foreign_advert")
	mustCol("transmissions", "from_pubkey")
	// #1690: denormalized recency axis for cold-load. Owned by ingestor;
	// server reads it to filter the hot-window query.
	mustCol("transmissions", "last_seen")
	// #1321: the server reads these; asserted here so a server never
	// starts against a database the ingestor has not created.
	mustCol("transmissions", "scope_name")
	mustCol("nodes", "default_scope")
	mustCol("inactive_nodes", "default_scope")
	// #1865: confirmed region scopes from the observer /neighbors report.
	mustCol("nodes", "configured_scope")
	mustCol("inactive_nodes", "configured_scope")
	mustCol("observations", "raw_hex")
	// Multi-byte capability cache (#1324 follow-up; PR #903 surface).
	// Owned by ingestor — server reads these for O(1) /api/nodes
	// enrichment, ingestor's RunMultibyteCapPersist is the only writer.
	mustCol("nodes", "multibyte_sup")
	mustCol("nodes", "multibyte_evidence")
	mustCol("inactive_nodes", "multibyte_sup")
	mustCol("inactive_nodes", "multibyte_evidence")
	// Issue #1478: per-observer naive-clock skew tracking. Server reads
	// all three to populate ObserverResp.ClockNaive / ClockSkew* fields.
	mustCol("observers", "clock_skew_seconds")
	mustCol("observers", "clock_skew_count_24h")
	mustCol("observers", "clock_last_naive_at")
	// Issue #1290: firmware 1.16 publishes a `repeat: on|off` flag in
	// the MQTT /status JSON. Ingestor persists it as can_relay; server
	// reads it to filter listener-only observers out of the path-hop
	// disambiguator candidate set. Default 1 preserves prior behavior
	// for legacy observers that never sent the field.
	mustCol("observers", "can_relay")
	// Issue #1290 follow-up (PR #1624 MAJOR-2): tri-state badge. The
	// can_relay column defaults to 1 at INSERT, so we cannot distinguish
	// "firmware confirmed repeater" from "legacy observer that never
	// sent a repeat field". can_relay_seen=1 means the ingestor wrote
	// an explicit value; can_relay_seen=0 means leave the UI badge
	// unset (unknown state).
	mustCol("observers", "can_relay_seen")
	// observations.observer_idx references observers.idx, the explicit key
	// column of the Postgres schema.
	mustCol("observers", "idx")

	if len(missing) > 0 {
		return fmt.Errorf("schema not migrated by ingestor; restart ingestor first. missing: %s",
			strings.Join(missing, ", "))
	}
	return nil
}

// SoftDeleteBlacklistedObservers marks the given observer IDs as
// inactive=1 (case-insensitive match). Returns count affected.
// Writer-side helper; ingestor calls it at startup with the operator
// blacklist (read from config).
func SoftDeleteBlacklistedObservers(rw *sql.DB, blacklist []string) (int64, error) {
	placeholders := make([]string, 0, len(blacklist))
	args := make([]interface{}, 0, len(blacklist))
	for _, pk := range blacklist {
		t := strings.TrimSpace(pk)
		if t == "" {
			continue
		}
		placeholders = append(placeholders, "LOWER(?)")
		args = append(args, t)
	}
	if len(placeholders) == 0 {
		return 0, nil
	}
	q := "UPDATE observers SET inactive = 1 WHERE LOWER(id) IN (" +
		strings.Join(placeholders, ",") + ") AND (inactive IS NULL OR inactive = 0)"
	res, err := rw.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
