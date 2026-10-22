// Package pgcopy copies tables from a SQLite analyzer DB into Postgres for the
// one-time data migration (see docs/postgres-migration.md, "Data migration").
// Storage packages describe their tables; this package moves the rows.
package pgcopy

import (
	"database/sql"
	"fmt"
	"strings"
)

// Table copies every row of table from src into the same-named Postgres table
// inside tx. cols is the column list, used for both the SELECT and the INSERT;
// kinds has one letter per column: 's' text, 'i' integer, 'f' float, every one
// nullable. Rows are read in orderBy order. Returns the rows copied.
func Table(src *sql.DB, tx *sql.Tx, table, cols, kinds, orderBy string) (int64, error) {
	return TableAs(src, tx, table, cols, cols, kinds, orderBy)
}

// TableAs is Table with separate SQLite select expressions and Postgres
// columns, position for position: e.g. selecting SQLite's implicit "rowid"
// into Postgres's explicit "idx" (D9).
func TableAs(src *sql.DB, tx *sql.Tx, table, selectExprs, cols, kinds, orderBy string) (int64, error) {
	if n := len(strings.Split(cols, ",")); n != len(kinds) || n != len(strings.Split(selectExprs, ",")) {
		return 0, fmt.Errorf("%s: %d columns, %d select expressions, %d kinds", table, n, len(strings.Split(selectExprs, ",")), len(kinds))
	}
	if err := checkKinds(tx, table, cols, kinds); err != nil {
		return 0, err
	}
	rows, err := src.Query("SELECT " + selectExprs + " FROM " + table + " ORDER BY " + orderBy)
	if err != nil {
		return 0, fmt.Errorf("%s: read sqlite: %w", table, err)
	}
	defer rows.Close()
	ins, err := tx.Prepare("INSERT INTO " + table + " (" + cols + ") VALUES (" + dollarList(len(kinds)) + ")")
	if err != nil {
		return 0, fmt.Errorf("%s: %w", table, err)
	}
	defer ins.Close()
	scan := scanNullable(kinds)
	var n int64
	for rows.Next() {
		vals, err := scan(rows)
		if err != nil {
			return n, fmt.Errorf("%s: read sqlite row: %w", table, err)
		}
		if _, err := ins.Exec(vals...); err != nil {
			return n, fmt.Errorf("%s: insert row %d: %w", table, n+1, err)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return n, fmt.Errorf("%s: %w", table, err)
	}
	return n, nil
}

// checkKinds refuses a copy whose declared kinds do not match the Postgres
// columns' types. Postgres would accept a text value for an integer column
// as long as it parses, so a wrong kind would otherwise go unnoticed until a
// value that does not parse turns up mid-migration.
func checkKinds(tx *sql.Tx, table, cols, kinds string) error {
	rows, err := tx.Query(`SELECT column_name, data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = $1`, table)
	if err != nil {
		return fmt.Errorf("%s: read column types: %w", table, err)
	}
	defer rows.Close()
	want := map[string]byte{}
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			return err
		}
		switch typ {
		case "text", "character varying":
			want[name] = 's'
		case "integer", "bigint", "smallint":
			want[name] = 'i'
		case "double precision", "real", "numeric":
			want[name] = 'f'
		default:
			want[name] = '?'
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i, c := range strings.Split(cols, ",") {
		c = strings.Trim(strings.TrimSpace(c), `"`) // a quoted identifier names the same column
		k, ok := want[c]
		if !ok {
			return fmt.Errorf("%s: no Postgres column %q", table, c)
		}
		if k != kinds[i] {
			return fmt.Errorf("%s.%s: copy kind %q but the Postgres column is %q", table, c, kinds[i], k)
		}
	}
	return nil
}

// MoveSequence moves table's identity sequence on column past the highest
// copied value, so new rows do not collide. An empty table leaves it so the
// first row gets 1.
func MoveSequence(tx *sql.Tx, table, column string) error {
	_, err := tx.Exec(fmt.Sprintf(`SELECT setval(pg_get_serial_sequence('%s', '%s'),
		COALESCE(MAX(%s), 1), MAX(%s) IS NOT NULL) FROM %s`, table, column, column, column, table))
	if err != nil {
		return fmt.Errorf("%s: move %s sequence: %w", table, column, err)
	}
	return nil
}

// scanNullable scans one row whose columns have the given kinds into
// insertable values.
func scanNullable(kinds string) func(*sql.Rows) ([]interface{}, error) {
	return func(rows *sql.Rows) ([]interface{}, error) {
		dest := make([]interface{}, len(kinds))
		for i, k := range kinds {
			switch k {
			case 's':
				dest[i] = new(sql.NullString)
			case 'i':
				dest[i] = new(sql.NullInt64)
			case 'f':
				dest[i] = new(sql.NullFloat64)
			default:
				return nil, fmt.Errorf("unknown column kind %q", k)
			}
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		// Pass plain Go values (or nil), not sql.Null*: pgx then sends each
		// with its real type, so a kind that does not match the Postgres
		// column fails the copy instead of relying on an implicit cast.
		vals := make([]interface{}, len(dest))
		for i, d := range dest {
			switch v := d.(type) {
			case *sql.NullString:
				if v.Valid {
					vals[i] = v.String
				}
			case *sql.NullInt64:
				if v.Valid {
					vals[i] = v.Int64
				}
			case *sql.NullFloat64:
				if v.Valid {
					vals[i] = v.Float64
				}
			}
		}
		return vals, nil
	}
}

// dollarList returns "$1, $2, …, $n".
func dollarList(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf("$%d", i+1)
	}
	return strings.Join(parts, ", ")
}
