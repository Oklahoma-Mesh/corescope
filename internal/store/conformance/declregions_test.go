package conformance

import (
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/declregions"
)

func eachDeclBackend(t *testing.T, fn func(t *testing.T, b backend)) {
	eachBackend(t, declregions.PostgresDDL, fn)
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
