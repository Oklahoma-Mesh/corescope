package main

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/meshcore-analyzer/dbschema"
)

// BenchmarkScanReachRows compares the path_json LIKE scan with the
// observation_hops index on a synthetic DB: 11 hops per path on average (the
// real mean is 9.6 to 12.2), a 7-day window inside 14 days of data, one hot
// relay token in about 3% of paths and one rare token in about 0.01%.
//
//	go test ./cmd/server -run xxx -bench ScanReachRows -benchtime 5x
//
// The cold-cache, EBS-bound case that motivated the index is not reproducible
// in a unit benchmark; see the PR description for measurements on real data.
func BenchmarkScanReachRows(b *testing.B) {
	const (
		nObs   = 600_000
		window = 7 * 86400
		span   = 14 * 86400
		now    = int64(1_800_000_000)
	)
	db := setupTestDB(b)
	conn := db.conn
	if _, err := conn.Exec(`INSERT INTO observers (id, idx) VALUES ('OBS1', 1)`); err != nil {
		b.Fatal(err)
	}
	// The hop schema goes in first, with coverage from 0, so its triggers
	// index every row as it is written, as a finished backfill would have.
	if err := dbschema.EnsureObservationHopsSchema(conn, db.dialect, nil); err != nil {
		b.Fatal(err)
	}
	if _, err := conn.Exec(`UPDATE observation_hops_coverage SET since = 0`); err != nil {
		b.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))
	const batch = 1000
	for start := 1; start <= nObs; start += batch {
		txVals := make([]string, 0, batch)
		obsVals := make([]string, 0, batch)
		args := make([]interface{}, 0, 2*batch)
		for i := start; i < start+batch && i <= nObs; i++ {
			p := "["
			for h, n := 0, 1+rng.Intn(21); h < n; h++ {
				if h > 0 {
					p += ","
				}
				tok := fmt.Sprintf("%02X%02X", rng.Intn(256), rng.Intn(256))
				switch r := rng.Intn(10000); {
				case r < 300:
					tok = "HOT1"
				case r < 301:
					tok = "RARE"
				}
				p += `"` + tok + `"`
			}
			p += "]"
			txVals = append(txVals, fmt.Sprintf("(%d, '', 'h%d', '', 'FF00', 4)", i, i))
			obsVals = append(obsVals, fmt.Sprintf("(%d, %d, 1, -5, ?, ?)", i, i))
			args = append(args, p, now-int64(rng.Intn(span)))
		}
		if _, err := conn.Exec(`INSERT INTO transmissions (id, raw_hex, hash, first_seen, from_pubkey, payload_type) VALUES ` + strings.Join(txVals, ",")); err != nil {
			b.Fatal(err)
		}
		if _, err := conn.Exec(`INSERT INTO observations (id, transmission_id, observer_idx, snr, path_json, timestamp) VALUES `+strings.Join(obsVals, ","), args...); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := conn.Exec(`ANALYZE`); err != nil {
		b.Fatal(err)
	}
	srv := &Server{db: db}
	since := now - window
	for _, tc := range []struct{ name, tok string }{{"hot_token", "HOT1"}, {"rare_token", "RARE"}} {
		for _, indexed := range []bool{false, true} {
			mode := "like"
			if indexed {
				mode = "indexed"
				conn.Exec(`UPDATE observation_hops_coverage SET since = 0`)
			} else {
				conn.Exec(`UPDATE observation_hops_coverage SET since = ?`, now+1) // not covered: LIKE path
			}
			b.Run(tc.name+"/"+mode, func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					rows, err := srv.scanReachRows(context.Background(), map[string]bool{tc.tok: true}, since)
					if err != nil {
						b.Fatal(err)
					}
					if len(rows) == 0 {
						b.Fatal("no rows")
					}
				}
			})
		}
	}
}
