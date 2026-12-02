package main

import (
	"database/sql"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meshcore-analyzer/channel"
	"github.com/meshcore-analyzer/pgconn"
)

// Approved hashtag channels (docs/user-guide/accounts.md, Channel proposals).
// The server owns the users schema; the ingestor only reads it, in read-only
// sessions, with raw SQL, once per approvedChannelsRefresh, and never writes
// it (AGENTS.md, read/write separation).

const approvedChannelsRefresh = time.Minute

// approvedChannelsQuery is pinned in internal/users/proposals_test.go
// (ingestorApprovedQuery), which checks it against ApprovedSubjects.
const approvedChannelsQuery = `SELECT subject FROM proposals WHERE kind = 'hashtag_channel' AND status = 'approved' ORDER BY decided_at, id LIMIT ?`

// channelKeySet hands each message the current channel key map. Snapshots
// are never mutated after they are stored, so decoders read them without a
// lock. refresh is called from one goroutine only (startup, then the ticker).
type channelKeySet struct {
	configured map[string]string
	pgDSN      string // the Postgres database whose users schema is read
	max        int
	cur        atomic.Pointer[map[string]string]

	db       *sql.DB // opened lazily, read-only
	failing  bool    // the last read failed; logged once per failure streak
	approved int     // approved keys in the current snapshot

	// mu serialises the two writers, refresh (approved channels) and
	// setCatalog (catalogue worker, #2107), so neither drops the other's
	// tier. Readers never take it.
	mu            sync.Mutex
	approvedNames []string          // last successful read, re-merged by setCatalog
	catalog       map[string]string // promoted catalogue tier (lowest)
}

// newChannelKeySet starts with the configured keys (the very map
// loadChannelKeys built, so the feature off changes nothing).
func newChannelKeySet(configured map[string]string, pgDSN string, max int) *channelKeySet {
	s := &channelKeySet{configured: configured, pgDSN: pgDSN, max: max}
	s.cur.Store(&configured)
	return s
}

// Snapshot returns the key map to decode one message with.
func (s *channelKeySet) Snapshot() map[string]string { return *s.cur.Load() }

// current returns the snapshot pointer itself. refresh stores a new one on
// every successful read, changed or not, so callers that compare pointers
// must treat a new one as "maybe changed" (see keyBackfiller.keySetMoved).
func (s *channelKeySet) current() *map[string]string { return s.cur.Load() }

// refresh re-reads the approved names and swaps in configured + approved.
// A failed read keeps the current snapshot: only a successful read changes
// the set, so an unreachable database never drops a key.
func (s *channelKeySet) refresh() {
	s.mu.Lock()
	defer s.mu.Unlock()
	names, err := s.readApproved()
	if err != nil {
		if !s.failing {
			log.Printf("[channels] approved channels unavailable (%v); keeping the %d keys in force", err, len(s.Snapshot()))
			s.failing = true
		}
		return
	}
	if s.failing {
		log.Printf("[channels] approved channels readable again")
		s.failing = false
	}
	next, added := mergeApprovedKeys(s.configured, names)
	if added != s.approved {
		log.Printf("[channels] %d approved hashtag channel(s) in force", added)
	}
	s.approved = added
	s.approvedNames = names
	mergeCatalogChannels(next, s.catalog)
	s.cur.Store(&next)
}

// setCatalog replaces the catalogue tier (name -> key hex) and swaps in a new
// snapshot: configured, then approved, then the catalogue. Returns the
// catalogue names newly in force.
func (s *channelKeySet) setCatalog(keys map[string]string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.Snapshot()
	cat := make(map[string]string, len(keys))
	for name, key := range keys {
		cat[name] = key
	}
	s.catalog = cat
	next, _ := mergeApprovedKeys(s.configured, s.approvedNames)
	inForce := mergeCatalogChannels(next, cat)
	var added []string
	for _, name := range inForce {
		if _, had := old[name]; !had {
			added = append(added, name)
		}
	}
	s.cur.Store(&next)
	return added
}

// mergeCatalogChannels adds the catalogue tier to keys in place. A name that
// is already there keeps its key, and a catalogue key whose secret is already
// in force under another name is skipped: the higher tier owns that channel
// and its decrypted rows keep the name the operator gave it. Returns the
// catalogue names added, sorted.
func mergeCatalogChannels(keys map[string]string, catalog map[string]string) []string {
	if len(catalog) == 0 {
		return nil
	}
	secrets := make(map[string]bool, len(keys))
	for _, k := range keys {
		secrets[strings.ToLower(k)] = true
	}
	names := make([]string, 0, len(catalog))
	for name := range catalog {
		names = append(names, name)
	}
	sort.Strings(names) // deterministic when two catalogue names share a secret
	var added []string
	for _, name := range names {
		k := catalog[name]
		if _, exists := keys[name]; exists || secrets[strings.ToLower(k)] {
			continue
		}
		keys[name] = k
		secrets[strings.ToLower(k)] = true
		added = append(added, name)
	}
	return added
}

func (s *channelKeySet) readApproved() ([]string, error) {
	if s.db == nil {
		db, err := openUsersReadOnly(s.pgDSN)
		if err != nil {
			return nil, err
		}
		s.db = db
	}
	rows, err := s.db.Query(approvedChannelsQuery, s.max)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// usersPostgresSchema is the schema the server keeps accounts in
// (internal/users.PostgresSchema; this process reads it with raw SQL and does
// not import that package). A variable only so tests can use a schema of
// their own.
var usersPostgresSchema = "users"

// openUsersReadOnly opens the server's account data for reading: the users
// schema of the Postgres database at pgDSN, in read-only sessions, so this
// process cannot write it.
func openUsersReadOnly(pgDSN string) (*sql.DB, error) {
	dsn, err := pgconn.WithParam(pgDSN, "search_path", usersPostgresSchema)
	if err == nil {
		dsn, err = pgconn.WithParam(dsn, "default_transaction_read_only", "on")
	}
	if err != nil {
		return nil, err
	}
	db, err := pgconn.Open(dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// isMissingTable reports a query against a table that does not exist yet
// (Postgres's undefined_table code as pgx reports it).
func isMissingTable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "SQLSTATE 42P01")
}

// mergeApprovedKeys returns a new map: the configured keys plus a derived key
// per approved name that passes channel.ValidateHashtagName unchanged and is
// not configured already (a configured name always wins). The second result
// counts the approved keys added.
func mergeApprovedKeys(configured map[string]string, names []string) (map[string]string, int) {
	next := make(map[string]string, len(configured)+len(names))
	for k, v := range configured {
		next[k] = v
	}
	added := 0
	for _, raw := range names {
		name, err := channel.ValidateHashtagName(raw)
		if err != nil || name != raw {
			continue
		}
		if _, ok := next[name]; ok {
			continue
		}
		next[name] = deriveHashtagChannelKey(name)
		added++
	}
	return next, added
}

// Close closes the read-only handle, if any.
func (s *channelKeySet) Close() {
	if s.db != nil {
		s.db.Close()
	}
}
