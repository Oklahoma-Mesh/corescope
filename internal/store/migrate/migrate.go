// Package migrate lists the tables that run on Postgres so far: their schema
// and their SQLite-to-Postgres copies, in dependency order. The migration
// rehearsal, the server's Postgres parity test and the data migration tool
// all start here, so a newly ported table is added once.
package migrate

import (
	"database/sql"

	"github.com/meshcore-analyzer/store/advertevidence"
	"github.com/meshcore-analyzer/store/clientrx"
	"github.com/meshcore-analyzer/store/declregions"
	"github.com/meshcore-analyzer/store/dropped"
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
	neighborstore.PostgresDDL + ingeststate.PostgresDDL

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
	{"ingestor bookkeeping", []string{"scope_match_totals", "key_backfill_state", "key_backfill_done", "_migrations", "_async_migrations"},
		ingeststate.CopyToPostgres},
}

