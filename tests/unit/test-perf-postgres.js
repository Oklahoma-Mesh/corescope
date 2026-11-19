/* Tests for the perf page's Postgres block (renderDatabaseSection) */
'use strict';
const vm = require('vm');
const { loadApiBase } = require('./api-base-sandbox');
const fs = require('fs');
const assert = require('assert');

let passed = 0, failed = 0;
async function test(name, fn) {
  try { await fn(); passed++; console.log(`  ✅ ${name}`); }
  catch (e) { failed++; console.log(`  ❌ ${name}: ${e.message}`); }
}

function loadPerf(fetchMap) {
  let capturedHtml = '';
  const pages = {};
  const ctx = {
    window: { addEventListener: () => {}, apiPerf: null },
    document: {
      getElementById: (id) => id === 'perfContent' ? { set innerHTML(v) { capturedHtml = v; } } : null,
      addEventListener: () => {},
    },
    console, Date, Math, Array, Object, String, Number, JSON, RegExp, Error, TypeError,
    parseInt, parseFloat, isNaN, isFinite,
    setTimeout: () => {}, clearTimeout: () => {}, setInterval: () => 0, clearInterval: () => {},
    performance: { now: () => Date.now() },
    Map, Set, Promise,
    registerPage: (name, handler) => { pages[name] = handler; },
    _apiCache: null,
    fetch: (url) => Promise.resolve({ json: () => Promise.resolve((fetchMap || {})[url] || {}) }),
  };
  ctx.window.document = ctx.document;
  ctx.globalThis = ctx;
  loadApiBase(ctx);
  vm.runInContext(fs.readFileSync('public/perf.js', 'utf8'), ctx);
  return { ctx, pages, getHtml: () => capturedHtml };
}

const NOW = Date.parse('2026-10-22T12:00:00Z');
const pgDB = {
  backend: 'postgres', sizeMB: 17.8, cacheHitRate: 0.9993, connections: 7, maxConnections: 100,
  commits: 123456, rollbacks: 3, deadlocks: 0, tempBytes: 0, statsReset: '2026-10-22T07:00:00Z',
  tables: [
    { name: 'observations', sizeMB: 6.2, liveRows: 9759, deadRows: 120, lastVacuum: '2026-10-22T11:55:00Z', lastAnalyze: '2026-10-22T09:00:00Z' },
    { name: 'transmissions', sizeMB: 4.1, liveRows: 2700, deadRows: 0 },
  ],
  rows: { transmissions: 2700, observations: 9759, nodes: 68, observers: 9 },
};

console.log('\n🧪 perf.js — Postgres database block\n');

(async () => {
await test('renders size, cache hit, connections, counters and row counts', async () => {
  const html = loadPerf().ctx.renderDatabaseSection(pgDB, NOW);
  assert.ok(html.includes('Database (Postgres)'));
  assert.ok(html.includes('17.8MB'));
  assert.ok(html.includes('99.9%'));
  assert.ok(html.includes('7 / 100'));
  assert.ok(html.includes((123456).toLocaleString()));
  assert.ok(html.includes((9759).toLocaleString()));
  assert.ok(!/WAL|Freelist|Page Size/.test(html), 'no SQLite cards');
});

await test('lists the tables with ages of their last vacuum and analyze', async () => {
  const html = loadPerf().ctx.renderDatabaseSection(pgDB, NOW);
  assert.ok(html.includes('<code>observations</code>'));
  assert.ok(html.includes('5m ago'), 'last vacuum 5 minutes ago');
  assert.ok(html.includes('3h ago'), 'last analyze 3 hours ago');
  const row = html.slice(html.indexOf('<code>transmissions</code>'));
  assert.ok(row.includes('—'), 'never vacuumed shows a dash');
  assert.ok(html.includes('Counters since 2026-10-22T07:00:00Z'));
});

await test('cache hit below 90% is flagged, 90% is not', async () => {
  const { ctx } = loadPerf();
  assert.ok(ctx.renderDatabaseSection({ ...pgDB, cacheHitRate: 0.89 }, NOW).includes('#ph-warning'));
  assert.ok(!ctx.renderDatabaseSection({ ...pgDB, cacheHitRate: 0.9 }, NOW).includes('#ph-warning'));
});

await test('a table past the autovacuum trigger (50 + 20% of live rows dead) is flagged in its row', async () => {
  const db = { ...pgDB, tables: [
    { name: 'nodes', sizeMB: 1, liveRows: 1000, deadRows: 251 },
    { name: 'observers', sizeMB: 1, liveRows: 1000, deadRows: 250 },
    { name: 'ingestor_stats', sizeMB: 0.4, liveRows: 1, deadRows: 43 },
  ] };
  const html = loadPerf().ctx.renderDatabaseSection(db, NOW);
  const row = name => { const i = html.indexOf('<code>' + name + '</code>'); return html.slice(i, html.indexOf('</tr>', i)); };
  assert.ok(row('nodes').includes('#ph-warning'), '251 dead of 1000 is past 50 + 200');
  assert.ok(!row('observers').includes('#ph-warning'), 'exactly at the trigger is not');
  assert.ok(!row('ingestor_stats').includes('#ph-warning'), 'a one-row table with 43 dead rows is normal churn');
});

await test('deadlocks are coloured, table names are escaped', async () => {
  const html = loadPerf().ctx.renderDatabaseSection({ ...pgDB, deadlocks: 2, tables: [{ name: '<b>x</b>', liveRows: 1, deadRows: 0 }] }, NOW);
  assert.ok(html.includes('var(--status-yellow)'));
  assert.ok(html.includes('&lt;b&gt;x&lt;/b&gt;') && !html.includes('<b>x</b>'));
});

await test('missing fields render as zeros, no block without data', async () => {
  const { ctx } = loadPerf();
  assert.strictEqual(ctx.renderDatabaseSection(null), '');
  const html = ctx.renderDatabaseSection({ backend: 'postgres' }, NOW);
  assert.ok(html.includes('0.0MB') && html.includes('0 / 0'));
  assert.ok(!html.includes('<table'), 'no table without tables');
});

await test('perfAgo formats seconds, minutes, hours and days', async () => {
  const { ctx } = loadPerf();
  assert.strictEqual(ctx.perfAgo('2026-10-22T11:59:30Z', NOW), '30s ago');
  assert.strictEqual(ctx.perfAgo('2026-10-22T10:00:00Z', NOW), '2h ago');
  assert.strictEqual(ctx.perfAgo('2026-10-19T12:00:00Z', NOW), '3d ago');
  assert.strictEqual(ctx.perfAgo('', NOW), '—');
});

await test('the page shows the Postgres block and neither SQLite block on Postgres', async () => {
  const sb = loadPerf({
    '/api/perf': { totalRequests: 1, avgMs: 1, uptime: 60, slowQueries: [], endpoints: {}, cache: null, packetStore: null, database: pgDB,
      goRuntime: { goroutines: 1, numGC: 1, pauseTotalMs: 0, lastPauseMs: 0, heapAllocMB: 1, heapSysMB: 1, heapInuseMB: 1, heapIdleMB: 0, numCPU: 1 } },
    '/api/health': { engine: 'go', uptimeHuman: '1m', websocket: { clients: 0 } },
    '/api/perf/sqlite': { error: 'not a SQLite database: see the database block of /api/perf' },
  });
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('Database (Postgres)'));
  assert.ok(!html.includes('<h3>SQLite'), 'no SQLite heading');
});

console.log(`\n${passed} passed, ${failed} failed\n`);
process.exit(failed ? 1 : 0);
})();
