package main

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/meshcore-analyzer/store/migrate"
)

// step copies one table group in one Postgres transaction.
type step struct {
	name   string
	tables []table
}

const (
	nodeCols = "public_key, name, role, lat, lon, last_seen, first_seen, advert_count, battery_mv, " +
		"temperature_c, foreign_advert, default_scope, multibyte_sup, multibyte_evidence, configured_scope, configured_scope_at"
	nodeKinds    = "sssffssiifisisss"
	observerCols = "id, name, iata, last_seen, first_seen, packet_count, model, firmware, client_version, radio, " +
		"battery_mv, uptime_secs, noise_floor, inactive, last_packet_at, clock_skew_seconds, clock_skew_count_24h, " +
		"clock_last_naive_at, can_relay, can_relay_seen"
	metricCols  = "noise_floor, tx_air_secs, rx_air_secs, recv_errors, battery_mv, packets_sent, packets_recv"
	droppedCols = "id, hash, raw_hex, reason, observer_id, observer_name, node_pubkey, node_name"
)

// analyzerSteps copies every table of the analyzer database, referenced
// tables first. observation_hops is left out: the ingestor rebuilds it.
var analyzerSteps = []step{
	{"transmissions + observations", []table{
		{name: "transmissions", cols: "id, raw_hex, hash, first_seen, route_type, payload_type, payload_version, decoded_json, " +
			"from_pubkey, last_seen, created_at, channel_hash, scope_name, code1, code2",
			kinds: "isssiiississsss", order: "id", identity: "id"},
		// SQLite spells the column bare; the Postgres side quotes it.
		{name: "observations",
			selects: "id, transmission_id, observer_idx, direction, snr, rssi, score, path_json, timestamp, resolved_path, raw_hex",
			cols:    `id, transmission_id, observer_idx, direction, snr, rssi, score, path_json, "timestamp", resolved_path, raw_hex`,
			kinds:   "iiisffisiss", order: "id", identity: "id"},
	}},
	{"nodes + inactive_nodes", []table{
		{name: "nodes", cols: nodeCols, kinds: nodeKinds, order: "public_key"},
		{name: "inactive_nodes", cols: nodeCols, kinds: nodeKinds, order: "public_key"},
	}},
	// Each observer's rowid becomes its idx, so every observation keeps
	// pointing at the same observer (D9).
	{"observers", []table{
		{name: "observers", selects: "rowid, " + observerCols, cols: "idx, " + observerCols,
			kinds: "isssssissssiifisiisii", order: "rowid", identity: "idx"},
	}},
	{"observer_metrics", []table{
		{name: "observer_metrics", selects: "observer_id, timestamp, " + metricCols, cols: `observer_id, "timestamp", ` + metricCols,
			kinds: "ssfiiiiii", order: "observer_id, timestamp"},
	}},
	// dropped_at is read with CAST(... AS TEXT): selected bare, the driver
	// would turn the DATETIME column into time.Time and the copy would store
	// the RFC 3339 form instead of what SQLite holds.
	{"dropped_packets", []table{
		{name: "dropped_packets", selects: droppedCols + ", CAST(dropped_at AS TEXT)", cols: droppedCols + ", dropped_at",
			kinds: "issssssss", order: "id", identity: "id"},
	}},
	{"tx_rewrite_feed", []table{
		{name: "tx_rewrite_feed", cols: "id, tx_id, created_at", kinds: "iii", order: "id", identity: "id"},
	}},
	{"client_receptions + client_observers", []table{
		{name: "client_receptions", cols: "id, rx_pubkey, heard_key, heard_keylen, rssi, snr, lat, lon, pos_acc_m, rx_at, ingested_at, src",
			kinds: "issiiffffsss", order: "id", identity: "id"},
		{name: "client_observers", cols: "pubkey, name, last_seen", kinds: "sss", order: "pubkey"},
	}},
	{"client_rf_samples + client_rx_observations", []table{
		{name: "client_rx_observations",
			cols: "id, rx_pubkey, rx_at, ingested_at, pkt_hash, route_type, payload_type, code1, code2, scope_name, hash_size, " +
				"hop_count, path_json, forwarder, snr, rssi, lat, lon, pos_acc_m",
			kinds: "issssiisssiissfifff", order: "id", identity: "id"},
		{name: "client_rf_samples",
			cols: "id, rx_pubkey, sampled_at, ingested_at, lat, lon, pos_acc_m, stationary, uptime_secs, battery_mv, queue_len, " +
				"errors, noise_floor, last_rssi, last_snr, tx_air_secs, rx_air_secs, recv, sent, flood_rx, direct_rx, flood_tx, " +
				"direct_tx, recv_errors",
			kinds: "isssfffiiiiiiifiiiiiiiii", order: "id", identity: "id"},
	}},
	{"node_declared_regions", []table{
		{name: "node_declared_regions",
			cols:  "id, target, rx_pubkey, observed_at, ingested_at, regions_csv, truncated, lat, lon, pos_acc_m, repeater_clock",
			kinds: "isssssifffi", order: "id", identity: "id"},
	}},
	// The evidence backfill's progress row comes along, so the copy starts
	// with the backfill complete.
	{"advert_route_evidence + backfill", []table{
		{name: "advert_route_evidence", cols: "id, tx_id, bit", kinds: "iii", order: "id", identity: "id"},
		{name: "advert_evidence_backfill", cols: "id, tx_cursor, obs_cursor", kinds: "iii", order: "id"},
	}},
	{"neighbor_edges", []table{
		{name: "neighbor_edges", cols: "node_a, node_b, count, last_seen", kinds: "ssis", order: "node_a, node_b"},
	}},
	// Absent from a source older than upstream v3.16; the ingestor then seeds
	// observer_radios from observers.radio on its first start.
	{"observer radio history + neighbor reports", []table{
		{name: "observer_radios", cols: "id, observer_id, radio_id, radio, first_seen, last_seen",
			kinds: "isssss", order: "id", identity: "id", optional: true},
		{name: "observation_radios", cols: "observation_id, radio_id", kinds: "is", order: "observation_id", optional: true},
		{name: "observer_neighbor_reports",
			cols:  "observer_id, received_at, reported_at, neighbor_count, queried_neighbors, self_scopes, self_default_scope, neighbors_json",
			kinds: "sssiisss", order: "observer_id", optional: true},
	}},
	{"client_node_names", []table{
		{name: "client_node_names", cols: "id, target, rx_pubkey, observed_at, ingested_at, name, lat, lon, pos_acc_m, repeater_clock",
			kinds: "isssssfffi", order: "id", identity: "id", optional: true},
	}},
	{"ingestor bookkeeping", []table{
		{name: "scope_match_totals", cols: "id, since_unix, unique_matches, explicit_over_derived, ambiguous, none_matches, updated_unix",
			kinds: "iiiiiii", order: "id", optional: true},
		{name: "key_backfill_state", cols: "kind, run_fp, cursor, upper, rewritten, started_at", kinds: "ssiiii", order: "kind", optional: true},
		{name: "key_backfill_done", cols: "kind, key_fp, done_at", kinds: "ssi", order: "kind, key_fp", optional: true},
		{name: "_migrations", cols: "name", kinds: "s", order: "name", optional: true},
		{name: "_async_migrations", cols: "name, status, started_at, ended_at, error", kinds: "sssss", order: "name", optional: true},
	}},
}

