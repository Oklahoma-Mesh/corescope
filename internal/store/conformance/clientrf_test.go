package conformance

import (
	"database/sql"
	"fmt"
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/clientrx"
)

func eachRfBackend(t *testing.T, fn func(t *testing.T, b backend)) {
	eachBackend(t, clientrx.PostgresRfDDL, fn)
}

func i64(v int64) *int64 { return &v }

func sample(rx, at string, lat float64, stationary bool, uptime int64, noise *int, rxAir *int64) *clientrx.RfSample {
	return &clientrx.RfSample{RxPubkey: rx, SampledAt: at, IngestedAt: at, Lat: lat, Lon: lat,
		Stationary: stationary, UptimeSecs: uptime, NoiseFloor: noise, RxAirSecs: rxAir}
}

func insertSamples(t *testing.T, w *clientrx.Writer, ss ...*clientrx.RfSample) {
	t.Helper()
	for _, s := range ss {
		if ins, err := w.InsertRfSample(s); err != nil || !ins {
			t.Fatalf("insert %+v: %v, %v", s, ins, err)
		}
	}
}

func TestRfSamplesNoiseAndTrack(t *testing.T) {
	eachRfBackend(t, func(t *testing.T, b backend) {
		w := clientrx.NewWriter(b.db)
		insertSamples(t, w,
			sample("aa", "2026-10-20T10:00:00.000Z", 1, false, 100, ip(-110), nil),
			sample("aa", "2026-10-20T11:00:00.000Z", 2, true, 200, ip(-100), nil),  // stationary
			sample("bb", "2026-10-20T12:00:00.000Z", 3, false, 300, nil, nil),      // no noise reading
			sample("bb", "2026-10-20T13:00:00.000Z", 50, false, 400, ip(-90), nil), // outside the bbox
		)
		if ins, err := w.InsertRfSample(sample("aa", "2026-10-20T10:00:00.000Z", 1, false, 100, nil, nil)); err != nil || ins {
			t.Fatalf("duplicate insert: inserted=%v err=%v", ins, err)
		}
		r := clientrx.NewReader(b.db)
		box := clientrx.BBox{MinLat: 0, MinLon: 0, MaxLat: 10, MaxLon: 10}

		noise, err := r.NoiseRows(clientrx.Filter{BBox: box})
		if err != nil {
			t.Fatal(err)
		}
		wantNoise := []clientrx.NoiseRow{{Lat: 1, Lon: 1, NoiseFloor: -110}, {Lat: 2, Lon: 2, NoiseFloor: -100, Stationary: true}}
		if !reflect.DeepEqual(sortNoise(noise), wantNoise) {
			t.Fatalf("NoiseRows: %+v", noise)
		}
		if late, _ := r.NoiseRows(clientrx.Filter{BBox: box, Since: "2026-10-20T10:30:00.000Z"}); len(late) != 1 || late[0].NoiseFloor != -100 {
			t.Fatalf("NoiseRows since: %+v", late)
		}
		// Companion filters (#2326): one companion, a set, and an empty set.
		if one, _ := r.NoiseRows(clientrx.Filter{BBox: box, Rx: "aa"}); len(one) != 2 {
			t.Fatalf("NoiseRows rx=aa: %+v", one)
		}
		if none, _ := r.NoiseRows(clientrx.Filter{BBox: box, Rx: "bb"}); len(none) != 0 {
			t.Fatalf("NoiseRows rx=bb (no reading in the bbox): %+v", none)
		}
		if in, _ := r.NoiseRows(clientrx.Filter{BBox: box, RxIn: []string{"bb", "aa"}}); len(in) != 2 {
			t.Fatalf("NoiseRows rxIn: %+v", in)
		}
		if empty, err := r.NoiseRows(clientrx.Filter{BBox: box, RxIn: []string{}}); err != nil || empty == nil || len(empty) != 0 {
			t.Fatalf("NoiseRows empty rxIn: %+v, %v", empty, err)
		}

		track, err := r.TrackPoints("", "", box)
		if err != nil || len(track) != 2 {
			t.Fatalf("TrackPoints (moving only, noise not required): %+v, %v", track, err)
		}
		if one, _ := r.TrackPoints("bb", "", box); len(one) != 1 || one[0].Lat != 3 || one[0].Stationary {
			t.Fatalf("TrackPoints for bb: %+v", one)
		}
	})
}

func sortNoise(rows []clientrx.NoiseRow) []clientrx.NoiseRow {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j].Lat < rows[j-1].Lat; j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
	return rows
}

