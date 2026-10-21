package conformance

import (
	"regexp"
	"testing"

	"github.com/meshcore-analyzer/store/dropped"
)

// droppedSQLiteDDL is what the ingestor's dropped_packets_v1 migration creates.
const droppedSQLiteDDL = `
CREATE TABLE dropped_packets (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	hash TEXT,
	raw_hex TEXT,
	reason TEXT NOT NULL,
	observer_id TEXT,
	observer_name TEXT,
	node_pubkey TEXT,
	node_name TEXT,
	dropped_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_dropped_observer ON dropped_packets(observer_id);
CREATE INDEX idx_dropped_node ON dropped_packets(node_pubkey);
`

func eachDroppedBackend(t *testing.T, fn func(t *testing.T, b backend)) {
	eachBackend(t, droppedSQLiteDDL, dropped.PostgresDDL, fn)
}

// putDropped inserts a row with a fixed dropped_at, which the Writer leaves to
// the column default, so ordering and pruning can be tested exactly.
func putDropped(t *testing.T, b backend, reason, obs, node, at string) {
	t.Helper()
	_, err := b.db.Exec(b.d.Rebind(`INSERT INTO dropped_packets (reason, observer_id, node_pubkey, dropped_at) VALUES (?, ?, ?, ?)`),
		reason, obs, node, at)
	if err != nil {
		t.Fatal(err)
	}
}

func reasons(rows []dropped.Row) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Reason.String)
	}
	return out
}

func TestDroppedInsertRoundTripAndDefaultTimestamp(t *testing.T) {
	eachDroppedBackend(t, func(t *testing.T, b backend) {
		w := dropped.NewWriter(b.db, b.d)
		if err := w.Insert(dropped.Packet{Hash: "h1", RawHex: "beef", Reason: "bad signature",
			ObserverID: "OBS", ObserverName: "Obs", NodePubKey: "abcd", NodeName: "Node"}); err != nil {
			t.Fatal(err)
		}
		got, err := dropped.NewReader(b.db, b.d).List(10, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Fatalf("got %d rows", len(got))
		}
		r := got[0]
		if r.Hash.String != "h1" || r.RawHex.String != "beef" || r.Reason.String != "bad signature" ||
			r.ObserverID.String != "OBS" || r.ObserverName.String != "Obs" ||
			r.NodePubKey.String != "abcd" || r.NodeName.String != "Node" || r.ID < 1 {
			t.Fatalf("round trip: %+v", r)
		}
		// Both databases must read dropped_at back as RFC 3339, the form the
		// SQLite driver produces for a DATETIME column and /api returns.
		if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`).MatchString(r.DroppedAt.String) {
			t.Fatalf("dropped_at %q is not RFC 3339", r.DroppedAt.String)
		}
		// ...while storing SQLite's CURRENT_TIMESTAMP text, which the prune compares.
		var stored string
		if err := b.db.QueryRow(`SELECT CAST(dropped_at AS TEXT) FROM dropped_packets`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$`).MatchString(stored) {
			t.Fatalf("stored dropped_at %q is not YYYY-MM-DD HH:MM:SS", stored)
		}
	})
}

func TestDroppedListOrderFiltersAndLimit(t *testing.T) {
	eachDroppedBackend(t, func(t *testing.T, b backend) {
		putDropped(t, b, "a", "O1", "n1", "2026-10-20 10:00:00")
		putDropped(t, b, "b", "O1", "n2", "2026-10-20 11:00:00")
		putDropped(t, b, "c", "O2", "n1", "2026-10-20 11:00:00") // same second as b, inserted later
		putDropped(t, b, "d", "O2", "n2", "2026-10-20 09:00:00")
		r := dropped.NewReader(b.db, b.d)

		cases := []struct {
			name, obs, node string
			limit           int
			want            []string
		}{
			{"all newest first, ties newest-inserted first", "", "", 10, []string{"c", "b", "a", "d"}},
			{"limit", "", "", 2, []string{"c", "b"}},
			{"observer", "O1", "", 10, []string{"b", "a"}},
			{"node", "", "n1", 10, []string{"c", "a"}},
			{"observer and node", "O2", "n2", 10, []string{"d"}},
		}
		for _, c := range cases {
			got, err := r.List(c.limit, c.obs, c.node)
			if err != nil {
				t.Fatal(err)
			}
			if g := reasons(got); !equalStrings(g, c.want) {
				t.Errorf("%s: got %v, want %v", c.name, g, c.want)
			}
		}
		if n, err := r.Count(); err != nil || n != 4 {
			t.Fatalf("count %d, %v", n, err)
		}
	})
}

// TestDroppedPruneComparesAsText pins the existing behaviour: the RFC 3339
// cutoff is compared as text against "YYYY-MM-DD HH:MM:SS", so every row from
// the cutoff day is pruned whatever its time. Both databases must agree.
func TestDroppedPruneComparesAsText(t *testing.T) {
	eachDroppedBackend(t, func(t *testing.T, b backend) {
		putDropped(t, b, "older day", "", "", "2026-10-12 23:59:59")
		putDropped(t, b, "cutoff day, after the cutoff time", "", "", "2026-10-13 18:00:00")
		putDropped(t, b, "next day", "", "", "2026-10-14 00:00:00")
		n, err := dropped.NewWriter(b.db, b.d).Prune("2026-10-13T12:00:00Z")
		if err != nil {
			t.Fatal(err)
		}
		left, _ := dropped.NewReader(b.db, b.d).List(10, "", "")
		if n != 2 || !equalStrings(reasons(left), []string{"next day"}) {
			t.Fatalf("pruned %d, left %v", n, reasons(left))
		}
	})
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
