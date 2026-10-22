package pgconn

import (
	"database/sql"
	"fmt"
)

// CheckCollation returns an error unless the current database orders text
// byte by byte, as SQLite does (D15). CoreScope compares text timestamps and
// keys with < and ORDER BY; under a linguistic collation such as en_US,
// 'ab12' sorts before 'AB12' and the two databases would disagree. It tests
// the behaviour rather than the collation's name, which differs between
// locale providers.
func CheckCollation(db *sql.DB) error {
	var bytewise bool
	if err := db.QueryRow(`SELECT 'B' < 'a' AND 'Z' < 'a' AND 'ab12' > 'AB12'`).Scan(&bytewise); err != nil {
		return fmt.Errorf("checking the database collation: %w", err)
	}
	if bytewise {
		return nil
	}
	var collate string
	db.QueryRow(`SELECT datcollate FROM pg_database WHERE datname = current_database()`).Scan(&collate)
	return fmt.Errorf("the database collation (%q) does not order text byte by byte; "+
		"create the database with LC_COLLATE 'C' (CloudNativePG's default)", collate)
}
