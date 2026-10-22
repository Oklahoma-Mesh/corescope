package conformance

import (
	"database/sql"
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/neighborstore"
)

const neighborSQLiteDDL = `CREATE TABLE neighbor_edges (
	node_a TEXT NOT NULL, node_b TEXT NOT NULL, count INTEGER DEFAULT 1, last_seen TEXT,
	PRIMARY KEY (node_a, node_b));`

func TestNeighborEdgeUpsert(t *testing.T) {
	eachBackend(t, neighborSQLiteDDL, neighborstore.PostgresDDL, func(t *testing.T, b backend) {
		stmt, err := b.db.Prepare(b.d.Rebind(neighborstore.UpsertEdgeSQL(b.d)))
		if err != nil {
			t.Fatal(err)
		}
		defer stmt.Close()
		for _, e := range [][3]string{
			{"aa", "bb", "2026-10-22T01:00:00Z"},
			{"aa", "bb", "2026-10-22T03:00:00Z"},
			{"aa", "bb", "2026-10-22T02:00:00Z"}, // older: last_seen stays
			{"aa", "cc", "2026-10-21T00:00:00Z"},
		} {
			if _, err := stmt.Exec(e[0], e[1], e[2]); err != nil {
				t.Fatal(err)
			}
		}
		got := edgeRows(t, b)
		want := [][]string{
			{"aa", "bb", "3", "2026-10-22T03:00:00Z"},
			{"aa", "cc", "1", "2026-10-21T00:00:00Z"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("edges:\n got %v\nwant %v", got, want)
		}
	})
}

func TestCopyNeighborEdges(t *testing.T) {
	bothBackends(t, neighborSQLiteDDL, neighborstore.PostgresDDL, func(t *testing.T, lite, pg backend) {
		if _, err := lite.db.Exec(`INSERT INTO neighbor_edges VALUES
			('aa', 'bb', 7, '2026-10-22T03:00:00Z'), ('aa', 'cc', NULL, NULL), ('bb', 'cc', 1, '2026-10-01T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}
		n, err := neighborstore.CopyToPostgres(lite.db, pg.db)
		if err != nil || n != 3 {
			t.Fatalf("copied %d (%v), want 3", n, err)
		}
		if a, b := edgeRows(t, lite), edgeRows(t, pg); !reflect.DeepEqual(a, b) {
			t.Fatalf("edges differ:\nsqlite   %v\npostgres %v", a, b)
		}
	})
}

// edgeRows returns neighbor_edges as strings, in key order.
func edgeRows(t *testing.T, b backend) [][]string {
	t.Helper()
	rows, err := b.db.Query(`SELECT node_a, node_b, count, last_seen FROM neighbor_edges ORDER BY node_a, node_b`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out [][]string
	for rows.Next() {
		r := make([]sql.NullString, 4)
		if err := rows.Scan(&r[0], &r[1], &r[2], &r[3]); err != nil {
			t.Fatal(err)
		}
		row := make([]string, 4)
		for i, v := range r {
			row[i] = "NULL"
			if v.Valid {
				row[i] = v.String
			}
		}
		out = append(out, row)
	}
	return out
}
