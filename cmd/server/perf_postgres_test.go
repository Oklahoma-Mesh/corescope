package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
)

// postgresPerfRouter serves the routes over an empty Postgres analyzer
// schema with two nodes.
func postgresPerfRouter(t *testing.T) *mux.Router {
	t.Helper()
	db, w := openPostgresTestDB(t)
	if _, err := w.Exec(`INSERT INTO nodes (public_key, name) VALUES ('aa', 'A'), ('bb', 'B')`); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(db, &Config{Port: 3000}, NewHub())
	router := mux.NewRouter()
	srv.RegisterRoutes(router)
	return router
}

func TestPerfReportsPostgresDatabase(t *testing.T) {
	router := postgresPerfRouter(t)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/api/perf", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Sqlite   *SqliteStats   `json:"sqlite"`
		Database *DatabaseStats `json:"database"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Sqlite != nil {
		t.Errorf("sqlite block on Postgres: %+v", body.Sqlite)
	}
	db := body.Database
	if db == nil {
		t.Fatal("no database block")
	}
	if db.Backend != "postgres" || db.SizeMB <= 0 || db.MaxConnections <= 0 || db.Connections < 1 || db.Commits <= 0 {
		t.Errorf("database block = %+v", db)
	}
	if db.CacheHitRate <= 0 || db.CacheHitRate > 1 {
		t.Errorf("cache hit rate %v, want in (0, 1]", db.CacheHitRate)
	}
	if db.Rows == nil || db.Rows.Nodes != 2 || db.Rows.Transmissions != 0 {
		t.Errorf("rows = %+v, want 2 nodes", db.Rows)
	}
	if len(db.Tables) != perfTopTables {
		t.Fatalf("%d tables, want the largest %d", len(db.Tables), perfTopTables)
	}
	for i := 1; i < len(db.Tables); i++ {
		if db.Tables[i].SizeMB > db.Tables[i-1].SizeMB {
			t.Errorf("tables not largest first: %+v", db.Tables)
		}
	}
}

func TestPerfSqliteEndpointIsNotFoundOnPostgres(t *testing.T) {
	router := postgresPerfRouter(t)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/api/perf/sqlite", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", rec.Code)
	}
}

// On SQLite /api/perf keeps its sqlite block and has no database block.
func TestPerfKeepsSqliteBlockOnSqlite(t *testing.T) {
	_, router := setupTestServer(t)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/api/perf", nil))
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if string(body["sqlite"]) == "null" || body["sqlite"] == nil {
		t.Error("no sqlite block on SQLite")
	}
	if _, ok := body["database"]; ok {
		t.Error("database block on SQLite")
	}
}
