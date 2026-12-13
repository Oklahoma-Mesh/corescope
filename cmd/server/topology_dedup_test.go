package main

import (
	"fmt"
	"testing"
	"time"
)

// topologyDedupDB is the topology tests' database: the given repeaters, and
// observer obs1. The returned function stores count ADVERTs, each heard once
// by obs1 on path, a minute apart from 2026-01-01.
func topologyDedupDB(t *testing.T, repeaters map[string]string) (*DB, func(path string, count int)) {
	t.Helper()
	db := setupTestDB(t)
	exec := func(s string, args ...interface{}) {
		t.Helper()
		if _, err := db.conn.Exec(s, args...); err != nil {
			t.Fatalf("SQL exec failed: %v\nSQL: %s", err, s)
		}
	}
	exec(`INSERT INTO observers (id, name, iata) VALUES ('obs1', 'Obs1', '')`)
	for pk, name := range repeaters {
		exec(`INSERT INTO nodes (public_key, name, role) VALUES (?, ?, 'Repeater')`, pk, name)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	txID := 1
	return db, func(path string, count int) {
		for i := 0; i < count; i++ {
			ts := base.Add(time.Duration(txID) * time.Minute)
			exec("INSERT INTO transmissions (id, raw_hex, hash, first_seen, last_seen, route_type, payload_type, payload_version, decoded_json) VALUES (?, ?, ?, ?, ?, 0, 4, 1, ?)",
				txID, "aabb", fmt.Sprintf("h%04d", txID), ts.Format(time.RFC3339), ts.Unix(), fmt.Sprintf(`{"pubKey":"pk%04d"}`, txID))
			exec("INSERT INTO observations (id, transmission_id, observer_idx, direction, snr, rssi, score, path_json, timestamp) SELECT ?, ?, idx, ?, ?, ?, ?, ?, ? FROM observers WHERE id = 'obs1'",
				txID, txID, "RX", -10.0, -80.0, 5, path, ts.Unix())
			txID++
		}
	}
}

// TestTopologyDedup_RepeatersMergeByPubkey verifies that topRepeaters
// merges entries whose hop prefixes resolve unambiguously to the same node.
func TestTopologyDedup_RepeatersMergeByPubkey(t *testing.T) {
	// AQUA: pubkey starts with 0735bc...
	// BETA: pubkey starts with 99aabb...
	db, insertTx := topologyDedupDB(t, map[string]string{
		"0735bc6dda4d1122aabbccdd": "AQUA",
		"99aabb001122334455667788": "BETA",
	})

	// Create packets (all hops of one path share a hash size, as on air):
	// - 10 packets with 2-byte path ["0735", "99aa"]
	// - 5 packets with 3-byte path ["0735bc", "99aabb"]
	// - 3 packets with 1-byte path ["07", "99"]: unique here, and named at
	//   the pathTrust of 1 byte this test sets (the default, 2, ignores them)
	insertTx(`["0735","99aa"]`, 10)
	insertTx(`["0735bc","99aabb"]`, 5)
	insertTx(`["07","99"]`, 3)

	// AQUA appears as "0735" (10x), "0735bc" (5x) and "07" (3x), each a
	// prefix only it has = 18. Same for BETA. Each appears ONCE.

	store := NewPacketStore(db, &PacketStoreConfig{MaxMemoryMB: 100})
	trustOneByteHops(store)
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}

	result := store.computeAnalyticsTopology("", "", TimeWindow{})
	topRepeaters := result["topRepeaters"].([]map[string]interface{})

	// Build a map of pubkey → total count from topRepeaters
	pubkeyCounts := map[string]int{}
	for _, entry := range topRepeaters {
		pk, _ := entry["pubkey"].(string)
		if pk == "" {
			continue
		}
		pubkeyCounts[pk] += entry["count"].(int)
	}

	// Each pubkey should appear exactly once in topRepeaters
	aquaEntries := 0
	betaEntries := 0
	for _, entry := range topRepeaters {
		pk, _ := entry["pubkey"].(string)
		if pk == "0735bc6dda4d1122aabbccdd" {
			aquaEntries++
		}
		if pk == "99aabb001122334455667788" {
			betaEntries++
		}
	}

	if aquaEntries != 1 {
		t.Errorf("AQUA should appear exactly once in topRepeaters after dedup, got %d entries", aquaEntries)
		for _, e := range topRepeaters {
			t.Logf("  entry: hop=%v name=%v pubkey=%v count=%v", e["hop"], e["name"], e["pubkey"], e["count"])
		}
	}
	if betaEntries != 1 {
		t.Errorf("BETA should appear exactly once in topRepeaters after dedup, got %d entries", betaEntries)
	}

	// Check that the merged count is correct (18 each)
	if c := pubkeyCounts["0735bc6dda4d1122aabbccdd"]; c != 18 {
		t.Errorf("AQUA total count should be 18, got %d", c)
	}
	if c := pubkeyCounts["99aabb001122334455667788"]; c != 18 {
		t.Errorf("BETA total count should be 18, got %d", c)
	}
}

