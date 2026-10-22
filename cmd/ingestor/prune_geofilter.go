// Package main: ingestor-side processor for the prune requests queued by the
// read-only server in prune_requests (D27).
//
// The server never writes measurement data (#1283/#1289), so it queues the
// request and the ingestor runs the DELETE here.
package main

import (
	"fmt"
	"log"
	"time"

	"github.com/meshcore-analyzer/store/handoff"
)

// DeleteNodesByPubkeys deletes nodes by public key. Returns the count deleted.
// Only the ingestor calls this (server has no write handle).
func (s *Store) DeleteNodesByPubkeys(pubkeys []string) (int64, error) {
	if len(pubkeys) == 0 {
		return 0, nil
	}
	// Chunk to keep each statement's parameter list bounded.
	const chunk = 500
	var total int64
	for start := 0; start < len(pubkeys); start += chunk {
		end := start + chunk
		if end > len(pubkeys) {
			end = len(pubkeys)
		}
		batch := pubkeys[start:end]
		// Cascade cleanup: a node row carries the canonical identity, but
		// observations/transmissions reference the pubkey too via observer
		// metadata and originator fields. There are no FK constraints in
		// the current schema (#669 review note), so we explicitly clear
		// the most obvious follow-on rows that would otherwise become
		// orphans visible to operators.
		//
		// Conservative scope: only the `nodes` row is removed here. The
		// referenced observation/transmission history is retained for
		// audit; operators can run the regular packet-retention prune to
		// age it out. If a future schema introduces FKs, revisit.
		n, err := s.nodesWriter.DeleteKeys(batch)
		if err != nil {
			return total, fmt.Errorf("delete batch [%d:%d]: %w", start, end, err)
		}
		total += n
	}
	return total, nil
}

// RunPendingPruneRequests processes the geo-prune requests the server
// queued in prune_requests. Each request is honored verbatim — the server is
// responsible for the TOCTOU snapshot (only pubkeys that were still outside
// the geofilter at confirm time). After running DELETE, the ingestor records
// the result on the request's row.
//
// Safe to call from a ticker — no-op when the queue is empty.
func (s *Store) RunPendingPruneRequests() {
	reqs, err := handoff.PendingPrunes(s.db)
	if err != nil {
		log.Printf("[prune-queue] list pending failed: %v", err)
		return
	}
	for _, req := range reqs {
		log.Printf("[prune-queue] processing request %s: %d pubkey(s) (%s)", req.ID, len(req.Pubkeys), req.Reason)
		start := time.Now()
		deleted, derr := s.DeleteNodesByPubkeys(req.Pubkeys)
		res := handoff.PruneResult{ID: req.ID, RequestedAt: req.RequestedAt, CompletedAt: time.Now().UTC(), Deleted: deleted}
		if derr != nil {
			res.Error = derr.Error()
			log.Printf("[prune-queue] request %s FAILED after %s: %v", req.ID, time.Since(start), derr)
		} else {
			log.Printf("[prune-queue] request %s deleted %d node(s) in %s", req.ID, deleted, time.Since(start))
		}
		if werr := handoff.CompletePrune(s.db, res); werr != nil {
			log.Printf("[prune-queue] write result for %s failed: %v", req.ID, werr)
		}
	}
}
