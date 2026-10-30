package main

import (
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/meshcore-analyzer/pgconn"
	"github.com/meshcore-analyzer/store/migrate"
)

// writeSQLite creates a SQLite file from ddl and returns its path.
func writeSQLite(t *testing.T, ddl string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "meshcore.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	return path
}

// openPostgres returns a connection string scoped to a throwaway schema of
// CORESCOPE_TEST_PG_DSN, and a connection to it.
func openPostgres(t *testing.T) (string, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("CORESCOPE_TEST_PG_DSN not set")
	}
	schema := fmt.Sprintf("topg_%d", rand.Int63())
	admin := mustOpenPostgres(t, dsn)
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	scoped, err := pgconn.WithParam(dsn, "search_path", schema)
	if err != nil {
		t.Fatal(err)
	}
	return scoped, mustOpenPostgres(t, scoped)
}

func mustOpenPostgres(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func mustOpenSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := openSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// compareCopies requires every table of steps the source has to read back
// the same from both databases, row for row in copy order. Rows are streamed,
// so a production-sized database fits.
func compareCopies(t *testing.T, src, dst *sql.DB, steps []step) {
	t.Helper()
	for _, st := range steps {
		for _, tb := range st.tables {
			if ok, err := sourceHas(src, tb.name); err != nil || !ok {
				continue
			}
			a, err := src.Query("SELECT " + tb.sourceSelects() + " FROM " + tb.name + " ORDER BY " + tb.order)
			if err != nil {
				t.Fatal(err)
			}
			b, err := dst.Query("SELECT " + tb.cols + " FROM " + tb.name + " ORDER BY " + tb.targetOrder())
			if err != nil {
				a.Close()
				t.Fatal(err)
			}
			n := len(tb.kinds)
			for i := 1; ; i++ {
				na, nb := a.Next(), b.Next()
				if na != nb {
					t.Fatalf("%s: row counts differ after %d rows", tb.name, i-1)
				}
				if !na {
					break
				}
				ra, rb := scanStrings(t, a, n), scanStrings(t, b, n)
				if !reflect.DeepEqual(ra, rb) {
					t.Fatalf("%s row %d differs:\nsqlite   %q\npostgres %q", tb.name, i, ra, rb)
				}
			}
			if a.Err() != nil || b.Err() != nil {
				t.Fatalf("%s: %v, %v", tb.name, a.Err(), b.Err())
			}
			a.Close()
			b.Close()
		}
	}
}

func scanStrings(t *testing.T, rows *sql.Rows, n int) []string {
	t.Helper()
	vals := make([]sql.NullString, n)
	ptrs := make([]interface{}, n)
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		t.Fatal(err)
	}
	out := make([]string, n)
	for i, v := range vals {
		out[i] = "NULL"
		if v.Valid {
			out[i] = v.String
		}
	}
	return out
}

// checkSequences requires every identity sequence of steps to continue
// right after the highest copied value, or at 1 for an empty table.
func checkSequences(t *testing.T, dst *sql.DB, steps []step) {
	t.Helper()
	for _, st := range steps {
		for _, tb := range st.tables {
			if tb.identity == "" {
				continue
			}
			var max, next int64
			if err := dst.QueryRow(`SELECT COALESCE(MAX(` + tb.identity + `), 0) FROM ` + tb.name).Scan(&max); err != nil {
				t.Fatal(err)
			}
			if err := dst.QueryRow(`SELECT nextval(pg_get_serial_sequence($1, $2))`, tb.name, tb.identity).Scan(&next); err != nil {
				t.Fatal(err)
			}
			if next != max+1 {
				t.Errorf("%s.%s: next value %d after a highest copied %d", tb.name, tb.identity, next, max)
			}
		}
	}
}

func TestCopyAnalyzer(t *testing.T) {
	path := writeSQLite(t, analyzerSQLiteDDL+optionalSQLiteDDL+analyzerRows+optionalRows)
	dsn, dst := openPostgres(t)
	if err := run(path, "", dsn, t.Logf); err != nil {
		t.Fatal(err)
	}
	src := mustOpenSQLite(t, path)
	compareCopies(t, src, dst, analyzerSteps)
	// Spot checks of what the comparison takes on trust: the stored
	// dropped_at text, and observer keys with the deleted B's gap kept.
	var at string
	if err := dst.QueryRow(`SELECT dropped_at FROM dropped_packets WHERE id = 40`).Scan(&at); err != nil || at != "2026-10-02 09:00:00" {
		t.Fatalf("stored dropped_at %q, %v", at, err)
	}
	var keys []string
	rows, err := dst.Query(`SELECT id || '=' || idx FROM observers ORDER BY idx`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	rows.Close()
	if !reflect.DeepEqual(keys, []string{"A=1", "C=3", "D=4"}) {
		t.Fatalf("observer keys %v", keys)
	}
	checkSequences(t, dst, analyzerSteps)

	err = run(path, "", dsn, t.Logf)
	if err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("second copy into a filled database: %v, want a refusal", err)
	}
}

// A database older than the optional tables copies without them.
func TestCopyWithoutOptionalTables(t *testing.T) {
	path := writeSQLite(t, analyzerSQLiteDDL+analyzerRows)
	dsn, dst := openPostgres(t)
	if err := run(path, "", dsn, t.Logf); err != nil {
		t.Fatal(err)
	}
	compareCopies(t, mustOpenSQLite(t, path), dst, analyzerSteps)
	var n int
	if err := dst.QueryRow(`SELECT COUNT(*) FROM client_node_names`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("client_node_names: %d rows, %v", n, err)
	}
	checkSequences(t, dst, analyzerSteps)
}

