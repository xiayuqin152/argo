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
  const end = source.indexOf("  window.addEventListener('resize', publishOverlay)", start);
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
