// Package dialect holds the SQL differences between SQLite and Postgres that
// the storage packages under internal/store share. Each storage package owns
// its own statements; this package only renders the few pieces that are
// spelled differently.
package dialect

import (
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
