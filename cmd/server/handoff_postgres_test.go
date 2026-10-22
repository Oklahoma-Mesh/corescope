package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/meshcore-analyzer/store/handoff"
)

const handoffTestKey = "a-very-strong-key-1234"

// handoffServer serves the routes over an empty Postgres analyzer schema
// with a geo_filter around (0..1, 0..1) and a config.json in configDir.
func handoffServer(t *testing.T) (*Server, *mux.Router, *DB, string) {
	t.Helper()
	db, w := openPostgresTestDB(t)
	for _, q := range []string{
		`INSERT INTO nodes (public_key, name, lat, lon) VALUES ('in', 'In', 0.5, 0.5), ('out', 'Out', 40, 40)`,
	} {
		if _, err := w.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"port": 3000}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Port: 3000, APIKey: handoffTestKey,
		GeoFilter: &GeoFilterConfig{Polygon: [][2]float64{{0, 0}, {0, 1}, {1, 1}, {1, 0}}}}
	srv := NewServer(db, cfg, NewHub())
	srv.configDir = dir
	router := mux.NewRouter()
	srv.RegisterRoutes(router)
	return srv, router, db, dir
}

func apiCall(t *testing.T, router *mux.Router, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-API-Key", handoffTestKey)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// A confirmed geo-prune goes to prune_requests, and its status comes from
// there: pending until the ingestor records the result. No queue directory.
func TestGeoPruneThroughPostgres(t *testing.T) {
	_, router, db, _ := handoffServer(t)
	rec := apiCall(t, router, "POST", "/api/admin/prune-geo-filter?confirm=true", `{"pubkeys":["out","in"]}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("enqueue: %d %s", rec.Code, rec.Body.String())
	}
	var acc struct {
		RequestID string `json:"requestId"`
		Count     int    `json:"count"`
	}
	json.Unmarshal(rec.Body.Bytes(), &acc)
	if acc.RequestID == "" || acc.Count != 1 {
		t.Fatalf("accepted = %+v, want one node (only 'out' is outside)", acc)
	}
	reqs, err := handoff.PendingPrunes(db.handoff.db)
	if err != nil || len(reqs) != 1 || !reflect.DeepEqual(reqs[0].Pubkeys, []string{"out"}) {
		t.Fatalf("pending = %+v, %v", reqs, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(db.path), "prune-requests")); err == nil {
		t.Error("a prune-requests directory was created on Postgres")
	}

	status := func() map[string]interface{} {
		rec := apiCall(t, router, "GET", "/api/admin/prune-geo-filter/status?id="+acc.RequestID, "")
		var m map[string]interface{}
		json.Unmarshal(rec.Body.Bytes(), &m)
		return m
	}
	if m := status(); m["status"] != "pending" {
		t.Fatalf("status = %v, want pending", m)
	}
	// What the ingestor does after deleting.
	if err := handoff.CompletePrune(db.handoff.db, handoff.PruneResult{ID: acc.RequestID, CompletedAt: time.Now(), Deleted: 1}); err != nil {
		t.Fatal(err)
	}
	if m := status(); m["status"] != "done" || m["deleted"] != float64(1) {
		t.Fatalf("status = %v, want done with 1 deleted", m)
	}
	if rec := apiCall(t, router, "GET", "/api/admin/prune-geo-filter/status?id=abcdef", ""); rec.Code != http.StatusNotFound {
		t.Errorf("unknown id: %d, want 404", rec.Code)
	}
}

// A saved geo_filter becomes a setting every server reads, and config.json is
// left alone (it is a read-only mount in a deployment).
func TestGeoFilterSaveThroughPostgres(t *testing.T) {
	srv, router, db, dir := handoffServer(t)
	rec := apiCall(t, router, "PUT", "/api/config/geo-filter", `{"polygon":[[10,10],[10,11],[11,11]],"bufferKm":2}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	want := &GeoFilterConfig{Polygon: [][2]float64{{10, 10}, {10, 11}, {11, 11}}, BufferKm: 2}
	if !reflect.DeepEqual(srv.getGeoFilter(), want) {
		t.Errorf("this server's filter = %+v", srv.getGeoFilter())
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "config.json")); string(b) != `{"port": 3000}` {
		t.Errorf("config.json was rewritten: %s", b)
	}

	other := NewServer(db, &Config{Port: 3000, GeoFilter: &GeoFilterConfig{Polygon: [][2]float64{{0, 0}, {0, 1}, {1, 1}}}}, NewHub())
	if changed, err := other.loadGeoFilterSetting(); err != nil || !changed {
		t.Fatalf("other server: changed %v, %v", changed, err)
	}
	if !reflect.DeepEqual(other.getGeoFilter(), want) {
		t.Errorf("other server's filter = %+v", other.getGeoFilter())
	}

	// Removing the filter is saved too.
	if rec := apiCall(t, router, "PUT", "/api/config/geo-filter", `{"polygon":[]}`); rec.Code != http.StatusOK {
		t.Fatalf("remove: %d", rec.Code)
	}
	if changed, err := other.loadGeoFilterSetting(); err != nil || !changed || other.getGeoFilter() != nil {
		t.Errorf("after removal: changed %v, %v, filter %+v", changed, err, other.getGeoFilter())
	}
}

func TestMbcapPublishThroughPostgres(t *testing.T) {
	db, _ := openPostgresTestDB(t)
	store := NewPacketStore(db, nil)
	store.publishMultibyteCapSnapshot([]MultiByteCapEntry{{PublicKey: "aa", Status: "confirmed", Evidence: "advert"}})
	_, entries, ok, err := handoff.Mbcap(db.conn)
	if err != nil || !ok || string(entries) != `[{"public_key":"aa","status":"confirmed","evidence":"advert"}]` {
		t.Fatalf("snapshot = %s, %v, %v", entries, ok, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(db.path), "mbcap-snapshot")); err == nil {
		t.Error("an mbcap-snapshot directory was created on Postgres")
	}
}

func TestIngestorStatsFromPostgres(t *testing.T) {
	_, router, db, _ := handoffServer(t)
	t.Setenv("CORESCOPE_INGESTOR_STATS", filepath.Join(t.TempDir(), "absent.json"))
	useIngestorStatsDB(db.conn)
	t.Cleanup(func() { useIngestorStatsDB(nil) })
	stamp := time.Now().UTC().Format(time.RFC3339)
	doc := `{"sampledAt":"` + stamp + `","tx_inserted":42,"source_liveness":{"a":{"lastReceiptUnix":7,"lastMessageUnix":8}}}`
	if err := handoff.WriteIngestorStats(db.handoff.db, time.Now(), []byte(doc)); err != nil {
		t.Fatal(err)
	}
	rec := apiCall(t, router, "GET", "/api/perf/write-sources", "")
	var ws struct {
		Sources  map[string]int64 `json:"sources"`
		SampleAt string           `json:"sampleAt"`
	}
	json.Unmarshal(rec.Body.Bytes(), &ws)
	if ws.Sources["tx_inserted"] != 42 || ws.SampleAt != stamp {
		t.Errorf("write sources = %+v", ws)
	}
	resetSourceLivenessCache()
	if l := readIngestorSourceLiveness(); l["a"].LastMessageUnix != 8 {
		t.Errorf("liveness = %+v", l)
	}
}

// The server's writable connection offers the three handoff writes and no
// other: measurement data stays out of its reach (#1283).
func TestHandoffWriterIsNarrow(t *testing.T) {
	typ := reflect.TypeOf(&handoffWriter{})
	var got []string
	for i := 0; i < typ.NumMethod(); i++ {
		got = append(got, typ.Method(i).Name)
	}
	sort.Strings(got)
	if want := []string{"EnqueuePrune", "PublishMbcap", "SaveGeoFilter"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("handoffWriter methods = %v, want %v", got, want)
	}
}

func TestPostgresAnalyzerSessionsStayReadOnly(t *testing.T) {
	db, _ := openPostgresTestDB(t)
	if _, err := db.conn.Exec(`INSERT INTO nodes (public_key) VALUES ('x')`); err == nil {
		t.Fatal("the analyzer connection accepted a write")
	}
}
