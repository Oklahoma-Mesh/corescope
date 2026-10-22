package conformance

import (
	"database/sql"
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/clientnames"
)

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
	eachBackend(t, clientnames.PostgresDDL+clientNamesRows, func(t *testing.T, b backend) {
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
