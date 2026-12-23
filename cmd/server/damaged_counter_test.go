package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/meshcore-analyzer/store/handoff"
)

// The ingestor's damaged-packet counters reach /api/perf/write-sources by
// kind, for the Perf page's Damaged Packets card.
func TestWriteSourcesCarryDamagedCounters(t *testing.T) {
	_, router, db := handoffServer(t)
	useIngestorStatsDB(db.conn)
	t.Cleanup(func() { useIngestorStatsDB(nil) })
	doc := `{"sampledAt":"` + time.Now().UTC().Format(time.RFC3339) + `","tx_inserted":1000,"damaged_length":3,"damaged_tail":11}`
	if err := handoff.WriteIngestorStats(db.handoff.db, time.Now(), []byte(doc)); err != nil {
		t.Fatal(err)
	}
	rec := apiCall(t, router, "GET", "/api/perf/write-sources", "")
	var ws struct {
		Sources map[string]int64 `json:"sources"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ws); err != nil {
		t.Fatal(err)
	}
	if ws.Sources["damaged_length"] != 3 || ws.Sources["damaged_tail"] != 11 {
		t.Errorf("sources = %+v; want damaged_length 3 and damaged_tail 11", ws.Sources)
	}
}
