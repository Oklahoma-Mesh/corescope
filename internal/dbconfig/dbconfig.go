// Package dbconfig provides the shared DBConfig struct used by both the server
// and ingestor binaries: the backend (SQLite file or Postgres), SQLite vacuum
// and maintenance settings (#919, #921) and startup loading.
package dbconfig

// DBConfig controls SQLite vacuum and maintenance behavior (#919).
type DBConfig struct {
	VacuumOnStartup        bool `json:"vacuumOnStartup"`        // one-time full VACUUM on startup if auto_vacuum is not INCREMENTAL
	IncrementalVacuumPages int  `json:"incrementalVacuumPages"` // pages returned to OS per reaper cycle (default 1024)
	AnalysisLimit          int  `json:"analysisLimit"`          // index rows ANALYZE visits per index (default 10000); negative disables the planner stats refresh (#2058)

	// Load controls chunked startup loading (#1009).
	Load *LoadConfig `json:"load,omitempty"`

	// Postgres, when set, is the connection string of a Postgres analyzer
	// database used instead of the SQLite file at dbPath, by both binaries.
	// The CORESCOPE_POSTGRES_DSN environment variable overrides it; see
	// PostgresDSN. The database must use the C collation (D15).
	Postgres string `json:"postgres,omitempty"`
}

// LoadConfig controls the chunked startup-load behavior (#1009).
type LoadConfig struct {
	// ChunkSize is the number of transmission rows fetched per chunk
	// during PacketStore.LoadChunked. 0/unset → 10000.
	ChunkSize int `json:"chunkSize"`
}

// GetIncrementalVacuumPages returns the configured pages or 1024 default.
func (c *DBConfig) GetIncrementalVacuumPages() int {
	if c != nil && c.IncrementalVacuumPages > 0 {
		return c.IncrementalVacuumPages
	}
	return 1024
}

// GetLoadChunkSize returns the configured chunk size or 10000 default (#1009).
func (c *DBConfig) GetLoadChunkSize() int {
	if c != nil && c.Load != nil && c.Load.ChunkSize > 0 {
		return c.Load.ChunkSize
	}
	return 10000
}
