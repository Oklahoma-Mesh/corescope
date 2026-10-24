package main

import (
	"runtime"
	"time"
)

// gcPauseWindowLen is the window the perf page's GC pause card covers. Fixed
// for now; a customizer setting later if it ever needs tuning.
const gcPauseWindowLen = time.Hour

// gcPauseWindow sums the stop-the-world GC pauses that ended in the window
// before now, from the ring of the last 256 pauses MemStats keeps (PauseNs,
// PauseEnd). When more than 256 collections ran in the window, the oldest
// fell out of the ring: covered is then how far back the sum reaches, less
// than window. Otherwise covered is window.
func gcPauseWindow(m *runtime.MemStats, now time.Time, window time.Duration) (pause time.Duration, count int, covered time.Duration) {
	cutoff := uint64(now.Add(-window).UnixNano())
	n := len(m.PauseNs)
	if int(m.NumGC) < n {
		n = int(m.NumGC)
	}
	for i := 0; i < n; i++ {
		idx := (int(m.NumGC) - 1 - i) % len(m.PauseNs)
		end := m.PauseEnd[idx]
		if end < cutoff {
			return pause, count, window
		}
		pause += time.Duration(m.PauseNs[idx])
		count++
	}
	if int(m.NumGC) <= len(m.PauseNs) {
		return pause, count, window // every collection since start is in the sum
	}
	oldest := m.PauseEnd[(int(m.NumGC)-n)%len(m.PauseNs)]
	return pause, count, now.Sub(time.Unix(0, int64(oldest)))
}
