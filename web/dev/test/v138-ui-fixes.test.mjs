import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { ESC_OWNERS } from '../../js/pane-zoom-model.js';
import { isWorkspaceStatus, normalizeWorkspaceStatus, workspaceStatusLabel } from '../../js/workspace-status-model.js';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');

test('Spec #1: pane-zoom Escape listener guards centerOccluded, dialog/menu/IME, and floating panes', () => {
  for (const sel of ['.floating-terminal', '.floating-terminal-trigger', '#overview', '#settings', '#activity-timeline', '.usage-pop']) {
    assert.ok(ESC_OWNERS.includes(sel), `ESC_OWNERS includes ${sel}`);
  }
  const termSrc = readJS('terminals.js');
  assert.match(termSrc, /if \(e\.key !== 'Escape' \|\| e\.defaultPrevented \|\| !zoomed\.size \|\| centerOccluded\(\) \|\| dialogOpen\(\) \|\| menuOpen\(\) \|\| isImeOwned\(e\) \|\| floating\?\.hasFocus\?\.\(\)\) return;/);
  assert.match(termSrc, /if \(p && !isFloating\(p\) && !isOccluded && p\.ctx === cur\(\) && !el\.hidden && !p\.el\.contains\(document\.activeElement\)\)/);
});

test('Spec #2: AgentChat effort popover binds capture-phase document Escape and Tab focus trap', () => {
  const chatSrc = readJS('agent-chat.js');
  assert.match(chatSrc, /document\.addEventListener\('keydown', this\.onEffortKeyDown, true\);/);
  assert.match(chatSrc, /const kd = this\.onEffortKeyDown;\s*this\.onEffortKeyDown = null;\s*if \(kd && typeof document !== 'undefined'\) document\.removeEventListener\?\.\('keydown', kd, true\);/);
  assert.match(chatSrc, /if \(e\.key === 'Tab' && !e\.defaultPrevented && !e\.metaKey && !e\.ctrlKey && !e\.altKey\)/);
});

test('Spec #3: setWorkspaceStatus dedupes remote-host writes against catalogOf(hostID) so queued reverts execute', async () => {
  const wsSrc = readJS('workspace-status.js');
  const slice = wsSrc.slice(wsSrc.indexOf('export async function setWorkspaceStatus(')).replace('export ', '');
  const puts = [];
  const catalogs = new Map([['host-b', { projects: [], workspaces: [{ id: 'ws-remote', name: 'Remote', status: 'in-progress', hostID: 'host-b' }] }]]);
  let resolveFirst;
  const ctx = vm.createContext({
    writes: new Map(),
    isWorkspaceStatus,
    normalizeWorkspaceStatus,
    workspaceStatusLabel,
    activeHostID: () => 'host-a',
    app: { workspaces: [{ id: 'ws-local', name: 'Local', status: 'todo', hostID: 'host-a' }] },
    catalogOf: (id) => catalogs.get(id) || null,
    noteCatalog: (id, projects, workspaces) => catalogs.set(id, { projects, workspaces }),
    apiFor: (id) => ({
      setWorkspaceStatus: (wsId, st) => new Promise((resolve) => {
        puts.push([id, wsId, st]);
        if (puts.length === 1) resolveFirst = () => resolve({ id: wsId, name: 'Remote', status: st });
        else resolve({ id: wsId, name: 'Remote', status: st });
      }),
    }),
    bus: { emit() {} },
    toast() {},
    toastError() {},
    Promise, Map,
  });
  const fn = vm.runInContext(`${slice}\nsetWorkspaceStatus`, ctx);
  const cachedCardWs = { id: 'ws-remote', name: 'Remote', status: 'in-progress', hostID: 'host-b' };

  // Queue Call 1 ('in-progress' -> 'completed') and Call 2 (revert 'completed' -> 'in-progress') with the same pre-render card object:
  const p1 = fn(cachedCardWs, 'completed', 'host-b');
  const p2 = fn(cachedCardWs, 'in-progress', 'host-b');
  await new Promise(setImmediate);
  assert.equal(puts.length, 1);
  resolveFirst();
  assert.deepEqual(await Promise.all([p1, p2]), [true, true]);
  assert.deepEqual(puts, [
    ['host-b', 'ws-remote', 'completed'],
    ['host-b', 'ws-remote', 'in-progress'],
  ]);
  assert.equal(catalogs.get('host-b').workspaces[0].status, 'in-progress');
});

