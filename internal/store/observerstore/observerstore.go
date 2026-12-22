// Package observerstore owns the ingestor's SQL against observers (see
// docs/postgres-migration.md, D9).
//
// An observer is a station that reports the packets it hears. Observations
// point at their observer by an integer key, the identity column idx (D9).
// Key returns it; joins match observations.observer_idx to observers.idx.
//
// The server's observer reads are plain (counts, id lists, IATA filters) and
// stay at their call sites (D17); only cmd/ingestor writes (#1283).
package observerstore

import (
	"database/sql"
)

// Meta is an observer's self-reported metadata. Each field is nil when not
// reported (and then leaves the stored value alone) or the value to store.
type Meta struct {
	Model, Firmware, ClientVersion, Radio interface{}
	BatteryMv, UptimeSecs, NoiseFloor     interface{}
	// CanRelay is the reported relay capability (0/1). A report also sets
	// can_relay_seen, which records that the capability is known.
	CanRelay interface{}
}

// relayIsNull tests the reported relay flag (a placeholder) for NULL. A bare
// "? IS NULL" cannot be typed by Postgres ("could not determine data type of
// parameter"), so it is cast.
const relayIsNull = "CAST(? AS INTEGER) IS NULL"

// Execer runs one statement. The ingestor passes its instrumented exec so
// writer-lock timing still shows up on /api/perf (#1340); *sql.DB and *sql.Tx
// are Execers too.
type Execer interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}

// ExecFunc adapts a function to Execer.
type ExecFunc func(query string, args ...interface{}) (sql.Result, error)

func (f ExecFunc) Exec(query string, args ...interface{}) (sql.Result, error) {
	return f(query, args...)
}

// Writer runs the observer writes. Only cmd/ingestor builds one (#1283).
type Writer struct {
	db                 *sql.DB
	upsert, key, touch *sql.Stmt
}

// NewWriter prepares the statements the ingest path runs per message.
func NewWriter(db *sql.DB) (*Writer, error) {
	w := &Writer{db: db}
	// See nodestore: no LEAST/GREATEST argument here can be NULL.
	minmax := func(col string) string {
		return "GREATEST(LEAST(COALESCE(observers." + col + ", ''), ?), ?)"
	}
	var err error
	prep := func(q string) *sql.Stmt {
		if err != nil {
			return nil
		}
		var st *sql.Stmt
		st, err = db.Prepare(q)
		return st
	}
	w.upsert = prep(`
		INSERT INTO observers (id, name, iata, last_seen, first_seen, packet_count, model, firmware, client_version, radio, battery_mv, uptime_secs, noise_floor, can_relay, can_relay_seen)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(?, 1), CASE WHEN ` + relayIsNull + ` THEN 0 ELSE 1 END)
		ON CONFLICT(id) DO UPDATE SET
			name = COALESCE(?, observers.name),
			iata = COALESCE(?, observers.iata),
			last_seen = ` + minmax("last_seen") + `,
			packet_count = observers.packet_count + ?,
			model = COALESCE(?, observers.model),
			firmware = COALESCE(?, observers.firmware),
			client_version = COALESCE(?, observers.client_version),
			radio = COALESCE(?, observers.radio),
			battery_mv = COALESCE(?, observers.battery_mv),
			uptime_secs = COALESCE(?, observers.uptime_secs),
			noise_floor = COALESCE(?, observers.noise_floor),
			can_relay = COALESCE(?, observers.can_relay),
			can_relay_seen = CASE WHEN ` + relayIsNull + ` THEN observers.can_relay_seen ELSE 1 END`)
	w.key = prep("SELECT observers.idx FROM observers WHERE id = ?")
	w.touch = prep(`
		UPDATE observers SET
			last_seen      = ` + minmax("last_seen") + `,
			last_packet_at = ` + minmax("last_packet_at") + `
		WHERE observers.idx = ?`)
	if err != nil {
		w.Close()
		return nil, err
	}
	return w, nil
}

