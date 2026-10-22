package nodestore

import (
	"encoding/json"
	"strings"

	"github.com/meshcore-analyzer/store/dialect"
)

// The server reads nodes through these builders: each returns dialect-correct
// SQL (and arguments) and the server keeps executing it, scanning rows into
// its response shapes and preparing the hot counts. Statements whose only
// difference between the databases is the placeholder style stay at their
// call sites (D17); these are the ones that differ in substance.

// ListFilter selects and orders the node list (GET /api/nodes).
type ListFilter struct {
	Role            string
	Search          string // case-insensitive substring of name
	FirstSeenBefore string // first_seen <= this
	LastSeenAfter   string // last_seen > this
	// RegionCodes keeps nodes that sent an advert heard by an observer in
	// one of these IATA codes (upper-case, trimmed). V3 selects the v3
	// observations schema (observer_idx); otherwise observer_id.
	RegionCodes []string
	V3          bool
	// RegionPubkeys, when non-nil, keeps only these keys; empty matches none.
	RegionPubkeys []string
	SortBy        string // "name", "lastSeen", "packetCount"; anything else is lastSeen
	Limit, Offset int
}

// List returns the count query and the page query for f, selecting cols.
// Ties in the sort key break on public_key, so a page is the same on both
// databases and does not depend on row order.
func List(d dialect.Dialect, cols string, f ListFilter) (countSQL string, countArgs []interface{}, pageSQL string, pageArgs []interface{}, err error) {
	var where []string
	var args []interface{}
	if f.Role != "" {
		where = append(where, "role = ?")
		args = append(args, f.Role)
	}
	if f.Search != "" {
		where = append(where, d.Like("name"))
		args = append(args, "%"+f.Search+"%")
	}
	if f.FirstSeenBefore != "" {
		where = append(where, "first_seen <= ?")
		args = append(args, f.FirstSeenBefore)
	}
	if f.LastSeenAfter != "" {
		where = append(where, "last_seen > ?")
		args = append(args, f.LastSeenAfter)
	}
	if len(f.RegionCodes) > 0 {
		join := d.ObserverKey("obs") + " = o.observer_idx"
		if !f.V3 {
			join = "obs.id = o.observer_id"
		}
		// #1143: from_pubkey is indexed and filled at ingest for adverts, so
		// this never parses decoded_json.
		where = append(where, `public_key IN (
			SELECT DISTINCT t.from_pubkey
			FROM transmissions t
			JOIN observations o ON o.transmission_id = t.id
			JOIN observers obs ON `+join+`
			WHERE t.payload_type = 4
			AND UPPER(TRIM(obs.iata)) IN (`+strings.TrimSuffix(strings.Repeat("?,", len(f.RegionCodes)), ",")+`)
		)`)
		for _, c := range f.RegionCodes {
			args = append(args, c)
		}
	}
	if f.RegionPubkeys != nil {
		if len(f.RegionPubkeys) == 0 {
			where = append(where, dialect.False)
		} else {
			// One JSON parameter rather than a placeholder per key: a region
			// can hold thousands of nodes.
			keys, err := json.Marshal(f.RegionPubkeys)
			if err != nil {
				return "", nil, "", nil, err
			}
			where = append(where, d.InJSONArray("public_key"))
			args = append(args, string(keys))
		}
	}
	w := ""
	if len(where) > 0 {
		w = " WHERE " + strings.Join(where, " AND ")
	}

	// NULLs where SQLite has always put them: first for ascending, last for
	// descending (Postgres's defaults are the other way round).
	order := d.DescNullsLast("last_seen")
	switch f.SortBy {
	case "name":
		order = d.AscNullsFirst("name")
	case "packetCount":
		order = d.DescNullsLast("advert_count")
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	countSQL = d.Rebind("SELECT COUNT(*) FROM nodes" + w)
	pageSQL = d.Rebind("SELECT " + cols + " FROM nodes" + w + " ORDER BY " + order + ", public_key LIMIT ? OFFSET ?")
	pageArgs = append(append([]interface{}{}, args...), limit, f.Offset)
	return countSQL, args, pageSQL, pageArgs, nil
}

// Search finds nodes whose name contains query (any case) or whose key
// starts with it, most recently seen first. Arguments: "%query%",
// "query%", limit.
func Search(d dialect.Dialect, cols string) string {
	return d.Rebind("SELECT " + cols + " FROM nodes WHERE " + d.Like("name") + " OR " + d.Like("public_key") +
		" ORDER BY " + d.DescNullsLast("last_seen") + ", public_key LIMIT ?")
}

// ByPrefix finds up to two nodes whose key starts with a prefix (any case):
// two is enough to tell unique from ambiguous. Argument: "prefix%".
func ByPrefix(d dialect.Dialect, cols string) string {
	return d.Rebind("SELECT " + cols + " FROM nodes WHERE " + d.Like("public_key") + " ORDER BY public_key LIMIT 2")
}

// PrefixBatch resolves several key prefixes in one query, up to two nodes
// each: the per-prefix LIMIT sits in a subquery because a bare LIMIT on a
// UNION ALL term is a SQLite syntax error. Each prefix binds twice: the
// prefix itself (returned as pfx) and "prefix%". The subquery is aliased,
// which both databases accept.
func PrefixBatch(d dialect.Dialect, n int) string {
	part := "SELECT * FROM (SELECT ? AS pfx, public_key, COALESCE(name,'') AS nm FROM nodes WHERE " +
		d.Like("public_key") + " ORDER BY public_key LIMIT 2) AS p"
	parts := make([]string, n)
	for i := range parts {
		parts[i] = part
	}
	return d.Rebind(strings.Join(parts, " UNION ALL "))
}

// ByName lists every node's key, name and position by name, unnamed nodes
// first (geo-filter prune preview).
func ByName(d dialect.Dialect) string {
	return "SELECT public_key, name, lat, lon FROM nodes ORDER BY " + d.AscNullsFirst("name") + ", public_key"
}

// RecentlySeen lists nodes most recently seen first. Argument: limit.
func RecentlySeen(d dialect.Dialect) string {
	return d.Rebind("SELECT public_key, name, role, lat, lon FROM nodes ORDER BY " + d.DescNullsLast("last_seen") + ", public_key LIMIT ?")
}
