package nodestore

import (
	"encoding/json"
	"strings"
)

// The server reads nodes through these builders: each returns the SQL (and
// arguments) and the server keeps executing it, scanning rows into its
// response shapes and preparing the hot counts. Plain statements stay at
// their call sites (D17).

// ListFilter selects and orders the node list (GET /api/nodes).
type ListFilter struct {
	Role            string
	Search          string // case-insensitive substring of name
	FirstSeenBefore string // first_seen <= this
	LastSeenAfter   string // last_seen > this
	// RegionCodes keeps nodes that sent an advert received by an observer in
	// one of these IATA codes (upper-case, trimmed). An observer's report of
	// its own transmission (direction 'tx') is not a reception.
	RegionCodes []string
	// RegionPubkeys, when non-nil, keeps only these keys; empty matches none.
	RegionPubkeys []string
	SortBy        string // "name", "lastSeen", "packetCount"; anything else is lastSeen
	Limit, Offset int
}

// List returns the count query and the page query for f, selecting cols.
// Ties in the sort key break on public_key, so a page does not depend on
// row order.
func List(cols string, f ListFilter) (countSQL string, countArgs []interface{}, pageSQL string, pageArgs []interface{}, err error) {
	var where []string
	var args []interface{}
	if f.Role != "" {
		where = append(where, "role = ?")
		args = append(args, f.Role)
	}
	if f.Search != "" {
		where = append(where, "name ILIKE ?")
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
		// #1143: from_pubkey is indexed and filled at ingest for adverts, so
		// this never parses decoded_json.
		where = append(where, `public_key IN (
			SELECT DISTINCT t.from_pubkey
			FROM transmissions t
			JOIN observations o ON o.transmission_id = t.id
			JOIN observers obs ON obs.idx = o.observer_idx
			WHERE t.payload_type = 4
			AND o.direction IS DISTINCT FROM 'tx'
			AND UPPER(TRIM(obs.iata)) IN (`+strings.TrimSuffix(strings.Repeat("?,", len(f.RegionCodes)), ",")+`)
		)`)
		for _, c := range f.RegionCodes {
			args = append(args, c)
		}
	}
	if f.RegionPubkeys != nil {
		if len(f.RegionPubkeys) == 0 {
			where = append(where, "1 = 0")
		} else {
			// One JSON parameter rather than a placeholder per key: a region
			// can hold thousands of nodes.
			keys, err := json.Marshal(f.RegionPubkeys)
			if err != nil {
				return "", nil, "", nil, err
			}
			where = append(where, "public_key IN (SELECT json_array_elements_text(?::json))")
			args = append(args, string(keys))
		}
	}
	w := ""
	if len(where) > 0 {
		w = " WHERE " + strings.Join(where, " AND ")
	}

	// NULLs first for ascending, last for descending, as the list has always
	// sorted them (Postgres's defaults are the other way round).
	order := "last_seen DESC NULLS LAST"
	switch f.SortBy {
	case "name":
		order = "name ASC NULLS FIRST"
	case "packetCount":
		order = "advert_count DESC NULLS LAST"
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	countSQL = "SELECT COUNT(*) FROM nodes" + w
	pageSQL = "SELECT " + cols + " FROM nodes" + w + " ORDER BY " + order + ", public_key LIMIT ? OFFSET ?"
	pageArgs = append(append([]interface{}{}, args...), limit, f.Offset)
	return countSQL, args, pageSQL, pageArgs, nil
}

// Search finds nodes whose name contains query (any case) or whose key
// starts with it, most recently seen first. Arguments: "%query%",
// "query%", limit.
func Search(cols string) string {
	return "SELECT " + cols + " FROM nodes WHERE name ILIKE ? OR public_key ILIKE ?" +
		" ORDER BY last_seen DESC NULLS LAST, public_key LIMIT ?"
}

// SearchExactName finds nodes whose name equals query (ASCII case ignored, as
// SQLite's NOCASE did), most recently seen first. Arguments: query, limit.
func SearchExactName(cols string) string {
	return "SELECT " + cols + " FROM nodes WHERE LOWER(name) = LOWER(?)" +
		" ORDER BY last_seen DESC NULLS LAST, public_key LIMIT ?"
}

// ByPrefix finds up to two nodes whose key starts with a prefix (any case):
// two is enough to tell unique from ambiguous. Argument: "prefix%".
func ByPrefix(cols string) string {
	return "SELECT " + cols + " FROM nodes WHERE public_key ILIKE ? ORDER BY public_key LIMIT 2"
}

// PrefixBatch resolves several key prefixes in one query, up to two nodes
// each: the per-prefix LIMIT sits in an aliased subquery of each UNION ALL
// term. Each prefix binds twice: the prefix itself (returned as pfx) and
// "prefix%".
func PrefixBatch(n int) string {
	const part = "SELECT * FROM (SELECT ? AS pfx, public_key, COALESCE(name,'') AS nm FROM nodes WHERE " +
		"public_key ILIKE ? ORDER BY public_key LIMIT 2) AS p"
	parts := make([]string, n)
	for i := range parts {
		parts[i] = part
	}
	return strings.Join(parts, " UNION ALL ")
}

// ByName lists every node's key, name and position by name, unnamed nodes
// first (geo-filter prune preview).
const ByName = "SELECT public_key, name, lat, lon FROM nodes ORDER BY name ASC NULLS FIRST, public_key"

// RecentlySeen lists nodes most recently seen first. Argument: limit.
const RecentlySeen = "SELECT public_key, name, role, lat, lon FROM nodes ORDER BY last_seen DESC NULLS LAST, public_key LIMIT ?"
