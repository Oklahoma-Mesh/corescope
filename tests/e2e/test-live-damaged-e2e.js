/**
 * E2E: packets damaged in transit on the live page.
 *   1. The "Damaged" toggle exists and defaults OFF.
 *   2. A damaged packet still gets a feed item, marked "damaged · off map";
 *      an intact one has no mark.
 *   3. Turning the toggle ON relabels the mark and puts ?damaged=1 in the URL;
 *      OFF removes it.
 *   4. ?damaged=1 in the URL turns the toggle on for that load.
 *
 * That a held-back packet draws nothing is covered by
 * tests/unit/test-packet-damage.js (damageKeepsOffMap and its call site).
 *
 * Usage: BASE_URL=http://localhost:13581 node test-live-damaged-e2e.js
 */
'use strict';
const { chromium } = require('playwright');

const BASE = process.env.BASE_URL || 'http://localhost:13581';
let passed = 0, failed = 0;
async function step(name, fn) {
  try { await fn(); passed++; console.log('  ✓ ' + name); }
  catch (e) { failed++; console.error('  ✗ ' + name + ': ' + e.message); }
}
function assert(c, m) { if (!c) throw new Error(m || 'assertion failed'); }

function makePkt(hash, damage) {
  return {
    id: Math.floor(Math.random() * 1e9),
    hash: hash,
    raw_hex: '1540',
    route_type: 1,
    path_json: '[]',
    observer_id: 'dmg-e2e-obs',
    observer_name: 'dmg-e2e',
    timestamp: new Date().toISOString(),
    snr: 5, rssi: -90,
    decoded: {
      header: { payloadTypeName: 'GRP_TXT' },
      payload: Object.assign({ type: 'GRP_TXT' }, damage || {}),
      path: { hops: [] },
    },
  };
}

function badgeText(page, hash) {
  return page.evaluate((h) => {
    const row = document.querySelector('.live-feed-item[data-hash="' + h + '"]');
    if (!row) return null;
    const b = row.querySelector('.badge-damaged');
    return b ? b.textContent.trim() : '';
  }, hash);
}

function setToggle(page, on) {
  return page.evaluate((v) => {
    const cb = document.getElementById('liveDamagedToggle');
    cb.checked = v;
    cb.dispatchEvent(new Event('change', { bubbles: true }));
  }, on);
}

(async () => {
  const browser = await chromium.launch({
    headless: true,
    executablePath: process.env.CHROMIUM_PATH || undefined,
    args: ['--no-sandbox', '--disable-gpu', '--disable-dev-shm-usage'],
  });
  const ctx = await browser.newContext({ viewport: { width: 1400, height: 900 } });
  const page = await ctx.newPage();
  page.setDefaultTimeout(15000);
  page.on('pageerror', (e) => console.error('[pageerror]', e.message));

  console.log('\n=== live damaged-packets E2E against ' + BASE + ' ===');

  await step('toggle exists and defaults OFF', async () => {
    await page.addInitScript(() => {
      try { localStorage.removeItem('live-show-damaged'); } catch (e) {}
    });
    await page.goto(BASE + '/#/live', { waitUntil: 'domcontentloaded' });
    await page.waitForFunction(() => !!window._liveBufferPacket, { timeout: 15000 });
    assert(await page.$('#liveDamagedToggle'), '#liveDamagedToggle must exist in the live controls');
    const checked = await page.evaluate(() => document.getElementById('liveDamagedToggle').checked);
    assert(checked === false, 'damaged toggle must default OFF');
  });

  const stamp = Date.now().toString(16);
  const lengthHash = 'dmg-length-' + stamp, tailHash = 'dmg-tail-' + stamp, okHash = 'dmg-ok-' + stamp;

  await step('damaged packets are listed in the feed and marked as kept off the map', async () => {
    await page.evaluate((a) => {
      window._liveBufferPacket(a.length);
      window._liveBufferPacket(a.tail);
      window._liveBufferPacket(a.ok);
    }, {
      length: makePkt(lengthHash, { damaged: 'length' }),
      tail: makePkt(tailHash, { damaged: 'tail', damagedOf: '916637052777b950' }),
      ok: makePkt(okHash),
    });
    await page.waitForFunction((h) => !!document.querySelector('.live-feed-item[data-hash="' + h + '"]'),
      okHash, { timeout: 5000 }).catch(() => {});
    assert(await badgeText(page, lengthHash) === 'damaged · off map', 'length-damaged row: got ' + JSON.stringify(await badgeText(page, lengthHash)));
    assert(await badgeText(page, tailHash) === 'damaged · off map', 'tail-damaged row: got ' + JSON.stringify(await badgeText(page, tailHash)));
    assert(await badgeText(page, okHash) === '', 'intact row must have no damage mark: got ' + JSON.stringify(await badgeText(page, okHash)));
  });

  await step('toggle ON: mark says "damaged", URL carries damaged=1', async () => {
    await setToggle(page, true);
    await page.waitForFunction((h) => {
      const b = document.querySelector('.live-feed-item[data-hash="' + h + '"] .badge-damaged');
      return b && b.textContent.trim() === 'damaged';
    }, lengthHash, { timeout: 5000 }).catch(() => {});
    assert(await badgeText(page, lengthHash) === 'damaged', 'row should be relabelled: got ' + JSON.stringify(await badgeText(page, lengthHash)));
    assert(/[?&]damaged=1/.test(await page.evaluate(() => location.hash)), 'URL should carry damaged=1: ' + await page.evaluate(() => location.hash));
  });

  await step('toggle OFF: URL parameter removed', async () => {
    await setToggle(page, false);
    assert(!/damaged=/.test(await page.evaluate(() => location.hash)), 'URL should drop the parameter');
    assert(await page.evaluate(() => localStorage.getItem('live-show-damaged')) === 'false', 'setting should be saved');
  });

  await step('?damaged=1 turns the toggle on for that load', async () => {
    const linkCtx = await browser.newContext({ viewport: { width: 1400, height: 900 } });
    const linkPage = await linkCtx.newPage();
    linkPage.setDefaultTimeout(15000);
    await linkPage.goto(BASE + '/#/live?damaged=1', { waitUntil: 'domcontentloaded' });
    await linkPage.waitForFunction(() => !!document.getElementById('liveDamagedToggle'), { timeout: 15000 });
    const checked = await linkPage.evaluate(() => document.getElementById('liveDamagedToggle').checked);
    await linkCtx.close();
    assert(checked === true, 'toggle should be checked from the URL');
  });

  await browser.close();
  console.log('\n' + passed + ' passed, ' + failed + ' failed');
  process.exit(failed ? 1 : 0);
})();
