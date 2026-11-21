package main

import "testing"

// TestHashMigrationCompleteReadsIngestorStatus pins /api/stats
// hashMigrationComplete to the ingestor's _async_migrations row (#1856):
// false until the row says done, then latched true.
func TestHashMigrationCompleteReadsIngestorStatus(t *testing.T) {
	db, w := openTestDBWithWriter(t)

	if db.hashMigrationComplete() {
		t.Fatal("missing row must read as not complete")
	}
	for _, status := range []string{"pending_async", "failed", "cancelled"} {
		if _, err := w.Exec(`INSERT INTO _async_migrations (name, status) VALUES (?, ?)
			ON CONFLICT (name) DO UPDATE SET status = excluded.status`,
			contentHashMigrationName, status); err != nil {
			t.Fatal(err)
		}
		if db.hashMigrationComplete() {
			t.Fatalf("status %q must read as not complete", status)
		}
	}

	if _, err := w.Exec(`UPDATE _async_migrations SET status = 'done' WHERE name = ?`, contentHashMigrationName); err != nil {
		t.Fatal(err)
	}
	if !db.hashMigrationComplete() {
		t.Fatal("done must read as complete")
	}

	// done is final, so the answer is latched and the table is not read again.
	if _, err := w.Exec(`DELETE FROM _async_migrations`); err != nil {
		t.Fatal(err)
	}
	if !db.hashMigrationComplete() {
		t.Fatal("complete must stay latched once seen")
	}
}
