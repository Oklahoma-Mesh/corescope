package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/meshcore-analyzer/users"
)

// TestServerSourceHasNoCachedRWCalls enforces issue #1287: after the
// follow-up to #1283, cmd/server/ must contain ZERO writer call sites.
// Specifically, no `cachedRW(`, no `mode=rw`, and no `sql.Open(...rw...)`
// in non-test source files. All schema migrations, backfills, and
// neighbor-edge persistence must live in cmd/ingestor or a shared
// package — the server is the read path.
func TestServerSourceHasNoCachedRWCalls(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read cmd/server dir: %v", err)
	}
	// Patterns that indicate write-side DB usage on the server.
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`\bcachedRW\s*\(`),
		regexp.MustCompile(`mode=rw`),
		regexp.MustCompile(`sql\.Open\([^)]*\?[^)]*_journal_mode=WAL[^)]*\)`),
		// The node directory is ingestor-owned (#1283/#1287); the
		// server opens mode=ro since #1289 and may never write it.
		//
		// This deliberately matches ANY column rather than naming
		// them. The column-specific form is what let #1598 through:
		// #1324 added `UPDATE nodes SET multibyte_` after relocating
		// PR #903's writer, then touchRelayLastSeen introduced a
		// second write shape (`SET last_seen`) that the grep did not
		// cover. It failed on every call for months with the error
		// discarded at the call site, so nodes.last_seen silently
		// degraded into an advert-age proxy. Enumerating shapes does
		// not scale — forbid the table instead.
		//
		// Writers live in cmd/ingestor: Store.TouchRelayNodes (#1598)
		// and RunMultibyteCapPersist (#1324, fed by a snapshot the
		// server publishes to mbcap_snapshot, D27).
		// Shapes are normalised before matching (see nodeTableWritePattern):
		// optional OR-conflict clause, optional quoting, optional alias.
		nodeTableWritePattern(`UPDATE(\s+OR\s+\w+)?`, `SET`),
		nodeTableWritePattern(`INSERT\s+(OR\s+\w+\s+)?INTO`, ``),
		nodeTableWritePattern(`REPLACE\s+INTO`, ``),
		nodeTableWritePattern(`DELETE\s+FROM`, ``),
		regexp.MustCompile(`\bpersistMultibyteCapability\s*\(`),
		regexp.MustCompile(`\bmaybePersistMultibyteCapability\s*\(`),
		// internal/store packages carry both sides of their tables; the
		// server may only build Readers. Writers are ingestor-owned. Add
		// each new internal/store package to this alternation.
		regexp.MustCompile(`\b(obsmetrics|dropped|rewritefeed|clientrx|declregions|nodestore|observerstore|txstore)\.NewWriter\s*\(`),
		// Packages without a Writer export their write statements instead.
		regexp.MustCompile(`\b(advertevidence\.InsertSQL|neighborstore\.UpsertEdgeSQL)\b`),
	}
	violations := []string{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			continue
		}
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(".", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		for _, p := range patterns {
			if loc := p.FindIndex(b); loc != nil {
				// Get line number
				line := 1 + strings.Count(string(b[:loc[0]]), "\n")
				violations = append(violations, fmt.Sprintf("%s:%d: %s", name, line, p.String()))
			}
		}
	}
	if len(violations) > 0 {
		t.Errorf("cmd/server/ contains forbidden writer call sites (#1287):\n  %s",
			strings.Join(violations, "\n  "))
	}
}

// TestServerDBHasNoWriteMethods enforces the architectural invariant from
// issue #1283: cmd/server is the read path. All write/maintenance methods
// (PruneOldPackets, PruneOldMetrics, RemoveStaleObservers) MUST live on
// the ingestor's *Store, not on the server's *DB.
//
// Before the fix, these methods existed on cmd/server/*DB and used
// cachedRW(db.path) to acquire a write lock, racing with the ingestor's
// concurrent INSERTs and producing SQLITE_BUSY (the bug in #1283).
// After the fix, this test passes because the methods are gone.
func TestServerDBHasNoWriteMethods(t *testing.T) {
	forbidden := []string{
		"PruneOldPackets",
		"PruneOldMetrics",
		"RemoveStaleObservers",
		"PurgeStaleObservers",
		// #738 / one-click geo-prune: the DELETE must live on the
		// ingestor's *Store. The server's HTTP handler now enqueues a
		// prune_requests row (D27); it does not write measurement data.
		"DeleteNodesByPubkeys",
		// #1324 follow-up: PR #903 originally added these to *PacketStore
		// (not *DB), and they UPDATEd nodes/inactive_nodes from a
		// mode=ro handle. After relocation, the methods live in the
		// ingestor's *Store (cmd/ingestor/multibyte_persist.go). Server
		// must expose neither on *DB nor on *PacketStore — see the
		// dedicated test below for *PacketStore.
	}
	typ := reflect.TypeOf((*DB)(nil))
	for _, name := range forbidden {
		if _, ok := typ.MethodByName(name); ok {
			t.Errorf("server *DB exposes forbidden write method %q — must be relocated to ingestor (#1283)", name)
		}
	}
}

