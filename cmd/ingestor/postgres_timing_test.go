package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// TestPostgresIngestTiming replays the same production observations as
// MQTT messages into a SQLite store, then into a Postgres store, one after
// the other, and logs the rate of each (D11). It asserts nothing about
// speed: the numbers go into docs/postgres-migration.md. Needs
// CORESCOPE_REHEARSAL_DB, CORESCOPE_TEST_PG_DSN and CORESCOPE_TIMINGS=1.
func TestPostgresIngestTiming(t *testing.T) {
	path, dsn := os.Getenv("CORESCOPE_REHEARSAL_DB"), os.Getenv("CORESCOPE_TEST_PG_DSN")
	if os.Getenv("CORESCOPE_TIMINGS") == "" || path == "" || dsn == "" {
		t.Skip("CORESCOPE_TIMINGS, CORESCOPE_REHEARSAL_DB and CORESCOPE_TEST_PG_DSN not all set")
	}
	src, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	rows, err := src.Query(`
		SELECT COALESCE(o.raw_hex, t.raw_hex), o.snr, o.rssi, o.timestamp, obs.id, COALESCE(obs.iata, 'XXX')
		FROM observations o JOIN transmissions t ON t.id = o.transmission_id JOIN observers obs ON obs.rowid = o.observer_idx
		WHERE o.id > (SELECT MAX(id) FROM observations) - 5000 ORDER BY o.id`)
	if err != nil {
		t.Fatal(err)
	}
	var msgs []*mockMessage
	for rows.Next() {
		var raw, observer, iata string
		var snr, rssi sql.NullFloat64
		var ts int64
		if err := rows.Scan(&raw, &snr, &rssi, &ts, &observer, &iata); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]interface{}{"raw": raw, "SNR": snr.Float64, "RSSI": rssi.Float64,
			"timestamp": time.Unix(ts, 0).UTC().Format(time.RFC3339)})
		msgs = append(msgs, &mockMessage{topic: "meshcore/" + iata + "/" + observer + "/packets", payload: body})
	}
	rows.Close()
	for _, side := range []struct {
		name string
		open func() *Store
	}{
		{"sqlite", func() *Store { return newTestStore(t) }},
		{"postgres", func() *Store { return openPostgresParityStore(t, dsn) }},
	} {
		st := side.open()
		start := time.Now()
		for _, m := range msgs {
			handleMessage(st, "timing", MQTTSource{Name: "timing"}, m, nil, nil, &Config{})
		}
		el := time.Since(start)
		t.Logf("%-8s %d messages in %v: %.0f/s, %.2f ms each", side.name, len(msgs), el.Round(time.Millisecond),
			float64(len(msgs))/el.Seconds(), float64(el.Microseconds())/1000/float64(len(msgs)))
	}
}
