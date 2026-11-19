package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"runtime"
	"time"

	"github.com/meshcore-analyzer/dbschema"
	"github.com/meshcore-analyzer/store/clientrx"
	"github.com/meshcore-analyzer/store/declregions"
)

// pruneBatchTransmissions bounds how many transmissions (and their child
// observations) one prune transaction deletes before it commits and
// releases the writer lock.
//
// Releasing between batches is the entire point. writerMu serialises every
// wrapped writer call, so while the prune holds it the MQTT ingest path is
// blocked. Go's sync.Mutex switches to FIFO handoff once a waiter has been
// blocked for 1ms (starvation mode), so an ingest goroutine queued behind
// the prune is served at the next batch boundary instead of after the whole
// retention day.
//
// The bound is on transmissions, but hold time scales with the rows actually
// deleted, and each transmission carries an unbounded number of observations.
// At ~16 observations per transmission a batch is ~4k row deletes and a few
// hundred milliseconds; an instance with a denser observation ratio gets a
// proportionally longer hold from the same batch size. 250 also keeps the
// commit count low (a 16k-transmission day is 64 transactions, not 16k).
const pruneBatchTransmissions = 250

// pruneAgedTransmissionIDs selects the next batch of transmissions older than
// the cutoff. Both statements of a batch embed it, so they resolve the same
// set: nothing modifies `transmissions` between them inside the transaction.
//
// The ORDER BY "first_seen, id" walks idx_transmissions_first_seen and keeps
// the LIMIT deterministic even when timestamps tie. The batch that finds
// nothing is the steady state whenever nothing has aged out, so it must not
// walk the whole table under writerMu.
// TestPruneAgedTransmissionIDsUsesFirstSeenIndex pins the plan.
const pruneAgedTransmissionIDs = `SELECT id FROM transmissions WHERE first_seen < ? ORDER BY first_seen, id LIMIT ?`

// The statements of one prune batch.
var pruneObservationRadiosBatch, pruneObservationsBatch, pruneTransmissionsBatch = transmissionDeleteStatements(pruneAgedTransmissionIDs)

// transmissionDeleteStatements returns the statements that delete the
// transmissions selected by sel together with the rows that point at them, in
// the order they must run. sel is the body of an IN (...) list: a subquery, or
// "?" for a single id. Every path that deletes transmissions (retention prune,
// content-hash merge) uses this so the child list lives in one place.
//
//   - observation_radios: sparse rx_radio_id rows of multi-radio observers
//     (#1869), keyed by the observation, so they go before the observations.
//   - observations: no CASCADE on transmission_id, and foreign keys are
//     enforced, so they go before the transmissions.
//   - advert_route_evidence and tx_rewrite_feed are ON DELETE CASCADE and
//     need no statement of their own.
func transmissionDeleteStatements(sel string) (radios, observations, transmissions string) {
	radios = `DELETE FROM observation_radios WHERE observation_id IN (
		SELECT id FROM observations WHERE transmission_id IN (` + sel + `))`
	observations = `DELETE FROM observations WHERE transmission_id IN (` + sel + `)`
	transmissions = `DELETE FROM transmissions WHERE id IN (` + sel + `)`
	return radios, observations, transmissions
}

// PruneOldPackets deletes transmissions (and their child observations)
// older than `days`. Returns count of transmissions deleted.
//
// Owned by the ingestor per #1283: the writer process is the only one
// allowed to write; previously this lived in cmd/server/db.go and raced
// ingestor INSERTs.
//
// Deletion is chunked into bounded transactions so ingest is never blocked
// for longer than a single batch. Deleting a whole retention day in one
// transaction held the writer lock for ~35s on a mesh doing ~260k
// observations/day, stalling MQTT ingest for the same duration.
//
// On error the transmissions deleted by already-committed batches are
// returned alongside it — those rows are gone, so reporting 0 would be
// wrong.
func (s *Store) PruneOldPackets(days int) (int64, error) {
	return s.pruneOldPackets(days, runtime.Gosched)
}

