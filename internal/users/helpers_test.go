package users

import (
	"fmt"
	"math/rand"
	"os"
	"testing"
	"time"

	"github.com/meshcore-analyzer/pgconn"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// newTestStore opens a fresh store with a controllable clock, in a
// throwaway schema of CORESCOPE_TEST_PG_DSN.
func newTestStore(t *testing.T) (*Store, *fakeClock) {
	t.Helper()
	st, err := openTestPostgres(t, testSchema(t))
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}
	clk := &fakeClock{t: time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)}
	st.SetClock(clk.Now)
	t.Cleanup(func() { st.Close() })
	return st, clk
}

// testDSN returns CORESCOPE_TEST_PG_DSN; the tests need it.
func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	if dsn == "" {
		t.Fatal("CORESCOPE_TEST_PG_DSN is not set: the tests need a Postgres database they may create schemas in")
	}
	return dsn
}

// testSchema returns a schema name of the test's own, dropped when the test
// ends.
func testSchema(t *testing.T) string {
	t.Helper()
	dsn := testDSN(t)
	schema := fmt.Sprintf("users_%d", rand.Int63())
	t.Cleanup(func() {
		if admin, err := pgconn.Open(dsn); err == nil {
			admin.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
			admin.Close()
		}
	})
	return schema
}

// openTestPostgres opens a store in schema of the test database.
func openTestPostgres(t *testing.T, schema string) (*Store, error) {
	t.Helper()
	return OpenPostgres(testDSN(t), schema)
}

// buildPostgresAt creates a throwaway schema holding the account tables at
// schema version v (postgresBaseVersion or later), runs extra in it, and
// returns its name: an older database for OpenPostgres to upgrade.
func buildPostgresAt(t *testing.T, v int, extra ...string) string {
	t.Helper()
	schema := testSchema(t)
	admin, err := pgconn.Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	scoped, err := pgconn.WithParam(testDSN(t), "search_path", schema)
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgconn.Open(scoped)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmts := []string{postgresDDL, `CREATE TABLE schema_version (version INTEGER NOT NULL)`,
		fmt.Sprintf(`INSERT INTO schema_version (version) VALUES (%d)`, v)}
	for from := postgresBaseVersion; from < v; from++ {
		stmts = append(stmts, postgresUpgrades[from])
	}
	for _, s := range append(stmts, extra...) {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("build v%d schema: %v", v, err)
		}
	}
	return schema
}
