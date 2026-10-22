package conformance

import (
	"strings"
	"testing"

	"github.com/meshcore-analyzer/store/migrate"
)

func TestMigrateCheckSource(t *testing.T) {
	for _, c := range []struct {
		name, ddl, want string
	}{
		{"clean", `CREATE TABLE p (id INTEGER PRIMARY KEY); CREATE TABLE c (id INTEGER PRIMARY KEY, p INTEGER REFERENCES p(id));
			INSERT INTO p VALUES (1); INSERT INTO c VALUES (1, 1);
			CREATE TABLE _async_migrations (name TEXT PRIMARY KEY, status TEXT NOT NULL);
			INSERT INTO _async_migrations VALUES ('a_v1', 'done');`, ""},
		{"no async table", `CREATE TABLE p (id INTEGER PRIMARY KEY);`, ""},
		{"orphan", `PRAGMA foreign_keys = OFF; CREATE TABLE p (id INTEGER PRIMARY KEY); CREATE TABLE c (id INTEGER PRIMARY KEY, p INTEGER REFERENCES p(id));
			INSERT INTO c VALUES (7, 99); PRAGMA foreign_keys = ON;`, "foreign key violations"},
		{"pending", `CREATE TABLE _async_migrations (name TEXT PRIMARY KEY, status TEXT NOT NULL);
			INSERT INTO _async_migrations VALUES ('a_v1', 'done'), ('b_v1', 'pending_async');`, "b_v1 (pending_async)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			lite := openSQLite(t, c.ddl)
			err := migrate.CheckSource(lite.db)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("error %v, want one mentioning %q", err, c.want)
			}
		})
	}
}

func TestMigrateCheckTargetEmpty(t *testing.T) {
	empty := openPostgres(t, ``)
	if err := migrate.CheckTargetEmpty(empty.db); err != nil {
		t.Fatalf("empty database: %v", err)
	}
	schemaOnly := openPostgres(t, migrate.PostgresSchema)
	if err := migrate.CheckTargetEmpty(schemaOnly.db); err != nil {
		t.Fatalf("schema without rows: %v", err)
	}
	used := openPostgres(t, migrate.PostgresSchema+`INSERT INTO _migrations VALUES ('x');`)
	if err := migrate.CheckTargetEmpty(used.db); err == nil || !strings.Contains(err.Error(), "_migrations") {
		t.Fatalf("database with rows: %v", err)
	}
}
