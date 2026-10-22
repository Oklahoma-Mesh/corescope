package conformance

import (
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/advertevidence"
)

// advertEvidenceSQLiteDDL is the evidence feed as internal/dbschema creates
// it, on a transmissions stand-in for its foreign key.
const advertEvidenceSQLiteDDL = `
CREATE TABLE transmissions (id INTEGER PRIMARY KEY);
CREATE TABLE advert_route_evidence (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	tx_id INTEGER NOT NULL REFERENCES transmissions(id) ON DELETE CASCADE,
	bit INTEGER NOT NULL CHECK(bit IN (1,2)),
	UNIQUE(tx_id,bit));
CREATE TABLE advert_evidence_backfill (
	id INTEGER PRIMARY KEY CHECK(id=1),
	tx_cursor INTEGER NOT NULL DEFAULT 0,
	obs_cursor INTEGER NOT NULL DEFAULT 0);
INSERT INTO transmissions (id) VALUES (1), (2), (3);
`

const advertEvidenceTxPostgresDDL = `CREATE TABLE transmissions (id BIGINT PRIMARY KEY);
INSERT INTO transmissions (id) VALUES (1), (2), (3);
`

// A duplicate writes nothing and consumes no id: the server tails the feed by
// id, and SQLite's AUTOINCREMENT would otherwise leave a gap.
func TestAdvertEvidenceInsertIsIdempotent(t *testing.T) {
	eachBackend(t, advertEvidenceSQLiteDDL, advertEvidenceTxPostgresDDL+advertevidence.PostgresDDL, func(t *testing.T, b backend) {
		stmt, err := b.db.Prepare(b.d.Rebind(advertevidence.InsertSQL))
		if err != nil {
			t.Fatal(err)
		}
		defer stmt.Close()
		for _, e := range [][2]int64{{1, 1}, {1, 1}, {1, 2}, {2, 1}, {1, 2}, {3, 2}} {
			if _, err := stmt.Exec(e[0], e[1], e[0], e[1]); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := b.db.Exec(`DELETE FROM transmissions WHERE id = 2`); err != nil {
			t.Fatal(err)
		}
		got := allRows(t, b.db, "advert_route_evidence")
		want := [][]string{{"1", "1", "1"}, {"2", "1", "2"}, {"4", "3", "2"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("evidence rows:\n got %v\nwant %v", got, want)
		}
	})
}

func TestCopyAdvertEvidence(t *testing.T) {
	bothBackends(t, advertEvidenceSQLiteDDL, advertEvidenceTxPostgresDDL+advertevidence.PostgresDDL, func(t *testing.T, lite, pg backend) {
		for _, q := range []string{
			`INSERT INTO advert_route_evidence (id, tx_id, bit) VALUES (3, 1, 1), (8, 1, 2), (9, 3, 1)`,
			`INSERT INTO advert_evidence_backfill (id, tx_cursor, obs_cursor) VALUES (1, 48276, 121779)`,
		} {
			if _, err := lite.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		n, err := advertevidence.CopyToPostgres(lite.db, pg.db)
		if err != nil || n != 4 {
			t.Fatalf("copied %d rows (%v), want 4", n, err)
		}
		for _, table := range []string{"advert_route_evidence", "advert_evidence_backfill"} {
			if a, b := allRows(t, lite.db, table), allRows(t, pg.db, table); !reflect.DeepEqual(a, b) {
				t.Fatalf("%s differs:\nsqlite   %v\npostgres %v", table, a, b)
			}
		}
		if _, err := pg.db.Exec(pg.d.Rebind(advertevidence.InsertSQL), 3, 2, 3, 2); err != nil {
			t.Fatal(err)
		}
		var last int64
		pg.db.QueryRow(`SELECT MAX(id) FROM advert_route_evidence`).Scan(&last)
		if last != 10 {
			t.Fatalf("next evidence id %d, want 10", last)
		}
	})
}
