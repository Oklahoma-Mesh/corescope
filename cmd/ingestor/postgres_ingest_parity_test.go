package main

// Postgres ingest parity: the newest observations of a real analyzer database
// are replayed as MQTT packet messages, in their original order, into a fresh
// SQLite store and a fresh Postgres store side by side, and every table the
// two end up with must match. Skipped unless CORESCOPE_REHEARSAL_DB names a
// SQLite analyzer DB and CORESCOPE_TEST_PG_DSN a Postgres database the test
// may create schemas in (URL form).
//
//	CORESCOPE_REHEARSAL_DB=/path/meshcore.db CORESCOPE_TEST_PG_DSN=postgres://... \
//	  go test -run PostgresIngestParity -v .

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/meshcore-analyzer/pgconn"
)

// replayCount is how many of the newest observations are replayed by
// default, about two minutes; CORESCOPE_REPLAY_COUNT changes it (20000 takes
// about seven).
func replayCount() int {
	if n, err := strconv.Atoi(os.Getenv("CORESCOPE_REPLAY_COUNT")); err == nil && n > 0 {
		return n
	}
	return 5000
}

// clockColumns hold server time (time.Now): packets are stamped with ingest
// time, not envelope time (#1370), and observers, nodes and edges carry it
// on. The two stores take each message a moment apart, so these compare
// within clockSlack.
var clockColumns = map[string]bool{
	"transmissions.first_seen":        true,
	"transmissions.last_seen":         true,
	"transmissions.created_at":        true,
	"observations.timestamp":          true,
	"nodes.last_seen":                 true,
	"nodes.first_seen":                true,
	"observers.last_seen":             true,
	"observers.first_seen":            true,
	"observers.last_packet_at":        true,
	"observer_metrics.timestamp":      true,
	"neighbor_edges.last_seen":        true,
	"scope_match_totals.since_unix":   true,
	"scope_match_totals.updated_unix": true,
}

const clockSlack = 2 * time.Second

// gapColumns are ids drawn from a sequence that a conflicting upsert consumes
// on Postgres and not on SQLite (see the txstore findings), so only their
// order is compared, which ORDER BY already aligns.
var gapColumns = map[string]bool{
	"observations.id": true,
}

// sameMoment reports whether two stored clock values (Unix seconds or RFC
// 3339 text, or both NULL) are within clockSlack of each other.
func sameMoment(a, b string) bool {
	if a == b {
		return true
	}
	ta, errA := parseMoment(a)
	tb, errB := parseMoment(b)
	if errA != nil || errB != nil {
		return false
	}
	d := ta.Sub(tb)
	return d <= clockSlack && d >= -clockSlack
}

func parseMoment(v string) (time.Time, error) {
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.Unix(n, 0), nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02 15:04:05", v) // SQLite's datetime('now')
}

