import test from 'node:test';
import assert from 'node:assert/strict';
import { sharedFocus } from '../../js/terminal-focus.js';
import { harness } from './support/terminal-geometry-harness.mjs';

const tick = () => new Promise(setImmediate);

function origin() {
  let value = null, id = 0, tail = Promise.resolve();
  return {
    navigator: { locks: { request(_key, fn) { return tail = tail.then(fn); } } },
    crypto: { randomUUID: () => 'group-' + ++id },
    localStorage: { getItem: () => value, setItem: (_, v) => value = v },
  };
}

async function openWindow(t, browser) {
  const terminalFocus = await sharedFocus(browser);
  const h = harness({ globals: { terminalFocus, terminalDisplay: () => ({ bg: '#121212' }) } });
  t.after(() => h.close());
  const pane = h.pane();
  pane.displaySupported = true;
  h.ready(pane);
  pane.displaySupported = true;
  const settle = async () => { await tick(); h.parse(); h.frame(); h.parse(); await tick(); };
  await settle();
  return { h, pane, group: terminalFocus.group, settle };
}

test('two windows reclaim the same PTY with the same colors and grid, including after reconnect', async t => {
  const browser = origin();
  const a = await openWindow(t, browser);
  a.h.doc.hasFocus = () => false;
  const b = await openWindow(t, browser);
  assert.equal(a.group, b.group);
  assert.equal(a.h.wire.find(e => e.kind === 'display').focusSeq, 1);
  assert.equal(b.h.wire.find(e => e.kind === 'resize').focusSeq, 2);
  const n = a.h.wire.length;
  a.pane.sendDisplay(true);
  a.pane.sendResize();
  assert.equal(a.h.wire.length, n);
  b.h.doc.hasFocus = () => false;
  a.h.doc.hasFocus = () => true;
  a.h.focus();
  a.pane.sendDisplay(true);
  a.pane.claimOnActivity();
  a.pane.userInput('K', true, 'keyboard');
  await a.settle();
  const views = a.h.wire.slice(n).filter(e => e.kind === 'display' || e.kind === 'resize');
  assert.deepEqual(views.map(e => [e.kind, e.focusSeq]), [['display', 3], ['resize', 3]]);
  assert.equal(a.h.wire.at(-1).text, 'K', 'the foreground grid precedes the first key');
  a.pane.sock.ws.fail();
  a.h.advance(1000);
  a.h.ready(a.pane, { resume: true });
  await a.settle();
  assert.equal(a.h.wire.at(-1).focusSeq, 4);
  for (let i = 0; i < 10; i++) a.pane.sendResize();
  assert.equal(a.h.wire.at(-1).focusSeq, 4);
});

test('a header-only split accepts a broadcast without resizing another focused view', async t => {
  const { h, pane, settle } = await openWindow(t, origin());
  h.wire.length = 0;
  pane.host.offsetHeight = 10;
  pane.applyMeasuredGrid();
  pane.host.offsetHeight = 0;
  h.focus();
  h.parse();
  pane.sendInput(new TextEncoder().encode('K'));
  await settle();
  assert.deepEqual(h.wire.map(e => e.kind), ['ws-input']);
  assert.deepEqual(h.inputs().map(e => e.text), ['K']);
});

test('a queued claim cannot overtake a hidden window or replacement socket', async t => {
  const browser = origin();
  const { h, pane, settle } = await openWindow(t, browser);
  h.wire.length = 0;
  h.focus();
  pane.sendDisplay(true);
  h.doc.visibilityState = 'hidden';
  await settle();
  assert.deepEqual(h.wire, []);
  h.doc.visibilityState = 'visible';
  h.focus();
  pane.sendDisplay(true);
  pane.sock.ws.fail();
  h.advance(1000);
  h.ready(pane, { resume: true });
  await settle();
  assert.deepEqual(h.wire.filter(e => e.kind === 'resize').map(e => [e.connection, e.focusSeq]), [[2, 2]]);
});

test('a browser without shared locks or writable storage keeps ungrouped IO', async () => {
  assert.equal(await sharedFocus({}), null);
  const browser = origin();
  browser.localStorage.setItem = () => { throw new Error('read-only'); };
  assert.equal(await sharedFocus(browser), null);
});
