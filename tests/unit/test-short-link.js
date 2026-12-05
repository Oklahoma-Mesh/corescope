/* Unit tests for public/short-link.js (optional short links, config
 * `shortLinks`), loaded from disk into a vm sandbox with a stand-in DOM
 * (pattern of test-notifications-ui.js). */
'use strict';
const vm = require('vm');
const fs = require('fs');
const path = require('path');
const assert = require('assert');

const ROOT = path.resolve(__dirname, '..', '..');
let passed = 0, failed = 0;
let chain = Promise.resolve();
function test(name, fn) {
  chain = chain.then(fn).then(
    () => { passed++; console.log('  ok   ' + name); },
    (e) => { failed++; console.log('  FAIL ' + name + ': ' + (e && e.stack || e)); });
}
const src = (f) => fs.readFileSync(path.join(ROOT, f), 'utf8');
const tick = () => new Promise((r) => setImmediate(r));
// Objects made inside the vm have another realm's prototypes.
const plain = (v) => JSON.parse(JSON.stringify(v));
async function until(cond, what) {
  for (let i = 0; i < 200 && !cond(); i++) await tick();
  assert(cond(), 'timed out waiting for ' + what);
}
const SHORT = 'https://okme.example/AbC123';
const PK = 'ab'.repeat(32);

// makeEl is a stand-in DOM node with just what short-link.js touches.
function makeEl(doc, tag) {
  const el = { tagName: tag, id: '', className: '', innerHTML: '', textContent: '', value: '', hidden: false, disabled: false,
    attrs: {}, children: [], handlers: {}, focused: 0, selected: 0, parent: null };
  const classes = () => el.className.split(/\s+/).filter(Boolean);
  el.classList = {
    add(...c) { el.className = Array.from(new Set(classes().concat(c))).join(' '); },
    remove(...c) { el.className = classes().filter((x) => c.indexOf(x) === -1).join(' '); },
    contains(c) { return classes().indexOf(c) !== -1; },
  };
  el.setAttribute = (n, v) => { el.attrs[n] = String(v); };
  el.getAttribute = (n) => (n in el.attrs ? el.attrs[n] : null);
  el.removeAttribute = (n) => { delete el.attrs[n]; };
  el.addEventListener = (t, fn) => { el.handlers[t] = fn; };
  el.appendChild = (c) => { c.parent = el; el.children.push(c); return c; };
  el.insertBefore = (c, ref) => {
    const i = ref ? el.children.indexOf(ref) : -1;
    c.parent = el;
    if (i === -1) el.children.push(c); else el.children.splice(i, 0, c);
    return c;
  };
  el.querySelector = (sel) => doc.find((e) => e !== el && within(e, el) && matches(e, sel));
  el.focus = () => { el.focused++; };
  el.select = () => { el.selected++; };
  return el;
}
function within(e, root) { for (let p = e.parent; p; p = p.parent) if (p === root) return true; return false; }
function matches(e, sel) { return sel[0] === '.' ? e.classList.contains(sel.slice(1)) : e.id === sel.slice(1); }

/* load runs short-link.js in a fresh sandbox.
 *   flag:      window.MC_SHORT_LINKS after the config loaded (default true)
 *   configFails: the config request fails, the flag is never set
 *   hash:      location.hash
 *   fetch:     (url, init) -> {status, body, headers} | throws
 *   clipboard: 'item' (ClipboardItem + clipboard.write), 'item-denied'
 *              (write rejects), 'item-throws' (constructor refuses promises),
 *              or 'none'
 *   legacy:    what window.copyToClipboard reports (default true = copied)
 */
