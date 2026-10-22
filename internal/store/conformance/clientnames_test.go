package conformance

import (
	"database/sql"
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/clientnames"
)

// clientNamesSQLiteDDL is client_node_names as the ingestor creates it.
const clientNamesSQLiteDDL = `
CREATE TABLE client_node_names (
	id INTEGER PRIMARY KEY AUTOINCREMENT, target TEXT NOT NULL, rx_pubkey TEXT NOT NULL,
	observed_at TEXT NOT NULL, ingested_at TEXT NOT NULL, name TEXT NOT NULL,
	lat REAL, lon REAL, pos_acc_m REAL, repeater_clock INTEGER,
	UNIQUE(target, rx_pubkey, observed_at));
CREATE INDEX idx_cnn_target ON client_node_names(target, observed_at);
CREATE INDEX idx_cnn_prune ON client_node_names(observed_at);
`

const clientNamesRows = `
INSERT INTO client_node_names (target, rx_pubkey, observed_at, ingested_at, name, lat) VALUES
	('aa01', 'r1', '2026-10-22T01:00:00Z', '2026-10-22T01:00:05Z', 'old', 36.1),
	('aa01', 'r1', '2026-10-22T02:00:00Z', '2026-10-22T02:00:05Z', 'first-at-max', NULL),
	('aa01', 'r2', '2026-10-22T02:00:00Z', '2026-10-22T02:00:09Z', 'second-at-max', NULL),
	('aa01', 'r3', '2026-10-22T00:30:00Z', '2026-10-22T03:00:00Z', 'older, ingested last', NULL),
	('aa03', 'r1', '2026-10-21T10:00:00Z', '2026-10-21T10:00:05Z', 'three', NULL),
	('aa02', 'r2', '2026-10-21T11:00:00Z', '2026-10-21T11:00:05Z', 'two', NULL),
	('bb01', 'r1', '2026-10-21T12:00:00Z', '2026-10-21T12:00:05Z', 'outside', NULL);
`

func TestClientNamesNewestAndTies(t *testing.T) {
	eachBackend(t, clientNamesSQLiteDDL+clientNamesRows, clientnames.PostgresDDL+clientNamesRows, func(t *testing.T, b backend) {
		// Grouped, as lookupPrefixes asks: two targets of the range, each
		// with the name of its newest observation.
		q := `SELECT c.target, ` + clientnames.NewestName(b.d) + `, MAX(c.observed_at) FROM client_node_names c
			WHERE c.target >= ? AND c.target < ? GROUP BY c.target` + clientnames.GroupOrder(b.d) + ` LIMIT 2`
		rows, err := b.db.Query(b.d.Rebind(q), "aa", "ab")
		if err != nil {
			t.Fatal(err)
		}
		var got [][]string
		for rows.Next() {
			var tg, nm, at string
			if err := rows.Scan(&tg, &nm, &at); err != nil {
				t.Fatal(err)
			}
			got = append(got, []string{tg, nm, at})
		}
		rows.Close()
		want := [][]string{{"aa01", "first-at-max", "2026-10-22T02:00:00Z"}, {"aa02", "two", "2026-10-21T11:00:00Z"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("grouped newest names:\n got %v\nwant %v", got, want)
		}

		// One target, as the ingestor's CurrentClientNodeName asks.
		var name string
		var lat sql.NullFloat64
		var tg, rx, obs, ing string
		var acc sql.NullFloat64
		var lon sql.NullFloat64
		var clk sql.NullInt64
		if err := b.db.QueryRow(b.d.Rebind(clientnames.CurrentSQL(b.d)), "aa01").
			Scan(&tg, &rx, &obs, &ing, &name, &lat, &lon, &acc, &clk); err != nil {
			t.Fatal(err)
		}
		if name != "second-at-max" || rx != "r2" {
			t.Fatalf("current name %q from %q, want second-at-max from r2", name, rx)
		}
	})
}

func TestCopyClientNames(t *testing.T) {
	bothBackends(t, clientNamesSQLiteDDL+clientNamesRows, clientnames.PostgresDDL, func(t *testing.T, lite, pg backend) {
		n, err := clientnames.CopyToPostgres(lite.db, pg.db)
		if err != nil || n != 7 {
			t.Fatalf("copied %d (%v), want 7", n, err)
		}
		if a, b := allRows(t, lite.db, "client_node_names"), allRows(t, pg.db, "client_node_names"); !reflect.DeepEqual(a, b) {
			t.Fatalf("rows differ:\nsqlite   %v\npostgres %v", a, b)
		}
	})
	// An analyzer database older than the feature has no table to copy.
	bothBackends(t, `CREATE TABLE other (id INTEGER)`, clientnames.PostgresDDL, func(t *testing.T, lite, pg backend) {
		if n, err := clientnames.CopyToPostgres(lite.db, pg.db); err != nil || n != 0 {
			t.Fatalf("copy without the table: %d, %v", n, err)
		}
	})
}
