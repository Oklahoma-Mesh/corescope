package conformance

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/clientrx"
)

// rxSQLiteDDL is client_receptions and client_observers as cmd/ingestor
// creates them, plus the nodes columns the leaderboard joins.
const rxSQLiteDDL = `
CREATE TABLE client_receptions (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	rx_pubkey     TEXT NOT NULL,
	heard_key     TEXT NOT NULL,
	heard_keylen  INTEGER NOT NULL,
	rssi          INTEGER,
	snr           REAL,
	lat           REAL NOT NULL,
	lon           REAL NOT NULL,
	pos_acc_m     REAL,
	rx_at         TEXT NOT NULL,
	ingested_at   TEXT NOT NULL,
	src           TEXT NOT NULL,
	UNIQUE(rx_pubkey, heard_key, rx_at)
);
CREATE INDEX idx_client_recept_heard_geo ON client_receptions(heard_key, heard_keylen, lat, lon);
CREATE INDEX idx_client_recept_latlon ON client_receptions(lat, lon);
CREATE INDEX idx_client_recept_rxat ON client_receptions(rx_at);
CREATE TABLE client_observers (pubkey TEXT PRIMARY KEY, name TEXT, last_seen TEXT);
CREATE TABLE nodes (public_key TEXT PRIMARY KEY, name TEXT);
`

var rxPostgresDDL = clientrx.PostgresReceptionsDDL + `CREATE TABLE nodes (public_key TEXT PRIMARY KEY, name TEXT);`

func eachRxBackend(t *testing.T, fn func(t *testing.T, b backend)) {
	eachBackend(t, rxSQLiteDDL, rxPostgresDDL, fn)
}

func rec(rx, heard string, lat, lon float64, at string) *clientrx.Reception {
	return &clientrx.Reception{RxPubkey: rx, HeardKey: heard, HeardKeyLen: len(heard) / 2,
		Lat: lat, Lon: lon, RxAt: at, IngestedAt: at, Src: "test"}
}

func insertRecs(t *testing.T, w *clientrx.Writer, rs ...*clientrx.Reception) {
	t.Helper()
	for _, r := range rs {
		if ins, err := w.InsertReception(r); err != nil || !ins {
			t.Fatalf("insert %+v: %v, %v", r, ins, err)
		}
	}
}

func heardKeys(rows []clientrx.CoverageRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.HeardKey+"@"+r.RxAt)
	}
	return out
}

