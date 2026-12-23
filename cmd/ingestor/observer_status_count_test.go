package main

import (
	"testing"
	"time"
)

// Ported from upstream observer_upsert_sequence_test.go (v3.21.0); the rest of
// that file tests SQLite sequence behaviour the fork does not have.
// A live status message is a sign of life, not a packet: Total Packets
// (packet_count) counts only the packet path.
func TestObserverStatusDoesNotCountAsPacket(t *testing.T) {
	s := newTestStore(t)
	count := func(id string) int {
		var n int
		if err := s.db.QueryRow("SELECT packet_count FROM observers WHERE id = ?", id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := s.UpsertObserverStatusAt("obs-status", "Status first", "BRU", nil, ""); err != nil {
		t.Fatal(err)
	}
	if got := count("obs-status"); got != 0 {
		t.Fatalf("new observer from a status: packet_count %d, want 0", got)
	}
	for i := 0; i < 2; i++ {
		if err := s.UpsertObserverAt("obs-status", "Status first", "BRU", nil, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertObserverStatusAt("obs-status", "Status first", "BRU", nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got := count("obs-status"); got != 2 {
		t.Fatalf("2 packets and 3 status messages: packet_count %d, want 2", got)
	}
	if err := s.UpsertObserverAt("obs-packet", "Packet first", "BRU", nil, ""); err != nil {
		t.Fatal(err)
	}
	if got := count("obs-packet"); got != 1 {
		t.Fatalf("new observer from a packet: packet_count %d, want 1", got)
	}
}

// The naive-clock count covers one UTC day: it restarts on the first event
// after midnight UTC, even when events never paused.
func TestRecordNaiveSkewCountsPerUTCDay(t *testing.T) {
	s := newTestStore(t)
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	count := func() int {
		var n int
		if err := s.db.QueryRow(`SELECT clock_skew_count_24h FROM observers WHERE id = 'obs-day'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// 14 hourly events, 10:00 to 23:00, on a new observer (INSERT path first).
	for i := 0; i < 14; i++ {
		if err := s.RecordNaiveSkew("obs-day", -3600, start.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if got := count(); got != 14 {
		t.Fatalf("day one: count %d, want 14", got)
	}
	// The next hourly event is at 00:00 the next day: no pause, still a restart.
	if err := s.RecordNaiveSkew("obs-day", -3600, start.Add(14*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != 1 {
		t.Fatalf("first event of the next UTC day: count %d, want 1", got)
	}
	// The day is the UTC day, whatever zone now carries: 00:30 at +01:00 is
	// 23:30 UTC on the same day as the event before it, so it increments.
	cet := time.FixedZone("CET", 3600)
	if err := s.RecordNaiveSkew("obs-day", -3600, time.Date(2026, 12, 3, 0, 30, 0, 0, cet)); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordNaiveSkew("obs-day", -3600, time.Date(2026, 12, 2, 23, 10, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != 3 {
		t.Fatalf("events at 00:00, 23:10 and 23:30 UTC (00:30 CET) of one UTC day: count %d, want 3", got)
	}
}
