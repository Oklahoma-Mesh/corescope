package main

import (
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/meshcore-analyzer/pgconn"
)

// TestCopyRealDatabase copies a real analyzer database (CORESCOPE_REHEARSAL_DB)
// into a throwaway schema of CORESCOPE_TEST_PG_DSN, then checks that a second
// copy into the now filled schema is refused.
func TestCopyRealDatabase(t *testing.T) {
	path, dsn := os.Getenv("CORESCOPE_REHEARSAL_DB"), os.Getenv("CORESCOPE_TEST_PG_DSN")
	if path == "" || dsn == "" {
		t.Skip("CORESCOPE_REHEARSAL_DB and CORESCOPE_TEST_PG_DSN not both set")
	}
	admin, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := fmt.Sprintf("topg_%d", rand.Int63())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP SCHEMA " + schema + " CASCADE")
	u, _ := url.Parse(dsn)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()

	if err := run(path, "", u.String(), t.Logf); err != nil {
		t.Fatal(err)
	}
	err = run(path, "", u.String(), t.Logf)
	if err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("second copy into a filled database: %v, want a refusal", err)
	}
}

func TestRefusesMissingFile(t *testing.T) {
	if err := run("/nonexistent/meshcore.db", "", "postgres://localhost/x", t.Logf); err == nil {
		t.Fatal("a missing SQLite file was accepted")
	}
}
