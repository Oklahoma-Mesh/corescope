package users

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/meshcore-analyzer/pgconn"
)

// postgresSchemaVersion is the schema version this binary works with. The
// numbers follow upstream's SQLite migrations, so a users.db copied by
// cmd/topostgres keeps its version.
const postgresSchemaVersion = 9

// postgresBaseVersion is the version postgresDDL creates; postgresUpgrades
// take a database from there to postgresSchemaVersion. A new database takes
// the same steps as an existing one.
const postgresBaseVersion = 6

// postgresUpgrades[v] takes a database at version v to v+1.
var postgresUpgrades = map[int]string{
	// v7: personal MQTT logins for observers, and the observer pubkeys bound
	// to their owners (first claim wins; NULL user_id = orphaned).
	6: `
CREATE TABLE mqtt_logins (
	user_id       BIGINT PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
	username      TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	password_enc  TEXT NOT NULL,
	created_at    BIGINT NOT NULL,
	revoked_at    BIGINT,
	last_auth_at  BIGINT
);
CREATE TABLE observer_bindings (
	pubkey   TEXT PRIMARY KEY,
	user_id  BIGINT REFERENCES users (id) ON DELETE SET NULL,
	bound_at BIGINT NOT NULL,
	bound_by TEXT NOT NULL CHECK (bound_by IN ('auto', 'admin'))
);
CREATE INDEX observer_bindings_user ON observer_bindings (user_id);
`,
	// v8: confirmed_at is set once the owner's own personal login has
	// published under the bound pubkey; 'auto' bindings are born from that
	// login, so they count as confirmed at bound_at.
	7: `
ALTER TABLE observer_bindings ADD COLUMN confirmed_at BIGINT;
UPDATE observer_bindings SET confirmed_at = bound_at WHERE bound_by = 'auto';
`,
	// v9: repeater claims and community-maintained repeater details.
	8: `
CREATE TABLE repeater_claims (
	pubkey     TEXT NOT NULL,
	user_id    BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	claimed_at BIGINT NOT NULL,
	PRIMARY KEY (pubkey, user_id)
);
CREATE INDEX repeater_claims_user ON repeater_claims (user_id);
CREATE TABLE repeater_info (
	pubkey     TEXT PRIMARY KEY,
	height_m   DOUBLE PRECISION,
	gain_dbi   DOUBLE PRECISION NOT NULL DEFAULT 0,
	status     TEXT CHECK (status IN ('active', 'maintenance', 'decommissioned')),
	power      TEXT CHECK (power IN ('mains', 'battery', 'solar')),
	notes      TEXT NOT NULL DEFAULT '',
	updated_at BIGINT NOT NULL,
	updated_by BIGINT REFERENCES users (id) ON DELETE SET NULL
);
`,
}

// PostgresSchema is the schema OpenPostgres keeps the account tables in by
// default, apart from the analyzer's tables in the same database.
const PostgresSchema = "users"

var schemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// OpenPostgres opens the account store in the given schema of a Postgres
// database, creating the schema and its tables if needed. The connection's
// search_path is that schema alone, so this store cannot reach the
// analyzer's tables by name: the server writes accounts, never measurement
// data (#1283).
func OpenPostgres(dsn, schema string) (*Store, error) {
	if !schemaName.MatchString(schema) {
		return nil, fmt.Errorf("users: schema name %q", schema)
	}
	admin, err := pgconn.Open(dsn)
	if err != nil {
		return nil, fmt.Errorf("users: open postgres: %w", err)
	}
	_, err = admin.Exec(`CREATE SCHEMA IF NOT EXISTS ` + schema)
	admin.Close()
	if err != nil {
		return nil, fmt.Errorf("users: create schema %s: %w", schema, err)
	}
	scoped, err := pgconn.WithParam(dsn, "search_path", schema)
	if err != nil {
		return nil, err
	}
	db, err := pgconn.Open(scoped)
	if err != nil {
		return nil, fmt.Errorf("users: open postgres: %w", err)
	}
	db.SetMaxOpenConns(4)
	if err := pgconn.CheckCollation(db); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db, now: time.Now}
	if err := s.createPostgres(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// createPostgres creates the tables on a new database, brings an older one
// up to postgresSchemaVersion, and refuses a newer one. All in one
// transaction: a failed upgrade leaves the database as it was.
func (s *Store) createPostgres() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("users: schema_version: %w", err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Two servers starting together must not both upgrade.
	if _, err := tx.Exec(`LOCK TABLE schema_version IN EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("users: lock schema_version: %w", err)
	}
	var v int
	err = tx.QueryRow(`SELECT version FROM schema_version`).Scan(&v)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.Exec(postgresDDL); err != nil {
			return fmt.Errorf("users: create tables: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_version (version) VALUES (?)`, postgresBaseVersion); err != nil {
			return err
		}
		v = postgresBaseVersion
	case err != nil:
		return fmt.Errorf("users: read schema_version: %w", err)
	case v > postgresSchemaVersion || v < postgresBaseVersion:
		return fmt.Errorf("users: database schema version %d, this binary expects %d", v, postgresSchemaVersion)
	case v == postgresSchemaVersion:
		return nil
	}
	for ; v < postgresSchemaVersion; v++ {
		if _, err := tx.Exec(postgresUpgrades[v]); err != nil {
			return fmt.Errorf("users: upgrade schema %d to %d: %w", v, v+1, err)
		}
	}
	if _, err := tx.Exec(`UPDATE schema_version SET version = ?`, v); err != nil {
		return err
	}
	return tx.Commit()
}

