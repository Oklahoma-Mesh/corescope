package main

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/gorilla/mux"
)

// The sender reports each advert. Only the direct and relayed adverts also
// have receptions, including older reports with NULL or empty direction.
func TestNodeRegionsUseAdvertReceptions(t *testing.T) {
	const direct, relayed, txOnly = "aabbccdd11223344", "eeff00112233aabb", "1122334455667788"
	for _, mode := range []string{"sql-v3", "store"} {
		t.Run(mode, func(t *testing.T) {
			db := setupTestDB(t)
			now := time.Now().UTC()
			ts := now.Format(time.RFC3339)
			mustExec(t, db, `INSERT INTO observers (id, name, iata, first_seen, last_seen) VALUES
				('sender','Sender','SFO',?,?), ('receiver','Receiver','SJC',?,?), ('legacy','Legacy','PDX',?,?)`, ts, ts, ts, ts, ts, ts)
			for i, pk := range []string{direct, relayed, txOnly} {
				raw := homeZeroHopDirect
				if pk == relayed {
					raw = homeRelayedFlood
				}
				mustExec(t, db, `INSERT INTO nodes (public_key, name, role) VALUES (?, ?, 'repeater')`, pk, pk)
				mustExec(t, db, `INSERT INTO transmissions (id, raw_hex, hash, first_seen, payload_type, decoded_json, from_pubkey)
					VALUES (?, ?, ?, ?, 4, ?, ?)`, i+1, raw, pk, now.Format(time.RFC3339), pubKeyJSON(pk), pk)
			}
			report := func(tx int, observer string, direction any, path string) {
				t.Helper()
				mustExec(t, db, `INSERT INTO observations (transmission_id, observer_idx, direction, path_json, timestamp)
					VALUES (?, (SELECT idx FROM observers WHERE id = ?), ?, ?, ?)`, tx, observer, direction, path, now.Unix())
			}
			report(1, "sender", "tx", `[]`)
			report(1, "receiver", "rx", `[]`)
			// These two reports really are direct. Older reports below still
			// exercise placement from their own path without an observation frame.
			mustExec(t, db, `UPDATE observations SET raw_hex=? WHERE transmission_id=1`, homeZeroHopDirect)
			report(2, "sender", "tx", `[]`)
			report(2, "receiver", "", `["aa","bb","cc"]`)
			report(2, "legacy", nil, `["aa","bb"]`)
			report(3, "sender", "tx", `[]`)

			srv := NewServer(db, &Config{}, NewHub())
			router := mux.NewRouter()
			srv.RegisterRoutes(router)
			before := NodeRegionPlacement{} // SQL-only responses omit region_placement.
			if mode == "store" {
				srv.store = NewPacketStore(db, nil)
				if err := srv.store.Load(); err != nil {
					t.Fatal(err)
				}
				if !srv.store.WaitIndexesReady(5 * time.Second) {
					t.Fatal("store indexes did not finish loading")
				}
				before.Basis = RegionBasisObserverScan
			}
			checkNodes := func(url string, want map[string]NodeRegionPlacement) {
				t.Helper()
				var body struct {
					Nodes []struct {
						Key       string              `json:"public_key"`
						Placement NodeRegionPlacement `json:"region_placement"`
					} `json:"nodes"`
					Total int `json:"total"`
				}
				getJSON(t, router, url, &body)
				got := make(map[string]NodeRegionPlacement)
				for _, node := range body.Nodes {
					got[node.Key] = node.Placement
				}
				if body.Total != len(want) || !reflect.DeepEqual(got, want) {
					t.Errorf("%s: total %d, placements %v; want %v", url, body.Total, placementsString(got), placementsString(want))
				}
			}
			checkNodes("/api/nodes?region=SFO", map[string]NodeRegionPlacement{})
			checkNodes("/api/nodes?region=SJC", map[string]NodeRegionPlacement{direct: before, relayed: before})
			checkNodes("/api/nodes?region=PDX", map[string]NodeRegionPlacement{relayed: before})
			if mode != "store" {
				checkNodes("/api/nodes", map[string]NodeRegionPlacement{direct: {}, relayed: {}, txOnly: {}})
				return
			}

			srv.store.recomputeNodeHomeRegionSets()
			nearest := NodeRegionPlacement{Basis: RegionBasisFewestHops, Regions: []string{"PDX"}, Hops: intPtr(2)}
			checkNodes("/api/nodes", map[string]NodeRegionPlacement{
				direct:  {Basis: RegionBasisZeroHop, Regions: []string{"SJC"}},
				relayed: nearest,
				txOnly:  {Basis: RegionBasisObserverScan},
			})
			checkNodes("/api/nodes?region=PDX,SFO", map[string]NodeRegionPlacement{relayed: nearest})

			// Hash-size analytics uses a single home (the zero-hop plurality).
			// Counting the sender would give SFO the tie with SJC.
			for _, region := range []string{"SFO", "SJC"} {
				var stats struct {
					Nodes []struct{ Pubkey string } `json:"multiByteNodes"`
				}
				getJSON(t, router, "/api/analytics/hash-sizes?region="+region, &stats)
				found := false
				for _, node := range stats.Nodes {
					found = found || node.Pubkey == direct
				}
				if found != (region == "SJC") {
					t.Errorf("hash-size analytics in %s: direct advertiser present = %v", region, found)
				}
			}
		})
	}
}