// The local scheduling action lets tests exercise ingestion at the committed
// batch boundary without replacing a global scheduler or writer lock.
func (s *Store) pruneOldPackets(days int, betweenBatches func()) (int64, error) {
	if days <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)

	var total int64
	for {
		var batch int64
		// Tagged for writer-perf visibility (#1340).
		err := s.WriterTx("prune_packets", func(tx *sql.Tx) error {
			if _, err := tx.Exec(pruneObservationRadiosBatch, cutoff, pruneBatchTransmissions); err != nil {
				return fmt.Errorf("prune observation radios: %w", err)
			}
			if _, err := tx.Exec(pruneObservationsBatch, cutoff, pruneBatchTransmissions); err != nil {
				return fmt.Errorf("prune observations: %w", err)
			}
			res, err := tx.Exec(pruneTransmissionsBatch, cutoff, pruneBatchTransmissions)
			if err != nil {
				return fmt.Errorf("prune transmissions: %w", err)
			}
			batch, _ = res.RowsAffected()
			return nil
		})
		if err != nil {
			return total, err
		}
		total += batch
		// A short batch proves nothing is left below the cutoff: the subquery
		// found fewer rows than it was allowed to take. Only a batch that came
		// back exactly full needs another pass.
		if batch < pruneBatchTransmissions {
			break
		}
		// A serial ingest consumer needs CPU to finish handling one packet and
		// submit its next write. Yield after the commit and writer-lock release,
		// before competing for another batch. This does not bound dense fanout
		// inside a single transaction.
		betweenBatches()
	}
	if total > 0 {
		log.Printf("[prune] deleted %d transmissions older than %d days", total, days)
	}
	return total, nil
}

// PruneOldClientReceptions deletes mobile client-RX coverage rows older than
// `days` (by rx_at), and client_observers (companion names) whose last_seen has
// aged out. This bounds the otherwise-unbounded client_receptions table the
// opt-in coverage feature feeds. 0 disables. Owned by the ingestor writer
// (#1283). Returns the number of client_receptions rows deleted.
func (s *Store) PruneOldClientReceptions(days int) (int64, error) {
	if days <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)

	var n int64
	err := s.WriterTx("prune_client_receptions", func(tx *sql.Tx) error {
		// Also drops companion name rows not refreshed within the window.
		var err error
		n, err = clientrx.NewWriter(s.db).PruneReceptions(tx, cutoff)
		return err
	})
	if err != nil {
		return 0, err
	}
	if n > 0 {
		log.Printf("[prune] deleted %d client_receptions older than %d days", n, days)
	}
	return n, nil
}

// PruneOldClientRxObservations deletes diagnostic client_rx_observations rows
// older than `days` (by rx_at). Unlike client_receptions this table is
// diagnostic, not archival, so it gets its own (typically shorter) window.
// 0 disables. Owned by the ingestor writer (#1283). rx_at on this table is
// stored at millisecond precision via rxTimeMillisLayout, not RFC3339 — the
// cutoff must be formatted the same way so lexicographic comparison against
// stored values stays correct.
func (s *Store) PruneOldClientRxObservations(days int) (int64, error) {
	if days <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(rxTimeMillisLayout)
	n, err := clientrx.NewWriter(s.db).PruneRxObservations(cutoff)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		log.Printf("[prune] deleted %d client_rx_observations older than %d days", n, days)
	}
	return n, nil
}

// PruneOldClientRfSamples deletes RF environment sample rows older than
// `days` (by sampled_at). Diagnostic, not archival, so it gets its own
// window, independent of clientRxDays/clientRxObsDays. 0 disables. Owned by
// the ingestor writer (#1283). sampled_at on this table is stored at
// millisecond precision via rxTimeMillisLayout, not RFC3339 — the cutoff
// must be formatted the same way so lexicographic comparison against
// stored values stays correct.
func (s *Store) PruneOldClientRfSamples(days int) (int64, error) {
	if days <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(rxTimeMillisLayout)
	n, err := clientrx.NewWriter(s.db).PruneRfSamples(cutoff)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		log.Printf("[prune] deleted %d client_rf_samples older than %d days", n, days)
	}
	return n, nil
}

// PruneOldClientDeclaredRegions deletes declared-region observation rows
// (node_declared_regions) older than `days` (by observed_at). Independent of
// clientRxDays/clientRxObsDays/clientRfDays. 0 disables. Owned by the
// ingestor writer (#1283). observed_at on this table is stored at
// millisecond precision via rxTimeMillisLayout, not RFC3339 — the cutoff
// must be formatted the same way so lexicographic comparison against
// stored values stays correct.
func (s *Store) PruneOldClientDeclaredRegions(days int) (int64, error) {
	if days <= 0 {
		return 0, nil
	}
	n, err := s.pruneOldClientDeclaredRegionsAt(time.Now().UTC().AddDate(0, 0, -days))
	if err != nil {
		return 0, err
	}
	if n > 0 {
		log.Printf("[prune] deleted %d node_declared_regions older than %d days", n, days)
	}
	return n, nil
}

