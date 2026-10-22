// Package migrate lists the analyzer database's tables: PostgresSchema
// creates every one of them, in dependency order. The ingestor creates any
// missing table from it at startup (D23), and cmd/topostgres creates the
// target's schema from it before the one-time data copy.
package migrate

import (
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

// PostgresSchema creates every table. transmissions comes first:
// tx_rewrite_feed and advert_route_evidence reference it.
const PostgresSchema = txstore.PostgresDDL + nodestore.PostgresDDL + observerstore.PostgresDDL +
	obsmetrics.PostgresDDL + dropped.PostgresDDL + rewritefeed.PostgresDDL +
	clientrx.PostgresReceptionsDDL + clientrx.PostgresRfDDL + declregions.PostgresDDL + advertevidence.PostgresDDL +
	neighborstore.PostgresDDL + ingeststate.PostgresDDL + clientnames.PostgresDDL + handoff.PostgresDDL
