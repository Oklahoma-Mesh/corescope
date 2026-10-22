package main

import (
	"context"
	"strings"
	"testing"
)

// explainPlan returns Postgres's EXPLAIN of q with sequential scans priced
// out: the planner then reads an index whenever one can serve the predicate
// and falls back to a Seq Scan only when none can, which is what the index
// tests guard, independent of how many rows a test table holds.
func explainPlan(t *testing.T, s *Store, q string, args ...interface{}) string {
	t.Helper()
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(ctx, `RESET enable_seqscan`)
	rows, err := conn.QueryContext(ctx, `EXPLAIN `+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(plan, "\n")
}

// assertIndexScan fails unless plan reads index and does not scan table
// sequentially.
func assertIndexScan(t *testing.T, plan, index, table string) {
	t.Helper()
	if !strings.Contains(plan, index) || strings.Contains(plan, "Seq Scan on "+table) {
		t.Fatalf("want a scan of %s, not of the whole %s table; plan was:\n%s", index, table, plan)
	}
}
