package dialect

import "testing"

func TestRebind(t *testing.T) {
	if got := Postgres.Rebind("a = ? AND b IN (?, ?)"); got != "a = $1 AND b IN ($2, $3)" {
		t.Fatalf("postgres rebind: %q", got)
	}
}
