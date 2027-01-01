/**
 * Trees and buildings on a terrain profile: loads the REAL public/los.js,
 * public/los-panel.js and public/clutter.js in a vm context with a fake
 * CSApi.fetch, location, history and localStorage.
 *
 * Covers the on/off switch (hash parameter, stored choice), the parsing of
 * an /api/clutter/profile leg, the fetch (202 re-polls, 429, failures and
 * when a leg is asked for again), what is counted as in the line (trees,
 * their estimated loss, buildings, gaps in the data), the summary line with
 * hostile input, the readout items, the footer, and the chart and panel
 * markup of los.js and los-panel.js with and without the layers.
 */
'use strict';
const fs = require('fs');
const path = require('path');
const vm = require('vm');
const REPO_ROOT = path.resolve(__dirname, '..', '..');

let passed = 0, failed = 0;
function assert(cond, msg) {
  if (cond) { passed++; console.log('  ✓ ' + msg); }
  else { failed++; console.error('  ✗ ' + msg); }
}
const read = f => fs.readFileSync(path.join(REPO_ROOT, 'public', f), 'utf8');
const near = (a, b, eps) => Math.abs(a - b) <= (eps == null ? 1e-6 : eps);

function makeCtx(cfg) {
  const store = {};
  const replaced = [];
  const win = {
    MC_CLUTTER_CFG: cfg,
    location: { hash: '#/map?packet=abc' },
    localStorage: {
      getItem: k => (k in store ? store[k] : null),
      setItem: (k, v) => { store[k] = String(v); },
      removeItem: k => { delete store[k]; }
    },
    innerWidth: 1200
  };
  const ctx = {
    window: win, console, Map, Promise, Date, Math, Object, Array, String, Number,
    history: { state: null, replaceState: (s, t, h) => { replaced.push(h); win.location.hash = h; } },
    // Polls wait on setTimeout: run them at once and record the delay.
    setTimeout: (fn, ms) => { ctx.delays.push(ms); Promise.resolve().then(fn); return 0; },
    clearTimeout: () => {},
    delays: []
  };
  win.history = ctx.history;
  vm.createContext(ctx);
  for (const f of ['los.js', 'los-panel.js', 'clutter.js']) vm.runInContext(read(f), ctx, { filename: f });
  return { ctx, win, store, replaced, C: win.MeshClutter, LOS: win.MeshLOS, UI: win.MeshLOSPanel };
}

const CFG = {
  canopy: true, buildings: true, maxPoints: 16, maxLegKm: 100, buildingsMaxKm: 30,
  foliageDbPerM: 0.17, foliageMaxDb: 26.5,
  attribution: ['Tree canopy height: Meta and WRI', 'Buildings: Microsoft']
};

// A flat 10 km leg of 101 samples (100 m apart), antennas 10 m, k huge so
// the line stays 10 m above flat ground everywhere.
function flat(LOS, elev) {
  const e = elev || new Array(101).fill(100);
  return LOS.analyze({ distanceKm: 10, elevM: e, antennaAM: 10, antennaBM: 10, freqMHz: 910, kFactor: 1e9 });
}
const fill = (n, v) => new Array(n).fill(v);
const tick = () => new Promise(r => setImmediate(r));
async function settle() { for (let i = 0; i < 12; i++) await tick(); }

function response(status, body) {
  return { status, ok: status >= 200 && status < 300 && status !== 202, json: () => Promise.resolve(body) };
}

