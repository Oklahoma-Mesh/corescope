// Package neighborstore owns neighbor_edges, the persisted neighbour graph
// (one row per observed pair of adjacent nodes, node_a <= node_b): the
// ingestor's edge upsert and the schema. Its other statements (prune,
// watermark, the server's loads) stay with their callers (D17).
package neighborstore

import "github.com/meshcore-analyzer/store/dialect"

// UpsertEdgeSQL records one sighting of an edge: a new edge starts at count
// 1, a known one counts up and keeps the later last_seen. Arguments: node_a,
// node_b, last_seen. The stored row's columns are qualified (Postgres finds
// them ambiguous bare). GREATEST skips a NULL stored last_seen, which no edge
// written here has.
func UpsertEdgeSQL(d dialect.Dialect) string {
	return `INSERT INTO neighbor_edges (node_a, node_b, count, last_seen)
		VALUES (?, ?, 1, ?)
		ON CONFLICT(node_a, node_b) DO UPDATE SET
		  count = neighbor_edges.count + 1,
		  last_seen = GREATEST(neighbor_edges.last_seen, excluded.last_seen)`
}

// PostgresDDL creates neighbor_edges.
const PostgresDDL = `
CREATE TABLE IF NOT EXISTS neighbor_edges (
	node_a    TEXT NOT NULL,
	node_b    TEXT NOT NULL,
	count     INTEGER DEFAULT 1,
	last_seen TEXT,
	PRIMARY KEY (node_a, node_b)
);
`
