package dbschema

import (
	"strings"
	"testing"

	"github.com/meshcore-analyzer/store/dialect"
)

// A database the ingestor has not created yet must fail the server's check,
// naming what is missing, so the operator knows to start the ingestor first.
func TestAssertReadyDialect_ReportsMissingSchema(t *testing.T) {
	db := pgTestSchema(t)
	err := AssertReadyDialect(db, dialect.Postgres)
	if err == nil {
		t.Fatal("an empty database passed the schema check")
	}
	for _, want := range []string{"table:neighbor_edges", "observations.resolved_path", "observers.can_relay_seen"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}
}

// A blacklisted observer is hidden case-insensitively, once.
func TestSoftDeleteBlacklistedObservers(t *testing.T) {
	db := pgTestSchema(t)
	if _, err := db.Exec(`CREATE TABLE observers (id TEXT PRIMARY KEY, inactive INTEGER DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO observers (id) VALUES ('AABB'), ('ccdd')`); err != nil {
		t.Fatal(err)
	}
	n, err := SoftDeleteBlacklistedObservers(db, []string{"aabb", " ", "EEFF"})
	if err != nil || n != 1 {
		t.Fatalf("soft-deleted %d, err %v; want 1", n, err)
	}
	if n, _ := SoftDeleteBlacklistedObservers(db, []string{"aabb"}); n != 0 {
		t.Errorf("second run soft-deleted %d again", n)
	}
	var inactive int
	db.QueryRow(`SELECT inactive FROM observers WHERE id = 'ccdd'`).Scan(&inactive)
	if inactive != 0 {
		t.Error("an observer not on the blacklist was hidden")
	}
}
