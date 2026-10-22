package main

import (
	"sync/atomic"
	"testing"
	"time"
)

// #1483 follow-up: assert the recompute interval is actually honored.
// Without this, changing 5min → 5hr in code would silently still tick
// every 5min and no test would catch it.
func TestNeighborGraphCacheRecomputerHonorsInterval(t *testing.T) {
	s := &Server{
		computeNeighborGraphResponseFn: func(minCount int, minScore float64, region, role string) NeighborGraphResponse {
			return NeighborGraphResponse{}
		},
	}
	// Count successful rebuilds via the at-timestamp swaps.
	var rebuilds atomic.Int32
	stop := make(chan struct{})
	// Wrap the recompute call by patching: easiest is to count from
	// the swapped entry pointer. Use a small interval and watch for
	// at least 3 ticks within a bounded wall-clock budget.
	go func() {
		var lastAt time.Time
		for {
			select {
			case <-stop:
				return
			default:
				if e := s.neighborGraphCache.ptr.Load(); e != nil && !e.at.Equal(lastAt) {
					rebuilds.Add(1)
					lastAt = e.at
				}
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()
	// 10ms interval, run for ~120ms → expect ~12 rebuilds. Assert ≥ 3
	// to keep the test robust against scheduling jitter.
	s.startNeighborGraphRecomputer(10*time.Millisecond, stop)
	time.Sleep(120 * time.Millisecond)
	close(stop)
	got := rebuilds.Load()
	if got < 3 {
		t.Fatalf("expected ≥3 rebuilds with 10ms interval over 120ms, got %d", got)
	}
}

// The first rebuild can run before the startup load has filled the store
// (seen as a graph with a third fewer nodes for the first interval): the
// recomputer rebuilds again as soon as the load is done, not one interval
// later.
func TestNeighborGraphCacheRebuildsWhenStartupLoadIsDone(t *testing.T) {
	var built atomic.Int32
	s := &Server{
		store: NewPacketStore(setupTestDB(t), nil),
		computeNeighborGraphResponseFn: func(minCount int, minScore float64, region, role string) NeighborGraphResponse {
			built.Add(1)
			return NeighborGraphResponse{}
		},
	}
	stop := make(chan struct{})
	defer close(stop)
	s.startNeighborGraphRecomputer(time.Hour, stop)
	// Each rebuild computes the response shapes it caches, so count calls
	// before and after, not rebuilds.
	waitAbove := func(n int32) bool {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if built.Load() > n {
				return true
			}
			time.Sleep(2 * time.Millisecond)
		}
		return false
	}
	if !waitAbove(0) {
		t.Fatal("no first rebuild")
	}
	time.Sleep(50 * time.Millisecond)
	first := built.Load()
	time.Sleep(50 * time.Millisecond)
	if n := built.Load(); n != first {
		t.Fatalf("rebuilt again (%d to %d calls) before the load finished and an hour before the next tick", first, n)
	}
	s.store.signalStartupLoadDone()
	if !waitAbove(first) {
		t.Fatal("no rebuild after the startup load finished")
	}
}
