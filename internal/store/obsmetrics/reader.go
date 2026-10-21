// Package obsmetrics owns every SQL statement against the observer_metrics
// table, for both SQLite and Postgres (see docs/postgres-migration.md).
//
// The read side (Reader) is for cmd/server, which opens the analyzer DB
// read-only; the write side (Writer) is for cmd/ingestor, which owns every
// write (#1283). Keeping them as separate types keeps that split visible.
//
// Timestamps stay ISO-8601 TEXT on both databases, exactly as the ingestor
// writes them (time.RFC3339, UTC). Range filters compare them as strings,
// which orders correctly for that format, so no query changes meaning.
package obsmetrics

import (
	"database/sql"
	"strings"

	"github.com/meshcore-analyzer/store/dialect"
)

// Reader runs the read-only observer_metrics queries. It holds no state of its
// own, so building one per call is free.
type Reader struct {
	db *sql.DB
	d  dialect.Dialect
}

func NewReader(db *sql.DB, d dialect.Dialect) *Reader { return &Reader{db: db, d: d} }

// Sample is one observer_metrics row. Counters are cumulative as reported by
// the observer; callers compute deltas.
type Sample struct {
	Timestamp   string
	NoiseFloor  *float64
	TxAirSecs   *int
	RxAirSecs   *int
	RecvErrors  *int
	BatteryMv   *int
	PacketsSent *int
	PacketsRecv *int
}

const sampleCols = "noise_floor, tx_air_secs, rx_air_secs, recv_errors, battery_mv, packets_sent, packets_recv"

