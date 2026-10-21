package dropped

import (
	"database/sql"
	"fmt"
)

// CopyToPostgres copies every dropped_packets row from a SQLite analyzer DB
// into an empty Postgres table created from PostgresDDL, keeping IDs and the
// stored dropped_at text, then moves the identity sequence past the copied
// IDs so new inserts do not collide. Returns the number of rows copied.
//
// dropped_at is read with CAST(... AS TEXT): selected bare, the SQLite driver
// would turn the DATETIME column into time.Time and the copy would store the
// RFC 3339 form instead of what SQLite holds.
func CopyToPostgres(src, dst *sql.DB) (int64, error) {
	rows, err := src.Query(`SELECT id, hash, raw_hex, reason, observer_id, observer_name, node_pubkey, node_name,
		CAST(dropped_at AS TEXT) FROM dropped_packets ORDER BY id`)
	if err != nil {
		return 0, fmt.Errorf("read sqlite: %w", err)
	}
	defer rows.Close()

	tx, err := dst.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ins, err := tx.Prepare(`INSERT INTO dropped_packets
		(id, hash, raw_hex, reason, observer_id, observer_name, node_pubkey, node_name, dropped_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`)
	if err != nil {
		return 0, err
	}
	defer ins.Close()

	var n int64
	for rows.Next() {
		var id int64
		var hash, rawHex, reason, obsID, obsName, pubkey, name, at sql.NullString
		if err := rows.Scan(&id, &hash, &rawHex, &reason, &obsID, &obsName, &pubkey, &name, &at); err != nil {
			return n, fmt.Errorf("read sqlite row: %w", err)
		}
		if _, err := ins.Exec(id, hash, rawHex, reason, obsID, obsName, pubkey, name, at); err != nil {
			return n, fmt.Errorf("insert id %d: %w", id, err)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	if _, err := tx.Exec(`SELECT setval(pg_get_serial_sequence('dropped_packets', 'id'),
		COALESCE(MAX(id), 1), MAX(id) IS NOT NULL) FROM dropped_packets`); err != nil {
		return n, fmt.Errorf("move id sequence: %w", err)
	}
	return n, tx.Commit()
}
