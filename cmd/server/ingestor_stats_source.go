package main

import (
	"bytes"
	"database/sql"
	"os"
	"sync"
	"time"

	"github.com/meshcore-analyzer/store/handoff"
)

// The ingestor publishes its stats document to the ingestor_stats table
// (D27): the two binaries share no volume. statIngestorStats and
// readIngestorStats read that document for every reader, and the version
// lets their caches tell a new document from the one they decoded.
var ingestorStatsDB struct {
	mu      sync.Mutex
	db      *sql.DB // nil: no document
	fetched time.Time
	data    []byte
	version int64 // changes whenever data does
	err     error
}

// ingestorStatsDBTTL bounds the queries to one per interval however many
// readers poll; the ingestor writes about once a second.
const ingestorStatsDBTTL = 500 * time.Millisecond

// useIngestorStatsDB makes the readers use db's ingestor_stats table.
func useIngestorStatsDB(db *sql.DB) {
	ingestorStatsDB.mu.Lock()
	defer ingestorStatsDB.mu.Unlock()
	ingestorStatsDB.db = db
	ingestorStatsDB.fetched = time.Time{}
	ingestorStatsDB.data = nil
	ingestorStatsDB.version = 0
	ingestorStatsDB.err = nil
}

// fetchIngestorStatsDB returns the cached document, refreshed after the
// TTL. No database or no row is os.ErrNotExist.
func fetchIngestorStatsDB() (data []byte, version int64, err error) {
	c := &ingestorStatsDB
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return nil, 0, os.ErrNotExist
	}
	if time.Since(c.fetched) >= ingestorStatsDBTTL {
		d, found, err := handoff.IngestorStats(c.db)
		switch {
		case err != nil:
			c.err = err
		case !found:
			c.err = os.ErrNotExist
		default:
			c.err = nil
			if !bytes.Equal(d, c.data) {
				c.data = d
				c.version = time.Now().UnixNano()
			}
		}
		c.fetched = time.Now()
	}
	if c.err != nil {
		return nil, 0, c.err
	}
	return c.data, c.version, nil
}

// statIngestorStats returns a version of the stats document that changes
// with its content, and its size.
func statIngestorStats() (version, size int64, err error) {
	data, v, err := fetchIngestorStatsDB()
	return v, int64(len(data)), err
}

// readIngestorStats returns the stats document.
func readIngestorStats() ([]byte, error) {
	data, _, err := fetchIngestorStatsDB()
	return data, err
}
