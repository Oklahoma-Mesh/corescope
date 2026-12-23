/* test-packet-damage.js
 * Packets damaged in transit, flagged by the ingestor as payload.damaged
 * ("length" or "tail"): the shared helpers in packet-helpers.js, the
 * `damaged` packet-filter field, and the live map's keep-off-the-map rule.
 */
'use strict';
const REPO_ROOT = require('path').resolve(__dirname, '..', '..');
const fs = require('fs');
const path = require('path');
const vm = require('vm');
const assert = require('assert');

let passed = 0, failed = 0;
function test(name, fn) {
  try { fn(); passed++; console.log('  ✅ ' + name); }
  catch (e) { failed++; console.log('  ❌ ' + name + ': ' + e.message); }
}

function loadHelpers() {
  const ctx = { window: {}, console, JSON, Number, String, Array, Math };
  ctx.window.window = ctx.window;
  vm.createContext(ctx);
  vm.runInContext(fs.readFileSync(path.join(REPO_ROOT, 'public/packet-helpers.js'), 'utf8'), ctx, { filename: 'packet-helpers.js' });
  return ctx.window;
}
const H = loadHelpers();
const PF = require(path.join(REPO_ROOT, 'public/packet-filter.js'));

const LENGTH = { type: 'GRP_TXT', damaged: 'length' };
const TAIL = { type: 'TXT_MSG', damaged: 'tail', damagedOf: '916637052777B950' };
const INTACT = { type: 'TXT_MSG' };

console.log('\n=== packetDamage / damageNote / damageOriginal ===');

test('kind is read from payload.damaged', () => {
  assert.strictEqual(H.packetDamage(LENGTH), 'length');
  assert.strictEqual(H.packetDamage(TAIL), 'tail');
});

test('intact, missing and unknown values are not damage', () => {
  assert.strictEqual(H.packetDamage(INTACT), '');
  assert.strictEqual(H.packetDamage(null), '');
  assert.strictEqual(H.packetDamage(undefined), '');
  assert.strictEqual(H.packetDamage({ damaged: true }), '');
  assert.strictEqual(H.packetDamage({ damaged: 'something else' }), '');
  assert.strictEqual(H.packetDamage({ damaged: '' }), '');
});

test('each kind has its own note; an intact packet has none', () => {
  assert.ok(/start of this packet was overwritten/.test(H.damageNote(LENGTH)));
  assert.ok(/out of path statistics/.test(H.damageNote(LENGTH)));
  assert.ok(/Its path is real/.test(H.damageNote(TAIL)));
  assert.ok(/off the live map/.test(H.damageNote(LENGTH)) && /off the live map/.test(H.damageNote(TAIL)));
  assert.strictEqual(H.damageNote(INTACT), '');
});

