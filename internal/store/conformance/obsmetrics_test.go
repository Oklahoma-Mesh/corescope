package conformance

import (
	"database/sql"
	"fmt"
	"reflect"
	"testing"

	. "github.com/meshcore-analyzer/store/obsmetrics"
)

// sqliteDDL mirrors what the ingestor's migrations leave behind for the two
// tables these queries touch (observer_metrics after observer_metrics_v1,
// _ts_idx and _packets_v1; observers reduced to the joined columns).
const obsSQLiteDDL = `
CREATE TABLE observer_metrics (
	observer_id TEXT NOT NULL,
	timestamp TEXT NOT NULL,
	noise_floor REAL,
	tx_air_secs INTEGER,
	rx_air_secs INTEGER,
	recv_errors INTEGER,
	battery_mv INTEGER,
	packets_sent INTEGER,
	packets_recv INTEGER,
	PRIMARY KEY (observer_id, timestamp)
);
CREATE INDEX idx_observer_metrics_timestamp ON observer_metrics(timestamp);
CREATE TABLE observers (id TEXT PRIMARY KEY, name TEXT, iata TEXT);
`

// obsPostgresDDL is the package's own DDL plus the observers columns the summary joins.
var obsPostgresDDL = PostgresDDL + `CREATE TABLE observers (id TEXT PRIMARY KEY, name TEXT, iata TEXT);`

// eachObsBackend runs fn on both databases with the observer_metrics schema.
func eachObsBackend(t *testing.T, fn func(t *testing.T, b backend)) {
	eachBackend(t, obsSQLiteDDL, obsPostgresDDL, fn)
}