func TestCheckSource(t *testing.T) {
	for _, c := range []struct {
		name, ddl, want string
	}{
		{"complete", analyzerSQLiteDDL + optionalSQLiteDDL + analyzerRows + optionalRows, ""},
		{"no optional tables", analyzerSQLiteDDL, ""},
		{"missing column", analyzerSQLiteDDL + `ALTER TABLE observations DROP COLUMN raw_hex;`, "raw_hex"},
		{"missing table", analyzerSQLiteDDL + `DROP TABLE neighbor_edges;`, "table neighbor_edges"},
		{"orphan", analyzerSQLiteDDL + `PRAGMA foreign_keys = OFF; INSERT INTO observations (id, transmission_id, timestamp) VALUES (7, 99, 1);`,
			"foreign key violations"},
		{"pending", analyzerSQLiteDDL + optionalSQLiteDDL + `INSERT INTO _async_migrations (name, status) VALUES ('a_v1', 'done'), ('b_v1', 'pending_async');`,
			"b_v1 (pending_async)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := checkSource(mustOpenSQLite(t, writeSQLite(t, c.ddl)))
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("error %v, want one mentioning %q", err, c.want)
			}
		})
	}
}

func TestCheckTargetEmpty(t *testing.T) {
	_, db := openPostgres(t)
	if err := checkTargetEmpty(db, analyzerSteps); err != nil {
		t.Fatalf("empty database: %v", err)
	}
	if _, err := db.Exec(migrate.PostgresSchema); err != nil {
		t.Fatal(err)
	}
	if err := checkTargetEmpty(db, analyzerSteps); err != nil {
		t.Fatalf("schema without rows: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO _migrations VALUES ('x')`); err != nil {
		t.Fatal(err)
	}
	if err := checkTargetEmpty(db, analyzerSteps); err == nil || !strings.Contains(err.Error(), "_migrations") {
		t.Fatalf("database with rows: %v", err)
	}
}

// TestCopyUsers copies a users.db with a row in every account table into a
// schema of its own and compares each table row for row.
func TestCopyUsers(t *testing.T) {
	path := writeSQLite(t, usersSQLiteDDL+usersRows)
	dsn, admin := openPostgres(t)
	schema := fmt.Sprintf("topg_users_%d", rand.Int63())
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	if err := copyUsers(path, dsn, schema, t.Logf); err != nil {
		t.Fatal(err)
	}
	scoped, err := pgconn.WithParam(dsn, "search_path", schema)
	if err != nil {
		t.Fatal(err)
	}
	dst := mustOpenPostgres(t, scoped)
	compareCopies(t, mustOpenSQLite(t, path), dst, usersSteps)
	checkSequences(t, dst, usersSteps)
	if err := copyUsers(path, dsn, schema, t.Logf); err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("a second copy into a schema with accounts: %v", err)
	}
	old := writeSQLite(t, usersSQLiteDDL+`UPDATE schema_version SET version = 5;`)
	if err := copyUsers(old, dsn, schema, t.Logf); err == nil || !strings.Contains(err.Error(), "version 5") {
		t.Fatalf("a users.db at version 5: %v", err)
	}
}

// TestCopyUsersWithObserverLogins copies a users.db at schema version 8,
// which adds the observer MQTT login tables, and refuses one at 7.
func TestCopyUsersWithObserverLogins(t *testing.T) {
	path := writeSQLite(t, usersSQLiteDDL+usersRows+usersLoginSQLiteDDL+usersLoginRows)
	dsn, admin := openPostgres(t)
	schema := fmt.Sprintf("topg_users_%d", rand.Int63())
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	if err := copyUsers(path, dsn, schema, t.Logf); err != nil {
		t.Fatal(err)
	}
	scoped, err := pgconn.WithParam(dsn, "search_path", schema)
	if err != nil {
		t.Fatal(err)
	}
	dst := mustOpenPostgres(t, scoped)
	steps := append(append([]step{}, usersSteps...), usersLoginSteps...)
	compareCopies(t, mustOpenSQLite(t, path), dst, steps)
	checkSequences(t, dst, steps)
	v7 := writeSQLite(t, usersSQLiteDDL+usersRows+usersLoginSQLiteDDL+`UPDATE schema_version SET version = 7;`)
	if err := copyUsers(v7, dsn, schema, t.Logf); err == nil || !strings.Contains(err.Error(), "version 7") {
		t.Fatalf("a users.db at version 7: %v", err)
	}
}

// TestCopyRealDatabase copies a real analyzer database (CORESCOPE_REHEARSAL_DB,
// a copy of production at the last SQLite build's schema) into a throwaway
// schema of CORESCOPE_TEST_PG_DSN, compares every table row for row, and
// checks that a second copy into the now filled schema is refused.
func TestCopyRealDatabase(t *testing.T) {
	path := os.Getenv("CORESCOPE_REHEARSAL_DB")
	if path == "" {
		t.Skip("CORESCOPE_REHEARSAL_DB not set")
	}
	dsn, dst := openPostgres(t)
	if err := run(path, "", dsn, t.Logf); err != nil {
		t.Fatal(err)
	}
	compareCopies(t, mustOpenSQLite(t, path), dst, analyzerSteps)
	checkSequences(t, dst, analyzerSteps)
	err := run(path, "", dsn, t.Logf)
	if err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("second copy into a filled database: %v, want a refusal", err)
	}
}

func TestRefusesMissingFile(t *testing.T) {
	if err := run("/nonexistent/meshcore.db", "", "postgres://localhost/x", t.Logf); err == nil {
		t.Fatal("a missing SQLite file was accepted")
	}
}
