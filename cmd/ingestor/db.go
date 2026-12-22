package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meshcore-analyzer/lora"
	"github.com/meshcore-analyzer/packetpath"
	"github.com/meshcore-analyzer/pgconn"
	"github.com/meshcore-analyzer/store/advertevidence"
	"github.com/meshcore-analyzer/store/dropped"
	"github.com/meshcore-analyzer/store/migrate"
	"github.com/meshcore-analyzer/store/nodestore"
	"github.com/meshcore-analyzer/store/observerstore"
	"github.com/meshcore-analyzer/store/obsmetrics"
	"github.com/meshcore-analyzer/store/txstore"
)

// DBStats tracks operational metrics for the ingestor database.
type DBStats struct {
	TransmissionsInserted  atomic.Int64
	ObservationsInserted   atomic.Int64
	DuplicateTransmissions atomic.Int64
	NodeUpserts            atomic.Int64
	ObserverUpserts        atomic.Int64
	WriteErrors            atomic.Int64
	SignatureDrops         atomic.Int64
	// DamagedLength and DamagedTail count the stored packets flagged as
	// damaged in transit (payload.damaged, damage.go), once per packet,
	// not once per reception.
	DamagedLength atomic.Int64
	DamagedTail   atomic.Int64
	// ClientUnlinkedDropped counts meshcore/client/<pubkey>/... messages
	// dropped by the linked-only filter (clientRxCoverage.requireLinkedCompanion).
	ClientUnlinkedDropped atomic.Int64
	// RelayTouches counts nodes.last_seen refreshes driven by relay
	// participation rather than an ADVERT (#1598).
	RelayTouches atomic.Int64
	// Commits counts the committed packet inserts.
	Commits atomic.Int64
	// BackfillUpdates tracks per-named-backfill row write counts so an
	// infinite-loop backfill (cf #1119) is obvious from the perf page.
	BackfillUpdates sync.Map // name (string) -> *atomic.Int64
}

// IncBackfill increments the backfill counter for the given name, allocating
// the counter on first use.
func (s *DBStats) IncBackfill(name string) {
	v, ok := s.BackfillUpdates.Load(name)
	if !ok {
		nc := new(atomic.Int64)
		actual, loaded := s.BackfillUpdates.LoadOrStore(name, nc)
		if loaded {
			v = actual
		} else {
			v = nc
		}
	}
	v.(*atomic.Int64).Add(1)
}

// SnapshotBackfills returns a name->count copy of all backfill counters.
func (s *DBStats) SnapshotBackfills() map[string]int64 {
	out := make(map[string]int64)
	s.BackfillUpdates.Range(func(k, v interface{}) bool {
		out[k.(string)] = v.(*atomic.Int64).Load()
		return true
	})
	return out
}

// Store wraps the Postgres database for packet ingestion.
type Store struct {
	db    *sql.DB
	Stats DBStats
	// savedGeoFilter is the geo_filter saved in the database, nil until
	// RefreshGeoFilter finds one (GeoFilter).
	savedGeoFilter atomic.Pointer[savedGeoFilter]

	// linkedCompanions is the linked-only ingest filter
	// (linked_companions.go); nil means off.
	linkedCompanions *linkedCompanionSet

	stmtInsertAdvertEvidence   *sql.Stmt
	hopBackfillCancel          context.CancelFunc // stops the observation_hops backfill on Close
	hopIndexDays               int                // retention.hopIndexDays; 0 = no hop index (see ConfigureObservationHops)
	hopMaintMu                 sync.Mutex         // serializes the hop index backfill and trim
	stmtInsertObservationRadio *sql.Stmt          // #1869, sparse rx_radio_id
	metricsWriter              *obsmetrics.Writer
	nodesWriter                *nodestore.Writer
	observersWriter            *observerstore.Writer
	txWriter                   *txstore.Writer

	sampleIntervalSec int
	backfillWg        sync.WaitGroup

	// prefixIdx holds the prefix → pubkey index used by the
	// resolved_path writer (#1547). Rebuilt on startup and once per
	// neighbor-edges builder tick (60s).
	prefixIdx prefixIdxHolder

	// pathTrust is the operator's threshold for a hop prefix in
	// resolved_path (#1784). Set once at startup; the zero value is the
	// default, every length counts.
	pathTrust packetpath.TrustConfig

	// relayTouched is the debounce map for touchRelayNodesLocked:
	// pubkey -> rxTime of the last last_seen write (#1598). Guarded by
	// writerMu, which InsertTransmission holds for its whole body.
	relayTouched map[string]time.Time
}

// relayTouchDebounce is the minimum interval between two last_seen writes
// for the same relay node. A backbone repeater appears in thousands of
// paths per hour; without this the ingest path would issue one UPDATE per
// observation for no added freshness.
const relayTouchDebounce = 5 * time.Minute

// relayTouchedMaxEntries caps the debounce map. One entry per node ever
// seen relaying — ~10^3-10^4 on real deployments — but a long-lived
// process on a large mesh should not grow it without bound. On overflow
// we drop entries older than two debounce windows, which can only cause
// an extra UPDATE, never a missed one.
const relayTouchedMaxEntries = 50000

