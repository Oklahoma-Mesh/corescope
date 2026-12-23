/* Tests for what the Perf page cards claim to measure.
 *
 * Each card must show what its value really is, and a value with no source
 * must not be shown at all.
 */
'use strict';
const vm = require('vm');
const fs = require('fs');
const assert = require('assert');
const { loadApiBase } = require('./api-base-sandbox');

let passed = 0, failed = 0;
const pending = [];
function test(name, fn) {
  pending.push(Promise.resolve().then(fn).then(
    () => { passed++; console.log(`  ✅ ${name}`); },
    (e) => { failed++; console.log(`  ❌ ${name}: ${e.message}`); }));
}

// renderPerf loads public/perf.js in a vm sandbox, answers /api/perf with
// perfData and /api/perf/sqlite with sqliteData, and returns the HTML.
// writeSources, if given, answers /api/perf/write-sources.
async function renderPerf(perfData, sqliteData, writeSources) {
  let html = '';
  const pages = {};
  const ctx = {
    window: { addEventListener: () => {}, apiPerf: null },
    document: {
      getElementById: (id) => {
        if (id === 'perfContent') return { set innerHTML(v) { html = v; } };
        if (id === 'perfReset' || id === 'perfRefresh') return { addEventListener: () => {} };
        return null;
      },
      addEventListener: () => {},
      removeEventListener: () => {},
      hidden: false,
    },
    console, Date, Math, Array, Object, String, Number, JSON, RegExp, Error, TypeError,
    parseInt, parseFloat, isNaN, isFinite, Map, Set, Promise,
    setTimeout, clearTimeout,
    setInterval: () => 1, clearInterval: () => {},
    performance: { now: () => Date.now() },
    registerPage: (name, handler) => { pages[name] = handler; },
    _apiCache: { size: 0 },
    fetch: (url) => {
      let body = null;
      if (url === '/api/perf') body = perfData;
      if (url === '/api/perf/sqlite') body = sqliteData || null;
      if (url === '/api/perf/write-sources') body = writeSources || null;
      return Promise.resolve({ json: () => Promise.resolve(body) });
    },
  };
  ctx.window.document = ctx.document;
  ctx.globalThis = ctx;
  loadApiBase(ctx);
  vm.runInContext(fs.readFileSync('public/perf.js', 'utf8'), ctx);
  await pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 20));
  return html;
}

function basePerf(extra) {
  return Object.assign({
    totalRequests: 10, avgMs: 5, uptime: 60, slowQueries: [], endpoints: {},
  }, extra || {});
}

// Postgres fork: the SQLite cards (WAL size and busy pages, the
// /api/perf/sqlite block) do not exist; the database section is Postgres's.
test('database section is the Postgres one, with no SQLite WAL cards', async () => {
  const html = await renderPerf(basePerf({
    database: { backend: 'postgres', sizeMB: 1, cacheHitRate: 0.99, connections: 2, maxConnections: 100, tables: [], rows: {} },
  }), { walSizeMB: 1, pageCount: 10, pageSize: 4096, cacheHitRate: 0.75 });
  assert.ok(html.includes('Cache Hit Rate'), 'the Postgres database section must render');
  assert.ok(!html.includes('WAL'), 'no WAL card may render');
  assert.ok(!html.includes('Page Count'), 'the SQLite block must not render');
});

test('Slow card shows the total, the list says it is the newest 20 of it', async () => {
  const slow = [];
  for (let i = 0; i < 20; i++) slow.push({ path: '/api/x', ms: 150, time: '2026-01-01T00:00:00Z', status: 503 });
  const html = await renderPerf(basePerf({ slowQueries: slow, slowQueriesTotal: 75 }));
  assert.ok(/<div class="perf-num">75<\/div><div class="perf-label">Slow \(&gt;100ms\)/.test(html),
    'Slow card must show slowQueriesTotal (75), not the list length (20)');
  assert.ok(html.includes('newest 20 of 75'), 'slow list heading must say newest 20 of 75');
  assert.ok(html.includes('<td>503</td>'), 'slow list must show the recorded status');
});

