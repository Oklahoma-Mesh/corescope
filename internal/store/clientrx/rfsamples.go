package clientrx

import (
	"fmt"
	"strings"
)

// RfSample is one RF environment sample from a mobile client: the attached
// LoRa radio's own counters (noise floor, RX/TX airtime, CRC errors, packet
// totals), paired with the GPS point where it was taken. Every counter is an
// absolute cumulative value the radio reported; deltas are derived at query
// time. RecvErrors stays nil on firmware that cannot count CRC errors, never
// 0, which would read as a perfectly clean channel. Errors is an error-flags
// bitmask, not a counter.
type RfSample struct {
	RxPubkey, SampledAt, IngestedAt                                                    string
	Lat, Lon                                                                           float64
	PosAccM                                                                            *float64
	Stationary                                                                         bool
	UptimeSecs                                                                         int64
	BatteryMV, QueueLen, Errors                                                        *int
	NoiseFloor, LastRSSI                                                               *int
	LastSNR                                                                            *float64
	TxAirSecs, RxAirSecs, Recv, Sent, FloodRx, DirectRx, FloodTx, DirectTx, RecvErrors *int64
}

// RxObservation is one decodable packet a mobile client heard, attributable
// to a directly-heard node or not. Diagnostic only: never a coverage source.
type RxObservation struct {
	RxPubkey    string
	RxAt        string
	IngestedAt  string
	PktHash     string
	RouteType   int
	PayloadType int
	HashSize    int
	HopCount    int
	Code1       *string
	Code2       *string
	ScopeName   *string
	PathJSON    *string
	Forwarder   *string
	SNR         *float64
	RSSI        *int
	Lat         float64
	Lon         float64
	PosAccM     *float64
}

// NoiseRow is a sample as the RF-noise layer reads it.
type NoiseRow struct {
	Lat, Lon   float64
	NoiseFloor int
	Stationary bool
}

// TrackPoint is a moving sample's GPS fix (Stationary is always false: the
// query keeps only moving samples).
type TrackPoint struct {
	Lat, Lon   float64
	Stationary bool
}

// RfWindowRow is one sample with the previous sample's values for the same
// radio (nil on the first row of the window), for delta computation.
type RfWindowRow struct {
	At                                                 string
	Lat, Lon                                           float64
	Stationary                                         int
	Uptime                                             int64
	Rx, Tx, Recv, Errs                                 *int64
	PrevAt                                             *string
	PrevUptime, PrevRx, PrevTx, PrevRecv, PrevRecvErrs *int64
}