// Close releases the prepared statements.
func (w *Writer) Close() error {
	for _, st := range []*sql.Stmt{w.upsert, w.key, w.touch} {
		if st != nil {
			st.Close()
		}
	}
	return nil
}

// Upsert inserts an observer or refreshes it from a live message: non-nil
// name, IATA and metadata replace the stored values, packet_count goes up by
// packets (1 for a packet, 0 for a status message, which is a sign of life
// and not a packet), and last_seen moves to max(min(stored, ingestNow), lastSeen).
func (w *Writer) Upsert(id, name, iata, lastSeen, ingestNow string, packets int, m Meta) error {
	_, err := w.upsert.Exec(
		id, name, iata, lastSeen, lastSeen, packets, m.Model, m.Firmware, m.ClientVersion, m.Radio, m.BatteryMv, m.UptimeSecs, m.NoiseFloor, m.CanRelay, m.CanRelay,
		name, iata, ingestNow, lastSeen, packets, m.Model, m.Firmware, m.ClientVersion, m.Radio, m.BatteryMv, m.UptimeSecs, m.NoiseFloor, m.CanRelay, m.CanRelay,
	)
	return err
}

// UpdateRetained applies a retained status message's metadata to an existing
// observer only: no insert, no last_seen, no packet_count, no reactivation.
func (w *Writer) UpdateRetained(id, name, iata string, m Meta) error {
	_, err := w.db.Exec(`
		UPDATE observers SET
			name = COALESCE(?, name),
			iata = COALESCE(?, iata),
			model = COALESCE(?, model),
			firmware = COALESCE(?, firmware),
			client_version = COALESCE(?, client_version),
			radio = COALESCE(?, radio),
			battery_mv = COALESCE(?, battery_mv),
			uptime_secs = COALESCE(?, uptime_secs),
			noise_floor = COALESCE(?, noise_floor),
			can_relay = COALESCE(?, can_relay),
			can_relay_seen = CASE WHEN `+relayIsNull+` THEN can_relay_seen ELSE 1 END
		WHERE id = ?`,
		name, iata, m.Model, m.Firmware, m.ClientVersion, m.Radio,
		m.BatteryMv, m.UptimeSecs, m.NoiseFloor, m.CanRelay, m.CanRelay, id)
	return err
}

// Reactivate clears the inactive flag on an observer heard live again.
func (w *Writer) Reactivate(id string) error {
	_, err := w.db.Exec(`UPDATE observers SET inactive = 0 WHERE id = ? AND inactive = 1`, id)
	return err
}

// Key returns the integer key observations store for this observer (D9).
func (w *Writer) Key(id string) (int64, error) {
	var k int64
	err := w.key.QueryRow(id).Scan(&k)
	return k, err
}

// Touch moves an observer's last_seen and last_packet_at forward to
// ingestNow, clamping any future value already stored.
func (w *Writer) Touch(key int64, ingestNow string) error {
	_, err := w.touch.Exec(ingestNow, ingestNow, ingestNow, ingestNow, key)
	return err
}

// MarkStaleInactive flags observers not seen since cutoff as inactive and,
// if any were flagged, deletes the metrics of every inactive observer.
// Returns the observers flagged.
func (w *Writer) MarkStaleInactive(ex Execer, cutoff string) (int64, error) {
	res, err := ex.Exec(`UPDATE observers SET inactive = 1 WHERE last_seen < ? AND (inactive IS NULL OR inactive = 0)`, cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		_, _ = ex.Exec(`DELETE FROM observer_metrics WHERE observer_id IN (SELECT id FROM observers WHERE inactive = 1)`)
	}
	return n, nil
}

