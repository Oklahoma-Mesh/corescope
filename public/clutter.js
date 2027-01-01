/* clutter.js — tree canopy and buildings on a terrain profile.
 *
 * Shared by route line of sight (route-los.js) and the repeater planner
 * (planner.js). Fetches GET /api/clutter/profile for ONE leg at a time, when
 * a profile of it is on screen (a 202 while the server loads data is
 * re-polled), keeps the answers in an LRU, and works out what stands in the
 * line of sight of a MeshLOS.analyze() result: metres of path through trees
 * with the loss ITU-R P.833 estimates for them, and the buildings in the line.
 * The line-of-sight verdict itself stays a terrain verdict.
 *
 * Inert unless window.MC_CLUTTER_CFG is set (the server has clutter on).
 * Needs los-panel.js first. Exposes window.MeshClutter.
 */
(function () {
  'use strict';

  var UI = window.MeshLOSPanel;
  var esc = UI.esc, fmtKm = UI.fmtKm;

  var CACHE_MAX = 100;
  var POLL_MIN_S = 1;            // 202 → re-poll after retry_after_s, clamped to these
  var POLL_MAX_S = 10;
  var MAX_POLLS = 30;
  var RETRY_AFTER_MS = 30000;    // a failed or busy leg is not asked for again sooner
  var LS_KEY = 'mc-clutter';     // '0' = switched off
  var PARAM = 'clutter';         // hash parameter, clutter=0 = off
  var DEFAULT_DB_PER_M = 0.17;   // ITU-R P.833 near 900 MHz; the server sends its own
  var DEFAULT_MAX_DB = 26.5;
  // Why a layer of a leg has no data, from the server or (failed) from here.
  var REASONS = {
    off: '',
    too_long: 'leg too long',
    out_of_area: 'outside the area this server covers',
    too_many: 'leg crosses too much data',
    busy: 'data unavailable right now',
    rate_limited: 'lookups are rate-limited; try again shortly',
    failed: 'data unavailable right now'
  };

  var cache = UI.createLRU(CACHE_MAX);   // key → entry (see entryFrom)
  var inflight = new Map();              // key → true
  var listeners = [];

  // ─── Config and the on/off switch ───────────────────────────────────────

  function cfg() {
    var c = window.MC_CLUTTER_CFG;
    return c && typeof c === 'object' && (c.canopy || c.buildings) ? c : null;
  }

  function available() { return !!cfg(); }

  // The clutter=… value of a hash query: true, false, or null when absent.
  function hashParam(hash) {
    var h = String(hash || '');
    var qi = h.indexOf('?');
    if (qi < 0) return null;
    var parts = h.slice(qi + 1).split('&');
    for (var i = 0; i < parts.length; i++) {
      if (parts[i] === PARAM + '=0') return false;
      if (parts[i] === PARAM + '=1') return true;
    }
    return null;
  }

  // hash with clutter=0 when off and no clutter parameter when on (the
  // default); other parameters untouched.
  function withParam(hash, on) {
    var h = String(hash || '');
    var qi = h.indexOf('?');
    var base = qi < 0 ? h : h.slice(0, qi);
    var parts = qi < 0 ? [] : h.slice(qi + 1).split('&').filter(function (s) {
      return s && s !== PARAM && s.indexOf(PARAM + '=') !== 0;
    });
    if (!on) parts.push(PARAM + '=0');
    return base + (parts.length ? '?' + parts.join('&') : '');
  }

  // The link decides when it says so; otherwise the last choice on this device.
  function isOn() {
    if (!available()) return false;
    var p = hashParam(window.location && window.location.hash);
    if (p != null) return p;
    try { return window.localStorage.getItem(LS_KEY) !== '0'; } catch (e) { return true; }
  }

  // replaceState, never location.hash =: pages re-init on hashchange.
  function setOn(on) {
    try {
      if (on) window.localStorage.removeItem(LS_KEY);
      else window.localStorage.setItem(LS_KEY, '0');
    } catch (e) { /* storage blocked */ }
    try {
      var h = window.location.hash || '';
      var next = withParam(h, !!on);
      if (next !== h && window.history && history.replaceState) history.replaceState(history.state, '', next);
    } catch (e) { /* history unavailable */ }
    notify(null);
  }

  // ─── Fetch ──────────────────────────────────────────────────────────────

  function heights(a) {
    if (!Array.isArray(a) || a.length < 2) return null;
    for (var i = 0; i < a.length; i++) if (typeof a[i] !== 'number' || !isFinite(a[i])) return null;
    return a;
  }

  function reasonOf(code) {
    var c = String(code || 'failed');
    return Object.prototype.hasOwnProperty.call(REASONS, c) ? c : 'failed';
  }

  // One leg of a 200 body → { sub, canopyM, buildingM, canopy, building }:
  // an array per layer (heights above ground, -1 = no data, sub of them per
  // interval between terrain samples), or the code of why there is none.
  function entryFrom(l) {
    l = l && typeof l === 'object' ? l : {};
    var sub = Number(l.sub);
    var e = {
      sub: sub >= 1 && sub <= 64 && sub === Math.floor(sub) ? sub : 1,
      canopyM: heights(l.canopy_m), buildingM: heights(l.building_m), canopy: null, building: null
    };
    if (!e.canopyM) e.canopy = reasonOf(l.canopy);
    if (!e.buildingM) e.building = reasonOf(l.building);
    return e;
  }

  function failedEntry(code) {
    return { sub: 1, canopyM: null, buildingM: null, canopy: code, building: code };
  }

  // An entry with a layer that may come back later is asked for again after
  // RETRY_AFTER_MS; the rest stay for good.
  function isTransient(e) {
    function t(c) { return c === 'busy' || c === 'failed' || c === 'rate_limited'; }
    return t(e.canopy) || t(e.building);
  }

  function pollDelayS(body) {
    var s = Number(body && body.retry_after_s);
    if (!isFinite(s)) s = POLL_MIN_S;
    return Math.min(POLL_MAX_S, Math.max(POLL_MIN_S, s));
  }

  function notify(key) {
    listeners.slice().forEach(function (fn) {
      try { fn(key); } catch (e) { console.warn('[clutter] listener:', e); }
    });
  }

  // fn(key) runs when the data of a leg arrives (or fails) and fn(null) when
  // the switch changes. Returns the function that removes it.
  function subscribe(fn) {
    listeners.push(fn);
    return function () {
      var i = listeners.indexOf(fn);
      if (i >= 0) listeners.splice(i, 1);
    };
  }

  function settle(key, entry) {
    inflight.delete(key);
    if (isTransient(entry)) entry.until = Date.now() + RETRY_AFTER_MS;
    cache.put(key, entry);
    notify(key);
  }

  // The entry of a leg, or null while there is none yet.
  function get(key) {
    return cache.get(key);
  }

  // Ask for the clutter of one leg unless it is here or on its way. pts is
  // the leg's two points as the caller sends them to its terrain endpoint
  // ("lat,lon,lat,lon"). Answers through subscribe().
  function request(key, pts) {
    if (!isOn() || inflight.has(key)) return;
    var hit = cache.get(key);
    if (hit && !(hit.until && Date.now() >= hit.until)) return;
    inflight.set(key, true);
    var url = '/api/clutter/profile?pts=' + pts;
    var polls = 0;
    function attempt() {
      var p;
      try {
        p = window.CSApi.fetch(url, { headers: { Accept: 'application/json' } });
      } catch (e) {
        p = Promise.reject(e);
      }
      return Promise.resolve(p).then(function (r) {
        if (r.status === 429) return failedEntry('rate_limited');
        if (r.status === 202) {
          if (polls >= MAX_POLLS) return failedEntry('failed');
          polls++;
          return Promise.resolve().then(function () { return r.json(); }).catch(function () { return null; })
            .then(function (st) {
              return new Promise(function (resolve) { setTimeout(resolve, pollDelayS(st) * 1000); });
            })
            .then(attempt);
        }
        if (!r.ok) return failedEntry('failed');
        return r.json().then(function (body) {
          var legs = body && Array.isArray(body.legs) ? body.legs : null;
          return legs && legs.length === 1 ? entryFrom(legs[0]) : failedEntry('failed');
        });
      }).catch(function () { return failedEntry('failed'); });
    }
    attempt().then(function (entry) { settle(key, entry); });
  }

  // ─── What stands in the line ────────────────────────────────────────────

  // Loss through d metres of foliage (ITU-R P.833: it levels off at maxDb).
  function foliageLossDb(d, dbPerM, maxDb) {
    if (!(d > 0) || !(dbPerM > 0) || !(maxDb > 0)) return 0;
    return maxDb * (1 - Math.exp(-d * dbPerM / maxDb));
  }

  // The layer arrays of entry that fit analysis an: sub values per interval
  // between its terrain samples, end to end.
  function dataFor(an, entry) {
    if (!an || !entry) return null;
    var sub = entry.sub > 0 ? entry.sub : 1, want = (an.n - 1) * sub + 1;
    var c = entry.canopyM && entry.canopyM.length === want ? entry.canopyM : null;
    var b = entry.buildingM && entry.buildingM.length === want ? entry.buildingM : null;
    return c || b ? { canopyM: c, buildingM: b, sub: sub } : null;
  }

  // What reaches the straight line between the antennas of an, from the
  // layer arrays d (dataFor). Half a terrain sample at each end is left out:
  // the antennas stand there, usually on the building or the mast the data
  // shows. Where terrain is already above the line nothing is counted.
  // Returns {
  //   treesM, lossDb          path through trees and its estimated loss
  //   buildings               separate stretches of building in the line
  //   canopyGapM, buildingGapM  path the layer has no data for }
  // with null for the numbers of a layer that is absent.
  function summarize(an, d, c) {
    d = d || {};
    c = c || {};
    var n = an.n, sub = d.sub > 0 ? d.sub : 1, last = (n - 1) * sub;
    var stepM = an.distanceKm * 1000 / last, skip = Math.max(1, Math.ceil(sub / 2));
    var out = { treesM: null, lossDb: null, buildings: null, canopyGapM: null, buildingGapM: null };
    var i, j, f, h, v, inB = false;
    if (d.canopyM) { out.treesM = 0; out.canopyGapM = 0; }
    if (d.buildingM) { out.buildings = 0; out.buildingGapM = 0; }
    for (j = skip; j <= last - skip; j++) {
      // The line's height above ground, between the two terrain samples.
      i = Math.min(n - 2, Math.floor(j / sub));
      f = j / sub - i;
      h = (an.losM[i] - an.terrainM[i]) * (1 - f) + (an.losM[i + 1] - an.terrainM[i + 1]) * f;
      if (d.canopyM) {
        v = d.canopyM[j];
        if (v < 0) out.canopyGapM += stepM;
        else if (h > 0 && v >= h) out.treesM += stepM;
      }
      if (d.buildingM) {
        v = d.buildingM[j];
        var hit = v >= 0 && h > 0 && v >= h;
        if (v < 0) out.buildingGapM += stepM;
        if (hit && !inB) out.buildings++;
        inB = hit;
      }
    }
    if (out.treesM != null) {
      out.lossDb = foliageLossDb(out.treesM,
        c.foliageDbPerM > 0 ? c.foliageDbPerM : DEFAULT_DB_PER_M,
        c.foliageMaxDb > 0 ? c.foliageMaxDb : DEFAULT_MAX_DB);
    }
    return out;
  }

  function fmtPathM(m) {
    return m < 950 ? Math.max(10, Math.round(m / 10) * 10) + ' m' : fmtKm(m / 1000);
  }

  // The line under the verdict: plain text pieces, escaped by the caller's
  // markup below. entry null = still loading.
  function summaryParts(an, entry, c) {
    if (!entry) return ['Checking trees and buildings…'];
    var d = dataFor(an, entry) || {};
    var s = summarize(an, d, c);
    var parts = [];
    if (s.treesM != null) {
      parts.push(s.treesM > 0
        ? 'About ' + fmtPathM(s.treesM) + ' of the path through trees (roughly ' + Math.round(s.lossDb) + ' dB extra loss)'
        : 'No trees reach the line');
      if (s.canopyGapM > 0) parts.push('no tree data for ' + fmtPathM(s.canopyGapM));
    } else if (entry.canopy && REASONS[entry.canopy]) {
      parts.push('Trees not checked: ' + REASONS[entry.canopy]);
    }
    if (s.buildings != null) {
      parts.push(s.buildings > 0
        ? s.buildings + (s.buildings === 1 ? ' building' : ' buildings') + ' in the line'
        : 'no buildings in the line');
      if (s.buildingGapM > 0) parts.push('no building data for ' + fmtPathM(s.buildingGapM));
    } else if (entry.building && REASONS[entry.building]) {
      parts.push('Buildings not checked: ' + REASONS[entry.building]);
    }
    return parts;
  }

  var SUMMARY_TITLE = 'Tree canopy and buildings that reach the straight line between the antennas. ' +
    'The loss through trees is an estimate (ITU-R P.833) and varies with season and species; ' +
    'the verdict above is for terrain only.';

  // What a profile needs for leg key with analysis an: null when clutter is
  // off, else { data, html, entry } — data the arrays to draw (or null), html
  // the line under the verdict.
  function view(key, an) {
    if (!an || !isOn()) return null;
    var entry = get(key);
    var parts = summaryParts(an, entry, cfg());
    if (parts.length) parts[0] = parts[0].charAt(0).toUpperCase() + parts[0].slice(1);
    return {
      entry: entry,
      data: dataFor(an, entry),
      html: parts.length ? '<p class="mc-los-clutter' + (entry ? '' : ' mc-los-loading') + '" title="' + esc(SUMMARY_TITLE) + '">' +
        parts.map(esc).join(' <span class="mc-los-sep" aria-hidden="true">·</span> ') + '.</p>' : ''
    };
  }

  // Extra readout items for terrain sample i: the tallest of what stands on
  // the stretch of path the sample stands for, when anything does.
  function readoutItems(data, i) {
    var out = [];
    if (!data) return out;
    var sub = data.sub > 0 ? data.sub : 1, half = Math.floor(sub / 2);
    function tallest(a) {
      var m = 0;
      for (var j = Math.max(0, i * sub - half); j <= Math.min(a.length - 1, i * sub + half); j++) if (a[j] > m) m = a[j];
      return m;
    }
    var c = data.canopyM ? tallest(data.canopyM) : 0, b = data.buildingM ? tallest(data.buildingM) : 0;
    if (c > 0) out.push('trees <b>' + Math.round(c) + ' m</b>');
    if (b > 0) out.push('building <b>' + Math.round(b) + ' m</b>');
    return out;
  }

  // The profile footer: base as it is when clutter is off, else the terrain
  // part plus the attribution lines of the layers the server has on.
  function footText(base, terrainPart) {
    if (!isOn()) return base;
    var att = cfg().attribution;
    var lines = Array.isArray(att) ? att.map(String).filter(Boolean) : [];
    return [terrainPart].concat(lines).join(' · ');
  }

  // The panel switch (MeshLOSPanel.buildPanel's toggle option), or null when
  // the server has clutter off.
  function toggleOption() {
    if (!available()) return null;
    return { label: 'Trees and buildings', checked: isOn(), onChange: setOn };
  }

  window.MeshClutter = {
    available: available,
    isOn: isOn,
    setOn: setOn,
    subscribe: subscribe,
    request: request,
    get: get,
    view: view,
    readoutItems: readoutItems,
    footText: footText,
    toggleOption: toggleOption,
    _internals: {
      hashParam: hashParam,
      withParam: withParam,
      entryFrom: entryFrom,
      isTransient: isTransient,
      pollDelayS: pollDelayS,
      foliageLossDb: foliageLossDb,
      dataFor: dataFor,
      summarize: summarize,
      summaryParts: summaryParts,
      fmtPathM: fmtPathM,
      cache: cache,
      inflight: inflight,
      MAX_POLLS: MAX_POLLS,
      RETRY_AFTER_MS: RETRY_AFTER_MS
    }
  };
})();
