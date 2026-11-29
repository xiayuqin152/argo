// Writes the A2 page-state sample used by the upgrade tests (D68): run A2's
// own page modules (state.js, util.js store, termclosed-model.js) against a
// fake localStorage and Mac bridge, then save what A2 left behind.
//
//   git archive 0cba2406 web/js | tar -x -C /tmp/a2
//   node web/dev/gen-a2-page-fixtures.mjs /tmp/a2/web/js mac/Tests/LoomKitTests/Fixtures/a2-state/page.json
//
// The output holds `localStorage` (every key A2 wrote, exact text) and
// `layoutSaves` (every layoutSave message A2 posted to the shell, in order;
// the A2 shell folds them into its Layouts/<host>.json).
import { writeFile } from 'node:fs/promises';
import { pathToFileURL } from 'node:url';
import path from 'node:path';

const [src, out] = process.argv.slice(2);
if (!src || !out) { console.error('usage: gen-a2-page-fixtures.mjs <A2 web/js dir> <out.json>'); process.exit(2); }

const HOST = '6f1c2b3a-1d2e-4f50-8a9b-0c1d2e3f4a5b';
const data = new Map();
const localStorage = {
  get length() { return data.size; },
  key: (i) => [...data.keys()][i] ?? null,
  getItem: (k) => (data.has(k) ? data.get(k) : null),
  setItem: (k, v) => { data.set(k, String(v)); },
  removeItem: (k) => { data.delete(k); },
};
const posts = [];
globalThis.localStorage = localStorage;
Object.defineProperty(globalThis, 'navigator', { value: { platform: 'MacIntel', userAgent: 'Mac' }, configurable: true });
globalThis.document = { addEventListener() {}, hidden: false, documentElement: { classList: { add() {} }, dataset: {} } };
globalThis.window = {
  localStorage, addEventListener() {},
  webkit: { messageHandlers: { loom: { postMessage: (m) => posts.push(JSON.parse(JSON.stringify(m))) } } },
  loomNative: { platform: 'mac', hostID: HOST, hostLayout: null },
  loom: { shell: { build: 1, caps: ['browser.find', 'browser.zoom', 'browser.history', 'app.update', 'layout.patch', 'agent.notify'] } },
};
globalThis.crypto ??= (await import('node:crypto')).webcrypto;

const mod = (name) => import(pathToFileURL(path.join(path.resolve(src), name)).href);
const { store } = await mod('util.js');
const state = await mod('state.js');
const closed = await mod('termclosed-model.js');

// Settings a user changed (font, line height, A2's single notification switch, the
// browser auto-open switch).
Object.assign(state.app.settings, { termFont: 16, termLineHeight: 1.2, notify: false, browserAutoOpen: false, usageIndicator: false });
state.saveSettings();

// Two workspaces with splits, a collapsed task, editor tabs and sizes.
const tree = (a, b) => ({ dir: 'h', ratio: 0.42, a: { k: a }, b: { k: b } });
state.app.wsId = 'ws-alpha';
state.app.ui = {
  ...state.defaultUi(),
  ctx: 'root:/home/u/alpha',
  contexts: {
    'root:/home/u/alpha': { tabs: [{ id: 'tab-1', tree: tree('t1', 't2'), focus: 't2', title: '构建' }, { id: 'tab-2', tree: { k: 't3' }, focus: 't3' }], active: 'tab-1', lastRoot: '/home/u/alpha' },
    'task:alpha/fix-login': { tabs: [{ id: 'tab-3', tree: { k: 't4' }, focus: 't4' }], active: 'tab-3', lastRoot: null },
  },
  sizes: { sidebar: 312, code: 0.38 },
  collapsed: ['alpha/old-task'],
  selected: ['/home/u/alpha'],
  editorTabs: { tabs: [
    { id: 'ed-a', title: 'alpha', context: 'root:/home/u/alpha', roots: ['/home/u/alpha'] },
    { id: 'ed-b', title: 'fix-login', context: 'task:alpha/fix-login', roots: ['/home/u/alpha-wt/fix-login', '/home/u/beta-wt/fix-login'] },
  ], active: 'ed-b', manual: true },
  follow: { 'run-7': true },
};
state.saveUiNow();
state.rememberWorkspace('ws-alpha');
state.app.wsId = 'ws-beta';
state.app.ui = { ...state.defaultUi(), ctx: 'root:/home/u/beta', codeHidden: true, sidebarHidden: true,
  contexts: { 'root:/home/u/beta': { tabs: [{ id: 'tab-9', tree: { k: 't9' }, focus: 't9' }], active: 'tab-9', lastRoot: '/home/u/beta' } } };
state.saveUiNow();

// Sidebar folds, recently closed terminals, a pending restore offer, ＋ menu
// order, palette MRU, race/fork recents, review choices, notice dedupe.
store.set('loom.sidebar.projects.collapsed', ['proj-beta']);
store.set('loom.sidebar.workspaces.collapsed', ['ws-beta']);
let list = [];
list = closed.recordClosed(list, { kind: 'shell', context: 'root:/home/u/alpha', cwd: '/home/u/alpha/src', title: 'npm test', tabId: 'tab-1', placement: null, engine: '', profile: '', session: '', run: '', leader: false, fork: '', race: '', at: 1762300000000 });
list = closed.recordClosed(list, { kind: 'agent', context: 'task:alpha/fix-login', cwd: '/home/u/alpha-wt/fix-login', title: 'Claude · 修登录', tabId: 'tab-3', placement: null, engine: 'claude', profile: 'Claude', session: 'sess-1', run: 'run-7', leader: false, fork: '', race: '', at: 1762300001000 });
store.set('loom.closed.ws-alpha', list);
store.set('loom.restore.ws-alpha', { 'root:/home/u/alpha': { tabs: [{ id: 'tab-1', tree: tree('t1', 't2'), focus: 't2' }], active: 'tab-1' } });
store.set('loom.agent.recent', ['Codex', 'Claude']);
store.set('loom.ctxMru', ['ws-alpha|task:alpha/fix-login', 'ws-alpha|root:/home/u/alpha']);
store.set('loom.race.recent', ['race-2']);
store.set('loom.fork.recent', ['Claude']);
store.set('loom.review.last', { mode: 'range', base: 'origin/master', head: 'HEAD' });
store.set('loom.review.cli', 'Codex');
store.set('loom.seenHealthWarnings', ['disk-low']);
store.set('loom.scheduled.notices', { 'job-1': 1762300002000 });

const localStorageDump = Object.fromEntries([...data.entries()].sort(([a], [b]) => a.localeCompare(b)));
const layoutSaves = posts.filter((p) => p.type === 'layoutSave').map((p) => ({ merge: p.merge === true, snapshot: p.snapshot }));
await writeFile(out, JSON.stringify({ source: 'A2 0cba2406 web/js', hostID: HOST, localStorage: localStorageDump, layoutSaves }, null, 2) + '\n');
console.log(`wrote ${out}: ${data.size} keys, ${layoutSaves.length} layoutSave messages`);
