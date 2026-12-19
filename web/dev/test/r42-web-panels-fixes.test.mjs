// Regression tests for r42 Web JS bugs B25–B32:
//   B25: rich-markdown-model.js serializer block-0 adjacency / newline glue
//   B26: file-view.js FilePane.save() clean guard + 409 conflict reload DOM sync
//   B27: browser.js demo recording host switch, cross-host stop routing, liveSteps cleanup
//   B28: review.js async bridge handlers & compareDialog onLate/fetchRefs host/workspace guards
//   B30: browser.js HostScopedSet preservation on sleeping event
//   B31: browser.js host+workspace-scoped hiddenDownloads
//   B32: review.js pane-head commit notice without false repo-not-in-context toast
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { parseRichMarkdown, richSchema } from '../../js/rich-markdown-model.js';
import { EditorState, Fragment, setBlockType } from '../../vendor/rich-markdown/rich-markdown.mjs';
import { HostScopedMap, HostScopedSet, setHostDirectory, setActiveHost, activeHostID } from '../../js/host-client.js';
import * as browserModel from '../../js/browser-model.js';
import * as reviewFormat from '../../js/review-format.js';
import { dispatchNotes } from '../../js/review-send.js';
import * as contexts from '../../js/contexts.js';
import { fixture as fileFixture, flush as fileFlush } from './support/file-browser-fixture.mjs';
import { TextEditModel, applySourceInput } from '../../js/text-edit-model.js';

const JS_DIR = fileURLToPath(new URL('../../js', import.meta.url));
const readJs = (name) => fs.readFileSync(path.join(JS_DIR, name), 'utf8');
const sliceBetween = (src, start, end) => {
  const a = src.indexOf(start);
  const b = src.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, `missing slice marker: ${start}`);
  return src.slice(a, b);
};
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};

// ---------------- B25: rich-markdown-model.js ----------------

test('B25: inserting blocks before block 0 separates them with a blank line and deleting block 0 adds no leading blanks', () => {
  // Code block before paragraph 0
  const m1 = parseRichMarkdown('Hello world\n');
  const codeNode = richSchema.node('code_block', { language: 'js' }, richSchema.text('x = 1'));
  const docWithCode = m1.doc.copy(Fragment.fromArray([codeNode, m1.doc.firstChild]));
  const outCode = m1.serialize(docWithCode);
  assert.equal(outCode, '```js\nx = 1\n```\n\nHello world\n');
  assert.deepEqual(
    parseRichMarkdown(outCode).doc.content.content.map((n) => n.type.name),
    ['code_block', 'paragraph'],
  );

  // Heading before paragraph 0
  const headingNode = richSchema.node('heading', { level: 1 }, richSchema.text('Title'));
  const outHeading = m1.serialize(m1.doc.copy(Fragment.fromArray([headingNode, m1.doc.firstChild])));
  assert.equal(outHeading, '# Title\n\nHello world\n');
  assert.deepEqual(
    parseRichMarkdown(outHeading).doc.content.content.map((n) => n.type.name),
    ['heading', 'paragraph'],
  );

  // Paragraph before heading 0
  const m2 = parseRichMarkdown('# Title\n');
  const intro = richSchema.node('paragraph', null, richSchema.text('Intro'));
  assert.equal(m2.serialize(m2.doc.copy(Fragment.fromArray([intro, m2.doc.firstChild]))), 'Intro\n\n# Title\n');

  // Deleting block 0 does not prepend spurious blank lines from block 1's old r.before
  const m3 = parseRichMarkdown('# First\n\nSecond\n');
  const st3 = EditorState.create({ doc: m3.doc });
  assert.equal(m3.serialize(st3.tr.delete(0, st3.doc.firstChild.nodeSize).doc), 'Second\n');

  // Converting heading 0 -> paragraph before a single-newline paragraph inserts a blank line so paragraphs stay distinct
  const m4 = parseRichMarkdown('# Heading\nBody\n');
  let st4 = EditorState.create({ doc: m4.doc });
  setBlockType(richSchema.nodes.paragraph)(st4, (tr) => { st4 = st4.apply(tr); });
  const converted = m4.serialize(st4.doc);
  assert.equal(converted, 'Heading\n\nBody\n');
  assert.equal(parseRichMarkdown(converted).doc.childCount, 2);

  // In-place text edit of heading 0 keeps original single-newline separator with block 1
  const edited = m4.serialize(EditorState.create({ doc: m4.doc }).tr.insertText('!', 8).doc);
  assert.equal(edited, '# Heading!\nBody\n');
});

// ---------------- B26: file-view.js ----------------

