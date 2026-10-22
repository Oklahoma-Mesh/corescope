package main

import (
	"database/sql"
	"fmt"

	"github.com/meshcore-analyzer/pgconn"
	"github.com/meshcore-analyzer/users"
)

// usersSchemaVersion is the users.db schema version the copy reads: the
// version the Postgres account tables start at.
const usersSchemaVersion = 6

// usersSteps copies every account table in foreign-key order. mail_events
// selects SQLite's rowid into idx.
var usersSteps = []step{{"accounts", []table{
	{name: "users", cols: "id, email, display_name, password_hash, role, status, created_at, activated_at, activated_by, last_login_at, email_bouncing",
		kinds: "isssssiiiii", order: "id", identity: "id"},
	{name: "sessions", cols: "id, token_hash, user_id, csrf_token, created_at, expires_at, last_seen_at, user_agent, kind, label, scopes",
		kinds: "isisiiissss", order: "id", identity: "id"},
	{name: "tokens", cols: "token_hash, user_id, purpose, new_email, expires_at, used_at", kinds: "sissii", order: "token_hash"},
	{name: "audit_log", cols: "id, at, actor_user_id, action, target_user_id, detail", kinds: "iiisis", order: "id", identity: "id"},
	{name: "mail_log", cols: "id, user_id, to_email, purpose, provider_message_id, sent_at, last_event, last_event_at, last_reason",
		kinds: "iisssisis", order: "id", identity: "id"},
	{name: "mail_events", selects: "rowid, mail_id, event, at, reason", cols: "idx, mail_id, event, at, reason",
		kinds: "iisis", order: "rowid", identity: "idx"},
	{name: "user_settings", cols: "user_id, doc, revision, generation, updated_at", kinds: "isisi", order: "user_id"},
	{name: "proposals", cols: "id, kind, subject, status, proposer_id, reviewer_id, note, created_at, decided_at",
		kinds: "isssiisii", order: "id", identity: "id"},
	{name: "notification_prefs", cols: "user_id, enabled, events, unsub_token, updated_at", kinds: "iissi", order: "user_id"},
	{name: "notification_watches", cols: "user_id, pubkey, created_at", kinds: "isi", order: "user_id, pubkey"},
	{name: "notification_state", cols: "user_id, event, subject, state, changed_at", kinds: "isssi", order: "user_id, event, subject"},
	{name: "companion_links", cols: "pubkey, user_id, name, linked_at", kinds: "sisi", order: "pubkey"},
	{name: "link_challenges", cols: "challenge_hash, user_id, pubkey, expires_at", kinds: "sisi", order: "challenge_hash"},
}}}

// copyUsers copies a users.db into a schema of the Postgres database (the
// server keeps its accounts in users.PostgresSchema), which must have no
// accounts yet. Ids are kept and the identity sequences moved on.
func copyUsers(path, dsn, schema string, logf func(string, ...interface{})) error {
	if !fileExists(path) {
		return fmt.Errorf("users database %s does not exist", path)
	}
	src, err := openSQLite(path)
	if err != nil {
		return err
	}
	defer src.Close()
	var v int
	if err := src.QueryRow(`SELECT version FROM schema_version`).Scan(&v); err != nil {
		return fmt.Errorf("users: source schema version: %w", err)
	}
	if v != usersSchemaVersion {
		return fmt.Errorf("users: source schema version %d, want %d: open it with the last SQLite build first", v, usersSchemaVersion)
	}
	if err := checkSourceTables(src, usersSteps); err != nil {
		return fmt.Errorf("users: %w", err)
	}
	// Opening the store creates the schema and its tables.
	st, err := users.OpenPostgres(dsn, schema)
	if err != nil {
		return err
	}
	st.Close()
	scoped, err := pgconn.WithParam(dsn, "search_path", schema)
	if err != nil {
		return err
	}
	dst, err := pgconn.Open(scoped)
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := checkTargetEmpty(dst, usersSteps); err != nil {
		return fmt.Errorf("users: %w", err)
	}
	return copySteps(src, dst, usersSteps, func(format string, args ...interface{}) {
		logf("users."+format, args...)
	})
}

// openSQLite opens a SQLite file read-only.
func openSQLite(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?mode=ro")
}