// pruneOldClientDeclaredRegionsAt is the cutoff-instant seam behind
// PruneOldClientDeclaredRegions: it exists so tests can pin the cutoff
// deterministically instead of racing time.Now() to place a fixture row on a
// specific side of it.
func (s *Store) pruneOldClientDeclaredRegionsAt(cutoffInstant time.Time) (int64, error) {
	cutoff := cutoffInstant.Format(rxTimeMillisLayout)
	return declregions.NewWriter(s.db).Prune(cutoff)
}

// SoftDeleteBlacklistedObservers marks observers in the blacklist as
// inactive=1 so they are hidden from API responses. Owned by ingestor
// per #1287. Runs once at startup.
func (s *Store) SoftDeleteBlacklistedObservers(blacklist []string) {
	n, err := dbschema.SoftDeleteBlacklistedObservers(s.db, blacklist)
	if err != nil {
		log.Printf("[observer-blacklist] warning: soft-delete failed: %v", err)
		return
	}
	if n > 0 {
		log.Printf("[observer-blacklist] soft-deleted %d blacklisted observer(s)", n)
	}
}

// PruneNeighborEdges deletes rows older than maxAgeDays from
// neighbor_edges. Owned by the ingestor per #1287 (was in cmd/server).
// Returns DB rows deleted.
func (s *Store) PruneNeighborEdges(maxAgeDays int) (int64, error) {
	if maxAgeDays <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().Add(-time.Duration(maxAgeDays) * 24 * time.Hour).Format(time.RFC3339)
	res, err := s.db.Exec("DELETE FROM neighbor_edges WHERE last_seen < ?", cutoff)
	if err != nil {
		return 0, fmt.Errorf("prune neighbor_edges: %w", err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		log.Printf("[neighbor-prune] removed %d DB rows older than %d days", n, maxAgeDays)
	}
	return n, nil
}

// extractPubkeyFromAdvertJSON parses an ADVERT decoded_json blob and
// returns the pubKey field, or "" if absent/invalid.
func extractPubkeyFromAdvertJSON(s string) string {
	if s == "" {
		return ""
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return ""
	}
	if v, ok := m["pubKey"].(string); ok {
		return v
	}
	return ""
}

// extractPubkeyFromAnonReqJSON parses an ANON_REQ decoded_json blob and
// returns the ephemeralPubKey field, or "" if absent/invalid (#1777).
// ANON_REQ carries the sender's full Ed25519 ephemeral pubkey — the same
// trust level as ADVERT's pubKey — unlike REQ/RESP/PATH/TXT, which only
// carry a 1-byte truncated hash of the originator.
func extractPubkeyFromAnonReqJSON(s string) string {
	if s == "" {
		return ""
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return ""
	}
	if v, ok := m["ephemeralPubKey"].(string); ok {
		return v
	}
	return ""
}

// PruneOldClientNodeNames deletes node-name observation rows
// (client_node_names) older than `days` (by observed_at). 0 disables. Same
// millisecond cutoff format as PruneOldClientDeclaredRegions.
func (s *Store) PruneOldClientNodeNames(days int) (int64, error) {
	if days <= 0 {
		return 0, nil
	}
	n, err := s.pruneOldClientNodeNamesAt(time.Now().UTC().AddDate(0, 0, -days))
	if err != nil {
		return 0, err
	}
	if n > 0 {
		log.Printf("[prune] deleted %d client_node_names older than %d days", n, days)
	}
	return n, nil
}

// pruneOldClientNodeNamesAt is the cutoff-instant seam behind
// PruneOldClientNodeNames, so tests can pin the cutoff.
func (s *Store) pruneOldClientNodeNamesAt(cutoffInstant time.Time) (int64, error) {
	cutoff := cutoffInstant.Format(rxTimeMillisLayout)
	res, err := s.db.Exec(`DELETE FROM client_node_names WHERE observed_at < ?`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("prune client_node_names: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}