func TestRxInsertIsIdempotent(t *testing.T) {
	eachRxBackend(t, func(t *testing.T, b backend) {
		w := clientrx.NewWriter(b.db, b.d)
		r := rec("aa", "abcd", 36.1, -95.9, "2026-10-20T10:00:00Z")
		r.SNR, r.RSSI = fp(7.5), ip(-90)
		insertRecs(t, w, r)
		if ins, err := w.InsertReception(r); err != nil || ins {
			t.Fatalf("second insert: inserted=%v err=%v; want false, nil", ins, err)
		}
		got, err := clientrx.NewReader(b.db, b.d).Coverage(clientrx.Filter{BBox: clientrx.BBox{MinLat: 36, MinLon: -96, MaxLat: 37, MaxLon: -95}})
		if err != nil {
			t.Fatal(err)
		}
		want := []clientrx.CoverageRow{{Lat: 36.1, Lon: -95.9, SNR: fp(7.5), RSSI: ip(-90), HeardKey: "abcd", RxAt: "2026-10-20T10:00:00Z"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}

func TestRxCoverageFilters(t *testing.T) {
	eachRxBackend(t, func(t *testing.T, b backend) {
		insertRecs(t, clientrx.NewWriter(b.db, b.d),
			rec("aa", "ABCD", 36.1, -95.9, "2026-10-20T10:00:00Z"), // stored uppercase, read back lowercase
			rec("aa", "ef01", 36.2, -95.8, "2026-10-20T11:00:00Z"),
			rec("bb", "abcd", 36.3, -95.7, "2026-10-20T12:00:00Z"),
			rec("bb", "abcd", 40.0, -90.0, "2026-10-20T13:00:00Z"), // outside the bbox
		)
		r := clientrx.NewReader(b.db, b.d)
		box := clientrx.BBox{MinLat: 36, MinLon: -96, MaxLat: 37, MaxLon: -95}
		cases := []struct {
			name string
			f    clientrx.Filter
			want []string
		}{
			{"bbox only", clientrx.Filter{BBox: box}, []string{"abcd@2026-10-20T10:00:00Z", "ef01@2026-10-20T11:00:00Z", "abcd@2026-10-20T12:00:00Z"}},
			{"heard keys", clientrx.Filter{BBox: box, HeardKeys: []string{"abcd", "ABCD"}}, []string{"abcd@2026-10-20T10:00:00Z", "abcd@2026-10-20T12:00:00Z"}},
			{"one companion", clientrx.Filter{BBox: box, Rx: "aa"}, []string{"abcd@2026-10-20T10:00:00Z", "ef01@2026-10-20T11:00:00Z"}},
			{"companion set", clientrx.Filter{BBox: box, RxIn: []string{"bb"}}, []string{"abcd@2026-10-20T12:00:00Z"}},
			{"empty companion set", clientrx.Filter{BBox: box, RxIn: []string{}}, nil},
			{"since", clientrx.Filter{BBox: box, Since: "2026-10-20T11:00:00Z"}, []string{"ef01@2026-10-20T11:00:00Z", "abcd@2026-10-20T12:00:00Z"}},
		}
		for _, c := range cases {
			got, err := r.Coverage(c.f)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			g := heardKeys(got)
			sortStrings(g)
			w := append([]string(nil), c.want...)
			sortStrings(w)
			if !equalStrings(g, w) {
				t.Errorf("%s: got %v, want %v", c.name, g, w)
			}
		}
		n, clients, err := r.Stats([]string{"abcd", "ABCD"})
		if err != nil || n != 3 || clients != 2 {
			t.Fatalf("Stats = %d, %d, %v; want 3, 2", n, clients, err)
		}
	})
}

func TestRxLeaderboardScan(t *testing.T) {
	eachRxBackend(t, func(t *testing.T, b backend) {
		w := clientrx.NewWriter(b.db, b.d)
		insertRecs(t, w,
			rec("aa", "k1", 1, 1, "2026-10-20T10:00:00Z"),
			rec("bb", "k2", 2, 2, "2026-10-20T11:00:00Z"),
			rec("cc", "k3", 3, 3, "2026-10-20T12:00:00Z"),
			rec("dd", "k4", 4, 4, "2026-10-20T09:00:00Z"), // before the window
		)
		// aa: advertised name wins; bb: empty node name falls back to the
		// self-reported one; cc: no name anywhere.
		if _, err := b.db.Exec(b.d.Rebind(`INSERT INTO nodes (public_key, name) VALUES (?, ?), (?, ?)`), "aa", "Node A", "bb", ""); err != nil {
			t.Fatal(err)
		}
		for _, o := range [][2]string{{"aa", "self A"}, {"bb", "self B"}} {
			if err := w.UpsertObserver(o[0], o[1], "2026-10-20T00:00:00Z"); err != nil {
				t.Fatal(err)
			}
		}
		r := clientrx.NewReader(b.db, b.d)
		var got []clientrx.LeaderRow
		err := r.ForEachLeaderRow(context.Background(), "2026-10-20T10:00:00Z", 10, func(lr clientrx.LeaderRow) error {
			got = append(got, lr)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []clientrx.LeaderRow{
			{RxPubkey: "cc", Name: "", Lat: 3, Lon: 3, HeardKey: "k3"},
			{RxPubkey: "bb", Name: "self B", Lat: 2, Lon: 2, HeardKey: "k2"},
			{RxPubkey: "aa", Name: "Node A", Lat: 1, Lon: 1, HeardKey: "k1"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v\nwant %+v", got, want)
		}
		// The limit caps the scan, newest kept; an error from fn stops it.
		stop := errors.New("stop")
		calls := 0
		err = r.ForEachLeaderRow(context.Background(), "", 2, func(clientrx.LeaderRow) error {
			calls++
			if calls == 1 {
				return stop
			}
			return nil
		})
		if !errors.Is(err, stop) || calls != 1 {
			t.Fatalf("stop: err=%v calls=%d", err, calls)
		}
	})
}

func TestRxUpsertObserverAndPrune(t *testing.T) {
	eachRxBackend(t, func(t *testing.T, b backend) {
		w := clientrx.NewWriter(b.db, b.d)
		if err := w.UpsertObserver("aa", "old", "2026-10-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
		if err := w.UpsertObserver("aa", "new", "2026-10-20T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
		if err := w.UpsertObserver("bb", "stale", "2026-10-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
		insertRecs(t, w,
			rec("aa", "k1", 1, 1, "2026-10-01T00:00:00Z"),
			rec("aa", "k2", 1, 1, "2026-10-19T00:00:00Z"),
		)
		tx, err := b.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		n, err := w.PruneReceptions(tx, "2026-10-10T00:00:00Z")
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("pruned %d receptions, want 1", n)
		}
		var names []string
		rows, _ := b.db.Query(`SELECT pubkey || '=' || name FROM client_observers ORDER BY pubkey`)
		for rows.Next() {
			var s string
			rows.Scan(&s)
			names = append(names, s)
		}
		rows.Close()
		if !equalStrings(names, []string{"aa=new"}) {
			t.Fatalf("client_observers after prune: %v", names)
		}
	})
}

func TestCopyClientReceptions(t *testing.T) {
	bothBackends(t, rxSQLiteDDL, rxPostgresDDL, func(t *testing.T, lite, pg backend) {
		w := clientrx.NewWriter(lite.db, lite.d)
		r1 := rec("aa", "abcd", 36.1, -95.9, "2026-10-20T10:00:00Z")
		r1.SNR, r1.RSSI, r1.PosAccM = fp(-3.25), ip(-101), fp(12.5)
		insertRecs(t, w, r1, rec("bb", "ef01", 36.2, -95.8, "2026-10-20T11:00:00Z"))
		if err := w.UpsertObserver("aa", "Alpha", "2026-10-20T10:00:00Z"); err != nil {
			t.Fatal(err)
		}
		n, err := clientrx.CopyReceptionsToPostgres(lite.db, pg.db)
		if err != nil || n != 3 {
			t.Fatalf("copied %d, %v; want 3", n, err)
		}
		box := clientrx.BBox{MinLat: -90, MinLon: -180, MaxLat: 90, MaxLon: 180}
		a, _ := clientrx.NewReader(lite.db, lite.d).Coverage(clientrx.Filter{BBox: box})
		bb, _ := clientrx.NewReader(pg.db, pg.d).Coverage(clientrx.Filter{BBox: box})
		if !reflect.DeepEqual(a, bb) {
			t.Fatalf("Coverage differs:\nsqlite   %+v\npostgres %+v", a, bb)
		}
		var la, lb []clientrx.LeaderRow
		clientrx.NewReader(lite.db, lite.d).ForEachLeaderRow(context.Background(), "", 10, func(x clientrx.LeaderRow) error { la = append(la, x); return nil })
		clientrx.NewReader(pg.db, pg.d).ForEachLeaderRow(context.Background(), "", 10, func(x clientrx.LeaderRow) error { lb = append(lb, x); return nil })
		if !reflect.DeepEqual(la, lb) || len(la) != 2 {
			t.Fatalf("leader rows differ: %+v vs %+v", la, lb)
		}
		// New receptions continue after the copied ids.
		insertRecs(t, clientrx.NewWriter(pg.db, pg.d), rec("cc", "0102", 1, 1, "2026-10-21T00:00:00Z"))
		var id int
		if err := pg.db.QueryRow(`SELECT id FROM client_receptions WHERE rx_pubkey = 'cc'`).Scan(&id); err != nil || id != 3 {
			t.Fatalf("id after copy = %d, %v; want 3", id, err)
		}
	})
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
