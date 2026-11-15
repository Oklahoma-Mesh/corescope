// E2E for the optional short links (public/short-link.js, config `shortLinks`).
//
// Runs against the standard fixture server, which has the feature off: the
// test turns it on in the browser by adding the flag to /api/config/client
// and answering POST /api/shortlinks itself. With SHORTLINKS_E2E_LIVE=1 it
// mocks nothing and expects a server started with shortLinks.enabled (and a
// Kutt, real or fake, behind it).
// Defaults to localhost:3000 — NEVER point at prod (AGENTS.md). CI sets BASE_URL.
const { chromium } = require('playwright');
const assert = require('assert');
const BASE = process.env.BASE_URL || 'http://localhost:3000';
const LIVE = process.env.SHORTLINKS_E2E_LIVE === '1';

let passed = 0, failed = 0;
async function test(name, fn) {
  try { await fn(); passed++; console.log('  ok   ' + name); }
  catch (e) { failed++; console.log('  FAIL ' + name + ': ' + e.message); }
}

// enable makes the page believe the server has short links on. It returns
// the routes the page asked to shorten and a switch to make the next
// answers fail.
async function enable(context) {
  const state = { routes: [], fail: null };
  if (LIVE) return state;
  await context.route('**/api/config/client', async (route) => {
    const res = await route.fetch();
    const cfg = await res.json();
    cfg.shortLinks = { enabled: true };
    await route.fulfill({ response: res, json: cfg });
  });
  await context.route('**/api/shortlinks', async (route) => {
    const body = JSON.parse(route.request().postData() || '{}');
    state.routes.push(body.route);
    if (state.fail) return route.fulfill(state.fail);
    await route.fulfill({ status: 200, json: { url: 'https://short.example/L' + state.routes.length, expiresAt: null } });
  });
  return state;
}

const SHORT_RE = LIVE ? /^https?:\/\/\S+$/ : /^https:\/\/short\.example\/L\d+$/;
const clipboard = (page) => page.evaluate(() => navigator.clipboard.readText());
const toast = (page) => page.evaluate(() => {
  const el = document.getElementById('csAuthToast');
  return el && el.classList.contains('visible') ? el.textContent : '';
});

