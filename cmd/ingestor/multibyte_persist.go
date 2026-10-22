package main

import (
	"encoding/json"
	"log"

	"github.com/meshcore-analyzer/store/handoff"
)

// MultibyteCapPersistStats holds counts for /api/healthz exposure / logging.
type MultibyteCapPersistStats struct {
	ReadEntries     int   // entries read from snapshot
	UpdatedActive   int64 // rows updated in nodes
	UpdatedInactive int64 // rows updated in inactive_nodes
	Skipped         int   // entries skipped (status=="unknown")
}

// mbcapEntry is one node's multi-byte capability in the server's snapshot
// (the mbcap_snapshot table's entries). Status is the human label
// ("confirmed", "suspected", "unknown"); multibyteStatusToInt maps it to the
// DB sup integer.
type mbcapEntry struct {
	PublicKey string `json:"public_key"`
	Status    string `json:"status"`
	Evidence  string `json:"evidence,omitempty"`
}

// RunMultibyteCapPersist consumes the latest multi-byte capability snapshot
// published by the server (the mbcap_snapshot table) and persists it to
// nodes / inactive_nodes. Owned by the ingestor per #1287: the server is
// read-only since #1289 and cannot UPDATE these columns itself.
//
// INVARIANT (canonical owner): multibyte_sup / multibyte_evidence are
// derived/cached columns. The server COMPUTES the value during its
// analytics cycle (from observed packets) and publishes a snapshot;
// this function is the ONLY runtime path that mutates those columns.
// The server MUST NOT execute any UPDATE on nodes.multibyte_* — see
// cmd/server/readonly_invariant_test.go for the enforcement.
//
// Data-destruction guard: entries with Status=="unknown" (sup==0) are
// NEVER persisted — we never overwrite a previously confirmed/suspected
// DB value with a snapshot blank. Same guarantee the original
// server-side helper enforced before relocation.
//
// Safe to call from a ticker; no-op when no snapshot has been published
// (cold start), when the snapshot is empty, or when it is malformed (#1386).
func (s *Store) RunMultibyteCapPersist() (MultibyteCapPersistStats, error) {
	var stats MultibyteCapPersistStats
	_, raw, ok, err := handoff.Mbcap(s.db)
	if err != nil {
		log.Printf("[multibyte-persist] read snapshot: %v (no-op)", err)
		return stats, nil
	}
	if !ok {
		// The steady state until the server's first analytics cycle completes.
		return stats, nil
	}
	var entries []mbcapEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		// Operator-actionable, but a corrupt snapshot must not stop the
		// maintenance loop.
		log.Printf("[multibyte-persist] malformed snapshot (no-op): %v", err)
		return stats, nil
	}
	stats.ReadEntries = len(entries)
	if len(entries) == 0 {
		return stats, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return stats, err
	}
	defer tx.Rollback() //nolint:errcheck
	// Combined dispatch: each pubkey lives in exactly one of nodes /
	// inactive_nodes. The pre-#1386 implementation issued one UPDATE
	// against each table per entry — 50% guaranteed-empty. We now
	// look up the table once, then issue the matching UPDATE.
	// One indexed membership probe per entry picks the table, avoiding
	// the guaranteed-miss second UPDATE.
	batch, err := s.nodesWriter.BeginMultibyte(tx)
	if err != nil {
		return stats, err
	}
	defer batch.Close()

	for _, e := range entries {
		sup := multibyteStatusToInt(e.Status)
		if sup == 0 {
			stats.Skipped++
			continue
		}
		active, n, err := batch.Apply(e.PublicKey, sup, e.Evidence)
		if err != nil || n == 0 {
			continue
		}
		if active {
			stats.UpdatedActive += n
		} else {
			stats.UpdatedInactive += n
		}
	}
	if err := tx.Commit(); err != nil {
		return stats, err
	}
	if stats.UpdatedActive+stats.UpdatedInactive > 0 {
		log.Printf("[multibyte-persist] applied snapshot: %d entries (%d skipped); updated %d active + %d inactive nodes",
			stats.ReadEntries, stats.Skipped, stats.UpdatedActive, stats.UpdatedInactive)
	}
	return stats, nil
}

// multibyteStatusToInt mirrors the mapping the server used before relocation.
// 0 = unknown (never persisted), 1 = suspected, 2 = confirmed.
func multibyteStatusToInt(status string) int {
	switch status {
	case "confirmed":
		return 2
	case "suspected":
		return 1
	default:
		return 0
	}
}
