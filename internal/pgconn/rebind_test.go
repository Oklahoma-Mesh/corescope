package pgconn

import "testing"

func TestRebind(t *testing.T) {
	cases := []struct{ in, want string }{
		{"SELECT 1", "SELECT 1"},
		{"a = ? AND b IN (?, ?)", "a = $1 AND b IN ($2, $3)"},
		{"SELECT '?' , ?", "SELECT '?' , $1"},
		{"SELECT 'it''s ?', ?", "SELECT 'it''s ?', $1"},
		{`SELECT "odd?col" FROM t WHERE x = ?`, `SELECT "odd?col" FROM t WHERE x = $1`},
		{"SELECT ? -- why?\nFROM t WHERE y = ?", "SELECT $1 -- why?\nFROM t WHERE y = $2"},
		{"SELECT ? /* what? */ , ?", "SELECT $1 /* what? */ , $2"},
		{"SELECT x FROM t WHERE a = $1", "SELECT x FROM t WHERE a = $1"},
		{"SELECT ? -- trailing comment?", "SELECT $1 -- trailing comment?"},
		{"SELECT 'unterminated ?", "SELECT 'unterminated ?"},
	}
	for _, c := range cases {
		if got := Rebind(c.in); got != c.want {
			t.Errorf("Rebind(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
	// Ten or more placeholders number correctly.
	if got := Rebind("?,?,?,?,?,?,?,?,?,?,?,?"); got != "$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12" {
		t.Errorf("many placeholders: %q", got)
	}
}

func TestWithParam(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"postgres://u:p@h/db", "postgres://u:p@h/db?search_path=users"},
		{"postgres://u:p@h/db?sslmode=disable&search_path=x", "postgres://u:p@h/db?search_path=users&sslmode=disable"},
		{"host=h dbname=db", "host=h dbname=db search_path=users"},
	} {
		got, err := WithParam(c.in, "search_path", "users")
		if err != nil || got != c.want {
			t.Errorf("WithParam(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
}
