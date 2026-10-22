package main

import (
	"testing"
	"time"

	"github.com/meshcore-analyzer/prunequeue"
	"github.com/meshcore-analyzer/store/handoff"
)

func TestRunPendingPruneRequests(t *testing.T) {
	store := newTestStore(t)

	// Seed two nodes; one will be pruned, one will be kept.
	if _, err := store.db.Exec(`INSERT INTO nodes (public_key, name, role, lat, lon, last_seen, first_seen)
		VALUES ('aaaa', 'gone', 'companion', 1.0, 1.0, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z'),
		       ('bbbb', 'kept', 'companion', 2.0, 2.0, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// The server's request arrives through prune_requests on Postgres (D27).
	id := prunequeue.NewID()
	if err := handoff.EnqueuePrune(store.db, handoff.PruneRequest{
		ID:          id,
		RequestedAt: time.Now().UTC(),
		Reason:      "geo-prune-test",
		Pubkeys:     []string{"aaaa"},
	}); err != nil {
		t.Fatalf("EnqueuePrune: %v", err)
	}

	store.RunPendingPruneRequests()

	// Request answered: no longer pending, result present.
	res, pending, err := handoff.PruneStatus(store.db, id)
	if err != nil || res == nil {
		t.Fatalf("PruneStatus: res=%v pending=%v err=%v", res, pending, err)
	}
	if res.Deleted != 1 {
		t.Errorf("expected Deleted=1, got %d", res.Deleted)
	}
	if res.Error != "" {
		t.Errorf("unexpected error: %s", res.Error)
	}
	if reqs, err := handoff.PendingPrunes(store.db); err != nil || len(reqs) != 0 {
		t.Errorf("request should have been consumed: pending=%v err=%v", reqs, err)
	}

	// Verify DB state: aaaa gone, bbbb kept.
	var n int
	store.db.QueryRow("SELECT COUNT(*) FROM nodes WHERE public_key='aaaa'").Scan(&n)
	if n != 0 {
		t.Errorf("expected 'aaaa' deleted, got count=%d", n)
	}
	store.db.QueryRow("SELECT COUNT(*) FROM nodes WHERE public_key='bbbb'").Scan(&n)
	if n != 1 {
		t.Errorf("expected 'bbbb' kept, got count=%d", n)
	}
}

func TestRunPendingPruneRequests_EmptyQueueIsNoop(t *testing.T) {
	store := newTestStore(t)
	// Must not panic / error on empty queue.
	store.RunPendingPruneRequests()
}
