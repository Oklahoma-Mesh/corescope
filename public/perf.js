/* === CoreScope — perf.js === */
'use strict';

// detectPerfAnomalies — pure, testable.
// Computes per-component write rates over a rolling time window and flags any
// component whose current per-second rate exceeds `factor` × its rolling
// baseline rate. Issue #1120 acceptance: 5-minute window, 10× threshold.
//
// Inputs:
//   history: ordered array of snapshots [{ sampleAt: ISO, sources: { name: cum } }]
//   current: the freshest snapshot, same shape
//   opts:
//     windowMs       (default 5*60*1000) — rolling baseline window
//     factor         (default 10)        — rate-multiplier threshold
//     minHistorySec  (default 30)        — refuse to flag until baseline is stable
//
// Returns: { rates, baselineRates, flags } — all keyed by source name.
function detectPerfAnomalies(history, current, opts) {
  opts = opts || {};
  const windowMs = opts.windowMs || (5 * 60 * 1000);
  const factor = opts.factor || 10;
  const minHistorySec = opts.minHistorySec != null ? opts.minHistorySec : 30;
  const out = { rates: {}, baselineRates: {}, flags: {} };
  if (!current || !current.sources || !history || history.length === 0) return out;
  const curT = Date.parse(current.sampleAt);
  if (!isFinite(curT)) return out;

  // Find the most recent prior sample (for the *current* per-second rate)
  // and the oldest sample within the window (for the baseline).
  const prior = history[history.length - 1];
  const priorT = Date.parse(prior.sampleAt);
  const curDt = (curT - priorT) / 1000;
  if (!(curDt > 0)) return out;

  // Baseline: oldest sample within window vs. prior (the snapshot just before
  // `current`). Anything older than windowMs is excluded.
  const cutoff = curT - windowMs;
  let baseIdx = 0;
  for (let i = history.length - 1; i >= 0; i--) {
    if (Date.parse(history[i].sampleAt) < cutoff) { baseIdx = i + 1; break; }
  }
  if (baseIdx >= history.length) baseIdx = history.length - 1;
  const baseSnap = history[baseIdx];
  const baseT = Date.parse(baseSnap.sampleAt);
  const baseDt = (priorT - baseT) / 1000;

  // Compute rates for every source seen in current.
  for (const k of Object.keys(current.sources)) {
    const cur = current.sources[k] || 0;
    const prev = (prior.sources && prior.sources[k]) || 0;
    const rate = (cur - prev) / curDt;
    out.rates[k] = rate;
    if (baseDt <= 0 || baseDt < minHistorySec) {
      out.baselineRates[k] = null;
      continue;
    }
    const baseStart = (baseSnap.sources && baseSnap.sources[k]) || 0;
    const baseEnd = prev; // baseline window = [baseSnap .. prior]
    const baseRate = (baseEnd - baseStart) / baseDt;
    out.baselineRates[k] = baseRate;
    // Guard floor to avoid 0-baseline → infinite ratio false positives.
    const floor = 0.05; // 1 event per 20s minimum baseline
    if (rate > factor * Math.max(baseRate, floor) && rate > factor * floor) {
      out.flags[k] = true;
    }
  }
  return out;
}
if (typeof window !== 'undefined') {
  window.detectPerfAnomalies = detectPerfAnomalies;
}

// resetPerfStats: the "Reset Stats" button's server call. Resolves true
// when the local counters may be cleared. With user management off it is the
// original fire-and-forget POST (nothing visible changes); with it on, an
// admin session authorises the call and a refusal is reported.
async function resetPerfStats(win, fetchFn, alertFn) {
  if (!win.MC_USER_MGMT) {
    await fetchFn('/api/perf/reset', { method: 'POST' });
    return true;
  }
  try {
    var r = await fetchFn('/api/perf/reset', { method: 'POST', headers: win.CSAuth ? win.CSAuth.adminHeaders() : {} });
    if (!r.ok) throw new Error('HTTP ' + r.status);
  } catch (e) {
    alertFn('Reset failed: ' + e.message);
    return false;
  }
  return true;
}