// pubKeyJSON is an advert's decoded_json naming only its sender.
func pubKeyJSON(pk string) string { return fmt.Sprintf(`{"pubKey":%q}`, pk) }

type regionReport struct {
	observer, direction, raw, path string
}

// Match the ingestor's content dedup: the first report supplies the
// transmission, but each distinct observer/path row keeps its own frame.
func TestNodeRegionPlacementUsesReceivedFrame(t *testing.T) {
	const floodNode, directNode = "aabbccdd11223344", "eeff00112233aabb"
	for _, order := range []string{"tx-first", "rx-first"} {
		for _, mode := range []string{"load", "background", "chunked", "new", "late"} {
			t.Run(order+"/"+mode, func(t *testing.T) {
				db := setupTestDB(t)
				now := time.Now().UTC().Add(-time.Minute)
				mustExec(t, db, `INSERT INTO observers (id, iata) VALUES ('sender','SFO'),('near','AUS'),('far','PDX')`)
				type row struct {
					tx int
					regionReport
				}
				var later []row
				insert := func(r row) {
					t.Helper()
					mustExec(t, db, `INSERT INTO observations (transmission_id, observer_idx, direction, raw_hex, path_json, timestamp)
						VALUES (?, (SELECT idx FROM observers WHERE id=?), ?, ?, ?, ?)`, r.tx, r.observer, r.direction, r.raw, r.path, now.Unix())
				}
				for i, pk := range []string{floodNode, directNode} {
					direct := regionReport{"sender", "tx", "130102030440" + pk, `[]`}
					flood := regionReport{"near", "rx", "1142aabbccdd" + pk, `["aabb","ccdd"]`}
					if pk == directNode {
						direct.observer, direct.direction = "near", "rx"
						flood.observer, flood.direction = "sender", "tx"
					}
					far := regionReport{"far", "rx", "1143aabbccddeeff" + pk, `["aabb","ccdd","eeff"]`}
					hash := ComputeContentHash(direct.raw)
					if hash != ComputeContentHash(flood.raw) || hash != ComputeContentHash(far.raw) {
						t.Fatal("fixture reports must identify the same content")
					}
					first, second := direct, flood
					if (first.direction == "tx") != (order == "tx-first") {
						first, second = second, first
					}
					mustExec(t, db, `INSERT INTO nodes (public_key, name, role) VALUES (?, ?, 'repeater')`, pk, pk)
					mustExec(t, db, `INSERT INTO transmissions (id, raw_hex, hash, first_seen, payload_type, decoded_json)
						VALUES (?, ?, ?, ?, 4, ?)`, i+1, first.raw, hash, now.Format(time.RFC3339), pubKeyJSON(pk))
					insert(row{i + 1, first})
					later = append(later, row{i + 1, second}, row{i + 1, far})
				}
				srv := NewServer(db, &Config{}, NewHub())
				s := NewPacketStore(db, nil)
				srv.store = s
				if mode == "late" {
					s.IngestNewFromDB(0, 10)
				}
				for _, r := range later {
					insert(r)
				}
				syncTxLastSeen(t, db) // the background loader windows on last_seen
				var err error
				switch mode {
				case "load":
					err = s.Load()
				case "background":
					err = s.loadChunk(now.Add(-time.Hour), now.Add(time.Hour))
				case "chunked":
					err = s.LoadChunked(1)
				case "new":
					s.IngestNewFromDB(0, 10)
				case "late":
					s.IngestNewObservations(2, 10)
				}
				if err != nil {
					t.Fatal(err)
				}
				s.recomputeNodeHomeRegionSets()
				router := mux.NewRouter()
				srv.RegisterRoutes(router)
				var body struct {
					Nodes []struct {
						Key       string              `json:"public_key"`
						Placement NodeRegionPlacement `json:"region_placement"`
					} `json:"nodes"`
				}
				getJSON(t, router, "/api/nodes", &body)
				got := make(map[string]NodeRegionPlacement)
				for _, n := range body.Nodes {
					got[n.Key] = n.Placement
				}
				want := map[string]NodeRegionPlacement{
					floodNode:  {Basis: RegionBasisFewestHops, Regions: []string{"AUS"}, Hops: intPtr(2)},
					directNode: {Basis: RegionBasisZeroHop, Regions: []string{"AUS"}},
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("placements %s, want %s", placementsString(got), placementsString(want))
				}
				// Both adverts reached PDX, but only directNode has a confirmed
				// home elsewhere. Hash-size analytics falls back to the receiving
				// observer's region for floodNode.
				var stats struct {
					Nodes []struct{ Pubkey string } `json:"multiByteNodes"`
				}
				getJSON(t, router, "/api/analytics/hash-sizes?region=PDX", &stats)
				if len(stats.Nodes) != 1 || stats.Nodes[0].Pubkey != floodNode {
					t.Errorf("PDX multi-byte nodes %v, want only %s", stats.Nodes, floodNode)
				}
			})
		}
	}
}

