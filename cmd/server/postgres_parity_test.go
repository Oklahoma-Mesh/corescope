package main

// Postgres parity: the server's DB read methods run against a real analyzer
// database in SQLite and against a Postgres copy of it, and must return the
// same thing. Skipped unless CORESCOPE_REHEARSAL_DB names a SQLite analyzer DB
// (migrated to the fork's schema) and CORESCOPE_TEST_PG_DSN a Postgres
// database the test may create schemas in (URL form). The SQLite file is
// opened read-only; the copy goes into a throwaway schema.
//
//	CORESCOPE_REHEARSAL_DB=/path/meshcore.db CORESCOPE_TEST_PG_DSN=postgres://... \
//	  go test -run PostgresParity -v .

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/meshcore-analyzer/dbconfig"
	"github.com/meshcore-analyzer/dbschema"
	"github.com/meshcore-analyzer/pgconn"
	"github.com/meshcore-analyzer/store/migrate"
	"github.com/meshcore-analyzer/users"
)

// openParityPair opens the rehearsal database as the server would, and a
// fresh Postgres copy of it the same way.
func openParityPair(t *testing.T) (lite, pg *DB) {
	t.Helper()
	path := os.Getenv("CORESCOPE_REHEARSAL_DB")
	if path == "" || os.Getenv("CORESCOPE_TEST_PG_DSN") == "" {
		t.Skip("CORESCOPE_REHEARSAL_DB and CORESCOPE_TEST_PG_DSN not both set")
	}
	return openParityPairFrom(t, path)
}

