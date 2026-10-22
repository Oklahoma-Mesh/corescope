package main

import (
	"testing"
	"time"

	"github.com/meshcore-analyzer/dbschema"
)

// TestNeighborGraphRecomputerLoadsSnapshot enforces #1287 Option 4:
// the server LOADS its in-memory neighbor graph from the database
// snapshot the ingestor writes. After a write to neighbor_edges (here
// done synthetically), the recomputer's atomic-swap must reflect it.
func TestNeighborGraphRecomputerLoadsSnapshot(t *testing.T) {
	d, rw := openTestDBWithWriter(t)

	// Stage one edge.
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := rw.Exec(
		`INSERT INTO neighbor_edges (node_a, node_b, count, last_seen) VALUES (?, ?, ?, ?)`,
		"aaa", "bbb", 5, now,
	); err != nil {
		t.Fatal(err)
	}

	// The server refreshes via the recomputer.
	store := &PacketStore{db: d}
	store.graph.Store(NewNeighborGraph())

	store.refreshNeighborGraphFromSnapshot()
	g := store.graph.Load()
	if g == nil {
		t.Fatal("graph nil after refresh")
	}
	if got := len(g.AllEdges()); got != 1 {
		t.Fatalf("expected 1 edge after first refresh, got %d", got)
	}

	// Add another row, refresh, assert the new total.
	if _, err := rw.Exec(
		`INSERT INTO neighbor_edges (node_a, node_b, count, last_seen) VALUES (?, ?, ?, ?)`,
		"ccc", "ddd", 2, now,
	); err != nil {
		t.Fatal(err)
	}
	store.refreshNeighborGraphFromSnapshot()
	g = store.graph.Load()
	if got := len(g.AllEdges()); got != 2 {
		t.Fatalf("expected 2 edges after second refresh, got %d", got)
	}
}

// TestServerStartupRequiresMigratedSchema enforces #1287: the server
// MUST refuse to start if the ingestor hasn't run schema migrations.
// AssertReady on a DB missing the required columns returns an error
// listing every missing surface; main.go then calls log.Fatalf.
func TestServerStartupRequiresMigratedSchema(t *testing.T) {
	// Start from the full schema and take away surfaces dbschema asserts,
	// as if the ingestor had not created them yet.
	d, rw := openTestDBWithWriter(t)
	for _, s := range []string{
		`DROP TABLE neighbor_edges`,
		`ALTER TABLE observers DROP COLUMN last_packet_at`,
		`ALTER TABLE nodes DROP COLUMN foreign_advert`,
	} {
		if _, err := rw.Exec(s); err != nil {
			t.Fatal(err)
		}
	}

	// The package-level dbschema.AssertReady requires every missing
	// surface to be reported. We hit it directly through the same
	// path main.go uses.
	if err := assertReadyForTest(d); err == nil {
		t.Fatal("expected AssertReady to fail against an unmigrated DB; server would have started against an incomplete schema")
	}
}

// assertReadyForTest is the same call main.go makes — declared here so
// the test stays decoupled from any future inlining or rename.
func assertReadyForTest(d *DB) error {
	return dbschemaAssertReadyShim(d)
}

// dbschemaAssertReadyShim wraps the package import so tests don't
// directly depend on the import being present (production wires it
// via main.go).
func dbschemaAssertReadyShim(d *DB) error { return dbschema.AssertReadyDialect(d.conn, d.dialect) }
