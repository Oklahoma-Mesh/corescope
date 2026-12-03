/* Tests for perf.js Go runtime vs Node event loop rendering (fixes #153) */
'use strict';
const vm = require('vm');
const { loadApiBase } = require('./api-base-sandbox');
const fs = require('fs');
const assert = require('assert');

// Tests are queued and awaited in order: most are async, and a rejected
// promise is only a failure if something waits for it.
let passed = 0, failed = 0;
const queue = [];
function test(name, fn) { queue.push([name, fn]); }

// Minimal sandbox to run perf.js in a browser-like context
function makeSandbox() {
  let capturedHtml = '';
  const pages = {};
  const ctx = {
    window: { addEventListener: () => {}, apiPerf: null },
    document: {
      getElementById: (id) => {
        if (id === 'perfContent') return { set innerHTML(v) { capturedHtml = v; } };
        return null;
      },
      addEventListener: () => {},
    },
    console,
    Date, Math, Array, Object, String, Number, JSON, RegExp, Error, TypeError,
    parseInt, parseFloat, isNaN, isFinite,
    setTimeout: () => {}, clearTimeout: () => {},
    setInterval: () => 0, clearInterval: () => {},
    performance: { now: () => Date.now() },
    Map, Set, Promise,
    registerPage: (name, handler) => { pages[name] = handler; },
    _apiCache: null,
    fetch: () => Promise.resolve({ json: () => Promise.resolve({}) }),
  };
  ctx.window.document = ctx.document;
  ctx.globalThis = ctx;
  return { ctx, pages, getHtml: () => capturedHtml };
}

// Load perf.js into sandbox
function loadPerf() {
  const sb = makeSandbox();
  const code = fs.readFileSync('public/perf.js', 'utf8');
  loadApiBase(sb.ctx);
  vm.runInContext(code, sb.ctx);
  return sb;
}

// Stub fetch to return controlled data
function stubFetch(sb, perfData, healthData) {
  sb.ctx.fetch = (url) => {
    if (url === '/api/perf') return Promise.resolve({ json: () => Promise.resolve(perfData) });
    if (url === '/api/health') return Promise.resolve({ json: () => Promise.resolve(healthData) });
    return Promise.resolve({ json: () => Promise.resolve({}) });
  };
}

const basePerf = {
  totalRequests: 100, avgMs: 5, uptime: 3600,
  slowQueries: [], endpoints: {}, cache: null, packetStore: null, sqlite: null
};

const nodeHealth = {
  engine: 'node',
  uptimeHuman: '1h',
  memory: { heapUsed: 100, heapTotal: 200, rss: 250 },
  eventLoop: { p95Ms: 10, maxLagMs: 20, currentLagMs: 1 },
  websocket: { clients: 3 }
};

const goRuntime = {
  goroutines: 17, numGC: 31, pauseTotalMs: 2.1, lastPauseMs: 0.03,
  windowSec: 3600, windowPauseMs: 1.4, windowNumGC: 12, windowCoveredSec: 3600,
  heapAllocMB: 473, heapSysMB: 1035, heapInuseMB: 663, heapIdleMB: 371, numCPU: 2
};

const goHealth = {
  engine: 'go',
  uptimeHuman: '2h',
  websocket: { clients: 5 }
};

console.log('\n🧪 perf.js — Go Runtime vs Node Event Loop\n');

// --- Node engine tests ---

test('Node engine shows Event Loop labels', async () => {
  const sb = loadPerf();
  stubFetch(sb, basePerf, nodeHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  // Wait for async refresh
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('Event Loop p95'), 'should show Event Loop p95');
  assert.ok(html.includes('EL Max Lag'), 'should show EL Max Lag');
  assert.ok(html.includes('EL Current'), 'should show EL Current');
  assert.ok(html.includes('System Health'), 'should show System Health heading');
});