// Series returns an observer's samples between since and until (either may be
// empty), oldest first. resolution "1h" or "1d" keeps the LAST sample of each
// bucket rather than the MAX: if a device reboots mid-bucket, the last sample
// is the post-reboot baseline, not the pre-reboot high-water mark. Anything
// else returns raw samples.
func (r *Reader) Series(observerID, since, until, resolution string) ([]Sample, error) {
	args := []interface{}{observerID}
	where := "observer_id = ?"
	if since != "" {
		where += " AND timestamp >= ?"
		args = append(args, since)
	}
	if until != "" {
		where += " AND timestamp <= ?"
		args = append(args, until)
	}

	var q string
	switch resolution {
	case "1h", "1d":
		b := r.d.TimeBucket(`"timestamp"`, resolution == "1d")
		q = `SELECT ts, ` + sampleCols + ` FROM (
				SELECT ` + b + ` AS ts, ` + sampleCols + `,
					ROW_NUMBER() OVER (PARTITION BY observer_id, ` + b + ` ORDER BY timestamp DESC) AS rn
				FROM observer_metrics WHERE ` + where + `
			) bucketed WHERE rn = 1 ORDER BY ts ASC`
	default:
		q = `SELECT timestamp, ` + sampleCols + ` FROM observer_metrics WHERE ` + where + ` ORDER BY timestamp ASC`
	}

	rows, err := r.db.Query(r.d.Rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Sample
	for rows.Next() {
		var s Sample
		if err := rows.Scan(&s.Timestamp, &s.NoiseFloor, &s.TxAirSecs, &s.RxAirSecs, &s.RecvErrors, &s.BatteryMv, &s.PacketsSent, &s.PacketsRecv); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SummaryRow is one observer's fleet-summary line over a window.
type SummaryRow struct {
	ObserverID    string
	ObserverName  *string
	IATA          string
	CurrentNF     *float64
	AvgNF         *float64
	MaxNF         *float64
	CurrentBattMv *int
	SampleCount   int
}

// Summary returns per-observer aggregates for samples at or after since,
// highest max noise floor first (observers with no noise floor last). Latest
// values come from a ROW_NUMBER CTE in the same pass, not correlated
// subqueries.
//
// The non-aggregated columns are all listed in GROUP BY: SQLite accepted them
// bare, Postgres rejects that. Each is functionally dependent on observer_id
// (one observers row, one rn = 1 row), so the grouping is unchanged.
func (r *Reader) Summary(since string) ([]SummaryRow, error) {
	q := `
		WITH ranked AS (
			SELECT observer_id, noise_floor, battery_mv,
				ROW_NUMBER() OVER (PARTITION BY observer_id ORDER BY timestamp DESC) AS rn
			FROM observer_metrics
			WHERE timestamp >= ?
		)
		SELECT m.observer_id, o.name, COALESCE(o.iata, '') AS iata,
			r.noise_floor AS current_nf,
			AVG(m.noise_floor) AS avg_nf,
			MAX(m.noise_floor) AS max_nf,
			r.battery_mv AS current_batt,
			COUNT(*) AS sample_count
		FROM observer_metrics m
		LEFT JOIN observers o ON o.id = m.observer_id
		LEFT JOIN ranked r ON r.observer_id = m.observer_id AND r.rn = 1
		WHERE m.timestamp >= ?
		GROUP BY m.observer_id, o.name, o.iata, r.noise_floor, r.battery_mv
		ORDER BY ` + r.d.DescNullsLast("max_nf") + `, m.observer_id`
	rows, err := r.db.Query(r.d.Rebind(q), since, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SummaryRow
	for rows.Next() {
		var s SummaryRow
		if err := rows.Scan(&s.ObserverID, &s.ObserverName, &s.IATA, &s.CurrentNF, &s.AvgNF, &s.MaxNF, &s.CurrentBattMv, &s.SampleCount); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// NoiseFloorSeries returns every observer's noise_floor values at or after
// since, oldest first, keyed by observer ID: the summary sparklines, in one
// query for the whole fleet.
func (r *Reader) NoiseFloorSeries(since string) (map[string][]*float64, error) {
	rows, err := r.db.Query(r.d.Rebind(`SELECT observer_id, noise_floor FROM observer_metrics
		WHERE timestamp >= ? ORDER BY observer_id, timestamp ASC`), since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]*float64)
	for rows.Next() {
		var oid string
		var nf *float64
		if err := rows.Scan(&oid, &nf); err != nil {
			return nil, err
		}
		out[oid] = append(out[oid], nf)
	}
	return out, rows.Err()
}

// AirtimeSample is one observer's cumulative TX/RX airtime at a timestamp.
type AirtimeSample struct {
	ObserverID string
	Timestamp  string
	TxAirSecs  *int
	RxAirSecs  *int
}

// AirtimeSamples returns every observer's airtime counters at or after since,
// ordered by observer then time.
func (r *Reader) AirtimeSamples(since string) ([]AirtimeSample, error) {
	rows, err := r.db.Query(r.d.Rebind(`SELECT observer_id, timestamp, tx_air_secs, rx_air_secs
		FROM observer_metrics WHERE timestamp >= ? ORDER BY observer_id, timestamp ASC`), since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AirtimeSample
	for rows.Next() {
		var a AirtimeSample
		if err := rows.Scan(&a.ObserverID, &a.Timestamp, &a.TxAirSecs, &a.RxAirSecs); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// BatterySample is a single (timestamp, battery_mv) point.
type BatterySample struct {
	Timestamp string
	BatteryMv int
}

// BatteryHistoryQuery is the statement BatteryHistory runs, exported so tests
// can check its query plan. Arguments: the pubkey lowercased, uppercased, and
// the window start. Matching both casings instead of LOWER(observer_id) = ?
// keeps the (observer_id, timestamp) primary key usable as an index (#2146).
func BatteryHistoryQuery(d dialect.Dialect) string {
	return d.Rebind(`
		SELECT timestamp, battery_mv
		FROM observer_metrics
		WHERE observer_id IN (?, ?)
		  AND battery_mv IS NOT NULL
		  AND timestamp >= ?
		ORDER BY timestamp ASC`)
}

// BatteryHistory returns a node's non-NULL battery samples at or after since,
// oldest first, tolerating historical variation in pubkey casing.
func (r *Reader) BatteryHistory(pubkey, since string) ([]BatterySample, error) {
	if pubkey == "" {
		return nil, nil
	}
	rows, err := r.db.Query(BatteryHistoryQuery(r.d), strings.ToLower(pubkey), strings.ToUpper(pubkey), since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BatterySample
	for rows.Next() {
		var b BatterySample
		if err := rows.Scan(&b.Timestamp, &b.BatteryMv); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
