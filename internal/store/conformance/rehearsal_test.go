package conformance

// Migration rehearsal on a real analyzer database. Skipped unless
// CORESCOPE_REHEARSAL_DB names a SQLite file (already migrated to the fork's
// schema) and CORESCOPE_TEST_PG_DSN is set. The file is opened read-only; the
// copy goes into a throwaway Postgres schema. Every table that has a storage
// package so far is copied, then each reader is compared across the two
// databases over the whole data set.
//
//	CORESCOPE_REHEARSAL_DB=/path/meshcore.db go test -run Rehearsal -v .

import (
	"context"
	"database/sql"
	"os"
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/clientrx"
	"github.com/meshcore-analyzer/store/declregions"
	"github.com/meshcore-analyzer/store/dialect"
	"github.com/meshcore-analyzer/store/dropped"
	"github.com/meshcore-analyzer/store/nodestore"
	"github.com/meshcore-analyzer/store/observerstore"
	"github.com/meshcore-analyzer/store/obsmetrics"
	"github.com/meshcore-analyzer/store/rewritefeed"
)

func TestRehearsalCopyRealDatabase(t *testing.T) {
	path := os.Getenv("CORESCOPE_REHEARSAL_DB")
	if path == "" {
		t.Skip("CORESCOPE_REHEARSAL_DB not set")
	}
	src, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	lite := backend{dialect.SQLite, src}

	// transmissions moves in its own slice; until then the feed's foreign key
	// and join get a stand-in with the joined columns, filled from the source.
	pg := openPostgres(t, feedTxPostgresDDL+obsmetrics.PostgresDDL+observerstore.PostgresDDL+dropped.PostgresDDL+rewritefeed.PostgresDDL+
		clientrx.PostgresReceptionsDDL+clientrx.PostgresRfDDL+declregions.PostgresDDL+nodestore.PostgresDDL)
	copyStandIns(t, src, pg.db)

	for _, c := range []struct {
		name string
		copy func(src, dst *sql.DB) (int64, error)
	}{
		{"nodes + inactive_nodes", nodestore.CopyToPostgres},
		{"observers", observerstore.CopyToPostgres},
		{"observer_metrics", obsmetrics.CopyToPostgres},
		{"dropped_packets", dropped.CopyToPostgres},
		{"tx_rewrite_feed", rewritefeed.CopyToPostgres},
		{"client_receptions + client_observers", clientrx.CopyReceptionsToPostgres},
		{"client_rf_samples + client_rx_observations", clientrx.CopyRfToPostgres},
		{"node_declared_regions", declregions.CopyToPostgres},
	} {
		var want int64
		countSQL := `SELECT COUNT(*) FROM ` + c.name
		switch c.name {
		case "nodes + inactive_nodes":
			countSQL = `SELECT (SELECT COUNT(*) FROM nodes) + (SELECT COUNT(*) FROM inactive_nodes)`
		case "client_receptions + client_observers":
			countSQL = `SELECT (SELECT COUNT(*) FROM client_receptions) + (SELECT COUNT(*) FROM client_observers)`
		case "client_rf_samples + client_rx_observations":
			countSQL = `SELECT (SELECT COUNT(*) FROM client_rf_samples) + (SELECT COUNT(*) FROM client_rx_observations)`
		}
		if err := src.QueryRow(countSQL).Scan(&want); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		n, err := c.copy(src, pg.db)
		if err != nil || n != want {
			t.Fatalf("%s: copied %d of %d: %v", c.name, n, want, err)
		}
		t.Logf("%-43s %7d rows copied", c.name, n)
	}

	compareMetrics(t, lite, pg)
	compareDropped(t, lite, pg)
	compareFeed(t, lite, pg)
	compareClientRx(t, lite, pg)
	// D9: every observer keeps its key, SQLite's rowid becoming Postgres's idx.
	liteKeys := map[string]int64{}
	rows, err := lite.db.Query(`SELECT id, rowid FROM observers`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var k int64
		rows.Scan(&id, &k)
		liteKeys[id] = k
	}
	rows.Close()
	pgKeys := map[string]int64{}
	rows, err = pg.db.Query(`SELECT id, idx FROM observers`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var k int64
		rows.Scan(&id, &k)
		pgKeys[id] = k
	}
	rows.Close()
	if !reflect.DeepEqual(liteKeys, pgKeys) {
		t.Fatalf("observer keys differ:\nsqlite rowid %v\npostgres idx %v", liteKeys, pgKeys)
	}
	t.Logf("observers: %d keys identical (rowid = idx)", len(liteKeys))
	for _, table := range []string{"nodes", "inactive_nodes"} {
		a, b := allRowsBy(t, lite, table, "public_key"), allRowsBy(t, pg, table, "public_key")
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("%s rows differ: %d vs %d", table, len(a), len(b))
		}
		t.Logf("%s: %d rows identical on both", table, len(a))
	}
}

