package conformance

// Conformance tests for the storage packages under internal/store: every case
// runs against SQLite and against Postgres and must give identical results.
// SQLite always runs. Postgres runs when CORESCOPE_TEST_PG_DSN points at a
// database the test may create schemas in, e.g.
// postgres://user:pass@localhost/corescope_test?sslmode=disable
// Each test gets its own throwaway schema.
//
// This is a module of its own so the database drivers stay out of
// internal/store's go.mod, and so out of the server and ingestor builds.

import (
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/mattn/go-sqlite3"
	. "github.com/meshcore-analyzer/store/dialect"
)

type backend struct {
	d  Dialect
	db *sql.DB
}

// eachBackend runs fn once per available database, each on a fresh schema
// created from that database's DDL.
func eachBackend(t *testing.T, sqliteDDL, postgresDDL string, fn func(t *testing.T, b backend)) {
	t.Run("sqlite", func(t *testing.T) {
		fn(t, openSQLite(t, sqliteDDL))
	})
	t.Run("postgres", func(t *testing.T) {
		fn(t, openPostgres(t, postgresDDL))
	})
}

// bothBackends gives fn a SQLite database and a Postgres schema at once, for
// tests that move data between them. It skips without CORESCOPE_TEST_PG_DSN.
func bothBackends(t *testing.T, sqliteDDL, postgresDDL string, fn func(t *testing.T, lite, pg backend)) {
	pg := openPostgres(t, postgresDDL)
	fn(t, openSQLite(t, sqliteDDL), pg)
}

func openSQLite(t *testing.T, ddl string) backend {
	t.Helper()
	// Foreign keys on, as the ingestor opens the analyzer DB (dbschema.WriterDSN).
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "t.db")+"?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	return backend{SQLite, db}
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
	db, err := sql.Open("pgx", dsn+"&search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	return backend{Postgres, db}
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
