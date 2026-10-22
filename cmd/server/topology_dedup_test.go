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

	// Create packets:
	// - 10 packets with path ["07", "99aa"] (short prefix for AQUA, medium for BETA)
	// - 5 packets with path ["0735bc", "99"] (medium prefix for AQUA, short for BETA)
	// - 3 packets with path ["0735bc6dda4d", "99aabb"] (long prefix for both)
	insertTx(`["07","99aa"]`, 10)
	insertTx(`["0735bc","99"]`, 5)
	insertTx(`["0735bc6d","99aabb"]`, 3)

	// Total: AQUA appears as "07" (10×), "0735bc" (5×), "0735bc6d" (3×) = 18 total
	// Total: BETA appears as "99aa" (10×), "99" (5×), "99aabb" (3×) = 18 total
	// After dedup, each should appear ONCE with count=18.

	store := NewPacketStore(db, &PacketStoreConfig{MaxMemoryMB: 100})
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

// TestTopologyDedup_AmbiguousPrefixNotMerged verifies that ambiguous short
// prefixes (matching multiple nodes) are NOT merged — they stay separate.
func TestTopologyDedup_AmbiguousPrefixNotMerged(t *testing.T) {
	// Two nodes whose pubkeys share the prefix "ab" — collision!
	db, insertTx := topologyDedupDB(t, map[string]string{
		"ab11223344556677aabbccdd": "NODE_A",
		"ab99887766554433aabbccdd": "NODE_B",
	})
	insertTx(`["ab"]`, 10)    // ambiguous (matches both NODE_A and NODE_B)
	insertTx(`["ab1122"]`, 5) // unambiguous (only NODE_A)

	store := NewPacketStore(db, &PacketStoreConfig{MaxMemoryMB: 100})
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}

	result := store.computeAnalyticsTopology("", "", TimeWindow{})
	topRepeaters := result["topRepeaters"].([]map[string]interface{})

	// "ab" is ambiguous — should NOT be merged with "ab1122"
	// We expect two separate entries: one for "ab" (count=10) and one for "ab1122" (count=5)
	foundAb := false
	foundAb1122 := false
	for _, entry := range topRepeaters {
		hop := entry["hop"].(string)
		count := entry["count"].(int)
		if hop == "ab" {
			foundAb = true
			if count != 10 {
				t.Errorf("ambiguous hop 'ab' should have count=10, got %d", count)
			}
		}
		if hop == "ab1122" {
			foundAb1122 = true
			if count != 5 {
				t.Errorf("unambiguous hop 'ab1122' should have count=5, got %d", count)
			}
		}
	}
	if !foundAb {
		t.Error("ambiguous hop 'ab' should remain as separate entry")
	}
	if !foundAb1122 {
		t.Error("unambiguous hop 'ab1122' should remain as separate entry (not merged with ambiguous 'ab')")
	}
}

// TestTopologyDedup_PairsMergeByPubkey verifies that topPairs merges
// pair entries whose hops resolve unambiguously to the same node pair.
func TestTopologyDedup_PairsMergeByPubkey(t *testing.T) {
	db, insertTx := topologyDedupDB(t, map[string]string{
		"0735bc6dda4d1122aabbccdd": "AQUA",
		"99aabb001122334455667788": "BETA",
	})

	// Path ["07","99aa"] → pair "07|99aa", 10 times
	// Path ["0735bc","99"] → pair "0735bc|99" but sorted = "0735bc|99", 5 times
	// Wait: pair sorting is by string comparison: "07" < "99aa", "0735bc" < "99"
	// After dedup both should merge to AQUA|BETA pair with count=15
	insertTx(`["07","99aa"]`, 10)
	insertTx(`["0735bc","99"]`, 5)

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
