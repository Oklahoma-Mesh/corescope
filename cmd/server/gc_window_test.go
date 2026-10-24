package main

import (
	"runtime"
	"testing"
	"time"
)

// fakeGCs fills a MemStats ring the way the runtime does: collection k (from 0)
// sits at index k%256, ended at ends[k] with a pause of pauses[k].
func fakeGCs(ends []time.Time, pauses []time.Duration) *runtime.MemStats {
	m := &runtime.MemStats{NumGC: uint32(len(ends))}
	for k := range ends {
		m.PauseEnd[k%256] = uint64(ends[k].UnixNano())
		m.PauseNs[k%256] = uint64(pauses[k])
	}
	return m
}

func TestGCPauseWindow(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)

	t.Run("no collections", func(t *testing.T) {
		pause, count, covered := gcPauseWindow(&runtime.MemStats{}, now, time.Hour)
		if pause != 0 || count != 0 || covered != time.Hour {
			t.Fatalf("got %v %d %v", pause, count, covered)
		}
	})

	t.Run("only pauses inside the window count", func(t *testing.T) {
		m := fakeGCs(
			[]time.Time{now.Add(-3 * time.Hour), now.Add(-61 * time.Minute), now.Add(-59 * time.Minute), now.Add(-time.Minute)},
			[]time.Duration{9 * time.Millisecond, 7 * time.Millisecond, 200 * time.Microsecond, 100 * time.Microsecond},
		)
		pause, count, covered := gcPauseWindow(m, now, time.Hour)
		if pause != 300*time.Microsecond || count != 2 || covered != time.Hour {
			t.Fatalf("got %v %d %v", pause, count, covered)
		}
	})

	t.Run("ring wrapped, window still reached", func(t *testing.T) {
		// 600 collections a minute apart: the ring holds the last 256 (4h16m).
		var ends []time.Time
		var pauses []time.Duration
		for k := 0; k < 600; k++ {
			ends = append(ends, now.Add(-time.Duration(599-k)*time.Minute))
			pauses = append(pauses, time.Millisecond)
		}
		pause, count, covered := gcPauseWindow(fakeGCs(ends, pauses), now, time.Hour)
		// Ends at -59m..0m are inside; -60m is exactly the cutoff and counts too.
		if count != 61 || pause != 61*time.Millisecond || covered != time.Hour {
			t.Fatalf("got %v %d %v", pause, count, covered)
		}
	})

	t.Run("ring wrapped inside the window", func(t *testing.T) {
		// 300 collections 10 s apart: the oldest kept ended 255*10 s ago (42m30s),
		// so the sum covers only that far back.
		var ends []time.Time
		var pauses []time.Duration
		for k := 0; k < 300; k++ {
			ends = append(ends, now.Add(-time.Duration(299-k)*10*time.Second))
			pauses = append(pauses, 100*time.Microsecond)
		}
		pause, count, covered := gcPauseWindow(fakeGCs(ends, pauses), now, time.Hour)
		if count != 256 || pause != 25600*time.Microsecond || covered != 2550*time.Second {
			t.Fatalf("got %v %d %v", pause, count, covered)
		}
	})
}
