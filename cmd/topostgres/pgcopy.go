package main

import (
	"database/sql"
	"fmt"
	"strings"
)

// table is one table's copy: SQLite select expressions and Postgres columns,
// position for position (selects empty means the same as cols), with one kind
// letter per column: 's' text, 'i' integer, 'f' float, every one nullable.
// Rows are read in order (a SQLite ORDER BY). identity, if set, is the
// Postgres identity column whose sequence the copy moves past the copied
// values. An optional table is copied only when the source has it: older
// databases may lack it.
type table struct {
	name, selects, cols, kinds, order, identity string
	optional                                    bool
}

func (t table) sourceSelects() string {
	if t.selects == "" {
		return t.cols
	}
	return t.selects
}

// targetOrder is order on the Postgres side, where SQLite's implicit rowid
// is the identity column it was copied into (D9).
func (t table) targetOrder() string {
	if t.order == "rowid" {
		return t.identity
	}
	return t.order
}

// copyTable copies every row of t from src into the same-named Postgres
// table inside tx, then moves its identity sequence on. Returns the rows
// copied.
func copyTable(src *sql.DB, tx *sql.Tx, t table) (int64, error) {
	n, err := copyRows(src, tx, t)
	if err != nil || t.identity == "" {
		return n, err
	}
	return n, moveSequence(tx, t.name, t.identity)
}

func copyRows(src *sql.DB, tx *sql.Tx, t table) (int64, error) {
	sel := t.sourceSelects()
	if n := len(strings.Split(t.cols, ",")); n != len(t.kinds) || n != len(strings.Split(sel, ",")) {
		return 0, fmt.Errorf("%s: %d columns, %d select expressions, %d kinds", t.name, n, len(strings.Split(sel, ",")), len(t.kinds))
	}
	if err := checkKinds(tx, t.name, t.cols, t.kinds); err != nil {
		return 0, err
	}
	rows, err := src.Query("SELECT " + sel + " FROM " + t.name + " ORDER BY " + t.order)
	if err != nil {
		return 0, fmt.Errorf("%s: read sqlite: %w", t.name, err)
	}
	defer rows.Close()
	ins, err := tx.Prepare("INSERT INTO " + t.name + " (" + t.cols + ") VALUES (" + dollarList(len(t.kinds)) + ")")
	if err != nil {
		return 0, fmt.Errorf("%s: %w", t.name, err)
	}
	defer ins.Close()
	scan := scanNullable(t.kinds)
	var n int64
	for rows.Next() {
		vals, err := scan(rows)
		if err != nil {
			return n, fmt.Errorf("%s: read sqlite row: %w", t.name, err)
		}
		if _, err := ins.Exec(vals...); err != nil {
			return n, fmt.Errorf("%s: insert row %d: %w", t.name, n+1, err)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return n, fmt.Errorf("%s: %w", t.name, err)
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

// moveSequence moves table's identity sequence on column past the highest
// copied value, so new rows do not collide. An empty table leaves it so the
// first row gets 1.
func moveSequence(tx *sql.Tx, table, column string) error {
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