// Purge deletes inactive observers not seen since cutoff that nothing refers
// to any more: no observation, metric or dropped packet. Returns the rows
// deleted.
func (w *Writer) Purge(ex Execer, cutoff string) (int64, error) {
	res, err := ex.Exec(`
		DELETE FROM observers
		WHERE inactive = 1
		  AND last_seen < ?
		  AND NOT EXISTS (SELECT 1 FROM observations o WHERE o.observer_idx = observers.idx)
		  AND NOT EXISTS (SELECT 1 FROM observer_metrics m WHERE m.observer_id = observers.id)
		  AND NOT EXISTS (SELECT 1 FROM dropped_packets d WHERE d.observer_id = observers.id)`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RecordNaiveSkew stores an observer's latest clock skew (creating the row if
// needed) and counts such events since windowStart (the caller passes the
// start of the UTC day): the count restarts at 1 when the previous event is
// older than that.
func (w *Writer) RecordNaiveSkew(id string, deltaSec int64, now, windowStart string) error {
	_, err := w.db.Exec(`
		INSERT INTO observers (id, clock_skew_seconds, clock_skew_count_24h, clock_last_naive_at)
		VALUES (?, ?, 1, ?)
		ON CONFLICT(id) DO UPDATE SET
			clock_skew_seconds = excluded.clock_skew_seconds,
			clock_last_naive_at = excluded.clock_last_naive_at,
			clock_skew_count_24h = CASE
				WHEN observers.clock_last_naive_at IS NULL OR observers.clock_last_naive_at < ?
					THEN 1
				ELSE COALESCE(observers.clock_skew_count_24h, 0) + 1
			END`, id, deltaSec, now, windowStart)
	return err
}

// PostgresDDL creates observers with idx, the integer key observations refer
// to (D9).
const PostgresDDL = `
CREATE TABLE IF NOT EXISTS observers (
	id                   TEXT PRIMARY KEY,
	name                 TEXT,
	iata                 TEXT,
	last_seen            TEXT,
	first_seen           TEXT,
	packet_count         INTEGER DEFAULT 0,
	model                TEXT,
	firmware             TEXT,
	client_version       TEXT,
	radio                TEXT,
	battery_mv           INTEGER,
	uptime_secs          INTEGER,
	noise_floor          DOUBLE PRECISION,
	inactive             INTEGER DEFAULT 0,
	last_packet_at       TEXT DEFAULT NULL,
	clock_skew_seconds   INTEGER DEFAULT NULL,
	clock_skew_count_24h INTEGER DEFAULT 0,
	clock_last_naive_at  TEXT DEFAULT NULL,
	can_relay            INTEGER DEFAULT 1,
	can_relay_seen       INTEGER DEFAULT 0,
	idx                  BIGINT GENERATED BY DEFAULT AS IDENTITY UNIQUE NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_observers_last_seen ON observers (last_seen);
CREATE INDEX IF NOT EXISTS idx_observers_iata_norm ON observers (UPPER(TRIM(iata)));
` + radiosDDL + neighborReportsDDL

// radiosDDL holds the radio settings observers listened on over time (#1869):
// observer_radios has one row per stretch an observer (radio_id "" for its
// main radio, otherwise one radio of a multi-radio node) stayed on one
// canonical setting; observation_radios is the sparse per-packet rx_radio_id
// of multi-radio nodes, keyed by observation id.
const radiosDDL = `
CREATE TABLE IF NOT EXISTS observer_radios (
	id          BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	observer_id TEXT NOT NULL,
	radio_id    TEXT NOT NULL DEFAULT '',
	radio       TEXT NOT NULL,
	first_seen  TEXT NOT NULL,
	last_seen   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_observer_radios_obs ON observer_radios (observer_id, radio_id, first_seen);
CREATE TABLE IF NOT EXISTS observation_radios (
	observation_id BIGINT PRIMARY KEY,
	radio_id       TEXT NOT NULL
);
`

// neighborReportsDDL keeps each observer's latest /neighbors report
// (#2270, #2271), as the ingestor's sanitised copy.
const neighborReportsDDL = `
CREATE TABLE IF NOT EXISTS observer_neighbor_reports (
	observer_id        TEXT PRIMARY KEY,
	received_at        TEXT NOT NULL,
	reported_at        TEXT,
	neighbor_count     INTEGER NOT NULL,
	queried_neighbors  INTEGER,
	self_scopes        TEXT,
	self_default_scope TEXT,
	neighbors_json     TEXT NOT NULL
);
`
