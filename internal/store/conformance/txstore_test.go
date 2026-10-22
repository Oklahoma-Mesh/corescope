package conformance

import (
	"reflect"
	"regexp"
	"testing"

	"github.com/meshcore-analyzer/store/txstore"
)

// txSQLiteDDL is transmissions and observations as the ingestor's migrations
// leave them (read from a migrated production copy).
const txSQLiteDDL = `
CREATE TABLE transmissions (
	id INTEGER PRIMARY KEY AUTOINCREMENT, raw_hex TEXT NOT NULL, hash TEXT NOT NULL UNIQUE, first_seen TEXT NOT NULL,
	route_type INTEGER, payload_type INTEGER, payload_version INTEGER, decoded_json TEXT, from_pubkey TEXT,
	last_seen INTEGER NOT NULL DEFAULT 0, created_at TEXT DEFAULT (datetime('now')),
	channel_hash TEXT DEFAULT NULL, scope_name TEXT DEFAULT NULL, code1 TEXT DEFAULT NULL, code2 TEXT DEFAULT NULL);
CREATE INDEX idx_tx_last_seen_zero ON transmissions(id) WHERE last_seen=0;
CREATE TABLE observations (
	id INTEGER PRIMARY KEY AUTOINCREMENT, transmission_id INTEGER NOT NULL REFERENCES transmissions(id),
	observer_idx INTEGER, direction TEXT, snr REAL, rssi REAL, score INTEGER, path_json TEXT,
	timestamp INTEGER NOT NULL, resolved_path TEXT, raw_hex TEXT);
CREATE UNIQUE INDEX idx_observations_dedup ON observations(transmission_id, observer_idx, COALESCE(path_json, ''));
`

func eachTxBackend(t *testing.T, fn func(t *testing.T, b backend, w *txstore.Writer)) {
	eachBackend(t, txSQLiteDDL, txstore.PostgresDDL, func(t *testing.T, b backend) {
		w, err := txstore.NewWriter(b.db, b.d)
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
		// created_at (column 10) comes from the default, in SQLite's datetime('now') form.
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
		put := func(o txstore.Obs) {
			t.Helper()
			o.TxID = id
			if err := w.InsertObservation(o); err != nil {
				t.Fatal(err)
			}
		}
		// Observer 1, path ["a1"]: the repeat fills snr and score, replaces
		// rssi, and keeps raw_hex and resolved_path it does not carry.
		put(txstore.Obs{ObserverIdx: i64p(1), Direction: in, RSSI: fp(-90), PathJSON: `["a1"]`, Timestamp: 10, RawHex: "ff", ResolvedPath: `["k1"]`})
		put(txstore.Obs{ObserverIdx: i64p(1), SNR: fp(7.25), RSSI: fp(-80), Score: fp(3), PathJSON: `["a1"]`, Timestamp: 20})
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
		// Ids burnt by the conflicting inserts differ: SQLite reuses them,
		// Postgres's sequence does not. Compare everything else.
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

func TestCopyTransmissionsAndObservations(t *testing.T) {
	bothBackends(t, txSQLiteDDL, txstore.PostgresDDL, func(t *testing.T, lite, pg backend) {
		w, err := txstore.NewWriter(lite.db, lite.d)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		for i, h := range []string{"aa", "bb", "cc", "dd"} {
			tx := txstore.Tx{RawHex: "0" + h, Hash: h, FirstSeen: "2026-10-22T05:00:00Z", RouteType: i, PayloadType: 4,
				DecodedJSON: `{"n":1}`, LastSeen: int64(100 + i)}
			if i%2 == 0 {
				tx.ChannelHash = "7f"
			}
			id, err := w.Insert(tx)
			if err != nil {
				t.Fatal(err)
			}
			for o := int64(1); o <= 2; o++ {
				if err := w.InsertObservation(txstore.Obs{TxID: id, ObserverIdx: i64p(o), SNR: fp(float64(i) + 0.5), RSSI: fp(-100),
					Score: fp(float64(o)), PathJSON: `[]`, Timestamp: int64(1000 + i), RawHex: "ee"}); err != nil {
					t.Fatal(err)
				}
			}
		}
		// Gaps in both id sequences must survive the copy.
		for _, q := range []string{`DELETE FROM observations WHERE transmission_id = 2`, `DELETE FROM transmissions WHERE id = 2`,
			`DELETE FROM observations WHERE id = 7`} {
			if _, err := lite.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		n, err := txstore.CopyToPostgres(lite.db, pg.db)
		if err != nil || n != 3+5 {
			t.Fatalf("copied %d rows (%v), want 8", n, err)
		}
		for _, table := range []string{"transmissions", "observations"} {
			a, b := allRows(t, lite.db, table), allRows(t, pg.db, table)
			if !reflect.DeepEqual(a, b) {
				t.Fatalf("%s differ:\nsqlite   %v\npostgres %v", table, a, b)
			}
		}
		// Both sequences continue past the copied ids.
		pw, err := txstore.NewWriter(pg.db, pg.d)
		if err != nil {
			t.Fatal(err)
		}
		defer pw.Close()
		id, err := pw.Insert(txstore.Tx{RawHex: "05", Hash: "ee", FirstSeen: "2026-10-22T06:00:00Z"})
		if err != nil || id != 5 {
			t.Fatalf("next transmission id %d (%v), want 5", id, err)
		}
		if err := pw.InsertObservation(txstore.Obs{TxID: id, PathJSON: `[]`, Timestamp: 1}); err != nil {
			t.Fatal(err)
		}
		var obsID int64
		pg.db.QueryRow(`SELECT MAX(id) FROM observations`).Scan(&obsID)
		if obsID != 9 {
			t.Fatalf("next observation id %d, want 9", obsID)
		}
	})
}