test('B26: FilePane.save skips clean non-overwrite saves and re-renders DOM when 409 reloads a clean draft', async (t) => {
  const f = await fileFixture({ realPanes: true });
  const pane = f.view.openFileView({ ws: 'ws-a', path: '/fixture/repo-a/doc.md', ctx: 'root:/fixture/repo-a' });
  t.after(() => pane.dispose({ closed: true }));
  pane.edit = new TextEditModel({ text: 'v1', revision: 'r1' });
  pane.applySourceInput = applySourceInput;
  pane.rich = false;
  pane.source = true;
  pane.render();
  assert.equal(pane.sourceInput.value, 'v1');

  // Clean Cmd+S does not issue a redundant PUT.
  const saves = () => f.reads.filter((r) => r.kind === 'save');
  assert.equal(await pane.save(), true);
  assert.equal(saves().length, 0);

  // User edits, triggers save, then undoes back to v1 while PUT is in flight.
  pane.sourceInput.input('v1 edit');
  assert.equal(pane.edit.dirty, true);
  const saving = pane.save();
  assert.equal(saves().length, 1);
  pane.sourceInput.input('v1');
  assert.equal(pane.edit.dirty, false);
  assert.equal(pane.sourceInput.value, 'v1');

  // Server replies 409 with Agent's v2 / r2 snapshot -> model reloads cleanly AND DOM re-renders v2.
  const conflict = Object.assign(new Error('文件已被修改'), {
    status: 409,
    body: { current: { text: 'agent v2', revision: 'r2' } },
  });
  saves()[0].reject(conflict);
  assert.equal(await saving, false);
  assert.equal(pane.edit.base.revision, 'r2');
  assert.equal(pane.edit.draft, 'agent v2');
  assert.equal(pane.edit.dirty, false);
  assert.equal(pane.edit.remote, null);
  assert.equal(pane.text, 'agent v2');
  assert.equal(pane.sourceInput.value, 'agent v2', 'textarea DOM must sync with reloaded r2 snapshot');
  assert.match(pane.statusEl.textContent, /文件已更新，已重新加载/);

  // Next keystroke builds on v2 rather than stale v1.
  pane.sourceInput.input('agent v2 + user');
  assert.equal(pane.edit.draft, 'agent v2 + user');
  assert.equal(pane.edit.dirty, true);

  // When draft IS dirty and 409 arrives, conflict bar is shown and dirty draft is kept intact.
  const saving2 = pane.save();
  saves()[1].reject(Object.assign(new Error('文件已被修改'), {
    status: 409,
    body: { current: { text: 'agent v3', revision: 'r3' } },
  }));
  assert.equal(await saving2, false);
  assert.equal(pane.edit.base.revision, 'r2');
  assert.equal(pane.edit.remote.revision, 'r3');
  assert.equal(pane.edit.draft, 'agent v2 + user');
  assert.equal(pane.sourceInput.value, 'agent v2 + user');
  assert.equal(pane.conflictBar.hidden, false);
  assert.match(pane.statusEl.textContent, /保存失败：文件已被修改；草稿已保留/);
  await fileFlush();
});

// ---------------- B27, B30, B31: browser.js ----------------

