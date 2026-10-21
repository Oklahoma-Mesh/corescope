package conformance

import (
	"context"
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/rewritefeed"
)

// Minimal transmissions for the feed's foreign key and join. The real table
// moves to Postgres in a later slice; only the joined columns matter here.
const (
	feedTxSQLiteDDL   = `CREATE TABLE transmissions (id INTEGER PRIMARY KEY, decoded_json TEXT, scope_name TEXT);`
	feedTxPostgresDDL = `CREATE TABLE transmissions (id BIGINT PRIMARY KEY, decoded_json TEXT, scope_name TEXT);`
)

// feedSQLiteDDL is tx_rewrite_feed as internal/dbschema's ensureKeyBackfill
// creates it.
const feedSQLiteDDL = `
CREATE TABLE tx_rewrite_feed (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	tx_id INTEGER NOT NULL REFERENCES transmissions(id) ON DELETE CASCADE,
	created_at INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER))
);
CREATE INDEX idx_tx_rewrite_feed_created ON tx_rewrite_feed(created_at);
CREATE INDEX idx_tx_rewrite_feed_tx ON tx_rewrite_feed(tx_id);
`

func eachFeedBackend(t *testing.T, fn func(t *testing.T, b backend)) {
	eachBackend(t, feedTxSQLiteDDL+feedSQLiteDDL, feedTxPostgresDDL+rewritefeed.PostgresDDL, fn)
}

func putTx(t *testing.T, b backend, id int, decoded, scope string) {
	t.Helper()
	if _, err := b.db.Exec(b.d.Rebind(`INSERT INTO transmissions (id, decoded_json, scope_name) VALUES (?, ?, ?)`), id, decoded, scope); err != nil {
		t.Fatal(err)
	}
}

