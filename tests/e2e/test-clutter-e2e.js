/**
 * E2E: tree canopy and buildings on the route line-of-sight profile.
 *
 * The fixture server enables neither LOS nor clutter, so the test stubs:
 *   GET /api/config/client          → real JSON plus `los` and `clutter`
 *   GET /api/elevation/profile?pts= → two flat legs
 *   GET /api/clutter/profile?pts=   → 202 (data loading) once, then one leg
 *                                     with trees and a building in the line
 * A negative case stubs the config with `los` only (no switch, no request).
 *
 * Usage: BASE_URL=http://localhost:13581 node test-clutter-e2e.js
 */
'use strict';
const { chromium } = require('playwright');

const BASE = process.env.BASE_URL || 'http://localhost:13581';

// PB Rep 2 -> Ocean St.Repeater -> Summit Store Repeater
const HOPS = [
  '12c2180e9bc4d78796a105f4dd63d261bf16f909222abe53904210c0c3ef1669',
  '3f7fbf7c4136e9cc274a3aa6939feda206e358983ef74c72ce7c55dfdc0681ba',
  '4ca3dcec6fdfe37fee1215f4e3ac36ec4af75ec3c81572d6568e8fdac96fe367',
];
const LOS_CFG = { frequencyMhz: 910.525, antennaHeightM: 5, kFactor: 1.3333, maxPoints: 16, maxLegKm: 300 };
const CLUTTER_CFG = {
  canopy: true, buildings: true, maxPoints: 16, maxLegKm: 100, buildingsMaxKm: 30,
  foliageDbPerM: 0.17, foliageMaxDb: 26.5,
  attribution: ['Tree canopy height: TEST CANOPY', 'Building footprints and heights: TEST BUILDINGS'],
};
const N = 100;

let passed = 0, failed = 0;
async function step(name, fn) {
  try { await fn(); passed++; console.log('  ✓ ' + name); }
  catch (e) { failed++; console.error('  ✗ ' + name + ': ' + e.message); }
}
function assert(c, m) { if (!c) throw new Error(m || 'assertion failed'); }

const flat = () => Array.from({ length: N }, () => 10);
// 5 m antennas over flat ground (terrain verdict: marginal, the Fresnel
// zone grazes the ground): 14 m trees on samples 20–29, a 12 m
// building on 60–61, a 3 m one (below the line) on 80.
function canopy() { const a = Array.from({ length: N }, () => 0); for (let i = 20; i < 30; i++) a[i] = 14; return a; }
function buildings() { const a = Array.from({ length: N }, () => 0); a[60] = 12; a[61] = 12; a[80] = 3; return a; }

async function stubConfig(page, extra) {
  await page.route('**/api/config/client', async (route) => {
    const resp = await route.fetch();
    const json = await resp.json();
    await route.fulfill({ response: resp, contentType: 'application/json', body: JSON.stringify(Object.assign({}, json, extra)) });
  });
}

async function stubElevation(page) {
  await page.route('**/api/elevation/profile*', (route) => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ source: 'SRTM', legs: [{ distance_km: 9.9, elev_m: flat() }, { distance_km: 20.1, elev_m: flat() }] }),
  }));
}

async function stubClutter(page) {
  const rec = { polls: 0, count: 0, pts: [] };
  await page.route('**/api/clutter/profile*', async (route) => {
    const pts = new URL(route.request().url()).searchParams.get('pts');
    rec.pts.push(pts);
    if (rec.polls === 0) {
      rec.polls++;
      await route.fulfill({
        status: 202, contentType: 'application/json', headers: { 'Retry-After': '1', 'Cache-Control': 'no-store' },
        body: JSON.stringify({ state: 'loading_terrain', progress: 0.5, retry_after_s: 1 }),
      });
      return;
    }
    rec.count++;
    await route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ legs: [{ distance_km: 9.9, canopy_m: canopy(), building_m: buildings() }] }),
    });
  });
  return rec;
}

async function seedHops(page) {
  await page.addInitScript((hops) => {
    try { sessionStorage.setItem('map-route-hops', JSON.stringify({ hops })); } catch (e) { /* ignore */ }
  }, HOPS);
}

async function openRoute(page, query) {
  await page.goto(BASE + '/#/map?route=1' + (query || ''), { waitUntil: 'domcontentloaded' });
  await page.reload({ waitUntil: 'domcontentloaded' });
  await page.waitForSelector('li.mc-rt-row', { timeout: 15000 });
}

const hash = (page) => page.evaluate(() => location.hash);