function makeBrowserHarness() {
  setHostDirectory([{ id: 'host-a' }, { id: 'host-b' }]);
  setActiveHost('host-a');
  const src = readJs('browser.js');
  const posts = [];
  const toasts = [];
  const winListeners = new Map();
  const docListeners = new Map();
  const makeEl = (tag = 'div', attrs = {}, ...children) => {
    const el = {
      tag,
      hidden: false,
      disabled: false,
      textContent: '',
      style: {},
      dataset: {},
      attrs: {},
      children: [],
      removed: false,
      classList: {
        set: new Set(),
        toggle(k, v) { if (v) this.set.add(k); else this.set.delete(k); },
        contains(k) { return this.set.has(k); },
      },
      setAttribute(k, v) { this.attrs[k] = String(v); },
      getBoundingClientRect: () => ({ left: 10, right: 100, top: 10, bottom: 30, width: 90, height: 20 }),
      contains: () => false,
      focus() {},
      remove() { this.removed = true; },
      replaceChildren(...items) { this.children = items.flat(Infinity).filter(Boolean); },
      append(...items) { this.children.push(...items.flat(Infinity).filter(Boolean)); },
    };
    if (attrs && typeof attrs === 'object' && !('tag' in attrs) && !Array.isArray(attrs)) {
      Object.assign(el, attrs);
    } else if (attrs !== undefined) {
      el.children.push(attrs);
    }
    el.append(...children);
    return el;
  };
  const addL = (map, type, fn) => { if (!map.has(type)) map.set(type, new Set()); map.get(type).add(fn); };
  const remL = (map, type, fn) => { map.get(type)?.delete(fn); };

  const sandbox = {
    M: browserModel,
    HostScopedMap,
    HostScopedSet,
    activeHostID,
    activeClient: () => ({ hostID: activeHostID() }),
    app: { wsId: 'w1', ui: { ctx: 'ctx', browser: {} }, settings: {} },
    h: makeEl,
    console,
    setTimeout,
    clearTimeout,
    innerWidth: 1200,
    innerHeight: 800,
    window: {
      addEventListener: (t, fn) => addL(winListeners, t, fn),
      removeEventListener: (t, fn) => remL(winListeners, t, fn),
    },
    document: {
      hidden: false,
      activeElement: null,
      body: makeEl('body'),
      getElementById: () => null,
      addEventListener: (t, fn) => addL(docListeners, t, fn),
      removeEventListener: (t, fn) => remL(docListeners, t, fn),
    },
    inShell: () => true,
    shellHas: () => true,
    SHELL_CAP: { browserDownloads: 'browserDownloads', browserReopen: 'browserReopen', browserProblems: 'browserProblems' },
    shellUpgradeToast: (x) => x,
    nativePost: (msg) => { posts.push(JSON.parse(JSON.stringify(msg))); return true; },
    toast: (msg, kind) => toasts.push({ msg, kind }),
    toastError: (prefix, err) => toasts.push({ msg: prefix + err.message, kind: 'err' }),
    defaultDemoName: (title, url) => (title ? `demo:${title}` : `demo:${url || ''}`),
    stepDescription: (s) => s.action || 'step',
    saveUiNow: () => {},
    refreshTabs: () => {},
    scheduleFrames: () => {},
    watchMain: () => {},
    resetBrowserControl: () => {},
    closeHistoryPopover: () => {},
    closeProblemsPopover: () => {},
    handleRemoteChooser: () => false,
    multiHost: () => true,
    hostView: (id) => ({ name: id }),
    focusCurrent: () => {},
    BrowserConnection: class { start() {} close() {} },
    onBrowserState: () => {},
    onEvent: () => {},
    scheduleBadges: () => {},
    pickTarget: () => ({ id: 'agent-pane' }),
    reviewDemoCalls: 0,
    reviewDemo: () => { sandbox.reviewDemoCalls++; },
    sendDemo: () => {},
    // Module-level state mirrors from browser.js
    workspace: 'w1',
    workspaceHost: 'host-a',
    tabs: [{ id: 't1', ws: 'w1', title: 'HostA Page', url: 'https://a.example/' }],
    groups: [],
    host: null,
    revision: 0,
    pushed: true,
    tabsSig: null,
    known: new HostScopedSet(),
    activity: new HostScopedMap(),
    actionCues: new HostScopedMap(),
    snapshots: new HostScopedMap(),
    downloads: new HostScopedMap(),
    assistance: new HostScopedMap(),
    histories: new HostScopedMap(),
    zooms: new HostScopedMap(),
    loadErrors: new HostScopedMap(),
    bpanes: new HostScopedMap(),
    nativeFocus: new Map(),
    problems: new Map(),
    problemListWanted: null,
    lastPointerPane: null,
    lastMine: null,
    picking: null,
    expiryTimer: 0,
    closedWeb: [],
    sock: null,
    groupCloseRequests: new Map(),
    sendingDownloads: new Map(),
    dismiss: () => {},
    badges: () => {},
    renderAllCalls: 0,
    renderAll: () => { sandbox.renderAllCalls++; },
    findPane: (pred) => [...sandbox.bpanes.values()].find(pred) || null,
    tabById: (id) => sandbox.tabs.find((t) => t.id === id) || null,
    deadFocus: () => false,
  };

  const parts = [
    // B30 sleeping declaration
    sliceBetween(src, '// FT65-02: tabs whose page', '\nlet historyPopover'),
    // B27 recording + stoppingDemos + pendingDemos + stopRecording + detachRecording
    sliceBetween(src, 'let recording = null;', '\n// S1 / BUG-08'),
    // nativeAction / nativeBrowser
    sliceBetween(src, 'function nativeAction(', '\n// One bounded close'),
    // BrowserPane subset: renderDownloads, toggleRecord, dispose
    `class FakePane {\n${sliceBetween(src, '  toggleRecord() {', '\n  toggleGrant()')}\n${sliceBetween(src, '  renderDownloads() {', '\n  onTabKey(')}\n${sliceBetween(src, '  dispose({ closed =', '\n}\nregisterPaneType(')}\n}`,
    // retireHost
    sliceBetween(src, 'export function retireHost(', '\nconst renderPanes =').replace(/^export /gm, ''),
    // B31 hiddenDownloads + downloadAction
    sliceBetween(src, '// Rows the user cleared', '\n// B-08 / FT42-01'),
    // B27 onDemo + showLiveSteps
    sliceBetween(src, 'function onDemo(ev) {', '\n// FT127-01 ①'),
    // syncWorkspace
    sliceBetween(src, 'function syncWorkspace() {', '\nexport function initBrowser()'),
    // onNativeBrowser
    sliceBetween(src, 'export function onNativeBrowser(ev) {', '\nexport const paneCount =').replace(/^export /gm, ''),
  ];

  const ctx = vm.createContext(sandbox);
  vm.runInContext(
    `${parts.join('\n')}\n` +
    `globalThis.__api = {\n` +
    `  get recording() { return recording; },\n` +
    `  set recording(v) { recording = v; },\n` +
    `  get liveSteps() { return liveSteps; },\n` +
    `  sleeping, pendingDemos, stoppingDemos, hiddenDownloads, downloads, bpanes,\n` +
    `  stopRecording, detachRecording, retireHost, onDemo, showLiveSteps, syncWorkspace, onNativeBrowser, downloadAction, FakePane,\n` +
    `};`,
    ctx,
    { filename: 'web/js/browser.js' },
  );

  return {
    api: sandbox.__api,
    sandbox,
    posts,
    toasts,
    winListeners,
    docListeners,
    makeEl,
    listenerCounts: () => ({
      winResize: winListeners.get('resize')?.size || 0,
      docPointer: docListeners.get('pointerdown')?.size || 0,
      docKeydown: docListeners.get('keydown')?.size || 0,
    }),
  };
}

