package conformance

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"testing"

	"github.com/meshcore-analyzer/store/nodestore"
)

// nodesSQLiteDDL is nodes and inactive_nodes as the ingestor's migrations
// leave them (read from a migrated production copy).
const nodesSQLiteDDL = `
CREATE TABLE nodes (
	public_key TEXT PRIMARY KEY, name TEXT, role TEXT, lat REAL, lon REAL, last_seen TEXT, first_seen TEXT,
	advert_count INTEGER DEFAULT 0, battery_mv INTEGER, temperature_c REAL, foreign_advert INTEGER DEFAULT 0,
	default_scope TEXT DEFAULT NULL, multibyte_sup INTEGER NOT NULL DEFAULT 0, multibyte_evidence TEXT,
	configured_scope TEXT DEFAULT NULL, configured_scope_at TEXT DEFAULT NULL);
CREATE INDEX idx_nodes_last_seen ON nodes(last_seen);
CREATE INDEX idx_nodes_foreign_advert ON nodes(foreign_advert) WHERE foreign_advert = 1;
CREATE TABLE inactive_nodes (
	public_key TEXT PRIMARY KEY, name TEXT, role TEXT, lat REAL, lon REAL, last_seen TEXT, first_seen TEXT,
	advert_count INTEGER DEFAULT 0, battery_mv INTEGER, temperature_c REAL, foreign_advert INTEGER DEFAULT 0,
	default_scope TEXT DEFAULT NULL, multibyte_sup INTEGER NOT NULL DEFAULT 0, multibyte_evidence TEXT,
	configured_scope TEXT DEFAULT NULL, configured_scope_at TEXT DEFAULT NULL);
CREATE INDEX idx_inactive_nodes_last_seen ON inactive_nodes(last_seen);
`

func eachNodesBackend(t *testing.T, fn func(t *testing.T, b backend, w *nodestore.Writer)) {
	eachBackend(t, nodesSQLiteDDL, nodestore.PostgresDDL, func(t *testing.T, b backend) {
		w, err := nodestore.NewWriter(b.db, b.d)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { w.Close() })
		fn(t, b, w)
	})
}

// nodeRow reads one node's columns as strings ("NULL" for NULL) from table.
func nodeRow(t *testing.T, b backend, table, pk string) map[string]string {
	t.Helper()
	for _, r := range allRowsBy(t, b, table, "public_key") {
		if r["public_key"] == pk {
			return r
		}
	}
	return nil
}

// allRowsBy returns every row of table as column->string maps, ordered by col.
func allRowsBy(t *testing.T, b backend, table, col string) []map[string]string {
	t.Helper()
	rows, err := b.db.Query(`SELECT ` + nodestore.Columns + ` FROM ` + table + ` ORDER BY ` + col)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []map[string]string
	for rows.Next() {
		vals := make([]interface{}, len(cols))
		ptrs := make([]interface{}, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for i, c := range cols {
			m[c] = render(vals[i])
		}
		out = append(out, m)
	}
	return out
}

func render(v interface{}) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		return string(x)
	default:
		return fmtAny(x)
	}
}

func TestNodesUpsertAndLastSeenClamp(t *testing.T) {
	eachNodesBackend(t, func(t *testing.T, b backend, w *nodestore.Writer) {
		up := func(u nodestore.Upsert) {
			t.Helper()
			if err := w.Upsert(u); err != nil {
				t.Fatal(err)
			}
		}
		now := "2026-10-22T12:00:00Z"
		up(nodestore.Upsert{PubKey: "aa", Name: "Alpha", Role: "repeater", Lat: fp(36.1), Lon: fp(-95.9), SeenAt: "2026-10-22T10:00:00Z", IngestNow: now})
		r := nodeRow(t, b, "nodes", "aa")
		if r["name"] != "Alpha" || r["last_seen"] != "2026-10-22T10:00:00Z" || r["first_seen"] != "2026-10-22T10:00:00Z" || r["lat"] != "36.1" {
			t.Fatalf("insert: %v", r)
		}

		// An older advert neither rewinds last_seen nor touches first_seen;
		// nil lat/lon keep the stored ones; an empty name replaces the old one.
		up(nodestore.Upsert{PubKey: "aa", Name: "", Role: "repeater", SeenAt: "2026-10-22T09:00:00Z", IngestNow: now})
		r = nodeRow(t, b, "nodes", "aa")
		if r["name"] != "" || r["last_seen"] != "2026-10-22T10:00:00Z" || r["lat"] != "36.1" || r["first_seen"] != "2026-10-22T10:00:00Z" {
			t.Fatalf("older advert: %v", r)
		}

		// A future-dated stored value is clamped to IngestNow, then raised to SeenAt.
		if _, err := b.db.Exec(`UPDATE nodes SET last_seen = '2030-01-01T00:00:00Z' WHERE public_key = 'aa'`); err != nil {
			t.Fatal(err)
		}
		up(nodestore.Upsert{PubKey: "aa", Name: "Alpha", Role: "repeater", SeenAt: "2026-10-22T11:00:00Z", IngestNow: now})
		if got := nodeRow(t, b, "nodes", "aa")["last_seen"]; got != now {
			t.Fatalf("future clamp: last_seen %q, want %q", got, now)
		}
	})
}

