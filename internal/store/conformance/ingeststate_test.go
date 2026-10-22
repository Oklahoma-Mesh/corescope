package conformance

import (
	"testing"

	"github.com/meshcore-analyzer/store/ingeststate"
)

// Starting a run replaces the previous run of that kind entirely, its start
// time included.
func TestStartKeyBackfillReplacesRun(t *testing.T) {
	eachBackend(t, ingeststate.PostgresDDL, func(t *testing.T, b backend) {
		if _, err := b.db.Exec(`INSERT INTO key_backfill_state (kind, run_fp, cursor, upper, rewritten, started_at)
			VALUES ('channel', 'old', 500, 900, 42, 1000), ('region', 'r', 1, 2, 3, 1000)`); err != nil {
			t.Fatal(err)
		}
		if _, err := b.db.Exec(b.d.Rebind(ingeststate.StartKeyBackfillSQL), "channel", "new", 1234); err != nil {
			t.Fatal(err)
		}
		var fp string
		var cursor, upper, rewritten, started int64
		if err := b.db.QueryRow(`SELECT run_fp, cursor, upper, rewritten, started_at FROM key_backfill_state WHERE kind = 'channel'`).
			Scan(&fp, &cursor, &upper, &rewritten, &started); err != nil {
			t.Fatal(err)
		}
		if fp != "new" || cursor != 0 || upper != 1234 || rewritten != 0 || started < 1_700_000_000 {
			t.Fatalf("run = %s %d %d %d started %d, want new 0 1234 0 and a fresh start time", fp, cursor, upper, rewritten, started)
		}
		var region string
		b.db.QueryRow(`SELECT run_fp FROM key_backfill_state WHERE kind = 'region'`).Scan(&region)
		if region != "r" {
			t.Fatalf("the other kind's run changed: %q", region)
		}
	})
}

func TestKeyBackfillDoneOnce(t *testing.T) {
	eachBackend(t, ingeststate.PostgresDDL, func(t *testing.T, b backend) {
		for _, k := range [][2]string{{"channel", "a"}, {"channel", "a"}, {"region", "a"}} {
			if _, err := b.db.Exec(b.d.Rebind(ingeststate.KeyBackfillDoneSQL), k[0], k[1]); err != nil {
				t.Fatal(err)
			}
		}
		var n int
		b.db.QueryRow(`SELECT COUNT(*) FROM key_backfill_done`).Scan(&n)
		if n != 2 {
			t.Fatalf("%d rows, want 2", n)
		}
	})
}