test('B27: switching hosts during demo recording routes stop to origin host, saves demo, closes liveSteps, and unblocks new host', () => {
  const h = makeBrowserHarness();
  const { api, sandbox, posts, toasts, makeEl } = h;
  const paneA = Object.assign(Object.create(api.FakePane.prototype), {
    id: 'pA', key: 'browser:pA', hostID: 'host-a', ws: 'w1', native: true, disposed: false,
    st: { tab: 't1' }, demoStepsBtn: makeEl('button'),
    frame: () => ({ visible: true }),
    cur: () => sandbox.tabs[0],
    findUI: { close() {} }, ro: { disconnect() {} }, el: makeEl('div'),
    cancelReloadHold() {}, sendFrame() {}, closeSuggestions() {},
  });
  api.bpanes.bound('host-a').set('pA', paneA);

  // Start recording on Host A, add two steps, open liveSteps popover, delete step 0.
  assert.equal(api.onNativeBrowser({
    type: 'demo', hostID: 'host-a', ws: 'w1', tab: 't1', active: true, count: 1, index: 0, step: { action: 'click' },
  }), true);
  assert.equal(api.recording.hostID, 'host-a');
  assert.equal(api.recording.title, 'HostA Page');

  api.showLiveSteps(paneA);
  assert.equal(api.liveSteps.pane, 'browser:pA');
  assert.deepEqual(h.listenerCounts(), { winResize: 1, docPointer: 1, docKeydown: 1 });
  api.recording.deleted.add(0);

  // Switch host A -> B (retireHost + setActiveHost + syncWorkspace).
  api.retireHost('host-a');
  assert.equal(api.recording, null, 'recording must clear immediately on leaving host A');
  assert.equal(api.liveSteps, null, 'liveSteps popover must close on leaving host A');
  assert.deepEqual(h.listenerCounts(), { winResize: 0, docPointer: 0, docKeydown: 0 }, 'all popover listeners cleaned up');
  assert.deepEqual(posts.filter((p) => p.op === 'record'), [
    { type: 'browser', hostID: 'host-a', op: 'record', ws: 'w1', tab: 't1', on: false },
  ]);

  setActiveHost('host-b');
  api.syncWorkspace();
  sandbox.tabs = [{ id: 't1', ws: 'w1', title: 'HostB Page', url: 'https://b.example/' }];

  // Host B can immediately start its own recording while Host A's stop is still in flight.
  const paneB = Object.assign(Object.create(api.FakePane.prototype), {
    id: 'pB', key: 'browser:pB', hostID: 'host-b', ws: 'w1', native: true, disposed: false,
    st: { tab: 't1' }, demoStepsBtn: makeEl('button'),
    frame: () => ({ visible: true }),
    cur: () => sandbox.tabs[0],
  });
  api.bpanes.bound('host-b').set('pB', paneB);
  paneB.toggleRecord();
  assert.equal(posts.at(-1).hostID, 'host-b');
  assert.equal(posts.at(-1).on, true);
  assert.equal(api.onNativeBrowser({
    type: 'demo', hostID: 'host-b', ws: 'w1', tab: 't1', active: true, count: 1, index: 0, step: { action: 'fill' },
  }), true);
  assert.equal(api.recording.hostID, 'host-b');

  // Stale active:true event from Host A is rejected and cannot clobber Host B.
  assert.equal(api.onNativeBrowser({
    type: 'demo', hostID: 'host-a', ws: 'w1', tab: 't1', active: true, count: 2, index: 1, step: { action: 'click' },
  }), false);
  assert.equal(api.recording.hostID, 'host-b');

  // Delayed stop event from Host A is accepted, saved under Host A with deleted steps & title, and leaves Host B untouched.
  const reviewBefore = sandbox.reviewDemoCalls;
  const renderBefore = sandbox.renderAllCalls;
  assert.equal(api.onNativeBrowser({
    type: 'demo', hostID: 'host-a', ws: 'w1', tab: 't1', active: false,
    demo: { url: 'https://a.example/', steps: [{ action: 'click' }, { action: 'fill' }] },
  }), true);
  assert.equal(api.recording.hostID, 'host-b', 'delayed Host A stop must not clear Host B recording');
  assert.equal(sandbox.reviewDemoCalls, reviewBefore, 'must not open Host A review dialog on Host B');
  assert.equal(sandbox.renderAllCalls, renderBefore, 'must not trigger Host B renderAll');
  const savedA = api.pendingDemos.bound('host-a').get('w1');
  assert.ok(savedA, 'Host A demo saved into pendingDemos.bound(host-a)');
  assert.equal(savedA.name, 'demo:HostA Page', 'uses stashed Host A title, not Host B title');
  assert.equal(savedA.deleted.has(0), true, 'preserves deleted step marks from Host A');
  assert.equal(savedA.target, null, 'does not retain retired Host A pane target');
  assert.equal(api.pendingDemos.bound('host-b').get('w1'), undefined);
  assert.equal(toasts.length, 0);

  // Disposing a recording pane also closes its liveSteps popover and cleans up listeners.
  api.showLiveSteps(paneB);
  assert.deepEqual(h.listenerCounts(), { winResize: 1, docPointer: 1, docKeydown: 1 });
  paneB.findUI = { close() {} }; paneB.ro = { disconnect() {} }; paneB.el = makeEl('div');
  paneB.cancelReloadHold = () => {}; paneB.sendFrame = () => {};
  paneB.dispose();
  assert.equal(api.liveSteps, null);
  assert.deepEqual(h.listenerCounts(), { winResize: 0, docPointer: 0, docKeydown: 0 });
});

