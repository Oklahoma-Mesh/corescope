package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
)

// Async migrations on Postgres.
//
// A Postgres database starts at the final schema with already-migrated data
// (D16), so the SQLite migrations upstream schedules through this runner do
// not exist here. What remains are data corrections that are worth running
// against any database, whatever it was copied from: each is registered in
// _async_migrations (created by ingeststate.PostgresDDL), runs once in the
// background after OpenStore returns, and is recorded done, failed or
// cancelled. A migration that is not done runs again on the next boot.

// asyncMigrationNow is the "YYYY-MM-DD HH:MM:SS" UTC text form the table's
// rows use (the form of rows copied from SQLite).
const asyncMigrationNow = `to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS')`

// RunAsyncMigration registers name and runs fn in a goroutine, unless name is
// already recorded done. It returns once the migration is registered; boot
// does not wait for fn.
func (s *Store) RunAsyncMigration(ctx context.Context, name string, fn func(context.Context, *sql.DB) error) error {
	var existing string
	switch err := s.db.QueryRow(`SELECT status FROM _async_migrations WHERE name = ?`, name).Scan(&existing); {
	case err == nil:
		if existing == "done" {
			return nil
		}
		if _, err := s.db.Exec(`UPDATE _async_migrations
			SET status = 'pending_async', started_at = `+asyncMigrationNow+`, ended_at = NULL, error = NULL
			WHERE name = ?`, name); err != nil {
			return fmt.Errorf("reset async migration %q: %w", name, err)
		}
	case errors.Is(err, sql.ErrNoRows):
		if _, err := s.db.Exec(`INSERT INTO _async_migrations (name, status) VALUES (?, 'pending_async')`, name); err != nil {
			return fmt.Errorf("register async migration %q: %w", name, err)
		}
	default:
		return fmt.Errorf("lookup async migration %q: %w", name, err)
	}

	s.backfillWg.Add(1)
	go func() {
		defer s.backfillWg.Done()
		var runErr error
		defer func() {
			if r := recover(); r != nil {
				runErr = fmt.Errorf("panic: %v", r)
				log.Printf("[async-migration] %q panic recovered: %v", name, r)
			}
			if runErr != nil {
				status, label := "failed", "FAILED"
				if errors.Is(runErr, context.Canceled) {
					status, label = "cancelled", "cancelled"
				}
				if _, err := s.db.Exec(`UPDATE _async_migrations
					SET status = ?, ended_at = `+asyncMigrationNow+`, error = ?
					WHERE name = ?`, status, runErr.Error(), name); err != nil {
					log.Printf("[async-migration] failed to record %s for %q: %v", status, name, err)
				}
				log.Printf("[async-migration] %q %s: %v", name, label, runErr)
				return
			}
			if _, err := s.db.Exec(`UPDATE _async_migrations
				SET status = 'done', ended_at = `+asyncMigrationNow+`, error = NULL
				WHERE name = ?`, name); err != nil {
				log.Printf("[async-migration] failed to mark %q done: %v", name, err)
				return
			}
			log.Printf("[async-migration] %q done", name)
		}()
		log.Printf("[async-migration] %q starting (boot continues)", name)
		runErr = fn(ctx, s.db)
	}()
	return nil
}

// AsyncMigrationStatus returns the recorded status of a migration
// (sql.ErrNoRows if it was never registered).
func (s *Store) AsyncMigrationStatus(name string) (string, error) {
	var status string
	err := s.db.QueryRow(`SELECT status FROM _async_migrations WHERE name = ?`, name).Scan(&status)
	return status, err
}

// WaitForAsyncMigrations blocks until the scheduled migrations finish. For
// tests and shutdown; boot does not call it.
func (s *Store) WaitForAsyncMigrations() {
	s.backfillWg.Wait()
}
