// Package clientrx owns every SQL statement against the mobile-client tables
// (client_receptions, client_observers, client_rf_samples,
// client_rx_observations) (see docs/postgres-migration.md).
//
// A roaming companion reports where it directly heard nodes; those receptions
// feed the coverage map and the leaderboard, and its self-reported name lands
// in client_observers. Reads are for cmd/server, which opens the analyzer DB
// read-only; writes are for cmd/ingestor (#1283).
package clientrx

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Reception is one coverage row: a node the companion heard directly, where.
type Reception struct {
	RxPubkey    string
	HeardKey    string
	HeardKeyLen int
	RSSI        *int
	SNR         *float64
	Lat         float64
	Lon         float64
	PosAccM     *float64
	RxAt        string
	IngestedAt  string
	Src         string
}

// BBox bounds a map query. Field order matches cmd/server's bbox so it
// converts directly.
type BBox struct{ MinLat, MinLon, MaxLat, MaxLon float64 }

// CoverageRow is a reception as the coverage layer reads it.
type CoverageRow struct {
	Lat, Lon float64
	SNR      *float64
	RSSI     *int
	HeardKey string // directly-heard node key (2-3 byte prefix or full pubkey), lowercase
	RxAt     string // reception time (RFC3339); used to pick the latest SNR per node
}

// LeaderRow is one reception in the leaderboard scan, with the companion's
// best name: its advertised node name, else its self-reported one, else "".
type LeaderRow struct {
	RxPubkey string
	Name     string
	Lat, Lon float64
	HeardKey string
}

// Reader runs the server's read-only queries. It holds no state of its own.
type Reader struct {
	db *sql.DB
}

func NewReader(db *sql.DB) *Reader { return &Reader{db: db} }

// placeholders returns "?,?,…" with n placeholders (n >= 1).
func placeholders(n int) string {
	if n <= 1 {
		return "?"
	}
	return strings.Repeat("?,", n-1) + "?"
}

// Filter selects receptions for the coverage layer. HeardKeys, when set,
// keeps rows whose heard_key is one of them; Rx keeps one companion; RxIn,
// when non-nil, keeps only those companions (an empty non-nil RxIn matches
// nothing); Since keeps rx_at >= Since. The bbox always applies.
type Filter struct {
	BBox      BBox
	HeardKeys []string
	Rx        string
	RxIn      []string
	Since     string
}

// rxWhere adds f's companion conditions (Rx, RxIn) on rx_pubkey. Callers
// return early on an empty non-nil RxIn.
func (f Filter) rxWhere(where []string, args []interface{}) ([]string, []interface{}) {
	if f.Rx != "" {
		where = append(where, "rx_pubkey = ?")
		args = append(args, f.Rx)
	}
	if len(f.RxIn) > 0 {
		where = append(where, "rx_pubkey IN ("+placeholders(len(f.RxIn))+")")
		for _, pk := range f.RxIn {
			args = append(args, pk)
		}
	}
	return where, args
}