test('B30: browser sleeping event mutates HostScopedSet in place without cross-host bleed or same-host badge loss', () => {
  const { api, sandbox } = makeBrowserHarness();
  assert.equal(api.sleeping instanceof HostScopedSet, true);

  // Sleeping event on Host A populates Host A's bucket and preserves HostScopedSet instance.
  assert.equal(api.onNativeBrowser({ type: 'sleeping', hostID: 'host-a', ws: 'w1', tabs: ['t1', 't2'] }), true);
  assert.equal(api.sleeping instanceof HostScopedSet, true);
  assert.equal(api.sleeping.has('t1'), true);
  assert.equal(api.sleeping.has('t2'), true);

  // Switching to Host B isolates sleeping set: same tab ID 't1' is NOT sleeping on Host B.
  setActiveHost('host-b');
  api.syncWorkspace();
  assert.equal(api.sleeping.has('t1'), false);
  assert.equal(api.onNativeBrowser({ type: 'sleeping', hostID: 'host-b', ws: 'w1', tabs: ['t9'] }), true);
  assert.equal(api.sleeping.has('t9'), true);
  assert.equal(api.sleeping.has('t1'), false);

  // Returning to Host A (and switching same-host w1 -> w2 -> w1 without browser pane) retains Host A's sleeping tabs.
  setActiveHost('host-a');
  api.syncWorkspace();
  assert.equal(api.sleeping.has('t1'), true);
  assert.equal(api.sleeping.has('t9'), false);
  sandbox.app.wsId = 'w2';
  api.syncWorkspace();
  sandbox.app.wsId = 'w1';
  api.syncWorkspace();
  assert.equal(api.sleeping.has('t1'), true, 'same-host round-trip preserves sleeping tab badge');

  // Next sleeping update on Host A replaces Host A's bucket without touching Host B.
  assert.equal(api.onNativeBrowser({ type: 'sleeping', hostID: 'host-a', ws: 'w1', tabs: ['t2'] }), true);
  assert.equal(api.sleeping.has('t1'), false);
  assert.equal(api.sleeping.has('t2'), true);
  assert.equal(api.sleeping.bound('host-b').has('t9'), true);
});

test('B31: hiddenDownloads is scoped per host and workspace so clearing d1/seq:1 does not hide other workspaces or hosts', () => {
  const { api, makeEl } = makeBrowserHarness();
  const mkRow = (id, ws, name) => ({ id, ws, tab: 't1', name, state: 'completed', agent: true });
  api.downloads.bound('host-a').set('w1:d1', mkRow('d1', 'w1', 'a-w1.csv'));
  api.downloads.bound('host-a').set('w1:seq:1', mkRow('seq:1', 'w1', 'a-w1-persisted.csv'));
  api.downloads.bound('host-a').set('w2:d1', mkRow('d1', 'w2', 'a-w2.csv'));
  api.downloads.bound('host-a').set('w2:seq:1', mkRow('seq:1', 'w2', 'a-w2-persisted.csv'));
  api.downloads.bound('host-b').set('w1:d1', mkRow('d1', 'w1', 'b-w1.csv'));
  api.downloads.bound('host-b').set('w1:seq:1', mkRow('seq:1', 'w1', 'b-w1-persisted.csv'));

  const makePane = (id, hostID, ws) => {
    const p = Object.assign(Object.create(api.FakePane.prototype), {
      id, hostID, ws, downloadBar: makeEl('div'), downloadSig: '', cur: () => ({ id: 't1' }),
    });
    api.bpanes.bound(hostID).set(id, p);
    p.renderDownloads();
    return p;
  };

  const pAw1 = makePane('pAw1', 'host-a', 'w1');
  const pAw2 = makePane('pAw2', 'host-a', 'w2');
  const pBw1 = makePane('pBw1', 'host-b', 'w1');
  assert.equal(pAw1.downloadBar.children.length, 2);
  assert.equal(pAw2.downloadBar.children.length, 2);
  assert.equal(pBw1.downloadBar.children.length, 2);

  // Clear d1 and seq:1 in host-a / w1.
  api.downloadAction('d1', 'clear', { id: 't1' }, 'w1', 'host-a');
  api.downloadAction('seq:1', 'clear', { id: 't1' }, 'w1', 'host-a');
  pAw2.renderDownloads();
  pBw1.renderDownloads();

  assert.equal(pAw1.downloadBar.hidden, true, 'cleared rows hidden in host-a/w1');
  assert.equal(pAw1.downloadBar.children.length, 0);
  assert.equal(pAw2.downloadBar.hidden, false, 'same IDs remain visible in host-a/w2');
  assert.equal(pAw2.downloadBar.children.length, 2);
  assert.equal(pBw1.downloadBar.hidden, false, 'same IDs remain visible in host-b/w1');
  assert.equal(pBw1.downloadBar.children.length, 2);
});

// ---------------- B28 & B32: review.js ----------------