test('Node engine does NOT show Go Runtime heading', async () => {
  const sb = loadPerf();
  stubFetch(sb, basePerf, nodeHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(!html.includes('Go Runtime'), 'should not show Go Runtime');
  assert.ok(!html.includes('Goroutines'), 'should not show Goroutines');
});

test('Node engine shows memory stats', async () => {
  const sb = loadPerf();
  stubFetch(sb, basePerf, nodeHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('Heap Used'), 'should show Heap Used');
  assert.ok(html.includes('RSS'), 'should show RSS');
});

// --- Go engine tests ---

test('Go engine shows Go Runtime heading', async () => {
  const sb = loadPerf();
  stubFetch(sb, { ...basePerf, goRuntime }, goHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('Go Runtime'), 'should show Go Runtime heading');
});

test('Go engine shows all goRuntime fields', async () => {
  const sb = loadPerf();
  stubFetch(sb, { ...basePerf, goRuntime }, goHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('Goroutines'), 'should show Goroutines');
  assert.ok(html.includes('GC Collections'), 'should show GC Collections');
  assert.ok(html.includes('GC Pause (1h)'), 'should show the windowed GC pause');
  assert.ok(html.includes('Last GC Pause'), 'should show Last GC Pause');
  assert.ok(html.includes('Heap Alloc'), 'should show Heap Alloc');
  assert.ok(html.includes('Heap Sys'), 'should show Heap Sys');
  assert.ok(html.includes('Heap Inuse'), 'should show Heap Inuse');
  assert.ok(html.includes('Heap Idle'), 'should show Heap Idle');
  assert.ok(html.includes('CPUs'), 'should show CPUs');
});

test('Go engine shows goRuntime values', async () => {
  const sb = loadPerf();
  stubFetch(sb, { ...basePerf, goRuntime }, goHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('17'), 'goroutines value');
  assert.ok(html.includes('31'), 'numGC value');
  assert.ok(html.includes('1.4ms'), 'windowPauseMs value');
  assert.ok(html.includes('0.03ms'), 'lastPauseMs value');
  assert.ok(html.includes('473.0MB'), 'heapAllocMB value');
  assert.ok(html.includes('1035.0MB'), 'heapSysMB value');
  assert.ok(html.includes('663.0MB'), 'heapInuseMB value');
  assert.ok(html.includes('371.0MB'), 'heapIdleMB value');
});

test('Go engine does NOT show Event Loop labels', async () => {
  const sb = loadPerf();
  stubFetch(sb, { ...basePerf, goRuntime }, goHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(!html.includes('Event Loop'), 'should not show Event Loop');
  assert.ok(!html.includes('EL Max Lag'), 'should not show EL Max Lag');
  assert.ok(!html.includes('EL Current'), 'should not show EL Current');
});

test('Go engine still shows WS Clients', async () => {
  const sb = loadPerf();
  stubFetch(sb, { ...basePerf, goRuntime }, goHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('WS Clients'), 'should show WS Clients');
  assert.ok(html.includes('>5<'), 'should show 5 WS clients');
});

// --- GC color threshold tests ---
// The colour judges the last pause, so it belongs on that card; the window
// sum carries no colour.
function cardFor(html, label) {
  const lit = label.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const m = html.match(new RegExp('<div class="perf-card"( title="[^"]*")?><div class="perf-num"( style="[^"]*")?>[^<]*</div><div class="perf-label">' + lit + '</div></div>'));
  assert.ok(m, 'card ' + label + ' present');
  return m[0];
}

test('Go GC pause green when lastPauseMs <= 1', async () => {
  const sb = loadPerf();
  const gr = { ...goRuntime, lastPauseMs: 0.5 };
  stubFetch(sb, { ...basePerf, goRuntime: gr }, goHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(cardFor(html, 'Last GC Pause').includes('var(--status-green)'), 'should use green for low GC pause');
});

test('Go GC pause yellow when lastPauseMs > 1 and <= 5', async () => {
  const sb = loadPerf();
  const gr = { ...goRuntime, lastPauseMs: 3 };
  stubFetch(sb, { ...basePerf, goRuntime: gr }, goHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(cardFor(html, 'Last GC Pause').includes('var(--status-yellow)'), 'should use yellow for moderate GC pause');
});

test('Go GC pause red when lastPauseMs > 5', async () => {
  const sb = loadPerf();
  const gr = { ...goRuntime, lastPauseMs: 10 };
  stubFetch(sb, { ...basePerf, goRuntime: gr }, goHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(cardFor(html, 'Last GC Pause').includes('var(--status-red)'), 'should use red for high GC pause');
});

test('Go GC pause window carries no colour', async () => {
  const sb = loadPerf();
  stubFetch(sb, { ...basePerf, goRuntime: { ...goRuntime, lastPauseMs: 10 } }, goHealth);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  assert.ok(!cardFor(sb.getHtml(), 'GC Pause (1h)').includes('style='), 'window card uncoloured');
});

// --- renderGCPauseCard (direct helper) ---

test('renderGCPauseCard: full window, total since start in the tooltip', () => {
  const sb = loadPerf();
  const card = sb.ctx.renderGCPauseCard({ ...goRuntime });
  assert.ok(card.includes('>GC Pause (1h)<'), 'label names the window');
  assert.ok(card.includes('>1.4ms<'), 'window sum shown');
  assert.ok(card.includes('title="12 collections in this window; 2.1ms since the server started"'), 'tooltip');
});

test('renderGCPauseCard: a window the runtime could not fully cover says how far it reaches', () => {
  const sb = loadPerf();
  const card = sb.ctx.renderGCPauseCard({ ...goRuntime, windowNumGC: 256, windowPauseMs: 0.5, windowCoveredSec: 2550 });
  assert.ok(card.includes('>GC Pause (last 43m)<'), 'label shows the covered span');
  assert.ok(card.includes('>0.50ms<'), 'sub-ms sum keeps two decimals');
});

// --- Fallback: engine=go but no goRuntime falls back to Node UI ---

test('engine=go but missing goRuntime falls back to Node UI', async () => {
  const sb = loadPerf();
  const goHealthWithMemory = {
    ...goHealth,
    memory: { heapUsed: 50, heapTotal: 100, rss: 80 },
    eventLoop: { p95Ms: 5, maxLagMs: 10, currentLagMs: 1 }
  };
  stubFetch(sb, basePerf, goHealthWithMemory);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('Event Loop p95'), 'should fall back to Event Loop');
  assert.ok(!html.includes('Go Runtime'), 'should not show Go Runtime');
});

// --- Missing engine field ---

test('Missing engine field shows Node UI', async () => {
  const sb = loadPerf();
  const healthNoEngine = {
    uptimeHuman: '1h',
    memory: { heapUsed: 100, heapTotal: 200, rss: 250 },
    eventLoop: { p95Ms: 10, maxLagMs: 20, currentLagMs: 1 },
    websocket: { clients: 2 }
  };
  stubFetch(sb, basePerf, healthNoEngine);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('Event Loop p95'), 'should show Event Loop');
  assert.ok(!html.includes('Go Runtime'), 'should not show Go Runtime');
});

// --- Version card ---

test('Version card shows version tag when health.version is set', async () => {
  const sb = loadPerf();
  const health = { ...goHealth, version: '3.8.2', commit: 'unknown' };
  stubFetch(sb, { ...basePerf, goRuntime }, health);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('v3.8.2'), 'should show version tag');
  assert.ok(html.includes('Version'), 'should show Version label');
});

test('Version card shows commit hash when version is unknown', async () => {
  const sb = loadPerf();
  const health = { ...goHealth, version: 'unknown', commit: 'abc1234def' };
  stubFetch(sb, { ...basePerf, goRuntime }, health);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('abc1234'), 'should show short commit hash');
  assert.ok(!html.includes('unknown'), 'should not render literal "unknown"');
});

test('Version card shows both version and commit when both are known', async () => {
  const sb = loadPerf();
  const health = { ...goHealth, version: 'v3.8.2', commit: 'deadbeef1234' };
  stubFetch(sb, { ...basePerf, goRuntime }, health);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(html.includes('v3.8.2'), 'should show version');
  assert.ok(html.includes('deadbee'), 'should show short commit');
});

test('Version card is absent when health has no version or commit', async () => {
  const sb = loadPerf();
  const health = { ...goHealth }; // no version/commit fields
  stubFetch(sb, { ...basePerf, goRuntime }, health);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(!html.includes('perf-label">Version<'), 'should not show Version card when fields absent');
});

test('Version card is absent when both version and commit are "unknown"', async () => {
  const sb = loadPerf();
  const health = { ...goHealth, version: 'unknown', commit: 'unknown' };
  stubFetch(sb, { ...basePerf, goRuntime }, health);
  await sb.pages.perf.init({ set innerHTML(v) {} });
  await new Promise(r => setTimeout(r, 50));
  const html = sb.getHtml();
  assert.ok(!html.includes('perf-label">Version<'), 'should not show Version card when all values are unknown');
});

// --- renderVersionCard unit tests (direct helper) ---

test('renderVersionCard: a plain version stays text, its commit links to the fork', () => {
  const sb = loadPerf();
  const card = sb.ctx.renderVersionCard({ version: '3.8.2', commit: 'deadbeef1234' });
  assert.ok(card.includes('v3.8.2'), 'version tag shown');
  assert.ok(!card.includes('releases/tag'), 'no release link: the fork has no tags of its own');
  assert.ok(card.includes('<a href="https://github.com/Oklahoma-Mesh/corescope/commit/deadbeef1234" target="_blank" rel="noopener">deadbee</a>'),
    'commit shortened to 7 and linked to the fork: ' + card);
});

test('renderVersionCard: a fork version links its upstream part upstream and its commit to the fork', () => {
  const sb = loadPerf();
  const card = sb.ctx.renderVersionCard({ version: 'v3.19.0+50-fork.3acabf4', commit: '3acabf4e00112233' });
  assert.ok(card.includes('<a href="https://github.com/Kpa-clawbot/CoreScope/releases/tag/v3.19.0" target="_blank" rel="noopener">v3.19.0+50</a>'),
    'upstream part links to the upstream release it counts from: ' + card);
  assert.ok(card.includes('<a href="https://github.com/Oklahoma-Mesh/corescope/commit/3acabf4e00112233" target="_blank" rel="noopener">3acabf4</a>'),
    'fork commit links to the fork, by the full hash: ' + card);
  assert.strictEqual(card.replace(/<[^>]+>/g, '').indexOf('v3.19.0+50-fork.3acabf4'), 0, 'reads as the whole version: ' + card);
});

test('renderVersionCard: a fork version on the release itself (no +N) still links both parts', () => {
  const sb = loadPerf();
  const card = sb.ctx.renderVersionCard({ version: 'v3.20.0-fork.abcdef1', commit: 'unknown' });
  assert.ok(card.includes('/releases/tag/v3.20.0"'), 'release link: ' + card);
  assert.ok(card.includes('/commit/abcdef1"'), 'falls back to the short hash from the version: ' + card);
});

test('renderVersionCard: escapes a version that is not in a known form and does not link it', () => {
  const sb = loadPerf();
  const card = sb.ctx.renderVersionCard({ version: 'v1"><img src=x>-fork.zzz', commit: 'unknown' });
  assert.ok(!card.includes('<img') && !card.includes('href='), 'escaped, unlinked: ' + card);
});

test('renderVersionCard: does not repeat a commit the version already names', () => {
  const sb = loadPerf();
  const card = sb.ctx.renderVersionCard({ version: 'v3.19.0+44-fork.f80dc30', commit: 'f80dc303aaaa' });
  const text = card.replace(/<[^>]+>/g, '');
  assert.ok(text.includes('v3.19.0+44-fork.f80dc30'), 'version shown whole');
  assert.strictEqual(text.split('f80dc30').length - 1, 1, 'commit shown once');
  assert.ok(!text.includes(' · '), 'no separator left behind');
});

test('renderVersionCard: returns empty string for null health', () => {
  const sb = loadPerf();
  assert.strictEqual(sb.ctx.renderVersionCard(null), '');
});

test('renderVersionCard: returns empty string when both fields are unknown', () => {
  const sb = loadPerf();
  assert.strictEqual(sb.ctx.renderVersionCard({ version: 'unknown', commit: 'unknown' }), '');
});

test('renderVersionCard: uses perf-num--small class (no inline style)', () => {
  const sb = loadPerf();
  const card = sb.ctx.renderVersionCard({ version: '1.0.0', commit: 'abc1234' });
  assert.ok(card.includes('perf-num--small'), 'should use perf-num--small class');
  assert.ok(!card.includes('font-size'), 'should not use inline font-size style');
});

(async () => {
  for (const [name, fn] of queue) {
    try { await fn(); passed++; console.log(`  ✅ ${name}`); }
    catch (e) { failed++; console.log(`  ❌ ${name}: ${e.message}`); }
  }
  console.log(`\n${passed} passed, ${failed} failed\n`);
  process.exit(failed ? 1 : 0);
})();
