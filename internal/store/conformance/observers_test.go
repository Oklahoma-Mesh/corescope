package conformance

import (
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/observerstore"
)

// observersSQLiteDDL is observers as the ingestor's migrations leave it (read
// from a migrated production copy), plus stand-ins for the tables Purge
// checks for references.
const observersSQLiteDDL = `
CREATE TABLE observers (
	id TEXT PRIMARY KEY, name TEXT, iata TEXT, last_seen TEXT, first_seen TEXT, packet_count INTEGER DEFAULT 0,
	model TEXT, firmware TEXT, client_version TEXT, radio TEXT, battery_mv INTEGER, uptime_secs INTEGER,
	noise_floor REAL, inactive INTEGER DEFAULT 0, last_packet_at TEXT DEFAULT NULL,
	clock_skew_seconds INTEGER DEFAULT NULL, clock_skew_count_24h INTEGER DEFAULT 0, clock_last_naive_at TEXT DEFAULT NULL,
	can_relay INTEGER DEFAULT 1, can_relay_seen INTEGER DEFAULT 0);
CREATE INDEX idx_observers_last_seen ON observers(last_seen);
CREATE INDEX idx_observers_iata_norm ON observers(UPPER(TRIM(iata)));
CREATE TABLE observations (id INTEGER PRIMARY KEY, observer_idx INTEGER);
CREATE TABLE observer_metrics (observer_id TEXT, timestamp TEXT);
CREATE TABLE dropped_packets (id INTEGER PRIMARY KEY, observer_id TEXT);
`

const observersRefsPostgresDDL = `
CREATE TABLE observations (id BIGINT PRIMARY KEY, observer_idx BIGINT);
CREATE TABLE observer_metrics (observer_id TEXT, "timestamp" TEXT);
CREATE TABLE dropped_packets (id BIGINT PRIMARY KEY, observer_id TEXT);
`

func eachObserversBackend(t *testing.T, fn func(t *testing.T, b backend, w *observerstore.Writer)) {
	eachBackend(t, observersSQLiteDDL, observerstore.PostgresDDL+observersRefsPostgresDDL, func(t *testing.T, b backend) {
		w, err := observerstore.NewWriter(b.db, b.d)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { w.Close() })
		fn(t, b, w)
	})
}

// observerRow reads one observer's columns as strings.
func observerRow(t *testing.T, b backend, id string) map[string]string {
	t.Helper()
	rows, err := b.db.Query(b.d.Rebind(`SELECT name, iata, last_seen, first_seen, packet_count, model, battery_mv, noise_floor,
		inactive, last_packet_at, clock_skew_seconds, clock_skew_count_24h, clock_last_naive_at, can_relay, can_relay_seen
		FROM observers WHERE id = ?`), id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil
	}
	cols, _ := rows.Columns()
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
	return m
}

func checkCols(t *testing.T, label string, got map[string]string, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %s = %q, want %q", label, k, got[k], v)
		}
	}
}

