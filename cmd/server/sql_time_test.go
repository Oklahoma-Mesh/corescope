package main

import (
	"database/sql"
	"reflect"
	"testing"
)

// epochISO and minuteBucket, run against fixed rows and compared with fixed
// expected values.

const sqlTimeDDL = `
CREATE TABLE h (id INTEGER PRIMARY KEY, ts BIGINT, seen TEXT);
INSERT INTO h VALUES
	(1, 0,          '2026-10-22T04:59:59Z'),
	(2, 1792641906, '2026-10-22T04:05:06.789Z'),
	(3, 1792641906, '2026-10-21T23:30:00-05:00'),
	(4, 1792699199, '2026-10-22T17:44:00Z'),
	(5, 1792699199, '2026-10-22T00:00:00Z'),
	(6, 1792699199, '2026-10-22T11:00:00Z');
`

func sqlTimeStrings(t *testing.T, db *sql.DB, expr string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT ` + expr + ` FROM h ORDER BY id`)
	if err != nil {
		t.Fatalf("%s: %v", expr, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSQLTimeHelpers(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.conn.Exec(sqlTimeDDL); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, expr string
		want       []string
	}{
		{"epochISO", epochISO("h.ts"), []string{
			"1970-01-01T00:00:00.000Z", "2026-10-22T04:05:06.000Z", "2026-10-22T04:05:06.000Z",
			"2026-10-22T19:59:59.000Z", "2026-10-22T19:59:59.000Z", "2026-10-22T19:59:59.000Z"}},
		// Offsets are converted to UTC; fractions are dropped.
		{"minuteBucket 5", minuteBucket("seen", 5), []string{
			"2026-10-22T04:55:00Z", "2026-10-22T04:05:00Z", "2026-10-22T04:30:00Z",
			"2026-10-22T17:40:00Z", "2026-10-22T00:00:00Z", "2026-10-22T11:00:00Z"}},
		{"minuteBucket 60", minuteBucket("seen", 60), []string{
			"2026-10-22T04:00:00Z", "2026-10-22T04:00:00Z", "2026-10-22T04:00:00Z",
			"2026-10-22T17:00:00Z", "2026-10-22T00:00:00Z", "2026-10-22T11:00:00Z"}},
		{"minuteBucket 360", minuteBucket("seen", 360), []string{
			"2026-10-22T00:00:00Z", "2026-10-22T00:00:00Z", "2026-10-22T00:00:00Z",
			"2026-10-22T12:00:00Z", "2026-10-22T00:00:00Z", "2026-10-22T06:00:00Z"}},
	} {
		if got := sqlTimeStrings(t, db.conn, c.expr); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}