// postgresDDL is the account schema at postgresBaseVersion. Ids are
// identity columns, times BIGINT Unix seconds. mail_events.idx keeps events
// of the same second in arrival order.
const postgresDDL = `
CREATE TABLE users (
	id             BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	email          TEXT NOT NULL UNIQUE,
	display_name   TEXT NOT NULL,
	password_hash  TEXT NOT NULL,
	role           TEXT NOT NULL DEFAULT 'user' CHECK (role IN ('user', 'admin')),
	status         TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'active', 'disabled')),
	created_at     BIGINT NOT NULL,
	activated_at   BIGINT,
	activated_by   BIGINT,
	last_login_at  BIGINT,
	email_bouncing INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE sessions (
	id           BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	token_hash   TEXT NOT NULL UNIQUE,
	user_id      BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	csrf_token   TEXT NOT NULL,
	created_at   BIGINT NOT NULL,
	expires_at   BIGINT NOT NULL,
	last_seen_at BIGINT NOT NULL,
	user_agent   TEXT NOT NULL DEFAULT '',
	kind         TEXT NOT NULL DEFAULT 'web' CHECK (kind IN ('web', 'device')),
	label        TEXT NOT NULL DEFAULT '',
	scopes       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX sessions_user ON sessions (user_id);
CREATE TABLE tokens (
	token_hash TEXT PRIMARY KEY,
	user_id    BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	purpose    TEXT NOT NULL CHECK (purpose IN ('activate', 'reset', 'email_change')),
	new_email  TEXT,
	expires_at BIGINT NOT NULL,
	used_at    BIGINT
);
CREATE INDEX tokens_user ON tokens (user_id, purpose);
CREATE TABLE audit_log (
	id             BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	at             BIGINT NOT NULL,
	actor_user_id  BIGINT,
	action         TEXT NOT NULL,
	target_user_id BIGINT,
	detail         TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX audit_target ON audit_log (target_user_id);
CREATE INDEX audit_actor ON audit_log (actor_user_id);
CREATE INDEX audit_at ON audit_log (at);
CREATE TABLE mail_log (
	id                  BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	user_id             BIGINT REFERENCES users (id) ON DELETE SET NULL,
	to_email            TEXT NOT NULL,
	purpose             TEXT NOT NULL,
	provider_message_id TEXT,
	sent_at             BIGINT NOT NULL,
	last_event          TEXT NOT NULL DEFAULT 'sent',
	last_event_at       BIGINT NOT NULL,
	last_reason         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX mail_user ON mail_log (user_id);
CREATE UNIQUE INDEX mail_msgid ON mail_log (provider_message_id) WHERE provider_message_id IS NOT NULL;
CREATE TABLE mail_events (
	idx     BIGINT GENERATED BY DEFAULT AS IDENTITY UNIQUE NOT NULL,
	mail_id BIGINT NOT NULL REFERENCES mail_log (id) ON DELETE CASCADE,
	event   TEXT NOT NULL,
	at      BIGINT NOT NULL,
	reason  TEXT NOT NULL DEFAULT '',
	UNIQUE (mail_id, event, at)
);
CREATE TABLE user_settings (
	user_id    BIGINT PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
	doc        TEXT NOT NULL,
	revision   BIGINT NOT NULL,
	generation TEXT NOT NULL,
	updated_at BIGINT NOT NULL
);
CREATE TABLE proposals (
	id          BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	kind        TEXT NOT NULL,
	subject     TEXT NOT NULL,
	status      TEXT NOT NULL CHECK (status IN ('pending', 'approved', 'rejected', 'revoked')),
	proposer_id BIGINT REFERENCES users (id) ON DELETE SET NULL,
	reviewer_id BIGINT REFERENCES users (id) ON DELETE SET NULL,
	note        TEXT NOT NULL DEFAULT '',
	created_at  BIGINT NOT NULL,
	decided_at  BIGINT
);
CREATE UNIQUE INDEX proposals_kind_subject ON proposals (kind, subject);
CREATE INDEX proposals_status ON proposals (status);
CREATE TABLE notification_prefs (
	user_id     BIGINT PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
	enabled     INTEGER NOT NULL DEFAULT 1,
	events      TEXT NOT NULL DEFAULT '',
	unsub_token TEXT NOT NULL UNIQUE,
	updated_at  BIGINT NOT NULL
);
CREATE TABLE notification_watches (
	user_id    BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	pubkey     TEXT NOT NULL,
	created_at BIGINT NOT NULL,
	PRIMARY KEY (user_id, pubkey)
);
CREATE TABLE notification_state (
	user_id    BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	event      TEXT NOT NULL,
	subject    TEXT NOT NULL,
	state      TEXT NOT NULL,
	changed_at BIGINT NOT NULL,
	PRIMARY KEY (user_id, event, subject)
);
CREATE TABLE companion_links (
	pubkey    TEXT PRIMARY KEY,
	user_id   BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	name      TEXT NOT NULL DEFAULT '',
	linked_at BIGINT NOT NULL
);
CREATE INDEX companion_links_user ON companion_links (user_id);
CREATE TABLE link_challenges (
	challenge_hash TEXT PRIMARY KEY,
	user_id        BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	pubkey         TEXT NOT NULL,
	expires_at     BIGINT NOT NULL
);
`

// SchemaVersion returns the applied schema version (sql.ErrNoRows on a
// database whose tables were never created).
func (s *Store) SchemaVersion() (int, error) {
	var v int
	err := s.db.QueryRow(`SELECT version FROM schema_version`).Scan(&v)
	return v, err
}