test('Spec #4: session-start prunes drafts and revokes image objectURLs across workspace-deleted, hosts-removed, workspace-lists, and workspace-list-read', async () => {
  const { SourceTextModule, SyntheticModule } = vm;
  const busMap = new Map();
  const bus = {
    on: (ev, fn) => { if (!busMap.has(ev)) busMap.set(ev, []); busMap.get(ev).push(fn); },
    emit: (ev, p) => { for (const fn of busMap.get(ev) || []) fn(p); },
  };
  const revoked = [];
  let blobSeq = 0;
  const app = { workspaces: [{ id: 'ws-1' }, { id: 'ws-2' }] };
  const h = (sel, attrs = {}, ...kids) => {
    const isNode = (x) => x && typeof x === 'object' && 'tag' in x;
    const realKids = (typeof attrs !== 'object' || attrs === null || Array.isArray(attrs) || isNode(attrs) || typeof attrs === 'string')
      ? [attrs, ...kids]
      : kids;
    const realAttrs = realKids === kids ? attrs : {};
    const listeners = {};
    const el = {
      tag: sel, attrs: realAttrs, children: realKids.flat().filter(Boolean),
      value: '', hidden: false, disabled: false, readOnly: false, inert: false,
      selectionStart: 0, selectionEnd: 0, scrollLeft: 0, scrollWidth: 0, selectedIndex: 0,
      dataset: { ...(realAttrs.dataset || {}) },
      isConnected: true,
      classList: { add() {}, remove() {} },
      setAttribute() {},
      addEventListener: (t, fn) => { (listeners[t] ||= []).push(fn); },
      dispatch: (t, ev = {}) => { for (const fn of listeners[t] || []) fn(ev); },
      replaceChildren(...items) { this.children = items; },
      prepend(...items) { this.children.unshift(...items); },
      setRangeText(txt) { this.value += txt; },
      contains: () => false,
      focus() {},
      click() {},
    };
    if (typeof realAttrs.onclick === 'function') el.onclick = realAttrs.onclick;
    return el;
  };
  const context = vm.createContext({
    URL: {
      createObjectURL: () => `blob:test-${++blobSeq}`,
      revokeObjectURL: (u) => revoked.push(u),
    },
    Map, Set, Array, JSON, Promise, String, Boolean,
  });
  const stubs = {
    './util.js': { h, bus, cliLabel: (x) => x, modKey: '⌘', icon: () => h('svg') },
    './host-client.js': { activeHostID: () => 'host-a', sameHostID: (a, b) => String(a || '').toLowerCase() === String(b || '').toLowerCase() },
    './state.js': { app },
    './clis.js': { groupProfiles: () => [{ header: 'Claude', items: [{ name: 'claude', available: true }] }], lastCLI: () => ({ name: 'claude' }), levelBlocked: () => '', profileTitle: () => 'claude' },
    './autonomy.js': { AUTONOMY: [{ id: 'full', label: '全权', hint: '' }], levelOf: () => ({ hint: '' }) },
    './profiles-cache.js': { cachedProfiles: () => [{ name: 'claude', available: true }], refreshProfiles: async () => [{ name: 'claude', available: true }] },
    './ime.js': { createImeGuard: () => ({ composing: false, ownsKeyDown: () => false }), bindImeGuard: () => () => {} },
    './clip-model.js': { PASTE_IMAGE_TYPES: ['image/png'], PASTE_IMAGE_MAX: 4 },
    './delivery-model.js': { cleanText: String },
    './images.js': { viewImage() {} },
  };
  const synth = (spec, obj) => new SyntheticModule(Object.keys(obj), function () {
    for (const [k, v] of Object.entries(obj)) this.setExport(k, v);
  }, { context, identifier: spec });
  const mod = new SourceTextModule(readJS('session-start.js'), { context, identifier: 'session-start.js' });
  await mod.link(async (spec) => synth(spec, stubs[spec]));
  await mod.evaluate();

  const makeDraft = (hostID, wsID) => {
    const box = mod.namespace.sessionStart({
      hostID, wsID, ctx: 'root:/repo', cwd: '/repo', recent: [],
      launch: async () => false, valid: () => true, done() {}, configure() {},
    });
    const ta = box.children.find((c) => c.tag?.startsWith('textarea'));
    ta.dispatch('paste', {
      preventDefault() {}, stopPropagation() {},
      clipboardData: { files: [{ name: 'a.png', type: 'image/png', size: 128 }], getData: () => `draft-${hostID}-${wsID}` },
    });
    return { box, ta };
  };

  makeDraft('host-a', 'ws-1');
  makeDraft('host-a', 'ws-2');
  makeDraft('host-b', 'ws-remote');
  makeDraft('host-c', 'ws-bg-gone');
  assert.equal(revoked.length, 0);

  // 1. workspace-deleted revokes blob and clears restored workspace draft:
  bus.emit('workspace-deleted', { hostID: 'host-a', wsID: 'ws-1' });
  assert.deepEqual(revoked, ['blob:test-1']);
  const reopened1 = mod.namespace.sessionStart({
    hostID: 'host-a', wsID: 'ws-1', ctx: 'root:/repo', cwd: '/repo', recent: [],
    launch: async () => false, valid: () => true, done() {}, configure() {},
  });
  assert.equal(reopened1.children.find((c) => c.tag?.startsWith('textarea')).value, '');

  // 2. workspace-lists prunes absent active-host workspace ws-2:
  app.workspaces = [{ id: 'ws-other' }];
  bus.emit('workspace-lists');
  assert.deepEqual(revoked, ['blob:test-1', 'blob:test-2']);

  // 3. workspace-list-read prunes absent background-host workspace ws-bg-gone:
  bus.emit('workspace-list-read', { hostID: 'host-c', workspaces: [{ id: 'ws-c-live' }] });
  assert.deepEqual(revoked, ['blob:test-1', 'blob:test-2', 'blob:test-4']);

  // 4. hosts-removed prunes removed remote host-b:
  bus.emit('hosts-removed', ['HOST-B']);
  assert.deepEqual(revoked, ['blob:test-1', 'blob:test-2', 'blob:test-4', 'blob:test-3']);
});
