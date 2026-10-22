package users

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/meshcore-analyzer/pgconn"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// newTestStore opens a fresh store with a controllable clock: a users.db in
// a temp dir, or, with CORESCOPE_USERS_BACKEND=postgres, a throwaway schema
// of CORESCOPE_TEST_PG_DSN, so the same tests cover both databases.
func newTestStore(t *testing.T) (*Store, *fakeClock) {
	t.Helper()
	var st *Store
	var err error
	if os.Getenv("CORESCOPE_USERS_BACKEND") == "postgres" {
		st, err = openTestPostgres(t)
	} else {
		st, err = Open(filepath.Join(t.TempDir(), "users.db"))
	}
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	clk := &fakeClock{t: time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)}
	st.SetClock(clk.Now)
	t.Cleanup(func() { st.Close() })
	return st, clk
}

// openTestPostgres opens a Postgres store in a schema of its own, dropped
// when the test ends.
func openTestPostgres(t *testing.T) (*Store, error) {
	t.Helper()
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	if dsn == "" {
		t.Fatal("CORESCOPE_USERS_BACKEND=postgres needs CORESCOPE_TEST_PG_DSN")
	}
	schema := fmt.Sprintf("users_%d", rand.Int63())
	t.Cleanup(func() {
		if admin, err := pgconn.Open(dsn); err == nil {
			admin.Exec("DROP SCHEMA " + schema + " CASCADE")
			admin.Close()
		}
	})
	return OpenPostgres(dsn, schema)
}
