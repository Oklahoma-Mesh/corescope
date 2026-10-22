package main

import (
	"testing"
	"time"
)

// #2146: the daily planner statistics refresh also ran 2 minutes after every
// start. On a cold page cache that ANALYZE took 6 to 9 minutes on a 10-11 GB
// database while holding the single write connection, so every deploy or
// restart stalled ingest that long. The refresh now runs 24 hours after the
// previous one, recorded next to the database, and never sooner than the
// 2-minute startup stagger.

func TestNextPlannerStatsRefresh(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		last time.Time
		want time.Duration
	}{
		{"never refreshed", time.Time{}, plannerStatsStagger},
		{"refreshed an hour ago", now.Add(-time.Hour), 23 * time.Hour},
		{"refreshed 23h59m ago: 1 minute left, raised to the stagger", now.Add(-(24*time.Hour - time.Minute)), plannerStatsStagger},
		{"refreshed two days ago", now.Add(-48 * time.Hour), plannerStatsStagger},
		{"stamp in the future", now.Add(time.Hour), plannerStatsInterval},
	}
	for _, c := range cases {
		if got := nextPlannerStatsRefresh(c.last, now); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
