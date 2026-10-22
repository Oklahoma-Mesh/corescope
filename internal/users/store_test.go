package users

import (
	"strings"
	"testing"
)

func TestOpenPostgresCreatesSchemaAndIsIdempotent(t *testing.T) {
	schema := testSchema(t)
	st, err := openTestPostgres(t, schema)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	v, err := st.SchemaVersion()
	if err != nil || v != postgresSchemaVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, postgresSchemaVersion)
	}
	if _, err := st.CreatePending("a@example.org", "Ann", "h"); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st2, err := openTestPostgres(t, schema)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	defer st2.Close()
	if v2, _ := st2.SchemaVersion(); v2 != postgresSchemaVersion {
		t.Fatalf("version after reopen = %d", v2)
	}
	if _, err := st2.GetByEmail("a@example.org"); err != nil {
		t.Fatalf("account lost on reopen: %v", err)
	}
}

func TestOpenPostgresRejectsOtherSchemaVersion(t *testing.T) {
	schema := testSchema(t)
	st, err := openTestPostgres(t, schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE schema_version SET version = 999`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := openTestPostgres(t, schema); err == nil || !strings.Contains(err.Error(), "999") {
		t.Fatalf("open with schema version 999 err = %v", err)
	}
}

func TestOpenPostgresRejectsBadSchemaName(t *testing.T) {
	for _, s := range []string{"", "Users", "users; DROP TABLE x", "1users"} {
		if _, err := OpenPostgres(testDSN(t), s); err == nil {
			t.Errorf("OpenPostgres(%q) accepted", s)
		}
	}
}

// The store's connections see their own schema only, so it cannot name the
// analyzer's tables (#1283), as users.Open once refused the analyzer file.
func TestOpenPostgresCannotReachOtherSchemas(t *testing.T) {
	other := testSchema(t)
	if _, err := openTestPostgres(t, other); err != nil {
		t.Fatal(err)
	}
	st, _ := newTestStore(t)
	if _, err := st.db.Exec(`CREATE TABLE ` + other + `.transmissions (id INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`DELETE FROM transmissions`); err == nil || !strings.Contains(err.Error(), "42P01") {
		t.Fatalf("an unqualified analyzer table was reachable: %v", err)
	}
}

// The companion-linking schema (version 6) enforces what the code relies on:
// the session kinds, the default name, the foreign key and the index.
func TestSchemaCompanionLinkingConstraints(t *testing.T) {
	st, _ := newTestStore(t)
	u := mustCreate(t, st, "old@example.org", "Old")
	if _, err := st.db.Exec(`INSERT INTO sessions (token_hash, user_id, csrf_token, created_at, expires_at, last_seen_at) VALUES ('h', ?, 'c', 1, 4102444800, 1)`, u.ID); err != nil {
		t.Fatal(err)
	}
	var kind, label, scopes string
	if err := st.db.QueryRow(`SELECT kind, label, scopes FROM sessions WHERE token_hash = 'h'`).Scan(&kind, &label, &scopes); err != nil {
		t.Fatal(err)
	}
	if kind != "web" || label != "" || scopes != "" {
		t.Fatalf("default session kind=%q label=%q scopes=%q", kind, label, scopes)
	}
	if _, err := st.db.Exec(`UPDATE sessions SET kind = 'api_key' WHERE token_hash = 'h'`); err == nil || !strings.Contains(err.Error(), "check constraint") {
		t.Fatalf("kind outside web/device accepted: %v", err)
	}
	if _, err := st.db.Exec(`UPDATE sessions SET kind = 'device' WHERE token_hash = 'h'`); err != nil {
		t.Fatalf("kind device rejected: %v", err)
	}

	pk := strings.Repeat("ab", 32)
	if _, err := st.db.Exec(`INSERT INTO companion_links (pubkey, user_id, linked_at) VALUES (?, ?, 1)`, pk, u.ID); err != nil {
		t.Fatalf("companion_links: %v", err)
	}
	var name string
	if err := st.db.QueryRow(`SELECT name FROM companion_links WHERE pubkey = ?`, pk).Scan(&name); err != nil || name != "" {
		t.Fatalf("companion_links default name = %q, %v", name, err)
	}
	if _, err := st.db.Exec(`INSERT INTO companion_links (pubkey, user_id, linked_at) VALUES (?, ?, 1)`, strings.Repeat("cd", 32), u.ID+99); err == nil {
		t.Fatal("companion_links accepted an unknown user")
	}
	if _, err := st.db.Exec(`INSERT INTO link_challenges (challenge_hash, user_id, pubkey, expires_at) VALUES ('x', ?, ?, 1)`, u.ID, pk); err != nil {
		t.Fatalf("link_challenges: %v", err)
	}
	if !hasIndex(t, st, "companion_links_user") {
		t.Fatal("index companion_links_user missing")
	}
}
