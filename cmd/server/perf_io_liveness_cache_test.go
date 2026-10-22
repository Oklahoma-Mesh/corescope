package main

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestReadIngestorSourceLiveness_CachesWithinTTL guards the /healthz
// hot-path TTL cache (PR #1623 round-1 finding 4): readIngestorSourceLiveness
// is called per /healthz probe (LB / k8s / uptime monitors), and every
// call re-reads + re-unmarshals the entire IngestorStats JSON. Within
// the TTL window the function MUST hit a cached parse and avoid the
// re-read.
func TestReadIngestorSourceLiveness_CachesWithinTTL(t *testing.T) {
	publish := useTestIngestorStats(t)
	publish(`{
		"sampledAt": "2026-06-07T00:00:00Z",
		"source_liveness": {
			"mqtt-broker-a": {"lastReceiptUnix": 1717000000, "lastMessageUnix": 1716999990}
		}
	}`)

	// Swap the read function to a counting wrapper.
	var calls atomic.Int64
	prev := sourceLivenessRead
	sourceLivenessRead = func() ([]byte, error) {
		calls.Add(1)
		return readIngestorStats()
	}
	t.Cleanup(func() {
		sourceLivenessRead = prev
		resetSourceLivenessCache()
	})
	resetSourceLivenessCache()

	// 5 sequential calls within <1s — the cache TTL window.
	start := time.Now()
	for i := 0; i < 5; i++ {
		got := readIngestorSourceLiveness()
		if _, ok := got["mqtt-broker-a"]; !ok {
			t.Fatalf("call %d: expected mqtt-broker-a in liveness map, got %+v", i, got)
		}
	}
	elapsed := time.Since(start)
	if elapsed > 800*time.Millisecond {
		t.Fatalf("loop took %s — too slow for a TTL-cache assertion (should be sub-second)", elapsed)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 document read across 5 readIngestorSourceLiveness() calls within TTL, got %d", got)
	}
}

// TestReadIngestorSourceLiveness_InvalidatesOnNewDocument guards the
// other half of the cache contract: when the stats document changes,
// the cache MUST refresh on the next call.
func TestReadIngestorSourceLiveness_InvalidatesOnNewDocument(t *testing.T) {
	publish := useTestIngestorStats(t)
	publish(`{"source_liveness": {"a": {"lastReceiptUnix": 1, "lastMessageUnix": 1}}}`)

	t.Cleanup(resetSourceLivenessCache)
	resetSourceLivenessCache()

	got := readIngestorSourceLiveness()
	if _, ok := got["a"]; !ok {
		t.Fatalf("first call: expected key 'a', got %+v", got)
	}
	publish(`{"source_liveness": {"b": {"lastReceiptUnix": 2, "lastMessageUnix": 2}}}`)
	got = readIngestorSourceLiveness()
	if _, ok := got["b"]; !ok {
		t.Fatalf("after a new document: expected key 'b', got %+v", got)
	}
}