// copyAnalyzer copies a SQLite analyzer database into an empty Postgres
// database: it checks that the source is complete, consistent and finished
// migrating (checkSource) and that the target is empty, creates the schema,
// copies every step and checks each table's row count on both sides. logf
// reports progress. A failure part-way leaves a partly filled target, which
// a rerun refuses; drop and recreate the database first.
func copyAnalyzer(src, dst *sql.DB, logf func(format string, args ...interface{})) error {
	if err := checkSource(src); err != nil {
		return err
	}
	if err := checkTargetEmpty(dst, analyzerSteps); err != nil {
		return err
	}
	if n, err := sourceCount(src, "observation_hops"); err == nil && n > 0 {
		logf("observation_hops: %d rows not copied; with retention.hopIndexDays set the ingestor rebuilds the index", n)
	}
	if _, err := dst.Exec(migrate.PostgresSchema); err != nil {
		return fmt.Errorf("creating the schema: %w", err)
	}
	if err := copySteps(src, dst, analyzerSteps, logf); err != nil {
		return err
	}
	// Fresh tables have no planner statistics until autoanalyze gets to them.
	if _, err := dst.Exec(`ANALYZE`); err != nil {
		return fmt.Errorf("ANALYZE: %w", err)
	}
	return nil
}

// copySteps runs each step in its own Postgres transaction, then checks every
// table's row count on both sides.
func copySteps(src, dst *sql.DB, steps []step, logf func(format string, args ...interface{})) error {
	for _, st := range steps {
		var want int64
		for _, t := range st.tables {
			n, err := sourceCount(src, t.name)
			if err != nil {
				return err
			}
			want += n
		}
		start := time.Now()
		n, err := copyStep(src, dst, st)
		if err != nil {
			return fmt.Errorf("%s: %w", st.name, err)
		}
		if n != want {
			return fmt.Errorf("%s: copied %d rows of %d", st.name, n, want)
		}
		logf("%-44s %9d rows  %v", st.name, n, time.Since(start).Round(time.Millisecond))
	}
	for _, st := range steps {
		for _, t := range st.tables {
			a, err := sourceCount(src, t.name)
			if err != nil {
				return err
			}
			var b int64
			if err := dst.QueryRow(`SELECT COUNT(*) FROM ` + t.name).Scan(&b); err != nil {
				return fmt.Errorf("counting %s on Postgres: %w", t.name, err)
			}
			if a != b {
				return fmt.Errorf("%s: %d rows in SQLite, %d in Postgres", t.name, a, b)
			}
		}
	}
	return nil
}