(async () => {
  const browser = await chromium.launch({
    headless: true,
    executablePath: process.env.CHROMIUM_PATH || undefined,
    args: ['--no-sandbox', '--disable-gpu', '--disable-dev-shm-usage'],
  });
  console.log('short links E2E (' + (LIVE ? 'live server' : 'mocked endpoint') + ')');

  // ── Desktop, feature on ────────────────────────────────────────────────
  const desktop = await browser.newContext({ viewport: { width: 1280, height: 800 }, permissions: ['clipboard-read', 'clipboard-write'] });
  const state = await enable(desktop);
  const page = await desktop.newPage();

  await test('the Share control is in the top bar on a shareable page', async () => {
    await page.goto(BASE + '/#/nodes', { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('#shareLinkBtn', { state: 'visible', timeout: 15000 });
    assert.strictEqual(await page.isVisible('#shareLinkBtnPhone'), false, 'the phone button shows on desktop');
    const inNavRight = await page.evaluate(() => document.getElementById('shareLinkBtn').parentElement.classList.contains('nav-right'));
    assert(inNavRight, 'the desktop button is not in .nav-right');
    // The nav still fits in the viewport with the extra button.
    const overflow = await page.evaluate(() => {
      const r = document.querySelector('.top-nav .nav-right').getBoundingClientRect();
      const l = Array.from(document.querySelectorAll('.nav-links .nav-link')).filter((a) => a.offsetParent !== null).pop().getBoundingClientRect();
      return { right: r.right, vw: window.innerWidth, overlap: l.right > r.left };
    });
    assert(overflow.right <= overflow.vw + 1, '.nav-right runs out of the viewport: ' + JSON.stringify(overflow));
    assert(!overflow.overlap, 'the nav links run under .nav-right');
  });

  await test('Share copies a short link to the current view', async () => {
    await page.goto(BASE + '/#/analytics?tab=collisions', { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('#shareLinkBtn', { state: 'visible', timeout: 15000 });
    // The page may have added its own state to the hash (replaceState); the
    // link is to the view as it is now.
    await page.waitForLoadState('networkidle');
    const hash = await page.evaluate(() => location.hash);
    assert(hash.indexOf('#/analytics?tab=collisions') === 0, 'unexpected hash ' + hash);
    await page.click('#shareLinkBtn');
    await page.waitForFunction(() => /ph-check-circle/.test(document.getElementById('shareLinkBtn').innerHTML), null, { timeout: 10000 });
    const copied = await clipboard(page);
    assert(SHORT_RE.test(copied), 'clipboard holds ' + JSON.stringify(copied));
    assert.strictEqual(await toast(page), 'Short link copied: ' + copied);
    if (!LIVE) assert.strictEqual(state.routes[state.routes.length - 1], hash);
    // The button goes back to the share icon.
    await page.waitForFunction(() => /ph-share-network/.test(document.getElementById('shareLinkBtn').innerHTML), null, { timeout: 5000 });
    assert.strictEqual(await page.isDisabled('#shareLinkBtn'), false);
  });

  if (process.env.SHORTLINKS_E2E_SCREENSHOTS) {
    await page.screenshot({ path: process.env.SHORTLINKS_E2E_SCREENSHOTS + '/short-links-desktop.png' });
  }

  await test('Share hides on pages that are not shareable and comes back', async () => {
    await page.evaluate(() => { location.hash = '#/admin'; });
    await page.waitForSelector('#shareLinkBtn', { state: 'hidden', timeout: 5000 });
    await page.evaluate(() => { location.hash = '#/account/login'; });
    await page.waitForTimeout(200);
    assert.strictEqual(await page.isVisible('#shareLinkBtn'), false, 'shown on the login page');
    await page.evaluate(() => { location.hash = '#/map'; });
    await page.waitForSelector('#shareLinkBtn', { state: 'visible', timeout: 5000 });
  });

  await test('node detail: "Copy short URL" copies a short link to the full pubkey', async () => {
    const pk = await page.evaluate(async () => {
      const d = await (await fetch('/api/nodes?limit=1')).json();
      return d.nodes && d.nodes[0] && d.nodes[0].public_key;
    });
    assert(pk && pk.length === 64, 'no node in the fixture');
    await page.goto(BASE + '/#/nodes/' + pk, { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('#copyShortUrlBtn', { timeout: 15000 });
    await page.waitForFunction(() => document.getElementById('copyShortUrlBtn').title === 'Copy a short link to this node', null, { timeout: 5000 });
    await page.click('#copyShortUrlBtn');
    await page.waitForFunction(() => /Copied!/.test(document.getElementById('copyShortUrlBtn').textContent), null, { timeout: 10000 });
    const copied = await clipboard(page);
    assert(SHORT_RE.test(copied), 'clipboard holds ' + JSON.stringify(copied));
    if (!LIVE) assert.strictEqual(state.routes[state.routes.length - 1], '#/nodes/' + pk);
    await page.waitForFunction(() => /Copy short URL/.test(document.getElementById('copyShortUrlBtn').textContent), null, { timeout: 5000 });
  });

  await test('packet detail: "Copy short link" sits next to Copy Link and shortens the same route', async () => {
    const hash = await page.evaluate(async () => (await (await fetch('/api/packets?limit=1')).json()).packets?.[0]?.hash);
    assert(hash, 'no packet in the fixture');
    // A deep link: the detail pane may render before the config has loaded.
    await page.goto(BASE + '/#/packets/' + hash, { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('.copy-short-link-btn', { state: 'visible', timeout: 15000 });
    const order = await page.evaluate(() => {
      const long = document.querySelector('.copy-link-btn:not(.copy-short-link-btn)');
      return long.nextElementSibling === document.querySelector('.copy-short-link-btn');
    });
    assert(order, 'the short button is not right after Copy Link');
    await page.click('.copy-short-link-btn');
    await page.waitForFunction(() => /Copied!/.test(document.querySelector('.copy-short-link-btn').textContent), null, { timeout: 10000 });
    const copied = await clipboard(page);
    assert(SHORT_RE.test(copied), 'clipboard holds ' + JSON.stringify(copied));
    if (!LIVE) {
      const sent = state.routes[state.routes.length - 1];
      assert(sent.indexOf('#/packets/' + hash) === 0, 'shortened ' + sent);
      // The long button copies the same route with the origin in front.
      await page.click('.copy-link-btn:not(.copy-short-link-btn)');
      await page.waitForFunction(() => /Copied!/.test(document.querySelector('.copy-link-btn:not(.copy-short-link-btn)').textContent), null, { timeout: 5000 });
      assert.strictEqual(await clipboard(page), BASE + '/' + sent);
    }
  });

  if (!LIVE) {
    await test('a refused request shows why, and the button recovers', async () => {
      state.fail = { status: 429, headers: { 'Retry-After': '30' }, json: { error: 'too many attempts, try again later' } };
      await page.goto(BASE + '/#/observers', { waitUntil: 'domcontentloaded' });
      await page.waitForSelector('#shareLinkBtn', { state: 'visible', timeout: 15000 });
      await page.evaluate(() => navigator.clipboard.writeText('untouched'));
      await page.click('#shareLinkBtn');
      await page.waitForFunction(() => /ph-warning/.test(document.getElementById('shareLinkBtn').innerHTML), null, { timeout: 10000 });
      assert.strictEqual(await toast(page), 'Too many short links, try again in 30 s.');
      assert.strictEqual(await clipboard(page), 'untouched', 'something was copied');
      await page.waitForFunction(() => /ph-share-network/.test(document.getElementById('shareLinkBtn').innerHTML), null, { timeout: 6000 });
      state.fail = null;
      await page.click('#shareLinkBtn');
      await page.waitForFunction(() => /ph-check-circle/.test(document.getElementById('shareLinkBtn').innerHTML), null, { timeout: 10000 });
    });
  }
  await desktop.close();

  // ── Without clipboard permission: the link is shown instead ───────────
  if (!LIVE) {
    const denied = await browser.newContext({ viewport: { width: 1280, height: 800 } });
    await enable(denied);
    const dp = await denied.newPage();
    await test('when the browser refuses to copy, the link is shown to copy by hand', async () => {
      await dp.addInitScript(() => {
        const no = () => Promise.reject(new DOMException('denied', 'NotAllowedError'));
        Object.defineProperty(navigator, 'clipboard', { value: { write: no, writeText: no }, configurable: true });
        document.execCommand = () => false;
      });
      await dp.goto(BASE + '/#/live', { waitUntil: 'domcontentloaded' });
      await dp.waitForSelector('#shareLinkBtn', { state: 'visible', timeout: 15000 });
      await dp.click('#shareLinkBtn');
      await dp.waitForSelector('#shortLinkManual', { state: 'visible', timeout: 10000 });
      const shown = await dp.inputValue('#shortLinkManualUrl');
      assert(SHORT_RE.test(shown), 'the box shows ' + JSON.stringify(shown));
      const box = await dp.evaluate(() => {
        const r = document.getElementById('shortLinkManual').getBoundingClientRect();
        return { left: r.left, right: r.right, bottom: r.bottom, vw: window.innerWidth, vh: window.innerHeight };
      });
      assert(box.left >= 0 && box.right <= box.vw && box.bottom <= box.vh, 'the box is off screen: ' + JSON.stringify(box));
      assert(/ph-share-network/.test(await dp.innerHTML('#shareLinkBtn')), 'the button claims a result');
      await dp.click('.short-link-manual-close');
      await dp.waitForSelector('#shortLinkManual', { state: 'hidden', timeout: 5000 });
    });
    await denied.close();
  }

  // ── Phone width ────────────────────────────────────────────────────────
  const phone = await browser.newContext({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true, permissions: ['clipboard-read', 'clipboard-write'] });
  const phoneState = await enable(phone);
  const pp = await phone.newPage();
  await test('phone width: the Share control stays reachable in the top bar', async () => {
    await pp.goto(BASE + '/#/map', { waitUntil: 'domcontentloaded' });
    await pp.waitForSelector('#shareLinkBtnPhone', { state: 'visible', timeout: 15000 });
    assert.strictEqual(await pp.isVisible('#shareLinkBtn'), false, 'the desktop button shows on a phone');
    const m = await pp.evaluate(() => {
      const b = document.getElementById('shareLinkBtnPhone').getBoundingClientRect();
      const nav = document.querySelector('.top-nav').getBoundingClientRect();
      const brand = document.querySelector('.nav-brand').getBoundingClientRect();
      return { left: b.left, right: b.right, top: b.top, bottom: b.bottom, w: b.width, h: b.height, vw: window.innerWidth,
        navTop: nav.top, navBottom: nav.bottom, brandRight: brand.right, scrollW: document.documentElement.scrollWidth };
    });
    assert(m.left >= 0 && m.right <= m.vw, 'the button is cut off: ' + JSON.stringify(m));
    assert(m.top >= m.navTop && m.bottom <= m.navBottom + 0.5, 'the button does not fit the top bar: ' + JSON.stringify(m));
    assert(m.w >= 44 && m.h >= 44, 'touch target ' + m.w + 'x' + m.h);
    assert(m.left >= m.brandRight, 'the button covers the brand: ' + JSON.stringify(m));
    assert(m.scrollW <= m.vw, 'the page scrolls sideways: ' + JSON.stringify(m));
    await pp.click('#shareLinkBtnPhone');
    await pp.waitForFunction(() => /ph-check-circle/.test(document.getElementById('shareLinkBtnPhone').innerHTML), null, { timeout: 10000 });
    assert(SHORT_RE.test(await clipboard(pp)));
    if (!LIVE) assert(/^#\/map/.test(phoneState.routes[0]), 'shortened ' + phoneState.routes[0]);
    await pp.evaluate(() => { location.hash = '#/admin'; });
    await pp.waitForSelector('#shareLinkBtnPhone', { state: 'hidden', timeout: 5000 });
  });
  if (process.env.SHORTLINKS_E2E_SCREENSHOTS) {
    await pp.evaluate(() => { location.hash = '#/nodes'; });
    await pp.waitForSelector('#shareLinkBtnPhone', { state: 'visible', timeout: 5000 });
    await pp.screenshot({ path: process.env.SHORTLINKS_E2E_SCREENSHOTS + '/short-links-phone.png' });
  }
  await phone.close();

  // ── Feature off (the fixture server's own answer) ─────────────────────
  if (!LIVE) {
    const off = await browser.newContext({ viewport: { width: 1280, height: 800 } });
    const op = await off.newPage();
    let asked = 0;
    await off.route('**/api/shortlinks', (route) => { asked++; route.abort(); });
    await test('off: no Share control, no short button, the node button keeps the prefix URL', async () => {
      const hash = await (async () => {
        await op.goto(BASE + '/#/packets', { waitUntil: 'domcontentloaded' });
        return op.evaluate(async () => (await (await fetch('/api/packets?limit=1')).json()).packets?.[0]?.hash);
      })();
      await op.goto(BASE + '/#/packets/' + hash, { waitUntil: 'domcontentloaded' });
      await op.waitForSelector('.copy-link-btn', { timeout: 15000 });
      await op.evaluate(() => window.MeshConfigReady);
      await op.waitForTimeout(300);
      assert.strictEqual(await op.evaluate(() => window.ShortLink.enabled()), false);
      assert.strictEqual(await op.$('#shareLinkBtn'), null, 'Share control present');
      assert.strictEqual(await op.$('#shareLinkBtnPhone'), null, 'phone Share control present');
      assert.strictEqual(await op.isVisible('.copy-short-link-btn'), false, 'short button visible');

      const pk = await op.evaluate(async () => (await (await fetch('/api/nodes?limit=1')).json()).nodes[0].public_key);
      await op.goto(BASE + '/#/nodes/' + pk, { waitUntil: 'domcontentloaded' });
      await op.waitForSelector('#copyShortUrlBtn', { timeout: 15000 });
      const copiedText = await op.evaluate(() => new Promise((resolve) => {
        window.copyToClipboard = (text, ok) => { resolve(text); if (ok) ok(); };
        document.getElementById('copyShortUrlBtn').click();
      }));
      assert.strictEqual(copiedText, BASE + '/#/nodes/' + pk.slice(0, 8));
      assert.strictEqual(asked, 0, 'POST /api/shortlinks was called with the feature off');
    });
    await off.close();
  }

  await browser.close();
  console.log('\n  ' + passed + ' passed, ' + failed + ' failed');
  process.exit(failed > 0 ? 1 : 0);
})().catch((e) => { console.error(e); process.exit(1); });
