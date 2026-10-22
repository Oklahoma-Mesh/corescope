package dbconfig

import "testing"

func TestPostgresDSN(t *testing.T) {
	t.Setenv(PostgresEnv, "")
	if got := PostgresDSN(nil); got != "" {
		t.Fatalf("nil config: %q, want SQLite", got)
	}
	c := &DBConfig{Postgres: "postgres://from-config/db"}
	if got := PostgresDSN(c); got != c.Postgres {
		t.Fatalf("got %q, want the config value", got)
	}
	t.Setenv(PostgresEnv, "postgres://from-env/db")
	if got := PostgresDSN(c); got != "postgres://from-env/db" {
		t.Fatalf("got %q, want the environment to win", got)
	}
}