func TestNodesTouchAdvertTelemetryForeign(t *testing.T) {
	eachNodesBackend(t, func(t *testing.T, b backend, w *nodestore.Writer) {
		if err := w.Upsert(nodestore.Upsert{PubKey: "aa", Name: "A", Role: "companion", SeenAt: "2026-10-22T10:00:00Z", IngestNow: "2026-10-22T12:00:00Z"}); err != nil {
			t.Fatal(err)
		}
		if n, err := w.TouchLastSeen("aa", "2026-10-22T11:00:00Z"); err != nil || n != 1 {
			t.Fatalf("touch forward: %d, %v", n, err)
		}
		if n, _ := w.TouchLastSeen("aa", "2026-10-22T09:00:00Z"); n != 0 {
			t.Fatalf("touch backward changed %d rows", n)
		}
		if n, _ := w.TouchLastSeen("zz", "2026-10-22T11:00:00Z"); n != 0 {
			t.Fatalf("touch inserted a node")
		}
		w.IncrementAdvertCount("aa")
		w.IncrementAdvertCount("aa")
		w.UpdateTelemetry("aa", ip(4100), nil)
		w.UpdateTelemetry("aa", nil, fp(21.5)) // battery kept
		w.MarkForeign("aa")
		r := nodeRow(t, b, "nodes", "aa")
		want := map[string]string{"last_seen": "2026-10-22T11:00:00Z", "advert_count": "2", "battery_mv": "4100", "temperature_c": "21.5", "foreign_advert": "1"}
		for k, v := range want {
			if r[k] != v {
				t.Errorf("%s = %q, want %q", k, r[k], v)
			}
		}
	})
}

func TestNodesScopesMirrorToInactive(t *testing.T) {
	eachNodesBackend(t, func(t *testing.T, b backend, w *nodestore.Writer) {
		if _, err := b.db.Exec(`INSERT INTO nodes (public_key) VALUES ('active')`); err != nil {
			t.Fatal(err)
		}
		if _, err := b.db.Exec(`INSERT INTO inactive_nodes (public_key) VALUES ('moved')`); err != nil {
			t.Fatal(err)
		}
		for _, pk := range []string{"active", "moved"} {
			if err := w.SetDefaultScope(pk, "#tulsa"); err != nil {
				t.Fatal(err)
			}
			if err := w.SetConfiguredScope(pk, "#a,#b", "2026-10-22T10:00:00Z"); err != nil {
				t.Fatal(err)
			}
		}
		// Not newer: ignored. Newer: wins.
		w.SetConfiguredScope("active", "#stale", "2026-10-22T09:00:00Z")
		w.SetConfiguredScope("active", "#stale", "2026-10-22T10:00:00Z")
		if r := nodeRow(t, b, "nodes", "active"); r["configured_scope"] != "#a,#b" || r["default_scope"] != "#tulsa" {
			t.Fatalf("active: %v", r)
		}
		w.SetConfiguredScope("active", "#new", "2026-10-22T11:00:00Z")
		if r := nodeRow(t, b, "nodes", "active"); r["configured_scope"] != "#new" || r["configured_scope_at"] != "2026-10-22T11:00:00Z" {
			t.Fatalf("active newer: %v", r)
		}
		if r := nodeRow(t, b, "inactive_nodes", "moved"); r["configured_scope"] != "#a,#b" || r["default_scope"] != "#tulsa" {
			t.Fatalf("inactive mirror: %v", r)
		}
		got, err := nodestore.NewReader(b.db, b.d).ConfiguredScopes()
		if err != nil || !reflect.DeepEqual(got, []nodestore.ScopeReport{{Scope: "#new", ReportedAt: "2026-10-22T11:00:00Z"}}) {
			t.Fatalf("ConfiguredScopes: %+v, %v", got, err)
		}
	})
}