function makeReviewHarness() {
  const original = readJs('review.js').replace("import('./change-view.js')", "Promise.resolve(changeView)");
  const changes = [];
  const code = original.replace(/^import .*$/gm, '').replace(/^export /gm, '');
  let currentHost = 'host-a';
  const workspaces = {
    'host-a': { 'ws-a': { id: 'ws-a', roots: [{ path: '/repo/a', git: { branch: 'feat-a' } }] } },
    'host-b': { 'ws-b': { id: 'ws-b', roots: [{ path: '/repo/b', git: { branch: 'feat-b' } }] } },
  };
  const app = {
    wsId: 'ws-a',
    get ws() { return workspaces[currentHost]?.[app.wsId] || { id: app.wsId, roots: [] }; },
    ui: { ctx: 'root:/repo/a' },
    terms: new Map([['t1', { id: 't1', agent: { run: 'run-a' }, alive: true, cwd: '/repo/a' }]]),
    agents: new Map([['run-a', { run: 'run-a', terminal: 't1', profile: 'claude', cwd: '/repo/a', status: 'idle' }]]),
    profiles: [{ name: 'claude', engine: 'claude', available: true }],
  };
  const listeners = new Map();
  const confirmed = [], prepared = [];
  const toasts = [];
  const storeData = new Map();
  const fetchCalls = [];
  const defaultBaseCalls = [];
  const looseCalls = [];
  const looseDeletes = [];
  const looseNodes = [];
  const focusedTerms = [];
  const openInWsEvents = [];
  const modals = [];
  const makeEl = (tag = 'div', attrs = {}, ...children) => {
    const el = {
      tag,
      value: '',
      checked: false,
      hidden: false,
      disabled: false,
      textContent: '',
      isConnected: true,
      children: [],
      addEventListener() {},
      toggleAttribute() {},
      focus() {},
      replaceChildren(...items) { this.children = items.flat(Infinity).filter(Boolean); },
      querySelector: () => ({ disabled: false }),
      append(...items) { this.children.push(...items.flat(Infinity).filter(Boolean)); },
    };
    if (attrs && typeof attrs === 'object' && !('tag' in attrs) && !Array.isArray(attrs)) Object.assign(el, attrs);
    else if (attrs !== undefined) el.children.push(attrs);
    el.append(...children);
    return el;
  };
  const bus = {
    on(name, fn) {
      if (!listeners.has(name)) listeners.set(name, new Set());
      listeners.get(name).add(fn);
      return () => listeners.get(name)?.delete(fn);
    },
    emit(name, payload) {
      if (name === 'open-in-workspace') openInWsEvents.push(payload);
      for (const fn of [...(listeners.get(name) || [])]) fn(payload);
    },
  };
  const noop = () => {};
  let deliverImpl = async () => ({ ok: true });
  let reviewFetchImpl = async () => ({ fetched: ['origin/main'] });
  const focusRef = () => ({ hostID: currentHost, wsID: app.wsId });
  const stillFocused = (ref) => !!ref && ref.hostID === currentHost && ref.wsID === app.wsId;

  const sandbox = {
    changeView: { openGitChanges: (source, repos) => changes.push({source, repos}) },
    dispatchNotes, newAttemptID: () => 'request-1',
    console, setTimeout, clearTimeout,
    document: { querySelector: () => null, querySelectorAll: (sel) => (sel === '.rv-loose' ? looseNodes : []), head: { append: noop } },
    h: makeEl,
    icon: () => makeEl('svg'),
    bus,
    cliLabel: (x) => x,
    store: {
      get: (k, fb) => (storeData.has(k) ? storeData.get(k) : fb),
      set: (k, v) => storeData.set(k, v),
    },
    asset: (x) => x,
    ensureStylesheet: noop,
    stamp: (el) => el,
    api: {
      reviewDefaultBase: async () => { throw new Error('must not call live api.reviewDefaultBase'); },
      reviewFetch: async () => { throw new Error('must not call live api.reviewFetch'); },
    },
    apiFor: (hostID) => ({
      sendReviewNotes: async data => { prepared.push({hostID, data}); return { text: 'check this' }; },
      confirmReviewSend: async data => { confirmed.push({hostID, data}); },
      reviewDefaultBase: async (wsId, repo) => { defaultBaseCalls.push({ hostID, wsId, repo }); return { base: 'origin/main' }; },
      reviewFetch: async (wsId, body) => { fetchCalls.push({ hostID, wsId, body }); return reviewFetchImpl(hostID, wsId, body); },
      reviewLoose: async (wsId, run) => {
        looseCalls.push({ hostID, wsId, run });
        return { dir: '/repo/a', files: [{ name: 'scratch.txt', size: 12, mtime: '2026-12-18T00:00:00Z' }] };
      },
      reviewLooseDelete: async (wsId, run, name) => {
        looseDeletes.push({ hostID, wsId, run, name });
      },
    }),
    app,
    loadProfiles: async () => app.profiles,
    focusRef,
    stillFocused,
    storageSlot: (prefix, hostID, id = '') => (id === '' ? `${prefix}.${hostID}` : `${prefix}.${hostID}.${id}`),
    noRepoToast: (msg) => toasts.push({ msg, kind: 'warn' }),
    register: noop, runCommand: noop, getCommand: noop, commandSource: () => '',
    modal: (opts) => {
      const d = deferred();
      const rec = {
        opts,
        background: false,
        closed: false,
        ctl: {
          box: makeEl('div'),
          get background() { return rec.background; },
          close(v) {
            if (rec.closed) return;
            rec.closed = true;
            d.resolve(v);
            opts.onDispose?.(v);
          },
        },
        resolve: (v) => { d.resolve(v); opts.onDispose?.(v); },
      };
      modals.push(rec);
      opts.init?.(rec.ctl);
      return d.promise;
    },
    toast: (msg, kind = '', opts = {}) => toasts.push({ msg, kind, opts }),
    toastError: (prefix, e, opts = {}) => toasts.push({ msg: prefix + (e?.message || e), kind: opts.kind || 'err' }),
    confirmDialog: async () => true,
    showError: (el, e) => { el.textContent = String(e?.message || e); },
    extendSidebar: noop,
    drawerExtras: [], drawerSections: [], endedExtras: [],
    effectiveCwd: (a) => a.cwd,
    contextOfRun: () => app.ui.ctx,
    contextTerminals: () => [...app.terms.values()],
    focusTerminal: (id) => focusedTerms.push(id),
    statusText: () => '空闲',
    paneChips: [],
    allPanes: () => [],
    deliverableAgents: () => [...app.agents.values()],
    targetKey: (a) => a.run || a.terminal,
    sinceOf: () => 0,
    deliver: (opts) => deliverImpl(opts),
    draftInsert: () => true,
    ...contexts,
    F: reviewFormat,
  };

  vm.runInNewContext(
    `${code}\nglobalThis.__review = { compareDialog, openReview, pickAgentDialog, handoffDialog, sendReviewNotes, looseSection, removeLoose };`,
    sandbox,
    { filename: 'web/js/review.js' },
  );

  return {
    api: sandbox.__review,
    app, bus, confirmed, prepared, changes, toasts, storeData, fetchCalls, defaultBaseCalls, looseCalls, looseDeletes, looseNodes, focusedTerms, openInWsEvents, modals,
    setDeliver: (fn) => { deliverImpl = fn; },
    setReviewFetch: (fn) => { reviewFetchImpl = fn; },
    switchHost: (hostID, wsId, ctx) => {
      currentHost = hostID;
      app.wsId = wsId;
      app.ui.ctx = ctx;
      bus.emit('host');
    },
    switchWorkspace: (wsId, ctx) => {
      app.wsId = wsId;
      app.ui.ctx = ctx;
      bus.emit('workspace');
    },
  };
}

