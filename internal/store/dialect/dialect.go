// Package dialect renders the few SQL pieces the storage packages under
// internal/store share. Each storage package owns its own statements; this
// package only renders the pieces that are spelled the same way everywhere.
//
// Postgres is the only database (M5). The Dialect parameter the stores still
// take is kept until a later pass removes it; every method renders Postgres.
package dialect

import (
	"database/sql"
	"strconv"
	"strings"
)

// Dialect selects the SQL flavour a storage package emits. Postgres is the
// only one, and the zero value.
type Dialect int

const Postgres Dialect = 0

func (d Dialect) String() string { return "postgres" }

// Rebind rewrites ? placeholders to $1, $2, .... Statements in internal/store
// never contain a literal '?' inside a string constant, so a plain scan is
// enough.
func (d Dialect) Rebind(q string) string {
	var b strings.Builder
	b.Grow(len(q) + 8)
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(q[i])
	}
	return b.String()
}

// TimeBucket truncates an RFC 3339 TEXT timestamp column to the start of its
// hour, or of its UTC day when day is true, and formats the result as RFC 3339.
func (d Dialect) TimeBucket(col string, day bool) string {
	f := `YYYY-MM-DD"T"HH24":00:00Z"`
	if day {
		f = `YYYY-MM-DD"T00:00:00Z"`
	}
	return `to_char(` + col + `::timestamptz AT TIME ZONE 'UTC', '` + f + `')`
}

// DescNullsLast orders a column descending with NULLs at the end (Postgres
// treats NULL as the largest value and would put it first).
func (d Dialect) DescNullsLast(col string) string { return col + " DESC NULLS LAST" }

// AscNullsFirst orders a column ascending with NULLs first (Postgres would
// put them last).
func (d Dialect) AscNullsFirst(col string) string { return col + " ASC NULLS FIRST" }

// Like renders a case-insensitive LIKE with one placeholder.
func (d Dialect) Like(col string) string { return col + " ILIKE ?" }

// InJSONArray renders "col is one of the strings in a JSON array parameter":
// one placeholder however many values, so a long list stays a single bound
// parameter instead of thousands of placeholders.
func (d Dialect) InJSONArray(col string) string {
	return col + " IN (SELECT json_array_elements_text(?::json))"
}

// ObserverKey is the observers column that observations.observer_idx refers
// to (D9): the explicit idx column.
func (d Dialect) ObserverKey(alias string) string { return d.RowKey(alias) }

// RowKey is a table's row key where code relies on insertion order (a join
// key, or order on ties): the explicit idx identity column that table has.
func (d Dialect) RowKey(alias string) string { return alias + ".idx" }

// EpochISO formats a Unix-seconds column as RFC 3339 UTC with milliseconds
// ("2026-10-22T04:05:06.000Z").
func (d Dialect) EpochISO(col string) string {
	return `to_char(to_timestamp(` + col + `) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')`
}

// MinuteBucket truncates an RFC 3339 TEXT timestamp column to a multiple of
// minutes within its UTC hour (minutes < 60), or to a multiple of minutes/60
// hours within its UTC day, formatted "YYYY-MM-DDTHH:MM:00Z". minutes must
// divide 60 or be a multiple of 60 dividing 1440.
func (d Dialect) MinuteBucket(col string, minutes int) string {
	return `to_char(date_bin('` + strconv.Itoa(minutes) + ` minutes', ` + col +
		`::timestamptz AT TIME ZONE 'UTC', TIMESTAMP '2000-01-01'), 'YYYY-MM-DD"T"HH24:MI:00"Z"')`
}

// GroupConcatDistinct joins the distinct non-NULL values of expr with commas,
// in no particular order.
func (d Dialect) GroupConcatDistinct(expr string) string {
	return "string_agg(DISTINCT " + expr + ", ',')"
}

// Contains renders "col contains the placeholder's text" as a plain substring
// test, without LIKE's wildcards.
func (d Dialect) Contains(col string) string { return "strpos(" + col + ", ?) > 0" }

// JSONArrayValues is a FROM item yielding one row per element of the JSON
// array in col, as text in alias.value, joined with "JOIN <item> ON 1 = 1".
// A NULL, malformed or non-array col yields no rows.
func (d Dialect) JSONArrayValues(col, alias string) string {
	return "LATERAL json_array_elements_text(CASE WHEN " + col + " IS JSON ARRAY THEN " + col +
		"::json END) AS " + alias + "(value)"
}

// NoIndex returns expr unchanged: Postgres has no hint to keep the planner
// off an index. Kept until its callers drop it.
func (d Dialect) NoIndex(expr string) string { return expr }

// TableExists is a query with one placeholder, a table name, returning a row
// when that table exists in the current schema.
func (d Dialect) TableExists() string {
	return "SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = ?"
}

// ColumnNames is a query with one placeholder, a table name, returning the
// name of each of its columns; no rows when the table does not exist.
func (d Dialect) ColumnNames() string {
	return "SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = ?"
}

// SnapshotTx is the option for a read transaction whose queries all see one
// snapshot: READ COMMITTED takes a new snapshot per statement, so it needs
// REPEATABLE READ.
func (d Dialect) SnapshotTx() *sql.TxOptions {
	return &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
}

// False is a condition that matches no row (a bare 0 is not a boolean on
// Postgres).
const False = "1 = 0"

// Execer runs one statement. Store packages take one where the ingestor
// passes its instrumented exec, so writer-lock timing still shows up on
// /api/perf (#1340); *sql.DB and *sql.Tx are Execers too.
type Execer interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}

// ExecFunc adapts a function to Execer.
type ExecFunc func(query string, args ...interface{}) (sql.Result, error)

func (f ExecFunc) Exec(query string, args ...interface{}) (sql.Result, error) {
	return f(query, args...)
}
