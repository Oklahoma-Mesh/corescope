package main

import (
	"database/sql"
	"fmt"

	"github.com/meshcore-analyzer/pgconn"
	"github.com/meshcore-analyzer/users"
)

// The users.db schema versions the copy reads: upstream's v6, and v8 with the
// observer MQTT login tables (v7 never runs alone: a server opening it
// migrates straight on to v8). The Postgres store numbers its versions the
// same way and upgrades itself to the latest.
const (
	usersSchemaVersion      = 6
	usersLoginSchemaVersion = 8
)

// usersLoginSteps copies the tables v8 adds, after the accounts they refer to.
var usersLoginSteps = []step{{"observer logins", []table{
	{name: "mqtt_logins", cols: "user_id, username, password_hash, password_enc, created_at, revoked_at, last_auth_at",
		kinds: "isssiii", order: "user_id"},
	{name: "observer_bindings", cols: "pubkey, user_id, bound_at, bound_by, confirmed_at", kinds: "siisi", order: "pubkey"},
}}}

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
	steps := usersSteps
	switch v {
	case usersSchemaVersion:
	case usersLoginSchemaVersion:
		steps = append(append([]step{}, usersSteps...), usersLoginSteps...)
	default:
		return fmt.Errorf("users: source schema version %d, want %d or %d: open it with the last SQLite build first",
			v, usersSchemaVersion, usersLoginSchemaVersion)
	}
	if err := checkSourceTables(src, steps); err != nil {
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
	if err := checkTargetEmpty(dst, steps); err != nil {
		return fmt.Errorf("users: %w", err)
	}
	return copySteps(src, dst, steps, func(format string, args ...interface{}) {
		logf("users."+format, args...)
	})
}

// openSQLite opens a SQLite file read-only.
func openSQLite(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?mode=ro")
}
