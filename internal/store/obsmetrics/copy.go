package obsmetrics

import (
	"database/sql"
	"fmt"
)

// CopyToPostgres copies every observer_metrics row from a SQLite analyzer DB
// into an empty Postgres table created from PostgresDDL, values unchanged.
// Returns the number of rows copied.
func CopyToPostgres(src, dst *sql.DB) (int64, error) {
	rows, err := src.Query(`SELECT observer_id, timestamp, ` + sampleCols + ` FROM observer_metrics ORDER BY observer_id, timestamp`)
	if err != nil {
		return 0, fmt.Errorf("read sqlite: %w", err)
	}
	defer rows.Close()

	tx, err := dst.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ins, err := tx.Prepare(`INSERT INTO observer_metrics (observer_id, "timestamp", ` + sampleCols + `)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`)
	if err != nil {
		return 0, err
	}
	defer ins.Close()

	var n int64
	for rows.Next() {
		var oid, ts string
		var nf sql.NullFloat64
		var tx1, rx, errs, batt, sent, recv sql.NullInt64
		if err := rows.Scan(&oid, &ts, &nf, &tx1, &rx, &errs, &batt, &sent, &recv); err != nil {
			return n, fmt.Errorf("read sqlite row: %w", err)
		}
		if _, err := ins.Exec(oid, ts, nf, tx1, rx, errs, batt, sent, recv); err != nil {
			return n, fmt.Errorf("insert %s %s: %w", oid, ts, err)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	return n, tx.Commit()
}