func appendFeed(t *testing.T, b backend, txIDs ...int64) {
	t.Helper()
	w := rewritefeed.NewWriter(b.d)
	for _, id := range txIDs {
		if err := w.Append(context.Background(), b.db, id); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFeedPresent(t *testing.T) {
	eachBackend(t, feedTxSQLiteDDL, feedTxPostgresDDL, func(t *testing.T, b backend) {
		r := rewritefeed.NewReader(b.db, b.d)
		if r.Present() {
			t.Fatal("Present before the table exists")
		}
		ddl := feedSQLiteDDL
		if b.d.String() == "postgres" {
			ddl = rewritefeed.PostgresDDL
		}
		if _, err := b.db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
		if !r.Present() {
			t.Fatal("not Present after creating the table")
		}
	})
}

func TestFeedAppendFollowsTheTransaction(t *testing.T) {
	eachFeedBackend(t, func(t *testing.T, b backend) {
		putTx(t, b, 1, `{"a":1}`, "")
		ctx := context.Background()
		w := rewritefeed.NewWriter(b.d)

		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Append(ctx, tx, 1); err != nil {
			t.Fatal(err)
		}
		tx.Rollback()
		r := rewritefeed.NewReader(b.db, b.d)
		if id, err := r.MaxID(); err != nil || id != 0 {
			t.Fatalf("after rollback MaxID = %d, %v; want 0", id, err)
		}

		tx, _ = b.db.BeginTx(ctx, nil)
		if err := w.Append(ctx, tx, 1); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if id, err := r.MaxID(); err != nil || id < 1 {
			t.Fatalf("after commit MaxID = %d, %v", id, err)
		}
	})
}

func TestFeedTail(t *testing.T) {
	eachFeedBackend(t, func(t *testing.T, b backend) {
		putTx(t, b, 10, `{"v":10}`, "#tulsa")
		putTx(t, b, 11, `{"v":11}`, "")
		appendFeed(t, b, 11, 10, 11)
		r := rewritefeed.NewReader(b.db, b.d)

		all, err := r.Tail(0, 100, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(all) != 3 || all[0].TxID != 11 || all[1].TxID != 10 || all[2].TxID != 11 {
			t.Fatalf("order: %+v", all)
		}
		if all[1].Decoded.String != `{"v":10}` || all[1].Scope.String != "#tulsa" {
			t.Fatalf("joined values: %+v", all[1])
		}

		page, err := r.Tail(all[0].ID, 1, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) != 1 || page[0].ID != all[1].ID || page[0].Scope.Valid {
			t.Fatalf("cursor/limit/no-scope: %+v", page)
		}
	})
}

func TestFeedCascadesOnTransmissionDelete(t *testing.T) {
	eachFeedBackend(t, func(t *testing.T, b backend) {
		putTx(t, b, 1, "", "")
		putTx(t, b, 2, "", "")
		appendFeed(t, b, 1, 2, 1)
		if _, err := b.db.Exec(`DELETE FROM transmissions WHERE id = 1`); err != nil {
			t.Fatal(err)
		}
		left, err := rewritefeed.NewReader(b.db, b.d).Tail(0, 100, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(left) != 1 || left[0].TxID != 2 {
			t.Fatalf("after deleting tx 1: %+v", left)
		}
	})
}

func TestFeedPrune(t *testing.T) {
	eachFeedBackend(t, func(t *testing.T, b backend) {
		putTx(t, b, 1, "", "")
		for _, at := range []int64{1000, 2000, 3000} {
			if _, err := b.db.Exec(b.d.Rebind(`INSERT INTO tx_rewrite_feed (tx_id, created_at) VALUES (?, ?)`), 1, at); err != nil {
				t.Fatal(err)
			}
		}
		if err := rewritefeed.NewWriter(b.d).Prune(context.Background(), b.db, 2500); err != nil {
			t.Fatal(err)
		}
		var left []int64
		rows, err := b.db.Query(`SELECT created_at FROM tx_rewrite_feed ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var c int64
			rows.Scan(&c)
			left = append(left, c)
		}
		if !reflect.DeepEqual(left, []int64{3000}) {
			t.Fatalf("left %v", left)
		}
	})
}

func TestFeedDefaultCreatedAtIsUnixSeconds(t *testing.T) {
	eachFeedBackend(t, func(t *testing.T, b backend) {
		putTx(t, b, 1, "", "")
		appendFeed(t, b, 1)
		var c int64
		if err := b.db.QueryRow(`SELECT created_at FROM tx_rewrite_feed`).Scan(&c); err != nil {
			t.Fatal(err)
		}
		// Any sane "now" in Unix seconds; milliseconds or a zero would fail.
		if c < 1_700_000_000 || c > 4_000_000_000 {
			t.Fatalf("created_at default %d is not Unix seconds", c)
		}
	})
}

func TestCopyRewriteFeed(t *testing.T) {
	bothBackends(t, feedTxSQLiteDDL+feedSQLiteDDL, feedTxPostgresDDL+rewritefeed.PostgresDDL, func(t *testing.T, lite, pg backend) {
		for _, b := range []backend{lite, pg} { // transmissions are copied by their own slice
			putTx(t, b, 5, `{"x":5}`, "#a")
			putTx(t, b, 6, `{"x":6}`, "")
		}
		appendFeed(t, lite, 5, 6)
		if _, err := lite.db.Exec(`INSERT INTO tx_rewrite_feed (id, tx_id, created_at) VALUES (90, 5, 1234)`); err != nil {
			t.Fatal(err)
		}
		n, err := rewritefeed.CopyToPostgres(lite.db, pg.db)
		if err != nil || n != 3 {
			t.Fatalf("copied %d, %v", n, err)
		}
		a, _ := rewritefeed.NewReader(lite.db, lite.d).Tail(0, 100, true)
		bb, _ := rewritefeed.NewReader(pg.db, pg.d).Tail(0, 100, true)
		if !reflect.DeepEqual(a, bb) {
			t.Fatalf("Tail differs:\nsqlite   %+v\npostgres %+v", a, bb)
		}
		appendFeed(t, pg, 6)
		if id, _ := rewritefeed.NewReader(pg.db, pg.d).MaxID(); id != 91 {
			t.Fatalf("first id after copy = %d, want 91", id)
		}
	})
}