(async () => {
  const browser = await chromium.launch({
    headless: true,
    executablePath: process.env.CHROMIUM_PATH || undefined,
    args: ['--no-sandbox', '--disable-gpu', '--disable-dev-shm-usage'],
  });
  const ctx = await browser.newContext({ viewport: { width: 1400, height: 900 } });
  console.log(`\n=== clutter E2E against ${BASE} ===`);

  const coords = [];
  for (const pk of HOPS) {
    const j = await (await ctx.request.get(BASE + '/api/nodes/' + pk)).json();
    const n = j.node || j;
    coords.push([n.lat, n.lon]);
  }

  // ── clutter on ──
  const page = await ctx.newPage();
  page.setDefaultTimeout(10000);
  const errors = [];
  page.on('pageerror', (e) => errors.push(e));
  await seedHops(page);
  await stubConfig(page, { los: LOS_CFG, clutter: CLUTTER_CFG });
  await stubElevation(page);
  const rec = await stubClutter(page);

  await openRoute(page);
  await page.waitForSelector('button.mc-los-chip.mc-los-tone-warn', { timeout: 15000 });

  await step('nothing is asked for until a profile is opened', async () => {
    await page.waitForTimeout(300);
    assert(rec.pts.length === 0, 'clutter requests before opening: ' + rec.pts.length);
  });

  await step('opening a leg shows "checking", re-polls the 202 and then draws trees and buildings', async () => {
    await page.locator('li.mc-rt-row').nth(1).locator('button.mc-los-chip').click();
    await page.waitForSelector('.mc-los-panel svg.mc-los-svg');
    const first = await page.locator('.mc-los-panel .mc-los-clutter').textContent();
    assert(/Checking trees and buildings/.test(first), 'first line: ' + first);
    await page.waitForSelector('.mc-los-panel path.mc-los-canopy', { state: 'attached', timeout: 8000 });
    assert(await page.locator('.mc-los-panel path.mc-los-bldg').count() === 1, 'building layer missing');
    assert(rec.polls === 1 && rec.count === 1 && rec.pts[0] === rec.pts[1], 'requests: ' + JSON.stringify(rec));
  });

  await step('the request carries the leg\'s two points, unrounded', async () => {
    const nums = rec.pts[0].split(',').map(Number);
    const want = coords.slice(0, 2).flat();
    assert(nums.length === 4, 'expected 4 numbers: ' + rec.pts[0]);
    nums.forEach((v, i) => assert(v === want[i], `pts[${i}]=${v} != node value ${want[i]}`));
  });

  await step('the summary names the trees, their loss and the building; the verdict stays', async () => {
    const line = await page.locator('.mc-los-panel .mc-los-clutter').textContent();
    assert(/About 1\.00 km of the path through trees \(roughly 26 dB extra loss\)/.test(line), 'trees: ' + line);
    assert(/1 building in the line/.test(line), 'buildings: ' + line);
    const pill = await page.locator('.mc-los-panel .mc-los-pill').textContent();
    assert(/Marginal/.test(pill), 'terrain verdict changed: ' + pill);
    const chip = await page.locator('li.mc-rt-row').nth(1).locator('button.mc-los-chip').textContent();
    assert(/LOS marginal/.test(chip), 'chip changed: ' + chip);
  });

  await step('key and attribution are shown', async () => {
    const key = await page.locator('.mc-los-panel .mc-los-key').textContent();
    assert(/Tree canopy/.test(key) && /Buildings/.test(key), 'key: ' + key);
    const foot = await page.locator('.mc-los-panel .mc-los-foot').textContent();
    assert(/TEST CANOPY/.test(foot) && /TEST BUILDINGS/.test(foot) && !/not modelled/.test(foot), 'footer: ' + foot);
  });

  await step('the layers are visible and drawn in theme colours', async () => {
    const info = await page.evaluate(() => {
      const c = document.querySelector('.mc-los-panel path.mc-los-canopy');
      const b = document.querySelector('.mc-los-panel path.mc-los-bldg');
      const cb = c.getBoundingClientRect(), bb = b.getBoundingClientRect();
      return { cw: cb.width, ch: cb.height, bw: bb.width, bh: bb.height, cf: getComputedStyle(c).fill, bf: getComputedStyle(b).fill };
    });
    assert(info.cw > 20 && info.ch > 5 && info.bw > 2 && info.bh > 5, 'sizes: ' + JSON.stringify(info));
    assert(info.cf !== info.bf && /rgb/.test(info.cf), 'fills: ' + JSON.stringify(info));
  });

  await step('the readout names the trees under the pointer', async () => {
    const box = await page.locator('.mc-los-hit').boundingBox();
    await page.mouse.move(box.x + box.width * 0.25, box.y + box.height / 2);
    await page.waitForFunction(() => /trees/.test(document.querySelector('.mc-los-readout').textContent));
    const ro = await page.locator('.mc-los-readout').textContent();
    assert(/trees 14 m/.test(ro), 'readout: ' + ro);
    await page.mouse.move(box.x + box.width * 0.5, box.y + box.height / 2);
    await page.waitForFunction(() => !/trees/.test(document.querySelector('.mc-los-readout').textContent));
  });

  await step('stepping to the next leg asks for that leg only', async () => {
    const before = rec.pts.length;
    await page.locator('.mc-los-next').click();
    await page.waitForFunction(() => /los=2/.test(location.hash));
    await page.waitForSelector('.mc-los-panel path.mc-los-canopy', { state: 'attached' });
    assert(rec.pts.length === before + 1, 'requests: ' + (rec.pts.length - before));
    const nums = rec.pts[rec.pts.length - 1].split(',').map(Number);
    assert(nums[0] === coords[1][0] && nums[2] === coords[2][0], 'second leg pts: ' + rec.pts[rec.pts.length - 1]);
    await page.locator('.mc-los-prev').click();
    await page.waitForFunction(() => /los=1/.test(location.hash));
    await page.waitForTimeout(200);
    assert(rec.pts.length === before + 1, 'a leg already fetched was asked for again');
  });

  await step('the switch turns the layers off, into the link, without a request', async () => {
    const before = rec.pts.length;
    const sw = page.locator('.mc-los-panel .mc-los-toggle input');
    assert(await sw.isChecked(), 'switch should start on');
    await sw.uncheck();
    await page.waitForFunction(() => !document.querySelector('.mc-los-panel path.mc-los-canopy'));
    assert(await page.locator('.mc-los-panel .mc-los-clutter').count() === 0, 'summary still shown');
    assert(await page.locator('.mc-los-panel .mc-los-key').count() === 0, 'key still shown');
    const foot = await page.locator('.mc-los-panel .mc-los-foot').textContent();
    assert(/not modelled/.test(foot), 'footer: ' + foot);
    const h = await hash(page);
    assert(/clutter=0/.test(h) && /los=1/.test(h) && /route=1/.test(h), 'hash: ' + h);
    assert(rec.pts.length === before, 'a request went out');
  });

  await step('a link with clutter=0 opens with the layers off and fetches nothing', async () => {
    const before = rec.pts.length;
    await page.goto(BASE + '/#/map?route=1&los=1&clutter=0', { waitUntil: 'domcontentloaded' });
    await page.reload({ waitUntil: 'domcontentloaded' });
    await page.waitForSelector('.mc-los-panel svg.mc-los-svg', { timeout: 15000 });
    await page.waitForTimeout(400);
    assert(!(await page.locator('.mc-los-panel .mc-los-toggle input').isChecked()), 'switch should be off');
    assert(await page.locator('.mc-los-panel path.mc-los-canopy').count() === 0, 'layers drawn');
    assert(rec.pts.length === before, 'requests: ' + (rec.pts.length - before));
  });

  await step('switching back on fetches, draws and cleans the link', async () => {
    await page.locator('.mc-los-panel .mc-los-toggle input').check();
    await page.waitForSelector('.mc-los-panel path.mc-los-canopy', { state: 'attached', timeout: 8000 });
    const h = await hash(page);
    assert(!/clutter=/.test(h) && /los=1/.test(h), 'hash: ' + h);
  });

  await step('no pageerror', async () => {
    errors.forEach(e => console.log('    [pageerror]', e.message));
    assert(errors.length === 0, errors.map(e => e.message).join('; '));
  });
  await page.close();

  // ── clutter off on the server (config has los only) ──
  const off = await ctx.newPage();
  off.setDefaultTimeout(10000);
  const offErrors = [];
  off.on('pageerror', (e) => offErrors.push(e));
  await seedHops(off);
  await stubConfig(off, { los: LOS_CFG });
  await stubElevation(off);
  const offRec = await stubClutter(off);

  await step('server without clutter: the profile is as before, no switch, no request', async () => {
    await openRoute(off);
    await off.waitForSelector('button.mc-los-chip.mc-los-tone-warn', { timeout: 15000 });
    await off.locator('li.mc-rt-row').nth(1).locator('button.mc-los-chip').click();
    await off.waitForSelector('.mc-los-panel svg.mc-los-svg');
    await off.waitForTimeout(400);
    assert(await off.locator('.mc-los-panel .mc-los-toggle').count() === 0, 'switch shown');
    assert(await off.locator('.mc-los-panel .mc-los-clutter').count() === 0, 'summary shown');
    const foot = await off.locator('.mc-los-panel .mc-los-foot').textContent();
    assert(/trees and buildings are not modelled/.test(foot), 'footer: ' + foot);
    assert(offRec.pts.length === 0, 'clutter requests: ' + offRec.pts.length);
    assert(offErrors.length === 0, offErrors.map(e => e.message).join('; '));
  });

  await browser.close();
  console.log(`\n${passed} passed, ${failed} failed`);
  process.exit(failed ? 1 : 0);
})().catch((e) => { console.error(e); process.exit(1); });
