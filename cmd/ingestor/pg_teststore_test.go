package main

import (
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/meshcore-analyzer/pgconn"
)

// The ingestor's tests run on Postgres: each store gets a schema of its own
// in the database CORESCOPE_TEST_PG_DSN names (one the tests may create
// schemas in, e.g. postgres://user:pass@localhost/corescope_test?sslmode=disable),
// dropped after the test. OpenPostgresStore creates the tables in it.

// testStoreDSN creates an empty schema and returns a connection string whose
// search_path is that schema. Open it with openTestStoreAt, again to reopen.
func testStoreDSN(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	if dsn == "" {
		t.Fatal("CORESCOPE_TEST_PG_DSN is not set: the tests need a Postgres database they may create schemas in")
	}
	// A test that fails holding a transaction open would otherwise block the
	// cleanup's DROP SCHEMA for good; with the timeout the schema is left behind.
	adminDSN, err := pgconn.WithParam(dsn, "lock_timeout", "10s")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgconn.Open(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("ing_%d", rand.Int63())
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
	return u.String()
}

// openTestStoreAt opens the ingestor's store on dsn (testStoreDSN), closed
// after the test.
func openTestStoreAt(t testing.TB, dsn string) *Store {
	t.Helper()
	s, err := OpenPostgresStore(dsn, filepath.Join(t.TempDir(), "meshcore.db"), 300)
	if err != nil {
		t.Fatal(err)
	}
	// OpenStore's async boot migrations log while they run, and tests that
	// capture the standard logger must not see them (#2065); waiting here
	// keeps that guarantee wherever a store is opened.
	s.WaitForAsyncMigrations()
	t.Cleanup(func() { s.Close() })
	return s
}

// newTestStore is the ingestor's store for a test, on a fresh schema.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	return openTestStoreAt(t, testStoreDSN(t))
}