func TestNodeRegionPlacementIncompleteFrames(t *testing.T) {
	db := setupTestDB(t)
	now := time.Now().UTC()
	mustExec(t, db, `INSERT INTO observers (id, iata) VALUES ('receiver','AUS'), ('sender','SFO')`)
	zero := NodeRegionPlacement{Basis: RegionBasisZeroHop, Regions: []string{"AUS"}}
	fewest := func(hops int) NodeRegionPlacement {
		return NodeRegionPlacement{Basis: RegionBasisFewestHops, Regions: []string{"AUS"}, Hops: intPtr(hops)}
	}
	scan := NodeRegionPlacement{Basis: RegionBasisObserverScan}
	const direct, flood, flood2 = "1240ab", "1140ab", "1142aabbccddab"
	cases := []struct {
		name, canonical string
		raw, path       any
		alsoTX          bool
		want            NodeRegionPlacement
	}{
		{"legacy-single", direct, nil, `[]`, false, zero},
		{"legacy-nonempty", direct, nil, `["aa","bb"]`, false, fewest(2)},
		{"grouped-legacy-empty", direct, nil, `[]`, true, fewest(0)},
		{"grouped-legacy-missing", direct, nil, nil, true, scan},
		{"received-flood-empty", direct, flood, `[]`, true, fewest(0)},
		{"received-direct-no-path-json", flood, direct, nil, true, zero},
		{"received-flood-no-path-json", direct, flood2, nil, true, fewest(2)},
		{"received-malformed", direct, "1240zz", `[]`, false, fewest(0)},
		{"received-truncated", direct, "1240", nil, false, scan},
		{"received-contradictory-path", direct, direct, `["aa","bb"]`, false, fewest(2)},
		{"malformed-path", flood, nil, "broken", true, scan},
	}
	for i, c := range cases {
		mustExec(t, db, `INSERT INTO transmissions (id, raw_hex, hash, first_seen, payload_type, decoded_json)
			VALUES (?, ?, ?, ?, 4, ?)`, i+1, c.canonical, c.name, now.Format(time.RFC3339), pubKeyJSON(c.name))
		if c.alsoTX {
			mustExec(t, db, `INSERT INTO observations (transmission_id, observer_idx, direction, raw_hex, path_json, timestamp)
				VALUES (?, (SELECT idx FROM observers WHERE id='sender'), 'tx', ?, '[]', ?)`, i+1, c.canonical, now.Unix())
		}
		mustExec(t, db, `INSERT INTO observations (transmission_id, observer_idx, direction, raw_hex, path_json, timestamp)
			VALUES (?, (SELECT idx FROM observers WHERE id='receiver'), 'rx', ?, ?, ?)`, i+1, c.raw, c.path, now.Unix())
	}
	s := NewPacketStore(db, nil)
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	s.recomputeNodeHomeRegionSets()
	got := s.GetNodeRegionPlacements()
	for _, c := range cases {
		if p := RegionPlacementFor(got, c.name); !reflect.DeepEqual(p, c.want) {
			t.Errorf("%s: %s, want %s", c.name, placementString(p), placementString(c.want))
		}
	}
}