// Postgres block of /api/perf (server.database). Flagged: cache hit below
// 90%, and a table past autovacuum's own trigger (50 dead rows plus 20% of
// the live ones, the defaults), i.e. autovacuum is behind. A small, busy
// table is always somewhat dead between runs and is not flagged for that.
var PG_CACHE_HIT_WARN = 0.9;
var PG_DEAD_BASE = 50;
var PG_DEAD_SCALE = 0.2;

function perfEsc(s) {
  return String(s).replace(/[&<>"']/g, function (c) {
    return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
  });
}

// perfAgo: "3m ago" style age of an ISO time, or '—' when absent.
function perfAgo(iso, nowMs) {
  var t = Date.parse(iso || '');
  if (!isFinite(t)) return '—';
  var s = Math.max(0, Math.round(((nowMs != null ? nowMs : Date.now()) - t) / 1000));
  if (s < 60) return s + 's ago';
  if (s < 3600) return Math.round(s / 60) + 'm ago';
  if (s < 86400) return Math.round(s / 3600) + 'h ago';
  return Math.round(s / 86400) + 'd ago';
}

// renderDamagedCard is one card for the packets the ingestor flagged as
// damaged in transit (payload.damaged) since it started. The card shows the
// total; hovering it gives the split by kind. src is the sources object of
// /api/perf/write-sources. Pure, testable.
function renderDamagedCard(src) {
  if (!src || (src.damaged_length == null && src.damaged_tail == null)) return '';
  var len = Number(src.damaged_length) || 0;
  var tail = Number(src.damaged_tail) || 0;
  var total = len + tail;
  var stored = Number(src.tx_inserted) || 0;
  var title = 'Impossible length: ' + len.toLocaleString() +
    ' · Changed last bytes: ' + tail.toLocaleString() +
    (stored > 0 ? ' · ' + (100 * total / stored).toFixed(2) + '% of the ' + stored.toLocaleString() + ' packets stored' : '') +
    '. Counted since the ingestor started.';
  return '<div style="display:flex;gap:16px;flex-wrap:wrap;margin:8px 0;">' +
    '<div class="perf-card" id="perfDamagedCard" title="' + perfEsc(title) + '">' +
    '<div class="perf-num">' + total.toLocaleString() + '</div>' +
    '<div class="perf-label">Damaged Packets</div></div></div>';
}

function renderDatabaseSection(db, nowMs) {
  if (!db) return '';
  var warn = ' <svg class="ph-icon" aria-hidden="true"><use href="/icons/phosphor-sprite.svg#ph-warning"/></svg>';
  var card = function (num, label, color) {
    return '<div class="perf-card"><div class="perf-num"' + (color ? ' style="color:' + color + '"' : '') + '>' + num + '</div><div class="perf-label">' + label + '</div></div>';
  };
  var hit = Number(db.cacheHitRate) || 0;
  var rows = db.rows || {};
  var html = '<h3>Database (Postgres)</h3><div style="display:flex;gap:16px;flex-wrap:wrap;margin:8px 0;">';
  html += card((Number(db.sizeMB) || 0).toFixed(1) + 'MB', 'DB Size');
  html += card((hit * 100).toFixed(1) + '%' + (hit < PG_CACHE_HIT_WARN ? warn : ''), 'Cache Hit Rate');
  html += card((db.connections || 0) + ' / ' + (db.maxConnections || 0), 'Connections');
  html += card((db.commits || 0).toLocaleString(), 'Commits');
  html += card((db.rollbacks || 0).toLocaleString(), 'Rollbacks');
  html += card(db.deadlocks || 0, 'Deadlocks', db.deadlocks > 0 ? 'var(--status-yellow)' : '');
  html += card(((db.tempBytes || 0) / 1048576).toFixed(1) + 'MB', 'Temp Spill');
  html += card((rows.transmissions || 0).toLocaleString(), 'Transmissions');
  html += card((rows.observations || 0).toLocaleString(), 'Observations');
  html += card((rows.nodes || 0).toLocaleString(), 'Nodes');
  html += card((rows.observers || 0).toLocaleString(), 'Observers');
  html += '</div>';
  var tables = db.tables || [];
  if (tables.length) {
    html += '<table class="perf-table"><thead><tr><th>Table</th><th>Size</th><th>Live rows</th><th>Dead rows</th><th>Last vacuum</th><th>Last analyze</th></tr></thead><tbody>';
    for (var i = 0; i < tables.length; i++) {
      var t = tables[i];
      var live = Number(t.liveRows) || 0, dead = Number(t.deadRows) || 0;
      var behind = dead > PG_DEAD_BASE + PG_DEAD_SCALE * live;
      html += '<tr><td><code>' + perfEsc(t.name) + '</code></td><td>' + (Number(t.sizeMB) || 0).toFixed(1) + 'MB</td><td>' + live.toLocaleString() +
        '</td><td>' + dead.toLocaleString() + (behind ? warn : '') + '</td><td>' + perfAgo(t.lastVacuum, nowMs) +
        '</td><td>' + perfAgo(t.lastAnalyze, nowMs) + '</td></tr>';
    }
    html += '</tbody></table>';
  }
  if (db.statsReset) {
    html += '<div style="font-size:11px;color:var(--text-muted);margin-top:4px">Counters since ' + perfEsc(db.statsReset) + ' · row counts refresh every 60 s</div>';
  }
  return html;
}

