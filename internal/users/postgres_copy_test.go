package users

import (
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestCopyToPostgres fills every account table of a SQLite store, copies it
// into a Postgres store and compares each table row for row. Needs
// CORESCOPE_TEST_PG_DSN.
func TestCopyToPostgres(t *testing.T) {
	if os.Getenv("CORESCOPE_TEST_PG_DSN") == "" {
		t.Skip("CORESCOPE_TEST_PG_DSN not set")
	}
	lite, err := Open(filepath.Join(t.TempDir(), "users.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer lite.Close()
	for _, q := range []string{
		`INSERT INTO users VALUES (1, 'a@example.org', 'Ann', 'h1', 'admin', 'active', 1790000000, 1790000100, NULL, 1790000200, 0),
			(3, 'c@example.org', 'Cy', 'h3', 'user', 'pending', 1790000300, NULL, NULL, NULL, 1)`,
		`INSERT INTO sessions VALUES (5, 'th', 1, 'csrf', 1790000000, 1790090000, 1790000500, 'ua', 'device', 'phone', 'read,write')`,
		`INSERT INTO tokens VALUES ('tk', 3, 'activate', NULL, 1790090000, NULL), ('tk2', 1, 'email_change', 'n@example.org', 1790090000, 1790000001)`,
		`INSERT INTO audit_log VALUES (7, 1790000000, 1, 'user.login', 1, '{}'), (9, 1790000001, NULL, 'user.register', 3, '{"x":1}')`,
		`INSERT INTO mail_log VALUES (2, 3, 'c@example.org', 'activate', '<m@x>', 1790000000, 'delivered', 1790000060, ''),
			(4, NULL, 'sha256:abc', 'reset', NULL, 1790000000, 'sent', 1790000000, 'r')`,
		`INSERT INTO mail_events (mail_id, event, at, reason) VALUES (2, 'opened', 1790000060, ''), (2, 'delivered', 1790000060, '')`,
		`INSERT INTO user_settings VALUES (1, '{"a":1}', 4, 'g1', 1790000000)`,
		`INSERT INTO proposals VALUES (6, 'hashtag_channel', '#tulsa', 'approved', 3, 1, 'ok', 1790000000, 1790000100)`,
		`INSERT INTO notification_prefs VALUES (1, 1, 'offline', 'unsub', 1790000000)`,
		`INSERT INTO notification_watches VALUES (1, 'abcd', 1790000000)`,
		`INSERT INTO notification_state VALUES (1, 'offline', 'abcd', 'down', 1790000000)`,
		`INSERT INTO companion_links VALUES ('ffee', 1, 'pocket', 1790000000)`,
		`INSERT INTO link_challenges VALUES ('ch', 1, 'ffee', 1790090000)`,
	} {
		if _, err := lite.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	pg, err := openTestPostgres(t)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	n, err := CopyToPostgres(lite.db, pg)
	if err != nil || n != 18 {
		t.Fatalf("copied %d rows (%v), want 18", n, err)
	}
	for _, tbl := range copyTables {
		order := tbl.order
		if tbl.table == "mail_events" {
			order = "at, " // arrival order within a second: rowid / idx
		}
		a := rowsOf(t, lite, tbl.table, strings.TrimPrefix(tbl.cols, "idx, "), order)
		b := rowsOf(t, pg, tbl.table, strings.TrimPrefix(tbl.cols, "idx, "), order)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s:\nsqlite   %v\npostgres %v", tbl.table, a, b)
		}
	}
	// The sequences continue past the copied ids.
	u, err := pg.CreatePending("d@example.org", "Di", "h4")
	if err != nil || u.ID != 4 {
		t.Fatalf("next user %+v (%v), want id 4", u, err)
	}
	if _, err := CopyToPostgres(lite.db, pg); err == nil {
		t.Fatal("a second copy into a store with accounts was accepted")
	}
}

// rowsOf returns a table's rows as strings, ordered by order (a trailing
// ", " is completed with the store's row key).
func rowsOf(t *testing.T, st *Store, table, cols, order string) [][]string {
	t.Helper()
	if strings.HasSuffix(order, ", ") {
		order += st.d.RowKey(table)
	}
	rows, err := st.db.Query(`SELECT ` + cols + ` FROM ` + table + ` ORDER BY ` + order)
	if err != nil {
		t.Fatalf("%s: %v", table, err)
	}
	defer rows.Close()
	n := len(strings.Split(cols, ","))
	var out [][]string
	for rows.Next() {
		vals := make([]sql.NullString, n)
		ptrs := make([]any, n)
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := make([]string, n)
		for i, v := range vals {
			row[i] = "NULL"
			if v.Valid {
				row[i] = v.String
			}
		}
		out = append(out, row)
	}
	return out
}
