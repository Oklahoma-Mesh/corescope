package conformance

import (
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/declregions"
)

// declSQLiteDDL is node_declared_regions as cmd/ingestor creates it.
const declSQLiteDDL = `
CREATE TABLE node_declared_regions (
	id             INTEGER PRIMARY KEY AUTOINCREMENT,
	target         TEXT NOT NULL,
	rx_pubkey      TEXT NOT NULL,
	observed_at    TEXT NOT NULL,
	ingested_at    TEXT NOT NULL,
	regions_csv    TEXT NOT NULL,
	truncated      INTEGER NOT NULL DEFAULT 0,
	lat            REAL,
	lon            REAL,
	pos_acc_m      REAL,
	repeater_clock INTEGER,
	UNIQUE(target, rx_pubkey, observed_at)
);
CREATE INDEX idx_ndr_target ON node_declared_regions(target, observed_at);
CREATE INDEX idx_ndr_prune  ON node_declared_regions(observed_at);
`

func eachDeclBackend(t *testing.T, fn func(t *testing.T, b backend)) {
	eachBackend(t, declSQLiteDDL, declregions.PostgresDDL, fn)
}

func decl(target, rx, at, csv string) *declregions.Declared {
	return &declregions.Declared{Target: target, RxPubkey: rx, ObservedAt: at, IngestedAt: at, RegionsCSV: csv}
}

func insertDecls(t *testing.T, w *declregions.Writer, ds ...*declregions.Declared) {
	t.Helper()
	for _, d := range ds {
		if ins, err := w.Insert(d); err != nil || !ins {
			t.Fatalf("insert %+v: %v, %v", d, ins, err)
		}
	}
}

func TestDeclPresent(t *testing.T) {
	eachBackend(t, `CREATE TABLE other (x INTEGER);`, `CREATE TABLE other (x INTEGER);`, func(t *testing.T, b backend) {
		r := declregions.NewReader(b.db, b.d)
		if r.Present() {
			t.Fatal("Present before the table exists")
		}
		ddl := declSQLiteDDL
		if b.d.String() == "postgres" {
			ddl = declregions.PostgresDDL
		}
		if _, err := b.db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
		if !r.Present() {
			t.Fatal("not Present after creating the table")
		}
	})
}

func TestDeclLatestAndCurrent(t *testing.T) {
	eachDeclBackend(t, func(t *testing.T, b backend) {
		w := declregions.NewWriter(b.db, b.d)
		late := decl("t1", "rxA", "2026-10-20T10:00:00.000Z", "old")
		late.IngestedAt = "2026-10-25T00:00:00.000Z" // arrived last, observed first: must not win
		fresh := decl("t1", "rxB", "2026-10-21T10:00:00.000Z", "a,b")
		fresh.Truncated, fresh.Lat, fresh.Lon, fresh.RepeaterClock = true, fp(36.1), fp(-95.9), i64(123456)
		insertDecls(t, w, fresh, late,
			decl("t2", "rxA", "2026-10-20T12:00:00.000Z", "first"),
			decl("t2", "rxB", "2026-10-20T12:00:00.000Z", "second"), // same instant, inserted later: loses
		)
		if ins, err := w.Insert(decl("t1", "rxB", "2026-10-21T10:00:00.000Z", "dup")); err != nil || ins {
			t.Fatalf("duplicate: inserted=%v err=%v", ins, err)
		}
		r := declregions.NewReader(b.db, b.d)

		latest, err := r.LatestPerTarget()
		if err != nil {
			t.Fatal(err)
		}
		want := []declregions.Latest{
			{Target: "t1", ObservedAt: "2026-10-21T10:00:00.000Z", RegionsCSV: "a,b", Truncated: true},
			{Target: "t2", ObservedAt: "2026-10-20T12:00:00.000Z", RegionsCSV: "first"},
		}
		if !reflect.DeepEqual(latest, want) {
			t.Fatalf("LatestPerTarget:\ngot  %+v\nwant %+v", latest, want)
		}

		cur, err := r.Current("t1")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(cur, fresh) {
			t.Fatalf("Current(t1) = %+v, want %+v", cur, fresh)
		}
		if none, err := r.Current("nobody"); err != nil || none != nil {
			t.Fatalf("Current(nobody) = %+v, %v", none, err)
		}
	})
}

func TestDeclPrune(t *testing.T) {
	eachDeclBackend(t, func(t *testing.T, b backend) {
		w := declregions.NewWriter(b.db, b.d)
		insertDecls(t, w, decl("t1", "rx", "2026-10-01T00:00:00.000Z", "x"), decl("t1", "rx", "2026-10-20T00:00:00.000Z", "y"))
		if n, err := w.Prune("2026-10-10T00:00:00.000Z"); err != nil || n != 1 {
			t.Fatalf("prune: %d, %v", n, err)
		}
		if l, _ := declregions.NewReader(b.db, b.d).LatestPerTarget(); len(l) != 1 || l[0].RegionsCSV != "y" {
			t.Fatalf("after prune: %+v", l)
		}
	})
}

func TestCopyDeclaredRegions(t *testing.T) {
	bothBackends(t, declSQLiteDDL, declregions.PostgresDDL, func(t *testing.T, lite, pg backend) {
		d := decl("t1", "rx", "2026-10-21T10:00:00.000Z", "a,b")
		d.Truncated, d.Lat, d.Lon, d.PosAccM, d.RepeaterClock = true, fp(36.5), fp(-95.25), fp(8), i64(99)
		insertDecls(t, declregions.NewWriter(lite.db, lite.d), d, decl("t2", "rx", "2026-10-21T11:00:00.000Z", ""))
		n, err := declregions.CopyToPostgres(lite.db, pg.db)
		if err != nil || n != 2 {
			t.Fatalf("copied %d, %v; want 2", n, err)
		}
		if a, b := allRows(t, lite.db, "node_declared_regions"), allRows(t, pg.db, "node_declared_regions"); !reflect.DeepEqual(a, b) {
			t.Fatalf("rows differ:\nsqlite   %v\npostgres %v", a, b)
		}
		la, _ := declregions.NewReader(lite.db, lite.d).LatestPerTarget()
		lb, _ := declregions.NewReader(pg.db, pg.d).LatestPerTarget()
		if !reflect.DeepEqual(la, lb) {
			t.Fatalf("LatestPerTarget differs: %+v vs %+v", la, lb)
		}
		insertDecls(t, declregions.NewWriter(pg.db, pg.d), decl("t3", "rx", "2026-10-22T00:00:00.000Z", "z"))
		var id int
		if err := pg.db.QueryRow(`SELECT id FROM node_declared_regions WHERE target = 't3'`).Scan(&id); err != nil || id != 3 {
			t.Fatalf("id after copy = %d, %v; want 3", id, err)
		}
	})
}
