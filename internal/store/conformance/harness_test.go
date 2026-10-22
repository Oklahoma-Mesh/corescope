package conformance

// Conformance tests for the storage packages under internal/store: every case
// runs against Postgres when CORESCOPE_TEST_PG_DSN points at a database the
// test may create schemas in, e.g.
// postgres://user:pass@localhost/corescope_test?sslmode=disable
// Each test gets its own throwaway schema.
//
// This is a module of its own so the database driver stays out of
// internal/store's go.mod, and so out of the server and ingestor builds.

import (
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/meshcore-analyzer/pgconn"
)

type backend struct {
	db *sql.DB
}

// eachBackend runs fn on a fresh Postgres schema created from ddl.
func eachBackend(t *testing.T, ddl string, fn func(t *testing.T, b backend)) {
	t.Run("postgres", func(t *testing.T) {
		fn(t, openPostgres(t, ddl))
	})
}

func openPostgres(t *testing.T, ddl string) backend {
	t.Helper()
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("CORESCOPE_TEST_PG_DSN not set")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("t_%d", rand.Int63())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	// pgconn, as in the server and ingestor, so statements use ? placeholders.
	db, err := pgconn.Open(dsn + "&search_path=" + schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	return backend{db}
}

func ip(v int) *int         { return &v }
func fp(v float64) *float64 { return &v }
func sp(v string) *string   { return &v }

func deref[T any](p *T) interface{} {
	if p == nil {
		return nil
	}
	return *p
}