(async function main() {
  console.log('switch');
  {
    const { C, win, store, replaced } = makeCtx(CFG);
    const I = C._internals;
    assert(I.hashParam('#/map?packet=a&clutter=0') === false, 'clutter=0 in the hash is off');
    assert(I.hashParam('#/map?clutter=1&x=2') === true, 'clutter=1 in the hash is on');
    assert(I.hashParam('#/map?packet=a') === null && I.hashParam('#/map') === null, 'no parameter: no opinion');
    assert(I.hashParam('#/map?xclutter=0') === null, 'another parameter ending in clutter is not ours');
    assert(I.withParam('#/map?packet=a&los=2', false) === '#/map?packet=a&los=2&clutter=0', 'off adds clutter=0 and keeps the rest');
    assert(I.withParam('#/map?clutter=0&packet=a', true) === '#/map?packet=a', 'on removes the parameter');
    assert(I.withParam('#/tools/planner', false) === '#/tools/planner?clutter=0', 'off on a hash without a query');
    assert(I.withParam('#/tools/planner?clutter=0', true) === '#/tools/planner', 'on leaves no empty query');
    assert(C.available() && C.isOn(), 'on by default when the server has clutter');
    let told = 0;
    const un = C.subscribe(k => { if (k === null) told++; });
    C.setOn(false);
    assert(!C.isOn() && store['mc-clutter'] === '0', 'switching off is stored');
    assert(replaced[replaced.length - 1] === '#/map?packet=abc&clutter=0', 'switching off goes into the hash with replaceState');
    assert(told === 1, 'subscribers hear the switch');
    win.location.hash = '#/map?packet=other';
    assert(!C.isOn(), 'a link without the parameter keeps the stored choice');
    win.location.hash = '#/map?packet=other&clutter=1';
    assert(C.isOn(), 'a link that says on wins over the stored choice');
    C.setOn(true);
    assert(!('mc-clutter' in store) && win.location.hash === '#/map?packet=other', 'switching on clears both');
    un();
    C.setOn(false);
    assert(told === 2, 'an unsubscribed listener hears nothing more');
    assert(C.toggleOption().label === 'Trees and buildings' && C.toggleOption().checked === false, 'panel switch option reflects the state');
  }
  {
    const off = makeCtx(null);
    assert(!off.C.available() && !off.C.isOn() && off.C.toggleOption() === null, 'server without clutter: unavailable, no switch');
    assert(off.C.view('k', flat(off.LOS)) === null, 'server without clutter: no view');
    assert(off.C.footText('base', 'terrain') === 'base', 'server without clutter: footer unchanged');
    let calls = 0;
    off.win.CSApi = { fetch: () => { calls++; return Promise.resolve(response(200, {})); } };
    off.C.request('k', '1,2,3,4');
    assert(calls === 0, 'server without clutter: nothing is fetched');
    const none = makeCtx({ canopy: false, buildings: false });
    assert(!none.C.available(), 'a config with both layers off counts as unavailable');
  }

  console.log('parsing a leg');
  {
    const { C } = makeCtx(CFG);
    const I = C._internals;
    let e = I.entryFrom({ distance_km: 1, canopy_m: [0, 3, -1], building_m: [0, 0, 5] });
    assert(e.canopyM.length === 3 && e.buildingM[2] === 5 && e.canopy === null && e.building === null, 'both layers parsed');
    e = I.entryFrom({ canopy_m: [0, 1], building: 'too_long' });
    assert(e.buildingM === null && e.building === 'too_long' && e.canopyM, 'a missing layer carries its reason');
    e = I.entryFrom({ canopy_m: [0, 'x'], building_m: [1] });
    assert(e.canopyM === null && e.canopy === 'failed' && e.buildingM === null, 'malformed arrays are dropped');
    e = I.entryFrom({ canopy: '<img onerror=x>', building: 'busy' });
    assert(e.canopy === 'failed' && e.building === 'busy', 'an unknown reason code reads as failed');
    assert(I.entryFrom(null).canopy === 'failed', 'a missing leg reads as failed');
    assert(I.isTransient({ canopy: 'busy', building: null }) && I.isTransient({ canopy: null, building: 'rate_limited' }), 'busy and rate-limited layers are transient');
    assert(!I.isTransient({ canopy: 'too_long', building: 'off' }) && !I.isTransient({ canopy: null, building: null }), 'settled layers are not');
    assert(I.pollDelayS({ retry_after_s: 2 }) === 2 && I.pollDelayS({ retry_after_s: 99 }) === 10 && I.pollDelayS(null) === 1, 'poll delay is clamped to 1–10 s');
  }

  console.log('fetch');
  {
    const { C, win, ctx } = makeCtx(CFG);
    const urls = [];
    const queue = [
      response(202, { state: 'loading', retry_after_s: 2 }),
      response(202, { state: 'loading', retry_after_s: 2 }),
      response(200, { legs: [{ distance_km: 10, canopy_m: fill(101, 0), building_m: fill(101, 0) }] })
    ];
    win.CSApi = { fetch: u => { urls.push(u); return Promise.resolve(queue.shift()); } };
    const heard = [];
    C.subscribe(k => heard.push(k));
    assert(C.get('leg1') === null, 'nothing cached before the request');
    C.request('leg1', '36.1,-95.9,36.2,-95.8');
    C.request('leg1', '36.1,-95.9,36.2,-95.8');
    await settle();
    assert(urls.length === 3 && urls.every(u => u === '/api/clutter/profile?pts=36.1,-95.9,36.2,-95.8'), 'a 202 is re-polled on the same URL, and a second request while in flight adds none');
    assert(ctx.delays.filter(d => d === 2000).length === 2, 'each re-poll waits the retry_after_s the server gave');
    assert(heard.length === 1 && heard[0] === 'leg1', 'subscribers hear the leg once it is here');
    assert(C.get('leg1').canopyM.length === 101, 'the answer is cached');
    C.request('leg1', '36.1,-95.9,36.2,-95.8');
    await settle();
    assert(urls.length === 3, 'a cached leg is not fetched again');
  }
  {
    const { C, win } = makeCtx(CFG);
    let calls = 0;
    win.CSApi = { fetch: () => { calls++; return Promise.resolve(response(429, { error: 'rate limited' })); } };
    C.request('leg', '1,2,3,4');
    await settle();
    const e = C.get('leg');
    assert(e.canopy === 'rate_limited' && e.building === 'rate_limited' && e.until > Date.now(), 'a 429 reads as rate-limited and gets a retry time');
    C.request('leg', '1,2,3,4');
    await settle();
    assert(calls === 1, 'a failed leg is not asked for again before its retry time (no render → fetch loop)');
    e.until = Date.now() - 1;
    C.request('leg', '1,2,3,4');
    await settle();
    assert(calls === 2, 'after the retry time it is asked for again');
  }
  {
    const { C, win } = makeCtx(CFG);
    let calls = 0;
    win.CSApi = { fetch: () => { calls++; return Promise.resolve(response(202, { retry_after_s: 1 })); } };
    C.request('slow', '1,2,3,4');
    for (let i = 0; i < 40; i++) await settle();
    assert(calls === C._internals.MAX_POLLS + 1, 'polling stops after MAX_POLLS re-polls (' + calls + ' requests)');
    assert(C.get('slow').canopy === 'failed', 'a leg that never finishes reads as failed');
  }
  {
    const { C, win } = makeCtx(CFG);
    const bodies = [response(500, {}), response(200, { legs: [] }), response(200, { legs: [{}, {}] })];
    win.CSApi = { fetch: () => Promise.resolve(bodies.shift()) };
    C.request('a', '1,2,3,4'); C.request('b', '1,2,3,4'); C.request('c', '1,2,3,4');
    await settle();
    assert(['a', 'b', 'c'].every(k => C.get(k).canopy === 'failed'), 'a server error and a body with the wrong number of legs read as failed');
    win.CSApi = { fetch: () => { throw new Error('offline'); } };
    C.request('d', '1,2,3,4');
    await settle();
    assert(C.get('d').building === 'failed', 'a fetch that throws reads as failed');
    win.CSApi = { fetch: () => Promise.resolve(response(200, { legs: [{ canopy_m: fill(5, 0), building: 'busy' }] })) };
    C.request('e', '1,2,3,4');
    await settle();
    assert(C.get('e').canopyM && C.get('e').until > 0, 'a leg with a busy layer keeps what came and gets a retry time');
    win.CSApi = { fetch: () => Promise.resolve(response(200, { legs: [{ canopy_m: fill(5, 0), building: 'too_long' }] })) };
    C.request('f', '1,2,3,4');
    await settle();
    assert(C.get('f').until === undefined, 'a settled leg is kept for good');
  }

  console.log('what stands in the line');
  {
    const { C, LOS } = makeCtx(CFG);
    const I = C._internals;
    assert(near(I.foliageLossDb(100, 0.17, 26.5), 26.5 * (1 - Math.exp(-17 / 26.5))), 'P.833: 100 m of trees');
    assert(near(I.foliageLossDb(100, 0.17, 26.5), 12.55, 0.01), 'P.833: 100 m of trees is about 12.5 dB');
    assert(I.foliageLossDb(1e6, 0.17, 26.5) <= 26.5 && I.foliageLossDb(1e6, 0.17, 26.5) > 26.4, 'P.833: the loss levels off at the maximum');
    assert(I.foliageLossDb(0, 0.17, 26.5) === 0 && I.foliageLossDb(-5, 0.17, 26.5) === 0, 'no trees, no loss');

    const an = flat(LOS);
    assert(an.n === 101 && near(an.losM[50] - an.terrainM[50], 10, 0.01), 'fixture: the line is 10 m above flat ground');

    let canopy = fill(101, 0), bldg = fill(101, 0);
    for (let i = 10; i < 20; i++) canopy[i] = 14;   // 10 samples = 1000 m, above the line
    for (let i = 40; i < 50; i++) canopy[i] = 6;    // below the line
    let s = I.summarize(an, { canopyM: canopy, buildingM: bldg }, CFG);
    assert(near(s.treesM, 1000, 0.01), 'trees taller than the line count, per stretch of path (' + s.treesM + ' m)');
    assert(near(s.lossDb, 26.5 * (1 - Math.exp(-1000 * 0.17 / 26.5))), 'loss comes from the metres in trees');
    assert(s.buildings === 0 && s.canopyGapM === 0 && s.buildingGapM === 0, 'nothing else reported');

    canopy = fill(101, 0); canopy[0] = 30; canopy[100] = 30;
    bldg = fill(101, 0); bldg[0] = 30; bldg[100] = 30;
    s = I.summarize(an, { canopyM: canopy, buildingM: bldg }, CFG);
    assert(s.treesM === 0 && s.buildings === 0, 'the two ends (where the antennas stand) are left out');

    canopy = fill(101, 0); canopy[50] = 10;
    s = I.summarize(an, { canopyM: canopy }, CFG);
    assert(near(s.treesM, 100, 0.01), 'a canopy exactly at the height of the line counts');
    assert(s.buildings === null && s.buildingGapM === null, 'an absent layer gives null, not zero');

    bldg = fill(101, 0);
    bldg[20] = 12; bldg[21] = 15;       // one stretch of two samples
    bldg[30] = 11;                      // a second one
    bldg[60] = 4;                       // below the line
    bldg[70] = -1; bldg[71] = -1;       // no data
    s = I.summarize(an, { buildingM: bldg }, CFG);
    assert(s.buildings === 2, 'adjacent samples are one building, separated ones are counted apart');
    assert(near(s.buildingGapM, 200, 0.01), 'samples without data are reported as a gap, not as open ground');
    assert(s.treesM === null && s.lossDb === null, 'no canopy layer: no tree numbers');

    // A hill above the line at samples 45–55: what stands on it adds nothing.
    const e = fill(101, 100);
    for (let i = 45; i <= 55; i++) e[i] = 130;
    const hill = flat(LOS, e);
    canopy = fill(101, 0);
    for (let i = 45; i <= 55; i++) canopy[i] = 20;
    s = I.summarize(hill, { canopyM: canopy, buildingM: canopy }, CFG);
    assert(s.treesM === 0 && s.buildings === 0, 'where terrain is already above the line nothing more is counted');
    s = I.summarize(hill, { canopyM: fill(101, 0) }, CFG);
    assert(s.treesM === 0, 'bare ground above the line is not trees');

    s = I.summarize(an, { canopyM: fill(101, 14) }, { foliageDbPerM: 0.3, foliageMaxDb: 20 });
    assert(near(s.lossDb, 20 * (1 - Math.exp(-9900 * 0.3 / 20))), 'the loss figures come from the server config');
    s = I.summarize(an, { canopyM: fill(101, 14) }, {});
    assert(near(s.lossDb, 26.5 * (1 - Math.exp(-9900 * 0.17 / 26.5))), 'and fall back to the P.833 figures');

    assert(I.dataFor(an, { canopyM: fill(100, 0), buildingM: fill(101, 0) }).canopyM === null, 'a layer whose length does not match the terrain samples is not used');

    // Finer data: 10 values per terrain interval (10 m apart on this leg).
    const fine = fill(1001, 0);
    fine[500] = 14;                                  // one tree, 10 m wide
    for (let j = 200; j < 230; j++) fine[j] = 14;    // 300 m of trees
    let fd = I.dataFor(an, I.entryFrom({ sub: 10, canopy_m: fine, building_m: fine }));
    assert(fd && fd.sub === 10 && fd.canopyM === fine, 'finer data fits when it has sub values per terrain interval');
    assert(I.dataFor(an, I.entryFrom({ sub: 9, canopy_m: fine })) === null, 'and is not used when sub does not match its length');
    s = I.summarize(an, fd, CFG);
    assert(near(s.treesM, 310, 0.01), 'a single tree counts as its own 10 m, not a whole terrain sample (' + s.treesM + ' m)');
    assert(near(s.lossDb, 26.5 * (1 - Math.exp(-310 * 0.17 / 26.5))), 'so the loss is not overstated');
    assert(s.buildings === 2, 'separate stretches are separate buildings at the finer spacing');
    const ends = fill(1001, 0);
    for (let j = 0; j < 5; j++) { ends[j] = 30; ends[1000 - j] = 30; }
    s = I.summarize(an, { canopyM: ends, buildingM: ends, sub: 10 }, CFG);
    assert(s.treesM === 0 && s.buildings === 0, 'half a terrain sample at each end is left out');
    ends[5] = 30;
    s = I.summarize(an, { canopyM: ends, sub: 10 }, CFG);
    assert(near(s.treesM, 10, 0.01), 'and no more than that');
    // A sloping line: 5 m antenna at A, 25 m at B, so 15 m above ground mid-way.
    const slope = LOS.analyze({ distanceKm: 10, elevM: fill(101, 100), antennaAM: 5, antennaBM: 25, freqMHz: 910, kFactor: 1e9 });
    const wall = fill(1001, 12);
    s = I.summarize(slope, { canopyM: wall, sub: 10 }, CFG);
    assert(near(s.treesM, 3450, 10.01), 'the line height is interpolated between terrain samples: 12 m trees reach it for the first 3.5 km (' + s.treesM + ' m)');
    assert(I.entryFrom({ sub: 0 }).sub === 1 && I.entryFrom({ sub: 2.5 }).sub === 1 && I.entryFrom({ sub: 'x' }).sub === 1 && I.entryFrom({ sub: 9 }).sub === 9, 'sub must be a whole number from 1; anything else reads as 1');
    assert(I.dataFor(an, { canopyM: fill(7, 0), buildingM: null }) === null && I.dataFor(an, null) === null, 'nothing usable: no data');
    assert(I.fmtPathM(4) === '10 m' && I.fmtPathM(424) === '420 m' && I.fmtPathM(1234) === '1.23 km', 'path lengths are rounded for reading');
  }

  console.log('summary line, readout, footer');
  {
    const { C, LOS, win } = makeCtx(CFG);
    const I = C._internals;
    const an = flat(LOS);
    let v = C.view('none-yet', an);
    assert(/mc-los-loading/.test(v.html) && /Checking trees and buildings/.test(v.html) && v.data === null, 'while loading: a pulsing "checking" line and nothing to draw');

    const canopy = fill(101, 0), bldg = fill(101, 0);
    for (let i = 10; i < 20; i++) canopy[i] = 14;
    bldg[30] = 12;
    I.cache.put('k1', { canopyM: canopy, buildingM: bldg, canopy: null, building: null });
    v = C.view('k1', an);
    assert(/About 1\.00 km of the path through trees \(roughly 26 dB extra loss\)/.test(v.html), 'trees: distance and loss (' + v.html.replace(/<[^>]+>/g, '') + ')');
    assert(/1 building in the line/.test(v.html), 'buildings: singular count');
    assert(v.data.canopyM === canopy && v.data.buildingM === bldg, 'the arrays are handed on for the chart');
    assert(/title="[^"]*terrain only/.test(v.html), 'the line says the verdict is terrain only');

    I.cache.put('k2', { canopyM: fill(101, 0), buildingM: null, canopy: null, building: 'too_long' });
    v = C.view('k2', an);
    assert(/No trees reach the line/.test(v.html) && /Buildings not checked: leg too long/.test(v.html), 'a layer that was not checked says why');

    I.cache.put('k3', { canopyM: null, buildingM: fill(101, 0), canopy: 'off', building: null });
    v = C.view('k3', an);
    assert(/^<p[^>]*>No buildings in the line\.<\/p>$/.test(v.html), 'a layer the server has off is not mentioned, and the line starts with a capital');

    I.cache.put('k4', { canopyM: null, buildingM: null, canopy: 'rate_limited', building: 'rate_limited' });
    v = C.view('k4', an);
    assert(/Trees not checked: lookups are rate-limited/.test(v.html) && v.data === null, 'a failed leg says so and draws nothing');

    const gap = fill(101, 0); gap[5] = -1; gap[6] = -1; gap[7] = -1;
    I.cache.put('k5', { canopyM: gap, buildingM: null, canopy: null, building: 'off' });
    assert(/no tree data for 300 m/.test(C.view('k5', an).html), 'gaps in the data are named');

    I.cache.put('k6', { canopyM: fill(7, 0), buildingM: null, canopy: null, building: 'off' });
    assert(C.view('k6', an).html === '' && C.view('k6', an).data === null, 'data that does not fit the terrain samples is left out');

    assert(C.view('k1', null) === null, 'no analysis, no view');
    const items = C.readoutItems({ canopyM: canopy, buildingM: bldg }, 12);
    assert(items.length === 1 && items[0] === 'trees <b>14 m</b>', 'readout: trees at the sample');
    assert(C.readoutItems({ canopyM: canopy, buildingM: bldg }, 30)[0] === 'building <b>12 m</b>', 'readout: building at the sample');
    assert(C.readoutItems({ canopyM: gap, buildingM: null }, 5).length === 0 && C.readoutItems(null, 1).length === 0, 'readout: nothing for open ground, gaps or no data');
    const fineRo = fill(1001, 0); fineRo[124] = 9; fineRo[126] = 17; fineRo[140] = 30;
    assert(C.readoutItems({ canopyM: fineRo, sub: 10 }, 12)[0] === 'trees <b>9 m</b>', 'readout with finer data: the tallest on the stretch the sample stands for');
    assert(C.readoutItems({ canopyM: fineRo, sub: 10 }, 13)[0] === 'trees <b>17 m</b>' && C.readoutItems({ canopyM: fineRo, sub: 10 }, 11).length === 0, 'readout with finer data: neighbours keep their own');

    assert(C.footText('base', 'Terrain') === 'Terrain · Tree canopy height: Meta and WRI · Buildings: Microsoft', 'footer carries the attribution of the layers');
    C.setOn(false);
    assert(C.footText('base', 'Terrain') === 'base' && C.view('k1', an) === null, 'switched off: the old footer and no view');
    let calls = 0;
    win.CSApi = { fetch: () => { calls++; return Promise.resolve(response(200, {})); } };
    C.request('new', '1,2,3,4');
    assert(calls === 0, 'switched off: nothing is fetched');
  }

  console.log('chart and panel markup');
  {
    const { C, LOS, UI } = makeCtx(CFG);
    const an = flat(LOS);
    const canopy = fill(101, 0), bldg = fill(101, 0);
    canopy[10] = 14; canopy[11] = 14; bldg[30] = 12;
    const plain = LOS.renderProfileSvg(an, { nameA: 'A', nameB: 'B' });
    assert(!/mc-los-canopy|mc-los-bldg/.test(plain), 'no layers: the chart is as before');
    const svg = LOS.renderProfileSvg(an, { nameA: 'A', nameB: 'B', clutter: { canopyM: canopy, buildingM: bldg } });
    const cp = /<path class="mc-los-canopy" d="([^"]+)"/.exec(svg), bp = /<path class="mc-los-bldg" d="([^"]+)"/.exec(svg);
    assert(cp && (cp[1].match(/M/g) || []).length === 2, 'canopy: one box per sample that has trees');
    assert(bp && (bp[1].match(/M/g) || []).length === 1, 'buildings: one box per sample that has one');
    assert(svg.indexOf('mc-los-canopy') > svg.indexOf('mc-los-ground') && svg.indexOf('mc-los-bldg') < svg.indexOf('mc-los-line'), 'layers sit on the ground and under the line of sight');
    assert(!/NaN|undefined|Infinity/.test(svg), 'no broken numbers in the chart');
    const none = LOS.renderProfileSvg(an, { clutter: { canopyM: fill(101, 0), buildingM: fill(101, -1) } });
    assert(!/mc-los-canopy|mc-los-bldg/.test(none), 'open ground and gaps draw nothing');
    const wrong = LOS.renderProfileSvg(an, { clutter: { canopyM: fill(50, 9), buildingM: 'x' } });
    assert(!/mc-los-canopy|mc-los-bldg/.test(wrong), 'a layer of the wrong length is ignored');

    // Finer data: drawn value for value while it fits, then in columns.
    const f4 = fill(401, 0); f4[200] = 14;
    const one = /<path class="mc-los-canopy" d="M([\d.]+),[\d.]+L[\d.]+,[\d.]+L([\d.]+),/.exec(LOS.renderProfileSvg(an, { clutter: { canopyM: f4, sub: 4 } }));
    const plotW = LOS.PLOT.W - LOS.PLOT.ML - LOS.PLOT.MR;
    assert(one && near(Number(one[2]) - Number(one[1]), plotW * 0.5 / 329 + plotW * 0.5 / 329, 0.05), 'a single fine value is drawn one column wide (' + (one && (one[2] - one[1]).toFixed(2)) + ' px)');
    const f10 = fill(1001, 7);
    const many = /<path class="mc-los-canopy" d="([^"]+)"/.exec(LOS.renderProfileSvg(an, { clutter: { canopyM: f10, sub: 10 } }));
    assert(many && (many[1].match(/M/g) || []).length === 330, 'a long layer is drawn in 330 columns, not a box per value');
    assert(!/mc-los-canopy/.test(LOS.renderProfileSvg(an, { clutter: { canopyM: f10, sub: 9 } })), 'finer data with the wrong sub is ignored');

    // A tall tree raises the top of the plot so it is not clipped.
    const tall = fill(101, 0); tall[50] = 400;
    const y = s => (/<path class="mc-los-canopy" d="M[\d.]+,[\d.]+L[\d.]+,([\d.]+)/.exec(s) || [])[1];
    const top = Number(y(LOS.renderProfileSvg(an, { clutter: { canopyM: tall } })));
    assert(top >= LOS.PLOT.MT && top < LOS.PLOT.H - LOS.PLOT.MB, 'a tall layer stays inside the plot (y=' + top + ')');

    C._internals.cache.put('k', { canopyM: canopy, buildingM: bldg, canopy: null, building: null });
    const o = { an, km: 10, nameA: 'A', nameB: 'B', clearance: 'F1 100%', pill: { tone: 'good', label: 'Clear', title: '' }, error: null, hint: 'hint' };
    const without = UI.profileHtml(o);
    assert(!/mc-los-clutter|mc-los-key|mc-los-canopy/.test(without), 'profile without clutter: unchanged markup');
    const html = UI.profileHtml(Object.assign({ clutter: C.view('k', an) }, o));
    assert(/mc-los-clutter/.test(html) && /mc-los-canopy/.test(html) && /mc-los-key-canopy/.test(html) && /mc-los-key-bldg/.test(html), 'profile with clutter: summary line, layers and key');
    assert(html.indexOf('mc-los-clutter') < html.indexOf('mc-los-chart'), 'the summary sits above the chart');
    const loading = UI.profileHtml(Object.assign({ clutter: C.view('absent', an) }, o));
    assert(/Checking trees/.test(loading) && !/mc-los-key/.test(loading), 'while loading: the line, no key');
    const failedLeg = UI.profileHtml(Object.assign({}, o, { an: null, error: 'x', clutter: C.view('k', an) }));
    assert(!/mc-los-clutter/.test(failedLeg), 'a leg without terrain shows no clutter line');
    const ro = UI.readoutHtml(an, 10, 'A', c => String(c), C.readoutItems({ canopyM: canopy }, 10));
    assert(/trees <b>14 m<\/b>/.test(ro) && (ro.match(/mc-los-ri/g) || []).length === 5, 'readout gains the extra item');
    assert((UI.readoutHtml(an, 10, 'A', c => String(c)).match(/mc-los-ri/g) || []).length === 4, 'readout without extras is as before');
  }

  console.log('wiring');
  {
    const index = read('index.html');
    assert(index.indexOf('los-panel.js') < index.indexOf('clutter.js') && index.indexOf('clutter.js') < index.indexOf('route-los.js') && index.indexOf('clutter.js') < index.indexOf('planner.js'), 'clutter.js loads after los-panel.js and before its two users');
    assert(/window\.MC_CLUTTER_CFG = /.test(read('roles.js')), 'roles.js publishes the client config');
    for (const f of ['route-los.js', 'planner.js']) {
      const s = read(f);
      assert(/MeshClutter\.request\(|C\.request\(/.test(s) && /footText\(/.test(s) && /toggleOption\(\)/.test(s) && /subscribe\(/.test(s), f + ' asks for clutter, shows the switch and the attribution');
      assert(!/api\/clutter/.test(s), f + ' leaves the endpoint to clutter.js');
    }
    const css = read('route-los.css');
    const rules = css.split('}').filter(r => /mc-los-(canopy|bldg|clutter|key|toggle)/.test(r)).join('}');
    assert(rules.length > 0 && !/#[0-9a-fA-F]{3,8}\b|rgb\(/.test(rules), 'the new styles use theme variables only');
  }

  console.log('\n' + passed + ' passed, ' + failed + ' failed');
  process.exit(failed ? 1 : 0);
})().catch(e => { console.error(e); process.exit(1); });