// observerStatuses builds one status message per observer of the source
// database, from its stored metadata and latest metrics.
func observerStatuses(t *testing.T, src *sql.DB) []*mockMessage {
	t.Helper()
	rows, err := src.Query(`
		SELECT o.id, COALESCE(o.iata, ''), COALESCE(o.name, ''), COALESCE(o.model, ''), COALESCE(o.firmware, ''),
			COALESCE(o.client_version, ''), COALESCE(o.radio, ''), o.battery_mv, o.uptime_secs, o.noise_floor,
			m.tx_air_secs, m.rx_air_secs, m.recv_errors, m.packets_sent, m.packets_recv
		FROM observers o
		LEFT JOIN observer_metrics m ON m.observer_id = o.id
			AND m.timestamp = (SELECT MAX(timestamp) FROM observer_metrics WHERE observer_id = o.id)
		ORDER BY o.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []*mockMessage
	for rows.Next() {
		var id, iata, name, model, firmware, client, radio string
		var battery, uptime, txAir, rxAir, recvErr, sent, recv sql.NullInt64
		var noise sql.NullFloat64
		if err := rows.Scan(&id, &iata, &name, &model, &firmware, &client, &radio, &battery, &uptime, &noise,
			&txAir, &rxAir, &recvErr, &sent, &recv); err != nil {
			t.Fatal(err)
		}
		stats := map[string]interface{}{}
		for k, v := range map[string]sql.NullInt64{"battery_mv": battery, "uptime_secs": uptime, "tx_air_secs": txAir,
			"rx_air_secs": rxAir, "recv_errors": recvErr, "packets_sent": sent, "packets_recv": recv} {
			if v.Valid {
				stats[k] = v.Int64
			}
		}
		if noise.Valid {
			stats["noise_floor"] = noise.Float64
		}
		body, _ := json.Marshal(map[string]interface{}{"origin": name, "model": model, "firmware": firmware,
			"clientVersion": client, "radio": radio, "stats": stats})
		if iata == "" {
			iata = "XXX"
		}
		out = append(out, &mockMessage{topic: "meshcore/" + iata + "/" + id + "/status", payload: body})
	}
	return out
}

// observerIDs maps each store's observer key (rowid on SQLite, idx on
// Postgres, D9) to the observer's id. The keys themselves differ: an upsert
// consumes an identity value on Postgres even when it updates.
func observerIDs(t *testing.T, s *Store) map[string]string {
	t.Helper()
	rows, err := s.db.Query(`SELECT ` + s.dialect.ObserverKey("observers") + `, id FROM observers`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	m := map[string]string{"NULL": "NULL"}
	for rows.Next() {
		var k, id string
		if err := rows.Scan(&k, &id); err != nil {
			t.Fatal(err)
		}
		m[k] = id
	}
	return m
}

func openPostgresParityStore(t *testing.T, dsn string) *Store {
	t.Helper()
	admin, err := pgconn.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("ingest_%d", rand.Int63())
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
	s, err := OpenPostgresStore(u.String(), filepath.Join(t.TempDir(), "meshcore.db"), 300)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestPostgresIngestParity(t *testing.T) {
	path, dsn := os.Getenv("CORESCOPE_REHEARSAL_DB"), os.Getenv("CORESCOPE_TEST_PG_DSN")
	if path == "" || dsn == "" {
		t.Skip("CORESCOPE_REHEARSAL_DB and CORESCOPE_TEST_PG_DSN not both set")
	}
	src, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	lite := newTestStore(t)
	pg := openPostgresParityStore(t, dsn)

	rows, err := src.Query(`
		SELECT COALESCE(o.raw_hex, t.raw_hex), o.snr, o.rssi, o.score, o.direction, o.timestamp, obs.id, COALESCE(obs.iata, '')
		FROM observations o
		JOIN transmissions t ON t.id = o.transmission_id
		JOIN observers obs ON obs.rowid = o.observer_idx
		WHERE o.id > (SELECT MAX(id) FROM observations) - ?
		ORDER BY o.id`, replayCount())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	source := MQTTSource{Name: "parity"}
	statuses := observerStatuses(t, src)
	sendStatuses := func() {
		for _, msg := range statuses {
			handleMessage(lite, "parity", source, msg, nil, nil, cfg)
			handleMessage(pg, "parity", source, msg, nil, nil, cfg)
		}
	}
	sendStatuses()
	replayed := 0
	for rows.Next() {
		if replayed > 0 && replayed%1000 == 0 {
			sendStatuses() // as observers report every few minutes
		}
		var raw, direction, observer, iata sql.NullString
		var snr, rssi, score sql.NullFloat64
		var ts int64
		if err := rows.Scan(&raw, &snr, &rssi, &score, &direction, &ts, &observer, &iata); err != nil {
			t.Fatal(err)
		}
		payload := map[string]interface{}{
			"raw":       raw.String,
			"timestamp": time.Unix(ts, 0).UTC().Format(time.RFC3339),
		}
		if snr.Valid {
			payload["SNR"] = snr.Float64
		}
		if rssi.Valid {
			payload["RSSI"] = rssi.Float64
		}
		if score.Valid {
			payload["score"] = score.Float64
		}
		if direction.Valid {
			payload["direction"] = direction.String
		}
		body, _ := json.Marshal(payload)
		region := iata.String
		if region == "" {
			region = "XXX"
		}
		msg := &mockMessage{topic: "meshcore/" + region + "/" + observer.String + "/packets", payload: body}
		// Interleaved, so wall-clock values on the two sides stay close.
		handleMessage(lite, "parity", source, msg, nil, nil, cfg)
		handleMessage(pg, "parity", source, msg, nil, nil, cfg)
		replayed++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()

	// The neighbour graph is built from what was ingested.
	for _, s := range []*Store{lite, pg} {
		if _, err := s.buildAndPersistNeighborEdges(nil); err != nil {
			t.Fatal(err)
		}
	}

	tables := []string{"transmissions", "observations", "nodes", "inactive_nodes", "observers", "observer_metrics",
		"dropped_packets", "advert_route_evidence", "neighbor_edges", "tx_rewrite_feed", "scope_match_totals"}
	for _, table := range tables {
		cols := columnNames(t, lite.db, table)
		a := tableStrings(t, lite.db, table, cols)
		b := tableStrings(t, pg.db, table, cols)
		if len(a) != len(b) {
			t.Errorf("%s: %d rows on SQLite, %d on Postgres", table, len(a), len(b))
			continue
		}
		diffs := map[string]int{}
		var example string
		liteObs, pgObs := observerIDs(t, lite), observerIDs(t, pg)
		for i := range a {
			for j, col := range cols {
				key := table + "." + col
				va, vb := a[i][j], b[i][j]
				if key == "observations.observer_idx" {
					va, vb = liteObs[va], pgObs[vb]
				}
				switch {
				case gapColumns[key]:
					continue
				case clockColumns[key] && sameMoment(va, vb):
					continue
				}
				if va != vb {
					diffs[col]++
					if example == "" {
						example = fmt.Sprintf("row %d %s: sqlite %q postgres %q", i, col, a[i][j], b[i][j])
					}
				}
			}
		}
		if len(diffs) > 0 {
			t.Errorf("%s: %d rows, differing columns %v; first: %s", table, len(a), diffs, example)
			continue
		}
		t.Logf("%-22s %6d rows identical", table, len(a))
	}
	t.Logf("replayed %d observations into both stores", replayed)
}

// columnNames returns table's columns as SQLite has them.
func columnNames(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT * FROM ` + table + ` LIMIT 0`)
	if err != nil {
		t.Fatalf("%s: %v", table, err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	return cols
}

// tableStrings returns every row of table as strings, the given columns in
// that order, ordered by the first two (each table's key comes first).
func tableStrings(t *testing.T, db *sql.DB, table string, cols []string) [][]string {
	t.Helper()
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = `"` + c + `"`
	}
	rows, err := db.Query(`SELECT ` + strings.Join(quoted, ", ") + ` FROM ` + table + ` ORDER BY 1, 2`)
	if err != nil {
		t.Fatalf("%s: %v", table, err)
	}
	defer rows.Close()
	var out [][]string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]interface{}, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := make([]string, len(cols))
		for i, v := range vals {
			row[i] = "NULL"
			if v.Valid {
				row[i] = v.String
			}
		}
		out = append(out, row)
	}
	return out
}
