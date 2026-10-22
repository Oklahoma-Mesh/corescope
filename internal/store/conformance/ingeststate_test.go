package conformance

import (
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/ingeststate"
)

// ingestStateSQLiteDDL is the bookkeeping as the ingestor and
// internal/dbschema create it.
const ingestStateSQLiteDDL = `
CREATE TABLE scope_match_totals (id INTEGER PRIMARY KEY CHECK (id = 1), since_unix INTEGER NOT NULL,
	unique_matches INTEGER NOT NULL, explicit_over_derived INTEGER NOT NULL, ambiguous INTEGER NOT NULL,
	none_matches INTEGER NOT NULL, updated_unix INTEGER NOT NULL);
CREATE TABLE key_backfill_state (kind TEXT PRIMARY KEY CHECK(kind IN ('channel','region')), run_fp TEXT NOT NULL,
	cursor INTEGER NOT NULL DEFAULT 0, upper INTEGER NOT NULL DEFAULT 0, rewritten INTEGER NOT NULL DEFAULT 0,
	started_at INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER)));
CREATE TABLE key_backfill_done (kind TEXT NOT NULL, key_fp TEXT NOT NULL,
	done_at INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER)), PRIMARY KEY(kind, key_fp)) WITHOUT ROWID;
CREATE TABLE _migrations (name TEXT PRIMARY KEY);
CREATE TABLE _async_migrations (name TEXT PRIMARY KEY, status TEXT NOT NULL,
	started_at TEXT NOT NULL DEFAULT (datetime('now')), ended_at TEXT, error TEXT);
`

// Starting a run replaces the previous run of that kind entirely, its start
// time included, as INSERT OR REPLACE did.
func TestStartKeyBackfillReplacesRun(t *testing.T) {
	eachBackend(t, ingestStateSQLiteDDL, ingeststate.PostgresDDL, func(t *testing.T, b backend) {
		if _, err := b.db.Exec(`INSERT INTO key_backfill_state (kind, run_fp, cursor, upper, rewritten, started_at)
			VALUES ('channel', 'old', 500, 900, 42, 1000), ('region', 'r', 1, 2, 3, 1000)`); err != nil {
			t.Fatal(err)
		}
		if _, err := b.db.Exec(b.d.Rebind(ingeststate.StartKeyBackfillSQL), "channel", "new", 1234); err != nil {
			t.Fatal(err)
		}
		var fp string
		var cursor, upper, rewritten, started int64
		if err := b.db.QueryRow(`SELECT run_fp, cursor, upper, rewritten, started_at FROM key_backfill_state WHERE kind = 'channel'`).
			Scan(&fp, &cursor, &upper, &rewritten, &started); err != nil {
			t.Fatal(err)
		}
		if fp != "new" || cursor != 0 || upper != 1234 || rewritten != 0 || started < 1_700_000_000 {
			t.Fatalf("run = %s %d %d %d started %d, want new 0 1234 0 and a fresh start time", fp, cursor, upper, rewritten, started)
		}
		var region string
		b.db.QueryRow(`SELECT run_fp FROM key_backfill_state WHERE kind = 'region'`).Scan(&region)
		if region != "r" {
			t.Fatalf("the other kind's run changed: %q", region)
		}
	})
}

func TestKeyBackfillDoneOnce(t *testing.T) {
	eachBackend(t, ingestStateSQLiteDDL, ingeststate.PostgresDDL, func(t *testing.T, b backend) {
		for _, k := range [][2]string{{"channel", "a"}, {"channel", "a"}, {"region", "a"}} {
			if _, err := b.db.Exec(b.d.Rebind(ingeststate.KeyBackfillDoneSQL), k[0], k[1]); err != nil {
				t.Fatal(err)
			}
		}
		var n int
		b.db.QueryRow(`SELECT COUNT(*) FROM key_backfill_done`).Scan(&n)
		if n != 2 {
			t.Fatalf("%d rows, want 2", n)
		}
	})
}

func TestCopyIngestState(t *testing.T) {
	bothBackends(t, ingestStateSQLiteDDL, ingeststate.PostgresDDL, func(t *testing.T, lite, pg backend) {
		for _, q := range []string{
			`INSERT INTO scope_match_totals VALUES (1, 1790000000, 10, 2, 3, 4, 1792000000)`,
			`INSERT INTO key_backfill_state VALUES ('channel', 'fp', 10, 20, 5, 1791000000)`,
			`INSERT INTO key_backfill_done VALUES ('channel', 'k1', 1791000001), ('region', 'k2', 1791000002)`,
			`INSERT INTO _migrations VALUES ('a_v1'), ('b_v1')`,
			`INSERT INTO _async_migrations VALUES ('x_v1', 'done', '2026-10-01 00:00:00', '2026-10-01 00:05:00', NULL)`,
		} {
			if _, err := lite.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		n, err := ingeststate.CopyToPostgres(lite.db, pg.db)
		if err != nil || n != 7 {
			t.Fatalf("copied %d (%v), want 7", n, err)
		}
		for _, q := range []string{
			`SELECT id || ':' || since_unix || ':' || unique_matches || ':' || explicit_over_derived || ':' || ambiguous || ':' || none_matches || ':' || updated_unix FROM scope_match_totals`,
			`SELECT kind || ':' || run_fp || ':' || cursor || ':' || upper || ':' || rewritten || ':' || started_at FROM key_backfill_state`,
			`SELECT kind || ':' || key_fp || ':' || done_at FROM key_backfill_done ORDER BY kind, key_fp`,
			`SELECT name FROM _migrations ORDER BY name`,
			`SELECT name || ':' || status || ':' || started_at || ':' || ended_at || ':' || COALESCE(error, '-') FROM _async_migrations`,
		} {
			if a, b := helperStrings(t, lite.db, q), helperStrings(t, pg.db, q); !reflect.DeepEqual(a, b) {
				t.Fatalf("%s:\nsqlite   %v\npostgres %v", q, a, b)
			}
		}
	})
}
