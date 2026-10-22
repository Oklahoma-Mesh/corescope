// Package dialect holds the SQL differences between SQLite and Postgres that
// the storage packages under internal/store share. Each storage package owns
// its own statements; this package only renders the few pieces that are
// spelled differently.
package dialect

import (
	"database/sql"
	"strconv"
	"strings"
)

// Dialect selects the SQL flavour a storage package emits.
type Dialect int

const (
	SQLite Dialect = iota
	Postgres
)

func (d Dialect) String() string {
	if d == Postgres {
		return "postgres"
	}
	return "sqlite"
}

// Rebind rewrites ? placeholders to $1, $2, ... for Postgres. Statements in
// internal/store never contain a literal '?' inside a string constant, so a
// plain scan is enough.
func (d Dialect) Rebind(q string) string {
	if d != Postgres {
		return q
	}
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
// hour, or of its UTC day when day is true, and formats the result as RFC 3339
// so bucket labels look the same on both databases.
func (d Dialect) TimeBucket(col string, day bool) string {
	if d == Postgres {
		f := `YYYY-MM-DD"T"HH24":00:00Z"`
		if day {
			f = `YYYY-MM-DD"T00:00:00Z"`
		}
		return `to_char(` + col + `::timestamptz AT TIME ZONE 'UTC', '` + f + `')`
	}
	f := "%Y-%m-%dT%H:00:00Z"
	if day {
		f = "%Y-%m-%dT00:00:00Z"
	}
	return "strftime('" + f + "', " + col + ")"
}

// DescNullsLast orders a column descending with NULLs at the end on both
// databases. SQLite treats NULL as the smallest value, so DESC already puts it
// last; Postgres treats it as the largest and would put it first.
func (d Dialect) DescNullsLast(col string) string {
	if d == Postgres {
		return col + " DESC NULLS LAST"
	}
	return col + " DESC"
}

// AscNullsFirst orders a column ascending with NULLs first on both databases,
// SQLite's own ASC order; Postgres would put them last.
func (d Dialect) AscNullsFirst(col string) string {
	if d == Postgres {
		return col + " ASC NULLS FIRST"
	}
	return col + " ASC"
}

// Like renders a case-insensitive LIKE with one placeholder. SQLite's LIKE
// ignores ASCII case; Postgres's LIKE does not, ILIKE does.
func (d Dialect) Like(col string) string {
	if d == Postgres {
		return col + " ILIKE ?"
	}
	return col + " LIKE ?"
}

// InJSONArray renders "col is one of the strings in a JSON array parameter":
// one placeholder however many values, so a long list stays a single bound
// parameter instead of thousands of placeholders.
func (d Dialect) InJSONArray(col string) string {
	if d == Postgres {
		return col + " IN (SELECT json_array_elements_text(?::json))"
	}
	return col + " IN (SELECT value FROM json_each(?))"
}

// ObserverKey is the observers column that observations.observer_idx refers
// to (D9): SQLite's implicit rowid, an explicit idx column on Postgres.
func (d Dialect) ObserverKey(alias string) string { return d.RowKey(alias) }

// RowKey is a table's row key where SQLite code relies on the implicit rowid
// (a join key, or insertion order on ties): rowid on SQLite, the explicit idx
// identity column that table has on Postgres, filled from rowid by its copy.
func (d Dialect) RowKey(alias string) string {
	if d == Postgres {
		return alias + ".idx"
	}
	return alias + ".rowid"
}

// EpochISO formats a Unix-seconds column as RFC 3339 UTC with milliseconds
// ("2026-10-22T04:05:06.000Z"), SQLite's strftime('%Y-%m-%dT%H:%M:%fZ', col,
// 'unixepoch').
func (d Dialect) EpochISO(col string) string {
	if d == Postgres {
		return `to_char(to_timestamp(` + col + `) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')`
	}
	return `strftime('%Y-%m-%dT%H:%M:%fZ', ` + col + `, 'unixepoch')`
}

// MinuteBucket truncates an RFC 3339 TEXT timestamp column to a multiple of
// minutes within its UTC hour (minutes < 60), or to a multiple of minutes/60
// hours within its UTC day, formatted "YYYY-MM-DDTHH:MM:00Z". minutes must
// divide 60 or be a multiple of 60 dividing 1440.
func (d Dialect) MinuteBucket(col string, minutes int) string {
	if d == Postgres {
		return `to_char(date_bin('` + strconv.Itoa(minutes) + ` minutes', ` + col +
			`::timestamptz AT TIME ZONE 'UTC', TIMESTAMP '2000-01-01'), 'YYYY-MM-DD"T"HH24:MI:00"Z"')`
	}
	if minutes < 60 {
		n := strconv.Itoa(minutes)
		return `strftime('%Y-%m-%dT%H:', ` + col + `) || printf('%02d', (CAST(strftime('%M', ` + col + `) AS INTEGER) / ` +
			n + `) * ` + n + `) || ':00Z'`
	}
	h := strconv.Itoa(minutes / 60)
	return `strftime('%Y-%m-%dT', ` + col + `) || printf('%02d', (CAST(strftime('%H', ` + col + `) AS INTEGER) / ` +
		h + `) * ` + h + `) || ':00:00Z'`
}

// GroupConcatDistinct joins the distinct non-NULL values of expr with commas,
// in no particular order.
func (d Dialect) GroupConcatDistinct(expr string) string {
	if d == Postgres {
		return "string_agg(DISTINCT " + expr + ", ',')"
	}
	return "GROUP_CONCAT(DISTINCT " + expr + ")"
}

// Contains renders "col contains the placeholder's text" as a plain substring
// test, without LIKE's wildcards.
func (d Dialect) Contains(col string) string {
	if d == Postgres {
		return "strpos(" + col + ", ?) > 0"
	}
	return "INSTR(" + col + ", ?) > 0"
}

// JSONArrayValues is a FROM item yielding one row per element of the JSON
// array in col, as text in alias.value, joined with "JOIN <item> ON 1 = 1".
// A NULL, malformed or non-array col yields no rows on both databases.
func (d Dialect) JSONArrayValues(col, alias string) string {
	if d == Postgres {
		return "LATERAL json_array_elements_text(CASE WHEN " + col + " IS JSON ARRAY THEN " + col +
			"::json END) AS " + alias + "(value)"
	}
	return "json_each(CASE WHEN json_valid(" + col + ") AND json_type(" + col + ") = 'array' THEN " + col +
		" END) AS " + alias
}

// NoIndex marks expr so SQLite's planner does not use an index for it (a
// unary +). Postgres has no such hint and rejects + on text, so it gets expr.
func (d Dialect) NoIndex(expr string) string {
	if d == Postgres {
		return expr
	}
	return "+" + expr
}

// TableExists is a query with one placeholder, a table name, returning a row
// when that table exists (in the current schema on Postgres).
func (d Dialect) TableExists() string {
	if d == Postgres {
		return "SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = ?"
	}
	return "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?"
}

// ColumnNames is a query with one placeholder, a table name, returning the
// name of each of its columns; no rows when the table does not exist.
func (d Dialect) ColumnNames() string {
	if d == Postgres {
		return "SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = ?"
	}
	return "SELECT name FROM pragma_table_info(?)"
}

// SnapshotTx is the option for a read transaction whose queries all see one
// snapshot. A SQLite read transaction in WAL mode is one already; Postgres's
// default READ COMMITTED takes a new snapshot per statement, so it needs
// REPEATABLE READ.
func (d Dialect) SnapshotTx() *sql.TxOptions {
	if d == Postgres {
		return &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	}
	return nil
}

// False is a condition that matches no row, valid on both databases (a bare
// 0 is not a boolean on Postgres).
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
