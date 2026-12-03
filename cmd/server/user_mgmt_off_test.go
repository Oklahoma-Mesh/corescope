package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/meshcore-analyzer/dbconfig"
	"github.com/meshcore-analyzer/pgconn"
)

func TestUserManagementOffIsUnchanged(t *testing.T) {
	srv, router := setupTestServer(t)
	if srv.auth != nil {
		t.Fatal("auth built without config")
	}
	for _, p := range []string{"/api/auth/me", "/api/admin/users", "/api/admin/audit", "/api/admin/stats", "/api/account/sessions", "/api/account/settings", "/api/account/export"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", p, nil))
		if w.Code != 404 {
			t.Errorf("%s = %d with the feature off; want 404", p, w.Code)
		}
	}
	base := httptest.NewRecorder()
	router.ServeHTTP(base, httptest.NewRequest("GET", "/api/config/client", nil))
	if strings.Contains(base.Body.String(), "userManagement") {
		t.Fatal("client config mentions userManagement while off")
	}
	// An explicit {"enabled": false} block is byte-identical to no block.
	dsn := useTestUsersSchema(t)
	srv.cfg.DB = &dbconfig.DBConfig{Postgres: dsn}
	srv.cfg.UserManagement = &UserManagementConfig{Enabled: false}
	if err := srv.initUserManagement(); err != nil || srv.auth != nil {
		t.Fatalf("initUserManagement off: auth=%v err=%v", srv.auth, err)
	}
	off := httptest.NewRecorder()
	router.ServeHTTP(off, httptest.NewRequest("GET", "/api/config/client", nil))
	if off.Body.String() != base.Body.String() {
		t.Fatal("client config differs between absent and disabled block")
	}
	if n := countUsersSchemas(t, dsn); n != 0 {
		t.Fatalf("account schema created with the feature off (%d)", n)
	}
}

// countUsersSchemas counts the schemas named usersSchema in the database.
func countUsersSchemas(t *testing.T, dsn string) int {
	t.Helper()
	db, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = ?`, usersSchema).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestClientConfigAdvertisesUserManagement(t *testing.T) {
	srv, router := setupTestServer(t)
	a, _ := newTestAuthService(t)
	srv.auth = a
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/api/config/client", nil))
	if !strings.Contains(w.Body.String(), `"userManagement":{"enabled":true,"companionLinking":true,"repeaterTokens":true}`) {
		t.Fatalf("client config = %s", w.Body.String())
	}
}

// Through the real router (RegisterRoutes, feature on): auth responses must
// never be cached by a CDN or browser.
func TestAuthRoutesThroughRealRouterAreNoStore(t *testing.T) {
	srv, _ := setupTestServer(t)
	a, _ := newTestAuthService(t)
	srv.auth = a
	router := mux.NewRouter()
	srv.RegisterRoutes(router)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/api/auth/me", nil))
	if w.Code == 404 {
		t.Fatalf("/api/auth/me = 404 with the feature on")
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q; want no-store", got)
	}
}

func TestInitUserManagementNeedsPostgres(t *testing.T) {
	t.Setenv(dbconfig.PostgresEnv, "")
	srv := &Server{cfg: &Config{UserManagement: &UserManagementConfig{
		Enabled: true, PublicBaseURL: testBase,
		Mail: UserMailConfig{BrevoAPIKey: "k", FromEmail: "noreply@example.org"},
	}}}
	err := srv.initUserManagement()
	if err == nil || !strings.Contains(err.Error(), "Postgres") || srv.auth != nil {
		t.Fatalf("err = %v, auth = %v", err, srv.auth)
	}
}

func TestInitUserManagementCreatesUsersSchema(t *testing.T) {
	dsn := useTestUsersSchema(t)
	srv := &Server{cfg: &Config{DB: &dbconfig.DBConfig{Postgres: dsn}, UserManagement: &UserManagementConfig{
		Enabled: true, PublicBaseURL: testBase,
		Mail: UserMailConfig{BrevoAPIKey: "k", FromEmail: "noreply@example.org"},
	}}}
	if err := srv.initUserManagement(); err != nil {
		t.Fatal(err)
	}
	defer srv.closeUserManagement()
	if n := countUsersSchemas(t, dsn); n != 1 {
		t.Fatalf("account schema %s not created", usersSchema)
	}
	if _, err := srv.auth.st.CreatePending("new@example.org", "New", "h"); err != nil {
		t.Fatalf("store not usable: %v", err)
	}
}