// TestServerDBConnIsReadOnly asserts that the *sql.DB the server opens
// cannot write. The server opens read-only sessions (D20), but before #1283 it routed around that by calling cachedRW(path) to get a
// second RW handle. After the fix, server-side writes are impossible
// because there is no helper to open a writable connection.
func TestServerDBConnIsReadOnly(t *testing.T) {
	d, _ := openPostgresTestDB(t)
	_, err := d.conn.Exec(`INSERT INTO nodes (public_key, name) VALUES ('x','y')`)
	if err == nil {
		t.Fatalf("expected INSERT via server *DB to fail (read-only invariant)")
	}
}

// TestPacketStoreHasNoMultibytePersistMethods enforces the #1324 follow-up:
// PR #903 wired persistMultibyteCapability + maybePersistMultibyteCapability
// onto *PacketStore in cmd/server. Both executed UPDATEs on
// nodes/inactive_nodes from a mode=ro DB handle — impossible since #1289.
// After relocation the persistence lives in cmd/ingestor/*Store; the
// server only publishes a snapshot to mbcap_snapshot (D27). This test
// fails if a future change re-introduces these methods on *PacketStore.
func TestPacketStoreHasNoMultibytePersistMethods(t *testing.T) {
	forbidden := []string{
		"persistMultibyteCapability",
		"maybePersistMultibyteCapability",
	}
	typ := reflect.TypeOf((*PacketStore)(nil))
	for _, name := range forbidden {
		if _, ok := typ.MethodByName(name); ok {
			t.Errorf("server *PacketStore exposes forbidden write method %q — must be relocated to ingestor (#1324)", name)
		}
	}
}

// nodeTableWritePattern builds a matcher for DML against the
// ingestor-owned node directory. verb is the leading keyword(s); trailer
// is what must follow the table name (e.g. SET for UPDATE), or empty.
//
// Covers the shapes a plain `UPDATE nodes SET` regex misses:
//
//	UPDATE OR REPLACE nodes SET ...
//	UPDATE "nodes" SET ... / `nodes` / [nodes]
//	UPDATE nodes AS n SET ...
//	REPLACE INTO nodes ...
//
// Residual gap, stated rather than papered over: SQL assembled at
// runtime (fmt.Sprintf("UPDATE %s SET ...", tbl)) cannot be caught by
// source grepping. That is what TestServerDBConnIsReadOnly and
// TestServerDBHasNoWriteMethods are for — the handle physically cannot
// write and the write helpers do not exist on the type. This test is the
// cheap first line that names the offending file and line; those two are
// the structural backstop.
func nodeTableWritePattern(verb, trailer string) *regexp.Regexp {
	const table = "[\"`\\[]?(nodes|inactive_nodes)[\"`\\]]?"
	const alias = `(\s+(AS\s+)?[a-z]\w*)?`
	expr := `(?i)` + verb + `\s+` + table + alias
	if trailer != "" {
		expr += `\s+` + trailer
	} else {
		expr += `\b`
	}
	return regexp.MustCompile(expr)
}

// TestUsersOpenIsTheOnlyServerWritePath pins the single exception to the
// read-only invariant (user management, opt-in): cmd/server may open a
// writable store only via users.OpenPostgres, exactly once, always confined
// to the users schema (its search_path then cannot name the analyzer's
// tables).
func TestUsersOpenIsTheOnlyServerWritePath(t *testing.T) {
	if usersSchema != users.PostgresSchema {
		t.Fatalf("usersSchema = %q; want users.PostgresSchema", usersSchema)
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ call, want, what string }{
		{`users\.OpenPostgres\(`, `users\.OpenPostgres\(dsn, usersSchema\)`, "users.OpenPostgres calls confined to usersSchema"},
	} {
		call, want := regexp.MustCompile(c.call), regexp.MustCompile(c.want)
		calls, good := 0, 0
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			src, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			calls += len(call.FindAll(src, -1))
			good += len(want.FindAll(src, -1))
		}
		if calls != 1 || good != 1 {
			t.Fatalf("%s in cmd/server: %d total, %d as required; want exactly 1 and 1", c.what, calls, good)
		}
	}
}

