// Package migrate lists the tables that run on Postgres so far: their schema
// and their SQLite-to-Postgres copies, in dependency order. The migration
// rehearsal, the server's Postgres parity test and the data migration tool
// all start here, so a newly ported table is added once.
package migrate

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/meshcore-analyzer/store/advertevidence"
	"github.com/meshcore-analyzer/store/clientnames"
	"github.com/meshcore-analyzer/store/clientrx"
	"github.com/meshcore-analyzer/store/declregions"
	"github.com/meshcore-analyzer/store/dropped"
	"github.com/meshcore-analyzer/store/handoff"
	"github.com/meshcore-analyzer/store/ingeststate"
	"github.com/meshcore-analyzer/store/neighborstore"
	"github.com/meshcore-analyzer/store/nodestore"
	"github.com/meshcore-analyzer/store/observerstore"
	"github.com/meshcore-analyzer/store/obsmetrics"
	"github.com/meshcore-analyzer/store/rewritefeed"
	"github.com/meshcore-analyzer/store/txstore"
)

// PostgresSchema creates every ported table. transmissions comes first:
// tx_rewrite_feed and advert_route_evidence reference it.
const PostgresSchema = txstore.PostgresDDL + nodestore.PostgresDDL + observerstore.PostgresDDL +
	obsmetrics.PostgresDDL + dropped.PostgresDDL + rewritefeed.PostgresDDL +
	clientrx.PostgresReceptionsDDL + clientrx.PostgresRfDDL + declregions.PostgresDDL + advertevidence.PostgresDDL +
	neighborstore.PostgresDDL + ingeststate.PostgresDDL + clientnames.PostgresDDL + handoff.PostgresDDL

// Step copies one table group. Tables lists the SQLite tables it copies, so a
// caller can count the source rows it should see.
type Step struct {
	Name   string
	Tables []string
	Copy   func(src, dst *sql.DB) (int64, error)
}

// Steps copies every ported table, referenced tables first. Each step runs
// in its own Postgres transaction and expects its tables empty.
var Steps = []Step{
	{"transmissions + observations", []string{"transmissions", "observations"}, txstore.CopyToPostgres},
	{"nodes + inactive_nodes", []string{"nodes", "inactive_nodes"}, nodestore.CopyToPostgres},
	{"observers", []string{"observers"}, observerstore.CopyToPostgres},
	{"observer_metrics", []string{"observer_metrics"}, obsmetrics.CopyToPostgres},
	{"dropped_packets", []string{"dropped_packets"}, dropped.CopyToPostgres},
	{"tx_rewrite_feed", []string{"tx_rewrite_feed"}, rewritefeed.CopyToPostgres},
	{"client_receptions + client_observers", []string{"client_receptions", "client_observers"}, clientrx.CopyReceptionsToPostgres},
	{"client_rf_samples + client_rx_observations", []string{"client_rf_samples", "client_rx_observations"}, clientrx.CopyRfToPostgres},
	{"node_declared_regions", []string{"node_declared_regions"}, declregions.CopyToPostgres},
	{"advert_route_evidence + backfill", []string{"advert_route_evidence", "advert_evidence_backfill"}, advertevidence.CopyToPostgres},
	{"neighbor_edges", []string{"neighbor_edges"}, neighborstore.CopyToPostgres},
	{"client_node_names", []string{"client_node_names"}, clientnames.CopyToPostgres},
	{"ingestor bookkeeping", []string{"scope_match_totals", "key_backfill_state", "key_backfill_done", "_migrations", "_async_migrations"},
		ingeststate.CopyToPostgres},
}

// Run copies a SQLite analyzer database into an empty Postgres database:
// it checks that the source is consistent and finished migrating
// (CheckSource) and that the target is empty (CheckTargetEmpty), creates the
// schema, runs every step, and checks each table's row count on both sides.
// logf reports progress. A failure part-way leaves a partly filled target,
// which a rerun refuses; drop and recreate the database first.
func Run(src, dst *sql.DB, logf func(format string, args ...interface{})) error {
	if err := CheckSource(src); err != nil {
		return err
	}
	if err := CheckTargetEmpty(dst); err != nil {
		return err
	}
	if n, err := sourceCount(src, "observation_hops"); err == nil && n > 0 {
		logf("observation_hops: %d rows not copied; with retention.hopIndexDays set the ingestor rebuilds the index", n)
	}
	if _, err := dst.Exec(PostgresSchema); err != nil {
		return fmt.Errorf("creating the schema: %w", err)
	}
	for _, st := range Steps {
		var want int64
		for _, table := range st.Tables {
			n, err := sourceCount(src, table)
			if err != nil {
				return err
			}
			want += n
		}
		start := time.Now()
		n, err := st.Copy(src, dst)
		if err != nil {
			return fmt.Errorf("%s: %w", st.Name, err)
		}
		if n != want {
			return fmt.Errorf("%s: copied %d rows of %d", st.Name, n, want)
		}
		logf("%-44s %9d rows  %v", st.Name, n, time.Since(start).Round(time.Millisecond))
	}
	for _, st := range Steps {
		for _, table := range st.Tables {
			a, err := sourceCount(src, table)
			if err != nil {
				return err
			}
			var b int64
			if err := dst.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&b); err != nil {
				return fmt.Errorf("counting %s on Postgres: %w", table, err)
			}
			if a != b {
				return fmt.Errorf("%s: %d rows in SQLite, %d in Postgres", table, a, b)
			}
		}
	}
	// Fresh tables have no planner statistics until autoanalyze gets to them.
	if _, err := dst.Exec(`ANALYZE`); err != nil {
		return fmt.Errorf("ANALYZE: %w", err)
	}
	return nil
}

// CheckSource refuses a SQLite database that Postgres would not accept or
// that is not finished migrating: foreign-key violations (Postgres enforces
// what SQLite may not have), or an async migration (_async_migrations) that
// is not done. Let the ingestor finish its migrations on the SQLite file
// before copying it.
func CheckSource(src *sql.DB) error {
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
	if n, err := sourceCount(src, "_async_migrations"); err != nil || n == 0 {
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
		return fmt.Errorf("unfinished migrations in the source: %s; run the ingestor on it until they finish", strings.Join(pending, ", "))
	}
	return rows.Err()
}

// CheckTargetEmpty refuses a Postgres database that already holds rows in
// any table Run would fill.
func CheckTargetEmpty(dst *sql.DB) error {
	for _, st := range Steps {
		for _, table := range st.Tables {
			var exists bool
			if err := dst.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				continue
			}
			var n int64
			if err := dst.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return fmt.Errorf("the target already has %d rows in %s; copy only into an empty database", n, table)
			}
		}
	}
	return nil
}

// sourceCount counts a SQLite table's rows, 0 when it does not exist (an
// older database without an optional table).
func sourceCount(src *sql.DB, table string) (int64, error) {
	var present int
	if err := src.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&present); err != nil {
		return 0, err
	}
	if present == 0 {
		return 0, nil
	}
	var n int64
	err := src.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n)
	return n, err
}