func TestNodesMoveStaleReplacesWholeRow(t *testing.T) {
	eachNodesBackend(t, func(t *testing.T, b backend, w *nodestore.Writer) {
		for _, q := range []string{
			`INSERT INTO nodes (public_key, name, last_seen, battery_mv) VALUES ('old', 'Old', '2026-09-01T00:00:00Z', NULL)`,
			`INSERT INTO nodes (public_key, name, last_seen) VALUES ('fresh', 'Fresh', '2026-10-21T00:00:00Z')`,
			// A stale copy already in inactive_nodes: replaced whole, NULLs included.
			`INSERT INTO inactive_nodes (public_key, name, last_seen, battery_mv) VALUES ('old', 'Older', '2026-08-01T00:00:00Z', 3900)`,
		} {
			if _, err := b.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		n, err := w.MoveStale("2026-10-01T00:00:00Z")
		if err != nil || n != 1 {
			t.Fatalf("moved %d, %v", n, err)
		}
		if nodeRow(t, b, "nodes", "old") != nil || nodeRow(t, b, "nodes", "fresh") == nil {
			t.Fatal("wrong rows left in nodes")
		}
		r := nodeRow(t, b, "inactive_nodes", "old")
		if r["name"] != "Old" || r["last_seen"] != "2026-09-01T00:00:00Z" || r["battery_mv"] != "NULL" {
			t.Fatalf("inactive row not replaced whole: %v", r)
		}
	})
}

func TestNodesDeleteMultibyteAndKeys(t *testing.T) {
	eachNodesBackend(t, func(t *testing.T, b backend, w *nodestore.Writer) {
		for _, q := range []string{
			`INSERT INTO nodes (public_key) VALUES ('a1'), ('a2'), ('a3')`,
			`INSERT INTO inactive_nodes (public_key) VALUES ('i1')`,
		} {
			if _, err := b.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		tx, err := b.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		mb, err := w.BeginMultibyte(tx)
		if err != nil {
			t.Fatal(err)
		}
		if active, n, err := mb.Apply("a1", 2, "advert"); err != nil || !active || n != 1 {
			t.Fatalf("a1: %v %d %v", active, n, err)
		}
		if active, n, err := mb.Apply("i1", 1, "path"); err != nil || active || n != 1 {
			t.Fatalf("i1: %v %d %v", active, n, err)
		}
		if active, n, _ := mb.Apply("nobody", 1, "x"); active || n != 0 {
			t.Fatalf("unknown key: %v %d", active, n)
		}
		mb.Close()
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if r := nodeRow(t, b, "nodes", "a1"); r["multibyte_sup"] != "2" || r["multibyte_evidence"] != "advert" {
			t.Fatalf("a1 after multibyte: %v", r)
		}
		if r := nodeRow(t, b, "inactive_nodes", "i1"); r["multibyte_sup"] != "1" {
			t.Fatalf("i1 after multibyte: %v", r)
		}

		if n, err := w.DeleteKeys([]string{"a2", "a3", "missing"}); err != nil || n != 2 {
			t.Fatalf("DeleteKeys: %d, %v", n, err)
		}
		keys, err := nodestore.NewReader(b.db, b.d).PublicKeys()
		sort.Strings(keys)
		if err != nil || !reflect.DeepEqual(keys, []string{"a1"}) {
			t.Fatalf("PublicKeys: %v, %v", keys, err)
		}
	})
}

func TestCopyNodes(t *testing.T) {
	bothBackends(t, nodesSQLiteDDL, nodestore.PostgresDDL, func(t *testing.T, lite, pg backend) {
		w, err := nodestore.NewWriter(lite.db, lite.d)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		w.Upsert(nodestore.Upsert{PubKey: "aa", Name: "Alpha", Role: "repeater", Lat: fp(36.125), Lon: fp(-95.75), SeenAt: "2026-10-22T10:00:00Z", IngestNow: "2026-10-22T12:00:00Z"})
		w.UpdateTelemetry("aa", ip(4100), fp(20.25))
		w.SetDefaultScope("aa", "#tulsa")
		w.SetConfiguredScope("aa", "#a", "2026-10-22T10:00:00Z")
		w.Upsert(nodestore.Upsert{PubKey: "bb", Role: "companion", SeenAt: "2026-09-01T00:00:00Z", IngestNow: "2026-10-22T12:00:00Z"})
		if _, err := w.MoveStale("2026-10-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
		n, err := nodestore.CopyToPostgres(lite.db, pg.db)
		if err != nil || n != 2 {
			t.Fatalf("copied %d, %v; want 2", n, err)
		}
		for _, table := range []string{"nodes", "inactive_nodes"} {
			a, b := allRowsBy(t, lite, table, "public_key"), allRowsBy(t, pg, table, "public_key")
			if !reflect.DeepEqual(a, b) {
				t.Fatalf("%s differs:\nsqlite   %v\npostgres %v", table, a, b)
			}
		}
	})
}

// fmtAny renders a scanned driver value the same way for both databases:
// integers in decimal, floats in the shortest form that round-trips.
func fmtAny(v interface{}) string {
	switch x := v.(type) {
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return x
	default:
		return fmt.Sprintf("%v", x)
	}
}