// TestTopologyDedup_AmbiguousPrefixDropped verifies that a path with a
// prefix matching several nodes names nobody: it is left out of
// topRepeaters, while the unique prefix of one of those nodes still counts.
func TestTopologyDedup_AmbiguousPrefixDropped(t *testing.T) {
	// Two nodes whose pubkeys share the 2-byte prefix "ab11": a collision.
	db, insertTx := topologyDedupDB(t, map[string]string{
		"ab11223344556677aabbccdd": "NODE_A",
		"ab11887766554433aabbccdd": "NODE_B",
	})
	insertTx(`["ab11"]`, 10)  // ambiguous (matches both NODE_A and NODE_B)
	insertTx(`["ab1122"]`, 5) // unambiguous (only NODE_A)

	store := NewPacketStore(db, &PacketStoreConfig{MaxMemoryMB: 100})
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}

	result := store.computeAnalyticsTopology("", "", TimeWindow{})
	topRepeaters := result["topRepeaters"].([]map[string]interface{})

	// "ab11" is ambiguous: no entry. "ab1122" is NODE_A's alone: count 5.
	foundAb1122 := false
	for _, entry := range topRepeaters {
		hop := entry["hop"].(string)
		count := entry["count"].(int)
		if hop == "ab11" {
			t.Errorf("ambiguous hop 'ab11' is listed (count %d), want it left out", count)
		}
		if hop == "ab1122" {
			foundAb1122 = true
			if count != 5 {
				t.Errorf("unambiguous hop 'ab1122' should have count=5, got %d", count)
			}
		}
	}
	if !foundAb1122 {
		t.Error("unambiguous hop 'ab1122' should be listed")
	}
	if got := result["avgHops"].(float64); got != 1 {
		t.Errorf("avgHops = %v, want 1: dropped paths still count in hop statistics", got)
	}
}

// TestTopologyDedup_PairsMergeByPubkey verifies that topPairs merges
// pair entries whose hops resolve unambiguously to the same node pair.
func TestTopologyDedup_PairsMergeByPubkey(t *testing.T) {
	db, insertTx := topologyDedupDB(t, map[string]string{
		"0735bc6dda4d1122aabbccdd": "AQUA",
		"99aabb001122334455667788": "BETA",
	})

	// 2-byte path ["0735","99aa"] 10 times and 3-byte ["0735bc","99aabb"]
	// 5 times both name AQUA|BETA: one pair with count=15.
	insertTx(`["0735","99aa"]`, 10)
	insertTx(`["0735bc","99aabb"]`, 5)

	store := NewPacketStore(db, &PacketStoreConfig{MaxMemoryMB: 100})
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}

	result := store.computeAnalyticsTopology("", "", TimeWindow{})
	topPairs := result["topPairs"].([]map[string]interface{})

	// Should have exactly 1 pair entry for AQUA-BETA with count=15
	aquaBetaPairs := 0
	totalCount := 0
	for _, entry := range topPairs {
		pkA, _ := entry["pubkeyA"].(string)
		pkB, _ := entry["pubkeyB"].(string)
		if (pkA == "0735bc6dda4d1122aabbccdd" && pkB == "99aabb001122334455667788") ||
			(pkA == "99aabb001122334455667788" && pkB == "0735bc6dda4d1122aabbccdd") {
			aquaBetaPairs++
			totalCount += entry["count"].(int)
		}
	}

	if aquaBetaPairs != 1 {
		t.Errorf("AQUA-BETA pair should appear exactly once after dedup, got %d entries", aquaBetaPairs)
		for _, e := range topPairs {
			t.Logf("  pair: hopA=%v hopB=%v count=%v pkA=%v pkB=%v", e["hopA"], e["hopB"], e["count"], e["pubkeyA"], e["pubkeyB"])
		}
	}
	if totalCount != 15 {
		t.Errorf("AQUA-BETA pair total count should be 15, got %d", totalCount)
	}
}