test('B28: the native review picker, handoff, note send and late compare stay on their original host', async () => {
  {
    const h = makeReviewHarness();
    const pending = h.api.pickAgentDialog('root:/repo/a', { purpose: 'compare' });
    assert.equal(h.modals.length, 1);
    h.switchHost('host-b', 'ws-b', 'root:/repo/b');
    assert.equal(await pending, null);
    assert.equal(h.modals[0].closed, true);
  }
  {
    const h = makeReviewHarness();
    const pending = h.api.handoffDialog('/repo/a', {});
    assert.equal(h.modals.length, 1);
    h.switchWorkspace('ws-other', 'root:/repo/other');
    assert.equal(await pending, null);
    assert.equal(h.modals[0].closed, true);
  }
  for (const switchHost of [false, true]) {
    const h = makeReviewHarness();
    const waitDeliver = deferred();
    const requests = [];
    h.setDeliver(opts => { requests.push(opts); return waitDeliver.promise; });
    const pending = h.api.sendReviewNotes({ ctx: h.app.ui.ctx, repo: '/repo/a', mode: 'fix', notes: [{ id: 'n1' }], current: () => true });
    h.modals[0].resolve({ run: 'run-a' });
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(requests.length, 1);
    assert.equal(requests[0].hostID, 'host-a');
    assert.equal(requests[0].valid(), true);
    assert.equal(requests[0].submit, true);
    assert.equal(h.prepared[0].data.to.terminal, 't1');
    if (switchHost) h.switchHost('host-b', 'ws-b', 'root:/repo/b');
    else h.app.terms.get('t1').agent.run = 'replaced';
    assert.equal(requests[0].valid(), false);
    waitDeliver.resolve({ ok: true });
    await assert.rejects(pending, /会话已切换/);
    assert.deepEqual(h.focusedTerms, []);
    assert.deepEqual(h.confirmed, []);
  }
  // 4. compareDialog fetchRefs + background onLate after host switch uses origin hostApi/wsId/storageSlot and toasts open-in-workspace instead of hijacking Host B.
  {
    const h = makeReviewHarness();
    h.storeData.set('loom.review.last.host-a', { mode: 'branch', base: 'origin/main', head: '', fetch: true });
    const waitFetch = deferred();
    h.setReviewFetch(() => waitFetch.promise);

    const dialogPromise = h.api.compareDialog('root:/repo/a');
    await Promise.resolve();
    assert.equal(h.modals.length, 1);
    assert.deepEqual(h.defaultBaseCalls, [{ hostID: 'host-a', wsId: 'ws-a', repo: '/repo/a' }]);

    const m = h.modals[0];
    const submitBtn = m.opts.buttons.find((b) => b.primary);
    const submitPromise = submitBtn.onClick(m.ctl);
    // Simulate user clicking 「后台继续」 and then switching to Host B while fetchRefs is in flight.
    m.background = true;
    m.resolve(null);
    await dialogPromise;
    h.switchHost('host-b', 'ws-b', 'root:/repo/b');

    assert.deepEqual(JSON.parse(JSON.stringify(h.fetchCalls)), [{ hostID: 'host-a', wsId: 'ws-a', body: { repo: '/repo/a', refs: ['origin/main'] } }]);
    waitFetch.resolve({ fetched: ['origin/main'] });
    const fields = await submitPromise;
    assert.ok(fields);

    // Trigger onLate as ui.js does when a backgrounded modal finishes.
    m.opts.onLate(fields, { background: true });
    assert.ok(h.storeData.has('loom.review.last.host-a'), 'writes last compare settings to origin host slot');
    assert.equal(h.storeData.has('loom.review.last.host-b'), false, 'must not overwrite Host B slot');
    assert.deepEqual(h.changes, [], 'must not call openReview on Host B');
    const actionToast = h.toasts.find((t) => t.opts?.action?.label === '打开对比');
    assert.ok(actionToast, 'background completion shows toast with 打开对比 action');
    actionToast.opts.action.run();
    assert.equal(h.openInWsEvents.length, 1);
    assert.equal(h.openInWsEvents[0].hostID, 'host-a');
    assert.equal(h.openInWsEvents[0].ws, 'ws-a');
    assert.equal(h.openInWsEvents[0].ctx, 'root:/repo/a');
  }
  // 5. removeLoose closes on host or workspace switch without calling reviewLooseDelete,
  //    and on normal confirm calls apiFor('host-a').reviewLooseDelete('ws-a', ...) and reloads only matching _rvKey.
  for (const kind of ['host', 'workspace', 'confirm']) {
    const h = makeReviewHarness();
    const box = h.api.looseSection({ run: 'run-a' });
    const otherBox = { _rvKey: 'host-b\0ws-b\0run-a', reloaded: 0, _reload() { this.reloaded++; } };
    let ownReloaded = 0;
    const origReload = box._reload;
    box._reload = () => { ownReloaded++; return origReload(); };
    h.looseNodes.push(box, otherBox);
    await new Promise((r) => setImmediate(r));
    const findButtons = (node, out = []) => {
      if (!node || typeof node !== 'object') return out;
      if (node.tag === 'button.btn.sm') out.push(node);
      for (const c of node.children || []) findButtons(c, out);
      return out;
    };
    const delBtn = findButtons(box).find((b) => String(b.title || '').startsWith('删除 '));
    assert.ok(delBtn, 'looseSection rendered delete button');
    const delPromise = delBtn.onclick();
    assert.equal(h.modals.length, 1);
    if (kind === 'host') {
      h.switchHost('host-b', 'ws-b', 'root:/repo/b');
      await delPromise;
      assert.equal(h.modals[0].closed, true);
      assert.equal(h.looseDeletes.length, 0);
    } else if (kind === 'workspace') {
      h.switchWorkspace('ws-other', 'root:/repo/other');
      await delPromise;
      assert.equal(h.modals[0].closed, true);
      assert.equal(h.looseDeletes.length, 0);
    } else {
      h.modals[0].resolve(true);
      await delPromise;
      assert.equal(h.looseDeletes.length, 1);
      assert.deepEqual(JSON.parse(JSON.stringify(h.looseDeletes)), [
        { hostID: 'host-a', wsId: 'ws-a', run: 'run-a', name: 'scratch.txt' },
      ]);
      assert.equal(ownReloaded, 1, 'reloaded matching _rvKey node');
      assert.equal(otherBox.reloaded, 0, 'did not reload foreign host _rvKey node');
    }
  }
});

