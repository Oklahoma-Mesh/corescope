package conformance

import (
	"reflect"
	"testing"
	"time"

	"github.com/meshcore-analyzer/store/handoff"
)

// The handoff tables exist on Postgres only (M3).

func TestHandoffPruneRequests(t *testing.T) {
	db := openPostgres(t, handoff.PostgresDDL).db
	at := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	for i, id := range []string{"bb", "aa"} {
		if err := handoff.EnqueuePrune(db, handoff.PruneRequest{ID: id, RequestedAt: at.Add(time.Duration(i) * time.Second),
			Reason: "geo-prune", Pubkeys: []string{"k1", id}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := handoff.EnqueuePrune(db, handoff.PruneRequest{ID: "aa", RequestedAt: at}); err == nil {
		t.Error("a second request with the same id was accepted")
	}
	pending, err := handoff.PendingPrunes(db)
	if err != nil {
		t.Fatal(err)
	}
	want := []handoff.PruneRequest{
		{ID: "bb", RequestedAt: at, Reason: "geo-prune", Pubkeys: []string{"k1", "bb"}},
		{ID: "aa", RequestedAt: at.Add(time.Second), Reason: "geo-prune", Pubkeys: []string{"k1", "aa"}},
	}
	if !reflect.DeepEqual(pending, want) {
		t.Fatalf("pending = %+v\nwant %+v", pending, want)
	}
	if res, isPending, err := handoff.PruneStatus(db, "bb"); err != nil || res != nil || !isPending {
		t.Fatalf("status before the ingestor ran: %+v %v %v", res, isPending, err)
	}

	done := at.Add(time.Minute)
	if err := handoff.CompletePrune(db, handoff.PruneResult{ID: "bb", CompletedAt: done, Deleted: 2}); err != nil {
		t.Fatal(err)
	}
	if err := handoff.CompletePrune(db, handoff.PruneResult{ID: "aa", CompletedAt: done, Error: "boom"}); err != nil {
		t.Fatal(err)
	}
	res, isPending, err := handoff.PruneStatus(db, "bb")
	if err != nil || isPending || res == nil {
		t.Fatalf("status after: %+v %v %v", res, isPending, err)
	}
	if *res != (handoff.PruneResult{ID: "bb", RequestedAt: at, CompletedAt: done, Deleted: 2}) {
		t.Errorf("result = %+v", *res)
	}
	if res, _, _ := handoff.PruneStatus(db, "aa"); res == nil || res.Error != "boom" {
		t.Errorf("failed result = %+v", res)
	}
	if res, isPending, err := handoff.PruneStatus(db, "zz"); res != nil || isPending || err != nil {
		t.Errorf("unknown id: %+v %v %v", res, isPending, err)
	}
	if p, _ := handoff.PendingPrunes(db); len(p) != 0 {
		t.Errorf("still pending: %+v", p)
	}

	// Finished results expire after PruneResultsKept, when a later one completes.
	later := done.Add(handoff.PruneResultsKept + time.Hour)
	handoff.EnqueuePrune(db, handoff.PruneRequest{ID: "cc", RequestedAt: later, Pubkeys: []string{}})
	if err := handoff.CompletePrune(db, handoff.PruneResult{ID: "cc", CompletedAt: later}); err != nil {
		t.Fatal(err)
	}
	if res, _, _ := handoff.PruneStatus(db, "bb"); res != nil {
		t.Error("an expired result is still answered")
	}
	if res, _, _ := handoff.PruneStatus(db, "cc"); res == nil {
		t.Error("the new result is gone")
	}
}

func TestHandoffSnapshotsAndSettings(t *testing.T) {
	db := openPostgres(t, handoff.PostgresDDL).db
	if _, _, ok, err := handoff.Mbcap(db); ok || err != nil {
		t.Fatalf("mbcap before publish: %v %v", ok, err)
	}
	at := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	for i, e := range []string{`[{"public_key":"a"}]`, `[{"public_key":"b"}]`} {
		if err := handoff.PublishMbcap(db, at.Add(time.Duration(i)*time.Minute), []byte(e)); err != nil {
			t.Fatal(err)
		}
	}
	if w, e, ok, err := handoff.Mbcap(db); !ok || err != nil || string(e) != `[{"public_key":"b"}]` || !w.Equal(at.Add(time.Minute)) {
		t.Errorf("mbcap = %v %s %v %v, want the second publish", w, e, ok, err)
	}

	if _, ok, err := handoff.IngestorStats(db); ok || err != nil {
		t.Fatalf("stats before the first sample: %v %v", ok, err)
	}
	handoff.WriteIngestorStats(db, at, []byte(`{"n":1}`))
	handoff.WriteIngestorStats(db, at, []byte(`{"n":2}`))
	if s, ok, err := handoff.IngestorStats(db); !ok || err != nil || string(s) != `{"n":2}` {
		t.Errorf("stats = %s %v %v", s, ok, err)
	}

	if _, ok, err := handoff.Setting(db, handoff.SettingGeoFilter); ok || err != nil {
		t.Fatalf("setting before save: %v %v", ok, err)
	}
	handoff.SaveSetting(db, handoff.SettingGeoFilter, []byte(`{"polygon":[]}`), at)
	handoff.SaveSetting(db, handoff.SettingGeoFilter, []byte(`null`), at)
	if v, ok, err := handoff.Setting(db, handoff.SettingGeoFilter); !ok || err != nil || string(v) != `null` {
		t.Errorf("setting = %s %v %v", v, ok, err)
	}
}
