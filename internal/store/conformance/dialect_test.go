package conformance

import (
	"context"
	"database/sql"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/meshcore-analyzer/store/dialect"
)

// The dialect helpers the server's queries use, each run on both databases
// against the same rows and compared with fixed expected values.

const helperDDL = `
CREATE TABLE h (id INTEGER PRIMARY KEY, ts BIGINT, seen TEXT, tag TEXT, path TEXT);
INSERT INTO h VALUES
	(1, 0,          '2026-10-22T04:59:59Z',      'TUL', '["a1","b2"]'),
	(2, 1792641906, '2026-10-22T04:05:06.789Z',  'OKC', '[]'),
	(3, 1792641906, '2026-10-21T23:30:00-05:00', 'TUL', 'not json'),
	(4, 1792699199, '2026-10-22T17:44:00Z',      NULL,  NULL),
	(5, 1792699199, '2026-10-22T00:00:00Z',      '',    '{"a":1}'),
	(6, 1792699199, '2026-10-22T11:00:00Z',      'OKC', '["c3"]');
`

func helperStrings(t *testing.T, db *sql.DB, q string, args ...interface{}) []string {
	t.Helper()
	rows, err := db.Query(q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		if !s.Valid {
			s.String = "NULL"
		}
		out = append(out, s.String)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDialectHelpers(t *testing.T) {
	eachBackend(t, helperDDL, helperDDL, func(t *testing.T, b backend) {
		d := b.d
		check := func(name string, got, want []string) {
			t.Helper()
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s:\n got %q\nwant %q", name, got, want)
			}
		}
		q := func(sql string, args ...interface{}) []string {
			t.Helper()
			return helperStrings(t, b.db, d.Rebind(sql), args...)
		}

		check("EpochISO", q(`SELECT `+d.EpochISO("h.ts")+` FROM h ORDER BY id`), []string{
			"1970-01-01T00:00:00.000Z", "2026-10-22T04:05:06.000Z", "2026-10-22T04:05:06.000Z",
			"2026-10-22T19:59:59.000Z", "2026-10-22T19:59:59.000Z", "2026-10-22T19:59:59.000Z"})

		// Offsets are converted to UTC; fractions are dropped.
		check("MinuteBucket 5", q(`SELECT `+d.MinuteBucket("seen", 5)+` FROM h ORDER BY id`), []string{
			"2026-10-22T04:55:00Z", "2026-10-22T04:05:00Z", "2026-10-22T04:30:00Z",
			"2026-10-22T17:40:00Z", "2026-10-22T00:00:00Z", "2026-10-22T11:00:00Z"})
		check("MinuteBucket 60", q(`SELECT `+d.MinuteBucket("seen", 60)+` FROM h ORDER BY id`), []string{
			"2026-10-22T04:00:00Z", "2026-10-22T04:00:00Z", "2026-10-22T04:00:00Z",
			"2026-10-22T17:00:00Z", "2026-10-22T00:00:00Z", "2026-10-22T11:00:00Z"})
		check("MinuteBucket 360", q(`SELECT `+d.MinuteBucket("seen", 360)+` FROM h ORDER BY id`), []string{
			"2026-10-22T00:00:00Z", "2026-10-22T00:00:00Z", "2026-10-22T00:00:00Z",
			"2026-10-22T12:00:00Z", "2026-10-22T00:00:00Z", "2026-10-22T06:00:00Z"})

		// Order is unspecified on both: compare as sets.
		agg := q(`SELECT ` + d.GroupConcatDistinct("tag") + ` FROM h WHERE tag IS NOT NULL AND tag != ''`)
		parts := strings.Split(agg[0], ",")
		sort.Strings(parts)
		check("GroupConcatDistinct", parts, []string{"OKC", "TUL"})
		check("GroupConcatDistinct of no rows", q(`SELECT COALESCE(`+d.GroupConcatDistinct("tag")+`, '') FROM h WHERE id < 0`), []string{""})

		check("Contains", q(`SELECT id FROM h WHERE `+d.Contains("LOWER(path)")+` ORDER BY id`, `"b2"`), []string{"1"})
		check("Contains wildcard is literal", q(`SELECT id FROM h WHERE `+d.Contains("path")+` ORDER BY id`, `%`), nil)

		check("JSONArrayValues", q(`SELECT h.id || ':' || je.value FROM h JOIN `+d.JSONArrayValues("h.path", "je")+` ON 1 = 1 ORDER BY h.id, je.value`),
			[]string{"1:a1", "1:b2", "6:c3"})

		check("NoIndex", q(`SELECT COUNT(*) FROM h WHERE `+d.NoIndex("tag")+` = 'TUL'`), []string{"2"})

		check("TableExists", q(d.TableExists(), "h"), []string{"1"})
		check("TableExists missing", q(d.TableExists(), "nope"), nil)
		cols := q(d.ColumnNames(), "h")
		sort.Strings(cols)
		check("ColumnNames", cols, []string{"id", "path", "seen", "tag", "ts"})
		check("ColumnNames missing", q(d.ColumnNames(), "nope"), nil)
	})
}

// A snapshot transaction does not see a row committed by another connection
// after its first read.
func TestSnapshotTx(t *testing.T) {
	eachBackend(t, helperDDL, helperDDL, func(t *testing.T, b backend) {
		if b.d == dialect.SQLite {
			// Readers and the writer overlap only in WAL mode, as the analyzer DB runs.
			if _, err := b.db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
				t.Fatal(err)
			}
		}
		tx, err := b.db.BeginTx(context.Background(), b.d.SnapshotTx())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		count := func(q interface {
			QueryRow(string, ...interface{}) *sql.Row
		}) int {
			var n int
			if err := q.QueryRow(`SELECT COUNT(*) FROM h`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := count(tx); n != 6 {
			t.Fatalf("snapshot sees %d rows, want 6", n)
		}
		if _, err := b.db.Exec(`INSERT INTO h (id, ts) VALUES (7, 0)`); err != nil {
			t.Fatal(err)
		}
		if n := count(tx); n != 6 {
			t.Fatalf("snapshot sees %d rows after a concurrent insert, want 6", n)
		}
		if n := count(b.db); n != 7 {
			t.Fatalf("outside the snapshot %d rows, want 7", n)
		}
	})
}
