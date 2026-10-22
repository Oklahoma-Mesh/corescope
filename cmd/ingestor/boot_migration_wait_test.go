package main

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

// Issue #2065: the race detector failed on master with
//
//	Write  by RunAsyncMigration.func1  (async_migration.go, log.Printf)
//	Read   by TestHandleMessageDecodeErrorLog_PII_Issue1211  (buf.String())
//
// The SQLite OpenStore scheduled two async migrations whose goroutines log
// while they run, and that test points the standard logger at a bytes.Buffer
// and reads it. Both touched one buffer with no synchronisation. A Postgres
// store schedules none (D16), and newTestStore still waits for any before
// handing the store over, so no test body runs while one is in flight.

// TestCapturedLogIsFreeOfMigrationOutput is the assertion from the failing
// test's own point of view: once the store is handed over, nothing else is
// writing to the logger, so a captured buffer holds only what the test put
// there.
func TestCapturedLogIsFreeOfMigrationOutput(t *testing.T) {
	newTestStore(t)

	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(orig)

	log.Printf("sentinel line")

	out := buf.String()
	if !strings.Contains(out, "sentinel line") {
		t.Fatalf("capture did not work at all; got %q", out)
	}
	// "[migration/async]" is what the boot migrations print. Their appearance
	// here means a goroutine was still running when the capture started, which
	// is the race, not merely untidy output.
	if strings.Contains(out, "[migration/async]") || strings.Contains(out, "[async-migration]") {
		t.Errorf("migration output landed in a captured buffer: %q", out)
	}
}
