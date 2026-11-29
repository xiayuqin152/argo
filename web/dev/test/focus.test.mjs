// Logical focus identity (web/js/focus.js). node --test web/dev/test/
//
// A live render replaces a keyed node with a fresh copy of the same row, tab
// or status-bar item. These helpers must name the target by its data
// attribute so the replacement receives the focus, and must still use the
// very same node while it is connected (no unnecessary lookups).
import test from 'node:test';
import assert from 'node:assert/strict';
import { captureFocusTarget, findFocusTarget, restoreFocus, sameLogicalFocusTarget, editorMustGiveBack, EDITOR_QUIET_MS } from '../../js/focus.js';

const camel = (k) => k.replace(/^data-/, '').replace(/-([a-z])/g, (_, c) => c.toUpperCase());
function node(attrs = {}, children = [], connected = true) {
  const n = {
    attrs, children, isConnected: connected, focused: false,
    dataset: Object.fromEntries(Object.entries(attrs).map(([k, v]) => [camel(k), v])),
    parent: null,
    getAttribute(k) { return Object.prototype.hasOwnProperty.call(n.attrs, k) ? n.attrs[k] : null; },
    closest(sel) {
      const m = /^\[([\w-]+)\]$/.exec(sel);
      if (!m) return null;
      for (let x = n; x; x = x.parent) if (Object.prototype.hasOwnProperty.call(x.attrs, m[1])) return x;
      return null;
    },
    querySelectorAll(sel) {
      const m = /^\[([\w-]+)\]$/.exec(sel);
      const out = [];
      const walk = (x) => { for (const c of x.children) { if (!m || Object.prototype.hasOwnProperty.call(c.attrs, m[1])) out.push(c); walk(c); } };
      walk(n);
      return out;
    },
    focus() { if (n.isConnected) n.focused = true; },
  };
  for (const c of children) c.parent = n;
  return n;
}
const row = (id, buttons) => node({ 'data-id': id }, buttons);
const button = () => node({});
const root = (...children) => node({}, children);

test('capture names a keyed holder and the position of the focused descendant', () => {
  const first = button(), second = button();
  const r = row('agent:t1', [first, second]);
  assert.deepEqual(captureFocusTarget(second), { attr: 'data-id', value: 'agent:t1', inner: 1 });
  assert.deepEqual(captureFocusTarget(r), { attr: 'data-id', value: 'agent:t1', inner: -1 });
  assert.equal(captureFocusTarget(button()), null, 'a node with no logical key has no target');
});

test('find returns the replacement with the same key, or null when it is gone', () => {
  const target = { attr: 'data-id', value: 'agent:t1', inner: 1 };
  const second = button();
  const doc = root(row('agent:t0', [button()]), row('agent:t1', [button(), second]));
  assert.equal(findFocusTarget(target, doc), second);
  assert.equal(findFocusTarget({ ...target, inner: 5 }, doc), null, 'a shortened row cannot invent a button');
  assert.equal(findFocusTarget({ ...target, value: 'agent:gone' }, doc), null);
});

test('restore keeps a connected node and re-finds a replaced one by key', () => {
  const oldSecond = button();
  const oldRow = row('agent:t1', [button(), oldSecond]);
  const target = captureFocusTarget(oldSecond);
  const doc = root(row('agent:t1', [button(), button()]));
  // Connected: the very same node keeps the focus, no lookup involved.
  oldRow.isConnected = true;
  assert.equal(restoreFocus(oldSecond, target, doc), true);
  assert.equal(oldSecond.focused, true);
  // Detached: the replacement button at the same position receives it.
  oldSecond.isConnected = false;
  const replaced = row('agent:t1', [button(), button()]);
  const doc2 = root(replaced);
  assert.equal(restoreFocus(oldSecond, target, doc2), true);
  assert.equal(replaced.children[1].focused, true);
  // Nothing logically equivalent: report failure so the caller can fall back.
  assert.equal(restoreFocus(oldSecond, target, root()), false);
});

test('sameLogicalFocusTarget compares the pane or row, never the node', () => {
  const pane = (k) => node({ 'data-pane': k }, [node({})]);
  assert.equal(sameLogicalFocusTarget(pane('terminal:1').children[0], pane('terminal:1')), true);
  assert.equal(sameLogicalFocusTarget(pane('terminal:1'), pane('terminal:2')), false);
  assert.equal(sameLogicalFocusTarget(row('agent:t1', []), row('agent:t1', [])), true);
  assert.equal(sameLogicalFocusTarget(row('agent:t1', []), node({})), false);
  // Tabs are not part of this guard: terminal focus and a click share a frame,
  // and treating a replaced tab as the same target changes tab double-click.
  assert.equal(sameLogicalFocusTarget(node({ 'data-tab': 'tab-a' }), node({ 'data-tab': 'tab-a' })), false);
});

// PS-2: the editor iframe focused itself (the workbench boots, an Agent opens
// a file). It gives the keyboard back only while the user works elsewhere
// (main.js records any key or click outside the editor, chords included).
test('an editor that focuses itself while the user types elsewhere gives the focus back', () => {
  assert.equal(editorMustGiveBack({ now: 10_000, inputAt: 9_990, askedAt: 0 }), true);
  assert.equal(editorMustGiveBack({ now: 10_000, inputAt: 10_000 - EDITOR_QUIET_MS + 1, askedAt: 0 }), true);
});

test('an editor that focuses itself while nobody types keeps the focus', () => {
  assert.equal(editorMustGiveBack({ now: 10_000, inputAt: 0, askedAt: 0 }), false);
  assert.equal(editorMustGiveBack({ now: 10_000, inputAt: 10_000 - EDITOR_QUIET_MS, askedAt: 0 }), false);
});

test('an editor the page asked for keeps the focus until the user types elsewhere again', () => {
  assert.equal(editorMustGiveBack({ now: 10_000, inputAt: 9_000, askedAt: 9_500 }), false, 'a file link clicked after typing');
  assert.equal(editorMustGiveBack({ now: 10_000, inputAt: 9_800, askedAt: 9_500 }), true, 'the user went on working elsewhere after the request');
});
