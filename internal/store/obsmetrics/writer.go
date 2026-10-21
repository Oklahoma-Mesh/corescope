package obsmetrics

import (
	"database/sql"

	"github.com/meshcore-analyzer/store/dialect"
)

// Execer runs one statement. The ingestor passes its instrumented exec so
// writer-lock timing still shows up on /api/perf (#1340).
type Execer interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}

// ExecFunc adapts a function to Execer.
type ExecFunc func(query string, args ...interface{}) (sql.Result, error)

func (f ExecFunc) Exec(query string, args ...interface{}) (sql.Result, error) {
	return f(query, args...)
}

// Writer runs the observer_metrics writes. Only cmd/ingestor builds one: the
// server opens the analyzer DB read-only and must never write it (#1283).
type Writer struct {
	d      dialect.Dialect
	upsert *sql.Stmt
}

// Values are the measured fields of one sample. A nil field is stored as NULL.
type Values struct {
	NoiseFloor  *float64
	TxAirSecs   *int
	RxAirSecs   *int
	RecvErrors  *int
	BatteryMv   *int
	PacketsSent *int
	PacketsRecv *int
}

// NewWriter prepares the upsert, which runs on every metrics message.
func NewWriter(db *sql.DB, d dialect.Dialect) (*Writer, error) {
	q := `INSERT OR REPLACE INTO observer_metrics (observer_id, timestamp, ` + sampleCols + `)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if d == dialect.Postgres {
		// INSERT OR REPLACE replaces the whole row, NULLs included, so every
		// column is taken from the new row rather than merged.
		q = `INSERT INTO observer_metrics (observer_id, timestamp, ` + sampleCols + `)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (observer_id, timestamp) DO UPDATE SET
				noise_floor = EXCLUDED.noise_floor,
				tx_air_secs = EXCLUDED.tx_air_secs,
				rx_air_secs = EXCLUDED.rx_air_secs,
				recv_errors = EXCLUDED.recv_errors,
				battery_mv = EXCLUDED.battery_mv,
				packets_sent = EXCLUDED.packets_sent,
				packets_recv = EXCLUDED.packets_recv`
	}
	st, err := db.Prepare(d.Rebind(q))
	if err != nil {
		return nil, err
	}
	return &Writer{d: d, upsert: st}, nil
}

// Upsert stores a sample, replacing any earlier one for the same observer and
// timestamp.
func (w *Writer) Upsert(observerID, timestamp string, v Values) error {
	_, err := w.upsert.Exec(observerID, timestamp,
		nullable(v.NoiseFloor), nullable(v.TxAirSecs), nullable(v.RxAirSecs), nullable(v.RecvErrors),
		nullable(v.BatteryMv), nullable(v.PacketsSent), nullable(v.PacketsRecv))
	return err
}

// Prune deletes samples older than cutoff and returns how many went.
func (w *Writer) Prune(ex Execer, cutoff string) (int64, error) {
	res, err := ex.Exec(w.d.Rebind(`DELETE FROM observer_metrics WHERE timestamp < ?`), cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Close releases the prepared statement.
func (w *Writer) Close() error { return w.upsert.Close() }

// nullable turns a nil pointer into an untyped nil so both drivers bind NULL,
// and dereferences anything else.
func nullable[T any](p *T) interface{} {
	if p == nil {
		return nil
	}
	return *p
}

// PostgresDDL creates observer_metrics on Postgres with the same columns,
// key and index the ingestor's SQLite migrations produce. REAL in SQLite is an
// 8-byte float, hence DOUBLE PRECISION.
const PostgresDDL = `
CREATE TABLE IF NOT EXISTS observer_metrics (
	observer_id  TEXT NOT NULL,
	"timestamp"  TEXT NOT NULL,
	noise_floor  DOUBLE PRECISION,
	tx_air_secs  INTEGER,
	rx_air_secs  INTEGER,
	recv_errors  INTEGER,
	battery_mv   INTEGER,
	packets_sent INTEGER,
	packets_recv INTEGER,
	PRIMARY KEY (observer_id, "timestamp")
);
CREATE INDEX IF NOT EXISTS idx_observer_metrics_timestamp ON observer_metrics ("timestamp");
`
