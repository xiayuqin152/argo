import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { parenBody, splitArgs } from './support/page-commands.mjs';
import { rectsOverlap } from '../../js/browser-model.js';

const JS = new URL('../../js/', import.meta.url);
const read = name => fs.readFileSync(new URL(name, JS), 'utf8');
const escape = s => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');

// Check the appended element's own h() attributes, not a marker on a child
// or elsewhere in the file. Reuse the source readers used by the a11y scans.
function registered(expr, source) {
  if (/^h\(/.test(expr)) {
    const attrs = splitArgs(parenBody(expr, 1))[1] || '';
    return splitArgs(attrs.slice(1, -1)).some(p => /^['"]data-native-overlay['"]\s*:\s*(true|['"]['"])$/.test(p));
  }
  if (!/^[\w$]+(?:\.[\w$]+)*$/.test(expr)) return false;
  const assignments = [...source.matchAll(new RegExp(`(?:^|[^\\w$.])${escape(expr)}\\s*=\\s*(h\\()`, 'g'))];
  const last = assignments.at(-1);
  return !!last && registered('h(' + parenBody(source, last.index + last[0].length - 1) + ')', '');
}

function unregistered(source) {
  // Include aliases such as host() => #overlays || body, not just direct calls.
  const root = String.raw`document\.(?:body|(?:getElementById|querySelector)\(['"]#?overlays['"]\))`;
  const aliases = [...source.matchAll(new RegExp(`(?:const|let)\\s+(\\w+)\\s*=\\s*(\\(\\)\\s*=>\\s*)?${root}`, 'g'))]
    .map(m => escape(m[1]) + (m[2] ? String.raw`\(\)` : ''));
  const receiver = [root, String.raw`\(${root}\s*\|\|\s*document\.body\)`, ...aliases].join('|');
  const sites = new RegExp(`(?:${receiver})\\.(?:append|appendChild)\\s*\\(`, 'g');
  const failures = [];
  for (const m of source.matchAll(sites)) {
    const line = source.slice(0, m.index).split('\n').length;
    const nearby = source.split('\n').slice(Math.max(0, line - 2), line).join('\n');
    if (/\/\/ native-overlay-exempt:\s*\S.+/.test(nearby)) continue;
    const args = splitArgs(parenBody(source, m.index + m[0].length - 1));
    for (const arg of args) if (!registered(arg, source.slice(0, m.index))) failures.push({ line, arg });
  }
  return failures;
}

test('body and #overlays append sites register each overlay or explain an exemption', () => {
  const failures = [];
  function walk(dir) {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const file = new URL(entry.name, dir);
      if (entry.isDirectory()) walk(new URL(entry.name + '/', dir));
      else if (entry.name.endsWith('.js')) for (const failure of unregistered(fs.readFileSync(file, 'utf8'))) {
        failures.push(`${file.pathname}:${failure.line}: ${failure.arg}`);
      }
    }
  }
  walk(JS);
  assert.deepEqual(failures, [], 'overlay roots must carry data-native-overlay; exempt invisible helpers at the append site');
});

test('overlay scan rejects a new unregistered component and a marker only on its child', () => {
  for (const root of ['document.body', "document.getElementById('overlays')", "document.querySelector('#overlays')",
    "(document.getElementById('overlays') || document.body)", 'host()', 'overlays']) {
    const prelude = "const host = () => document.getElementById('overlays') || document.body; const overlays = document.getElementById('overlays');\n";
    assert.equal(unregistered(prelude + `const pop = h('div.future'); ${root}.append(pop);`).length, 1, root);
    assert.equal(unregistered(prelude + `${root}.appendChild(h('div.future', h('span', { 'data-native-overlay': true })));`).length, 1, root);
    assert.equal(unregistered(prelude + `${root}.append(h('div.future', { 'data-native-overlay': true }));`).length, 0, root);
  }
  assert.equal(unregistered('// native-overlay-exempt: invisible download link\ndocument.body.append(a);').length, 0);
});

test('nested overlay producers register their own painted bounds', () => {
  for (const [file, selector] of [['overview.js', 'section#overview'], ['browser.js', 'div.bw-suggest'],
    ['restore.js', 'div.restore-pick'], ['ports.js', 'div.toast.err']]) {
    const source = read(file), start = source.indexOf(`h('${selector}',`);
    assert.ok(start >= 0, `${file}: ${selector}`);
    assert.equal(registered('h(' + parenBody(source, start + 1) + ')', ''), true, `${file}: ${selector}`);
  }
  const source = read('ui.js'), start = source.indexOf("h('div.toast' +");
  assert.equal(registered('h(' + parenBody(source, start + 1) + ')', ''), true, 'each toast, rather than its layout container');
});

test('native overlay rectangles use registration, visibility and element geometry', () => {
  const source = read('browser.js');
  const start = source.indexOf('const overlayRect =');
  const end = source.indexOf('const NO_OVERLAY', start);
  const node = (marked, extra = {}) => ({ marked, isConnected: true, style: { display: 'block', visibility: 'visible', opacity: '1' },
    getBoundingClientRect: () => ({ left: 600, top: 300, width: 320, height: 190 }), ...extra });
  const nodes = [node(true), node(false), node(true, { isConnected: false }),
    node(true, { style: { display: 'none' } }), node(true, { style: { visibility: 'hidden' } }),
    node(true, { style: { opacity: '0' } }), node(true, { getBoundingClientRect: () => ({ width: 0, height: 0 }) })];
  const context = vm.createContext({
    OVERLAY_SELECTOR: 'legacy-selector',
    document: { querySelectorAll: selector => { assert.equal(selector, '[data-native-overlay]'); return nodes.filter(n => n.marked); } },
    getComputedStyle: el => el.style,
  });
  vm.runInContext(source.slice(start, end).replace('export const', 'const') + '; this.rects = overlayRects();', context);
  assert.deepEqual(JSON.parse(JSON.stringify(context.rects)), [{ x: 600, y: 300, width: 320, height: 190 }]);
});

test('native overlay messages contain only intersecting roots and track keyboard handoff', () => {
  const source = read('browser.js');
  const messages = [], roots = [];
  const view = { getBoundingClientRect: () => ({ left: 400, top: 100, width: 800, height: 600 }) };
  const pane = { native: true, ws: 'selected', view, cur: () => ({ id: 'web' }) };
  const document = { querySelectorAll: selector => { assert.equal(selector, '[data-native-overlay]'); return roots; }, activeElement: null };
  const c = vm.createContext({ document, getComputedStyle: () => ({ display: 'block', opacity: '1' }),
    bpanes: new Map([['web', pane]]), app: { wsId: 'selected' }, workspaceHost: 'host-a',
    M: { rectsOverlap }, activeHostID: () => 'host-a', findPane: pred => [pane].find(pred),
    nativeAction: m => { messages.push(JSON.parse(JSON.stringify(m))); return true; } });
  vm.runInContext(source.slice(source.indexOf('const overlayRect ='), source.indexOf('// per-pane state lives')).replaceAll('export ', '') + '; this.publish = publishOverlay;', c);
  const root = (left, top, width, height) => ({ isConnected: true, getBoundingClientRect: () => ({ left, top, width, height }) });
  roots.push(root(10, 10, 80, 80));
  assert.equal(c.publish(), false, 'sidebar popup does not reach native page');
  roots.push(root(600, 300, 320, 190));
  document.activeElement = { closest: selector => { assert.equal(selector, '[data-native-overlay]'); return roots[1]; } };
  assert.equal(c.publish(), true);
  assert.deepEqual(messages, [{ type: 'browserOverlay', hostID: 'host-a', ws: 'selected',
    rects: [{ x: 600, y: 300, width: 320, height: 190 }], focus: true, view: null }]);
  assert.equal(c.publish(), false, 'unchanged rectangles and focus do not republish');
  roots.pop();
  document.activeElement = Object.assign(view, { classList: { contains: s => s === 'bw-view' }, closest: () => null });
  assert.equal(c.publish(), true);
  assert.deepEqual(messages.at(-1), { type: 'browserOverlay', hostID: 'host-a', ws: 'selected', rects: [], focus: false, view: 'web' });
});

test('registered body roots publish movement, collapse and resize without observing terminal output', () => {
  const source = read('browser.js'), observers = [], sizes = [], calls = [];
  const root = { nodeType: 1, matches: () => true }, roots = [root];
  let nativePane = false;
  class Observer {
    constructor(callback) { this.callback = callback; this.targets = []; observers.push(this); }
    observe(target, options) { this.targets.push({ target, options }); }
    disconnect() { this.targets = []; }
  }
  class SizeObserver extends Observer { constructor(callback) { super(callback); sizes.push(this); } }
  const c = vm.createContext({ MutationObserver: Observer, ResizeObserver: SizeObserver,
    document: { body: {}, querySelectorAll: selector => { assert.equal(selector, '[data-native-overlay]'); return roots; } },
    changed: () => true, publishOverlay: () => calls.push('publish'), hasNativePane: () => nativePane,
    watchMain: () => c.syncOverlayWatch() });
  const start = source.indexOf('  const rootMo =', source.indexOf('export function initBrowser'));
  const end = source.indexOf('  // A popup\'s input or first item', start);
  vm.runInContext(source.slice(start, end), c);
  const [rootMo, , registryMo] = observers;
  assert.equal(registryMo.targets.length, 0, 'no native pane needs an overlay registry observer');
  nativePane = true;
  c.syncOverlayWatch();
  assert.equal(registryMo.targets.length, 1);
  assert.equal(calls.length, 1, 'a newly created native pane publishes pre-existing overlay roots');
  assert.deepEqual([...rootMo.targets[0].options.attributeFilter], ['class', 'style', 'hidden']);
  assert.equal(rootMo.targets[0].options.subtree, undefined, 'xterm row changes do not publish overlay geometry');
  rootMo.callback([{ type: 'attributes', attributeName: 'style', target: root }]);
  rootMo.callback([{ type: 'attributes', attributeName: 'hidden', target: root }]);
  sizes[0].callback([]);
  assert.equal(calls.length, 4, 'movement, collapse and size updates all publish');
  roots.length = 0;
  registryMo.callback([{ type: 'childList', target: {}, addedNodes: [], removedNodes: [root] }]);
  assert.equal(rootMo.targets.length, 0, 'removed roots stop being observed');
  assert.equal(calls.length, 5, 'removal releases the cutout');
  nativePane = false;
  c.syncOverlayWatch();
  assert.equal(registryMo.targets.length, 0);
  assert.equal(sizes[0].targets.length, 0);
  assert.equal(calls.length, 6, 'the last native pane withdraws its overlay before observation stops');
});

test('publishOverlay reads pane geometry once per publish and skips overlay scan when no pane is active', () => {
  const source = read('browser.js');
  const messages = [];
  let paneRectReads = 0, overlayQueries = 0;
  let tab = { id: 'web' };
  const view = { getBoundingClientRect: () => { paneRectReads++; return { left: 400, top: 100, width: 800, height: 600 }; } };
  const pane = { native: true, ws: 'selected', view, cur: () => tab };
  const mkRoot = (left, top, width, height) => ({ isConnected: true, getBoundingClientRect: () => ({ left, top, width, height }) });
  const roots = [mkRoot(10, 10, 80, 80), mkRoot(20, 20, 80, 80), mkRoot(600, 300, 320, 190)];
  const document = { querySelectorAll: () => { overlayQueries++; return roots; }, activeElement: null };
  const c = vm.createContext({
    document, getComputedStyle: () => ({ display: 'block', opacity: '1' }),
    bpanes: new Map([['web', pane]]), app: { wsId: 'selected' }, workspaceHost: 'host-a',
    M: { rectsOverlap }, activeHostID: () => 'host-a', findPane: pred => [pane].find(pred),
    nativeAction: m => { messages.push(JSON.parse(JSON.stringify(m))); return true; },
  });
  vm.runInContext(source.slice(source.indexOf('const overlayRect ='), source.indexOf('// per-pane state lives')).replaceAll('export ', '') + '; this.publish = publishOverlay;', c);
  assert.equal(c.publish(), true);
  assert.equal(paneRectReads, 1, '3 overlay roots read the pane rect only once (O(O+P), not O(O*P))');
  assert.equal(overlayQueries, 1);

  // When the pane has no active tab, publishOverlay withdraws the overlay without scanning overlay roots.
  tab = null;
  assert.equal(c.publish(), true);
  assert.equal(overlayQueries, 1, 'withdrawing an overlay skips overlayRects when no pane is active');
  assert.deepEqual(messages.at(-1).rects, []);
  // Subsequent publish while still inactive and already NO_OVERLAY returns immediately.
  assert.equal(c.publish(), false);
  assert.equal(overlayQueries, 1);
});

test('syncOverlayRoots reuses watched roots, drains pending mutations, and avoids childless querySelector', async () => {
  const source = read('browser.js'), observers = [], calls = [];
  let qsaCount = 0, childQueryCalls = 0;
  const r1 = { nodeType: 1, hasAttribute: a => a === 'data-native-overlay', childElementCount: 0, querySelector: () => { childQueryCalls++; return null; } };
  const r2 = { nodeType: 1, hasAttribute: a => a === 'data-native-overlay', childElementCount: 0 };
  const leaf = { nodeType: 1, hasAttribute: () => false, childElementCount: 0, querySelector: () => { childQueryCalls++; return null; } };
  const roots = [r1];
  let pendingRecords = [];
  class Observer {
    constructor(callback) { this.callback = callback; this.targets = []; observers.push(this); }
    observe(target, options) { this.targets.push({ target, options }); }
    disconnect() { this.targets = []; }
    takeRecords() { const out = pendingRecords; pendingRecords = []; return out; }
  }
  const c = vm.createContext({
    MutationObserver: Observer, ResizeObserver: Observer, queueMicrotask,
    document: { body: {}, querySelectorAll: () => { qsaCount++; return [...roots]; } },
    changed: () => true, publishOverlay: () => calls.push('publish'), hasNativePane: () => true,
    watchMain: () => c.syncOverlayWatch(),
  });
  const start = source.indexOf('  const rootMo =', source.indexOf('export function initBrowser'));
  const end = source.indexOf('  // A popup\'s input or first item', start);
  vm.runInContext(source.slice(start, end), c);
  const [, , registryMo] = observers;
  assert.equal(qsaCount, 1);
  // Reuse watched roots without re-querying the DOM.
  assert.deepEqual([...c.readOverlayRoots()], [r1]);
  assert.equal(qsaCount, 1);
  // Childless non-overlay nodes never call querySelector.
  registryMo.callback([{ type: 'childList', target: {}, addedNodes: [leaf], removedNodes: [] }]);
  assert.equal(childQueryCalls, 0);
  assert.equal(qsaCount, 1);
  // Synchronous pending mutation is drained by syncOverlayRoots() and schedules publishOverlay.
  roots.push(r2);
  pendingRecords = [{ type: 'childList', target: {}, addedNodes: [r2], removedNodes: [] }];
  assert.deepEqual([...c.readOverlayRoots()], [r1, r2]);
  assert.equal(qsaCount, 2);
  const beforeMicrotask = calls.length;
  await Promise.resolve();
  assert.equal(calls.length, beforeMicrotask + 1);
});

test('scrollAffectsBrowser ignores xterm and unrelated sibling/self scrolls when watching overlays', () => {
  const source = read('browser.js');
  const start = source.indexOf('  const scrollAffectsBrowser =', source.indexOf('export function initBrowser'));
  const end = source.indexOf('  // Esc in Argo\'s own UI', start);
  class FakeElement {
    constructor(name, children = [], { xterm = false } = {}) {
      this.name = name; this.children = children; this.xterm = xterm;
    }
    closest(sel) { return sel === '.xterm' && this.xterm ? this : null; }
    contains(other) { return other === this || this.children.some(ch => ch.contains(other)); }
  }
  const view = new FakeElement('view');
  const overlayChild = new FakeElement('overlay-child');
  const overlayRoot = new FakeElement('overlay', [overlayChild]);
  const paneHost = new FakeElement('pane-host', [view]);
  const overlayHost = new FakeElement('overlay-host', [overlayRoot]);
  const sidebar = new FakeElement('sidebar');
  const xtermNode = new FakeElement('xterm', [], { xterm: true });
  let scheduled = 0, scrollHandler = null;
  const c = vm.createContext({
    Element: FakeElement,
    overlayWatching: true,
    overlaySent: 'NO',
    NO_OVERLAY: 'NO',
    hasNativePane: () => true,
    app: { wsId: 'w1' },
    bpanes: new Map([['b1', { disposed: false, native: true, ws: 'w1', view }]]),
    syncOverlayRoots: () => [overlayRoot],
    scheduleFrames: () => { scheduled++; },
    window: { addEventListener: (ev, fn) => { if (ev === 'scroll') scrollHandler = fn; } },
  });
  vm.runInContext(source.slice(start, end), c);
  assert.ok(scrollHandler);
  scrollHandler({ target: xtermNode });
  scrollHandler({ target: sidebar });
  scrollHandler({ target: view });
  scrollHandler({ target: overlayRoot });
  scrollHandler({ target: overlayChild });
  assert.equal(scheduled, 0, 'xterm, sidebar, self-view, and self/descendant-overlay scrolls skip scheduleFrames');
  scrollHandler({ target: paneHost });
  assert.equal(scheduled, 1, 'ancestor of native pane view schedules frames');
  scrollHandler({ target: overlayHost });
  assert.equal(scheduled, 2, 'ancestor of watched overlay root schedules frames');
  scrollHandler({ target: {} });
  assert.equal(scheduled, 3, 'non-Element viewport scroll schedules frames');
});
