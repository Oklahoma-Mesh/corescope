// Package dbconfig provides the shared DBConfig struct used by both the server
// and ingestor binaries: the Postgres database and startup loading.
package dbconfig

// DBConfig is the config.json "db" section.
type DBConfig struct {
	// Load controls chunked startup loading (#1009).
	Load *LoadConfig `json:"load,omitempty"`

	// Postgres is the connection string of the Postgres analyzer database
	// both binaries use. The CORESCOPE_POSTGRES_DSN environment variable
	// overrides it; see PostgresDSN. The database must use the C collation
	// (D15).
	Postgres string `json:"postgres,omitempty"`
}

// LoadConfig controls the chunked startup-load behavior (#1009).
type LoadConfig struct {
	// ChunkSize is the number of transmission rows fetched per chunk
	// during PacketStore.LoadChunked. 0/unset → 10000.
	ChunkSize int `json:"chunkSize"`
}

// GetLoadChunkSize returns the configured chunk size or 10000 default (#1009).
func (c *DBConfig) GetLoadChunkSize() int {
	if c != nil && c.Load != nil && c.Load.ChunkSize > 0 {
		return c.Load.ChunkSize
	}
	return 10000
}