// perfMs formats a duration in ms; pauses are often well under 1 ms, so those
// get two decimals rather than reading 0.0.
function perfMs(v) {
  v = +v || 0;
  return v.toFixed(v < 1 ? 2 : 1) + 'ms';
}

// renderGCPauseCard shows GC pause time over the server's recent window
// (windowSec, an hour). When more collections ran than the runtime keeps, the
// sum reaches back only windowCoveredSec, and the label says so.
function renderGCPauseCard(gr) {
  var sec = (gr.windowCoveredSec < gr.windowSec ? gr.windowCoveredSec : gr.windowSec) || 0;
  var span = sec >= 3600 && sec % 3600 === 0 ? (sec / 3600) + 'h' : Math.max(1, Math.round(sec / 60)) + 'm';
  var label = gr.windowCoveredSec < gr.windowSec ? 'GC Pause (last ' + span + ')' : 'GC Pause (' + span + ')';
  var title = gr.windowNumGC + ' collections in this window; ' + perfMs(gr.pauseTotalMs) + ' since the server started';
  return '<div class="perf-card" title="' + perfEsc(title) + '"><div class="perf-num">' + perfMs(gr.windowPauseMs) + '</div><div class="perf-label">' + perfEsc(label) + '</div></div>';
}

var PERF_UPSTREAM_REPO = 'https://github.com/Kpa-clawbot/CoreScope';
var PERF_FORK_REPO = 'https://github.com/Oklahoma-Mesh/corescope';

function perfVersionLink(href, text) {
  return '<a href="' + perfEsc(href) + '" target="_blank" rel="noopener">' + perfEsc(text) + '</a>';
}

function renderVersionCard(health) {
  if (!health || (!health.version && !health.commit)) return '';
  var ver = health.version && health.version !== 'unknown' ? health.version : null;
  var sha = health.commit && health.commit !== 'unknown' ? health.commit : null;
  if (!ver && !sha) return '';
  var vTag = ver ? (ver.charAt(0) === 'v' ? ver : 'v' + ver) : null;
  var parts = [];
  // A fork version (v3.19.0+50-fork.3acabf4) names two things: the upstream
  // release it counts commits from, and the fork commit that was built.
  var fork = vTag ? /^(v\d+\.\d+\.\d+)(\+\d+)?-fork\.([0-9a-f]{7,40})$/.exec(vTag) : null;
  if (fork) {
    var full = sha && /^[0-9a-f]+$/.test(sha) && sha.indexOf(fork[3]) === 0 ? sha : fork[3];
    parts.push(perfVersionLink(PERF_UPSTREAM_REPO + '/releases/tag/' + fork[1], fork[1] + (fork[2] || '')) +
      '-fork.' + perfVersionLink(PERF_FORK_REPO + '/commit/' + full, fork[3]));
  } else {
    // Plain text: the fork has no release tags of its own.
    if (vTag) parts.push(perfEsc(vTag));
    if (sha && /^[0-9a-f]+$/.test(sha)) parts.push(perfVersionLink(PERF_FORK_REPO + '/commit/' + sha, sha.slice(0, 7)));
    else if (sha) parts.push(perfEsc(sha.slice(0, 7)));
  }
  return '<div class="perf-card"><div class="perf-num perf-num--small">' + parts.join(' · ') + '</div><div class="perf-label">Version</div></div>';
}

