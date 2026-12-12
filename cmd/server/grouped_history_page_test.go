package main

import (
	"slices"
	"testing"
)

// The grouped history page ranks the qualifying transmissions first and
// joins the details of that page only (#2563). The details must be those of
// the whole group, pages of tied groups must not overlap, and a transmission
// nobody observed falls back to first_seen.
func TestGroupedHistoryPageDetails(t *testing.T) {
	db := setupTestDB(t)
	const jan1, jan3 = 1767225600, 1767398400 // 2026-01-01, 2026-01-03 UTC
	mustExec(t, db, `INSERT INTO observers(idx,id,name,iata) VALUES(1,'a','Alpha','AAA'),(2,'b','Bravo','BBB')`)
	mustExec(t, db, `INSERT INTO transmissions(id,hash,raw_hex,first_seen,scope_name) VALUES
		(1,'mixed','aa','2026-01-01T00:00:00Z','#scope'),
		(2,'tie','bb','2026-01-01T00:00:00Z',NULL),
		(3,'unheard','cc','2026-01-04T00:00:00Z',NULL)`)
	mustExec(t, db, `INSERT INTO observations(transmission_id,observer_idx,direction,path_json,timestamp,snr) VALUES
		(1,1,'rx','[]',?,1),
		(1,2,'rx','["aa","bb"]',?,7),
		(2,1,'rx','[]',?,2)`, jan1, jan3, jan3)
	syncTxLastSeen(t, db)
	const newest = "2026-01-03T00:00:00.000Z"

	q := PacketQuery{Observer: "a", Region: "AAA", ExcludeTx: true, Limit: 1}
	page, err := db.QueryGroupedPackets(q)
	if err != nil || page.Total != 2 || len(page.Packets) != 1 {
		t.Fatalf("filtered page = %#v, error = %v", page, err)
	}
	row := page.Packets[0]
	if row["hash"] != "mixed" || row["latest"] != newest || row["count"] != 2 || row["observer_count"] != 2 ||
		row["observer_id"] != "b" || row["path_json"] != `["aa","bb"]` || row["scope_name"] != "#scope" ||
		row["snr"] != float64(7) || !slices.Equal(row["distinct_iatas"].([]string), []string{"AAA", "BBB"}) {
		t.Fatalf("wrong tied page or observation details: %#v", row)
	}
	all, err := db.QueryGroupedPackets(PacketQuery{Limit: 1})
	if err != nil || all.Total != 3 || len(all.Packets) != 1 || all.Packets[0]["hash"] != "unheard" || all.Packets[0]["latest"] != "2026-01-04T00:00:00Z" {
		t.Fatalf("no-observation fallback: %#v / %v", all, err)
	}
	q.Offset = 1
	next, err := db.QueryGroupedPackets(q)
	if err != nil || len(next.Packets) != 1 || next.Packets[0]["hash"] != "tie" {
		t.Fatalf("second tied page: %#v / %v", next, err)
	}
	q.Offset = 2
	empty, err := db.QueryGroupedPackets(q)
	if err != nil || empty.Total != 2 || len(empty.Packets) != 0 {
		t.Fatalf("past-end page = %#v, error = %v", empty, err)
	}
}