test('notes are safe inside a title attribute', () => {
  for (const d of [LENGTH, TAIL]) assert.ok(!/["<>&]/.test(H.damageNote(d)), H.damageNote(d));
});

test('the original of a tail copy is its lower-cased hash', () => {
  assert.strictEqual(H.damageOriginal(TAIL), '916637052777b950');
});

test('no original for length damage, an intact packet, or a hash that is not hex', () => {
  assert.strictEqual(H.damageOriginal(LENGTH), '');
  assert.strictEqual(H.damageOriginal(INTACT), '');
  assert.strictEqual(H.damageOriginal({ damaged: 'tail' }), '');
  assert.strictEqual(H.damageOriginal({ damaged: 'tail', damagedOf: '"><script>' }), '');
  assert.strictEqual(H.damageOriginal({ damaged: 'tail', damagedOf: 12 }), '');
  assert.strictEqual(H.damageOriginal({ damaged: 'length', damagedOf: 'abcd' }), '');
});

console.log('\n=== damagedBadge ===');

test('a damaged packet gets a badge carrying the note', () => {
  const html = H.damagedBadge(TAIL);
  assert.ok(html.includes('badge-damaged'));
  assert.ok(html.includes('title="' + H.damageNote(TAIL) + '"'));
});

test('an intact packet gets nothing', () => {
  assert.strictEqual(H.damagedBadge(INTACT), '');
  assert.strictEqual(H.damagedBadge(null), '');
});

console.log('\n=== damageKeepsOffMap (live map) ===');

test('damaged packets stay off the map by default', () => {
  assert.strictEqual(H.damageKeepsOffMap(LENGTH, false, false), true);
  assert.strictEqual(H.damageKeepsOffMap(TAIL, false, false), true);
});

test('intact packets are never held back', () => {
  assert.strictEqual(H.damageKeepsOffMap(INTACT, false, false), false);
  assert.strictEqual(H.damageKeepsOffMap(null, false, false), false);
  assert.strictEqual(H.damageKeepsOffMap({}, false, undefined), false);
});

test('the "Damaged" toggle draws them', () => {
  assert.strictEqual(H.damageKeepsOffMap(LENGTH, true, false), false);
  assert.strictEqual(H.damageKeepsOffMap(TAIL, true, false), false);
});

test('an explicit replay draws the one packet asked for', () => {
  assert.strictEqual(H.damageKeepsOffMap(LENGTH, false, true), false);
});

console.log('\n=== packet filter: damaged ===');

const pkts = [
  { hash: 'a', decoded_json: JSON.stringify(LENGTH) },
  { hash: 'b', decoded_json: JSON.stringify(TAIL) },
  { hash: 'c', decoded_json: JSON.stringify(INTACT) },
  { hash: 'd', decoded_json: JSON.stringify({ type: 'CHAN', text: '"damaged":"length"' }) },
  { hash: 'e', decoded_json: TAIL },           // already parsed
  { hash: 'f' },                               // no decoded_json
  { hash: 'g', decoded_json: '{not json "damaged"' },
];
function matching(expr) {
  const c = PF.compile(expr);
  assert.ok(!c.error, 'compile error: ' + c.error);
  return pkts.filter(c.filter).map(p => p.hash).join('');
}

test('bare `damaged` lists both kinds and nothing else', () => {
  assert.strictEqual(matching('damaged'), 'abe');
});

test('damaged == "length" / "tail" pick one kind', () => {
  assert.strictEqual(matching('damaged == "length"'), 'a');
  assert.strictEqual(matching('damaged == "tail"'), 'be');
});

test('!damaged lists the intact packets', () => {
  assert.strictEqual(matching('!damaged'), 'cdfg');
});

test('the field is documented for autocomplete', () => {
  const src = fs.readFileSync(path.join(REPO_ROOT, 'public/packet-filter.js'), 'utf8');
  assert.ok(/\{ name: 'damaged',\s+desc: '/.test(src));
});

console.log('\n=== wiring ===');

const liveSrc = fs.readFileSync(path.join(REPO_ROOT, 'public/live.js'), 'utf8');
const packetsSrc = fs.readFileSync(path.join(REPO_ROOT, 'public/packets.js'), 'utf8');

test('the live renderer adds the feed item before it holds a damaged packet off the map', () => {
  const body = liveSrc.slice(liveSrc.indexOf('function renderPacketTree('));
  const feed = body.indexOf('addFeedItem(icon, typeName, payload');
  const gate = body.indexOf('damageKeepsOffMap(payload, showDamaged, isReplay)');
  const draw = body.indexOf('animatePath(');
  assert.ok(feed > 0 && gate > feed, 'gate must come after the feed item');
  assert.ok(draw > gate, 'gate must come before any path is drawn');
});

test('every feed row builder marks a damaged packet', () => {
  assert.strictEqual((liveSrc.match(/\$\{feedDamageBadge\(pkt\)\}/g) || []).length, 3);
});

test('the toggle is persisted and reflected in the URL', () => {
  assert.ok(liveSrc.includes('id="liveDamagedToggle"'));
  assert.ok(liveSrc.includes("localStorage.setItem('live-show-damaged'"));
  assert.ok(liveSrc.includes("setLiveHashParam('damaged'"));
});

test('the packets table and detail pane show damage', () => {
  assert.strictEqual((packetsSrc.match(/damagedBadge\(/g) || []).length, 2);
  assert.ok(packetsSrc.includes('${damageBanner}'));
});

console.log('\n' + passed + ' passed, ' + failed + ' failed');
process.exit(failed ? 1 : 0);