// Coverage returns the receptions matching f. heard_key is matched with a
// sargable IN-list so the (heard_key, …) composite index is used (#5).
func (r *Reader) Coverage(f Filter) ([]CoverageRow, error) {
	if f.RxIn != nil && len(f.RxIn) == 0 {
		return nil, nil
	}
	where := []string{"lat BETWEEN ? AND ?", "lon BETWEEN ? AND ?"}
	args := []interface{}{f.BBox.MinLat, f.BBox.MaxLat, f.BBox.MinLon, f.BBox.MaxLon}
	if len(f.HeardKeys) > 0 {
		where = append(where, "heard_key IN ("+placeholders(len(f.HeardKeys))+")")
		for _, k := range f.HeardKeys {
			args = append(args, k)
		}
	}
	where, args = f.rxWhere(where, args)
	if f.Since != "" {
		where = append(where, "rx_at >= ?")
		args = append(args, f.Since)
	}
	rows, err := r.db.Query("SELECT lat, lon, snr, rssi, heard_key, rx_at FROM client_receptions WHERE "+strings.Join(where, " AND "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CoverageRow{}
	for rows.Next() {
		var lat, lon float64
		var snr sql.NullFloat64
		var rssi sql.NullInt64
		var heardKey, rxAt sql.NullString
		if err := rows.Scan(&lat, &lon, &snr, &rssi, &heardKey, &rxAt); err != nil {
			return nil, err
		}
		cr := CoverageRow{Lat: lat, Lon: lon, HeardKey: strings.ToLower(heardKey.String), RxAt: rxAt.String}
		if snr.Valid {
			v := snr.Float64
			cr.SNR = &v
		}
		if rssi.Valid {
			v := int(rssi.Int64)
			cr.RSSI = &v
		}
		out = append(out, cr)
	}
	return out, rows.Err()
}

// Stats returns how many receptions at or after since ("" for all) match
// heardKeys and from how many distinct companions.
func (r *Reader) Stats(heardKeys []string, since string) (count, clients int, err error) {
	args := make([]interface{}, 0, len(heardKeys)+1)
	for _, k := range heardKeys {
		args = append(args, k)
	}
	args = append(args, since)
	err = r.db.QueryRow(`
		SELECT COUNT(*), COUNT(DISTINCT rx_pubkey) FROM client_receptions
		WHERE heard_key IN (`+placeholders(len(heardKeys))+`) AND rx_at >= ?`, args...).Scan(&count, &clients)
	return count, clients, err
}

// ForEachLeaderRow streams receptions at or after since, newest first, at
// most limit of them, to fn. fn returning an error stops the scan and the
// error is returned; checking ctx is fn's job (the scan can be 500k rows).
func (r *Reader) ForEachLeaderRow(ctx context.Context, since string, limit int, fn func(LeaderRow) error) error {
	rows, err := r.db.QueryContext(ctx, `
		SELECT cr.rx_pubkey, COALESCE(NULLIF(n.name,''), NULLIF(co.name,''), ''),
		       cr.lat, cr.lon, cr.heard_key
		FROM client_receptions cr
		LEFT JOIN nodes n ON n.public_key = cr.rx_pubkey
		LEFT JOIN client_observers co ON co.pubkey = cr.rx_pubkey
		WHERE cr.rx_at >= ?
		ORDER BY cr.rx_at DESC
		LIMIT ?`, since, limit)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var lr LeaderRow
		if err := rows.Scan(&lr.RxPubkey, &lr.Name, &lr.Lat, &lr.Lon, &lr.HeardKey); err != nil {
			return err
		}
		if err := fn(lr); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Writer runs the ingestor's writes. Only cmd/ingestor builds one (#1283).
type Writer struct {
	db *sql.DB
}

func NewWriter(db *sql.DB) *Writer { return &Writer{db: db} }

// UpsertObserver records or refreshes a companion's self-reported name.
func (w *Writer) UpsertObserver(pubkey, name, lastSeen string) error {
	_, err := w.db.Exec(`
		INSERT INTO client_observers (pubkey, name, last_seen) VALUES (?,?,?)
		ON CONFLICT(pubkey) DO UPDATE SET name = excluded.name, last_seen = excluded.last_seen`,
		pubkey, name, lastSeen)
	return err
}

// InsertReception stores one coverage row. Idempotent on
// (rx_pubkey, heard_key, rx_at); inserted is false when the row existed.
func (w *Writer) InsertReception(rc *Reception) (inserted bool, err error) {
	res, err := w.db.Exec(`
		INSERT INTO client_receptions
			(rx_pubkey, heard_key, heard_keylen, rssi, snr, lat, lon, pos_acc_m, rx_at, ingested_at, src)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(rx_pubkey, heard_key, rx_at) DO NOTHING`,
		rc.RxPubkey, rc.HeardKey, rc.HeardKeyLen, rc.RSSI, rc.SNR, rc.Lat, rc.Lon, rc.PosAccM, rc.RxAt, rc.IngestedAt, rc.Src)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// PruneReceptions deletes receptions with rx_at before cutoff, and companion
// names not refreshed since, inside the caller's transaction. Returns the
// number of receptions deleted.
func (w *Writer) PruneReceptions(tx *sql.Tx, cutoff string) (int64, error) {
	res, err := tx.Exec(`DELETE FROM client_receptions WHERE rx_at < ?`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("prune client_receptions: %w", err)
	}
	n, _ := res.RowsAffected()
	if _, err := tx.Exec(`DELETE FROM client_observers WHERE last_seen < ?`, cutoff); err != nil {
		return n, fmt.Errorf("prune client_observers: %w", err)
	}
	return n, nil
}
