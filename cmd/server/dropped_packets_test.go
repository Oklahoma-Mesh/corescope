package main

import "testing"

// createDroppedPacketsTable adds the table the ingestor's dropped_packets_v1
// migration creates; setupTestDB does not.
func createDroppedPacketsTable(t *testing.T, db *DB) {
	t.Helper()
	if _, err := db.conn.Exec(`CREATE TABLE dropped_packets (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		hash TEXT, raw_hex TEXT, reason TEXT NOT NULL,
		observer_id TEXT, observer_name TEXT, node_pubkey TEXT, node_name TEXT,
		dropped_at DATETIME DEFAULT CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
}

func TestGetSignatureDropCountWithoutTable(t *testing.T) {
	db := setupTestDB(t)
	if n := db.GetSignatureDropCount(); n != 0 {
		t.Fatalf("count without table = %d, want 0", n)
	}
}

func TestGetDroppedPacketsShape(t *testing.T) {
	db := setupTestDB(t)
	createDroppedPacketsTable(t, db)

	got, err := db.GetDroppedPackets(0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("empty table: got %#v, want an empty non-nil slice", got)
	}

	for _, q := range []string{
		`INSERT INTO dropped_packets (hash, raw_hex, reason, observer_id, node_pubkey, dropped_at)
			VALUES ('h1', NULL, 'bad signature', 'OBS', 'abcd', '2026-10-20 10:00:00')`,
		`INSERT INTO dropped_packets (hash, raw_hex, reason, observer_id, node_pubkey, dropped_at)
			VALUES ('h2', 'beef', 'bad signature', 'OBS', 'ef01', '2026-10-20 11:00:00')`,
	} {
		if _, err := db.conn.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	got, err = db.GetDroppedPackets(10, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0]["hash"] != "h2" || got[1]["hash"] != "h1" {
		t.Fatalf("want h2 then h1, got %#v", got)
	}
	// dropped_at comes back in RFC 3339, as /api has always returned it.
	if got[0]["dropped_at"] != "2026-10-20T11:00:00Z" {
		t.Fatalf("dropped_at = %v", got[0]["dropped_at"])
	}
	// raw_hex is present only when stored.
	if got[0]["raw_hex"] != "beef" {
		t.Fatalf("raw_hex = %v", got[0]["raw_hex"])
	}
	if _, ok := got[1]["raw_hex"]; ok {
		t.Fatalf("raw_hex key present for a NULL raw_hex: %#v", got[1])
	}
	if got[1]["observer_name"] != nil {
		t.Fatalf("NULL observer_name = %v, want nil", got[1]["observer_name"])
	}

	if byNode, _ := db.GetDroppedPackets(10, "", "abcd"); len(byNode) != 1 || byNode[0]["hash"] != "h1" {
		t.Fatalf("node filter: %#v", byNode)
	}
	if n := db.GetSignatureDropCount(); n != 2 {
		t.Fatalf("count = %d, want 2", n)
	}
}
