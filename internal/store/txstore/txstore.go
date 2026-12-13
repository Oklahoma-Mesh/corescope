// Package txstore owns the ingest path's SQL against transmissions and
// observations (see docs/postgres-migration.md, D10-D12), plus both tables'
// schema.
//
// A transmission is one packet, deduplicated by hash; an observation is one
// observer's reception of it, deduplicated per (transmission, observer,
// path). transmissions.first_seen is RFC 3339 TEXT; observations.timestamp
// and transmissions.last_seen are Unix seconds (D12). Only cmd/ingestor
// writes (#1283); the server's reads of these tables live with the server's
// queries (statements that differ only in placeholders stay put, D17).
package txstore

import (
	"database/sql"
)

// Tx is a new transmission. Empty ChannelHash, FromPubkey, Code1 and Code2
// store NULL, as does a nil ScopeName.
type Tx struct {
	RawHex, Hash, FirstSeen                string
	RouteType, PayloadType, PayloadVersion int
	DecodedJSON                            string
	ChannelHash, FromPubkey                string
	ScopeName                              *string
	LastSeen                               int64
	Code1, Code2                           string
}

// Obs is one observation of a transmission. Nil pointers store NULL, as do
// an empty RawHex and ResolvedPath; PathJSON is stored as given.
type Obs struct {
	TxID             int64
	ObserverIdx      *int64
	Direction        *string
	SNR, RSSI, Score *float64
	PathJSON         string
	Timestamp        int64
	RawHex           string
	ResolvedPath     string
}

// Writer runs the ingest path's statements. Only cmd/ingestor builds one.
type Writer struct {
	byHash, insertTx, firstSeen, bumpLastSeen, insertObs *sql.Stmt
}

// NewWriter prepares the statements run for every packet.
func NewWriter(db *sql.DB) (*Writer, error) {
	w := &Writer{}
	var err error
	prep := func(q string) *sql.Stmt {
		if err != nil {
			return nil
		}
		var st *sql.Stmt
		st, err = db.Prepare(q)
		return st
	}
	w.byHash = prep("SELECT id, first_seen FROM transmissions WHERE hash = ?")
	// D10: RETURNING replaces LastInsertId, which pgx does not implement.
	w.insertTx = prep(`
		INSERT INTO transmissions (raw_hex, hash, first_seen, route_type, payload_type, payload_version, decoded_json, channel_hash, scope_name, from_pubkey, last_seen, code1, code2)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`)
	w.firstSeen = prep("UPDATE transmissions SET first_seen = ? WHERE id = ?")
	w.bumpLastSeen = prep("UPDATE transmissions SET last_seen = ? WHERE id = ? AND last_seen < ?")
	// The conflict target is idx_observations_dedup's key. In DO UPDATE the
	// stored row's columns are qualified: bare, Postgres finds them ambiguous
	// with excluded's.
	w.insertObs = prep(`
		INSERT INTO observations (transmission_id, observer_idx, direction, snr, rssi, score, path_json, timestamp, raw_hex, resolved_path)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(` + ObservationDedupKey + `) DO UPDATE SET
			snr           = COALESCE(excluded.snr,           observations.snr),
			rssi          = COALESCE(excluded.rssi,          observations.rssi),
			score         = COALESCE(excluded.score,         observations.score),
			raw_hex       = COALESCE(excluded.raw_hex,       observations.raw_hex),
			resolved_path = COALESCE(excluded.resolved_path, observations.resolved_path)
		RETURNING id`)
	if err != nil {
		w.Close()
		return nil, err
	}
	return w, nil
}

// Close releases the prepared statements.
func (w *Writer) Close() error {
	for _, st := range []*sql.Stmt{w.byHash, w.insertTx, w.firstSeen, w.bumpLastSeen, w.insertObs} {
		if st != nil {
			st.Close()
		}
	}
	return nil
}

// Lookup returns the transmission with this hash, if there is one.
func (w *Writer) Lookup(hash string) (id int64, firstSeen string, found bool, err error) {
	err = w.byHash.QueryRow(hash).Scan(&id, &firstSeen)
	if err == sql.ErrNoRows {
		return 0, "", false, nil
	}
	return id, firstSeen, err == nil, err
}

// Insert stores a new transmission and returns its id.
func (w *Writer) Insert(t Tx) (int64, error) {
	var id int64
	err := w.insertTx.QueryRow(t.RawHex, t.Hash, t.FirstSeen, t.RouteType, t.PayloadType, t.PayloadVersion,
		t.DecodedJSON, nullIfEmpty(t.ChannelHash), t.ScopeName, nullIfEmpty(t.FromPubkey), t.LastSeen,
		nullIfEmpty(t.Code1), nullIfEmpty(t.Code2)).Scan(&id)
	return id, err
}

// SetFirstSeen moves a transmission's first_seen (the caller only moves it
// earlier).
func (w *Writer) SetFirstSeen(id int64, firstSeen string) error {
	_, err := w.firstSeen.Exec(firstSeen, id)
	return err
}

// BumpLastSeen moves a transmission's last_seen forward to epoch, never back.
func (w *Writer) BumpLastSeen(id, epoch int64) error {
	_, err := w.bumpLastSeen.Exec(epoch, id, epoch)
	return err
}

// InsertObservation stores an observation. A repeat of the same transmission,
// observer and path updates the stored row: snr, rssi, score, raw_hex and
// resolved_path take the repeat's values where it has them and keep the
// stored ones where it does not. Rows with a NULL observer never collide.
func (w *Writer) InsertObservation(o Obs) (int64, error) {
	var id int64
	err := w.insertObs.QueryRow(o.TxID, o.ObserverIdx, o.Direction, o.SNR, o.RSSI, o.Score,
		o.PathJSON, o.Timestamp, nullIfEmpty(o.RawHex), nullIfEmpty(o.ResolvedPath)).Scan(&id)
	return id, err
}