// NoiseRows returns samples with a noise_floor reading inside f's bbox, from
// f's companions (Rx, RxIn) and at or after f.Since when those are set.
// HeardKeys does not apply: a sample has no heard node.
func (r *Reader) NoiseRows(f Filter) ([]NoiseRow, error) {
	if f.RxIn != nil && len(f.RxIn) == 0 {
		return []NoiseRow{}, nil
	}
	where := []string{"lat BETWEEN ? AND ?", "lon BETWEEN ? AND ?", "noise_floor IS NOT NULL"}
	args := []interface{}{f.BBox.MinLat, f.BBox.MaxLat, f.BBox.MinLon, f.BBox.MaxLon}
	where, args = f.rxWhere(where, args)
	if f.Since != "" {
		where = append(where, "sampled_at >= ?")
		args = append(args, f.Since)
	}
	rows, err := r.db.Query(`
		SELECT lat, lon, noise_floor, stationary
		FROM client_rf_samples
		WHERE `+strings.Join(where, " AND "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NoiseRow{}
	for rows.Next() {
		var lat, lon float64
		var noiseFloor, stationary int
		if err := rows.Scan(&lat, &lon, &noiseFloor, &stationary); err != nil {
			return nil, err
		}
		out = append(out, NoiseRow{Lat: lat, Lon: lon, NoiseFloor: noiseFloor, Stationary: stationary != 0})
	}
	return out, rows.Err()
}

// TrackPoints returns moving samples' fixes inside the bbox, for one
// companion when rx is set, at or after since when it is set. Samples without
// a noise_floor count: any sample proves the companion was connected there.
func (r *Reader) TrackPoints(rx, since string, b BBox) ([]TrackPoint, error) {
	where := []string{"lat BETWEEN ? AND ?", "lon BETWEEN ? AND ?", "stationary = 0"}
	args := []interface{}{b.MinLat, b.MaxLat, b.MinLon, b.MaxLon}
	if rx != "" {
		where = append(where, "rx_pubkey = ?")
		args = append(args, rx)
	}
	if since != "" {
		where = append(where, "sampled_at >= ?")
		args = append(args, since)
	}
	rows, err := r.db.Query("SELECT lat, lon FROM client_rf_samples WHERE "+strings.Join(where, " AND "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TrackPoint{}
	for rows.Next() {
		var p TrackPoint
		if err := rows.Scan(&p.Lat, &p.Lon); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RfWindow returns one radio's samples in [from, to), oldest first, each with
// the previous sample's values. A row that fails to scan is passed to onBad
// and skipped.
func (r *Reader) RfWindow(rxPubkey, from, to string, onBad func(error)) ([]RfWindowRow, error) {
	rows, err := r.db.Query(`
		SELECT sampled_at, lat, lon, stationary, uptime_secs,
		       rx_air_secs, tx_air_secs, recv, recv_errors,
		       LAG(sampled_at)  OVER w AS prev_at,
		       LAG(uptime_secs) OVER w AS prev_uptime,
		       LAG(rx_air_secs) OVER w AS prev_rx,
		       LAG(tx_air_secs) OVER w AS prev_tx,
		       LAG(recv)        OVER w AS prev_recv,
		       LAG(recv_errors) OVER w AS prev_errs
		FROM client_rf_samples
		WHERE rx_pubkey = ? AND sampled_at >= ? AND sampled_at < ?
		WINDOW w AS (ORDER BY sampled_at)
		ORDER BY sampled_at`, rxPubkey, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RfWindowRow
	for rows.Next() {
		var w RfWindowRow
		if err := rows.Scan(&w.At, &w.Lat, &w.Lon, &w.Stationary, &w.Uptime, &w.Rx, &w.Tx, &w.Recv, &w.Errs,
			&w.PrevAt, &w.PrevUptime, &w.PrevRx, &w.PrevTx, &w.PrevRecv, &w.PrevRecvErrs); err != nil {
			if onBad != nil {
				onBad(err)
			}
			continue
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// InsertRfSample stores one sample. Idempotent on (rx_pubkey, sampled_at);
// inserted is false when the row existed.
func (w *Writer) InsertRfSample(o *RfSample) (inserted bool, err error) {
	stationary := 0
	if o.Stationary {
		stationary = 1
	}
	res, err := w.db.Exec(`
		INSERT INTO client_rf_samples
			(rx_pubkey, sampled_at, ingested_at, lat, lon, pos_acc_m, stationary,
			 uptime_secs, battery_mv, queue_len, errors, noise_floor, last_rssi,
			 last_snr, tx_air_secs, rx_air_secs, recv, sent, flood_rx, direct_rx,
			 flood_tx, direct_tx, recv_errors)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(rx_pubkey, sampled_at) DO NOTHING`,
		o.RxPubkey, o.SampledAt, o.IngestedAt, o.Lat, o.Lon, o.PosAccM, stationary,
		o.UptimeSecs, o.BatteryMV, o.QueueLen, o.Errors, o.NoiseFloor, o.LastRSSI,
		o.LastSNR, o.TxAirSecs, o.RxAirSecs, o.Recv, o.Sent, o.FloodRx, o.DirectRx,
		o.FloodTx, o.DirectTx, o.RecvErrors)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// InsertRxObservation stores one diagnostic observation. Idempotent on
// (rx_pubkey, pkt_hash, rx_at); inserted is false when the row existed.
// Several rows per pkt_hash are expected: one per forwarder's copy.
func (w *Writer) InsertRxObservation(o *RxObservation) (inserted bool, err error) {
	res, err := w.db.Exec(`
		INSERT INTO client_rx_observations
			(rx_pubkey, rx_at, ingested_at, pkt_hash, route_type, payload_type,
			 code1, code2, scope_name, hash_size, hop_count, path_json, forwarder,
			 snr, rssi, lat, lon, pos_acc_m)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(rx_pubkey, pkt_hash, rx_at) DO NOTHING`,
		o.RxPubkey, o.RxAt, o.IngestedAt, o.PktHash, o.RouteType, o.PayloadType,
		o.Code1, o.Code2, o.ScopeName, o.HashSize, o.HopCount, o.PathJSON, o.Forwarder,
		o.SNR, o.RSSI, o.Lat, o.Lon, o.PosAccM)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// PruneRfSamples deletes samples with sampled_at before cutoff (millisecond
// layout, as stored). Returns the rows deleted.
func (w *Writer) PruneRfSamples(cutoff string) (int64, error) {
	res, err := w.db.Exec(`DELETE FROM client_rf_samples WHERE sampled_at < ?`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("prune client_rf_samples: %w", err)
	}
	return res.RowsAffected()
}

// PruneRxObservations deletes observations with rx_at before cutoff
// (millisecond layout, as stored). Returns the rows deleted.
func (w *Writer) PruneRxObservations(cutoff string) (int64, error) {
	res, err := w.db.Exec(`DELETE FROM client_rx_observations WHERE rx_at < ?`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("prune client_rx_observations: %w", err)
	}
	return res.RowsAffected()
}