function load(opts) {
  opts = opts || {};
  const all = [];
  const doc = {
    find: (pred) => all.find(pred) || null,
    createElement(tag) { const el = makeEl(doc, tag); all.push(el); return el; },
    getElementById(id) { return doc.find((e) => e.id === id && (e === doc.body || within(e, doc.body))); },
    querySelector(sel) { return doc.find((e) => matches(e, sel) && within(e, doc.body)); },
  };
  doc.body = doc.createElement('body');
  const nav = doc.body.appendChild(doc.createElement('nav')); nav.className = 'top-nav';
  const left = nav.appendChild(doc.createElement('div')); left.className = 'nav-left';
  const right = nav.appendChild(doc.createElement('div')); right.className = 'nav-right';
  for (const id of ['favToggle', 'searchToggle', 'customizeToggle', 'hamburger']) {
    right.appendChild(doc.createElement('button')).id = id;
  }

  const calls = { fetch: [], write: [], legacy: [], notify: [], events: [] };
  const timers = [];
  const listeners = {};
  const ctx = {
    console, Blob,
    document: doc,
    location: { hash: opts.hash === undefined ? '#/map?lat=35.4&lon=-97.5&zoom=9' : opts.hash, origin: 'https://corescope.example.org' },
    navigator: {},
    setTimeout(fn, ms) { timers.push({ fn, ms }); return timers.length; },
    Event: function Event(type) { this.type = type; },
    addEventListener(t, fn) { (listeners[t] = listeners[t] || []).push(fn); },
    dispatchEvent(e) { calls.events.push(e.type); (listeners[e.type] || []).forEach((fn) => fn(e)); },
    CSAuth: { notify(msg) { calls.notify.push(msg); } },
    copyToClipboard(text, ok, fail) {
      calls.legacy.push(text);
      if (opts.legacy === false) fail(); else ok();
    },
    fetch(url, init) {
      calls.fetch.push({ url, init });
      return Promise.resolve().then(() => {
        const r = (opts.fetch || (() => ({ status: 200, body: { url: SHORT, expiresAt: null } })))(url, init);
        const headers = r.headers || {};
        return { ok: r.status >= 200 && r.status < 300, status: r.status,
          headers: { get: (n) => (n in headers ? headers[n] : null) },
          json: () => (r.body === undefined ? Promise.reject(new Error('not JSON')) : Promise.resolve(r.body)) };
      });
    },
  };
  const clip = opts.clipboard || 'item';
  if (clip !== 'none') {
    ctx.ClipboardItem = function ClipboardItem(data) {
      if (clip === 'item-throws') throw new TypeError('ClipboardItem data must be a Blob');
      this.data = data;
    };
    ctx.navigator.clipboard = {
      write(items) {
        calls.write.push(items);
        const text = Promise.resolve(items[0].data['text/plain']).then((b) => b.text());
        return clip === 'item-denied'
          ? text.then(() => { throw new Error('NotAllowedError'); })
          : text.then((t) => { calls.written = t; });
      },
    };
  }
  ctx.window = ctx;
  ctx.MeshConfigReady = opts.configFails ? Promise.reject(new Error('offline'))
    : Promise.resolve().then(() => { ctx.MC_SHORT_LINKS = opts.flag === undefined ? true : opts.flag; });
  // CSApi (api-base.js) is the only code that builds API URLs; load it first.
  vm.runInNewContext(src('public/deployment.js'), ctx, { filename: 'deployment.js' });
  vm.runInNewContext(src('public/api-base.js'), ctx, { filename: 'api-base.js' });
  vm.runInNewContext(src('public/short-link.js'), ctx, { filename: 'short-link.js' });
  const button = (html, compact) => {
    const b = doc.body.appendChild(doc.createElement('button'));
    b.innerHTML = html || 'Copy short link';
    b.setAttribute('title', 'original title');
    if (compact) b.setAttribute('data-short-link-compact', '');
    return b;
  };
  return { ctx, doc, nav, right, calls, timers, listeners, SL: ctx.ShortLink, button,
    runTimers() { timers.splice(0).forEach((t) => t.fn()); },
    settled: () => ctx.ShortLink.ready().then(tick) };
}

console.log('short-link.js');

// ── The route allowlist ───────────────────────────────────────────────────
test('PAGES is the server allowlist (cmd/server/shortlinks.go shortLinkPages)', () => {
  const go = src('cmd/server/shortlinks.go');
  const block = /var shortLinkPages = map\[string\]bool\{([\s\S]*?)\n\}/.exec(go);
  assert(block, 'shortLinkPages not found in shortlinks.go');
  const server = Array.from(block[1].matchAll(/"([^"]+)":\s*true/g), (m) => m[1]).sort();
  assert(server.length >= 13, 'parsed only ' + server.length + ' server pages');
  assert.deepStrictEqual(Array.from(load().SL.PAGES).sort(), server);
});

