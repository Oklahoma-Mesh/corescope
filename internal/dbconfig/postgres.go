package dbconfig

import "os"

// PostgresEnv overrides DBConfig.Postgres, so the connection string (which
// carries a password) can come from a secret instead of the config file.
const PostgresEnv = "CORESCOPE_POSTGRES_DSN"

// PostgresDSN returns the Postgres connection string both binaries use: the
// environment variable if set, else the config's db.postgres; "" when neither
// is set, which both binaries refuse at startup.
func PostgresDSN(c *DBConfig) string {
	if v := os.Getenv(PostgresEnv); v != "" {
		return v
	}
	if c != nil {
		return c.Postgres
	}
	return ""
}