func TestRfWindowCarriesPreviousSample(t *testing.T) {
	eachRfBackend(t, func(t *testing.T, b backend) {
		w := clientrx.NewWriter(b.db)
		insertSamples(t, w,
			sample("aa", "2026-10-20T10:00:00.000Z", 1, false, 100, nil, i64(10)),
			sample("aa", "2026-10-20T10:05:00.000Z", 1, true, 400, nil, i64(25)),
			sample("aa", "2026-10-20T10:10:00.000Z", 1, false, 50, nil, nil),     // reboot, counter missing
			sample("zz", "2026-10-20T10:02:00.000Z", 1, false, 999, nil, i64(1)), // another radio
			sample("aa", "2026-10-20T11:00:00.000Z", 1, false, 60, nil, i64(1)),  // outside [from, to)
		)
		rows, err := clientrx.NewReader(b.db).RfWindow("aa", "2026-10-20T10:00:00.000Z", "2026-10-20T11:00:00.000Z", nil)
		if err != nil {
			t.Fatal(err)
		}
		at := func(s string) *string { return &s }
		want := []clientrx.RfWindowRow{
			{At: "2026-10-20T10:00:00.000Z", Lat: 1, Lon: 1, Uptime: 100, Rx: i64(10)},
			{At: "2026-10-20T10:05:00.000Z", Lat: 1, Lon: 1, Stationary: 1, Uptime: 400, Rx: i64(25),
				PrevAt: at("2026-10-20T10:00:00.000Z"), PrevUptime: i64(100), PrevRx: i64(10)},
			{At: "2026-10-20T10:10:00.000Z", Lat: 1, Lon: 1, Uptime: 50,
				PrevAt: at("2026-10-20T10:05:00.000Z"), PrevUptime: i64(400), PrevRx: i64(25)},
		}
		if !reflect.DeepEqual(rows, want) {
			t.Fatalf("got  %s\nwant %s", fmtWindow(rows), fmtWindow(want))
		}
	})
}

func fmtWindow(rows []clientrx.RfWindowRow) string {
	s := ""
	for _, r := range rows {
		s += fmt.Sprintf("{%s st=%d up=%d rx=%v prevAt=%v prevUp=%v prevRx=%v} ", r.At, r.Stationary, r.Uptime,
			deref(r.Rx), deref(r.PrevAt), deref(r.PrevUptime), deref(r.PrevRx))
	}
	return s
}

func TestRxObservationsInsertAndPrune(t *testing.T) {
	eachRfBackend(t, func(t *testing.T, b backend) {
		w := clientrx.NewWriter(b.db)
		obs := func(rx, hash, at string, fwd *string) *clientrx.RxObservation {
			return &clientrx.RxObservation{RxPubkey: rx, RxAt: at, IngestedAt: at, PktHash: hash,
				RouteType: 1, PayloadType: 5, HashSize: 1, HopCount: 2, Forwarder: fwd, Lat: 1, Lon: 2}
		}
		for _, o := range []*clientrx.RxObservation{
			obs("aa", "h1", "2026-10-01T00:00:00.000Z", sp("f1")),
			obs("aa", "h1", "2026-10-20T00:00:00.000Z", sp("f2")), // same packet, another forwarder's copy
			obs("aa", "h2", "2026-10-20T00:00:00.000Z", nil),
		} {
			if ins, err := w.InsertRxObservation(o); err != nil || !ins {
				t.Fatalf("insert: %v, %v", ins, err)
			}
		}
		if ins, err := w.InsertRxObservation(obs("aa", "h2", "2026-10-20T00:00:00.000Z", sp("other"))); err != nil || ins {
			t.Fatalf("duplicate: inserted=%v err=%v", ins, err)
		}
		if n, err := w.PruneRxObservations("2026-10-10T00:00:00.000Z"); err != nil || n != 1 {
			t.Fatalf("prune observations: %d, %v", n, err)
		}
		insertSamples(t, w, sample("aa", "2026-10-01T00:00:00.000Z", 1, false, 1, nil, nil),
			sample("aa", "2026-10-20T00:00:00.000Z", 1, false, 2, nil, nil))
		if n, err := w.PruneRfSamples("2026-10-10T00:00:00.000Z"); err != nil || n != 1 {
			t.Fatalf("prune samples: %d, %v", n, err)
		}
	})
}

// allRows returns every row of a table as strings, ordered by id.
func allRows(t *testing.T, db *sql.DB, table string) [][]string {
	t.Helper()
	rows, err := db.Query(`SELECT * FROM ` + table + ` ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out [][]string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]interface{}, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := make([]string, len(cols))
		for i, v := range vals {
			row[i] = "NULL"
			if v.Valid {
				row[i] = v.String
			}
		}
		out = append(out, row)
	}
	return out
}
