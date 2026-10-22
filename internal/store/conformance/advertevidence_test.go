package conformance

import (
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/advertevidence"
)

const advertEvidenceTxPostgresDDL = `CREATE TABLE transmissions (id BIGINT PRIMARY KEY);
INSERT INTO transmissions (id) VALUES (1), (2), (3);
`

// A duplicate writes nothing and consumes no id: the server tails the feed by
// id, so a burnt one would leave a gap.
func TestAdvertEvidenceInsertIsIdempotent(t *testing.T) {
	eachBackend(t, advertEvidenceTxPostgresDDL+advertevidence.PostgresDDL, func(t *testing.T, b backend) {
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
