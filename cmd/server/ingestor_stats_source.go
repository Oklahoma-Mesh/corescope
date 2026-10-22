package main

import (
	"bytes"
	"database/sql"
	"os"
	"sync"
	"time"

	"github.com/meshcore-analyzer/store/handoff"
)

// On Postgres the ingestor publishes its stats document to the
// ingestor_stats table instead of the file at IngestorStatsPath(): the two
// binaries share no volume there (M3). statIngestorStats and
// readIngestorStats stand in for os.Stat and os.ReadFile of that file in
// every reader, so their caches keep working on either.
var ingestorStatsDB struct {
	mu      sync.Mutex
	db      *sql.DB // nil: read the file
	fetched time.Time
	data    []byte
	version int64 // changes whenever data does, like the file's mtime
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
// TTL; ok false means the file is in use. A missing row is os.ErrNotExist,
// as a missing file is.
func fetchIngestorStatsDB() (data []byte, version int64, ok bool, err error) {
	c := &ingestorStatsDB
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return nil, 0, false, nil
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
		return nil, 0, true, c.err
	}
	return c.data, c.version, true, nil
}

// statIngestorStats is os.Stat of the stats document: a version that
// changes with its content (the file's mtime) and its size.
func statIngestorStats(path string) (version, size int64, err error) {
	if data, v, ok, err := fetchIngestorStatsDB(); ok {
		return v, int64(len(data)), err
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	return info.ModTime().UnixNano(), info.Size(), nil
}

// readIngestorStats is os.ReadFile of the stats document; readFile reads
// the file when that is in use.
func readIngestorStats(path string, readFile func(string) ([]byte, error)) ([]byte, error) {
	if data, _, ok, err := fetchIngestorStatsDB(); ok {
		return data, err
	}
	return readFile(path)
}
