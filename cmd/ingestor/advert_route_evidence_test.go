package main

import (
	"strings"
	"testing"
)

// These frames have the same advert payload. Firmware hashes payload/type,
// excluding the route header and path, so they belong to one transmission.
func TestAdvertRouteEvidenceSurvivesObservationUpsert(t *testing.T) {
	for _, sequence := range []struct {
		name string
		raws []string
	}{
		{"flood_zero", []string{"1100aa", "1200aa"}},
		{"zero_flood", []string{"1200aa", "1100aa"}},
		{"flood_zero_flood", []string{"1100aa", "1200aa", "1100aa"}},
		{"zero_flood_zero", []string{"1200aa", "1100aa", "1200aa"}},
		{"flood_empty_2byte_flood", []string{"1100aa", "1240aa", "1100aa"}},
		{"empty_3byte_flood_empty", []string{"1280aa", "1100aa", "1280aa"}},
		{"transport_empty_2byte_flood", []string{"130102030440aa", "100102030400aa"}},
		{"transport_flood_empty_3byte", []string{"100102030400aa", "130102030480aa"}},
		{"transport_flood_zero_flood", []string{"100102030400aa", "130102030400aa", "100102030400aa"}},
		{"transport_zero_flood_zero", []string{"130102030400aa", "100102030400aa", "130102030400aa"}},
	} {
		t.Run(sequence.name, func(t *testing.T) {
			dsn := testStoreDSN(t)
			s := openTestStoreAt(t, dsn)
			if err := s.UpsertObserver("test-observer", "Fixture observer", "", nil); err != nil {
				t.Fatal(err)
			}
			data := &PacketData{Hash: "advert-evidence", PayloadType: 4, ObserverID: "test-observer", PathJSON: "[]", DecodedJSON: `{"type":"ADVERT"}`}
			for i, raw := range sequence.raws {
				data.RawHex = raw
				data.RouteType = int(raw[1]-'0') & 3
				// Same second, then an older receive-time: timestamps cannot be
				// used as a reliable cursor for evidence changes.
				data.Timestamp = "2026-01-02T00:00:00Z"
				if i == 2 {
					data.Timestamp = "2026-01-01T00:00:00Z"
				}
				if _, err := s.InsertTransmission(data); err != nil {
					t.Fatal(err)
				}
			}
			var count, obsID int
			var canonical, surviving string
			if err := s.db.QueryRow(`SELECT COUNT(*), MIN(id), MIN(raw_hex) FROM observations`).Scan(&count, &obsID, &surviving); err != nil {
				t.Fatal(err)
			}
			if count != 1 || obsID != 1 || surviving != sequence.raws[len(sequence.raws)-1] {
				t.Fatalf("fixture must overwrite one observation in place: count=%d id=%d raw=%s", count, obsID, surviving)
			}
			if err := s.db.QueryRow(`SELECT raw_hex FROM transmissions`).Scan(&canonical); err != nil {
				t.Fatal(err)
			}
			if canonical != sequence.raws[0] {
				t.Fatalf("canonical raw changed: %s", canonical)
			}
			if !tableExists(t, s, "advert_route_evidence") {
				t.Fatal("missing durable advert route evidence: expected both route families to survive same-row observation replacement")
			}
			assertMixed := func() int64 {
				t.Helper()
				var rows, mask int
				var maxID int64
				if err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(bit),0), COALESCE(MAX(id),0) FROM advert_route_evidence`).Scan(&rows, &mask, &maxID); err != nil {
					t.Fatal(err)
				}
				if rows != 2 || mask != 3 {
					t.Fatalf("durable evidence rows=%d mask=%d, want exactly two rows and mixed mask=3", rows, mask)
				}
				return maxID
			}
			maxID := assertMixed()
			for i := 0; i < 100; i++ {
				data.RawHex = sequence.raws[i%len(sequence.raws)]
				data.RouteType = int(data.RawHex[1]-'0') & 3
				if _, err := s.InsertTransmission(data); err != nil {
					t.Fatal(err)
				}
			}
			if assertMixed() != maxID {
				t.Fatal("duplicate traffic appended route evidence")
			}
			if seq := evidenceSequence(t, s); seq != maxID {
				t.Fatalf("duplicate traffic advanced evidence sequence: %d, want %d", seq, maxID)
			}
			s.Close()
			s = openTestStoreAt(t, dsn)
			assertMixed()
			// The evidence lifetime is bounded by the retained transmission.
			deleteAllTransmissions(t, s)
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM advert_route_evidence`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 0 {
				t.Fatalf("retention left %d orphan evidence rows", count)
			}
		})
	}
}

