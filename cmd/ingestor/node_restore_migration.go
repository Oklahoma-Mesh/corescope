package main

import (
	"database/sql"
	"errors"
)

// restoreArchivedNodeHistory repairs nodes that came back from inactive_nodes
// before the upsert kept their history: they restarted first_seen and
// advert_count. The archived row ended before the node's current row began,
// so its first_seen is the real one and its adverts come on top. Runs once
// per database (_migrations row node_restore_archived_history_v1, as
// upstream names it) and returns the nodes repaired.
func restoreArchivedNodeHistory(db *sql.DB) (int64, error) {
	var done int
	err := db.QueryRow(`SELECT 1 FROM _migrations WHERE name = 'node_restore_archived_history_v1'`).Scan(&done)
	if err == nil {
		return 0, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`
		UPDATE nodes SET
			first_seen = i.first_seen,
			advert_count = COALESCE(nodes.advert_count, 0) + COALESCE(i.advert_count, 0)
		FROM inactive_nodes i
		WHERE i.public_key = nodes.public_key
		  AND i.first_seen < nodes.first_seen AND i.last_seen <= nodes.first_seen`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if _, err := tx.Exec(`INSERT INTO _migrations (name) VALUES ('node_restore_archived_history_v1') ON CONFLICT DO NOTHING`); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}