// copyStandIns fills the transmissions stand-in the readers join against,
// with the joined columns only.
func copyStandIns(t *testing.T, src, dst *sql.DB) {
	t.Helper()
	tx, err := dst.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows, err := src.Query(`SELECT id, decoded_json, scope_name FROM transmissions`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id int64
		var dec, scope sql.NullString
		if err := rows.Scan(&id, &dec, &scope); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO transmissions (id, decoded_json, scope_name) VALUES ($1, $2, $3)`, id, dec, scope); err != nil {
			t.Fatal(err)
		}
	}
	rows.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func compareClientRx(t *testing.T, lite, pg backend) {
	world := clientrx.Filter{BBox: clientrx.BBox{MinLat: -90, MinLon: -180, MaxLat: 90, MaxLon: 180}}
	a, errA := clientrx.NewReader(lite.db, lite.d).Coverage(world)
	b, errB := clientrx.NewReader(pg.db, pg.d).Coverage(world)
	if errA != nil || errB != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("clientrx Coverage: %d vs %d (%v / %v)", len(a), len(b), errA, errB)
	}
	var la, lb []clientrx.LeaderRow
	clientrx.NewReader(lite.db, lite.d).ForEachLeaderRow(context.Background(), "", 1_000_000, func(x clientrx.LeaderRow) error { la = append(la, x); return nil })
	clientrx.NewReader(pg.db, pg.d).ForEachLeaderRow(context.Background(), "", 1_000_000, func(x clientrx.LeaderRow) error { lb = append(lb, x); return nil })
	if !reflect.DeepEqual(la, lb) {
		t.Fatalf("clientrx leader rows: %d vs %d", len(la), len(lb))
	}
	t.Logf("client_receptions: %d coverage rows, %d leader rows identical on both", len(a), len(la))
	for _, table := range []string{"client_rf_samples", "client_rx_observations", "node_declared_regions"} {
		ra, rb := allRows(t, lite.db, table), allRows(t, pg.db, table)
		if !reflect.DeepEqual(ra, rb) {
			t.Fatalf("%s rows differ: %d vs %d", table, len(ra), len(rb))
		}
		t.Logf("%s: %d rows identical on both", table, len(ra))
	}
}

func compareMetrics(t *testing.T, lite, pg backend) {
	rl, rp := obsmetrics.NewReader(lite.db, lite.d), obsmetrics.NewReader(pg.db, pg.d)
	ids := distinct(t, lite.db, `SELECT DISTINCT observer_id FROM observer_metrics`)
	var latest string
	lite.db.QueryRow(`SELECT COALESCE(MAX(timestamp), '') FROM observer_metrics`).Scan(&latest)
	compared := 0
	for _, id := range ids {
		for _, res := range []string{"", "1h", "1d"} {
			a, errA := rl.Series(id, "", "", res)
			b, errB := rp.Series(id, "", "", res)
			if errA != nil || errB != nil || !reflect.DeepEqual(a, b) {
				t.Fatalf("Series(%s, %q): %d vs %d samples (%v / %v)", id, res, len(a), len(b), errA, errB)
			}
			compared += len(a)
		}
		a, _ := rl.BatteryHistory(id, "")
		b, _ := rp.BatteryHistory(id, "")
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("BatteryHistory(%s): %d vs %d", id, len(a), len(b))
		}
	}
	for _, since := range []string{"", latest} {
		a, errA := rl.Summary(since)
		b, errB := rp.Summary(since)
		if errA != nil || errB != nil || !reflect.DeepEqual(a, b) {
			t.Fatalf("Summary(%q):\nsqlite   %s\npostgres %s", since, fmtRows(a), fmtRows(b))
		}
		na, _ := rl.NoiseFloorSeries(since)
		nb, _ := rp.NoiseFloorSeries(since)
		if !reflect.DeepEqual(na, nb) {
			t.Fatalf("NoiseFloorSeries(%q) differs", since)
		}
		aa, _ := rl.AirtimeSamples(since)
		ab, _ := rp.AirtimeSamples(since)
		if !reflect.DeepEqual(aa, ab) {
			t.Fatalf("AirtimeSamples(%q): %d vs %d", since, len(aa), len(ab))
		}
	}
	t.Logf("observer_metrics: %d observers, %d series points identical on both", len(ids), compared)
}

func compareDropped(t *testing.T, lite, pg backend) {
	a, errA := dropped.NewReader(lite.db, lite.d).List(500, "", "")
	b, errB := dropped.NewReader(pg.db, pg.d).List(500, "", "")
	if errA != nil || errB != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("dropped List:\nsqlite   %+v (%v)\npostgres %+v (%v)", a, errA, b, errB)
	}
	t.Logf("dropped_packets: %d rows identical on both", len(a))
}

func compareFeed(t *testing.T, lite, pg backend) {
	a, errA := rewritefeed.NewReader(lite.db, lite.d).Tail(0, 1_000_000, true)
	b, errB := rewritefeed.NewReader(pg.db, pg.d).Tail(0, 1_000_000, true)
	if errA != nil || errB != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("feed Tail: %d vs %d (%v / %v)", len(a), len(b), errA, errB)
	}
	t.Logf("tx_rewrite_feed: %d rows identical on both", len(a))
}

func distinct(t *testing.T, db *sql.DB, q string) []string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		out = append(out, s)
	}
	return out
}
