package main

// Regression for #2547: with packetStore.maxMemoryMB set, the chunked startup
// load sized its window as if every transmission had ten observations. A mesh
// with more observers per transmission loaded the same number of
// transmissions and several times the bytes. The window must follow the
// observations actually in it.

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// createFanOutDB writes numTx transmissions, id N being (numTx-N) minutes old,
// with obsFor(id) observations each, every one from a different observer.
// Row sizes are near the ones estimateStoreTxBytesTypical assumes.
func createFanOutDB(tb testing.TB, numTx int, obsFor func(id int) int) (*fixtureDB, time.Time) {
	tb.Helper()
	f := newFixtureDB(tb)
	maxObs := 0
	for id := 1; id <= numTx; id++ {
		if n := obsFor(id); n > maxObs {
			maxObs = n
		}
	}
	for o := 1; o <= maxObs; o++ {
		f.observer(tb, o, fmt.Sprintf("observer-pubkey-%04d", o), fmt.Sprintf("Observer %04d", o), "")
	}
	rawHex := strings.Repeat("ab", 24)
	pad := strings.Repeat("x", 150)
	now := time.Now().UTC().Truncate(time.Second)
	f.fill(tb, func(w *fixtureWriter) {
		for id := 1; id <= numTx; id++ {
			at := now.Add(-time.Duration(numTx-id) * time.Minute)
			w.tx(fixtureTx{ID: id, RawHex: rawHex, Hash: fmt.Sprintf("%016x", id), FirstSeen: at.Format(time.RFC3339),
				PayloadType: 4, PayloadVersion: 1, Decoded: fmt.Sprintf(`{"pubKey":"pk%08d","text":"%s"}`, id, pad)})
			for o := 1; o <= obsFor(id); o++ {
				w.obs(fixtureObs{TxID: id, Observer: o, Direction: "RX", SNR: -10, RSSI: -80, Score: 5,
					Path: `["aa","bb","cc"]`, Timestamp: at.Unix()})
			}
		}
	})
	return f, now
}

type fanOutLoad struct {
	store   *PacketStore
	txs     int
	tracked int64
	elapsed time.Duration
}

// loadFanOut cold-loads a createFanOutDB database under maxMemoryMB and checks
// what holds whatever the fan-out: the newest rows are the ones kept, the
// poller resumes from the newest id, and the cap edge is the newest row left
// out, so older data goes to SQL.
func loadFanOut(t *testing.T, numTx, maxMemoryMB int, obsFor func(id int) int) fanOutLoad {
	t.Helper()
	f, now := createFanOutDB(t, numTx, obsFor)
	db := f.open(t)
	store := NewPacketStore(db, &PacketStoreConfig{})
	store.maxMemoryMB = maxMemoryMB
	t0 := time.Now()
	// Chunk size that does not divide the window, so the stop is mid-walk.
	if err := store.LoadChunked(700); err != nil {
		t.Fatalf("LoadChunked: %v", err)
	}
	elapsed := time.Since(t0)

	n := len(store.packets)
	if n >= numTx {
		t.Fatalf("loaded %d of %d transmissions, want the memory cap to apply", n, numTx)
	}
	minID, maxID := numTx+1, 0
	for _, tx := range store.packets {
		if tx.ID < minID {
			minID = tx.ID
		}
		if tx.ID > maxID {
			maxID = tx.ID
		}
	}
	if maxID != numTx {
		t.Errorf("newest loaded id = %d, want %d", maxID, numTx)
	}
	if want := numTx - n + 1; minID != want {
		t.Errorf("oldest loaded id = %d, want %d (the newest %d ids, contiguous)", minID, want, n)
	}
	p := &Poller{db: db, store: store}
	if lastID, _ := p.startCursors(); lastID != numTx {
		t.Errorf("poll cursor after load = %d, want the newest id %d", lastID, numTx)
	}
	// Newest row left out: id numTx-n, n minutes old.
	wantEdge := now.Add(-time.Duration(n) * time.Minute).Format(time.RFC3339)
	if store.loadCapEdge != wantEdge {
		t.Errorf("loadCapEdge = %q, want %q (first_seen of the newest row left out)", store.loadCapEdge, wantEdge)
	}
	store.mu.RLock()
	tracked := store.trackedBytes
	store.mu.RUnlock()
	return fanOutLoad{store: store, txs: n, tracked: tracked, elapsed: elapsed}
}