test('B32: pane-head commit notice click opens commit review without spurious repo-not-in-context warning toast', async () => {
  const h = makeReviewHarness();
  const settle = () => new Promise((r) => setImmediate(r));

  // Pane-head commit notice payload: { repo, commit: '<hex sha>' }
  h.bus.emit('commit-review', { repo: '/repo/a', commit: '1234abc' });
  await settle();
  assert.deepEqual(h.toasts, [], 'pane-head commit notice must not trigger false warning toast');
  assert.equal(h.changes.length, 1);
  assert.deepEqual(JSON.parse(JSON.stringify(h.changes[0].source)), {
    hostID:'host-a', ws:'ws-a', ctx:'root:/repo/a', commit:'1234abc',
  });
  assert.equal(h.changes[0].repos[0].repo, '/repo/a');

  // Commit link object payload still resolves repo and warns when repo is outside context.
  h.bus.emit('commit-review', { ctx: 'root:/repo/a', dir: '/repo/a/sub', commit: { base: 'deadbee^', sha: 'deadbee' } });
  await settle();
  assert.equal(h.changes.length, 2);
  assert.equal(h.changes[1].source.review.head, 'deadbee');
  assert.equal(h.toasts.length, 0);

  h.bus.emit('commit-review', { ctx: 'root:/repo/a', dir: '/outside/other', commit: { base: 'deadbee^', sha: 'deadbee' } });
  await settle();
  assert.equal(h.toasts.length, 1);
  assert.match(h.toasts[0].msg, /这个提交所在的仓库不在当前上下文里/);

  // Drawer payload { ctx, repo, base, head } opens cleanly once.
  h.bus.emit('commit-review', { ctx: 'root:/repo/a', repo: '/repo/a', base: 'abc1234^', head: 'abc1234' });
  await settle();
  assert.equal(h.changes.length, 3);
  assert.equal(h.changes[2].source.review.head, 'abc1234');
});