// OpenStore opens the Postgres analyzer database for ingest, creating any
// missing table (migrate.PostgresSchema). A database is created at the final
// schema, empty or copied from a migrated SQLite file (D16), so there are no
// migrations to run. The database must order text byte by byte (D15).
func OpenStore(dsn string, sampleIntervalSec int) (*Store, error) {
	db, err := pgconn.Open(dsn)
	if err != nil {
		return nil, fmt.Errorf("opening db: %w", err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("pinging db: %w", err)
	}
	// One connection: every write already queues on writerMu (D7, D11).
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := pgconn.CheckCollation(db); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(migrate.PostgresSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("applying schema: %w", err)
	}
	// #2551: a database from before the TX/RX split has the three-part
	// dedup index; the upsert below needs the four-part one.
	if rebuilt, err := txstore.UpgradeDedupIndex(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("upgrading idx_observations_dedup: %w", err)
	} else if rebuilt {
		log.Printf("[db] rebuilt idx_observations_dedup to keep TX and RX reports apart (#2551)")
	}

	s := &Store{db: db, sampleIntervalSec: sampleIntervalSec}
	if err := s.prepareStatements(); err != nil {
		db.Close()
		return nil, fmt.Errorf("preparing statements: %w", err)
	}
	if n, err := restoreArchivedNodeHistory(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("node_restore_archived_history_v1 migration: %w", err)
	} else if n > 0 {
		log.Printf("[migration] restored first_seen and advert_count of %d returned node(s)", n)
	}
	if n, err := seedObserverRadios(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("seeding observer_radios: %w", err)
	} else if n > 0 {
		log.Printf("[db] seeded observer_radios with the current radio of %d observers (#1869)", n)
	}
	if err := s.LoadScopeMatchTotals(); err != nil {
		log.Printf("[regions] restoring scope-match tally: %v", err)
	}

	// #1856: rewrite content hashes written before #787 (full header byte)
	// to the payload-type-bits formula, merging rows that then collide. Only
	// rows present at boot can be stale — this process writes current hashes
	// — so the range is fixed here, before ingest starts.
	var hashMigrateMaxID int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM transmissions`).Scan(&hashMigrateMaxID); err != nil {
		log.Printf("[migration/async] %s not scheduled (retried next boot): read max id: %v", contentHashMigrationName, err)
	} else if err := s.RunAsyncMigration(context.Background(), contentHashMigrationName,
		func(ctx context.Context, _ *sql.DB) error {
			_, _, err := s.migrateContentHashes(ctx, contentHashMigrationBatch, contentHashMigrationWriteBatch, hashMigrateMaxID)
			return err
		}); err != nil {
		log.Printf("[migration/async] scheduling %s failed: %v", contentHashMigrationName, err)
	}

	return s, nil
}

func (s *Store) prepareStatements() error {
	var err error
	s.stmtInsertAdvertEvidence, err = s.db.Prepare(advertevidence.InsertSQL)
	if err != nil {
		return err
	}

	// #1690: bump transmissions.last_seen to MAX(current, ?) on every
	// observation insert so cold-load can filter on effective recency.
	// This is NOT a migration — it's the steady-state writer path:
	// txstore's BumpLastSeen keeps the column current per row.
	// PREFLIGHT: async=true reason="prepared-statement row-level UPDATE BY PRIMARY KEY (transmissions.id) — single-row touch per observation, indexed by PK, constant-time at any scale. Not a migration."
	s.txWriter, err = txstore.NewWriter(s.db)
	if err != nil {
		return err
	}

	s.nodesWriter, err = nodestore.NewWriter(s.db)
	if err != nil {
		return fmt.Errorf("preparing node statements: %w", err)
	}

	s.observersWriter, err = observerstore.NewWriter(s.db)
	if err != nil {
		return err
	}

	s.stmtInsertObservationRadio, err = s.db.Prepare(`
		INSERT INTO observation_radios (observation_id, radio_id) VALUES (?, ?)
		ON CONFLICT (observation_id) DO UPDATE SET radio_id = excluded.radio_id`)
	if err != nil {
		return err
	}

	s.metricsWriter, err = obsmetrics.NewWriter(s.db)
	if err != nil {
		return err
	}

	return nil
}

// InsertTransmission inserts a decoded packet into transmissions + observations.
// Returns true if a new transmission was created (not a duplicate hash).
func (s *Store) InsertTransmission(data *PacketData) (bool, error) {
	hash := data.Hash
	if hash == "" {
		return false, nil
	}

	// Wait/hold instrumentation (#1340). The hot path uses prepared
	// statements that auto-commit; gate the whole function under
	// writerMu so concurrent mqtt_handler inserts queue behind any
	// other writer (prune, neighbor-builder) and the wait is
	// Go-visible.
	mqttWaitStart := time.Now()
	writerMu.Lock()
	mqttWait := time.Since(mqttWaitStart)
	mqttHoldStart := time.Now()
	defer func() {
		mqttHold := time.Since(mqttHoldStart)
		writerMu.Unlock()
		recordWriterTiming("mqtt_handler", mqttWait, mqttHold, "InsertTransmission")
	}()

	rxTime := data.Timestamp
	ingestNow := time.Now().UTC().Format(time.RFC3339)
	if rxTime == "" {
		rxTime = ingestNow
	}

	var txID int64
	isNew := false

	// Check for existing transmission
	existingID, existingFirstSeen, found, _ := s.txWriter.Lookup(hash)
	if found {
		// Existing transmission
		txID = existingID
		if rxTime < existingFirstSeen {
			_ = s.txWriter.SetFirstSeen(txID, rxTime)
		}
	} else {
		// New transmission
		isNew = true
		var err error
		txID, err = s.txWriter.Insert(txstore.Tx{
			RawHex: data.RawHex, Hash: hash, FirstSeen: rxTime,
			RouteType: data.RouteType, PayloadType: data.PayloadType, PayloadVersion: data.PayloadVersion,
			DecodedJSON: data.DecodedJSON, ChannelHash: data.ChannelHash,
			ScopeName:  scopeNameForDB(data),
			FromPubkey: data.FromPubkey,
			LastSeen:   epochSecondsForLastSeen(rxTime),
			Code1:      data.Code1, Code2: data.Code2,
		})
		if err != nil {
			s.Stats.WriteErrors.Add(1)
			return false, fmt.Errorf("insert transmission: %w", err)
		}
		s.Stats.TransmissionsInserted.Add(1)
		s.Stats.countDamaged(data.Damaged)
	}

	if !isNew {
		s.Stats.DuplicateTransmissions.Add(1)
	}
	// Capture route evidence BEFORE the observation conflict update can erase
	// a different route. Duplicate evidence is a read-only indexed probe.
	// Analytics failures must not drop core observations or liveness updates;
	// known evidence is a lower bound when an evidence read/write fails.
	if data.PayloadType == 4 {
		if bit := packetpath.AdvertRouteEvidence(data.RawHex); bit != 0 {
			if _, err := s.stmtInsertAdvertEvidence.Exec(txID, bit, txID, bit); err != nil {
				s.Stats.WriteErrors.Add(1)
				log.Printf("[db] record advert route evidence (non-fatal): %v", err)
			}
		}
	}

	// Resolve observer_idx and update last_seen
	var observerIdx *int64
	if data.ObserverID != "" {
		key, err := s.observersWriter.Key(data.ObserverID)
		if err == nil {
			observerIdx = &key
			// observer.last_seen and last_packet_at answer "when did the analyzer
			// last hear from this observer" — both are ingest-time questions.
			// Per-packet rxTime is stored separately on observations/transmissions
			// using envelope time (see InsertTransmission above). See #1465.
			_ = s.observersWriter.Touch(key, ingestNow)
		}
	}

	// Insert observation
	epochTs := time.Now().Unix()
	if t, err := time.Parse(time.RFC3339, rxTime); err == nil {
		epochTs = t.Unix()
	}

	// Resolve hop prefixes to full pubkeys for `observations.resolved_path`
	// (#1547): only hops that certainly name one node (resolveCertainPath).
	// A TRACE route may revisit a node (#2520). Empty resolved JSON → NULL
	// via nilIfEmpty.
	hops := parsePathArray(data.PathJSON)
	prefixIdx := s.prefixIdx.load()
	resolved := resolveCertainPath(
		hops,
		data.FromPubkey,
		prefixIdx,
		&s.pathTrust,
		byte(data.PayloadType),
	)
	resolvedJSON := marshalResolvedPath(resolved)

	// The upsert returns the row id for a new and an existing observation
	// alike (#1869).
	snr, rssi := lora.NormalizeSignal(data.SNR, data.RSSI)
	obsID, err := s.txWriter.InsertObservation(txstore.Obs{
		TxID: txID, ObserverIdx: observerIdx, Direction: data.Direction,
		SNR: snr, RSSI: rssi, Score: data.Score,
		PathJSON: data.PathJSON, Timestamp: epochTs, RawHex: data.RawHex,
		ResolvedPath: resolvedJSON,
	})
	if err != nil {
		s.Stats.WriteErrors.Add(1)
		log.Printf("[db] observation insert (non-fatal): %v", err)
	} else {
		s.Stats.ObservationsInserted.Add(1)
		s.recordObservationRadio(obsID, data.RxRadioID)
		// #1598: refresh last_seen from flood relay activity, not just ADVERTs.
		// #2329: only a unique prefix proves which node transmitted. Liveness
		// takes one of any length, pathTrust limits mapping evidence only,
		// with the same prefix snapshot as the stored path.
		if pathHopsTransmitted(data) {
			s.touchRelayNodesLocked(resolvedPubkeys(resolvePath(hops, prefixIdx)), rxTime)
		}
		// #1690: bump transmissions.last_seen so cold-load can filter on
		// effective recency. Conditional `last_seen < ?` so we never go
		// backwards on out-of-order ingest.
		if err := s.txWriter.BumpLastSeen(txID, epochTs); err != nil {
			log.Printf("[db] tx last_seen bump (non-fatal): %v", err)
		}
	}

	// Each prepared-stmt Exec auto-commits. Count one commit per
	// successful InsertTransmission so the perf page sees commit pressure.
	s.Stats.Commits.Add(1)

	return isNew, nil
}

// UpsertNode inserts or updates a node.
func (s *Store) UpsertNode(pubKey, name, role string, lat, lon *float64, lastSeen string) error {
	ingestNow := time.Now().UTC().Format(time.RFC3339)
	now := lastSeen
	if now == "" {
		now = ingestNow
	}
	err := s.nodesWriter.Upsert(nodestore.Upsert{
		PubKey: pubKey, Name: name, Role: role, Lat: lat, Lon: lon,
		SeenAt: now, IngestNow: ingestNow,
	})
	if err != nil {
		s.Stats.WriteErrors.Add(1)
	} else {
		s.Stats.NodeUpserts.Add(1)
	}
	return err
}

// IncrementAdvertCount increments advert_count for a node by public key.
func (s *Store) IncrementAdvertCount(pubKey string) error {
	return s.nodesWriter.IncrementAdvertCount(pubKey)
}

// MarkNodeForeign sets foreign_advert=1 on the node row identified by pubKey.
// Used when an ADVERT arrives whose GPS lies outside the configured geofilter
// polygon (#730). Idempotent — safe to call repeatedly. No-op if pubKey is
// empty.
func (s *Store) MarkNodeForeign(pubKey string) error {
	if pubKey == "" {
		return nil
	}
	err := s.nodesWriter.MarkForeign(pubKey)
	if err != nil {
		s.Stats.WriteErrors.Add(1)
	}
	return err
}

// UpdateNodeTelemetry updates battery and temperature for a node.
func (s *Store) UpdateNodeTelemetry(pubKey string, batteryMv *int, temperatureC *float64) error {
	err := s.nodesWriter.UpdateTelemetry(pubKey, batteryMv, temperatureC)
	if err != nil {
		s.Stats.WriteErrors.Add(1)
	}
	return err
}

// ObserverMeta holds optional observer hardware metadata.
type ObserverMeta struct {
	Model         *string  // e.g., L1
	Firmware      *string  // firmware version string
	ClientVersion *string  // client app version string
	Radio         *string  // radio chipset/platform string
	BatteryMv     *int     // millivolts, always integer
	UptimeSecs    *int64   // seconds, always integer
	NoiseFloor    *float64 // dBm, may have decimals
	TxAirSecs     *int     // cumulative TX seconds since boot
	RxAirSecs     *int     // cumulative RX seconds since boot
	RecvErrors    *int     // cumulative CRC/decode failures since boot
	PacketsSent   *int     // cumulative packets sent since boot
	PacketsRecv   *int     // cumulative packets received since boot
	// CanRelay reflects the firmware 1.16 /status `repeat` flag (#1290).
	// nil means the firmware did not send the field — caller must
	// preserve the existing observers.can_relay value (default 1).
	// true → relay-capable (`repeat:on`); false → listener-only
	// (`repeat:off`), which causes the server-side disambiguator to
	// exclude this observer's pubkey from path-hop candidate sets.
	CanRelay *bool
}

// UpsertObserver inserts or updates an observer using the current wall-clock
// time as last_seen, counting one packet. The MQTT packet handler uses
// UpsertObserverAt, the live status handler UpsertObserverStatusAt.
func (s *Store) UpsertObserver(id, name, iata string, meta *ObserverMeta) error {
	return s.UpsertObserverAt(id, name, iata, meta, time.Now().UTC().Format(time.RFC3339))
}

// UpsertObserverAt inserts or updates an observer with an explicit lastSeen
// timestamp (typically the observer receive-time from the MQTT envelope). The
// SQL uses MAX so last_seen never moves backwards — a retained or replayed
// message whose rxTime pre-dates the existing last_seen is a no-op for that
// field, preventing offline observers from flashing as Online on reconnect.
//
// It counts one packet: packet_count is "Total Packets" on the observer
// page. A status message goes through UpsertObserverStatusAt instead.
func (s *Store) UpsertObserverAt(id, name, iata string, meta *ObserverMeta, lastSeen string) error {
	return s.upsertObserverAt(id, name, iata, meta, lastSeen, 1)
}

// UpsertObserverStatusAt is UpsertObserverAt for a live status message: a
// sign of life that is not a packet, so packet_count is left alone.
func (s *Store) UpsertObserverStatusAt(id, name, iata string, meta *ObserverMeta, lastSeen string) error {
	return s.upsertObserverAt(id, name, iata, meta, lastSeen, 0)
}

func (s *Store) upsertObserverAt(id, name, iata string, meta *ObserverMeta, lastSeen string, packets int) error {
	ingestNow := time.Now().UTC().Format(time.RFC3339)
	if lastSeen == "" {
		lastSeen = ingestNow
	}
	normalizedIATA := strings.TrimSpace(strings.ToUpper(iata))

	err := s.observersWriter.Upsert(id, name, normalizedIATA, lastSeen, ingestNow, packets, observerMetaColumns(meta))
	if err != nil {
		s.Stats.WriteErrors.Add(1)
		return err
	}
	s.Stats.ObserverUpserts.Add(1)

	// Reactivate if this observer was previously marked inactive
	s.observersWriter.Reactivate(id)
	return nil
}

// UpsertObserverRetained applies the metadata from a RETAINED status message
// without treating it as a sign of life. The broker replays retained messages
// on every subscribe, so an ingestor restart would otherwise stamp last_seen
// with the restart time for every observer that ever published one — making
// dead observers permanently un-ageable by RemoveStaleObservers, and undoing
// any inactive flag it did manage to set.
//
// Deliberately narrower than UpsertObserverAt: it updates metadata columns on
// an existing row only. It does not advance last_seen, does not clear
// inactive, does not bump packet_count, and does not INSERT — a retained-only
// observer the analyzer has never heard from live describes a past that may be
// months old and does not belong in the list. A live message from the same
// observer arrives moments later and creates the row through the normal path.
func (s *Store) UpsertObserverRetained(id, name, iata string, meta *ObserverMeta) error {
	normalizedIATA := strings.TrimSpace(strings.ToUpper(iata))
	err := s.observersWriter.UpdateRetained(id, name, normalizedIATA, observerMetaColumns(meta))
	if err != nil {
		s.Stats.WriteErrors.Add(1)
		return err
	}
	return nil
}

// observerMetaColumns flattens an *ObserverMeta into the driver args the
// observer upserts bind. A nil field stays nil so the COALESCE in the SQL
// leaves the existing column untouched (#1290).
func observerMetaColumns(meta *ObserverMeta) (m observerstore.Meta) {
	if meta != nil {
		if meta.Model != nil {
			m.Model = *meta.Model
		}
		if meta.Firmware != nil {
			m.Firmware = *meta.Firmware
		}
		if meta.ClientVersion != nil {
			m.ClientVersion = *meta.ClientVersion
		}
		if meta.Radio != nil {
			m.Radio = *meta.Radio
		}
		if meta.BatteryMv != nil {
			m.BatteryMv = *meta.BatteryMv
		}
		if meta.UptimeSecs != nil {
			m.UptimeSecs = *meta.UptimeSecs
		}
		if meta.NoiseFloor != nil {
			m.NoiseFloor = *meta.NoiseFloor
		}
		// Issue #1290: nil → leave DB column unchanged (COALESCE in
		// the prepared stmt); 0/1 written when firmware provided
		// the `repeat` field. INSERT branch defaults to 1 via the
		// COALESCE in the VALUES clause.
		if meta.CanRelay != nil {
			if *meta.CanRelay {
				m.CanRelay = 1
			} else {
				m.CanRelay = 0
			}
		}
	}
	return m
}

// WaitForBackfills blocks until the backfills started so far finish. For
// tests and the startup gate; the long hop index backfill is cancelled by
// Close instead.
func (s *Store) WaitForBackfills() {
	s.backfillWg.Wait()
}

// Close stops the backfills and closes the database.
func (s *Store) Close() error {
	// Long resumable backfills must not hold shutdown hostage; they pick up
	// from their stored progress on the next boot.
	if s.hopBackfillCancel != nil {
		s.hopBackfillCancel()
	}
	s.backfillWg.Wait()
	return s.db.Close()
}

// RoundToInterval rounds a time to the nearest sample interval boundary.
func RoundToInterval(t time.Time, intervalSec int) time.Time {
	if intervalSec <= 0 {
		intervalSec = 300
	}
	epoch := t.Unix()
	half := int64(intervalSec) / 2
	rounded := ((epoch + half) / int64(intervalSec)) * int64(intervalSec)
	return time.Unix(rounded, 0).UTC()
}

// MetricsData holds the fields to insert into observer_metrics.
type MetricsData struct {
	ObserverID  string
	NoiseFloor  *float64
	TxAirSecs   *int
	RxAirSecs   *int
	RecvErrors  *int
	BatteryMv   *int
	PacketsSent *int
	PacketsRecv *int
}

// InsertMetrics inserts a metrics sample for an observer using ingestor wall clock.
func (s *Store) InsertMetrics(data *MetricsData) error {
	ts := RoundToInterval(time.Now().UTC(), s.sampleIntervalSec)
	tsStr := ts.Format(time.RFC3339)

	err := s.metricsWriter.Upsert(data.ObserverID, tsStr, obsmetrics.Values{
		NoiseFloor: data.NoiseFloor, TxAirSecs: data.TxAirSecs, RxAirSecs: data.RxAirSecs,
		RecvErrors: data.RecvErrors, BatteryMv: data.BatteryMv,
		PacketsSent: data.PacketsSent, PacketsRecv: data.PacketsRecv,
	})
	if err != nil {
		s.Stats.WriteErrors.Add(1)
		return fmt.Errorf("insert metrics: %w", err)
	}
	return nil
}

// PruneOldMetrics deletes observer_metrics rows older than retentionDays.
func (s *Store) PruneOldMetrics(retentionDays int) (int64, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays).Format(time.RFC3339)
	// Tagged for /api/perf writer-lock visibility (#1340).
	n, err := s.metricsWriter.Prune(obsmetrics.ExecFunc(func(q string, args ...interface{}) (sql.Result, error) {
		return s.instrumentedExec("prune_metrics", q, args...)
	}), cutoff)
	if err != nil {
		return 0, fmt.Errorf("prune metrics: %w", err)
	}
	if n > 0 {
		log.Printf("[metrics] Pruned %d rows older than %d days", n, retentionDays)
	}
	return n, nil
}

// BackfillDefaultScopeAsync populates default_scope for existing nodes that have
// transport-scoped ADVERT rows (scope_name IS NOT NULL AND scope_name != “).
// Runs in a background goroutine so it does not block MQTT startup.
// Uses the from_pubkey index — O(nodes × indexed lookup), not a full table scan.
//
// Concurrency: the store uses SetMaxOpenConns(1) so all DB writes — including
// MQTT packet inserts and any concurrent backfill goroutines — serialize through
// the single connection pool. No additional locking is needed.
func (s *Store) BackfillDefaultScopeAsync(regionSet *regionKeySet) {
	// No region keys at all — every scope_name is NULL, nothing to backfill.
	// The emptiness gate is read once here rather than per row: the loop below
	// uses no keys, it only copies names that are already stored.
	if len(regionSet.snapshot().all) == 0 {
		return
	}
	s.backfillWg.Add(1)
	go func() {
		defer s.backfillWg.Done()
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[backfill] default_scope async panic recovered: %v", r)
			}
		}()

		var done int
		if s.db.QueryRow("SELECT 1 FROM _migrations WHERE name = 'backfill_default_scope_v1'").Scan(&done) == nil {
			return // already ran
		}

		res, err := s.db.Exec(`
			UPDATE nodes SET default_scope = (
				SELECT t.scope_name FROM transmissions t
				WHERE t.from_pubkey = nodes.public_key
				  AND t.payload_type = 4
				  AND t.scope_name IS NOT NULL AND t.scope_name != ''
				ORDER BY t.first_seen DESC LIMIT 1  -- most-recently observed scope wins; first_seen is insertion time
			) WHERE EXISTS (
				SELECT 1 FROM transmissions t
				WHERE t.from_pubkey = nodes.public_key
				  AND t.payload_type = 4
				  AND t.scope_name IS NOT NULL AND t.scope_name != ''
			)`)
		if err != nil {
			log.Printf("[backfill] default_scope: %v", err)
			return
		}
		n, _ := res.RowsAffected()
		s.Stats.IncBackfill("default_scope")
		log.Printf("[backfill] default_scope populated for %d nodes", n)
		s.db.Exec(`INSERT INTO _migrations (name) VALUES ('backfill_default_scope_v1')`)
	}()
}

// BackfillTransportCodesAsync populates transmissions.code1/code2 for rows
// inserted before the transport_codes_v1 migration, by re-parsing raw_hex.
// Runs in a background goroutine so it does not block MQTT startup.
//
// Batched: the store holds a single write connection (SetMaxOpenConns(1)), so a
// multi-million-row UPDATE in one transaction would stall live ingest for the
// whole run. 5k-row batches keep each transaction short.
func (s *Store) BackfillTransportCodesAsync() {
	s.backfillWg.Add(1)
	go func() {
		defer s.backfillWg.Done()
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[backfill] transport_codes async panic recovered: %v", r)
			}
		}()

		var done int
		if s.db.QueryRow("SELECT 1 FROM _migrations WHERE name = 'backfill_transport_codes_v1'").Scan(&done) == nil {
			return // already ran
		}

		total, err := s.backfillTransportCodes(5000)
		if err != nil {
			log.Printf("[backfill] transport_codes: %v", err)
			return // NOT recording the guard row — retry from scratch on next restart
		}
		s.Stats.IncBackfill("transport_codes")
		log.Printf("[backfill] transport_codes populated for %d transmissions", total)
		s.db.Exec(`INSERT INTO _migrations (name) VALUES ('backfill_transport_codes_v1')`)
	}()
}

// backfillTransportCodes does the actual batched decode-and-update work,
// returning the number of rows updated. Uses keyset pagination on id rather
// than counting decoded items per page: a page can hit the LIMIT while
// containing undecodable rows, so "items returned < batchSize" does NOT mean
// "no rows remain" — that conflation previously caused the backfill to record
// its completion migration after silently truncating on the first page with
// an undecodable row. Termination is driven by how many rows the page
// actually scanned (seen), not by how many decoded successfully; lastID
// advances past undecodable rows too, so they are stepped over rather than
// re-selected forever.
//
// Invariant: the caller records the backfill_transport_codes_v1 guard row iff
// this returns a nil error, i.e. iff the loop ran to genuine exhaustion of all
// matching rows. Every error path below returns non-nil immediately, without
// finishing the run, so the guard is withheld and the next startup retries.
func (s *Store) backfillTransportCodes(batchSize int) (int, error) {
	var total int
	var lastID int64
	for {
		rows, err := s.db.Query(`
			SELECT id, raw_hex FROM transmissions
			WHERE id > ? AND code1 IS NULL AND route_type IN (0, 3)
			ORDER BY id
			LIMIT ?`, lastID, batchSize)
		if err != nil {
			return total, fmt.Errorf("transport_codes select: %w", err)
		}
		type item struct {
			id           int64
			code1, code2 string
		}
		var items []item
		var seen int
		for rows.Next() {
			var id int64
			var raw string
			if err := rows.Scan(&id, &raw); err != nil {
				rows.Close()
				return total, fmt.Errorf("transport_codes scan: %w", err)
			}
			seen++
			lastID = id // advance past undecodable rows too, or they are re-selected forever
			decoded, err := DecodePacket(raw, nil, false)
			if err != nil || decoded.TransportCodes == nil {
				continue
			}
			items = append(items, item{id, decoded.TransportCodes.Code1, decoded.TransportCodes.Code2})
		}
		rows.Close()
		if seen == 0 {
			break // no rows left matching the filter
		}

		if len(items) > 0 {
			tx, err := s.db.Begin()
			if err != nil {
				return total, fmt.Errorf("transport_codes begin: %w", err)
			}
			stmt, err := tx.Prepare(`UPDATE transmissions SET code1 = ?, code2 = ? WHERE id = ?`)
			if err != nil {
				tx.Rollback()
				return total, fmt.Errorf("transport_codes prepare: %w", err)
			}
			for _, it := range items {
				if _, err := stmt.Exec(it.code1, it.code2, it.id); err != nil {
					stmt.Close()
					tx.Rollback()
					return total, fmt.Errorf("transport_codes update id=%d: %w", it.id, err)
				}
			}
			stmt.Close()
			if err := tx.Commit(); err != nil {
				return total, fmt.Errorf("transport_codes commit: %w", err)
			}
			total += len(items)
		}
		if seen < batchSize {
			break // last partial page
		}
	}
	return total, nil
}

// countDamaged counts a newly stored packet by its payload.damaged kind.
func (st *DBStats) countDamaged(kind string) {
	switch kind {
	case damagedLength:
		st.DamagedLength.Add(1)
	case damagedTail:
		st.DamagedTail.Add(1)
	}
}

// LogStats logs current operational metrics.
func (s *Store) LogStats() {
	log.Printf("[stats] tx_inserted=%d tx_dupes=%d obs_inserted=%d node_upserts=%d observer_upserts=%d write_errors=%d sig_drops=%d damaged_length=%d damaged_tail=%d",
		s.Stats.TransmissionsInserted.Load(),
		s.Stats.DuplicateTransmissions.Load(),
		s.Stats.ObservationsInserted.Load(),
		s.Stats.NodeUpserts.Load(),
		s.Stats.ObserverUpserts.Load(),
		s.Stats.WriteErrors.Load(),
		s.Stats.SignatureDrops.Load(),
		s.Stats.DamagedLength.Load(),
		s.Stats.DamagedTail.Load(),
	)
}

// pathHopsTransmitted reports whether data's path lists relays that already
// transmitted the packet: a flood route whose path bytes are hop hashes.
// Direct-route paths list the hops still to come (Mesh::removeSelfFromPath),
// and a TRACE's path_json is the route it was asked to take, its header path
// bytes being SNR, so neither proves a hop transmitted. Same rule as the
// server's certain liveness (cmd/server/certain_heard.go relayHopHexLen).
// A frame the decoder rejected is no evidence either (server decodeFailed):
// a flipped path-length byte turns payload bytes into "hops" (seen live:
// 0x36 instead of 0x06 on an advert touched 19 unique-prefix repeaters).
// So is a length-damaged frame the decoder accepted (damage.go).
func pathHopsTransmitted(data *PacketData) bool {
	if data.DecodeError != "" || data.Damaged == damagedLength {
		return false
	}
	return packetpath.PathHopsTransmitted(data.RouteType, byte(data.PayloadType))
}

// touchRelayNodesLocked refreshes nodes.last_seen for nodes observed as
// relay hops, so a node that forwards traffic stays fresh even when it
// adverts rarely or not at all.
//
// MUST be called with writerMu held. InsertTransmission holds it for its
// entire body, so the debounce map needs no lock of its own; the name
// carries the requirement for future callers.
//
// Ownership (#1283/#1287/#1289): nodes is written by the ingestor only.
// The server never writes measurement data; its former touchRelayLastSeen
// was removed, and cmd/server/readonly_invariant_test.go guards against
// reintroduction.
//
// Callers pass only unique-prefix results from resolvePath, deduplicated by
// resolvedPubkeys. A colliding prefix must not refresh liveness.
//
// Never inserts: the UPDATE matches an existing row or does nothing.
// Never rewinds: the last_seen guard makes out-of-order ingest a no-op.
// UpsertNode's ON CONFLICT clause is monotonic in the same direction
// (MAX(MIN(last_seen, ingestNow), rxTime) reduces to MAX(last_seen, rxTime)
// for any non-future stored value), so an ADVERT cannot undo a touch.
func (s *Store) touchRelayNodesLocked(pubkeys []string, rxTime string) {
	if len(pubkeys) == 0 || s.nodesWriter == nil {
		return
	}
	// Reject unparsable timestamps rather than writing them into the node
	// directory. Callers hand us the observation rxTime, which comes off
	// the wire and is not guaranteed well-formed.
	ts, err := time.Parse(time.RFC3339, rxTime)
	if err != nil {
		return
	}
	// Same layout UpsertNode uses for last_seen, so the SQL comparisons
	// above stay lexicographic-equals-chronological.
	stamp := ts.UTC().Format(time.RFC3339)

	if s.relayTouched == nil {
		s.relayTouched = make(map[string]time.Time)
	}
	if len(s.relayTouched) >= relayTouchedMaxEntries {
		s.compactRelayTouched(ts)
	}
	for _, pk := range pubkeys {
		if pk == "" {
			continue
		}
		if last, ok := s.relayTouched[pk]; ok && ts.Sub(last) < relayTouchDebounce {
			continue
		}
		n, err := s.nodesWriter.TouchLastSeen(pk, stamp)
		if err != nil {
			s.Stats.WriteErrors.Add(1)
			continue
		}
		// Debounce on attempt, not on row match: an unknown pubkey would
		// otherwise be retried on every observation it appears in.
		//
		// Side effect: a pubkey touched while absent from nodes, then
		// inserted by an ADVERT moments later, is skipped for the rest of
		// the window. Harmless — the ADVERT wrote last_seen itself, and it
		// is newer than anything this window would have written.
		s.relayTouched[pk] = ts
		if n > 0 {
			s.Stats.RelayTouches.Add(n)
		}
	}
}

// compactRelayTouched drops debounce entries older than two windows.
// Caller must hold writerMu.
func (s *Store) compactRelayTouched(now time.Time) {
	cutoff := now.Add(-2 * relayTouchDebounce)
	for pk, t := range s.relayTouched {
		if t.Before(cutoff) {
			delete(s.relayTouched, pk)
		}
	}
}

// MoveStaleNodes moves nodes not seen in nodeDays to the inactive_nodes table.
// Returns the number of nodes moved.
func (s *Store) MoveStaleNodes(nodeDays int) (int64, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -nodeDays).Format(time.RFC3339)
	moved, err := s.nodesWriter.MoveStale(cutoff)
	if err != nil {
		return 0, err
	}
	if moved > 0 {
		log.Printf("Moved %d node(s) to inactive_nodes (not seen in %d days)", moved, nodeDays)
	}
	return moved, nil
}

// RemoveStaleObservers marks observers that have not actively sent data in observerDays
// as inactive (soft-delete). This preserves JOIN integrity for observations.observer_idx
// and observer_metrics.observer_id — historical data still references the correct observer.
// An observer must actively send data to stay listed — being seen by another node does not count.
// observerDays <= -1 means never remove (keep forever).
func (s *Store) RemoveStaleObservers(observerDays int) (int64, error) {
	if observerDays <= -1 {
		return 0, nil // keep forever
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -observerDays).Format(time.RFC3339)
	// Tagged for /api/perf writer-lock visibility (#1340).
	// Also deletes the metrics of every inactive observer when any were marked.
	removed, err := s.observersWriter.MarkStaleInactive(observerstore.ExecFunc(func(q string, args ...interface{}) (sql.Result, error) {
		return s.instrumentedExec("prune_observers", q, args...)
	}), cutoff)
	if err != nil {
		return 0, fmt.Errorf("mark stale observers inactive: %w", err)
	}
	if removed > 0 {
		log.Printf("Marked %d observer(s) as inactive (not seen in %d days)", removed, observerDays)
	}
	return removed, nil
}

// PurgeStaleObservers hard-deletes rows RemoveStaleObservers already soft-deleted,
// once they are older than purgeDays and nothing references them any more. It is
// the second stage of observer retention: the soft-delete hides the observer,
// this reclaims the row after its packets have aged out via packetDays.
//
// observations.observer_idx is a bare observer key with no foreign key, so deleting a
// still-referenced observer silently orphans history — packets_v stops resolving
// the observer and the packets are mis-attributed. The three NOT EXISTS guards
// are what make the delete safe; they are correctness, not defensive padding.
// Each is an index seek per candidate row (observers is O(100)), so the whole
// statement stays cheap enough for the daily retention tick.
//
// purgeDays <= 0 disables the purge (the default).
func (s *Store) PurgeStaleObservers(purgeDays int) (int64, error) {
	if purgeDays <= 0 {
		return 0, nil // disabled
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -purgeDays).Format(time.RFC3339)
	// Tagged for /api/perf writer-lock visibility (#1340).
	purged, err := s.observersWriter.Purge(observerstore.ExecFunc(func(q string, args ...interface{}) (sql.Result, error) {
		return s.instrumentedExec("purge_observers", q, args...)
	}), cutoff)
	if err != nil {
		return 0, fmt.Errorf("purge stale observers: %w", err)
	}
	if purged > 0 {
		log.Printf("Purged %d inactive observer(s) with no remaining data (not seen in %d days)", purged, purgeDays)
		// Their radio history goes with them (#1869).
		if _, err := s.instrumentedExec("purge_observers",
			`DELETE FROM observer_radios WHERE observer_id NOT IN (SELECT id FROM observers)`); err != nil {
			log.Printf("[purge] observer radio history: %v", err)
		}
		// And so do their /neighbors reports (#2330).
		if _, err := s.instrumentedExec("purge_observers",
			`DELETE FROM observer_neighbor_reports WHERE observer_id NOT IN (SELECT id FROM observers)`); err != nil {
			log.Printf("[purge] observer neighbor reports: %v", err)
		}
	}
	return purged, nil
}

// DroppedPacket holds data for a packet rejected during ingest.
type DroppedPacket struct {
	Hash         string
	RawHex       string
	Reason       string
	ObserverID   string
	ObserverName string
	NodePubKey   string
	NodeName     string
}

// InsertDroppedPacket records a rejected packet in the dropped_packets table.
func (s *Store) InsertDroppedPacket(dp *DroppedPacket) error {
	err := dropped.NewWriter(s.db).Insert(dropped.Packet{
		Hash: dp.Hash, RawHex: dp.RawHex, Reason: dp.Reason,
		ObserverID: dp.ObserverID, ObserverName: dp.ObserverName,
		NodePubKey: dp.NodePubKey, NodeName: dp.NodeName,
	})
	if err != nil {
		s.Stats.WriteErrors.Add(1)
		return fmt.Errorf("insert dropped packet: %w", err)
	}
	s.Stats.SignatureDrops.Add(1)
	return nil
}

// PruneDroppedPackets removes dropped_packets older than retentionDays.
func (s *Store) PruneDroppedPackets(retentionDays int) (int64, error) {
	if retentionDays <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays).Format(time.RFC3339)
	n, err := dropped.NewWriter(s.db).Prune(cutoff)
	if err != nil {
		return 0, fmt.Errorf("prune dropped packets: %w", err)
	}
	if n > 0 {
		log.Printf("Pruned %d dropped packet(s) older than %d days", n, retentionDays)
	}
	return n, nil
}

// PacketData holds the data needed to insert a packet into the DB.
type PacketData struct {
	RawHex            string
	Timestamp         string
	ObserverID        string
	ObserverName      string
	SNR               *float64
	RSSI              *float64
	Score             *float64
	Direction         *string
	Hash              string
	RouteType         int
	PayloadType       int
	PayloadVersion    int
	PathJSON          string
	DecodedJSON       string
	ChannelHash       string // grouping key for channel queries (#762)
	ScopeName         string // matched region name, or "" for unknown-scoped
	IsTransportScoped bool   // true when route_type IN (0,3) AND Code1 ≠ "0000"
	Code1             string // transport code 1 (scope), "" when the route carries none
	Code2             string // transport code 2 (return-region hint), "" when absent
	Region            string // observer region: payload > topic > source config (#788)
	Foreign           bool   // true when ADVERT GPS lies outside configured geofilter (#730)
	FromPubkey        string // pubkey of the originating node, for exact-match attribution (#1143)
	RxRadioID         string // multi-radio observer: which of its radios heard it (#1869), "" otherwise
	DecodeError       string // the decoder's Error: a corrupted frame, whose path is no evidence either
	Damaged           string // payload.damaged: "length" (path is no evidence), "tail" (path is real) or ""
}

// nilIfEmpty returns nil for empty strings (for nullable DB columns).
func nilIfEmpty(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// scopeNameForDB encodes PacketData scope semantics for DB storage:
// non-transport-scoped → nil (SQL NULL); transport-scoped → pointer to ScopeName
// (may be "" for unknown region, "#name" for matched region).
func scopeNameForDB(data *PacketData) *string {
	if !data.IsTransportScoped {
		return nil
	}
	s := data.ScopeName
	return &s
}

// UpdateNodeDefaultScope records the most-recently observed region scope for a
// node. Skips the UPDATE when the stored value already matches to avoid
// redundant writes on the hot MQTT ingest path. Updates both nodes and
// inactive_nodes to stay consistent.
//
// Defense-in-depth (#1534): an empty scope is treated as a no-op. The call
// site at handleMessage is the primary guard (shouldUpdateDefaultScope),
// but this layer refuses the invalid write so a future caller cannot
// reintroduce the bug by passing "" directly.
func (s *Store) UpdateNodeDefaultScope(pubkey, scope string) error {
	if scope == "" {
		return nil
	}
	// Skips a scope already stored; mirrors to inactive_nodes (the node may be
	// there if retention just moved it).
	return s.nodesWriter.SetDefaultScope(pubkey, scope)
}

// normalizeReportTS parses an observer report timestamp and returns it in
// canonical UTC RFC3339 form ("2006-01-02T15:04:05Z"). It accepts both the
// firmware's fractional/offset form (e.g. "2026-07-26T09:43:48.000000+00:00")
// and plain "Z"/offset variants. An empty or unparseable input returns "" so
// the caller writes an empty configured_scope_at and skips the ordering guard;
// this keeps every stored timestamp either canonical or empty, never a mix of
// offset/precision formats that would break lexicographic last-write-wins.
func normalizeReportTS(raw string) string {
	if raw == "" {
		return ""
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

// normalizeScopeList canonicalises the comma-separated region-scope string an
// observer reports for a node, so configured_scope is directly comparable with
// default_scope instead of only looking similar (#1865, raised by @cwichura).
//
// The OTA scope query returns bare region names ("dk,eu,dk-aarhus"), while
// everything else in CoreScope carries the leading "#": every stored
// default_scope value on a live 1425-node instance starts with one (361 of
// 361), and the hashRegions/hashChannels config paths already prefix a missing
// "#" before deriving the channel key from it (main.go). The "#" is therefore
// part of the region's name here, not decoration, so a bare "dk" and a stored
// "#dk" are the same region and must be written the same way.
//
// Rules, in order: entries are trimmed; empty entries are dropped; "*" is a
// wildcard rather than a region name and is passed through untouched; anything
// else gains a leading "#" if it lacks one. Order is preserved and duplicates
// are NOT collapsed, because the observer's ordering carries meaning we do not
// interpret here. Case is left alone: region keys are derived as
// sha256("#name"), so folding case would silently retarget a scope.
//
// An empty or all-empty input returns "", which UpdateNodeConfiguredScope
// stores as a valid "responded, no scopes configured" statement.
func normalizeScopeList(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if p != "*" && !strings.HasPrefix(p, "#") {
			p = "#" + p
		}
		out = append(out, p)
	}
	return strings.Join(out, ",")
}

// UpdateNodeConfiguredScope records the region scopes a node has CONFIGURED,
// as concrete evidence from an observer /neighbors report (#1865). Unlike
// UpdateNodeDefaultScope (inferred, overwritten on every observation), this is
// only called for the observer's own `self` scopes and for neighbors whose OTA
// scope query returned status="responded" — so the caller, not this method,
// gates on status. An empty scope IS a valid "responded, no scopes configured"
// statement and is stored; a timeout must simply not reach this method.
//
// reportedAt is the report envelope timestamp (ISO-8601). It is stored in
// configured_scope_at and used for last-write-wins: an out-of-order older
// report must not clobber a newer confirmed value. A blank reportedAt skips
// the ordering guard (always writes).
func (s *Store) UpdateNodeConfiguredScope(pubkey, scope, reportedAt string) error {
	if pubkey == "" {
		return nil
	}
	// Normalize to canonical UTC RFC3339 so the last-write-wins comparison is
	// chronological, not lexicographic (see normalizeReportTS). Stored values
	// are therefore always canonical or empty.
	reportedAt = normalizeReportTS(reportedAt)
	// The report's timestamp is chosen by the publisher. Last-write-wins
	// below means a report stamped far in the future would be written once
	// and then block every genuine later report, so drop those.
	if reportTooFarInFuture(reportedAt) {
		return nil
	}
	// Canonicalise the scope syntax for the same reason: a value that is stored
	// differently from default_scope cannot be compared against it (see
	// normalizeScopeList).
	scope = normalizeScopeList(scope)
	if len(scope) > maxConfiguredScopeLen {
		return nil
	}
	// Last-write-wins (a confirmation not newer than the stored one is
	// skipped); mirrored to inactive_nodes like the default scope.
	return s.nodesWriter.SetConfiguredScope(pubkey, scope, reportedAt)
}

// RecordNaiveSkew is called when resolveRxTime() clamps a packet's envelope
// timestamp because the observer is emitting a zone-less local-time string
// off from UTC by more than 15 min (issue #1478). Stamps the observer's
// clock_skew_seconds / clock_skew_count_24h / clock_last_naive_at so the
// server can surface a ⚠️ chip + banner in the UI.
//
// The count is reset to 1 (not incremented) on the first event of a UTC day,
// otherwise incremented: it counts the events of the UTC day of
// clock_last_naive_at. deltaSec is signed: negative = observer
// clock is behind UTC, positive = ahead.
func (s *Store) RecordNaiveSkew(observerID string, deltaSec int64, now time.Time) error {
	if observerID == "" {
		return nil
	}
	nowStr := now.UTC().Format(time.RFC3339)
	y, m, d := now.UTC().Date()
	cutoff := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	// One INSERT-or-UPDATE round trip. ON CONFLICT path resets the counter
	// when the previous event is before the start of the UTC day, otherwise
	// increments it.
	return s.observersWriter.RecordNaiveSkew(observerID, deltaSec, nowStr, cutoff)
}

// MQTTPacketMessage is the JSON payload from an MQTT raw packet message.
type MQTTPacketMessage struct {
	Raw       string   `json:"raw"`
	SNR       *float64 `json:"SNR"`
	RSSI      *float64 `json:"RSSI"`
	Score     *float64 `json:"score"`
	Direction *string  `json:"direction"`
	Origin    string   `json:"origin"`
	Region    string   `json:"region,omitempty"`      // optional region override (#788)
	Timestamp string   `json:"timestamp,omitempty"`   // observer receive time, resolved by handler
	RxRadioID string   `json:"rx_radio_id,omitempty"` // multi-radio observer: radio that heard it (#1869)
}

// BuildPacketData constructs a PacketData from a decoded packet and MQTT message.
// path_json is derived directly from raw_hex header bytes (not decoded.Path.Hops)
// to guarantee the stored path always matches the raw bytes. This matters for
// TRACE packets where decoded.Path.Hops is overwritten with payload hops (#886).
//
// Timestamp is server ingest time (time.Now()), NOT msg.Timestamp (#1370):
// PR #1233 (commit 498fbc03) routed the envelope timestamp into
// PacketData.Timestamp on the premise that uploader-stamped envelope time
// was trustworthy. Issue #1370 disproved that premise — observers with
// broken client clocks (staging Voodoo3 tx 304114: 4/5 obs stamped 18:42
// while genuine receive was 01:42) poisoned transmissions.first_seen /
// observations.timestamp and dragged the /api/channels lastActivity 7h
// into the past. Packet ordering is owned by the server clock; client
// clocks are untrusted. msg.Timestamp still flows into observer.last_seen
// via UpsertObserverAt — that's #1233's MAX/MIN guarded path and is fine.
func BuildPacketData(msg *MQTTPacketMessage, decoded *DecodedPacket, observerID, region string, regionSet *regionKeySet) *PacketData {
	pathJSON := "[]"
	// For TRACE packets, path_json must be the payload-decoded route hops
	// (decoded.Path.Hops), NOT the raw_hex header bytes which are SNR values.
	// For all other packet types, derive path from raw_hex (#886).
	if !packetpath.PathBytesAreHops(byte(decoded.Header.PayloadType)) {
		if len(decoded.Path.Hops) > 0 {
			b, _ := json.Marshal(decoded.Path.Hops)
			pathJSON = string(b)
		}
	} else if hops, err := packetpath.DecodePathFromRawHex(msg.Raw); err == nil && len(hops) > 0 {
		b, _ := json.Marshal(hops)
		pathJSON = string(b)
	}

	pd := &PacketData{
		RawHex:         msg.Raw,
		Timestamp:      time.Now().UTC().Format(time.RFC3339), // #1370 (counters #1233)
		ObserverID:     observerID,
		ObserverName:   msg.Origin,
		SNR:            msg.SNR,
		RSSI:           msg.RSSI,
		Score:          msg.Score,
		Direction:      msg.Direction,
		Hash:           ComputeContentHash(msg.Raw),
		RouteType:      decoded.Header.RouteType,
		PayloadType:    decoded.Header.PayloadType,
		PayloadVersion: decoded.Header.PayloadVersion,
		PathJSON:       pathJSON,
		RxRadioID:      msg.RxRadioID,
		DecodedJSON:    PayloadJSON(&decoded.Payload),
		DecodeError:    decoded.Payload.Error,
		Damaged:        decoded.Payload.Damaged,
	}

	// Region priority: payload field > topic-derived parameter (#788)
	if msg.Region != "" {
		pd.Region = msg.Region
	} else {
		pd.Region = region
	}

	// Populate channel_hash for fast channel queries (#762)
	if decoded.Header.PayloadType == PayloadGRP_TXT {
		if decoded.Payload.Type == "CHAN" && decoded.Payload.Channel != "" {
			pd.ChannelHash = decoded.Payload.Channel
		} else if decoded.Payload.Type == "GRP_TXT" && decoded.Payload.ChannelHashHex != "" {
			pd.ChannelHash = "enc_" + decoded.Payload.ChannelHashHex
		}
	}

	if decoded.TransportCodes != nil {
		pd.Code1 = decoded.TransportCodes.Code1
		pd.Code2 = decoded.TransportCodes.Code2
		if decoded.TransportCodes.Code1 != "0000" {
			pd.IsTransportScoped = true
			pd.ScopeName = regionSet.matchScopeName(byte(decoded.Header.PayloadType), decoded.payloadRaw, decoded.TransportCodes.Code1)
		}
	}

	// Populate from_pubkey at write time (#1143). ADVERTs carry the
	// originating node's pubkey directly; other packet types stay NULL
	// (downstream attribution queries handle NULL gracefully).
	if decoded.Header.PayloadType == PayloadADVERT && decoded.Payload.PubKey != "" {
		pd.FromPubkey = decoded.Payload.PubKey
	}

	return pd
}

// ─── Writer-lock instrumentation (issue #1340) ────────────────────────────
//
// Make writer-lock starvation visible to operators. Per-component
// wait_ms / hold_ms / contention_total histograms, surfaced via
// /api/perf/write-sources under the "writer_perf" key. Component tags:
// neighbor_builder, mqtt_handler, prune_packets, prune_observers,
// prune_metrics, mbcap_persist (deferred — see PR body).
//
// The single writer connection (SetMaxOpenConns(1)) means writes serialise
// inside the driver and the wait is invisible to Go. writerMu measures the
// wait Go can see (everyone queueing behind the current holder) by gating
// every wrapped call site through the same package-level mutex.

// WriterStatsSnapshot is a per-component wait/hold latency snapshot
// surfaced via /api/perf to make writer-lock starvation visible
// to operators (issue #1340). Times are in milliseconds.
type WriterStatsSnapshot struct {
	Count           int64   `json:"count"`
	ContentionTotal int64   `json:"contention_total"`
	WaitMsP50       float64 `json:"wait_ms_p50"`
	WaitMsP95       float64 `json:"wait_ms_p95"`
	WaitMsP99       float64 `json:"wait_ms_p99"`
	WaitMsMax       float64 `json:"wait_ms_max"`
	HoldMsP50       float64 `json:"hold_ms_p50"`
	HoldMsP95       float64 `json:"hold_ms_p95"`
	HoldMsP99       float64 `json:"hold_ms_p99"`
	HoldMsMax       float64 `json:"hold_ms_max"`
}

const (
	// writerSampleWindow bounds the per-component rolling window so a
	// long-running ingestor doesn't grow this unbounded.
	writerSampleWindow = 1024
	// contentionThresholdMs: wait_ms above this counts as a "contended"
	// write (per #1340 spec).
	contentionThresholdMs = 100.0
	defaultSlowWriterMs   = 500.0
)

// slowWriterThresholdMsAtomic — hold_ms threshold above which writes
// emit a [db-slow-writer] log line. Read on the hot path; written once
// at startup by SetSlowWriterThresholdMs.
var slowWriterThresholdMsAtomic atomic.Uint64

// SetSlowWriterThresholdMs sets the [db-slow-writer] log threshold.
// ms<=0 restores the 500ms default. Operators can also set
// CORESCOPE_DB_SLOW_WRITER_MS at process start — see initSlowWriterFromEnv.
func SetSlowWriterThresholdMs(ms float64) {
	if ms <= 0 {
		ms = defaultSlowWriterMs
	}
	slowWriterThresholdMsAtomic.Store(uint64(ms))
}

func getSlowWriterThresholdMs() float64 {
	v := slowWriterThresholdMsAtomic.Load()
	if v == 0 {
		return defaultSlowWriterMs
	}
	return float64(v)
}

// initSlowWriterFromEnv is called once from package init so operators can
// override the threshold via CORESCOPE_DB_SLOW_WRITER_MS without a
// Go-side Config change.
func initSlowWriterFromEnv() {
	v := os.Getenv("CORESCOPE_DB_SLOW_WRITER_MS")
	if v == "" {
		return
	}
	var ms float64
	if _, err := fmt.Sscanf(v, "%f", &ms); err == nil && ms > 0 {
		SetSlowWriterThresholdMs(ms)
	}
}

func init() { initSlowWriterFromEnv() }

type writerComponentStats struct {
	mu              sync.Mutex
	count           int64
	contentionTotal int64
	waitMs          []float64
	holdMs          []float64
	waitMax         float64
	holdMax         float64
}

func (c *writerComponentStats) record(waitMs, holdMs float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.count++
	if waitMs > contentionThresholdMs {
		c.contentionTotal++
	}
	if waitMs > c.waitMax {
		c.waitMax = waitMs
	}
	if holdMs > c.holdMax {
		c.holdMax = holdMs
	}
	c.waitMs = appendBoundedFloat(c.waitMs, waitMs, writerSampleWindow)
	c.holdMs = appendBoundedFloat(c.holdMs, holdMs, writerSampleWindow)
}

func appendBoundedFloat(s []float64, v float64, max int) []float64 {
	if len(s) < max {
		return append(s, v)
	}
	copy(s, s[1:])
	s[len(s)-1] = v
	return s
}

func (c *writerComponentStats) snapshot() WriterStatsSnapshot {
	c.mu.Lock()
	wait := append([]float64(nil), c.waitMs...)
	hold := append([]float64(nil), c.holdMs...)
	snap := WriterStatsSnapshot{
		Count:           c.count,
		ContentionTotal: c.contentionTotal,
		WaitMsMax:       c.waitMax,
		HoldMsMax:       c.holdMax,
	}
	c.mu.Unlock()
	sort.Float64s(wait)
	sort.Float64s(hold)
	snap.WaitMsP50 = nearestRankPercentile(wait, 0.50)
	snap.WaitMsP95 = nearestRankPercentile(wait, 0.95)
	snap.WaitMsP99 = nearestRankPercentile(wait, 0.99)
	snap.HoldMsP50 = nearestRankPercentile(hold, 0.50)
	snap.HoldMsP95 = nearestRankPercentile(hold, 0.95)
	snap.HoldMsP99 = nearestRankPercentile(hold, 0.99)
	return snap
}

func nearestRankPercentile(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return sorted[0]
	}
	idx := int(p*float64(n-1) + 0.5)
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

type writerStatsAggregator struct {
	mu         sync.Mutex
	components map[string]*writerComponentStats
}

var writerStatsAgg = &writerStatsAggregator{
	components: make(map[string]*writerComponentStats),
}

func (a *writerStatsAggregator) get(component string) *writerComponentStats {
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.components[component]
	if !ok {
		c = &writerComponentStats{}
		a.components[component] = c
	}
	return c
}

// reset clears all per-component samples. Test-only: lets a single
// scenario assert against a clean aggregator without prior-test noise
// in the same package run (TestWriterStarvationVisibleInPerf would
// otherwise mix this run's 5 starved samples with thousands of fast
// InsertTransmission samples from earlier tests and the p99 would
// collapse below the 50s threshold).
func (a *writerStatsAggregator) reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.components = make(map[string]*writerComponentStats)
}

// ResetWriterStatsForTest wipes the per-component writer stats
// aggregator. Test-only; not safe to call from production code paths.
func ResetWriterStatsForTest() { writerStatsAgg.reset() }

func (a *writerStatsAggregator) snapshot() map[string]WriterStatsSnapshot {
	a.mu.Lock()
	keys := make([]string, 0, len(a.components))
	stats := make([]*writerComponentStats, 0, len(a.components))
	for k, v := range a.components {
		keys = append(keys, k)
		stats = append(stats, v)
	}
	a.mu.Unlock()
	out := make(map[string]WriterStatsSnapshot, len(keys))
	for i, k := range keys {
		out[k] = stats[i].snapshot()
	}
	return out
}

// WriterStatsSnapshot returns a per-component wait/hold/contention
// snapshot for exposure on /api/perf/write-sources (issue #1340).
func (s *Store) WriterStatsSnapshot() map[string]WriterStatsSnapshot {
	return writerStatsAgg.snapshot()
}

// recordWriterTiming aggregates a single sample under component and
// emits [db-slow-writer] if hold_ms > configured threshold (default
// 500ms). queryForLog is truncated to 200 chars.
func recordWriterTiming(component string, wait, hold time.Duration, queryForLog string) {
	waitMs := float64(wait.Nanoseconds()) / 1e6
	holdMs := float64(hold.Nanoseconds()) / 1e6
	writerStatsAgg.get(component).record(waitMs, holdMs)
	if holdMs > getSlowWriterThresholdMs() {
		q := queryForLog
		if len(q) > 200 {
			q = q[:200]
		}
		log.Printf("[db-slow-writer] component=%s duration=%.1fms query=%s", component, holdMs, q)
	}
}

// writerMu serialises every wrapped writer call so the wait the next
// caller sees is the wait the perf snapshot can attribute. The single
// connection (SetMaxOpenConns(1)) also serialises writes, but the wait
// for it inside database/sql is invisible to Go — writerMu makes it
// Go-visible.
var writerMu sync.Mutex

// WriterExec wraps s.db.Exec with per-component wait/hold/contention
// instrumentation (issue #1340).
func (s *Store) WriterExec(component, query string, args ...interface{}) (sql.Result, error) {
	waitStart := time.Now()
	writerMu.Lock()
	wait := time.Since(waitStart)
	holdStart := time.Now()
	res, err := s.db.Exec(query, args...)
	hold := time.Since(holdStart)
	writerMu.Unlock()
	recordWriterTiming(component, wait, hold, query)
	return res, err
}

// WriterTx wraps Begin → fn → Commit under component tagging.
// hold_ms covers the whole tx so a slow body counts against its owner.
func (s *Store) WriterTx(component string, fn func(*sql.Tx) error) error {
	waitStart := time.Now()
	writerMu.Lock()
	wait := time.Since(waitStart)
	holdStart := time.Now()
	tx, err := s.db.Begin()
	if err != nil {
		hold := time.Since(holdStart)
		writerMu.Unlock()
		recordWriterTiming(component, wait, hold, "BEGIN")
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		hold := time.Since(holdStart)
		writerMu.Unlock()
		recordWriterTiming(component, wait, hold, "tx-body")
		return err
	}
	err = tx.Commit()
	hold := time.Since(holdStart)
	writerMu.Unlock()
	recordWriterTiming(component, wait, hold, "COMMIT")
	return err
}

// Wrap helpers below tag existing call sites with the canonical
// component names so the call sites read naturally. These keep the
// instrumentation out of the hot-path business logic.

// instrumentedExec is the package-internal pass-through used by call
// sites already inside db.go (PruneOldMetrics, RemoveStaleObservers).
// Equivalent to WriterExec, kept short for readability.
func (s *Store) instrumentedExec(component, query string, args ...interface{}) (sql.Result, error) {
	return s.WriterExec(component, query, args...)
}

// epochSecondsForLastSeen parses an RFC3339 timestamp to a unix-second
// value for the transmissions.last_seen denormalized column (#1690).
// Falls back to the current time on parse failure so the column is
// never seeded with 0 for a brand-new row.
func epochSecondsForLastSeen(rfc3339 string) int64 {
	if t, err := time.Parse(time.RFC3339, rfc3339); err == nil {
		return t.Unix()
	}
	return time.Now().UTC().Unix()
}
