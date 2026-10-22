// Package neighborstore owns neighbor_edges, the persisted neighbour graph
// (one row per observed pair of adjacent nodes, node_a <= node_b), on both
// databases: the ingestor's edge upsert, the Postgres schema and the copy.
// Its other statements (prune, watermark, the server's loads) differ only in
// placeholders and stay with their callers (D17).
package neighborstore

import (
	"database/sql"

	"github.com/meshcore-analyzer/store/dialect"
	"github.com/meshcore-analyzer/store/pgcopy"
)

// UpsertEdgeSQL records one sighting of an edge: a new edge starts at count
// 1, a known one counts up and keeps the later last_seen. Arguments: node_a,
// node_b, last_seen. The stored row's columns are qualified (Postgres finds
// them ambiguous bare), and SQLite's two-argument MAX is GREATEST on Postgres.
// They differ only when the stored last_seen is NULL, which no edge written
// here has.
func UpsertEdgeSQL(d dialect.Dialect) string {
	later := "MAX(neighbor_edges.last_seen, excluded.last_seen)"
	if d == dialect.Postgres {
		later = "GREATEST(neighbor_edges.last_seen, excluded.last_seen)"
	}
	return `INSERT INTO neighbor_edges (node_a, node_b, count, last_seen)
		VALUES (?, ?, 1, ?)
		ON CONFLICT(node_a, node_b) DO UPDATE SET
		  count = neighbor_edges.count + 1,
		  last_seen = ` + later
}

// PostgresDDL creates neighbor_edges as internal/dbschema does on SQLite.
const PostgresDDL = `
CREATE TABLE IF NOT EXISTS neighbor_edges (
	node_a    TEXT NOT NULL,
	node_b    TEXT NOT NULL,
	count     INTEGER DEFAULT 1,
	last_seen TEXT,
	PRIMARY KEY (node_a, node_b)
);
`

// CopyToPostgres copies neighbor_edges from a SQLite analyzer DB into an
// empty Postgres table created from PostgresDDL. Returns the rows copied.
func CopyToPostgres(src, dst *sql.DB) (int64, error) {
	tx, err := dst.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n, err := pgcopy.Table(src, tx, "neighbor_edges", "node_a, node_b, count, last_seen", "ssis", "node_a, node_b")
	if err != nil {
		return n, err
	}
	return n, tx.Commit()
}