(function () {
  let interval = null;

  async function render(app) {
    app.innerHTML = '<div id="perfWrapper" style="padding:16px 24px;"><h2><svg class="ph-icon" aria-hidden="true"><use href="/icons/phosphor-sprite.svg#ph-lightning"/></svg> Performance Dashboard</h2><div id="perfContent">Loading...</div></div>';
    await refresh();
  }

  async function refresh() {
    const el = document.getElementById('perfContent');
    if (!el) return;
    try {
      // #1258: /api/health was awaited AFTER Promise.all, adding a full RTT
      // (~50-200ms) on every 5s refresh. Issue it in parallel with the rest.
      const [server, client, ioStats, writeSources, health] = await Promise.all([
        CSApi.fetch('/api/perf').then(r => r.json()),
        Promise.resolve(window.apiPerf ? window.apiPerf() : null),
        CSApi.fetch('/api/perf/io').then(r => r.json()).catch(() => null),
        CSApi.fetch('/api/perf/write-sources').then(r => r.json()).catch(() => null),
        CSApi.fetch('/api/health').then(r => r.json()).catch(() => null)
      ]);

      let html = '';
      // slowQueries holds only the newest 20; slowQueriesTotal counts all.
      const slowTotal = server.slowQueriesTotal != null ? server.slowQueriesTotal : server.slowQueries.length;

      // Server overview
      html += `<div style="display:flex;gap:16px;flex-wrap:wrap;margin:16px 0;">
        <div class="perf-card"><div class="perf-num">${server.totalRequests}</div><div class="perf-label">Total Requests</div></div>
        <div class="perf-card"><div class="perf-num">${server.avgMs}ms</div><div class="perf-label">Avg Response</div></div>
        <div class="perf-card"><div class="perf-num">${health ? health.uptimeHuman : Math.round(server.uptime / 60) + 'm'}</div><div class="perf-label">Uptime</div></div>
        <div class="perf-card"><div class="perf-num">${slowTotal}</div><div class="perf-label">Slow (&gt;100ms)</div></div>
        ${renderVersionCard(health)}
      </div>`;

      // System health (memory, event loop / go runtime, WS)
      if (health) {
        const isGo = health.engine === 'go';
        if (isGo && server.goRuntime) {
          const gr = server.goRuntime;
          // The colour judges one pause; the window sum has none.
          const lastPause = +gr.lastPauseMs;
          const gcColor = lastPause > 5 ? 'var(--status-red)' : lastPause > 1 ? 'var(--status-yellow)' : 'var(--status-green)';
          html += `<h3><svg class="ph-icon" aria-hidden="true"><use href="/icons/phosphor-sprite.svg#ph-wrench"/></svg> Go Runtime</h3><div style="display:flex;gap:16px;flex-wrap:wrap;margin:8px 0;">
            <div class="perf-card"><div class="perf-num">${gr.goroutines}</div><div class="perf-label">Goroutines</div></div>
            <div class="perf-card"><div class="perf-num">${gr.numGC}</div><div class="perf-label">GC Collections</div></div>
            ${renderGCPauseCard(gr)}
            <div class="perf-card"><div class="perf-num" style="color:${gcColor}">${perfMs(lastPause)}</div><div class="perf-label">Last GC Pause</div></div>
            <div class="perf-card"><div class="perf-num">${(+gr.heapAllocMB).toFixed(1)}MB</div><div class="perf-label">Heap Alloc</div></div>
            <div class="perf-card"><div class="perf-num">${(+gr.heapSysMB).toFixed(1)}MB</div><div class="perf-label">Heap Sys</div></div>
            <div class="perf-card"><div class="perf-num">${(+gr.heapInuseMB).toFixed(1)}MB</div><div class="perf-label">Heap Inuse</div></div>
            <div class="perf-card"><div class="perf-num">${(+gr.heapIdleMB).toFixed(1)}MB</div><div class="perf-label">Heap Idle</div></div>
            <div class="perf-card"><div class="perf-num">${gr.numCPU}</div><div class="perf-label">CPUs</div></div>
            <div class="perf-card"><div class="perf-num">${health.websocket.clients}</div><div class="perf-label">WS Clients</div></div>
          </div>`;
        } else {
          const m = health.memory, el = health.eventLoop;
          const elColor = el.p95Ms > 500 ? 'var(--status-red)' : el.p95Ms > 100 ? 'var(--status-yellow)' : 'var(--status-green)';
          const memColor = m.heapUsed > m.heapTotal * 0.85 ? 'var(--status-red)' : m.heapUsed > m.heapTotal * 0.7 ? 'var(--status-yellow)' : 'var(--status-green)';
          html += `<h3>System Health</h3><div style="display:flex;gap:16px;flex-wrap:wrap;margin:8px 0;">
            <div class="perf-card"><div class="perf-num" style="color:${memColor}">${m.heapUsed}MB</div><div class="perf-label">Heap Used / ${m.heapTotal}MB</div></div>
            <div class="perf-card"><div class="perf-num">${m.rss}MB</div><div class="perf-label">RSS</div></div>
            <div class="perf-card"><div class="perf-num" style="color:${elColor}">${el.p95Ms}ms</div><div class="perf-label">Event Loop p95</div></div>
            <div class="perf-card"><div class="perf-num">${el.maxLagMs}ms</div><div class="perf-label">EL Max Lag</div></div>
            <div class="perf-card"><div class="perf-num">${el.currentLagMs}ms</div><div class="perf-label">EL Current</div></div>
            <div class="perf-card"><div class="perf-num">${health.websocket.clients}</div><div class="perf-label">WS Clients</div></div>
          </div>`;
        }
      }

      // Disk I/O (#1120)
      if (ioStats) {
        const fmtRate = (bps) => {
          if (bps >= 1048576) return (bps / 1048576).toFixed(1) + ' MB/s';
          if (bps >= 1024) return (bps / 1024).toFixed(1) + ' KB/s';
          return Math.round(bps) + ' B/s';
        };
        const writeWarn = ioStats.writeBytesPerSec > 10 * 1048576 ? ' <svg class="ph-icon" aria-hidden="true"><use href="/icons/phosphor-sprite.svg#ph-warning"/></svg>' : '';
        const cancelled = ioStats.cancelledWriteBytesPerSec || 0;
        // Cancelled writes warn at >1 MB/s — sustained cancellation usually
        // means truncate/unlink racing with active writers (#1119-shaped bug).
        const cancelledWarn = cancelled > 1048576 ? ' <svg class="ph-icon" aria-hidden="true"><use href="/icons/phosphor-sprite.svg#ph-warning"/></svg>' : '';
        html += `<h3>Disk I/O (server process)</h3><div style="display:flex;gap:16px;flex-wrap:wrap;margin:8px 0;">
          <div class="perf-card"><div class="perf-num">${fmtRate(ioStats.readBytesPerSec || 0)}</div><div class="perf-label">Read</div></div>
          <div class="perf-card"><div class="perf-num">${fmtRate(ioStats.writeBytesPerSec || 0)}${writeWarn}</div><div class="perf-label">Write</div></div>
          <div class="perf-card"><div class="perf-num">${fmtRate(cancelled)}${cancelledWarn}</div><div class="perf-label">Cancelled Write</div></div>
          <div class="perf-card"><div class="perf-num">${Math.round(ioStats.syscallsRead || 0)}/s</div><div class="perf-label">Syscalls Read</div></div>
          <div class="perf-card"><div class="perf-num">${Math.round(ioStats.syscallsWrite || 0)}/s</div><div class="perf-label">Syscalls Write</div></div>
        </div>`;

        // Ingestor row — sourced from ingestor's own /proc/self/io snapshot
        // surfaced via the stats file (#1120: "Both ingestor and server").
        if (ioStats.ingestor) {
          const ing = ioStats.ingestor;
          const ingWriteWarn = (ing.writeBytesPerSec || 0) > 10 * 1048576 ? ' <svg class="ph-icon" aria-hidden="true"><use href="/icons/phosphor-sprite.svg#ph-warning"/></svg>' : '';
          const ingCancelled = ing.cancelledWriteBytesPerSec || 0;
          const ingCancelledWarn = ingCancelled > 1048576 ? ' <svg class="ph-icon" aria-hidden="true"><use href="/icons/phosphor-sprite.svg#ph-warning"/></svg>' : '';
          html += `<h3>Disk I/O (Ingestor process)</h3><div style="display:flex;gap:16px;flex-wrap:wrap;margin:8px 0;">
            <div class="perf-card"><div class="perf-num">${fmtRate(ing.readBytesPerSec || 0)}</div><div class="perf-label">Read</div></div>
            <div class="perf-card"><div class="perf-num">${fmtRate(ing.writeBytesPerSec || 0)}${ingWriteWarn}</div><div class="perf-label">Write</div></div>
            <div class="perf-card"><div class="perf-num">${fmtRate(ingCancelled)}${ingCancelledWarn}</div><div class="perf-label">Cancelled Write</div></div>
            <div class="perf-card"><div class="perf-num">${Math.round(ing.syscallsRead || 0)}/s</div><div class="perf-label">Syscalls Read</div></div>
            <div class="perf-card"><div class="perf-num">${Math.round(ing.syscallsWrite || 0)}/s</div><div class="perf-label">Syscalls Write</div></div>
          </div>`;
        }
      }

      // Write Sources (#1120) — per-component counters from ingestor
      if (writeSources && writeSources.sources) {
        const src = writeSources.sources;
        const keys = Object.keys(src).sort((a, b) => (src[b] || 0) - (src[a] || 0));
        html += '<h3>Write Sources</h3>';
        html += renderDamagedCard(src);
        if (keys.length === 0) {
          html += '<p style="color:var(--text-muted)">No ingestor stats yet (waiting for /tmp/corescope-ingestor-stats.json)</p>';
        } else {
          // Anomaly detection (#1120 acceptance): flag any component whose
          // per-second write rate exceeds 10× its 5-minute rolling baseline.
          // History is stashed on window so the detector has multi-sample
          // context across the 5s refresh tick.
          if (!window._perfWriteSourcesHistory) window._perfWriteSourcesHistory = [];
          const history = window._perfWriteSourcesHistory;
          const current = { sampleAt: writeSources.sampleAt || new Date().toISOString(), sources: { ...src } };
          const anom = detectPerfAnomalies(history, current, { windowMs: 5 * 60 * 1000, factor: 10 });
          // Append current and prune anything older than 6 minutes (keeps a
          // little headroom past the 5-min window, bounded memory).
          history.push(current);
          const cutoff = Date.parse(current.sampleAt) - (6 * 60 * 1000);
          while (history.length > 1 && Date.parse(history[0].sampleAt) < cutoff) history.shift();

          html += '<div style="overflow-x:auto"><table class="perf-table"><thead><tr><th scope="col">Source</th><th scope="col">Total</th><th scope="col">Rate/s</th><th scope="col">Baseline/s</th><th scope="col">Anomaly</th></tr></thead><tbody>';
          for (const k of keys) {
            const v = src[k] || 0;
            const rate = anom.rates[k];
            const base = anom.baselineRates[k];
            const flag = anom.flags[k] ? ' <svg class="ph-icon" aria-hidden="true"><use href="/icons/phosphor-sprite.svg#ph-warning"/></svg>' : '';
            const rateStr = (rate != null && isFinite(rate)) ? rate.toFixed(2) : '—';
            const baseStr = (base != null && isFinite(base)) ? base.toFixed(2) : '—';
            html += `<tr><td><code>${k}</code></td><td>${v.toLocaleString()}</td><td>${rateStr}</td><td>${baseStr}</td><td>${flag}</td></tr>`;
          }
          html += '</tbody></table></div>';
          if (writeSources.sampleAt) {
            html += `<div style="font-size:11px;color:var(--text-muted);margin-top:4px">Sampled: ${writeSources.sampleAt} · baseline window: 5 min · threshold: 10×</div>`;
          }
        }
      }

      if (server.database) html += renderDatabaseSection(server.database);

      // Cache stats
      if (server.cache) {
        const c = server.cache;
        const clientCache = _apiCache ? _apiCache.size : 0;
        html += `<h3>Cache</h3><div style="display:flex;gap:16px;flex-wrap:wrap;margin:8px 0;">
          <div class="perf-card"><div class="perf-num">${c.size}</div><div class="perf-label">Server Entries</div></div>
          <div class="perf-card"><div class="perf-num">${c.hits}</div><div class="perf-label">Server Hits</div></div>
          <div class="perf-card"><div class="perf-num">${c.misses}</div><div class="perf-label">Server Misses</div></div>
          <div class="perf-card"><div class="perf-num" style="color:${c.hitRate > 50 ? 'var(--status-green)' : c.hitRate > 20 ? 'var(--status-yellow)' : 'var(--status-red)'}">${c.hitRate}%</div><div class="perf-label">Server Hit Rate</div></div>
          <div class="perf-card"><div class="perf-num">${clientCache}</div><div class="perf-label">Client Entries</div></div>
        </div>`;
        if (client) {
          html += `<div style="display:flex;gap:16px;flex-wrap:wrap;margin:8px 0;">
            <div class="perf-card"><div class="perf-num">${client.cacheHits || 0}</div><div class="perf-label">Client Hits</div></div>
            <div class="perf-card"><div class="perf-num">${client.cacheMisses || 0}</div><div class="perf-label">Client Misses</div></div>
            <div class="perf-card"><div class="perf-num" style="color:${(client.cacheHitRate||0) > 50 ? 'var(--status-green)' : 'var(--status-yellow)'}">${client.cacheHitRate || 0}%</div><div class="perf-label">Client Hit Rate</div></div>
          </div>`;
        }
      }

      // Packet Store stats
      if (server.packetStore) {
        const ps = server.packetStore;
        html += `<h3>In-Memory Packet Store</h3><div style="display:flex;gap:16px;flex-wrap:wrap;margin:8px 0;">
          <div class="perf-card"><div class="perf-num">${ps.inMemory.toLocaleString()}</div><div class="perf-label">Packets in RAM</div></div>
          <div class="perf-card"><div class="perf-num">${ps.trackedMB}MB</div><div class="perf-label">Tracked Memory</div></div>
          <div class="perf-card"><div class="perf-num">${ps.maxMB > 0 ? ps.maxMB + 'MB' : 'none'}</div><div class="perf-label">Memory Limit</div></div>
          <div class="perf-card"><div class="perf-num">${ps.estimatedMB}MB</div><div class="perf-label">Heap (debug)</div></div>
          <div class="perf-card"><div class="perf-num">${ps.queries.toLocaleString()}</div><div class="perf-label">Queries Served</div></div>
          <div class="perf-card"><div class="perf-num">${ps.inserts.toLocaleString()}</div><div class="perf-label">Live Inserts (since start)</div></div>
          <div class="perf-card"><div class="perf-num">${ps.evicted.toLocaleString()}</div><div class="perf-label">Evicted</div></div>
          <div class="perf-card"><div class="perf-num">${ps.indexes.byHash.toLocaleString()}</div><div class="perf-label">Unique Hashes</div></div>
          <div class="perf-card"><div class="perf-num">${ps.indexes.byObserver}</div><div class="perf-label">Observers</div></div>
          <div class="perf-card"><div class="perf-num">${ps.indexes.byNode.toLocaleString()}</div><div class="perf-label">Indexed Nodes</div></div>
        </div>`;
      }

      // Server endpoints table — sort by total time (count * avg) DESC.
      // #1258: header claimed "sorted by total time" but JSON map order is
      // undefined and the frontend was not sorting. Slow endpoints could
      // appear anywhere in the table, defeating the section's whole purpose.
      const eps = Object.entries(server.endpoints).sort((a, b) => {
        const ta = (a[1].count || 0) * (a[1].avgMs || 0);
        const tb = (b[1].count || 0) * (b[1].avgMs || 0);
        return tb - ta;
      });
      if (eps.length) {
        html += '<h3>Server Endpoints (sorted by total time)</h3>';
        html += '<div style="font-size:11px;color:var(--text-muted);margin-bottom:4px">P50 and P95: last 100 requests per endpoint. Count, Avg, Max and Total: since the last reset.</div>';
        html += '<div style="overflow-x:auto"><table class="perf-table"><thead><tr><th scope="col">Endpoint</th><th scope="col">Count</th><th scope="col">Avg</th><th scope="col">P50 (last 100)</th><th scope="col">P95 (last 100)</th><th scope="col">Max</th><th scope="col">Total</th></tr></thead><tbody>';
        for (const [path, s] of eps) {
          const total = Math.round(s.count * s.avgMs);
          const cls = s.p95Ms > 200 ? ' class="perf-slow"' : s.p95Ms > 50 ? ' class="perf-warn"' : '';
          html += `<tr${cls}><td><code>${path}</code></td><td>${s.count}</td><td>${s.avgMs}ms</td><td>${s.p50Ms}ms</td><td>${s.p95Ms}ms</td><td>${s.maxMs}ms</td><td>${total}ms</td></tr>`;
        }
        html += '</tbody></table></div>';
      }

      // Client API calls
      if (client && client.endpoints.length) {
        html += '<h3>Client API Calls (this session)</h3>';
        html += '<div style="overflow-x:auto"><table class="perf-table"><thead><tr><th scope="col">Endpoint</th><th scope="col">Count</th><th scope="col">Avg</th><th scope="col">Max</th><th scope="col">Total</th></tr></thead><tbody>';
        for (const s of client.endpoints) {
          const cls = s.maxMs > 500 ? ' class="perf-slow"' : s.avgMs > 200 ? ' class="perf-warn"' : '';
          html += `<tr${cls}><td><code>${s.path}</code></td><td>${s.count}</td><td>${s.avgMs}ms</td><td>${s.maxMs}ms</td><td>${s.totalMs}ms</td></tr>`;
        }
        html += '</tbody></table></div>';
      }

      // Slow queries
      if (server.slowQueries.length) {
        html += `<h3>Recent Slow Queries (&gt;100ms): newest ${server.slowQueries.length} of ${slowTotal}</h3>`;
        html += '<div style="overflow-x:auto"><table class="perf-table"><thead><tr><th scope="col">Time</th><th scope="col">Path</th><th scope="col">Duration</th><th scope="col">Status</th></tr></thead><tbody>';
        for (const q of server.slowQueries.slice().reverse()) {
          html += `<tr class="perf-slow"><td>${new Date(q.time).toLocaleTimeString()}</td><td><code>${q.path}</code></td><td>${q.ms}ms</td><td>${q.status}</td></tr>`;
        }
        html += '</tbody></table></div>';
      }

      // Reset needs an admin; an anonymous static build cannot be one.
      const resetHtml = CSApi.anonymous ? '' : '<button id="perfReset" style="padding:8px 16px;cursor:pointer">Reset Stats</button> ';
      html += `<div style="margin-top:16px">${resetHtml}<button id="perfRefresh" style="padding:8px 16px;cursor:pointer">Refresh</button></div>`;
      if (CSApi.anonymous) html += CSBeta.classicOnlyHtml('Resetting server stats');
      el.innerHTML = html;

      document.getElementById('perfReset')?.addEventListener('click', async () => {
        if (!(await resetPerfStats(window, CSApi.fetch, alert))) return;
        if (window._apiPerf) { window._apiPerf = { calls: 0, totalMs: 0, log: [] }; }
        refresh();
      });
      document.getElementById('perfRefresh')?.addEventListener('click', refresh);
    } catch (err) {
      el.innerHTML = `<p style="color:red">Error: ${err.message}</p>`;
    }
  }

  registerPage('perf', {
    init(app) {
      render(app);
      // #1258: don't burn CPU/network rebuilding the page (and its many cards
      // + 3 large tables) every 5s while the tab is hidden. Pause polling on
      // visibilitychange and resume on focus. Reduces background fetch traffic
      // to zero and prevents a returning user from seeing a 100+ms thrash as
      // a backlog of refreshes flush.
      const tick = () => {
        if (document.hidden) return;
        refresh();
      };
      interval = setInterval(tick, 5000);
      const onVis = () => {
        if (!document.hidden) refresh();
      };
      document.addEventListener('visibilitychange', onVis);
      this._onVis = onVis;
    },
    destroy() {
      if (interval) { clearInterval(interval); interval = null; }
      if (this._onVis) {
        document.removeEventListener('visibilitychange', this._onVis);
        this._onVis = null;
      }
    }
  });
})();
