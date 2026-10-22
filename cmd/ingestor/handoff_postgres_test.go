package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/meshcore-analyzer/store/handoff"
)

// On Postgres the server's requests and snapshots come from the handoff
// tables, and the ingestor's stats go to one (M3); no file is involved.

func TestPruneRequestsFromPostgres(t *testing.T) {
	s := newPostgresTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO nodes (public_key, name) VALUES ('keep', 'K'), ('gone', 'G')`); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	if err := handoff.EnqueuePrune(s.db, handoff.PruneRequest{ID: "ab12", RequestedAt: at, Reason: "geo-prune", Pubkeys: []string{"gone"}}); err != nil {
		t.Fatal(err)
	}
	s.RunPendingPruneRequests()
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE public_key = 'gone'`).Scan(&n)
	if n != 0 {
		t.Error("the requested node was not deleted")
	}
	s.db.QueryRow(`SELECT COUNT(*) FROM nodes`).Scan(&n)
	if n != 1 {
		t.Errorf("%d nodes left, want 1", n)
	}
	res, pending, err := handoff.PruneStatus(s.db, "ab12")
	if err != nil || pending || res == nil || res.Deleted != 1 || res.Error != "" {
		t.Fatalf("result = %+v, pending %v, %v", res, pending, err)
	}
	// Run again: nothing pending, nothing deleted twice.
	s.RunPendingPruneRequests()
	if res2, _, _ := handoff.PruneStatus(s.db, "ab12"); !reflect.DeepEqual(res, res2) {
		t.Errorf("the request ran twice: %+v then %+v", res, res2)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(s.path), "prune-requests")); err == nil {
		t.Error("a prune-requests directory was created on Postgres")
	}
}

func TestMultibyteCapFromPostgres(t *testing.T) {
	s := newPostgresTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO nodes (public_key, name) VALUES ('aa', 'A'), ('bb', 'B')`); err != nil {
		t.Fatal(err)
	}
	if st, err := s.RunMultibyteCapPersist(); err != nil || st.ReadEntries != 0 {
		t.Fatalf("before any snapshot: %+v, %v", st, err)
	}
	entries, _ := json.Marshal([]map[string]string{{"public_key": "aa", "status": "confirmed", "evidence": "advert"}, {"public_key": "bb", "status": "unknown"}})
	if err := handoff.PublishMbcap(s.db, time.Now(), entries); err != nil {
		t.Fatal(err)
	}
	st, err := s.RunMultibyteCapPersist()
	if err != nil || st.ReadEntries != 2 || st.UpdatedActive != 1 || st.Skipped != 1 {
		t.Fatalf("persist = %+v, %v", st, err)
	}
	var sup int
	s.db.QueryRow(`SELECT multibyte_sup FROM nodes WHERE public_key = 'aa'`).Scan(&sup)
	if sup != 2 {
		t.Errorf("multibyte_sup = %d, want 2 (confirmed)", sup)
	}
}

func TestStatsWriterToPostgres(t *testing.T) {
	s := newPostgresTestStore(t)
	t.Setenv("CORESCOPE_INGESTOR_STATS", filepath.Join(t.TempDir(), "stats.json"))
	s.Stats.TransmissionsInserted.Store(5)
	stop := StartStatsFileWriter(s, 20*time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	var doc []byte
	for time.Now().Before(deadline) {
		var ok bool
		var err error
		if doc, ok, err = handoff.IngestorStats(s.db); err != nil {
			t.Fatal(err)
		} else if ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	var snap IngestorStatsSnapshot
	if err := json.Unmarshal(doc, &snap); err != nil || snap.TxInserted != 5 || snap.SampledAt == "" {
		t.Fatalf("stats = %s (%v)", doc, err)
	}
	if _, err := os.Stat(os.Getenv("CORESCOPE_INGESTOR_STATS")); err == nil {
		t.Error("the stats file was written on Postgres")
	}
}

func TestGeoFilterFromPostgres(t *testing.T) {
	s := newPostgresTestStore(t)
	configured := &GeoFilterConfig{Polygon: [][2]float64{{0, 0}, {0, 1}, {1, 1}}}
	if changed, err := s.RefreshGeoFilter(); err != nil || changed || s.GeoFilter(configured) != configured {
		t.Fatalf("nothing saved: changed %v, %v; config.json's filter must apply", changed, err)
	}
	saved := &GeoFilterConfig{Polygon: [][2]float64{{10, 10}, {10, 11}, {11, 11}}, BufferKm: 3}
	b, _ := json.Marshal(saved)
	handoff.SaveSetting(s.db, handoff.SettingGeoFilter, b, time.Now())
	if changed, err := s.RefreshGeoFilter(); err != nil || !changed {
		t.Fatalf("after save: changed %v, %v", changed, err)
	}
	if got := s.GeoFilter(configured); !reflect.DeepEqual(got, saved) {
		t.Errorf("filter = %+v, want the saved one", got)
	}
	if changed, _ := s.RefreshGeoFilter(); changed {
		t.Error("an unchanged setting reported a change")
	}
	handoff.SaveSetting(s.db, handoff.SettingGeoFilter, []byte(`null`), time.Now())
	if changed, _ := s.RefreshGeoFilter(); !changed || s.GeoFilter(configured) != nil {
		t.Errorf("a removed filter must switch filtering off, got %+v", s.GeoFilter(configured))
	}
}