func mustWriter(t *testing.T, b backend) *Writer {
	t.Helper()
	w, err := NewWriter(b.db, b.d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

func put(t *testing.T, w *Writer, oid, ts string, v Values) {
	t.Helper()
	if err := w.Upsert(oid, ts, v); err != nil {
		t.Fatal(err)
	}
}

func TestUpsertReplacesWholeRow(t *testing.T) {
	eachObsBackend(t, func(t *testing.T, b backend) {
		w := mustWriter(t, b)
		put(t, w, "AA", "2026-10-20T10:00:00Z", Values{NoiseFloor: fp(-110), BatteryMv: ip(4000)})
		// Same key again with battery missing: INSERT OR REPLACE semantics
		// store the new row as-is, so battery becomes NULL, not 4000.
		put(t, w, "AA", "2026-10-20T10:00:00Z", Values{NoiseFloor: fp(-105)})
		got, err := NewReader(b.db, b.d).Series("AA", "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		want := []Sample{{Timestamp: "2026-10-20T10:00:00Z", NoiseFloor: fp(-105)}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}

func TestSeriesRawWindowAndOrder(t *testing.T) {
	eachObsBackend(t, func(t *testing.T, b backend) {
		w := mustWriter(t, b)
		for _, ts := range []string{"2026-10-20T10:10:00Z", "2026-10-20T10:00:00Z", "2026-10-20T10:05:00Z", "2026-10-20T10:15:00Z"} {
			put(t, w, "AA", ts, Values{TxAirSecs: ip(1)})
		}
		put(t, w, "BB", "2026-10-20T10:05:00Z", Values{TxAirSecs: ip(9)})
		got, err := NewReader(b.db, b.d).Series("AA", "2026-10-20T10:05:00Z", "2026-10-20T10:10:00Z", "5m")
		if err != nil {
			t.Fatal(err)
		}
		var ts []string
		for _, s := range got {
			ts = append(ts, s.Timestamp)
		}
		if want := []string{"2026-10-20T10:05:00Z", "2026-10-20T10:10:00Z"}; !reflect.DeepEqual(ts, want) {
			t.Fatalf("got %v, want %v", ts, want)
		}
	})
}

func TestSeriesBucketsKeepLastSample(t *testing.T) {
	eachObsBackend(t, func(t *testing.T, b backend) {
		w := mustWriter(t, b)
		// Hour 10: counter climbs then the device reboots at 10:50. The bucket
		// must report the post-reboot value (2), not the maximum (500).
		put(t, w, "AA", "2026-10-20T10:00:00Z", Values{TxAirSecs: ip(400)})
		put(t, w, "AA", "2026-10-20T10:45:00Z", Values{TxAirSecs: ip(500)})
		put(t, w, "AA", "2026-10-20T10:50:00Z", Values{TxAirSecs: ip(2)})
		put(t, w, "AA", "2026-10-20T11:05:00Z", Values{TxAirSecs: ip(7)})
		put(t, w, "AA", "2026-10-21T00:10:00Z", Values{TxAirSecs: ip(30)})
		r := NewReader(b.db, b.d)

		hourly, err := r.Series("AA", "", "", "1h")
		if err != nil {
			t.Fatal(err)
		}
		wantH := []Sample{
			{Timestamp: "2026-10-20T10:00:00Z", TxAirSecs: ip(2)},
			{Timestamp: "2026-10-20T11:00:00Z", TxAirSecs: ip(7)},
			{Timestamp: "2026-10-21T00:00:00Z", TxAirSecs: ip(30)},
		}
		if !reflect.DeepEqual(hourly, wantH) {
			t.Fatalf("1h: got %+v, want %+v", hourly, wantH)
		}

		daily, err := r.Series("AA", "", "", "1d")
		if err != nil {
			t.Fatal(err)
		}
		wantD := []Sample{
			{Timestamp: "2026-10-20T00:00:00Z", TxAirSecs: ip(7)},
			{Timestamp: "2026-10-21T00:00:00Z", TxAirSecs: ip(30)},
		}
		if !reflect.DeepEqual(daily, wantD) {
			t.Fatalf("1d: got %+v, want %+v", daily, wantD)
		}
	})
}

func TestSummary(t *testing.T) {
	eachObsBackend(t, func(t *testing.T, b backend) {
		if _, err := b.db.Exec(b.d.Rebind(`INSERT INTO observers (id, name, iata) VALUES (?, ?, ?), (?, ?, NULL)`),
			"AA", "Alpha", "TUL", "BB", "Bravo"); err != nil {
			t.Fatal(err)
		}
		w := mustWriter(t, b)
		put(t, w, "AA", "2026-10-20T09:00:00Z", Values{NoiseFloor: fp(-90)}) // before the window
		put(t, w, "AA", "2026-10-20T10:00:00Z", Values{NoiseFloor: fp(-110), BatteryMv: ip(4100)})
		put(t, w, "AA", "2026-10-20T10:05:00Z", Values{NoiseFloor: fp(-100), BatteryMv: ip(4000)})
		put(t, w, "BB", "2026-10-20T10:00:00Z", Values{NoiseFloor: fp(-95)})
		put(t, w, "CC", "2026-10-20T10:00:00Z", Values{BatteryMv: ip(3700)}) // no noise floor, no observers row

		got, err := NewReader(b.db, b.d).Summary("2026-10-20T10:00:00Z")
		if err != nil {
			t.Fatal(err)
		}
		want := []SummaryRow{
			{ObserverID: "BB", ObserverName: sp("Bravo"), CurrentNF: fp(-95), AvgNF: fp(-95), MaxNF: fp(-95), SampleCount: 1},
			{ObserverID: "AA", ObserverName: sp("Alpha"), IATA: "TUL", CurrentNF: fp(-100), AvgNF: fp(-105), MaxNF: fp(-100), CurrentBattMv: ip(4000), SampleCount: 2},
			// NULL max noise floor sorts last on both databases.
			{ObserverID: "CC", CurrentBattMv: ip(3700), SampleCount: 1},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got  %s\nwant %s", fmtRows(got), fmtRows(want))
		}
	})
}

func fmtRows(rows []SummaryRow) string {
	s := ""
	for _, r := range rows {
		s += fmt.Sprintf("{%s name=%v iata=%q cur=%v avg=%v max=%v batt=%v n=%d} ",
			r.ObserverID, deref(r.ObserverName), r.IATA, deref(r.CurrentNF), deref(r.AvgNF), deref(r.MaxNF), deref(r.CurrentBattMv), r.SampleCount)
	}
	return s
}

func TestNoiseFloorSeriesAndAirtime(t *testing.T) {
	eachObsBackend(t, func(t *testing.T, b backend) {
		w := mustWriter(t, b)
		put(t, w, "BB", "2026-10-20T10:05:00Z", Values{NoiseFloor: fp(-99), TxAirSecs: ip(5), RxAirSecs: ip(6)})
		put(t, w, "AA", "2026-10-20T10:05:00Z", Values{NoiseFloor: fp(-101)})
		put(t, w, "AA", "2026-10-20T10:00:00Z", Values{TxAirSecs: ip(1)})
		r := NewReader(b.db, b.d)

		nf, err := r.NoiseFloorSeries("2026-10-20T10:00:00Z")
		if err != nil {
			t.Fatal(err)
		}
		wantNF := map[string][]*float64{"AA": {nil, fp(-101)}, "BB": {fp(-99)}}
		if !reflect.DeepEqual(nf, wantNF) {
			t.Fatalf("noise floor: got %v, want %v", nf, wantNF)
		}

		air, err := r.AirtimeSamples("2026-10-20T10:00:00Z")
		if err != nil {
			t.Fatal(err)
		}
		wantAir := []AirtimeSample{
			{ObserverID: "AA", Timestamp: "2026-10-20T10:00:00Z", TxAirSecs: ip(1)},
			{ObserverID: "AA", Timestamp: "2026-10-20T10:05:00Z"},
			{ObserverID: "BB", Timestamp: "2026-10-20T10:05:00Z", TxAirSecs: ip(5), RxAirSecs: ip(6)},
		}
		if !reflect.DeepEqual(air, wantAir) {
			t.Fatalf("airtime: got %+v, want %+v", air, wantAir)
		}
	})
}

func TestBatteryHistory(t *testing.T) {
	eachObsBackend(t, func(t *testing.T, b backend) {
		w := mustWriter(t, b)
		put(t, w, "ABCD", "2026-10-20T10:00:00Z", Values{BatteryMv: ip(4000)})
		put(t, w, "abcd", "2026-10-20T10:05:00Z", Values{BatteryMv: ip(3990)})  // historical lowercase ID
		put(t, w, "ABCD", "2026-10-20T10:10:00Z", Values{NoiseFloor: fp(-100)}) // no battery: skipped
		put(t, w, "ABCD", "2026-10-20T09:00:00Z", Values{BatteryMv: ip(4100)})  // before the window
		put(t, w, "FFFF", "2026-10-20T10:00:00Z", Values{BatteryMv: ip(1)})

		got, err := NewReader(b.db, b.d).BatteryHistory("AbCd", "2026-10-20T10:00:00Z")
		if err != nil {
			t.Fatal(err)
		}
		want := []BatterySample{{Timestamp: "2026-10-20T10:00:00Z", BatteryMv: 4000}, {Timestamp: "2026-10-20T10:05:00Z", BatteryMv: 3990}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
		if got, err := NewReader(b.db, b.d).BatteryHistory("", ""); err != nil || got != nil {
			t.Fatalf("empty pubkey: got %v, %v", got, err)
		}
	})
}

func TestPrune(t *testing.T) {
	eachObsBackend(t, func(t *testing.T, b backend) {
		w := mustWriter(t, b)
		put(t, w, "AA", "2026-10-01T00:00:00Z", Values{})
		put(t, w, "AA", "2026-10-02T00:00:00Z", Values{})
		put(t, w, "AA", "2026-10-03T00:00:00Z", Values{})
		var tagged int
		ex := ExecFunc(func(q string, args ...interface{}) (sql.Result, error) {
			tagged++
			return b.db.Exec(q, args...)
		})
		n, err := w.Prune(ex, "2026-10-03T00:00:00Z")
		if err != nil {
			t.Fatal(err)
		}
		if n != 2 || tagged != 1 {
			t.Fatalf("pruned %d rows through %d execs, want 2 through 1", n, tagged)
		}
		left, _ := NewReader(b.db, b.d).Series("AA", "", "", "")
		if len(left) != 1 || left[0].Timestamp != "2026-10-03T00:00:00Z" {
			t.Fatalf("left %+v", left)
		}
	})
}
