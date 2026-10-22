package main

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The columns of companion_links in cmd/server's users schema (internal/users
// schema v6); the ingestor reads pubkey only.
const testCompanionLinksDDL = `CREATE TABLE IF NOT EXISTS companion_links (
	pubkey TEXT PRIMARY KEY,
	user_id INTEGER NOT NULL,
	name TEXT NOT NULL DEFAULT '',
	linked_at INTEGER NOT NULL
)`

// testUnlinkedPK is never written to companion_links.
const testUnlinkedPK = "b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7d8e9f0a1b2c3"

// linkClock is a settable clock for the 5 s miss gap.
type linkClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *linkClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *linkClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// setLinks replaces the companion_links rows of the users schema with pks
// (creating the table when needed), as the server would.
func setLinks(t testing.TB, f *usersFixture, pks ...string) {
	t.Helper()
	stmts := []string{testCompanionLinksDDL, `DELETE FROM companion_links`}
	for i, pk := range pks {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO companion_links (pubkey, user_id, linked_at) VALUES ('%s', 1, %d)`, pk, i))
	}
	f.exec(t, stmts...)
}

// newLinkedSetOn returns a set reading f's users schema, on a frozen clock.
// It is not read yet.
func newLinkedSetOn(t testing.TB, f *usersFixture) (*linkedCompanionSet, *linkClock) {
	t.Helper()
	clk := &linkClock{t: time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)}
	s := newLinkedCompanionSet(f.dsn)
	s.now = clk.now
	t.Cleanup(s.Close)
	return s, clk
}

// newTestLinkedSet returns a set over a fresh users schema holding pks.
func newTestLinkedSet(t testing.TB, pks ...string) (*linkedCompanionSet, *usersFixture, *linkClock) {
	t.Helper()
	f := newUsersFixture(t)
	setLinks(t, f, pks...)
	s, clk := newLinkedSetOn(t, f)
	return s, f, clk
}

func TestLinkedCompanionsTableIsInUsersSchema(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "internal", "users", "postgres.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "CREATE TABLE companion_links (") {
		t.Fatalf("internal/users/postgres.go no longer creates companion_links; %q reads it", linkedCompanionsQuery)
	}
}

func TestLinkedCompanionSetAllowsLinkedOnly(t *testing.T) {
	s, _, _ := newTestLinkedSet(t, testCompanionPK)
	s.refresh()
	if !s.Allow(testCompanionPK) || !s.Allow(strings.ToUpper(testCompanionPK)) {
		t.Fatal("linked pubkey refused")
	}
	if s.Allow(testUnlinkedPK) {
		t.Fatal("unlinked pubkey allowed")
	}
}

func TestLinkedCompanionSetMissRefreshAcceptsNewLink(t *testing.T) {
	s, f, clk := newTestLinkedSet(t)
	s.refresh()
	setLinks(t, f, testCompanionPK) // linked after the last refresh
	clk.add(linkedCompanionsMissGap - time.Second)
	if s.Allow(testCompanionPK) {
		t.Fatal("re-read inside the 5 s gap")
	}
	clk.add(time.Second)
	if !s.Allow(testCompanionPK) {
		t.Fatal("a miss after the gap did not pick up the new link")
	}
}

func TestLinkedCompanionSetMissRefreshCapHoldsUnderFlood(t *testing.T) {
	s, _, clk := newTestLinkedSet(t, testCompanionPK)
	s.refresh()
	base := s.readCount()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 250; i++ {
				s.Allow(fmt.Sprintf("%02x%062x", g, i))
			}
		}(g)
	}
	wg.Wait()
	if n := s.readCount() - base; n != 0 {
		t.Fatalf("%d re-reads inside the gap; want 0", n)
	}
	clk.add(linkedCompanionsMissGap)
	for i := 0; i < 1000; i++ {
		s.Allow(fmt.Sprintf("ff%062x", i))
	}
	if n := s.readCount() - base; n != 1 {
		t.Fatalf("%d re-reads for a flood after the gap; want 1", n)
	}
	if !s.Allow(testCompanionPK) {
		t.Fatal("the flood dropped a linked pubkey")
	}
}

func TestLinkedCompanionSetUnlinkHonouredAfterPeriodicRefresh(t *testing.T) {
	s, f, clk := newTestLinkedSet(t, testCompanionPK)
	s.refresh()
	setLinks(t, f) // unlinked on the server
	clk.add(30 * time.Second)
	if !s.Allow(testCompanionPK) {
		t.Fatal("a hit must not re-read; the unlink waits for the periodic refresh")
	}
	s.refresh()
	if s.Allow(testCompanionPK) {
		t.Fatal("unlink not honoured after the periodic refresh")
	}
}

func TestLinkedCompanionSetMissingTablePassesAndWarnsOnce(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	f := newUsersFixture(t) // an older server: no companion_links
	s, _ := newLinkedSetOn(t, f)
	s.refresh()
	s.refresh()
	if !s.Allow(testCompanionPK) {
		t.Fatal("dropped before the list was ever read; want pass-through")
	}
	if n := strings.Count(buf.String(), "no companion_links table"); n != 1 {
		t.Fatalf("warned %d times; want once:\n%s", n, buf.String())
	}
	setLinks(t, f, testCompanionPK) // the server was upgraded
	s.refresh()
	if !s.Allow(testCompanionPK) {
		t.Fatal("the table appearing later is not picked up")
	}
	if s.Allow(testUnlinkedPK) {
		t.Fatal("an unlinked pubkey passed once the list was read")
	}
}

// Pass-through holds only until the first successful read: after that a
// failed read keeps the last good set, so it fails closed.
func TestLinkedCompanionSetFailsClosedOnlyAfterFirstRead(t *testing.T) {
	s, f, clock := newTestLinkedSet(t, testCompanionPK)
	s.refresh()
	if s.Allow(testUnlinkedPK) {
		t.Fatal("an unlinked pubkey passed after a successful read")
	}
	f.exec(t, `DROP TABLE companion_links`)
	clock.add(linkedCompanionsMissGap)
	s.refresh() // fails: the table is gone
	if !s.Allow(testCompanionPK) {
		t.Fatal("the last good set was dropped on a failed read")
	}
	clock.add(linkedCompanionsMissGap)
	if s.Allow(testUnlinkedPK) {
		t.Fatal("a failed read after the first success let an unlinked pubkey through")
	}
}

func TestLinkedCompanionSetIsReadOnly(t *testing.T) {
	s, _, _ := newTestLinkedSet(t, testCompanionPK)
	s.refresh()
	_, err := s.db.Exec(`INSERT INTO companion_links (pubkey, user_id, linked_at) VALUES ('x', 1, 1)`)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "read-only") {
		t.Fatalf("write through the ingestor's users handle: err = %v; want a read-only refusal", err)
	}
}

// benchLinkedSet is a loaded set with n linked pubkeys, the first returned.
func benchLinkedSet(b *testing.B, n int) (*linkedCompanionSet, string) {
	pks := make([]string, n)
	for i := range pks {
		pks[i] = fmt.Sprintf("%064x", i+1)
	}
	s, _, _ := newTestLinkedSet(b, pks...)
	s.refresh()
	return s, pks[0]
}

// Every client message of a linked companion: one lock-free map lookup.
func BenchmarkLinkedCompanionAllowLinked(b *testing.B) {
	s, pk := benchLinkedSet(b, 1000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !s.Allow(pk) {
			b.Fatal("linked pubkey refused")
		}
	}
}

// An unlinked companion inside the 5 s miss gap: the mutex and a clock
// compare, no read of the table (the frozen test clock keeps it inside the gap).
func BenchmarkLinkedCompanionAllowUnlinkedWithinGap(b *testing.B) {
	s, _ := benchLinkedSet(b, 1000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if s.Allow(testUnlinkedPK) {
			b.Fatal("unlinked pubkey allowed")
		}
	}
	if r := s.readCount(); r != 1 {
		b.Fatalf("companion_links read %d times, want only the initial read", r)
	}
}

// Linked traffic from many MQTT handlers at once: the hit path takes no lock.
func BenchmarkLinkedCompanionAllowLinkedParallel(b *testing.B) {
	s, pk := benchLinkedSet(b, 1000)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(p *testing.PB) {
		for p.Next() {
			if !s.Allow(pk) {
				b.Fatal("linked pubkey refused")
			}
		}
	})
}

// One re-read of companion_links with 1000 links: what a miss costs at most once per
// 5 s, and the periodic refresh once a minute.
func BenchmarkLinkedCompanionRefresh(b *testing.B) {
	s, _ := benchLinkedSet(b, 1000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.refresh()
	}
}