func TestObserversUpsertAndRetained(t *testing.T) {
	eachObserversBackend(t, func(t *testing.T, b backend, w *observerstore.Writer) {
		now := "2026-10-22T12:00:00Z"
		// First message: no relay report, so can_relay defaults to 1 and is not "seen".
		if err := w.Upsert("OBS1", "One", "TUL", "2026-10-22T10:00:00Z", now, observerstore.Meta{Model: "L1", NoiseFloor: -110.5}); err != nil {
			t.Fatal(err)
		}
		checkCols(t, "insert", observerRow(t, b, "OBS1"), map[string]string{
			"name": "One", "iata": "TUL", "last_seen": "2026-10-22T10:00:00Z", "first_seen": "2026-10-22T10:00:00Z",
			"packet_count": "1", "model": "L1", "noise_floor": "-110.5", "can_relay": "1", "can_relay_seen": "0"})

		// Second: reports can_relay = 0; nil metadata keeps stored values.
		if err := w.Upsert("OBS1", "One", "TUL", "2026-10-22T11:00:00Z", now, observerstore.Meta{CanRelay: 0, BatteryMv: 4000}); err != nil {
			t.Fatal(err)
		}
		checkCols(t, "update", observerRow(t, b, "OBS1"), map[string]string{
			"last_seen": "2026-10-22T11:00:00Z", "first_seen": "2026-10-22T10:00:00Z", "packet_count": "2",
			"model": "L1", "battery_mv": "4000", "can_relay": "0", "can_relay_seen": "1"})

		// Retained metadata: updates fields only, never inserts or counts.
		if err := w.UpdateRetained("OBS1", "Renamed", "OKC", observerstore.Meta{Model: "L2"}); err != nil {
			t.Fatal(err)
		}
		checkCols(t, "retained", observerRow(t, b, "OBS1"), map[string]string{
			"name": "Renamed", "iata": "OKC", "model": "L2", "packet_count": "2", "last_seen": "2026-10-22T11:00:00Z", "can_relay_seen": "1"})
		if err := w.UpdateRetained("GHOST", "Ghost", "TUL", observerstore.Meta{}); err != nil {
			t.Fatal(err)
		}
		if observerRow(t, b, "GHOST") != nil {
			t.Fatal("UpdateRetained inserted a row")
		}

		// Future-dated stored last_seen is clamped to ingestNow, then raised.
		b.db.Exec(`UPDATE observers SET last_seen = '2030-01-01T00:00:00Z' WHERE id = 'OBS1'`)
		w.Upsert("OBS1", "Renamed", "OKC", "2026-10-22T11:30:00Z", now, observerstore.Meta{})
		checkCols(t, "clamp", observerRow(t, b, "OBS1"), map[string]string{"last_seen": now})
	})
}

func TestObserversKeyTouchAndReactivate(t *testing.T) {
	eachObserversBackend(t, func(t *testing.T, b backend, w *observerstore.Writer) {
		for _, id := range []string{"A", "B"} {
			if err := w.Upsert(id, id, "TUL", "2026-10-22T10:00:00Z", "2026-10-22T12:00:00Z", observerstore.Meta{}); err != nil {
				t.Fatal(err)
			}
		}
		ka, errA := w.Key("A")
		kb, errB := w.Key("B")
		if errA != nil || errB != nil || ka != 1 || kb != 2 {
			t.Fatalf("keys: A=%d (%v) B=%d (%v); want 1, 2", ka, errA, kb, errB)
		}
		if _, err := w.Key("nobody"); err == nil {
			t.Fatal("Key of unknown observer: want an error")
		}
		if err := w.Touch(kb, "2026-10-22T11:00:00Z"); err != nil {
			t.Fatal(err)
		}
		checkCols(t, "touch", observerRow(t, b, "B"), map[string]string{"last_seen": "2026-10-22T11:00:00Z", "last_packet_at": "2026-10-22T11:00:00Z"})
		checkCols(t, "untouched", observerRow(t, b, "A"), map[string]string{"last_seen": "2026-10-22T10:00:00Z", "last_packet_at": "NULL"})

		b.db.Exec(`UPDATE observers SET inactive = 1 WHERE id = 'A'`)
		if err := w.Reactivate("A"); err != nil {
			t.Fatal(err)
		}
		checkCols(t, "reactivate", observerRow(t, b, "A"), map[string]string{"inactive": "0"})
	})
}

