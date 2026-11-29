// node --test web/dev/test/ — 「回到上一个终端」 (UX-C03) and Mod+T from the
// focused terminal (UX-C04).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';
import { noteFocus, forget, previousOf, landed, RECENT_MAX } from '../../js/lastterm-model.js';
import { HostScopedMap } from '../../js/host-client.js';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
const read = (rel) => fs.readFileSync(path.join(REPO, rel), 'utf8');
const t = (id, ws = 'w1', ctx = 'c1') => ({ ws, ctx, id });
const ids = (list) => list.map((x) => x.id);

test('noteFocus keeps the newest first, once each, bounded', () => {
  let list = [];
  list = noteFocus(list, t('a'));
  list = noteFocus(list, t('b'));
  list = noteFocus(list, t('a'));
  assert.deepEqual(ids(list), ['a', 'b']);
  for (let i = 0; i < 20; i++) list = noteFocus(list, t('x' + i));
  assert.equal(list.length, RECENT_MAX);
  assert.equal(list[0].id, 'x19');
  assert.deepEqual(noteFocus(list, { ws: 'w1' }), list, 'an entry without an id is ignored');
});

test('previousOf toggles between the two most recent terminals', () => {
  let list = noteFocus(noteFocus([], t('a')), t('b', 'w2'));
  const one = previousOf(list, 'b');
  assert.equal(one.target.id, 'a');
  list = landed(one.list, t('b', 'w2'), one.target);
  const two = previousOf(list, 'a');
  assert.equal(two.target.id, 'b');
  assert.equal(two.target.ws, 'w2', 'the target keeps its workspace for the switch');
});

test('previousOf skips the terminal on screen even when it is not the newest', () => {
  // A workspace switch showed c (not focused yet): the previous one is b.
  const list = noteFocus(noteFocus([], t('a')), t('b'));
  assert.equal(previousOf(list, 'c').target.id, 'b');
  assert.equal(previousOf(list, null).target.id, 'b');
  assert.equal(previousOf([t('a')], 'a').target, null, 'only the terminal on screen: nowhere to go');
});

test('previousOf drops gone terminals and falls back to the one before', () => {
  const list = [t('cur'), t('gone'), t('older')];
  const r = previousOf(list, 'cur', (x) => x.id !== 'gone');
  assert.equal(r.target.id, 'older');
  assert.deepEqual(ids(r.list), ['cur', 'older']);
  assert.deepEqual(ids(forget(list, 'older')), ['cur', 'gone']);
});

test('landed: terminals focused on the way do not take the second slot', () => {
  // b1 (w2) → jump to a1 (w1); switching to w1 focused its active tab a2 first.
  let list = noteFocus(noteFocus([], t('a1')), t('b1', 'w2'));
  const { target } = previousOf(list, 'b1');
  list = noteFocus(list, t('a2'));
  list = landed(list, t('b1', 'w2'), target);
  assert.deepEqual(ids(list).slice(0, 2), ['a1', 'b1']);
  assert.equal(previousOf(list, 'a1').target.id, 'b1');
  // Without an origin (no terminal was on screen) only the target moves.
  assert.deepEqual(ids(landed([t('x'), t('y')], null, t('y'))), ['y', 'x']);
});

test('the page records terminal focus and wires the command on ⌃⌘\\ in the page and the Mac menu', () => {
  const terms = read('web/js/terminals.js');
  const onFocus = terms.slice(terms.indexOf('function onFocus(key)'), terms.indexOf('\n}\n', terms.indexOf('function onFocus(key)')));
  assert.match(onFocus, /const recent = recentTerms\.bound\(p\.hostID\)/);
  assert.match(onFocus, /noteFocus\(recent\.get\('all'\) \|\| \[\], \{ ws: p\.ws, ctx: p\.ctx, id: p\.id \}\)/);
  const main = read('web/js/main.js');
  assert.match(main, /C\('focusLastTerminal', '回到上一个终端', \(\) => focusLastTerminal\(\), 'Mod\+Ctrl\+\\\\'/);
  const menu = read('mac/Sources/LoomKit/CommandMenu.swift');
  assert.match(menu, /WebCommandSpec\(id: "focusLastTerminal", title: "回到上一个终端", key: "\\\\", modifiers: \[\.command, \.control\]\)/);
});

test('the shared page MRU, previous target and delayed forget stay with their owning host', () => {
  let host = 'alpha';
  const recentTerms = new HostScopedMap(() => host);
  const source = read('web/js/terminals.js');
  const methods = source.slice(source.indexOf('export function previousTerminal()'), source.indexOf('// ⌘n:', source.indexOf('export function previousTerminal()')));
  const sandbox = { activeHostID: () => host, recentTerms, previousOf, landed, forget,
    currentTerminalId: () => null, panes: { has: () => true }, termKey: (id) => id,
    app: { wsId: 'w1' }, cur: () => 'c1' };
  vm.runInNewContext(methods.replace(/^export /gm, '') + '\nthis.api = { previousTerminal, recentTerminals, landedOn, forgetTerminal };', sandbox);
  const api = sandbox.api;
  api.landedOn(null, { ...t('same'), hostID: 'alpha' });
  host = 'beta';
  assert.equal(api.previousTerminal(), null, 'another host has no borrowed previous terminal');
  api.landedOn(null, { ...t('same', 'w2', 'c2'), hostID: 'beta' });
  assert.deepEqual(JSON.parse(JSON.stringify(api.previousTerminal())), { ...t('same', 'w2', 'c2'), hostID: 'beta', from: null });
  api.forgetTerminal('same', 'alpha');
  assert.equal(api.recentTerminals('alpha').length, 0, 'an async close removes its original host entry');
  assert.equal(api.recentTerminals().length, 1, 'the active host keeps its same-id entry');
  host = 'alpha';
  api.landedOn(null, { ...t('late', 'w2'), hostID: 'beta' });
  assert.equal(api.recentTerminals().length, 0, 'a delayed landing never updates the current host');
  assert.deepEqual(api.recentTerminals('beta').map((x) => x.id), ['late', 'same']);
});

test('Mod+T creates from the focused terminal; other entry points keep the context root', () => {
  const main = read('web/js/main.js');
  assert.match(main, /C\('newTerminal', '新建终端', \(\) => \{ term\.newTerminalFromFocused\(\); return true; \}/);
  const terms = read('web/js/terminals.js');
  const fn = terms.slice(terms.indexOf('export function newTerminalFromFocused()'), terms.indexOf('\n}\n', terms.indexOf('export function newTerminalFromFocused()')));
  assert.match(fn, /return newTerminal\(p\.info\?\.cwd \|\| defaultRoot\(\), \{ source: p\.id \}\)/);
  assert.match(terms, /apiFor\(focus\.hostID\)\.createTerminalIO\(\{ ws, cwd, context: ctx, sourceTerminal: source, \.\.\.size\(\) \}\)/);
});