// tableExists reports whether table is in the store's schema.
func tableExists(t *testing.T, s *Store, table string) bool {
	t.Helper()
	var present bool
	if err := s.db.QueryRow(`SELECT to_regclass(?) IS NOT NULL`, table).Scan(&present); err != nil {
		t.Fatal(err)
	}
	return present
}

// evidenceSequence is the last id the evidence feed's identity handed out.
func evidenceSequence(t *testing.T, s *Store) int64 {
	t.Helper()
	var seq int64
	if err := s.db.QueryRow(`SELECT COALESCE(last_value, 0) FROM pg_sequences
		WHERE schemaname = current_schema() AND sequencename = 'advert_route_evidence_id_seq'`).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	return seq
}

// deleteAllTransmissions is retention at its limit: every observation and
// transmission gone.
func deleteAllTransmissions(t *testing.T, s *Store) {
	t.Helper()
	for _, q := range []string{`DELETE FROM observations`, `DELETE FROM transmissions`} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// Analytics is best effort: failure must not prevent the core observation,
// resolved relay path, relay liveness, or transmission timestamp from landing.
func TestAdvertRouteEvidenceFailureKeepsCoreIngestion(t *testing.T) {
	s := newTestStore(t)
	s.pathTrust = *trustAllPrefixes() // 1-byte hop below; the default (2) would ignore it
	const relay = "bbbbbbbbbb"
	seedRelayNode(t, s, relay, "Fixture relay", "2026-01-01T00:00:00Z")
	if err := s.RefreshPrefixIndex(); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertObserver("fixture-observer", "Fixture observer", "", nil); err != nil {
		t.Fatal(err)
	}
	data := &PacketData{Hash: "write-failure", PayloadType: 4, RouteType: 1, RawHex: "1101bbaa", PathJSON: `["bb"]`, ObserverID: "fixture-observer", Timestamp: "2026-01-01T00:00:00Z"}
	if _, err := s.InsertTransmission(data); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DELETE FROM advert_route_evidence`,
		`UPDATE observations SET raw_hex='1200aa',resolved_path=NULL`,
		`CREATE FUNCTION fail_evidence() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.bit = 1 THEN RAISE EXCEPTION 'fixture evidence failure'; END IF;
			RETURN NEW;
		END $$`,
		`CREATE TRIGGER fail_evidence BEFORE INSERT ON advert_route_evidence FOR EACH ROW EXECUTE FUNCTION fail_evidence()`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	before := s.Stats.WriteErrors.Load()
	data.Timestamp = "2026-01-02T00:00:00Z"
	if _, err := s.InsertTransmission(data); err != nil {
		t.Errorf("analytics failure aborted core ingestion: %v", err)
	}
	// The observation UPSERT preserves its original timestamp; tx last_seen advances.
	var raw, resolved string
	var ts, lastSeen int64
	if err := s.db.QueryRow(`SELECT raw_hex,COALESCE(resolved_path,''),timestamp FROM observations`).Scan(&raw, &resolved, &ts); err != nil {
		t.Fatal(err)
	}
	if raw != data.RawHex || resolved != `["bbbbbbbbbb"]` || ts != 1767225600 {
		t.Errorf("core observation not updated: raw=%s resolved=%s timestamp=%d", raw, resolved, ts)
	}
	if err := s.db.QueryRow(`SELECT last_seen FROM transmissions`).Scan(&lastSeen); err != nil {
		t.Fatal(err)
	}
	if lastSeen != 1767312000 || nodeLastSeen(t, s, relay) != data.Timestamp {
		t.Errorf("core liveness not updated: tx=%d relay=%s", lastSeen, nodeLastSeen(t, s, relay))
	}
	if s.Stats.WriteErrors.Load() != before+1 {
		t.Errorf("analytics failure not counted once: before=%d after=%d", before, s.Stats.WriteErrors.Load())
	}
	// Nothing re-records the evidence later, so the one failed write leaves
	// none.
	var mask int
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(bit),0) FROM advert_route_evidence`).Scan(&mask); err != nil {
		t.Fatal(err)
	}
	if mask != 0 {
		t.Errorf("failed evidence write recorded: mask=%d want 0", mask)
	}
}

