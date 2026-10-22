#!/bin/sh
# Build the E2E database on Postgres: an empty schema with the analyzer
# tables, the captured fixture, its timestamps moved to now, and the rows the
# E2E suites seed. Prints the connection string to start the server with:
#
#   scripts/e2e-db.sh postgres://user:pass@localhost/corescope_test?sslmode=disable e2e
#   CORESCOPE_POSTGRES_DSN="<printed>" ./corescope-server -port 13581 -public public
#
# Needs psql and a built corescope-ingestor (INGESTOR, default ./corescope-ingestor).
# The schema is dropped and rebuilt on every run.
#
# test-fixtures/e2e-fixture.sql is a data-only dump of the fixture, loaded into
# Postgres once from the SQLite capture. Regenerate it from a database holding
# the fixture with:
#   pg_dump --data-only --column-inserts --no-owner --no-privileges <db> \
#     | sed -e 's/^INSERT INTO public\./INSERT INTO /' \
#           -e "s/setval('public\./setval('/" \
#           -e "/set_config('search_path'/d" > test-fixtures/e2e-fixture.sql
set -eu

ADMIN_DSN="${1:?usage: e2e-db.sh <postgres-dsn> <schema>}"
SCHEMA="${2:?usage: e2e-db.sh <postgres-dsn> <schema>}"
INGESTOR="${INGESTOR:-./corescope-ingestor}"
cd "$(dirname "$0")/.."

case "$SCHEMA" in
  *[!a-z0-9_]*|"") echo "schema must be lower-case letters, digits and _" >&2; exit 1 ;;
esac
case "$ADMIN_DSN" in
  *\?*) DSN="$ADMIN_DSN&search_path=$SCHEMA" ;;
  *) DSN="$ADMIN_DSN?search_path=$SCHEMA" ;;
esac

psql -q -v ON_ERROR_STOP=1 "$ADMIN_DSN" -c "DROP SCHEMA IF EXISTS $SCHEMA CASCADE" -c "CREATE SCHEMA $SCHEMA"

cfg="$(mktemp -d)"
trap 'rm -rf "$cfg"' EXIT
echo '{"mqttSources": []}' > "$cfg/config.json"
CORESCOPE_POSTGRES_DSN="$DSN" "$INGESTOR" -config "$cfg/config.json" -init-db

# The fixture brings its own bookkeeping rows: start from empty tables.
echo "SELECT 'TRUNCATE ' || string_agg(quote_ident(tablename), ', ') FROM pg_tables WHERE schemaname = current_schema() \gexec" |
  PGOPTIONS="-c search_path=$SCHEMA" psql -q -v ON_ERROR_STOP=1 "$ADMIN_DSN" > /dev/null
for f in test-fixtures/e2e-fixture.sql test-fixtures/e2e-freshen.sql test-fixtures/e2e-seed.sql; do
  PGOPTIONS="-c search_path=$SCHEMA" psql -q -v ON_ERROR_STOP=1 "$ADMIN_DSN" -f "$f" > /dev/null
done
PGOPTIONS="-c search_path=$SCHEMA" psql -qAt "$ADMIN_DSN" \
  -c "SELECT 'e2e database: ' || (SELECT count(*) FROM transmissions) || ' transmissions, ' || (SELECT count(*) FROM nodes) || ' nodes'" >&2
echo "$DSN"
