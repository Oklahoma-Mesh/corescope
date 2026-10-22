package main

import (
	"database/sql"
	"strings"
	"testing"
)

// explainPlanDB returns Postgres's plan for q, one line per plan node, at
// the planner's own costs (explainPlan prices sequential scans out). Seed
// enough rows and ANALYZE first, or the planner rightly prefers a sequential
// scan of a tiny table.
func explainPlanDB(t testing.TB, db *sql.DB, q string, args ...interface{}) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN "+q, args...)
	if err != nil {
		t.Fatalf("EXPLAIN %s: %v", q, err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan plan row: %v", err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	return strings.Join(lines, "\n")
}

// tableColumns maps each column of table in the store's schema to its
// Postgres data type (information_schema spelling, e.g. "double precision").
func tableColumns(t testing.TB, db *sql.DB, table string) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT column_name, data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = ?`, table)
	if err != nil {
		t.Fatalf("columns of %s: %v", table, err)
	}
	defer rows.Close()
	cols := map[string]string{}
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			t.Fatalf("scan column of %s: %v", table, err)
		}
		cols[name] = typ
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("columns of %s: %v", table, err)
	}
	return cols
}

// planSorts reports whether the plan sorts its input in full, the Postgres
// counterpart of SQLite's TEMP B-TREE. An Incremental Sort, which finishes the
// order an index already delivers, does not count.
func planSorts(plan string) bool {
	for _, line := range strings.Split(plan, "\n") {
		// A node line, not its "Sort Key:" detail.
		node := strings.TrimLeft(line, " ->")
		if strings.HasPrefix(node, "Sort  (") {
			return true
		}
	}
	return false
}