// fanOutBudgetTolerance is how far over the budget the tracked bytes of a
// capped load may land. Admission prices rows with
// estimateStoreTxBytesTypical, not their real string lengths, so a few
// percent either way is expected; the bug was a factor of two and more.
const fanOutBudgetTolerance = 1.15

func checkWithinBudget(t *testing.T, name string, l fanOutLoad, maxMemoryMB int) {
	t.Helper()
	budget := int64(maxMemoryMB) * 1048576
	if limit := int64(float64(budget) * fanOutBudgetTolerance); l.tracked > limit {
		t.Errorf("%s: %d transmissions track %.1f MiB, over the %d MiB budget (limit %.1f MiB with tolerance)",
			name, l.txs, float64(l.tracked)/1048576, maxMemoryMB, float64(limit)/1048576)
	}
}

// Same transmissions, 2 versus 40 observations each: the admitted window must
// shrink with the fan-out and the tracked bytes must stay within the budget.
func TestLoadChunked_MemoryCapFollowsFanOut_2547(t *testing.T) {
	const numTx, maxMemoryMB = 6000, 32
	budget := int64(maxMemoryMB) * 1048576

	sparse := loadFanOut(t, numTx, maxMemoryMB, func(int) int { return 2 })
	dense := loadFanOut(t, numTx, maxMemoryMB, func(int) int { return 40 })
	for _, c := range []struct {
		name string
		l    fanOutLoad
	}{{"2 obs/tx", sparse}, {"40 obs/tx", dense}} {
		t.Logf("%s: admitted %d transmissions, %d observations, %.1f MiB tracked of %d MiB, load %v",
			c.name, c.l.txs, c.l.store.totalObs, float64(c.l.tracked)/1048576, maxMemoryMB, c.l.elapsed)
		checkWithinBudget(t, c.name, c.l, maxMemoryMB)
	}
	if dense.txs >= sparse.txs {
		t.Errorf("admitted %d transmissions at 40 obs/tx and %d at 2 obs/tx, want fewer at the higher fan-out", dense.txs, sparse.txs)
	}
	// The window must not collapse either: the dense load should use most of
	// the budget, and stay above the 1000-transmission floor on its own.
	if dense.txs <= 1000 {
		t.Errorf("dense load admitted %d transmissions, want more than the 1000 floor", dense.txs)
	}
	if dense.tracked < budget*7/10 {
		t.Errorf("dense load tracks %.1f MiB, want at least 70%% of the %d MiB budget", float64(dense.tracked)/1048576, maxMemoryMB)
	}
	// A low fan-out never admits more than the ten-observation estimate did.
	if legacy := int(budget / estimateStoreTxBytesTypical(10)); sparse.txs > legacy {
		t.Errorf("sparse load admitted %d transmissions, want at most %d", sparse.txs, legacy)
	}
}

// Fan-out is not uniform: the newest 1000 transmissions carry 2 observations
// and the older ones 40. The window must reach past the sparse rows and stop
// where the bytes run out, wherever the density changes inside it.
func TestLoadChunked_MemoryCapMixedFanOut_2547(t *testing.T) {
	const numTx, maxMemoryMB, sparseNewest = 6000, 32, 1000
	budget := int64(maxMemoryMB) * 1048576
	l := loadFanOut(t, numTx, maxMemoryMB, func(id int) int {
		if id > numTx-sparseNewest {
			return 2
		}
		return 40
	})
	t.Logf("mixed: admitted %d transmissions, %d observations, %.1f MiB tracked of %d MiB",
		l.txs, l.store.totalObs, float64(l.tracked)/1048576, maxMemoryMB)
	checkWithinBudget(t, "mixed", l, maxMemoryMB)
	if l.txs <= sparseNewest {
		t.Errorf("admitted %d transmissions, want the window to reach past the %d sparse ones into the dense rows", l.txs, sparseNewest)
	}
	if l.tracked < budget*7/10 {
		t.Errorf("tracks %.1f MiB, want at least 70%% of the %d MiB budget", float64(l.tracked)/1048576, maxMemoryMB)
	}
}

// The 1000-transmission floor still holds when the budget alone would admit
// fewer.
func TestLoadChunked_MemoryCapFloorAtHighFanOut_2547(t *testing.T) {
	l := loadFanOut(t, 1200, 1, func(int) int { return 40 })
	if l.txs != 1000 {
		t.Errorf("admitted %d transmissions, want the 1000 floor", l.txs)
	}
}