test('P50 and P95 columns say they cover the last 100 requests', async () => {
  const html = await renderPerf(basePerf({
    endpoints: { '/api/a': { count: 500, avgMs: 2, p50Ms: 1, p95Ms: 3, maxMs: 9 } },
  }));
  assert.ok(html.includes('<th scope="col">P50 (last 100)</th>'), 'P50 header must name its window');
  assert.ok(html.includes('<th scope="col">P95 (last 100)</th>'), 'P95 header must name its window');
  assert.ok(html.includes('Count, Avg, Max and Total: since the last reset'), 'the other columns must name their window');
});

test('Live Inserts says it counts since the server started', async () => {
  const html = await renderPerf(basePerf({ packetStore: { inMemory: 1, trackedMB: 1, maxMB: 0, estimatedMB: 1, queries: 0,
    inserts: 42, evicted: 0, indexes: { byHash: 1, byObserver: 1, byNode: 1 } } }));
  assert.ok(html.includes('<div class="perf-num">42</div><div class="perf-label">Live Inserts (since start)</div>'),
    'Live Inserts must say perf reset does not clear it');
});

test('no Stale Hits or Recomputes cards: one is always 0, the other copies misses', async () => {
  const html = await renderPerf(basePerf({
    cache: { size: 3, hits: 10, misses: 4, staleHits: 0, recomputes: 4, hitRate: 71.4 },
  }));
  assert.ok(html.includes('Server Misses'), 'Cache section must render');
  assert.ok(!html.includes('Stale Hits'), 'Stale Hits card must not render');
  assert.ok(!html.includes('>Recomputes<'), 'Recomputes card must not render');
});

test('Memory Limit 0 (unset) reads as none, a set limit shows MB', async () => {
  const ps = (maxMB) => ({ packetStore: { inMemory: 1, trackedMB: 1, maxMB, estimatedMB: 1, queries: 0,
    inserts: 0, evicted: 0, indexes: { byHash: 1, byObserver: 1, byNode: 1 } } });
  const unset = await renderPerf(basePerf(ps(0)));
  assert.ok(unset.includes('<div class="perf-num">none</div><div class="perf-label">Memory Limit'),
    'maxMB 0 must render as none, not 0MB');
  const set = await renderPerf(basePerf(ps(512)));
  assert.ok(set.includes('<div class="perf-num">512MB</div><div class="perf-label">Memory Limit'), 'set limit renders in MB');
});

test('Damaged Packets card shows the total, the split by kind on hover', async () => {
  const html = await renderPerf(basePerf(), null, {
    sampleAt: new Date().toISOString(),
    sources: { tx_inserted: 2000, damaged_length: 3, damaged_tail: 11 },
  });
  const card = /<div class="perf-card" id="perfDamagedCard" title="([^"]*)"><div class="perf-num">([^<]*)<\/div><div class="perf-label">Damaged Packets<\/div>/.exec(html);
  assert.ok(card, 'Damaged Packets card must render');
  assert.strictEqual(card[2], '14', 'the card shows length + tail');
  assert.ok(card[1].includes('Impossible length: 3'), 'hover names the length count');
  assert.ok(card[1].includes('Changed last bytes: 11'), 'hover names the tail count');
  assert.ok(card[1].includes('0.70% of the 2,000 packets stored'), 'hover gives the share of stored packets');
  assert.ok(card[1].includes('since the ingestor started'), 'hover says what the count covers');
});

test('no Damaged Packets card when the ingestor does not report the counters', async () => {
  const html = await renderPerf(basePerf(), null, { sampleAt: new Date().toISOString(), sources: { tx_inserted: 5 } });
  assert.ok(html.includes('Write Sources'), 'Write Sources must render');
  assert.ok(!html.includes('Damaged Packets'), 'no card without the counters');
});

Promise.all(pending).then(() => {
  console.log(`\n${passed} passed, ${failed} failed\n`);
  process.exit(failed ? 1 : 0);
});
