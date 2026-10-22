package main

import (
	"bufio"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestParseProcIO_EmptyDoesNotMarkOK — #1167 Carmack must-fix #6: the
// server-side parser was missing the parsedAny gate the ingestor's parser
// got in must-fix #3 of the original review. Empty/zero-known-key parses
// must NOT be treated as a valid sample, otherwise the next request
// computes a phantom delta against zero counters → bogus huge rate spike.
//
// We assert via the public-ish boolean return that parseProcIOInto must
// now signal whether it parsed any recognised key.
func TestParseProcIO_EmptyDoesNotMarkOK(t *testing.T) {
	var s procIOSample
	ok := parseProcIOInto(bufio.NewScanner(strings.NewReader("")), &s)
	if ok {
		t.Errorf("empty input must produce ok=false, got ok=true (phantom-spike risk)")
	}
}

// TestParseProcIO_NoKnownKeysDoesNotMarkOK — companion to the above for a
// future kernel /proc schema change that drops the keys we recognise.
func TestParseProcIO_NoKnownKeysDoesNotMarkOK(t *testing.T) {
	var s procIOSample
	ok := parseProcIOInto(bufio.NewScanner(strings.NewReader("garbage_key: 42\nother: 99\n")), &s)
	if ok {
		t.Errorf("input without recognised keys must produce ok=false, got ok=true")
	}
}

// TestParseProcIO_ValidSampleMarksOK — positive companion: real input
// MUST mark ok=true with the expected counters.
func TestParseProcIO_ValidSampleMarksOK(t *testing.T) {
	const sample = `rchar: 1024
wchar: 2048
syscr: 10
syscw: 20
read_bytes: 4096
write_bytes: 8192
cancelled_write_bytes: 1234
`
	var s procIOSample
	ok := parseProcIOInto(bufio.NewScanner(strings.NewReader(sample)), &s)
	if !ok {
		t.Fatalf("valid sample must produce ok=true")
	}
	if s.readBytes != 4096 || s.writeBytes != 8192 || s.cancelledWrite != 1234 {
		t.Errorf("unexpected parsed counters: %+v", s)
	}
}

// readIngestorStatsParseCalls (perf_io.go) is incremented every time
// readIngestorIOSample performs a full json.Unmarshal of the stats document
// (i.e. cache miss). Used by the cache tests below to assert that
// repeated calls on an unchanged document do NOT re-decode.

// ioStub is a fresh ingestor stats document with a procIO block; n makes
// documents differ.
func ioStub(n int) string {
	freshAt := time.Now().UTC().Format(time.RFC3339)
	return `{"sampledAt":"` + freshAt + `","tx_inserted":` + strconv.Itoa(n) + `,"backfillUpdates":{},"procIO":{"readBytesPerSec":1,"writeBytesPerSec":2,"cancelledWriteBytesPerSec":0,"syscallsRead":3,"syscallsWrite":4,"sampledAt":"` + freshAt + `"}}`
}

// TestReadIngestorIOSample_CachesByVersion — Carmack must-fix #2: the
// document is byte-stable between 1Hz writes; multiple readers (every
// browser tab on the Perf page) re-decode for nothing. Cache the last
// decoded sample keyed by (version, size); only re-parse when either
// changes.
func TestReadIngestorIOSample_CachesByVersion(t *testing.T) {
	publish := useTestIngestorStats(t)
	publish(ioStub(0))

	// Reset counter + cache.
	readIngestorStatsParseCalls.Store(0)
	resetIngestorIOCache()

	for i := 0; i < 5; i++ {
		got := readIngestorIOSample()
		if got == nil {
			t.Fatalf("call %d: expected non-nil, got nil", i)
		}
	}
	got := readIngestorStatsParseCalls.Load()
	if got != 1 {
		t.Errorf("expected 1 parse for 5 reads of a byte-stable document, got %d", got)
	}
}

// TestReadIngestorIOSample_CacheInvalidatesOnNewDocument — companion: as
// soon as the document changes (writer tick) the cache MUST invalidate.
func TestReadIngestorIOSample_CacheInvalidatesOnNewDocument(t *testing.T) {
	publish := useTestIngestorStats(t)
	publish(ioStub(0))
	readIngestorStatsParseCalls.Store(0)
	resetIngestorIOCache()

	_ = readIngestorIOSample()
	publish(ioStub(1))
	_ = readIngestorIOSample()
	got := readIngestorStatsParseCalls.Load()
	if got != 2 {
		t.Errorf("expected 2 parses across a document change, got %d", got)
	}
}

// TestPerfIOEndpoint_IngestorTimestampMatchesSnapshot was removed: it
// was a hand-flipped-bool tautology. The behaviour it intended to gate
// (Carmack must-fix #5 — writer captures time.Now() once per tick) is
// now exercised by TestStatsFileWriter_SampledAtMatchesProcIOSampledAt
// in cmd/ingestor/stats_file_timestamp_test.go, which drives the real
// StartStatsFileWriter and asserts byte-equal sampledAt strings on a
// published stats file. Removed per Kent Beck Gate review
// pullrequestreview-4254521304.
