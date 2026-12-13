package conformance

import (
	"reflect"
	"regexp"
	"testing"

	"github.com/meshcore-analyzer/store/txstore"
)

func eachTxBackend(t *testing.T, fn func(t *testing.T, b backend, w *txstore.Writer)) {
	eachBackend(t, txstore.PostgresDDL, func(t *testing.T, b backend) {
		w, err := txstore.NewWriter(b.db)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { w.Close() })
		fn(t, b, w)
	})
}

func i64p(v int64) *int64 { return &v }

func TestTxInsertReturnsIDAndLookup(t *testing.T) {
	eachTxBackend(t, func(t *testing.T, b backend, w *txstore.Writer) {
		if _, _, found, err := w.Lookup("aa"); found || err != nil {
			t.Fatalf("Lookup of a missing hash: found=%v err=%v", found, err)
		}
		scope := "#tulsa"
		id1, err := w.Insert(txstore.Tx{RawHex: "01", Hash: "aa", FirstSeen: "2026-10-22T01:00:00Z", RouteType: 1, PayloadType: 4,
			PayloadVersion: 0, DecodedJSON: "{}", FromPubkey: "abcd", LastSeen: 100, ScopeName: &scope, Code1: "1234"})
		if err != nil {
			t.Fatal(err)
		}
		id2, err := w.Insert(txstore.Tx{RawHex: "02", Hash: "bb", FirstSeen: "2026-10-22T02:00:00Z", PayloadType: 5, ChannelHash: "7f"})
		if err != nil {
			t.Fatal(err)
		}
		if id1 <= 0 || id2 != id1+1 {
			t.Fatalf("ids %d, %d: want consecutive positive ids", id1, id2)
		}
		id, first, found, err := w.Lookup("aa")
		if !found || err != nil || id != id1 || first != "2026-10-22T01:00:00Z" {
			t.Fatalf("Lookup(aa) = %d %q %v %v", id, first, found, err)
		}
		if _, err := w.Insert(txstore.Tx{RawHex: "03", Hash: "aa", FirstSeen: "x"}); err == nil {
			t.Fatal("a second transmission with the same hash was accepted")
		}

		rows := allRows(t, b.db, "transmissions")
		// created_at (column 10) comes from the default, in "YYYY-MM-DD HH:MM:SS" form.
		created := regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d$`)
		for _, r := range rows {
			if !created.MatchString(r[10]) {
				t.Errorf("created_at %q is not in datetime('now') form", r[10])
			}
			r[10] = "-"
		}
		want := [][]string{
			{"1", "01", "aa", "2026-10-22T01:00:00Z", "1", "4", "0", "{}", "abcd", "100", "-", "NULL", "#tulsa", "1234", "NULL"},
			{"2", "02", "bb", "2026-10-22T02:00:00Z", "0", "5", "0", "", "NULL", "0", "-", "7f", "NULL", "NULL", "NULL"},
		}
		if !reflect.DeepEqual(rows, want) {
			t.Fatalf("rows:\n got %v\nwant %v", rows, want)
		}
	})
}

func TestTxFirstSeenAndLastSeen(t *testing.T) {
	eachTxBackend(t, func(t *testing.T, b backend, w *txstore.Writer) {
		id, err := w.Insert(txstore.Tx{RawHex: "01", Hash: "aa", FirstSeen: "2026-10-22T05:00:00Z", LastSeen: 500})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.SetFirstSeen(id, "2026-10-22T04:00:00Z"); err != nil {
			t.Fatal(err)
		}
		for _, e := range []int64{600, 550, 700, 0} {
			if err := w.BumpLastSeen(id, e); err != nil {
				t.Fatal(err)
			}
		}
		var first string
		var last int64
		if err := b.db.QueryRow(`SELECT first_seen, last_seen FROM transmissions`).Scan(&first, &last); err != nil {
			t.Fatal(err)
		}
		if first != "2026-10-22T04:00:00Z" || last != 700 {
			t.Fatalf("first_seen %q last_seen %d, want 2026-10-22T04:00:00Z 700", first, last)
		}
	})
}

func TestObservationUpsert(t *testing.T) {
	eachTxBackend(t, func(t *testing.T, b backend, w *txstore.Writer) {
		id, err := w.Insert(txstore.Tx{RawHex: "01", Hash: "aa", FirstSeen: "2026-10-22T05:00:00Z"})
		if err != nil {
			t.Fatal(err)
		}
		in := sp("rx")
		put := func(o txstore.Obs) int64 {
			t.Helper()
			o.TxID = id
			obsID, err := w.InsertObservation(o)
			if err != nil {
				t.Fatal(err)
			}
			return obsID
		}
		// Observer 1, path ["a1"]: the repeat fills snr and score, replaces
		// rssi, and keeps raw_hex and resolved_path it does not carry. Both
		// return the one row's id (#1869 keys observation_radios on it).
		first := put(txstore.Obs{ObserverIdx: i64p(1), Direction: in, RSSI: fp(-90), PathJSON: `["a1"]`, Timestamp: 10, RawHex: "ff", ResolvedPath: `["k1"]`})
		if again := put(txstore.Obs{ObserverIdx: i64p(1), SNR: fp(7.25), RSSI: fp(-80), Score: fp(3), PathJSON: `["a1"]`, Timestamp: 20}); first == 0 || again != first {
			t.Errorf("repeat observation returned id %d, first %d", again, first)
		}
		// Same observer, another path: a new row. Empty path is a path too.
		put(txstore.Obs{ObserverIdx: i64p(1), PathJSON: `["b2"]`, Timestamp: 30})
		put(txstore.Obs{ObserverIdx: i64p(1), PathJSON: ``, Timestamp: 40})
		put(txstore.Obs{ObserverIdx: i64p(1), PathJSON: ``, Timestamp: 50, SNR: fp(-1.5)})
		// No observer: never a conflict, each is its own row.
		put(txstore.Obs{PathJSON: `["a1"]`, Timestamp: 60})
		put(txstore.Obs{PathJSON: `["a1"]`, Timestamp: 70})

		got := allRows(t, b.db, "observations")
		want := [][]string{
			{"1", "1", "1", "rx", "7.25", "-80", "3", `["a1"]`, "10", `["k1"]`, "ff"},
			{"3", "1", "1", "NULL", "NULL", "NULL", "NULL", `["b2"]`, "30", "NULL", "NULL"},
			{"4", "1", "1", "NULL", "-1.5", "NULL", "NULL", ``, "40", "NULL", "NULL"},
			{"6", "1", "NULL", "NULL", "NULL", "NULL", "NULL", `["a1"]`, "60", "NULL", "NULL"},
			{"7", "1", "NULL", "NULL", "NULL", "NULL", "NULL", `["a1"]`, "70", "NULL", "NULL"},
		}
		// The conflicting inserts burn sequence ids; compare everything else.
		for _, r := range got {
			r[0] = "-"
		}
		for _, r := range want {
			r[0] = "-"
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("observations:\n got %v\nwant %v", got, want)
		}
	})
}

// A database from before the TX/RX split (#2551) has the three-part dedup
// index. UpgradeDedupIndex swaps it once, keeps the stored rows, and after it
// one observer may hold a TX report and a reception of the same path.
func TestUpgradeDedupIndexSeparatesDirections(t *testing.T) {
	eachBackend(t, txstore.PostgresDDL, func(t *testing.T, b backend) {
		for _, q := range []string{
			`DROP INDEX idx_observations_dedup`,
			`CREATE UNIQUE INDEX idx_observations_dedup ON observations (transmission_id, observer_idx, (COALESCE(path_json, '')))`,
			`INSERT INTO transmissions (id, raw_hex, hash, first_seen) VALUES (1, '01', 'aa', '2026-10-22T01:00:00Z')`,
			`INSERT INTO observations (id, transmission_id, observer_idx, path_json, direction, raw_hex, "timestamp") VALUES (7, 1, 2, '[]', 'tx', 'old', 123)`,
		} {
			if _, err := b.db.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		const insert = `INSERT INTO observations (transmission_id, observer_idx, path_json, direction, "timestamp") VALUES (1, 2, '[]', ?, 1)`
		if _, err := b.db.Exec(insert, "rx"); err == nil {
			t.Fatal("the old index accepted a second direction: the fixture is not the old schema")
		}
		if rebuilt, err := txstore.UpgradeDedupIndex(b.db); err != nil || !rebuilt {
			t.Fatalf("UpgradeDedupIndex = %v, %v; want a rebuild", rebuilt, err)
		}
		if rebuilt, err := txstore.UpgradeDedupIndex(b.db); err != nil || rebuilt {
			t.Fatalf("second UpgradeDedupIndex = %v, %v; want nothing to do", rebuilt, err)
		}
		if _, err := b.db.Exec(insert, "rx"); err != nil {
			t.Fatalf("upgraded index rejected the opposite direction: %v", err)
		}
		for _, replay := range []interface{}{"rx", nil, "", "tx"} {
			if _, err := b.db.Exec(insert, replay); err == nil {
				t.Errorf("same-direction replay %v was stored twice", replay)
			}
		}
		var originals int
		if err := b.db.QueryRow(`SELECT count(*) FROM observations WHERE id = 7 AND direction = 'tx' AND raw_hex = 'old' AND "timestamp" = 123`).Scan(&originals); err != nil || originals != 1 {
			t.Fatalf("old observation changed: count=%d error=%v", originals, err)
		}
		// The writer's conflict target resolves against the upgraded index.
		w, err := txstore.NewWriter(b.db)
		if err != nil {
			t.Fatalf("NewWriter after the upgrade: %v", err)
		}
		w.Close()
	})
}