test('PAGES has the public views and none of the account, admin or login routes', () => {
  const pages = Array.from(load().SL.PAGES);
  for (const p of ['nodes', 'packets', 'packet', 'map', 'channels', 'observers', 'analytics', 'live', 'tools', 'traces', 'compare', 'scope-audit', 'home']) {
    assert(pages.indexOf(p) !== -1, p + ' is missing');
  }
  for (const p of ['account', 'admin', 'login', 'register', 'auth']) {
    assert(pages.indexOf(p) === -1, p + ' must not be shareable');
  }
  // Every other page the router knows is covered by a first path segment
  // in the list (packet-detail is #/packet/..., node-analytics #/nodes/...).
  const special = { 'tools-landing': 'tools', 'packet-detail': 'packet', 'node-analytics': 'nodes', 'node-reach': 'nodes',
    'observer-detail': 'observers', 'path-inspector': 'tools', planner: 'tools', 'region-def': 'tools' };
  const registered = new Set();
  for (const f of fs.readdirSync(path.join(ROOT, 'public')).filter((f) => f.endsWith('.js'))) {
    for (const m of src('public/' + f).matchAll(/registerPage\('([a-z-]+)'/g)) registered.add(m[1]);
  }
  assert(registered.size >= 15, 'found only ' + registered.size + ' registered pages');
  for (const name of registered) {
    if (name === 'account' || name === 'admin') continue;
    const seg = special[name] || name;
    assert(pages.indexOf(seg) !== -1, 'registered page ' + name + ' is neither shareable nor excluded on purpose');
  }
});

test('shareable() accepts this site\'s shareable routes', () => {
  const { SL } = load();
  for (const r of ['#/nodes', '#/nodes/' + PK, '#/nodes/' + PK + '/analytics', '#/nodes/' + PK + '?section=node-neighbors',
    '#/packets/9f3a2b1c?obs=42', '#/packets?filter=type%3D%3DADVERT', '#/packet/123', '#/map?lat=35.4&lon=-97.5&zoom=9',
    '#/channels/%23oklahoma', '#/observers/ABCDEF', '#/analytics?tab=collisions', '#/live', '#/tools/trace/9f3a2b1c',
    '#/traces/9f3a2b1c', '#/compare?a=AA&b=BB', '#/scope-audit', '#/home', '#/nodes/' + 'a'.repeat(1024 - 8)]) {
    assert.strictEqual(SL.shareable(r), true, r);
  }
});

test('shareable() refuses everything else', () => {
  const { SL } = load();
  for (const r of ['', '#/', '#', '/nodes/abc', '#nodes/abc', 'https://evil.example/#/nodes/abc', '//evil.example/#/nodes',
    '#/https://evil.example/', '#//evil.example/nodes', '#/admin', '#/admin/users', '#/account', '#/account/login',
    '#/account/reset?token=abc', '#/nope', '#/nodesx', '#/Nodes', '#/?nodes', '#/nodes/../..', '#/nodes/../admin',
    '#/nodes/%2e%2e/admin', '#/nodes/./x', '#/nodes/%zz', '#/nodes\\..\\admin', '#/nodes/a b', '#/nodes/a\tb',
    '#/nodes/abc\nX-Injected: 1', '#/packets?filter=a\rb', '#/nodes/a\u0000b', '#/nodes/a\u007fb', '#/nodes/a b',
    '#/nodes/a b', '#/nodes/' + 'a'.repeat(1024 - 8 + 1)]) {
    assert.strictEqual(SL.shareable(r), false, JSON.stringify(r));
  }
  for (const r of [null, undefined, 42, {}, ['#/nodes']]) assert.strictEqual(SL.shareable(r), false, String(r));
});

// ── Enabled / disabled ────────────────────────────────────────────────────
test('off: enabled() is false, nothing is added to the nav, create() asks nothing', async () => {
  for (const flag of [false, undefined, null, 'true', 1]) {
    const t = load({ flag: flag === undefined ? null : flag });
    if (flag === undefined) delete t.ctx.MC_SHORT_LINKS;
    assert.strictEqual(await t.SL.ready(), false, 'ready() with flag ' + flag);
    await t.settled();
    assert.strictEqual(t.SL.enabled(), false);
    assert.strictEqual(t.doc.getElementById('shareLinkBtn'), null);
    assert.strictEqual(t.doc.getElementById('shareLinkBtnPhone'), null);
    assert.strictEqual(t.right.children.length, 4, '.nav-right changed');
    assert.deepStrictEqual(t.calls.events, [], 'the nav was asked to re-measure');
    await assert.rejects(t.SL.create('#/nodes/' + PK), /not enabled/);
    assert.strictEqual(t.calls.fetch.length, 0);
  }
});

test('off when the config request fails', async () => {
  const t = load({ configFails: true });
  assert.strictEqual(await t.SL.ready(), false);
  await t.settled();
  assert.strictEqual(t.doc.getElementById('shareLinkBtn'), null);
});

test('on: enabled() only once the config has loaded', async () => {
  const t = load();
  assert.strictEqual(t.SL.enabled(), false, 'enabled before the config arrived');
  assert.strictEqual(await t.SL.ready(), true);
  assert.strictEqual(t.SL.enabled(), true);
});

// ── The Share control ─────────────────────────────────────────────────────
test('on: a Share button in .nav-right and one for phones in .top-nav', async () => {
  const t = load();
  await t.settled();
  const desktop = t.doc.getElementById('shareLinkBtn');
  const phone = t.doc.getElementById('shareLinkBtnPhone');
  assert(desktop && phone, 'buttons missing');
  assert.strictEqual(desktop.parent, t.right);
  assert.strictEqual(t.right.children.indexOf(desktop), t.right.children.indexOf(t.doc.getElementById('searchToggle')) - 1,
    'the desktop button is not right before the search button');
  assert.strictEqual(phone.parent, t.nav, 'the phone button must sit outside .nav-right, which is hidden at <=768px');
  assert.strictEqual(t.nav.children[t.nav.children.length - 1], phone);
  for (const b of [desktop, phone]) {
    assert(b.classList.contains('nav-btn') && b.classList.contains('short-link-share'), b.className);
    assert(b.getAttribute('aria-label'), 'no aria-label');
    assert(b.getAttribute('title'), 'no title');
    assert(/ph-share-network/.test(b.innerHTML));
    assert.strictEqual(b.hidden, false);
  }
  assert(phone.classList.contains('short-link-share-phone') && !desktop.classList.contains('short-link-share-phone'));
  assert.deepStrictEqual(t.calls.events, ['resize'], 'the Priority+ nav was not asked to re-measure');
  t.SL._test.mountShare();
  assert.strictEqual(t.right.children.length, 5, 'mounted twice');
});

test('the Share buttons hide on pages that cannot be shared and follow hashchange', async () => {
  const t = load({ hash: '#/admin/users' });
  await t.settled();
  const both = [t.doc.getElementById('shareLinkBtn'), t.doc.getElementById('shareLinkBtnPhone')];
  const visible = () => both.map((b) => !b.hidden);
  assert.deepStrictEqual(visible(), [false, false], 'shown on #/admin/users');
  const go = (hash) => { t.ctx.location.hash = hash; t.ctx.dispatchEvent({ type: 'hashchange' }); };
  go('#/analytics?tab=collisions');
  assert.deepStrictEqual(visible(), [true, true], 'hidden on #/analytics');
  go('#/account/login');
  assert.deepStrictEqual(visible(), [false, false], 'shown on #/account/login');
  go('');
  assert.deepStrictEqual(visible(), [false, false], 'shown without a route');
  go('#/tools/trace/9f3a2b1c');
  assert.deepStrictEqual(visible(), [true, true], 'hidden on a trace');
});

test('Share shortens the hash as it is at the click (pages change it with replaceState)', async () => {
  const t = load({ hash: '#/map' });
  await t.settled();
  const b = t.doc.getElementById('shareLinkBtn');
  t.ctx.location.hash = '#/map?lat=36.1&lon=-95.9&zoom=11';
  b.handlers.click();
  await until(() => t.timers.length === 1, 'the copy to finish');
  assert.strictEqual(t.calls.fetch.length, 1);
  assert.deepStrictEqual(JSON.parse(t.calls.fetch[0].init.body), { route: '#/map?lat=36.1&lon=-95.9&zoom=11' });
  assert.strictEqual(t.calls.written, SHORT);
  assert(/ph-check-circle/.test(b.innerHTML) && !/Copied/.test(b.innerHTML), 'icon-only feedback expected: ' + b.innerHTML);
  assert.deepStrictEqual(t.calls.notify, ['Short link copied: ' + SHORT]);
  t.runTimers();
  assert(/ph-share-network/.test(b.innerHTML), 'not restored');

  // A hash that stopped being shareable hides the control instead.
  t.ctx.location.hash = '#/admin';
  b.handlers.click();
  await tick();
  assert.strictEqual(t.calls.fetch.length, 1);
  assert.strictEqual(b.hidden, true);
});

// ── create() ──────────────────────────────────────────────────────────────
test('create() posts only the route and resolves to the short URL', async () => {
  const t = load();
  await t.settled();
  const route = '#/nodes/' + PK;
  assert.strictEqual(await t.SL.create(route), SHORT);
  const c = t.calls.fetch[0];
  assert.strictEqual(c.url, '/api/shortlinks');
  assert.strictEqual(c.init.method, 'POST');
  assert.strictEqual(c.init.headers['Content-Type'], 'application/json');
  assert.deepStrictEqual(JSON.parse(c.init.body), { route });
  assert(c.init.body.indexOf('corescope.example.org') === -1, 'the origin was sent');
});

test('create() refuses a route the server would refuse without asking it', async () => {
  const t = load();
  await t.settled();
  for (const r of ['#/admin', 'https://evil.example/', '#/nodes/../..', '']) {
    await assert.rejects(t.SL.create(r), /cannot be shortened/, r);
  }
  assert.strictEqual(t.calls.fetch.length, 0);
});

test('create() asks once per route and forgets failures', async () => {
  let fail = false;
  const t = load({ fetch: () => (fail ? { status: 502, body: { error: 'the link shortener is unavailable, try again later' } }
    : { status: 200, body: { url: SHORT, expiresAt: '2026-12-14T10:00:00.000Z' } }) });
  await t.settled();
  assert.strictEqual(await t.SL.create('#/live'), SHORT);
  assert.strictEqual(await t.SL.create('#/live'), SHORT);
  assert.strictEqual(t.calls.fetch.length, 1, 'the second call was not served from the cache');
  await t.SL.create('#/map');
  assert.strictEqual(t.calls.fetch.length, 2, 'another route shared the cache entry');

  fail = true;
  await assert.rejects(t.SL.create('#/home'), /link shortener is unavailable/);
  await tick();
  fail = false;
  assert.strictEqual(await t.SL.create('#/home'), SHORT, 'a failure was cached');
  assert.strictEqual(t.calls.fetch.length, 4);
});

test('create() keeps its cache bounded', async () => {
  const t = load();
  await t.settled();
  for (let i = 0; i < 120; i++) await t.SL.create('#/packets/' + i);
  assert.strictEqual(t.calls.fetch.length, 120);
  await t.SL.create('#/packets/119');
  assert.strictEqual(t.calls.fetch.length, 120, 'the newest entry was dropped');
  await t.SL.create('#/packets/0');
  assert.strictEqual(t.calls.fetch.length, 121, 'the oldest entry was kept for ever');
});

test('create() turns server answers into messages', async () => {
  const cases = [
    [{ status: 429, body: { error: 'too many attempts, try again later' }, headers: { 'Retry-After': '42' } }, /Too many short links, try again in 42 s\./],
    [{ status: 429, body: { error: 'x' } }, /Too many short links, try again later\./],
    [{ status: 400, body: { error: 'this page cannot be shortened' } }, /this page cannot be shortened/],
    [{ status: 502, body: { error: 'the link shortener is unavailable, try again later' } }, /unavailable/],
    [{ status: 500 }, /HTTP 500/],
    [{ status: 200 }, /HTTP 200/], // the SPA page: an older server without the route
    [{ status: 200, body: {} }, /HTTP 200/],
    [{ status: 200, body: { url: 'javascript:alert(1)' } }, /HTTP 200/],
    [{ status: 200, body: { url: 42 } }, /HTTP 200/],
  ];
  for (const [answer, want] of cases) {
    const t = load({ fetch: () => answer });
    await t.settled();
    await assert.rejects(t.SL.create('#/nodes'), want, JSON.stringify(answer));
  }
  const t = load({ fetch: () => { throw new TypeError('Failed to fetch'); } });
  await t.settled();
  await assert.rejects(t.SL.create('#/nodes'), /Network error/);
});

// ── copy() ────────────────────────────────────────────────────────────────
test('copy() starts the clipboard write inside the click, before the link exists (Safari)', async () => {
  const t = load();
  await t.settled();
  const b = t.button('<svg></svg> Copy short link');
  const p = t.SL.copy('#/nodes/' + PK, b);
  // Synchronously after the call: the write is under way with a promised
  // value, and the button is busy.
  assert.strictEqual(t.calls.write.length, 1, 'clipboard.write was not called in the gesture');
  assert.strictEqual(typeof t.calls.write[0][0].data['text/plain'].then, 'function', 'the item does not hold a promise');
  assert.strictEqual(b.disabled, true);
  assert.strictEqual(b.getAttribute('aria-busy'), 'true');
  assert(/Shortening/.test(b.innerHTML), b.innerHTML);

  assert.deepStrictEqual(plain(await p), { url: SHORT, copied: true });
  assert.strictEqual(t.calls.written, SHORT);
  assert.strictEqual(t.calls.legacy.length, 0, 'copied twice');
  assert(/ph-check-circle/.test(b.innerHTML) && /Copied!/.test(b.innerHTML), b.innerHTML);
  assert(b.classList.contains('short-link-done'));
  assert.strictEqual(t.timers[0].ms, 2000);
  t.runTimers();
  assert.strictEqual(b.innerHTML, '<svg></svg> Copy short link');
  assert.strictEqual(b.getAttribute('title'), 'original title');
  assert.strictEqual(b.disabled, false);
  assert.strictEqual(b.getAttribute('aria-busy'), null);
  assert(!b.classList.contains('short-link-done'));
  assert.strictEqual(t.doc.getElementById('shortLinkManual'), null);
});

test('copy() without ClipboardItem fetches, then uses window.copyToClipboard', async () => {
  for (const clipboard of ['none', 'item-throws']) {
    const t = load({ clipboard });
    await t.settled();
    const b = t.button();
    assert.deepStrictEqual(plain(await t.SL.copy('#/live', b)), { url: SHORT, copied: true }, clipboard);
    assert.deepStrictEqual(t.calls.legacy, [SHORT], clipboard);
    assert.strictEqual(t.calls.write.length, 0, clipboard);
    assert(/Copied!/.test(b.innerHTML), b.innerHTML);
  }
});

test('copy() falls back to window.copyToClipboard when the ClipboardItem write is refused', async () => {
  const t = load({ clipboard: 'item-denied' });
  await t.settled();
  const b = t.button();
  assert.deepStrictEqual(plain(await t.SL.copy('#/live', b)), { url: SHORT, copied: true });
  assert.strictEqual(t.calls.write.length, 1);
  assert.deepStrictEqual(t.calls.legacy, [SHORT]);
  assert(/Copied!/.test(b.innerHTML));
});

test('copy() shows the link to copy by hand when the browser refuses every way', async () => {
  for (const clipboard of ['item-denied', 'none']) {
    const t = load({ clipboard, legacy: false });
    await t.settled();
    const b = t.button('Copy short link');
    assert.deepStrictEqual(plain(await t.SL.copy('#/live', b)), { url: SHORT, copied: false });
    const box = t.doc.getElementById('shortLinkManual');
    const input = t.doc.getElementById('shortLinkManualUrl');
    assert(box && input, 'no manual box');
    assert.strictEqual(box.hidden, false);
    assert.strictEqual(input.value, SHORT);
    assert.strictEqual(input.readOnly, true);
    assert(input.focused === 1 && input.selected === 1, 'the link is not selected');
    assert.strictEqual(b.innerHTML, 'Copy short link', 'the button claims success or failure: ' + b.innerHTML);
    assert.strictEqual(b.disabled, false);

    // Close, then a second refused copy reuses the box.
    box.children[1].children[1].handlers.click();
    assert.strictEqual(box.hidden, true);
    await t.SL.copy('#/map', b);
    assert.strictEqual(box.hidden, false);
    assert.strictEqual(t.doc.body.children.filter((c) => c.id === 'shortLinkManual').length, 1);
    box.handlers.keydown({ key: 'Escape' });
    assert.strictEqual(box.hidden, true);
  }
});

test('copy() without window.copyToClipboard still ends with the link shown', async () => {
  const t = load({ clipboard: 'none' });
  delete t.ctx.copyToClipboard;
  await t.settled();
  assert.deepStrictEqual(plain(await t.SL.copy('#/live', t.button())), { url: SHORT, copied: false });
  assert.strictEqual(t.doc.getElementById('shortLinkManualUrl').value, SHORT);
});

test('copy() shows a clear failure when no link could be made, and copies nothing', async () => {
  for (const clipboard of ['item', 'none']) {
    const t = load({ clipboard, fetch: () => ({ status: 429, body: { error: 'x' }, headers: { 'Retry-After': '30' } }) });
    await t.settled();
    const b = t.button('Copy short link');
    assert.strictEqual(await t.SL.copy('#/live', b), null);
    await tick();
    assert(/ph-warning/.test(b.innerHTML) && /Failed/.test(b.innerHTML), b.innerHTML);
    assert(b.classList.contains('short-link-failed'));
    assert.strictEqual(b.getAttribute('title'), 'Too many short links, try again in 30 s.');
    assert.deepStrictEqual(t.calls.notify, ['Too many short links, try again in 30 s.']);
    assert.strictEqual(t.calls.legacy.length, 0);
    assert.strictEqual(t.calls.written, undefined);
    assert.strictEqual(t.doc.getElementById('shortLinkManual'), null);
    assert.strictEqual(b.disabled, true, 'clickable while the failure is shown');
    assert.strictEqual(t.timers[0].ms, 3000);
    t.runTimers();
    assert.strictEqual(b.innerHTML, 'Copy short link');
    assert.strictEqual(b.getAttribute('title'), 'original title');
    assert.strictEqual(b.disabled, false);
    assert(!b.classList.contains('short-link-failed'));
  }
});

test('copy() ignores a second click while the first is under way', async () => {
  const t = load();
  await t.settled();
  const b = t.button();
  const first = t.SL.copy('#/live', b);
  assert.strictEqual(await t.SL.copy('#/live', b), null);
  await first;
  assert.strictEqual(t.calls.fetch.length, 1);
  assert.strictEqual(t.calls.write.length, 1);
  t.runTimers();
  await t.SL.copy('#/live', b);
  assert.strictEqual(t.calls.write.length, 2, 'the button stayed locked');
});

test('copy() works without a button', async () => {
  const t = load();
  await t.settled();
  assert.deepStrictEqual(plain(await t.SL.copy('#/live')), { url: SHORT, copied: true });
  const f = load({ fetch: () => ({ status: 500 }) });
  await f.settled();
  assert.strictEqual(await f.SL.copy('#/live'), null);
  assert.strictEqual(f.calls.notify.length, 1);
});

// ── Wiring in the existing files ──────────────────────────────────────────
test('index.html loads short-link.js after roles.js and auth.js, with the cache buster', () => {
  const html = src('public/index.html');
  const at = (s) => { const i = html.indexOf(s); assert(i !== -1, s + ' not in index.html'); return i; };
  const me = at('<script src="short-link.js?v=__BUST__"></script>');
  assert(at('<script src="roles.js?v=__BUST__"></script>') < me, 'roles.js (MeshConfigReady, copyToClipboard) must load first');
  assert(at('<script src="auth.js?v=__BUST__"></script>') < me, 'auth.js (CSAuth.notify) must load first');
  assert(me < at('<script src="packets.js?v=__BUST__"></script>'));
  at('<link rel="stylesheet" href="short-link.css?v=__BUST__">');
});

test('roles.js sets MC_SHORT_LINKS from /api/config/client, strictly boolean', () => {
  const m = /window\.MC_SHORT_LINKS = ([^;]+);/.exec(src('public/roles.js'));
  assert(m, 'roles.js does not set window.MC_SHORT_LINKS');
  const flag = (cfg) => vm.runInNewContext('(' + m[1] + ')', { cfg });
  assert.strictEqual(flag({ shortLinks: { enabled: true } }), true);
  assert.strictEqual(flag({ shortLinks: { enabled: false } }), false);
  assert.strictEqual(flag({ shortLinks: {} }), false);
  assert.strictEqual(flag({}), false);
});

test('node detail: the short URL button uses ShortLink when on and keeps the prefix URL when off', () => {
  const js = src('public/nodes.js');
  const start = js.indexOf("document.getElementById('copyShortUrlBtn')?.addEventListener('click'");
  assert(start !== -1, 'copyShortUrlBtn handler not found');
  const handler = js.slice(start, js.indexOf('// Deep-link scroll', start));
  const on = handler.indexOf("window.ShortLink.copy('#/nodes/' + encodeURIComponent(n.public_key), btn)");
  const off = handler.indexOf('window.copyToClipboard(shortUrl');
  assert(on !== -1, 'the handler does not shorten #/nodes/<full pubkey>');
  assert(off !== -1, 'the prefix-URL behaviour is gone');
  assert(/if \(window\.ShortLink && window\.ShortLink\.enabled\(\)\) \{[\s\S]*?return;\s*\}/.test(handler.slice(0, off)),
    'the short link path is not guarded by ShortLink.enabled() with an early return');
  assert(js.indexOf("location.origin + '/#/nodes/' + n.public_key.slice(0, 8)") !== -1);
});

test('packet detail: a hidden "Copy short link" button next to Copy Link, shown only when on', () => {
  const js = src('public/packets.js');
  const btn = /<button class="copy-link-btn copy-short-link-btn" style="display:none"[^>]*>.*?Copy short link<\/button>/.exec(js);
  assert(btn, 'the button is missing or not hidden by default');
  const longBtn = js.indexOf('Copy Link</button>');
  assert(longBtn !== -1 && longBtn < btn.index && btn.index - longBtn < 40, 'not right after Copy Link');
  assert(/window\.ShortLink\.ready\(\)\.then\(\(on\) => \{ if \(on\) copyShortBtn\.style\.display = ''; \}\)/.test(js),
    'the button is not revealed through ShortLink.ready()');
  assert(js.indexOf('window.ShortLink.copy(packetRoute(), copyShortBtn)') !== -1);
  // Both buttons link to the same route.
  assert(js.indexOf('const url = `${location.origin}/${packetRoute()}`;') !== -1);
  const m = /const packetRoute = \(\) => \{([\s\S]*?)\n      \};/.exec(js);
  assert(m, 'packetRoute not found');
  const route = (hash, id, obs) => vm.runInNewContext('(function () {' + m[1] + '})()',
    { selectedObservationId: obs, copyLinkBtn: { dataset: { packetHash: hash, packetId: id } } });
  assert.strictEqual(route('9f3a2b1c', '77', 42), '#/packets/9f3a2b1c?obs=42');
  assert.strictEqual(route('9f3a2b1c', '77', null), '#/packets/9f3a2b1c');
  assert.strictEqual(route('', '77', 5), '#/packets/77?obs=5');
  const t = load();
  assert.strictEqual(t.SL.shareable(route('9f3a2b1c', '77', 42)), true);
});

chain.then(() => {
  console.log('\n  ' + passed + ' passed, ' + failed + ' failed');
  process.exit(failed > 0 ? 1 : 0);
});
