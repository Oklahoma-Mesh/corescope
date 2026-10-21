package main

import (
	"log"
	"sync"

	"github.com/meshcore-analyzer/store/dialect"
	"github.com/meshcore-analyzer/store/rewritefeed"
)

// tx_rewrite_feed (#2107) is the ingestor's change feed for transmissions it
// rewrote in place: a GRP_TXT it can now decrypt, a transport scope it can now
// name (cmd/ingestor/key_backfill.go). IngestNewFromDB only ever looks at
// id > maxTxID, so without this feed a rewritten row stayed stale in memory
// until the next restart.
//
// Same shape as advert_route_evidence: the table is optional (an older
// ingestor never creates it), so absence is re-probed rather than cached, and
// the server tails it with its own cursor captured before Load. A feed row
// carries only the transmission id; the current values are read from
// transmissions, so replaying a row is harmless and the newest write wins.

// txRewriteFeedPresent reports whether the ingestor has created the feed.
func (db *DB) txRewriteFeedPresent() bool {
	if db == nil || db.conn == nil {
		return false
	}
	if db.txRewriteFeedTable.Load() {
		return true
	}
	if !db.rewriteFeed().Present() {
		return false
	}
	db.txRewriteFeedTable.Store(true)
	return true
}

// rewriteFeed returns the tx_rewrite_feed query layer over this read-only
// connection. It holds no state, so building one per call costs nothing.
func (db *DB) rewriteFeed() *rewritefeed.Reader {
	return rewritefeed.NewReader(db.conn, dialect.SQLite)
}

// pollTxRewrites applies up to limit feed rows to the in-memory store. A
// transmission the store does not hold (evicted, or outside the loaded
// window) is skipped: if it is ever loaded again it is read fresh from the DB.
// A failed read leaves the cursor where it was, so the next poll retries.
func (s *PacketStore) pollTxRewrites(limit int) error {
	s.txRewriteMu.Lock()
	defer s.txRewriteMu.Unlock()
	if !s.db.txRewriteFeedPresent() {
		return nil
	}
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	batch, err := s.db.rewriteFeed().Tail(s.txRewriteCursor, limit, s.db.hasScopeName)
	if err != nil || len(batch) == 0 {
		return err
	}

	channelChanged := false
	s.mu.Lock()
	for _, r := range batch {
		s.txRewriteCursor = r.ID
		tx := s.byTxID[r.TxID]
		if tx == nil {
			continue
		}
		if r.Decoded.Valid && r.Decoded.String != tx.DecodedJSON {
			tx.DecodedJSON = r.Decoded.String
			// ParsedDecoded caches behind a sync.Once; reset both under the
			// write lock so the next reader parses the new JSON.
			tx.decodedOnce = sync.Once{}
			tx.parsedDecoded = nil
			s.trackedBytes += rechargeTx(tx)
			if tx.PayloadType != nil && *tx.PayloadType == PayloadGRP_TXT {
				channelChanged = true
			}
		}
		if s.db.hasScopeName && r.Scope.Valid && (tx.ScopeName == nil || *tx.ScopeName != r.Scope.String) {
			v := r.Scope.String
			tx.ScopeName = &v
		}
	}
	s.mu.Unlock()

	if channelChanged {
		s.invalidateCachesFor(cacheInvalidation{hasChannelData: true})
	}
	return nil
}

func (s *PacketStore) refreshTxRewrites() {
	if err := s.pollTxRewrites(500); err != nil {
		log.Printf("[store] tx rewrite feed poll: %v", err)
	}
}