func TestObserversStaleInactiveAndPurge(t *testing.T) {
	eachObserversBackend(t, func(t *testing.T, b backend, w *observerstore.Writer) {
		for _, q := range []string{
			`INSERT INTO observers (id, last_seen) VALUES ('old', '2026-09-01T00:00:00Z'), ('referenced', '2026-09-01T00:00:00Z'),
				('metrics', '2026-09-01T00:00:00Z'), ('dropped', '2026-09-01T00:00:00Z'), ('fresh', '2026-10-21T00:00:00Z')`,
			`INSERT INTO observer_metrics (observer_id, "timestamp") VALUES ('metrics', 'x'), ('fresh', 'y')`,
			`INSERT INTO dropped_packets (id, observer_id) VALUES (1, 'dropped')`,
		} {
			if _, err := b.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		refKey, err := w.Key("referenced")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.db.Exec(b.d.Rebind(`INSERT INTO observations (id, observer_idx) VALUES (1, ?)`), refKey); err != nil {
			t.Fatal(err)
		}

		n, err := w.MarkStaleInactive(b.db, "2026-10-01T00:00:00Z")
		if err != nil || n != 4 {
			t.Fatalf("MarkStaleInactive: %d, %v; want 4", n, err)
		}
		// Metrics of inactive observers go; the active one's stay.
		var left int
		b.db.QueryRow(`SELECT COUNT(*) FROM observer_metrics`).Scan(&left)
		if left != 1 {
			t.Fatalf("metrics left %d, want 1", left)
		}

		// Purge keeps every inactive observer something still refers to.
		purged, err := w.Purge(b.db, "2026-10-01T00:00:00Z")
		if err != nil || purged != 2 {
			t.Fatalf("Purge: %d, %v; want 2 (old, metrics)", purged, err)
		}
		for id, want := range map[string]bool{"old": false, "metrics": false, "referenced": true, "dropped": true, "fresh": true} {
			if got := observerRow(t, b, id) != nil; got != want {
				t.Errorf("%s present = %v, want %v", id, got, want)
			}
		}
	})
}

func TestObserversNaiveSkewWindow(t *testing.T) {
	eachObserversBackend(t, func(t *testing.T, b backend, w *observerstore.Writer) {
		steps := []struct {
			delta            int64
			now, windowStart string
			wantCount        string
		}{
			{300, "2026-10-22T10:00:00Z", "2026-10-21T10:00:00Z", "1"}, // creates the row
			{310, "2026-10-22T11:00:00Z", "2026-10-21T11:00:00Z", "2"}, // within 24 h
			{320, "2026-10-24T11:00:00Z", "2026-10-23T11:00:00Z", "1"}, // previous event too old: restart
		}
		for _, s := range steps {
			if err := w.RecordNaiveSkew("SKEW", s.delta, s.now, s.windowStart); err != nil {
				t.Fatal(err)
			}
			checkCols(t, s.now, observerRow(t, b, "SKEW"), map[string]string{
				"clock_skew_count_24h": s.wantCount, "clock_last_naive_at": s.now, "clock_skew_seconds": fmtAny(s.delta)})
		}
	})
}

func TestCopyObserversKeepsRowidsAsIdx(t *testing.T) {
	bothBackends(t, observersSQLiteDDL, observerstore.PostgresDDL+observersRefsPostgresDDL, func(t *testing.T, lite, pg backend) {
		w, err := observerstore.NewWriter(lite.db, lite.d)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		for _, id := range []string{"A", "B", "C", "D"} {
			w.Upsert(id, id+"-name", "TUL", "2026-10-22T10:00:00Z", "2026-10-22T12:00:00Z", observerstore.Meta{NoiseFloor: -101.25, CanRelay: 0})
		}
		// A gap: rowid 2 goes, so the copy must keep 1, 3, 4, not renumber.
		lite.db.Exec(`DELETE FROM observers WHERE id = 'B'`)
		want := map[string]int64{}
		for _, id := range []string{"A", "C", "D"} {
			k, err := w.Key(id)
			if err != nil {
				t.Fatal(err)
			}
			want[id] = k
		}
		n, err := observerstore.CopyToPostgres(lite.db, pg.db)
		if err != nil || n != 3 {
			t.Fatalf("copied %d, %v; want 3", n, err)
		}
		pw, err := observerstore.NewWriter(pg.db, pg.d)
		if err != nil {
			t.Fatal(err)
		}
		defer pw.Close()
		got := map[string]int64{}
		for id := range want {
			k, err := pw.Key(id)
			if err != nil {
				t.Fatal(err)
			}
			got[id] = k
		}
		if !reflect.DeepEqual(got, want) || want["C"] != 3 {
			t.Fatalf("keys after copy: %v, want %v (with the gap kept)", got, want)
		}
		for id := range want {
			if a, p := observerRow(t, lite, id), observerRow(t, pg, id); !reflect.DeepEqual(a, p) {
				t.Fatalf("%s differs:\nsqlite   %v\npostgres %v", id, a, p)
			}
		}
		// A new observer continues after the highest copied key.
		pw.Upsert("E", "E", "TUL", "2026-10-22T10:00:00Z", "2026-10-22T12:00:00Z", observerstore.Meta{})
		if k, _ := pw.Key("E"); k != 5 {
			t.Fatalf("first key after copy = %d, want 5", k)
		}
	})
}