func TestAdvertRouteEvidenceConstraintsAndFeedIndex(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.InsertTransmission(&PacketData{Hash: "constraints", PayloadType: 4, RouteType: 1, RawHex: "1100aa", PathJSON: "[]"}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO advert_route_evidence(tx_id,bit) VALUES(1,1)`,
		`INSERT INTO advert_route_evidence(tx_id,bit) VALUES(1,3)`,
		`INSERT INTO advert_route_evidence(tx_id,bit) VALUES(999,2)`,
	} {
		if _, err := s.db.Exec(stmt); err == nil {
			t.Errorf("constraint accepted: %s", stmt)
		}
	}
	plan := explainPlan(t, s, `SELECT id,tx_id,bit FROM advert_route_evidence WHERE id>1 ORDER BY id LIMIT 500`)
	if !strings.Contains(plan, "Index Scan using advert_route_evidence_pkey") {
		t.Fatalf("feed must seek by primary key: %s", plan)
	}
	deleteAllTransmissions(t, s)
	if _, err := s.InsertTransmission(&PacketData{Hash: "after-retention", PayloadType: 4, RouteType: 1, RawHex: "1100aa", PathJSON: "[]"}); err != nil {
		t.Fatal(err)
	}
	var nextID int
	if err := s.db.QueryRow(`SELECT MIN(id) FROM advert_route_evidence`).Scan(&nextID); err != nil {
		t.Fatal(err)
	}
	if nextID <= 1 {
		t.Fatalf("feed ID reused after retention: %d", nextID)
	}
}

func BenchmarkAdvertEvidenceRepeatedWrite(b *testing.B) {
	s := openTestStoreAt(b, testStoreDSN(b))
	if _, err := s.InsertTransmission(&PacketData{Hash: "benchmark-repeat", PayloadType: 4, RouteType: 1, RawHex: "1100aa", PathJSON: "[]"}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.stmtInsertAdvertEvidence.Exec(1, 1, 1, 1); err != nil {
			b.Fatal(err)
		}
	}
}

func TestAdvertRouteEvidenceRejectsUnprovenFrames(t *testing.T) {
	s := newTestStore(t)
	for _, raw := range []string{"", "12", "1200", "1200a", "12zzaa", "12c0aa", "1201ffaa", "130102030401ffaa", "13zz00000000aa", "1600aa", "1100zz", "1101"} {
		data := &PacketData{Hash: "unproven-" + raw, PayloadType: 4, RouteType: 2, RawHex: raw, Timestamp: "2026-01-01T00:00:00Z", PathJSON: "[]"}
		if _, err := s.InsertTransmission(data); err != nil {
			t.Fatal(err)
		}
	}
	if !tableExists(t, s, "advert_route_evidence") {
		t.Fatal("missing durable advert route evidence table")
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM advert_route_evidence`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("malformed/nonzero-path/unrelated frames contributed %d evidence rows", count)
	}
}
