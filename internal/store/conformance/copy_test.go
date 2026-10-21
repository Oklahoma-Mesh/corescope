package conformance

// SQLite-to-Postgres copy: fill a SQLite database through the normal write
// paths (and raw inserts for fixed timestamps), copy it, and require every
// reader to return the same thing from both databases.

import (
	"reflect"
	"testing"

	"github.com/meshcore-analyzer/store/dropped"
	"github.com/meshcore-analyzer/store/obsmetrics"
)

func TestCopyObserverMetrics(t *testing.T) {
	bothBackends(t, obsSQLiteDDL, obsPostgresDDL, func(t *testing.T, lite, pg backend) {
		w := mustWriter(t, lite)
		put(t, w, "AA", "2026-10-20T10:00:00Z", obsmetrics.Values{NoiseFloor: fp(-110.25), BatteryMv: ip(4100), TxAirSecs: ip(3)})
		put(t, w, "AA", "2026-10-20T10:05:00Z", obsmetrics.Values{NoiseFloor: fp(-100), BatteryMv: ip(4000), TxAirSecs: ip(9)})
		put(t, w, "abcd", "2026-10-20T10:00:00Z", obsmetrics.Values{BatteryMv: ip(3700), PacketsSent: ip(1), PacketsRecv: ip(2)})
		put(t, w, "BB", "2026-10-20T11:00:00Z", obsmetrics.Values{}) // every measurement NULL

		n, err := obsmetrics.CopyToPostgres(lite.db, pg.db)
		if err != nil {
			t.Fatal(err)
		}
		if n != 4 {
			t.Fatalf("copied %d rows, want 4", n)
		}
		rl, rp := obsmetrics.NewReader(lite.db, lite.d), obsmetrics.NewReader(pg.db, pg.d)
		for _, oid := range []string{"AA", "abcd", "BB"} {
			for _, res := range []string{"", "1h", "1d"} {
				a, errA := rl.Series(oid, "", "", res)
				b, errB := rp.Series(oid, "", "", res)
				if errA != nil || errB != nil || !reflect.DeepEqual(a, b) {
					t.Fatalf("Series(%s, %q) differs:\nsqlite   %+v (%v)\npostgres %+v (%v)", oid, res, a, errA, b, errB)
				}
			}
		}
		a, _ := rl.BatteryHistory("ABCD", "")
		b, _ := rp.BatteryHistory("ABCD", "")
		if !reflect.DeepEqual(a, b) || len(a) != 1 {
			t.Fatalf("BatteryHistory differs: %+v vs %+v", a, b)
		}
		sa, _ := rl.Summary("")
		sb, _ := rp.Summary("")
		if !reflect.DeepEqual(sa, sb) {
			t.Fatalf("Summary differs:\nsqlite   %s\npostgres %s", fmtRows(sa), fmtRows(sb))
		}
	})
}

func TestCopyDroppedPackets(t *testing.T) {
	bothBackends(t, droppedSQLiteDDL, dropped.PostgresDDL, func(t *testing.T, lite, pg backend) {
		w := dropped.NewWriter(lite.db, lite.d)
		if err := w.Insert(dropped.Packet{Hash: "h1", RawHex: "beef", Reason: "bad signature",
			ObserverID: "OBS", ObserverName: "Obs", NodePubKey: "abcd", NodeName: "Node"}); err != nil {
			t.Fatal(err)
		}
		putDropped(t, lite, "older", "O2", "n2", "2026-10-01 08:00:00")
		// A gap in the IDs must survive the copy, not be renumbered.
		if _, err := lite.db.Exec(`INSERT INTO dropped_packets (id, reason, dropped_at) VALUES (40, 'gap', '2026-10-02 09:00:00')`); err != nil {
			t.Fatal(err)
		}

		n, err := dropped.CopyToPostgres(lite.db, pg.db)
		if err != nil {
			t.Fatal(err)
		}
		if n != 3 {
			t.Fatalf("copied %d rows, want 3", n)
		}
		a, errA := dropped.NewReader(lite.db, lite.d).List(100, "", "")
		b, errB := dropped.NewReader(pg.db, pg.d).List(100, "", "")
		if errA != nil || errB != nil || !reflect.DeepEqual(a, b) {
			t.Fatalf("List differs:\nsqlite   %+v (%v)\npostgres %+v (%v)", a, errA, b, errB)
		}
		// Stored text, not the driver's RFC 3339 rendering, must be what landed.
		var stored string
		if err := pg.db.QueryRow(`SELECT dropped_at FROM dropped_packets WHERE id = 40`).Scan(&stored); err != nil || stored != "2026-10-02 09:00:00" {
			t.Fatalf("stored dropped_at %q, %v", stored, err)
		}
		// New rows continue after the highest copied ID.
		if err := dropped.NewWriter(pg.db, pg.d).Insert(dropped.Packet{Reason: "after copy"}); err != nil {
			t.Fatal(err)
		}
		var id int
		if err := pg.db.QueryRow(`SELECT id FROM dropped_packets WHERE reason = 'after copy'`).Scan(&id); err != nil || id != 41 {
			t.Fatalf("first id after copy = %d, %v; want 41", id, err)
		}
	})
}

func TestCopyEmptyTables(t *testing.T) {
	bothBackends(t, droppedSQLiteDDL+obsSQLiteDDL, dropped.PostgresDDL+obsPostgresDDL, func(t *testing.T, lite, pg backend) {
		if n, err := dropped.CopyToPostgres(lite.db, pg.db); err != nil || n != 0 {
			t.Fatalf("dropped: %d, %v", n, err)
		}
		if n, err := obsmetrics.CopyToPostgres(lite.db, pg.db); err != nil || n != 0 {
			t.Fatalf("obsmetrics: %d, %v", n, err)
		}
		// An empty copy must leave the sequence so the first insert gets id 1.
		if err := dropped.NewWriter(pg.db, pg.d).Insert(dropped.Packet{Reason: "first"}); err != nil {
			t.Fatal(err)
		}
		var id int
		if err := pg.db.QueryRow(`SELECT id FROM dropped_packets`).Scan(&id); err != nil || id != 1 {
			t.Fatalf("first id = %d, %v; want 1", id, err)
		}
	})
}
