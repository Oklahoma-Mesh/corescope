package main

import (
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/meshcore-analyzer/pgconn"
)

// The approved channels and linked companions are read from the server's
// users schema when the analyzer is on Postgres, in read-only sessions.
func TestUsersReadersOnPostgres(t *testing.T) {
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("CORESCOPE_TEST_PG_DSN not set")
	}
	admin, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := fmt.Sprintf("users_%d", rand.Int63())
	saved := usersPostgresSchema
	usersPostgresSchema = schema
	t.Cleanup(func() {
		usersPostgresSchema = saved
		admin.Exec("DROP SCHEMA " + schema + " CASCADE")
	})
	for _, q := range []string{
		`CREATE SCHEMA ` + schema,
		`CREATE TABLE ` + schema + `.proposals (id BIGINT PRIMARY KEY, kind TEXT, subject TEXT, status TEXT, decided_at BIGINT)`,
		`INSERT INTO ` + schema + `.proposals VALUES (1, 'hashtag_channel', '#tulsa', 'approved', 20), (2, 'hashtag_channel', '#okc', 'approved', 10),
			(3, 'hashtag_channel', '#nope', 'pending', NULL)`,
	} {
		if _, err := admin.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	ks := newChannelKeySet(map[string]string{}, "", 128)
	ks.pgDSN = dsn
	names, err := ks.readApproved()
	if err != nil || !reflect.DeepEqual(names, []string{"#okc", "#tulsa"}) {
		t.Fatalf("approved channels %v (%v), want [#okc #tulsa]", names, err)
	}
	if _, err := ks.db.Exec(`DELETE FROM proposals`); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("a write through the reader: %v, want a read-only refusal", err)
	}

	// Before companion_links exists every companion passes; once it exists,
	// only linked ones do.
	lc := newLinkedCompanionSet("")
	lc.pgDSN = dsn
	lc.refresh()
	if !lc.Allow("ab") {
		t.Fatal("a missing companion_links table must let data through")
	}
	for _, q := range []string{
		`CREATE TABLE ` + schema + `.companion_links (pubkey TEXT PRIMARY KEY)`,
		`INSERT INTO ` + schema + `.companion_links VALUES ('ab')`,
	} {
		if _, err := admin.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	lc.refresh()
	if !lc.Allow("ab") || lc.Allow("cd") {
		t.Fatal("linked companions not read from the Postgres users schema")
	}
}
