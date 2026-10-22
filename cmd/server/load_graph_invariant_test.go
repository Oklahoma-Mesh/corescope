package main

import (
	"testing"
	"time"
)

// TestLoad_PanicsWhenGraphNotLoadedAndEdgesExist pins the startup-ordering
// invariant (munger R1 #2). Graph-load-before-packet-load is the entire
// premise of PR #1643's fix: without an in-memory neighbor graph, the
// path_json relay-hop fallback cannot resolve hops, so relay-node analytics
// history collapses. main.go currently does the right thing — but nothing
// asserts the ordering, so a future refactor could silently regress.
//
// Load() must panic when neighbor_edges has rows but s.graph.Load() returns
// nil. Fast-fail at startup beats silently-wrong attribution.
func TestLoad_PanicsWhenGraphNotLoadedAndEdgesExist(t *testing.T) {
	f := newFixtureDB(t)
	f.exec(t, `INSERT INTO neighbor_edges (node_a, node_b, count, last_seen) VALUES (?, ?, ?, ?)`,
		"aaa", "bbb", 5, time.Now().UTC().Format(time.RFC3339))
	d := f.open(t)

	// Deliberately DO NOT call store.graph.Store(...). s.graph.Load() returns
	// nil → the bug condition the invariant guard must catch.
	store := NewPacketStore(d, &PacketStoreConfig{RetentionHours: 72})

	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("Load() must panic when neighbor_edges has rows but graph is nil; got no panic")
		}
	}()
	_ = store.Load()
}