// copyStep copies a step's tables in one transaction, skipping an optional
// table the source lacks. Returns the rows copied.
func copyStep(src, dst *sql.DB, st step) (int64, error) {
	tx, err := dst.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var total int64
	for _, t := range st.tables {
		if t.optional {
			ok, err := sourceHas(src, t.name)
			if err != nil {
				return total, err
			}
			if !ok {
				continue
			}
		}
		n, err := copyTable(src, tx, t)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, tx.Commit()
}

// checkSource refuses a SQLite analyzer database the copy cannot read or
// Postgres would not accept: a table or column the copy reads is missing (an
// older schema), a foreign key is violated (Postgres enforces what SQLite may
// not have), or an async migration (_async_migrations) is not done. Run the
// last SQLite build's ingestor on the file until its migrations finish first.
func checkSource(src *sql.DB) error {
	if err := checkSourceTables(src, analyzerSteps); err != nil {
		return err
	}
	rows, err := src.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("foreign key check: %w", err)
	}
	var bad []string
	for rows.Next() {
		var table, parent string
		var rowid, fkid sql.NullInt64
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			rows.Close()
			return err
		}
		if len(bad) < 5 {
			bad = append(bad, fmt.Sprintf("%s row %d -> %s", table, rowid.Int64, parent))
		}
	}
	rows.Close()
	if len(bad) > 0 {
		return fmt.Errorf("foreign key violations in the source (first: %s)", strings.Join(bad, "; "))
	}
	if ok, err := sourceHas(src, "_async_migrations"); err != nil || !ok {
		return err
	}
	rows, err = src.Query(`SELECT name, status FROM _async_migrations WHERE status != 'done' ORDER BY name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var pending []string
	for rows.Next() {
		var name, status string
		if err := rows.Scan(&name, &status); err != nil {
			return err
		}
		pending = append(pending, name+" ("+status+")")
	}
	if len(pending) > 0 {
		return fmt.Errorf("unfinished migrations in the source: %s; run the last SQLite build's ingestor on it until they finish",
			strings.Join(pending, ", "))
	}
	return rows.Err()
}

// checkSourceTables refuses a source missing a table the steps copy (an
// optional one may be absent) or a column they read, naming every miss.
func checkSourceTables(src *sql.DB, steps []step) error {
	var missing []string
	for _, st := range steps {
		for _, t := range st.tables {
			ok, err := sourceHas(src, t.name)
			if err != nil {
				return err
			}
			if !ok {
				if !t.optional {
					missing = append(missing, "table "+t.name)
				}
				continue
			}
			rows, err := src.Query("SELECT " + t.sourceSelects() + " FROM " + t.name + " LIMIT 0")
			if err != nil {
				missing = append(missing, t.name+": "+err.Error())
				continue
			}
			rows.Close()
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the source is not at the last SQLite build's schema (run that build's ingestor on it first): %s",
			strings.Join(missing, "; "))
	}
	return nil
}

// checkTargetEmpty refuses a Postgres database that already holds rows in
// any table the steps would fill.
func checkTargetEmpty(dst *sql.DB, steps []step) error {
	for _, st := range steps {
		for _, t := range st.tables {
			var exists bool
			if err := dst.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, t.name).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				continue
			}
			var n int64
			if err := dst.QueryRow(`SELECT COUNT(*) FROM ` + t.name).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return fmt.Errorf("the target already has %d rows in %s; copy only into an empty database", n, t.name)
			}
		}
	}
	return nil
}

// sourceHas reports whether the SQLite source has a table.
func sourceHas(src *sql.DB, table string) (bool, error) {
	var n int
	err := src.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n)
	return n > 0, err
}

// sourceCount counts a SQLite table's rows, 0 when it does not exist.
func sourceCount(src *sql.DB, table string) (int64, error) {
	ok, err := sourceHas(src, table)
	if err != nil || !ok {
		return 0, err
	}
	var n int64
	err = src.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n)
	return n, err
}