// analyzerReadTxAllowed lists the functions allowed to open a transaction on
// the analyzer connection, as "file:func". Each is a read snapshot: several
// SELECTs that must see one consistent state. A transaction is never needed
// to read one statement, and the server has no business holding one to write.
// An entry that no longer begins a transaction fails the test, so the list
// cannot go stale and silently cover a later write.
var analyzerReadTxAllowed = map[string]bool{
	"scope_audit.go:ScopeAuditForwardingHeardIn": true,
}

// analyzerSQLCallArgs maps database/sql methods that take SQL to the index of
// the SQL argument.
var analyzerSQLCallArgs = map[string]int{
	"Exec": 0, "ExecContext": 1,
	"Query": 0, "QueryContext": 1,
	"QueryRow": 0, "QueryRowContext": 1,
	"Prepare": 0, "PrepareContext": 1,
}

var analyzerWriteSQL = regexp.MustCompile(`(?i)^(INSERT|UPDATE|DELETE|REPLACE)\b`)

// analyzerWriteViolations parses Go sources and reports, as "file:line: what",
// every place that
//
//   - calls Begin / BeginTx on the analyzer connection (the conn field of *DB,
//     or a *sql.DB passed around as conn) outside analyzerReadTxAllowed, or
//   - passes SQL starting with INSERT, UPDATE, DELETE or REPLACE to Exec,
//     Query*, or Prepare* on any receiver. In cmd/server every such receiver
//     is the analyzer handle or a Tx/Stmt made from it (users.db is written
//     only inside internal/users), so the receiver is not narrowed.
//
// The SQL is resolved from a string literal, a package-level string constant
// or variable, or the leading operand of a + concatenation, after leading
// whitespace and -- comments. Residual gap: SQL built at runtime
// (fmt.Sprintf, strings.Builder) cannot be resolved; TestServerDBConnIsReadOnly
// is the structural backstop for that.
func analyzerWriteViolations(t *testing.T, fset *token.FileSet, files map[string]*ast.File) []string {
	t.Helper()
	consts := map[string]string{}
	var resolve func(e ast.Expr) (string, bool)
	resolve = func(e ast.Expr) (string, bool) {
		switch v := e.(type) {
		case *ast.BasicLit:
			if v.Kind != token.STRING {
				return "", false
			}
			s, err := strconv.Unquote(v.Value)
			return s, err == nil
		case *ast.Ident:
			s, ok := consts[v.Name]
			return s, ok
		case *ast.ParenExpr:
			return resolve(v.X)
		case *ast.BinaryExpr:
			if v.Op == token.ADD {
				return resolve(v.X)
			}
		}
		return "", false
	}
	// Package-level string constants and variables, in two passes so a
	// value built from another (const a = b + "...") resolves either way.
	for pass := 0; pass < 2; pass++ {
		for _, f := range files {
			for _, d := range f.Decls {
				gd, ok := d.(*ast.GenDecl)
				if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
					continue
				}
				for _, spec := range gd.Specs {
					vs := spec.(*ast.ValueSpec)
					if len(vs.Values) != len(vs.Names) {
						continue
					}
					for i, n := range vs.Names {
						if s, ok := resolve(vs.Values[i]); ok {
							consts[n.Name] = s
						}
					}
				}
			}
		}
	}

	isAnalyzerConn := func(e ast.Expr) bool {
		switch v := e.(type) {
		case *ast.Ident:
			return v.Name == "conn"
		case *ast.SelectorExpr:
			return v.Sel.Name == "conn"
		}
		return false
	}
	leadingSQL := func(s string) string {
		for {
			s = strings.TrimSpace(s)
			if !strings.HasPrefix(s, "--") {
				return s
			}
			nl := strings.IndexByte(s, '\n')
			if nl < 0 {
				return ""
			}
			s = s[nl+1:]
		}
	}

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []string
	seenAllowed := map[string]bool{}
	for _, name := range names {
		for _, d := range files[name].Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fn := name + ":" + fd.Name.Name
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pos := fset.Position(call.Pos())
				where := fmt.Sprintf("%s:%d", name, pos.Line)
				method := sel.Sel.Name
				if (method == "Begin" || method == "BeginTx") && isAnalyzerConn(sel.X) {
					if analyzerReadTxAllowed[fn] {
						seenAllowed[fn] = true
					} else {
						out = append(out, where+": "+method+" on the analyzer connection in "+fd.Name.Name)
					}
				}
				if idx, ok := analyzerSQLCallArgs[method]; ok && idx < len(call.Args) {
					if q, ok := resolve(call.Args[idx]); ok {
						if m := analyzerWriteSQL.FindString(leadingSQL(q)); m != "" {
							out = append(out, where+": "+strings.ToUpper(m)+" passed to "+method+" in "+fd.Name.Name)
						}
					}
				}
				return true
			})
		}
	}
	return append(out, analyzerAllowlistStale(files, seenAllowed)...)
}

