/* Unit tests for home.js guideMode and home.alwaysShowGuides: with the setting,
 * the "how familiar are you" chooser is skipped and the getting-started guides
 * always show, collapsed, whatever level the visitor stored; without it the
 * stored level decides, as before. */
'use strict';
const vm = require('vm');
const fs = require('fs');
const path = require('path');
const assert = require('assert');

const REPO_ROOT = path.resolve(__dirname, '..', '..');
const code = fs.readFileSync(path.join(REPO_ROOT, 'public', 'home.js'), 'utf8');

let passed = 0, failed = 0;
function test(name, fn) {
  try { fn(); passed++; console.log('  ✅ ' + name); }
  catch (e) { failed++; console.log('  ❌ ' + name + ': ' + e.message); }
}

// load runs home.js with a stored level and a home config, and returns the
// registered page plus a container whose innerHTML is what init rendered.
function load(storedLevel, homeCfg) {
  const store = storedLevel ? { 'meshcore-user-level': storedLevel } : {};
  const pages = {};
  const ctx = {
    window: { SITE_CONFIG: { home: homeCfg, branding: { siteName: 'Test Mesh' } }, addEventListener: () => {}, removeEventListener: () => {} },
    // The chooser and level-link buttons get click handlers; everything else
    // (search, stats) bails out on a missing element.
    document: {
      getElementById: (id) => (['chooseNew', 'chooseExp', 'toggleLevel'].includes(id) ? { addEventListener: () => {} } : null),
      addEventListener: () => {}, removeEventListener: () => {},
    },
    localStorage: { getItem: (k) => (k in store ? store[k] : null), setItem: (k, v) => { store[k] = String(v); }, removeItem: (k) => { delete store[k]; } },
    registerPage: (name, mod) => { pages[name] = mod; },
    api: () => Promise.reject(new Error('no api in tests')),
    CLIENT_TTL: {},
    console, setTimeout, clearTimeout,
  };
  vm.createContext(ctx);
  vm.runInContext(code, ctx, { filename: 'home.js' });
  const container = { innerHTML: '', querySelectorAll: () => [], querySelector: () => null };
  return { page: pages.home, container, store };
}

test('guideMode: alwaysShowGuides skips the chooser and always shows the guides', () => {
  const { page } = load();
  for (const level of [null, 'new', 'experienced']) {
    assert.deepStrictEqual(JSON.parse(JSON.stringify(page.guideMode({ alwaysShowGuides: true }, level))),
      { chooser: false, guides: true, levelToggle: false }, 'level ' + level);
  }
});

test('guideMode: without the setting the stored level decides (unchanged behaviour)', () => {
  const { page } = load();
  const m = (cfg, lvl) => JSON.parse(JSON.stringify(page.guideMode(cfg, lvl)));
  assert.deepStrictEqual(m(null, null), { chooser: true, guides: false, levelToggle: false });
  assert.deepStrictEqual(m({}, 'new'), { chooser: false, guides: true, levelToggle: true });
  assert.deepStrictEqual(m({ alwaysShowGuides: false }, 'experienced'), { chooser: false, guides: false, levelToggle: true });
  assert.deepStrictEqual(m({ alwaysShowGuides: 'yes' }, null), { chooser: true, guides: false, levelToggle: false }, 'only true enables it');
});

const steps = [{ title: 'Flash firmware', description: 'Use the flasher.' }];

test('init with alwaysShowGuides: no chooser, collapsed guides, no hide link, nothing stored', () => {
  const { page, container, store } = load(null, { alwaysShowGuides: true, steps });
  page.init(container);
  const html = container.innerHTML;
  assert.ok(!html.includes('home-chooser'), 'chooser skipped');
  assert.ok(html.includes('home-checklist') && html.includes('Flash firmware'), 'guides shown');
  assert.ok(html.includes('aria-expanded="false"') && !html.includes('checklist-item open'), 'guides start collapsed');
  assert.ok(!html.includes('toggleLevel'), 'no show/hide link');
  assert.ok(!('meshcore-user-level' in store), 'no level stored for the visitor');
});

test('init with alwaysShowGuides overrides a stored "experienced"', () => {
  const { page, container } = load('experienced', { alwaysShowGuides: true, steps });
  page.init(container);
  assert.ok(container.innerHTML.includes('home-checklist'));
});

test('init without the setting: chooser first, guides hidden for "experienced"', () => {
  let r = load(null, { steps });
  r.page.init(r.container);
  assert.ok(r.container.innerHTML.includes('home-chooser'), 'chooser on first visit');
  r = load('experienced', { steps });
  r.page.init(r.container);
  assert.ok(!r.container.innerHTML.includes('home-checklist'), 'guides hidden');
  assert.ok(r.container.innerHTML.includes('toggleLevel'), 'show-guides link');
});

console.log(`\n${passed} passed, ${failed} failed`);
process.exit(failed ? 1 : 0);
