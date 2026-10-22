package pgconn

import (
	"fmt"
	"net/url"
	"strings"
)

// WithParam returns dsn with a connection parameter set (replacing any
// earlier value), for both forms pgx accepts: a postgres:// URL or a
// keyword/value string. Parameters pgx does not know itself, such as
// search_path or default_transaction_read_only, are sent to the server as
// session settings.
func WithParam(dsn, key, value string) (string, error) {
	if !strings.Contains(dsn, "://") {
		return dsn + " " + key + "=" + value, nil
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("postgres connection string: %w", err)
	}
	q := u.Query()
	q.Set(key, value)
	u.RawQuery = q.Encode()
	return u.String(), nil
}