// analyzerAllowlistStale reports allowlisted read snapshots that no longer
// open a transaction, but only for files present in this parse (the self-test
// below parses fixtures, not the package).
func analyzerAllowlistStale(files map[string]*ast.File, seen map[string]bool) []string {
	var out []string
	for fn := range analyzerReadTxAllowed {
		file := fn[:strings.IndexByte(fn, ':')]
		if _, ok := files[file]; ok && !seen[fn] {
			out = append(out, fn+": allowlisted read transaction no longer found; remove it from analyzerReadTxAllowed")
		}
	}
	sort.Strings(out)
	return out
}

func parseServerSources(t *testing.T) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files[name] = f
	}
	return fset, files
}

// TestServerSourceHasNoAnalyzerWrites enforces #1856: cmd/server never opens a
// write transaction on, or sends write SQL to, the analyzer DB. The server's
// content-hash migration did both on the mode=ro handle (#1283), so it could
// never commit; it now lives in cmd/ingestor/hash_migrate.go.
func TestServerSourceHasNoAnalyzerWrites(t *testing.T) {
	fset, files := parseServerSources(t)
	if v := analyzerWriteViolations(t, fset, files); len(v) > 0 {
		t.Errorf("cmd/server writes the analyzer DB (#1856); writes belong in cmd/ingestor:\n  %s",
			strings.Join(v, "\n  "))
	}
}

// TestAnalyzerWriteViolationsDetects proves the checker bites on the shapes
// the removed server hash migration used, and leaves reads alone.
func TestAnalyzerWriteViolationsDetects(t *testing.T) {
	const src = `package main

const updateHash = "UPDATE transmissions SET hash = ? WHERE id = ?"
const pruneSQL = ` + "`" + `
	-- leading comment
	DELETE FROM observations WHERE id IN (` + "`" + ` + sel + ` + "`" + `)` + "`" + `

func migrate(store *PacketStore) {
	dbTx, _ := store.db.conn.Begin()
	stmt, _ := dbTx.Prepare(updateHash)
	dbTx.Exec("UPDATE observations SET transmission_id = ? WHERE transmission_id = ?", 1, 2)
	dbTx.ExecContext(ctx, "delete from transmissions where id = ?", 1)
	dbTx.Exec(pruneSQL)
	conn.BeginTx(ctx, nil)
	_ = stmt
}

func read(db *DB) {
	db.conn.Query("SELECT hash FROM transmissions WHERE note = 'UPDATE'")
	db.conn.QueryRow(` + "`" + `
		SELECT status FROM _async_migrations` + "`" + `)
	ws.conn.Close()
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := analyzerWriteViolations(t, fset, map[string]*ast.File{"fixture.go": f})
	want := []string{
		"fixture.go:9: Begin on the analyzer connection in migrate",
		"fixture.go:10: UPDATE passed to Prepare in migrate",
		"fixture.go:11: UPDATE passed to Exec in migrate",
		"fixture.go:12: DELETE passed to ExecContext in migrate",
		"fixture.go:13: DELETE passed to Exec in migrate",
		"fixture.go:14: BeginTx on the analyzer connection in migrate",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("violations:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// TestServerSourceRunsNoWALCheckpoint pins that cmd/server never sends PRAGMA
// wal_checkpoint. A checkpoint is a write attempt (it copies WAL frames into the
// main database file and takes the checkpoint lock), and the server's handle is
// read-only (#1283): /api/perf attempted a PASSIVE checkpoint on every call and
// reported its result as "WAL Busy Pages". The ingestor owns checkpointing
// (Store.Checkpoint, hourly). Only string literals are checked, so comments that
// explain this stay allowed.
func TestServerSourceRunsNoWALCheckpoint(t *testing.T) {
	fset, files := parseServerSources(t)
	var violations []string
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if strings.Contains(strings.ToLower(lit.Value), "wal_checkpoint") {
				p := fset.Position(lit.Pos())
				violations = append(violations, p.Filename+":"+strconv.Itoa(p.Line))
			}
			return true
		})
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Errorf("cmd/server runs a WAL checkpoint; the ingestor owns it:\n  %s", strings.Join(violations, "\n  "))
	}
}