func nullIfEmpty(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// NotifyChannel is the channel inserts into transmissions and observations
// notify (PostgresDDL's triggers). The server listens on it to read new
// packets as soon as they are committed instead of on its next poll.
const NotifyChannel = "corescope_packets"

// ObservationDedupKey is the key of idx_observations_dedup and the conflict
// target of the observation upsert: one row per transmission, observer, path
// and direction (#2551). Only an explicit "tx" is an observer's own
// transmission; a missing or other direction is a reception. Upstream writes
// the last term as SQLite's (direction IS 'tx').
const ObservationDedupKey = `transmission_id, observer_idx, COALESCE(path_json, ''), (COALESCE(direction, '') = 'tx')`

// UpgradeDedupIndex replaces an idx_observations_dedup that predates the
// direction term (three key columns) with the current one, in one
// transaction, and reports whether it did. The old key is the stricter one,
// so every stored row fits the new index. The ingestor calls it before
// preparing the upsert, which needs the index its conflict target names.
func UpgradeDedupIndex(db *sql.DB) (bool, error) {
	var parts int
	err := db.QueryRow(`SELECT indnatts FROM pg_index WHERE indexrelid = to_regclass('idx_observations_dedup')`).Scan(&parts)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if parts != 3 {
		return false, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DROP INDEX idx_observations_dedup`); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`CREATE UNIQUE INDEX idx_observations_dedup ON observations (` + ObservationDedupKey + `)`); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// PostgresDDL creates transmissions and observations with their keys and
// indexes. created_at keeps the "YYYY-MM-DD HH:MM:SS" text form of migrated
// rows.
// The legacy packets_v view is not created: nothing reads it.
const PostgresDDL = txDDL + notifyDDL

// notifyDDL notifies NotifyChannel once per INSERT statement on either
// table; Postgres folds repeats within a transaction into one, so a burst
// costs one wakeup per commit. The payload is empty: listeners read what is
// new themselves.
const notifyDDL = `
CREATE OR REPLACE FUNCTION corescope_notify_packets() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	PERFORM pg_notify('` + NotifyChannel + `', '');
	RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER trg_transmissions_notify AFTER INSERT ON transmissions
	FOR EACH STATEMENT EXECUTE FUNCTION corescope_notify_packets();
CREATE OR REPLACE TRIGGER trg_observations_notify AFTER INSERT ON observations
	FOR EACH STATEMENT EXECUTE FUNCTION corescope_notify_packets();
`

const txDDL = `
CREATE TABLE IF NOT EXISTS transmissions (
	id              BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	raw_hex         TEXT NOT NULL,
	hash            TEXT NOT NULL UNIQUE,
	first_seen      TEXT NOT NULL,
	route_type      INTEGER,
	payload_type    INTEGER,
	payload_version INTEGER,
	decoded_json    TEXT,
	from_pubkey     TEXT,
	last_seen       BIGINT NOT NULL DEFAULT 0,
	created_at      TEXT DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS'),
	channel_hash    TEXT DEFAULT NULL,
	scope_name      TEXT DEFAULT NULL,
	code1           TEXT DEFAULT NULL,
	code2           TEXT DEFAULT NULL
);
CREATE INDEX IF NOT EXISTS idx_transmissions_hash ON transmissions (hash);
CREATE INDEX IF NOT EXISTS idx_transmissions_first_seen ON transmissions (first_seen);
CREATE INDEX IF NOT EXISTS idx_transmissions_payload_type ON transmissions (payload_type);
CREATE INDEX IF NOT EXISTS idx_tx_channel_hash ON transmissions (channel_hash) WHERE payload_type = 5;
CREATE INDEX IF NOT EXISTS idx_transmissions_from_pubkey ON transmissions (from_pubkey);
CREATE INDEX IF NOT EXISTS idx_tx_scope_name ON transmissions (scope_name) WHERE scope_name IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_tx_code1 ON transmissions (code1) WHERE code1 IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_transmissions_channel_hash_payload ON transmissions (channel_hash, payload_type, first_seen);
CREATE INDEX IF NOT EXISTS idx_tx_last_seen_zero ON transmissions (id) WHERE last_seen = 0;

CREATE TABLE IF NOT EXISTS observations (
	id              BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	transmission_id BIGINT NOT NULL REFERENCES transmissions (id),
	observer_idx    BIGINT,
	direction       TEXT,
	snr             DOUBLE PRECISION,
	rssi            DOUBLE PRECISION,
	score           INTEGER,
	path_json       TEXT,
	"timestamp"     BIGINT NOT NULL,
	resolved_path   TEXT,
	raw_hex         TEXT
);
CREATE INDEX IF NOT EXISTS idx_observations_transmission_id ON observations (transmission_id);
CREATE INDEX IF NOT EXISTS idx_observations_observer_idx ON observations (observer_idx);
CREATE INDEX IF NOT EXISTS idx_observations_timestamp ON observations ("timestamp");
CREATE UNIQUE INDEX IF NOT EXISTS idx_observations_dedup ON observations (` + ObservationDedupKey + `);
CREATE INDEX IF NOT EXISTS idx_observations_tx_ts ON observations (transmission_id, "timestamp");
CREATE INDEX IF NOT EXISTS idx_observations_observer_idx_timestamp ON observations (observer_idx, "timestamp");
`
