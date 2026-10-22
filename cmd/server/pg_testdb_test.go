package main

import (
	"database/sql"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/meshcore-analyzer/pgconn"
	"github.com/meshcore-analyzer/store/migrate"
)

// openPostgresTestDB opens the server's DB on an empty analyzer schema of
// its own in CORESCOPE_TEST_PG_DSN, dropped after the test. The second
// result is a writable connection to the same schema, for seeding rows.
func openPostgresTestDB(t *testing.T) (*DB, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("CORESCOPE_TEST_PG_DSN not set")
	}
	admin, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("srv_%d", rand.Int63())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()

	w, err := pgconn.Open(u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	if _, err := w.Exec(migrate.PostgresSchema); err != nil {
		t.Fatal(err)
	}
	db, err := OpenPostgres(u.String(), filepath.Join(t.TempDir(), "meshcore.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, w
}