// openParityPairFrom is openParityPair for a SQLite file of the test's own.
func openParityPairFrom(t *testing.T, path string) (lite, pg *DB) {
	t.Helper()
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	admin, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("parity_%d", rand.Int63())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()

	dst, err := pgconn.Open(u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	src, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	// As a deployment gets it: the migration tool's checks, copy and ANALYZE.
	if err := migrate.Run(src, dst, func(string, ...interface{}) {}); err != nil {
		t.Fatal(err)
	}

	if lite, err = OpenDB(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lite.Close() })
	if pg, err = OpenPostgres(u.String(), filepath.Join(t.TempDir(), "meshcore.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	return lite, pg
}

// parityCase is one read; each runs on both databases.
type parityCase struct {
	name string
	run  func(db *DB) (interface{}, error)
}

func TestPostgresParity(t *testing.T) {
	lite, pg := openParityPair(t)
	// A second, independent SQLite instance: a read whose answer differs
	// between two SQLite instances (map order, unstable sorts, the clock)
	// says nothing about Postgres.
	lite2, err := OpenDB(os.Getenv("CORESCOPE_REHEARSAL_DB"))
	if err != nil {
		t.Fatal(err)
	}
	defer lite2.Close()

	// Sample keys, from the SQLite side.
	one := func(q string) string {
		var s sql.NullString
		if err := lite.conn.QueryRow(q).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s.String
	}
	busyHash := one(`SELECT t.hash FROM transmissions t JOIN observations o ON o.transmission_id = t.id
		GROUP BY t.id ORDER BY COUNT(*) DESC, t.id LIMIT 1`)
	var busyID int
	lite.conn.QueryRow(`SELECT id FROM transmissions WHERE hash = ?`, busyHash).Scan(&busyID)
	node := one(`SELECT from_pubkey FROM transmissions WHERE from_pubkey IS NOT NULL
		GROUP BY from_pubkey ORDER BY COUNT(*) DESC, from_pubkey LIMIT 1`)
	node2 := one(`SELECT public_key FROM nodes WHERE public_key != '` + node + `' ORDER BY last_seen DESC, public_key LIMIT 1`)
	observer := one(`SELECT id FROM observers ORDER BY packet_count DESC, id LIMIT 1`)
	iata := one(`SELECT iata FROM observers WHERE iata IS NOT NULL AND iata != '' ORDER BY id LIMIT 1`)
	channel := one(`SELECT channel_hash FROM transmissions WHERE payload_type = 5 AND channel_hash NOT LIKE 'enc_%'
		GROUP BY channel_hash ORDER BY COUNT(*) DESC, channel_hash LIMIT 1`)
	midSeen := one(`SELECT first_seen FROM transmissions ORDER BY id LIMIT 1 OFFSET (SELECT COUNT(*) / 2 FROM transmissions)`)
	lastSeen := one(`SELECT MAX(first_seen) FROM transmissions`)
	maxID := lite.GetMaxTransmissionID()
	var minEpoch int64
	lite.conn.QueryRow(`SELECT MIN(timestamp) FROM observations`).Scan(&minEpoch)
	advert, grpTxt := 4, 5
	flood := 1

	packetQueries := map[string]PacketQuery{
		"page 1":       {Limit: 50},
		"page 3":       {Limit: 50, Offset: 100},
		"ascending":    {Limit: 50, Order: "ASC"},
		"adverts":      {Limit: 50, Type: &advert},
		"flood":        {Limit: 50, Route: &flood},
		"observer":     {Limit: 50, Observer: observer},
		"region":       {Limit: 50, Region: iata},
		"node":         {Limit: 50, Node: node},
		"hash":         {Limit: 50, Hash: busyHash},
		"channel":      {Limit: 50, Channel: channel, Type: &grpTxt},
		"window":       {Limit: 50, Since: midSeen, Until: lastSeen},
		"observations": {Limit: 20, ExpandObservations: true},
	}
	var cases []parityCase
	for name, q := range packetQueries {
		q := q
		cases = append(cases,
			parityCase{"QueryPackets " + name, func(db *DB) (interface{}, error) { return db.QueryPackets(q) }},
			parityCase{"QueryGroupedPackets " + name, func(db *DB) (interface{}, error) { return db.QueryGroupedPackets(q) }})
	}
	for _, by := range []string{"", "name", "last_seen", "first_seen", "advert_count", "role"} {
		by := by
		cases = append(cases, parityCase{"GetNodes sort " + by, func(db *DB) (interface{}, error) {
			nodes, total, roles, err := db.GetNodes(NodeQuery{Limit: 50, SortBy: by})
			return []interface{}{nodes, total, roles}, err
		}})
	}
	cases = append(cases,
		parityCase{"GetNodes repeaters", func(db *DB) (interface{}, error) {
			nodes, total, roles, err := db.GetNodes(NodeQuery{Limit: 50, Role: "repeater", LastHeard: "24h"})
			return []interface{}{nodes, total, roles}, err
		}},
		parityCase{"GetNodes search", func(db *DB) (interface{}, error) {
			nodes, total, roles, err := db.GetNodes(NodeQuery{Limit: 50, Search: "a"})
			return []interface{}{nodes, total, roles}, err
		}},
		parityCase{"GetStats", func(db *DB) (interface{}, error) { return db.GetStats() }},
		parityCase{"CountActiveNodes", func(db *DB) (interface{}, error) { return db.CountActiveNodes() }},
		parityCase{"GetRoleCounts", func(db *DB) (interface{}, error) { return db.GetRoleCounts(), nil }},
		parityCase{"GetAllRoleCounts", func(db *DB) (interface{}, error) { return db.GetAllRoleCounts(), nil }},
		parityCase{"GetTransmissionByID", func(db *DB) (interface{}, error) { return db.GetTransmissionByID(busyID) }},
		parityCase{"GetPacketByHash", func(db *DB) (interface{}, error) { return db.GetPacketByHash(busyHash) }},
		parityCase{"GetObservationsForHash", func(db *DB) (interface{}, error) { return db.GetObservationsForHash(busyHash), nil }},
		parityCase{"ObservationRawHexForHash", func(db *DB) (interface{}, error) { return db.ObservationRawHexForHash(busyHash), nil }},
		parityCase{"SearchNodes", func(db *DB) (interface{}, error) { return db.SearchNodes("a", 20) }},
		parityCase{"GetNodeByPrefix", func(db *DB) (interface{}, error) {
			n, ambiguous, err := db.GetNodeByPrefix(node[:6])
			return []interface{}{n, ambiguous}, err
		}},
		parityCase{"GetNodeByPubkey", func(db *DB) (interface{}, error) { return db.GetNodeByPubkey(node) }},
		parityCase{"GetRecentTransmissionsForNode", func(db *DB) (interface{}, error) { return db.GetRecentTransmissionsForNode(node, 20) }},
		parityCase{"GetObservers", func(db *DB) (interface{}, error) { return db.GetObservers() }},
		parityCase{"GetNonRelayObserverPubkeys", func(db *DB) (interface{}, error) { return db.GetNonRelayObserverPubkeys() }},
		parityCase{"GetCanRelaySeenObserverPubkeys", func(db *DB) (interface{}, error) { return db.GetCanRelaySeenObserverPubkeys() }},
		parityCase{"GetObserverByID", func(db *DB) (interface{}, error) { return db.GetObserverByID(observer) }},
		parityCase{"GetObserverIdsForRegion", func(db *DB) (interface{}, error) { return db.GetObserverIdsForRegion(iata) }},
		parityCase{"GetDistinctIATAs", func(db *DB) (interface{}, error) { return db.GetDistinctIATAs() }},
		parityCase{"GetNetworkStatus", func(db *DB) (interface{}, error) {
			return db.GetNetworkStatus((&Config{}).GetHealthThresholds())
		}},
		parityCase{"GetTraces", func(db *DB) (interface{}, error) { return db.GetTraces(busyHash) }},
		parityCase{"GetChannels", func(db *DB) (interface{}, error) { return db.GetChannels() }},
		parityCase{"GetChannels region", func(db *DB) (interface{}, error) { return db.GetChannels(iata) }},
		parityCase{"GetEncryptedChannels", func(db *DB) (interface{}, error) { return db.GetEncryptedChannels() }},
		parityCase{"GetEncryptedChannels region", func(db *DB) (interface{}, error) { return db.GetEncryptedChannels(iata) }},
		parityCase{"GetChannelMessages", func(db *DB) (interface{}, error) {
			msgs, total, err := db.GetChannelMessages(channel, 50, 0)
			return []interface{}{msgs, total}, err
		}},
		parityCase{"GetChannelMessages region", func(db *DB) (interface{}, error) {
			msgs, total, err := db.GetChannelMessages(channel, 50, 0, iata)
			return []interface{}{msgs, total}, err
		}},
		parityCase{"GetNewTransmissionsSince", func(db *DB) (interface{}, error) { return db.GetNewTransmissionsSince(maxID-200, 100) }},
		parityCase{"GetMaxTransmissionID", func(db *DB) (interface{}, error) { return db.GetMaxTransmissionID(), nil }},
		parityCase{"GetMaxObservationID", func(db *DB) (interface{}, error) { return db.GetMaxObservationID(), nil }},
		parityCase{"GetObserverPacketCounts", func(db *DB) (interface{}, error) { return db.GetObserverPacketCounts(minEpoch), nil }},
		parityCase{"GetNodeLocations", func(db *DB) (interface{}, error) { return db.GetNodeLocations(), nil }},
		parityCase{"GetNodeLocationsByKeys", func(db *DB) (interface{}, error) {
			return db.GetNodeLocationsByKeys([]string{node, node2}), nil
		}},
		parityCase{"QueryMultiNodePackets", func(db *DB) (interface{}, error) {
			return db.QueryMultiNodePackets([]string{node, node2}, 50, 0, "DESC", "", "")
		}},
		parityCase{"QueryMultiNodePackets window", func(db *DB) (interface{}, error) {
			return db.QueryMultiNodePackets([]string{node, node2}, 50, 0, "ASC", midSeen, lastSeen)
		}},
		parityCase{"GetNodesForGeoPrune", func(db *DB) (interface{}, error) { return db.GetNodesForGeoPrune() }},
		parityCase{"GetNodeBatteryHistory", func(db *DB) (interface{}, error) { return db.GetNodeBatteryHistory(node, "") }},
		parityCase{"NotifyNodes", func(db *DB) (interface{}, error) { return db.NotifyNodes([]string{node, node2}, true) }},
		parityCase{"AllCurrentDeclaredRegions", func(db *DB) (interface{}, error) { return db.AllCurrentDeclaredRegions() }},
		parityCase{"CountFloodAdvertsForNode", func(db *DB) (interface{}, error) {
			return db.CountFloodAdvertsForNode(node, 24*365, 100000)
		}},
		parityCase{"GetSignatureDropCount", func(db *DB) (interface{}, error) { return db.GetSignatureDropCount(), nil }},
		parityCase{"GetMetricsSummary", func(db *DB) (interface{}, error) { return db.GetMetricsSummary("", time.Now()) }},
	)
	for _, window := range []string{"1h", "24h", "7d"} {
		window := window
		cases = append(cases, parityCase{"GetScopeStats " + window, func(db *DB) (interface{}, error) { return db.GetScopeStats(window) }})
	}

	compareParity(t, lite, lite2, pg, cases)

	// The in-memory store, loaded from each database the way the server
	// starts (chunked), then queried. Everything the API serves from memory
	// derives from this load, so equal answers here cover the analytics too.
	ls, ls2, ps := NewPacketStore(lite, nil), NewPacketStore(lite2, nil), NewPacketStore(pg, nil)
	for _, st := range []*PacketStore{ls, ls2, ps} {
		// main.go's order: the persisted neighbour graph before the packets (#1643).
		st.graph.Store(loadNeighborEdgesFromDB(st.db.conn))
		if err := st.LoadChunked(5000); err != nil {
			t.Fatal(err)
		}
	}
	stores := map[*DB]*PacketStore{lite: ls, lite2: ls2, pg: ps}
	in := func(f func(s *PacketStore) (interface{}, error)) func(db *DB) (interface{}, error) {
		return func(db *DB) (interface{}, error) { return f(stores[db]) }
	}
	var maxObsID int
	lite.conn.QueryRow(`SELECT MAX(id) FROM observations`).Scan(&maxObsID)
	storeCases := []parityCase{
		{"store stats", in(func(s *PacketStore) (interface{}, error) { return s.GetStoreStats() })},
		{"store QueryPackets", in(func(s *PacketStore) (interface{}, error) { return s.QueryPackets(PacketQuery{Limit: 100}), nil })},
		{"store QueryPackets node", in(func(s *PacketStore) (interface{}, error) {
			return s.QueryPackets(PacketQuery{Limit: 100, Node: node}), nil
		})},
		{"store QueryGroupedPackets", in(func(s *PacketStore) (interface{}, error) {
			return s.QueryGroupedPackets(PacketQuery{Limit: 100, ExpandObservations: true}), nil
		})},
		{"store GetObservationsForHash", in(func(s *PacketStore) (interface{}, error) { return s.GetObservationsForHash(busyHash), nil })},
		{"store GetPacketByHash", in(func(s *PacketStore) (interface{}, error) { return s.GetPacketByHash(busyHash), nil })},
		{"store GetChannels", in(func(s *PacketStore) (interface{}, error) { return s.GetChannels(""), nil })},
		{"store GetChannelMessages", in(func(s *PacketStore) (interface{}, error) {
			msgs, total := s.GetChannelMessages(channel, 50, 0)
			return []interface{}{msgs, total}, nil
		})},
		{"store GetAnalyticsRF", in(func(s *PacketStore) (interface{}, error) { return s.GetAnalyticsRF("", ""), nil })},
		{"store GetAnalyticsTopology", in(func(s *PacketStore) (interface{}, error) { return s.GetAnalyticsTopology("", ""), nil })},
		{"store GetAnalyticsHashSizes", in(func(s *PacketStore) (interface{}, error) { return s.GetAnalyticsHashSizes("", ""), nil })},
		{"store GetAnalyticsChannels", in(func(s *PacketStore) (interface{}, error) { return s.GetAnalyticsChannels("", ""), nil })},
		{"store GetAnalyticsSubpaths", in(func(s *PacketStore) (interface{}, error) { return s.GetAnalyticsSubpaths("", 2, 4, 50), nil })},
		{"store GetBulkHealth", in(func(s *PacketStore) (interface{}, error) { return s.GetBulkHealth(100, "", ""), nil })},
		{"store GetNodeHealth", in(func(s *PacketStore) (interface{}, error) { return s.GetNodeHealth(node) })},
		{"store GetNodeAnalytics", in(func(s *PacketStore) (interface{}, error) { return s.GetNodeAnalytics(node, 30) })},
		// The live-ingest readers, on fresh stores.
		{"IngestNewFromDB", func(db *DB) (interface{}, error) {
			res, n := NewPacketStore(db, nil).IngestNewFromDB(maxID-300, 200)
			return []interface{}{res, n}, nil
		}},
		{"IngestNewObservations", func(db *DB) (interface{}, error) {
			fresh := NewPacketStore(db, nil)
			fresh.IngestNewFromDB(maxID-300, 300)
			return fresh.IngestNewObservations(maxObsID-500, 500), nil
		}},
	}
	compareParity(t, lite, lite2, pg, storeCases)

	// The whole loaded store, transmission by transmission: what every
	// in-memory computation (the neighbour graph, analytics) starts from.
	compareStoreImages(t, ls, ps)

	// Startup on the copy: the server's schema check passes, and the
	// SQLite-only endpoints say so instead of failing.
	if err := dbschema.AssertReadyDialect(pg.conn, pg.dialect); err != nil {
		t.Errorf("AssertReadyDialect on the Postgres copy: %v", err)
	}
	if st := pg.GetDBSizeStatsTyped(); st.DbSizeMB <= 0 || st.Rows == nil || st.Rows.Transmissions == 0 {
		t.Errorf("Postgres size stats: %+v", st)
	}
	rec := httptest.NewRecorder()
	(&Server{db: pg}).handleBackup(rec, httptest.NewRequest("GET", "/api/backup", nil))
	if rec.Code != 501 {
		t.Errorf("backup on Postgres: status %d, want 501", rec.Code)
	}
}

// compareParity runs each case on both databases and reports every
// difference, with the two documents from a little before the first byte
// where they part. Each case also runs on a second SQLite instance: one whose
// answer differs between the two cannot be compared.
func compareParity(t *testing.T, lite, lite2, pg *DB, cases []parityCase) {
	t.Helper()
	failed, unstable := 0, 0
	for _, c := range cases {
		a, errA := c.run(lite)
		b, errB := c.run(pg)
		again, _ := c.run(lite2)
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if j, _ := json.Marshal(again); errA == nil && string(j) != string(ja) {
			// Two SQLite instances disagree on order (map iteration, unstable
			// sorts): compare as multisets when that settles it.
			if canonicalJSON(j) != canonicalJSON(ja) {
				t.Logf("%s: not deterministic on SQLite alone, skipped", c.name)
				unstable++
				continue
			}
			ja, jb = []byte(canonicalJSON(ja)), []byte(canonicalJSON(jb))
			t.Logf("%s: order not deterministic, compared ignoring order", c.name)
		}
		switch {
		case errA != nil:
			t.Errorf("%s: sqlite error: %v", c.name, errA)
		case errB != nil:
			t.Errorf("%s: postgres error: %v", c.name, errB)
		case string(ja) != string(jb):
			ea, eb := aroundFirstDiff(ja, jb)
			t.Errorf("%s differs (%d vs %d bytes):\nsqlite   %s\npostgres %s", c.name, len(ja), len(jb), ea, eb)
		default:
			continue
		}
		failed++
	}
	t.Logf("%d of %d reads identical on both databases (%d skipped as not deterministic)",
		len(cases)-failed-unstable, len(cases)-unstable, unstable)
}

// canonicalJSON re-encodes a JSON document with every array sorted (by each
// element's own canonical encoding), so two documents holding the same values
// in different orders compare equal.
func canonicalJSON(b []byte) string {
	var v interface{}
	if err := json.Unmarshal(b, &v); err != nil {
		return string(b)
	}
	var canon func(v interface{}) interface{}
	canon = func(v interface{}) interface{} {
		switch x := v.(type) {
		case map[string]interface{}:
			for k, e := range x {
				x[k] = canon(e)
			}
			return x
		case []interface{}:
			keys := make([]string, len(x))
			for i, e := range x {
				x[i] = canon(e)
				k, _ := json.Marshal(x[i])
				keys[i] = string(k)
			}
			sort.Sort(byKey{x, keys})
			return x
		}
		return v
	}
	out, _ := json.Marshal(canon(v))
	return string(out)
}

// byKey sorts values by a parallel slice of keys.
type byKey struct {
	vals []interface{}
	keys []string
}

func (b byKey) Len() int           { return len(b.vals) }
func (b byKey) Less(i, j int) bool { return b.keys[i] < b.keys[j] }
func (b byKey) Swap(i, j int) {
	b.vals[i], b.vals[j] = b.vals[j], b.vals[i]
	b.keys[i], b.keys[j] = b.keys[j], b.keys[i]
}

// aroundFirstDiff returns both documents from a little before the first byte
// where they differ.
func aroundFirstDiff(a, b []byte) (string, string) {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	from := i - 150
	if from < 0 {
		from = 0
	}
	cut := func(x []byte) string {
		to := i + 250
		if to > len(x) {
			to = len(x)
		}
		if from >= to {
			return "(ends here)"
		}
		return "…" + string(x[from:to]) + "…"
	}
	return cut(a), cut(b)
}

// With the analyzer on Postgres, user management keeps its accounts in the
// users schema of the same database and writes no users.db. It uses the
// fixed schema users.PostgresSchema, so the test drops it again; run it only
// against a database kept for tests.
func TestInitUserManagementOnPostgres(t *testing.T) {
	dsn := os.Getenv("CORESCOPE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("CORESCOPE_TEST_PG_DSN not set")
	}
	t.Setenv(dbconfig.PostgresEnv, "")
	admin, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	defer admin.Exec("DROP SCHEMA IF EXISTS " + users.PostgresSchema + " CASCADE")
	dir := t.TempDir()
	srv := &Server{cfg: &Config{
		DB: &DBConfig{Postgres: dsn},
		UserManagement: &UserManagementConfig{
			Enabled: true, PublicBaseURL: testBase,
			Mail: UserMailConfig{BrevoAPIKey: "k", FromEmail: "noreply@example.org"},
		},
	}}
	if err := srv.initUserManagement(filepath.Join(dir, "meshcore.db")); err != nil {
		t.Fatal(err)
	}
	defer srv.closeUserManagement()
	if !srv.auth.st.OnPostgres() {
		t.Fatal("accounts store is not on Postgres")
	}
	if _, err := os.Stat(filepath.Join(dir, "users.db")); err == nil {
		t.Fatal("a users.db was created although the analyzer is on Postgres")
	}
	if _, err := srv.auth.st.CreatePending("pg@example.org", "Pg", "hash"); err != nil {
		t.Fatalf("creating an account on Postgres: %v", err)
	}
	var n int
	if err := admin.QueryRow(`SELECT COUNT(*) FROM ` + users.PostgresSchema + `.users`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("accounts in the users schema: %d (%v), want 1", n, err)
	}
	rec := httptest.NewRecorder()
	srv.handleAdminUsersBackup(rec, httptest.NewRequest("GET", "/api/admin/users/backup", nil), nil, nil)
	if rec.Code != 501 {
		t.Fatalf("users backup on Postgres: status %d, want 501", rec.Code)
	}
}

// The client-reported node names (client_node_names, upstream #2238) are newer
// than the production copy, so this adds some to a copy of it: a node known
// only from its reported name, one with two newest reports at the same time,
// and one also in nodes. Prefix lookups and the reported-nodes list must then
// agree across the databases.
func TestPostgresParityClientNames(t *testing.T) {
	src := os.Getenv("CORESCOPE_REHEARSAL_DB")
	if src == "" || os.Getenv("CORESCOPE_TEST_PG_DSN") == "" {
		t.Skip("CORESCOPE_REHEARSAL_DB and CORESCOPE_TEST_PG_DSN not both set")
	}
	path := filepath.Join(t.TempDir(), "meshcore.db")
	ro, err := sql.Open("sqlite3", "file:"+src+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.Exec(`VACUUM INTO ?`, path); err != nil {
		t.Fatal(err)
	}
	ro.Close()
	rw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	var known string
	if err := rw.QueryRow(`SELECT public_key FROM nodes ORDER BY public_key LIMIT 1`).Scan(&known); err != nil {
		t.Fatal(err)
	}
	only := "c0cd" + strings.Repeat("1", 60)
	tied := "c0ce" + strings.Repeat("2", 60)
	for _, q := range []string{
		`CREATE TABLE client_node_names (id INTEGER PRIMARY KEY AUTOINCREMENT, target TEXT NOT NULL, rx_pubkey TEXT NOT NULL,
			observed_at TEXT NOT NULL, ingested_at TEXT NOT NULL, name TEXT NOT NULL, lat REAL, lon REAL, pos_acc_m REAL,
			repeater_clock INTEGER, UNIQUE(target, rx_pubkey, observed_at))`,
		`CREATE INDEX idx_cnn_target ON client_node_names(target, observed_at)`,
		`CREATE INDEX idx_cnn_prune ON client_node_names(observed_at)`,
		`INSERT INTO client_node_names (target, rx_pubkey, observed_at, ingested_at, name) VALUES
			('` + only + `', 'r1', '2026-10-20T01:00:00Z', '2026-10-20T01:00:01Z', 'Old Self Name'),
			('` + only + `', 'r2', '2026-10-20T02:00:00Z', '2026-10-20T02:00:01Z', 'Self Named'),
			('` + tied + `', 'r1', '2026-10-20T03:00:00Z', '2026-10-20T03:00:01Z', 'Tie First'),
			('` + tied + `', 'r2', '2026-10-20T03:00:00Z', '2026-10-20T03:00:02Z', 'Tie Second'),
			('` + known + `', 'r1', '2026-10-20T04:00:00Z', '2026-10-20T04:00:01Z', 'Reported Name')`,
		`INSERT INTO client_receptions (rx_pubkey, heard_key, heard_keylen, snr, lat, lon, rx_at, ingested_at, src) VALUES
			('r1', '` + only + `', 32, 5.5, 36.15, -95.99, '2026-10-20T01:00:00Z', '2026-10-20T01:00:01Z', 'advert'),
			('r2', '` + only[:16] + `', 8, 4.0, 36.16, -95.98, '2026-10-20T02:00:00Z', '2026-10-20T02:00:01Z', 'discover'),
			('r1', '` + tied + `', 32, 1.0, 36.10, -95.90, '2026-10-20T03:00:00Z', '2026-10-20T03:00:01Z', 'advert')`,
	} {
		if _, err := rw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	rw.Close()

	lite, pg := openParityPairFrom(t, path)
	cfg := &Config{}
	ls, ps := &Server{db: lite, cfg: cfg}, &Server{db: pg, cfg: cfg}
	keys := []string{only[:4], only[:6], tied[:6], known[:6], known, only, "c0", "ffff"}
	a, b := fmt.Sprintf("%+v", ls.lookupPrefixes(keys)), fmt.Sprintf("%+v", ps.lookupPrefixes(keys))
	if a != b {
		t.Errorf("lookupPrefixes differ:\nsqlite   %s\npostgres %s", a, b)
	}
	if !strings.Contains(a, "Self Named") || !strings.Contains(a, "Tie First") {
		t.Errorf("lookupPrefixes missed the reported names: %s", a)
	}
	ra, errA := ls.computeReportedNodes()
	rb, errB := ps.computeReportedNodes()
	ja, _ := json.Marshal(ra)
	jb, _ := json.Marshal(rb)
	if errA != nil || errB != nil || string(ja) != string(jb) {
		t.Errorf("reported nodes differ (%v / %v):\nsqlite   %s\npostgres %s", errA, errB, ja, jb)
	}
	t.Logf("lookupPrefixes: %s", a)
	t.Logf("reported nodes: %s", ja)
}

// compareStoreImages walks both loaded stores in id order and reports the
// first transmissions or observations whose loaded fields differ.
func compareStoreImages(t *testing.T, a, b *PacketStore) {
	t.Helper()
	image := func(s *PacketStore) map[int]string {
		s.mu.RLock()
		defer s.mu.RUnlock()
		m := make(map[int]string, len(s.packets))
		for _, tx := range s.packets {
			line := fmt.Sprintf("%s|%s|%s|%v|%v|%s|%v|%d|%s|%s|%s|%v|%v|%s|%s|%s|%d|%d", tx.RawHex, tx.Hash, tx.FirstSeen,
				deref(tx.RouteType), deref(tx.PayloadType), tx.DecodedJSON, deref(tx.ScopeName), tx.ObservationCount,
				tx.ObserverID, tx.ObserverName, tx.ObserverIATA, deref(tx.SNR), deref(tx.RSSI), tx.PathJSON, tx.Direction,
				tx.LatestSeen, tx.UniqueObserverCount, tx.AdvertRouteEvidence)
			for _, o := range tx.Observations {
				line += fmt.Sprintf("\n  %d|%s|%s|%s|%s|%v|%v|%v|%s|%s|%s", o.ID, o.ObserverID, o.ObserverName, o.ObserverIATA,
					o.Direction, deref(o.SNR), deref(o.RSSI), deref(o.Score), o.PathJSON, o.RawHex, o.Timestamp)
			}
			m[tx.ID] = line
		}
		return m
	}
	ia, ib := image(a), image(b)
	diffs := 0
	for id, la := range ia {
		if lb, ok := ib[id]; !ok || la != lb {
			if diffs < 3 {
				t.Errorf("store transmission %d differs:\nsqlite   %s\npostgres %s", id, la, lb)
			}
			diffs++
		}
	}
	if len(ia) != len(ib) || diffs > 0 {
		t.Errorf("loaded stores: %d vs %d transmissions, %d differ", len(ia), len(ib), diffs)
		return
	}
	t.Logf("loaded stores identical: %d transmissions with their observations", len(ia))
}

func deref[T any](p *T) interface{} {
	if p == nil {
		return nil
	}
	return *p
}
