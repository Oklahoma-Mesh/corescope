package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/meshcore-analyzer/pgconn"
	"github.com/meshcore-analyzer/store/handoff"
)

// handoffWriter is the server's only writable Postgres connection (M3). It
// writes the handoff tables and nothing else: a confirmed geo-prune for the
// ingestor, the multi-byte capability snapshot, and the geo_filter setting.
// Measurement data stays out of reach (#1283): the analyzer sessions of *DB
// are read-only, and these three methods are all this type offers
// (TestHandoffWriterIsNarrow).
type handoffWriter struct {
	db *sql.DB
}

func openHandoffWriter(dsn string) (*handoffWriter, error) {
	db, err := pgconn.Open(dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return &handoffWriter{db: db}, nil
}

// EnqueuePrune records a confirmed geo-prune for the ingestor.
func (h *handoffWriter) EnqueuePrune(r handoff.PruneRequest) error {
	return handoff.EnqueuePrune(h.db, r)
}

// PublishMbcap replaces the multi-byte capability snapshot.
func (h *handoffWriter) PublishMbcap(entries interface{}) error {
	b, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	return handoff.PublishMbcap(h.db, time.Now(), b)
}

// SaveGeoFilter stores the geo_filter setting; nil removes the filter.
func (h *handoffWriter) SaveGeoFilter(gf *GeoFilterConfig) error {
	b, err := json.Marshal(gf)
	if err != nil {
		return err
	}
	return handoff.SaveSetting(h.db, handoff.SettingGeoFilter, b, time.Now())
}

// newPruneID returns a random hex id for a prune request.
func newPruneID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// A time-based id keeps callers free of a crypto/rand failure path;
		// a collision stays negligible in practice.
		return fmt.Sprintf("%016x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func (h *handoffWriter) close() {
	if err := h.db.Close(); err != nil {
		log.Printf("[handoff] close: %v", err)
	}
}
