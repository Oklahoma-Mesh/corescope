// Package users is CoreScope's optional account store (user management,
// docs/user-guide/accounts.md). It keeps the accounts
// in a schema of their own in the analyzer's Postgres database. cmd/server
// never writes measurement data (#1283); this package is the single, opt-in
// exception, and its connections cannot name the analyzer's tables (see
// OpenPostgres).
package users

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

var (
	ErrNotFound     = errors.New("users: not found")
	ErrEmailTaken   = errors.New("users: email already registered")
	ErrTokenInvalid = errors.New("users: token invalid or already used")
	ErrTokenExpired = errors.New("users: token expired")
	// ErrAccountChanged: the account is no longer pending with the
	// password hash the caller verified (a re-register or an admin got
	// there first).
	ErrAccountChanged = errors.New("users: account changed since it was read")
	// ErrNoScopes: a device session must name what it may do; an empty
	// scope list would mean full (web) access.
	ErrNoScopes  = errors.New("users: a device session needs at least one scope")
	ErrBadPubkey = errors.New("users: pubkey must be 64 hex characters")
	// Link challenges (companion linking). A challenge is consumed by every
	// lookup, whichever of these it returns.
	ErrChallengeMissing  = errors.New("users: link challenge unknown or already used")
	ErrChallengeExpired  = errors.New("users: link challenge expired")
	ErrChallengeMismatch = errors.New("users: link challenge bound to another user or pubkey")
	// ErrMQTTLoginExists: the user already has an observer MQTT login.
	ErrMQTTLoginExists = errors.New("users: observer login already exists")
)

// noLimit asks a list for every row (the account export); see limitArg.
const noLimit = -1

// Store is the account store handle. Safe for concurrent use.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// limitArg is the LIMIT argument for limit: noLimit becomes NULL, which
// means no limit (Postgres refuses a negative one).
func (s *Store) limitArg(limit int) any {
	if limit == noLimit {
		return nil
	}
	return limit
}

// boolInt stores a bool in an INTEGER column as 1 or 0.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// SetClock replaces the time source. Tests only.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

type rowScanner interface{ Scan(dest ...any) error }

func unix(t time.Time) int64     { return t.Unix() }
func fromUnix(v int64) time.Time { return time.Unix(v, 0).UTC() }

func fromNullUnix(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromUnix(v.Int64)
	return &t
}

func nullInt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func expectOne(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func isUniqueViolation(err error) bool {
	// Postgres's unique_violation code as pgx reports it.
	return err != nil && strings.Contains(err.Error(), "SQLSTATE 23505")
}
