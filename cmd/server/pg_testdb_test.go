package main

import (
	"database/sql"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/meshcore-analyzer/pgconn"
	"github.com/meshcore-analyzer/store/handoff"
	"github.com/meshcore-analyzer/store/migrate"
)

// The server's tests run on Postgres: each gets a schema of its own in the
// database CORESCOPE_TEST_PG_DSN names (one the tests may create schemas
// in, e.g. postgres://user:pass@localhost/corescope_test?sslmode=disable),
// holding the analyzer tables as the ingestor creates them
// (migrate.PostgresSchema). The schema is dropped after the test.

// testSchemaDSN creates a fresh analyzer schema and returns a connection
// string whose search_path is that schema.
func testSchemaDSN(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	if dsn == "" {
		t.Fatal("CORESCOPE_TEST_PG_DSN is not set: the tests need a Postgres database they may create schemas in")
	}
	// A test that fails holding a transaction open would otherwise block the
	// cleanup's DROP SCHEMA for good; with the timeout the schema is left behind.
	adminDSN, err := pgconn.WithParam(dsn, "lock_timeout", "10s")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgconn.Open(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("srv_%d", rand.Int63())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	w, err := pgconn.Open(u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Exec(migrate.PostgresSchema + testFromPubkeyTrigger); err != nil {
		t.Fatal(err)
	}
	return u.String()
}

// testFromPubkeyTrigger fills transmissions.from_pubkey for ADVERT rows
// that only set decoded_json, as the ingestor does at write time (#1143), so
// fixtures need not repeat the key. Like the ingestor it leaves the column
// NULL when pubKey is missing or empty.
const testFromPubkeyTrigger = `
CREATE FUNCTION test_from_pubkey_advert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF NEW.from_pubkey IS NULL AND NEW.payload_type = 4 AND NEW.decoded_json IS JSON OBJECT
	   AND COALESCE(NEW.decoded_json::json ->> 'pubKey', '') <> '' THEN
		NEW.from_pubkey := NEW.decoded_json::json ->> 'pubKey';
	END IF;
	RETURN NEW;
END $$;
CREATE TRIGGER test_from_pubkey_advert BEFORE INSERT ON transmissions
	FOR EACH ROW EXECUTE FUNCTION test_from_pubkey_advert();
`

// setupTestDB is the server's database for a test, opened like
// OpenPostgres (prepared statements, the handoff writer)
// but with writable sessions, so the test seeds rows through db.conn.
func setupTestDB(t testing.TB) *DB {
	t.Helper()
	return openTestDBAt(t, testSchemaDSN(t))
}

// openTestDBAt is setupTestDB on an existing schema (testSchemaDSN), for a
// test that fills the database before opening it, or opens it twice (a
// restart). Each call is a database of its own, closed after the test.
func openTestDBAt(t testing.TB, dsn string) *DB {
	t.Helper()
	conn, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openWith(conn)
	if err != nil {
		t.Fatal(err)
	}
	if db.handoff, err = openHandoffWriter(dsn); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// openPostgresTestDB opens the server's DB on a fresh analyzer schema as
// production does, with read-only sessions. The second result is a writable
// connection to the same schema, for seeding rows.
func openPostgresTestDB(t *testing.T) (*DB, *sql.DB) {
	t.Helper()
	dsn := testSchemaDSN(t)
	w, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	db, err := OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, w
}

// useTestIngestorStats points the ingestor-stats readers at a fresh schema's
// ingestor_stats table for the test and returns a function that publishes a
// document there, as the ingestor does. A published document is what the
// next read sees: publishing skips the readers' fetch TTL.
func useTestIngestorStats(t testing.TB) func(doc string) {
	t.Helper()
	w, err := pgconn.Open(testSchemaDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	useIngestorStatsDB(w)
	t.Cleanup(func() { useIngestorStatsDB(nil) })
	return func(doc string) {
		t.Helper()
		if err := handoff.WriteIngestorStats(w, time.Now(), []byte(doc)); err != nil {
			t.Fatal(err)
		}
		ingestorStatsDB.mu.Lock()
		ingestorStatsDB.fetched = time.Time{}
		ingestorStatsDB.mu.Unlock()
	}
}

// syncTxLastSeen sets each transmission's last_seen to its newest
// observation, as the ingestor keeps it (#1690). The hot-window loaders
// filter on it, so a fixture that inserts rows directly calls this before
// such a load.
func syncTxLastSeen(t testing.TB, db *DB) {
	t.Helper()
	if _, err := db.conn.Exec(`UPDATE transmissions t SET last_seen = o.newest
		FROM (SELECT transmission_id, MAX("timestamp") AS newest FROM observations GROUP BY transmission_id) o
		WHERE o.transmission_id = t.id`); err != nil {
		t.Fatal(err)
	}
}