// Older databases can hold multiple rows for an observer/path that the
// in-memory store folds together. Only a received direct frame can qualify.
func TestNodeRegionPlacementDuplicateReports(t *testing.T) {
	db := setupTestDB(t)
	now := time.Now().UTC()
	// The duplicates this test is about are what the dedup index forbids.
	mustExec(t, db, `DROP INDEX idx_observations_dedup`)
	mustExec(t, db, `INSERT INTO observers (id, iata) VALUES ('observer','AUS')`)
	const direct, flood = "1240ab", "1140ab"
	type report struct {
		direction string
		raw       any
	}
	directRX, directTX := report{"rx", direct}, report{"tx", direct}
	floodRX, floodTX := report{"rx", flood}, report{"tx", flood}
	cases := []struct {
		name          string
		first, second report
		basis         RegionBasis
	}{
		{"rx-flood-tx-direct", floodRX, directTX, RegionBasisFewestHops},
		{"tx-direct-rx-flood", directTX, floodRX, RegionBasisFewestHops},
		{"rx-direct-tx-flood", directRX, floodTX, RegionBasisZeroHop},
		{"tx-flood-rx-direct", floodTX, directRX, RegionBasisZeroHop},
		{"two-receptions", floodRX, directRX, RegionBasisZeroHop},
		{"two-transmissions", directTX, floodTX, RegionBasisObserverScan},
		{"tx-direct-rx-legacy", directTX, report{"rx", nil}, RegionBasisFewestHops},
	}
	for i, c := range cases {
		mustExec(t, db, `INSERT INTO transmissions (id, raw_hex, hash, first_seen, payload_type, decoded_json)
			VALUES (?, ?, ?, ?, 4, ?)`, i+1, c.first.raw, c.name, now.Format(time.RFC3339), pubKeyJSON(c.name))
		for j, r := range []report{c.first, c.second} {
			mustExec(t, db, `INSERT INTO observations (id, transmission_id, observer_idx, direction, raw_hex, path_json, timestamp)
				VALUES (?, ?, (SELECT idx FROM observers WHERE id='observer'), ?, ?, '[]', ?)`, j*len(cases)+i+1, i+1, r.direction, r.raw, now.Unix())
		}
	}
	s := NewPacketStore(db, nil)
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	s.recomputeNodeHomeRegionSets()
	for _, c := range cases {
		p := RegionPlacementFor(s.GetNodeRegionPlacements(), c.name)
		if p.Basis != c.basis || (p.Basis == RegionBasisFewestHops && (p.Hops == nil || *p.Hops != 0)) {
			t.Errorf("%s: %s, want %s", c.name, placementString(p), c.basis)
		}
	}
}

// Four receptions per advert, 120-byte payloads and 1,024 advertisers. Most
// observations are ordinary floods; one in eight transmissions is direct.
func BenchmarkRegionAdvertReports(b *testing.B) {
	db := setupTestDB(b)
	now := time.Now().UTC().Add(-time.Minute)
	exec := func(q string, args ...any) {
		b.Helper()
		if _, err := db.conn.Exec(q, args...); err != nil {
			b.Fatal(err)
		}
	}
	exec(`INSERT INTO observers (id, iata) VALUES ('a','AUS'),('b','PDX'),('c','SJC'),('d','SFO')`)
	exec(`INSERT INTO transmissions (id, raw_hex, hash, first_seen, payload_type, decoded_json)
		SELECT id, (CASE WHEN id%8=0 THEN '1240' ELSE '1142aabbccdd' END) || ?::text, to_hex(id), ?::text, 4,
		'{"pubKey":"' || lpad(to_hex(id%1024), 16, '0') || '"}' FROM generate_series(1, 4096) AS id`, strings.Repeat("ab", 120), now.Format(time.RFC3339))
	exec(`INSERT INTO observations (transmission_id, observer_idx, direction, raw_hex, path_json, timestamp)
		SELECT t.id, o.idx, 'rx', t.raw_hex, CASE WHEN t.id%8=0 THEN '[]' ELSE '["aabb","ccdd"]' END, ?
		FROM transmissions t CROSS JOIN observers o`, now.Unix())
	b.Run("load", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			s := NewPacketStore(db, nil)
			if err := s.LoadChunked(1024); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(unsafe.Sizeof(StoreObs{})), "bytes/obs")
	})
	s := NewPacketStore(db, nil)
	if err := s.LoadChunked(1024); err != nil {
		b.Fatal(err)
	}
	s.recomputeNodeHomeRegionSets()
	b.Run("recompute", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			s.recomputeNodeHomeRegionSets()
		}
	})
}
