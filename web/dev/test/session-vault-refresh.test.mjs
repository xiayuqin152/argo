import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as model from '../../js/session-vault-model.js';
import * as historyModel from '../../js/agent-history-model.js';

const favorites = {};
vm.runInNewContext(fs.readFileSync(new URL('../../js/session-favorites.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replace(/^export /gm, '') + '\nthis.sameFavorite = sameFavorite;', favorites);
const { sameFavorite } = favorites;

const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
const settle = async () => { for (let i = 0; i < 8; i++) await Promise.resolve(); };
const session = (id = 'shared', source = 'native-a', engine = 'claude') => ({
  id, source, engine, favorite: true, title: `${engine} ${source}`, ws: 'ws',
  project: 'p', projectName: 'Project', latestTurns: [], logPath: `/private/${source}/${id}.jsonl`,
});
const view = (sessions, total = sessions.length, nextOffset = 0, extra = {}) => ({
  sessions, total, nextOffset, projects: [{ id: 'p', name: 'Project' }],
  workspaces: [{ id: 'ws', name: 'Workspace' }], scan: {}, ...extra,
});

// Run the shipped pane lifecycle and its real query/identity helpers. Only DOM,
// timers and transport are replaced, so late reads can deliberately ignore abort.
function fixture(t) {
  class Element {
    constructor(selector) {
      this.selector = selector; this.children = []; this.dataset = {};
      this.isConnected = true; this.offsetParent = {}; this.value = '';
      this.classList = { toggle() {} };
    }
    replaceChildren(...children) { this.children = children.flat(Infinity); }
    addEventListener(name, fn) { this[`on${name}`] = fn; }
    setAttribute(name, value) { this[name] = value; }
    querySelector(selector) { return find(this, n => n.selector.includes(selector)); }
    focus() {}
    get textContent() { return this.children.map(n => n instanceof Element ? n.textContent : String(n)).join(''); }
    set textContent(value) { this.children = [value]; }
  }
  const findAll = (node, match) => [node, ...node.children.filter(n => n instanceof Element).flatMap(n => findAll(n, () => true))].filter(match);
  const find = (node, match) => findAll(node, match)[0];
  const h = (selector, attrs, ...kids) => {
    if (!attrs || attrs instanceof Element || Array.isArray(attrs) || typeof attrs !== 'object') { kids.unshift(attrs); attrs = {}; }
    const el = Object.assign(new Element(selector), attrs);
    el.replaceChildren(...kids.filter(k => k !== undefined && k !== null && k !== false));
    return el;
  };
  const reads = [], details = [], deletes = [], menus = [], notices = [], timers = new Map(), events = new Map();
  const api = {
    restoreEnded: async () => ({}),
    sessionVault(query, signal) { const task = deferred(); reads.push({ query, signal, ...task }); return task.promise; },
    sessionDetails(id, engine, profile, signal) { const task = deferred(); details.push({ id, engine, signal, ...task }); return task.promise; },
    deleteSession(...args) { const task = deferred(); deletes.push({ args, ...task }); return task.promise; },
  };
  const bus = {
    on(name, fn) { if (!events.has(name)) events.set(name, new Set()); events.get(name).add(fn); return () => events.get(name).delete(fn); },
    emit(name, value) { for (const fn of events.get(name) || []) fn(value); },
  };
  let timerID = 0;
  const context = {
    ...model, sameFavorite, h, bus, AbortController,
    app: { wsId: 'ws', ui: {}, ws: { roots: [] } },
    apiFor: () => api, focusRef: () => ({ hostID: 'host', wsID: 'ws' }), stillFocused: () => true,
    document: { hidden: false, addEventListener() {}, removeEventListener() {} },
    setTimeout(fn) { timers.set(++timerID, fn); return timerID; }, clearTimeout(id) { timers.delete(id); },
    cachedProfiles: () => [], refreshProfiles: async () => [],
    sessionCliChoice: () => ({ options: [] }), cliLabel: s => s, cliLogo: () => '',
    icon: () => '', engineLabel: s => s, shortCwd: () => '', originTag: () => '', timeTag: () => '',
    sessionDragAttrs: () => ({}), parseKey: () => null,
    resumeAllText: () => '', resumeMemory: () => null, resumeAllNames: () => '',
    morph: (parent, children) => parent.replaceChildren(...children),
    sessionFavoriteButton: s => h('button.session-favorite', { source: s.source, favorite: s.favorite }),
    createPaneCloseButton: () => h('button'), registerPaneType() {},
    toast: (...args) => notices.push(args), toastError() {}, contextMenu: (...args) => menus.push(args),
  };
  const source = fs.readFileSync(new URL('../../js/session-vault.js', import.meta.url), 'utf8')
    .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  vm.runInNewContext(source + '\nthis.create = createSessionVault;', context);
  const pane = context.create({ id: 'ws' }, '');
  t.after(() => pane.dispose());
  const nodes = selector => findAll(pane.el, n => n.selector === selector);
  const one = selector => nodes(selector)[0];
  return {
    pane, reads, details, deletes, menus, notices, bus, one, nodes, timers,
    poll() { const [id, fn] = [...timers].at(-1); timers.delete(id); fn(); },
    async load(sessions, total, nextOffset) {
      pane.search({ query: 'needle', focus: true });
      reads.at(-1).resolve(view(sessions, total, nextOffset)); await settle();
    },
    async select(row) {
      one('div.vault-row').onclick(); details.at(-1).resolve(row); await settle();
    },
  };
}

test('a trailing input cannot reset explicit pagination to page one', async t => {
  const f = fixture(t);
  await f.load([session()], 200, 100);
  const input = f.one('input.text.vault-search');
  input.oninput();
  f.one('button.btn.vault-more').onclick();
  assert.equal(f.reads.at(-1).query.offset, 100);
  assert.equal(f.timers.size, 0);
  f.reads.at(-1).resolve(view([session('last')], 200));
  await settle();
  f.poll();
  assert.equal(f.reads.at(-1).query.offset, 100);
});

test('a pending search replaces the old page only once when the pane is revealed', async t => {
  const f = fixture(t);
  await f.load([session()], 200, 100);
  f.one('button.btn.vault-more').onclick();
  f.reads.at(-1).resolve(view([session('last')], 200));
  await settle();
  const input = f.one('input.text.vault-search');
  input.value = 'another';
  input.oninput();
  f.pane.ensureOpen();
  assert.equal(f.reads.length, 2);
  f.poll();
  assert.equal(f.reads.length, 3);
  assert.equal(f.reads.at(-1).query.q, 'another');
  assert.equal(f.reads.at(-1).query.offset, 0);
});

test('refresh discards opened details when the native source changes, without mixing engines', async t => {
  const f = fixture(t), original = session();
  await f.load([original]); await f.select(original);
  assert.ok(f.one('section.vault-details').textContent.includes(original.logPath));
  f.poll(); f.reads.at(-1).resolve(view([session('shared', 'native-b'), session('shared', 'native-a', 'codex')]));
  await settle();
  assert.equal(f.one('section.vault-details').textContent.includes(original.logPath), false);
  assert.equal(f.nodes('button.session-favorite').some(n => n.source === 'native-a' && n.favorite), true, 'the other engine keeps its own favorite');
  assert.equal(f.nodes('div.vault-row').some(n => n.class === 'selected'), false);
});

for (const change of ['removed', 'replaced']) test(`a delayed detail cannot reappear after its row is ${change}`, async t => {
  const f = fixture(t), original = session();
  await f.load([original]); f.one('div.vault-row').onclick();
  const old = f.details.at(-1);
  f.poll(); f.reads.at(-1).resolve(view(change === 'removed' ? [] : [session('shared', 'native-b')]));
  await settle(); old.resolve(original); await settle();
  assert.equal(old.signal.aborted, true);
  assert.equal(f.one('section.vault-details').textContent.includes(original.logPath), false);
});

test('a detail response from another source is discarded even before list refresh', async t => {
  const f = fixture(t);
  await f.load([session()]); f.one('div.vault-row').onclick();
  f.details.at(-1).resolve(session('shared', 'native-b')); await settle();
  assert.equal(f.one('section.vault-details').textContent.includes('/private/native-b/'), false);
});

test('row actions reject a detail from another native source', async t => {
  const f = fixture(t);
  await f.load([session()]);
  f.one('div.vault-row').oncontextmenu({ preventDefault() {}, clientX: 1, clientY: 2 });
  f.details.at(-1).resolve(session('shared', 'native-b')); await settle();
  assert.equal(f.menus.length, 0);
  assert.match(f.notices[0][0], /来源已变化/);
});

test('a delayed menu cannot open actions for a source removed by refresh', async t => {
  const f = fixture(t), original = session();
  await f.load([original]);
  f.one('div.vault-row').oncontextmenu({ preventDefault() {}, clientX: 1, clientY: 2 });
  const old = f.details.at(-1);
  f.poll(); f.reads.at(-1).resolve(view([session('shared', 'native-b')])); await settle();
  old.resolve(original); await settle();
  assert.equal(f.menus.length, 0);
});

test('successful removal cancels a detail requested while deletion was in flight', async t => {
  const f = fixture(t), original = session();
  await f.load([original]); await f.select(original);
  await f.nodes('button.btn.sm').find(button => button.textContent === '删除本地会话…').onclick();
  const removing = f.one('div.vault-delete-actions').children[0].onclick();
  f.one('div.vault-row').onclick(); const late = f.details.at(-1);
  f.deletes.at(-1).resolve({ trash: 'private-trash' }); await settle();
  assert.equal(late.signal.aborted, true);
  late.resolve(original); await settle();
  assert.equal(f.one('section.vault-details').textContent.includes(original.logPath), false);
  f.reads.at(-1).resolve(view([])); await removing;
});

test('an unchanged refresh preserves the opened detail and selected row', async t => {
  const f = fixture(t), original = session();
  await f.load([original]); await f.select(original);
  f.poll(); f.reads.at(-1).resolve(view([{ ...original, title: 'Renamed' }])); await settle();
  assert.ok(f.one('section.vault-details').textContent.includes(original.logPath));
  assert.equal(f.one('div.vault-row').class, 'selected');
});

test('favorites body search returns to the last valid page when its final page shrinks away', async t => {
  const f = fixture(t), first = Array.from({ length: 100 }, (_, i) => session(`s${i}`));
  await f.load(first, 101, 100);
  const favorites = f.one('div.vault-filters').children.find(n => n instanceof Object && n.selector === 'label').children[0];
  favorites.onchange({ target: { checked: true } });
  f.reads.at(-1).resolve(view(first, 101, 100)); await settle();
  f.one('button.btn.vault-more').onclick();
  assert.equal(f.reads.at(-1).query.offset, 100);
  assert.equal(f.reads.at(-1).query.favorites, '1');
  assert.equal(f.reads.at(-1).query.body, '1');
  f.reads.at(-1).resolve(view([session('last')], 101)); await settle();
  await f.select(session('last'));
  f.one('div.vault-row').onclick(); const oldDetail = f.details.at(-1);
  f.poll(); f.reads.at(-1).resolve(view([], 100)); await settle();
  assert.equal(f.reads.at(-1).query.offset, 0, 'reopen/poll must rebase the obsolete offset');
  oldDetail.resolve(session('last')); await settle();
  assert.equal(oldDetail.signal.aborted, true);
  assert.equal(f.one('section.vault-details').textContent.includes('/last.jsonl'), false, 'old details disappear before the rebased read finishes');
  f.reads.at(-1).resolve(view(first, 100)); await settle();
  assert.equal(f.nodes('div.vault-row').length, 100);
  assert.equal(f.one('button.btn.vault-previous').hidden, true);
});

for (const extra of [{ scan: { scanning: true } }, { truncated: true }]) test(`partial body search preserves page offset: ${JSON.stringify(extra)}`, async t => {
  const f = fixture(t);
  await f.load([session()], 101, 100);
  f.one('button.btn.vault-more').onclick();
  f.reads.at(-1).resolve(view([session('last')], 101)); await settle();
  f.poll(); const reading = f.reads.at(-1);
  reading.resolve(view([], 0, 0, extra)); await settle();
  assert.equal(f.reads.at(-1), reading, 'partial totals must not initiate another page read');
  f.poll(); assert.equal(f.reads.at(-1).query.offset, 100);
});

test('a slow older list cannot restore a source after a newer query response', async t => {
  const f = fixture(t), original = session();
  await f.load([original]); await f.select(original);
  f.poll(); const old = f.reads.at(-1);
  f.pane.search({ query: 'replacement' });
  f.reads.at(-1).resolve(view([session('shared', 'native-b')])); await settle();
  old.resolve(view([original])); await settle();
  assert.equal(old.signal.aborted, true);
  assert.match(f.one('div.vault-row-title').textContent, /native-b/);
  assert.equal(f.one('section.vault-details').textContent.includes(original.logPath), false);
});

test('a favorite write supersedes older body-search list and detail reads', async t => {
  const f = fixture(t), original = session();
  await f.load([original]); f.one('div.vault-row').onclick();
  const oldDetail = f.details.at(-1);
  f.poll(); const oldList = f.reads.at(-1);
  f.bus.emit('session-favorite', { hostID: 'host', engine: original.engine, id: original.id, source: original.source, favorite: false });
  const updated = { ...original, favorite: false };
  f.details.at(-1).resolve(updated); f.reads.at(-1).resolve(view([updated])); await settle();
  oldDetail.resolve({ ...original, favorite: true }); oldList.resolve(view([{ ...original, favorite: true }])); await settle();
  assert.equal(oldDetail.signal.aborted, true); assert.equal(oldList.signal.aborted, true);
  assert.equal(f.nodes('button.session-favorite').length, 2);
  assert.ok(f.nodes('button.session-favorite').every(button => button.favorite === false));
});

test('refreshing an externally changed favorite also refreshes the selected detail', async t => {
  const f = fixture(t), original = session();
  await f.load([original]); await f.select(original);
  f.one('div.vault-row').onclick(); const old = f.details.at(-1);
  f.poll(); f.reads.at(-1).resolve(view([{ ...original, favorite: false }])); await settle();
  assert.equal(old.signal.aborted, true, 'a pre-refresh detail must not restore the old star');
  f.details.at(-1).resolve({ ...original, favorite: false }); old.resolve(original); await settle();
  assert.equal(f.nodes('button.session-favorite').length, 2);
  assert.ok(f.nodes('button.session-favorite').every(button => button.favorite === false));
});

test('an already opened menu cannot re-arm deletion of a replaced native source', async t => {
  const f = fixture(t), original = { ...session(), deletable: true };
  await f.load([original]);
  f.one('div.vault-row').oncontextmenu({ preventDefault() {}, clientX: 1, clientY: 2 });
  f.details.at(-1).resolve(original); await settle();
  const remove = f.menus.at(-1)[2].find(item => item.danger);
  assert.equal(remove.disabled, false);
  f.poll(); f.reads.at(-1).resolve(view([session('shared', 'native-b')])); await settle();
  await remove.onClick(); await settle();
  assert.equal(f.one('section.vault-details').textContent.includes(original.logPath), false);
  assert.equal(f.nodes('section.vault-delete-confirm').length, 0);
  assert.equal(f.deletes.length, 0);
});

test('menu deletion selects its exact source and sends that source with final confirmation', async t => {
  const f = fixture(t), original = { ...session(), deletable: true };
  await f.load([original]);
  f.one('div.vault-row').oncontextmenu({ preventDefault() {}, clientX: 1, clientY: 2 });
  f.details.at(-1).resolve(original); await settle();
  await f.menus.at(-1)[2].find(item => item.danger).onClick();
  assert.ok(f.one('section.vault-delete-confirm').textContent.includes(original.logPath));
  const removing = f.one('div.vault-delete-actions').children[0].onclick();
  assert.deepEqual(f.deletes.at(-1).args, [original.id, original.engine, original.source]);
  f.deletes.at(-1).resolve({ trash: 'private-trash' }); await settle();
  f.reads.at(-1).resolve(view([])); await removing;
});

test('a retained old confirmation callback cannot delete a refreshed replacement', async t => {
  const f = fixture(t), original = { ...session(), deletable: true };
  await f.load([original]); await f.select(original);
  await f.nodes('button.btn.sm').find(button => button.textContent === '删除本地会话…').onclick();
  const confirm = f.one('div.vault-delete-actions').children[0].onclick;
  f.poll(); f.reads.at(-1).resolve(view([session('shared', 'native-b')])); await settle();
  const deleting = confirm(); await settle();
  assert.equal(f.deletes.length, 0);
  await deleting;
});

test('the API transports the confirmed source unchanged', async () => {
  const source = fs.readFileSync(new URL('../../js/api.js', import.meta.url), 'utf8');
  const start = source.indexOf('export function createApi(hostClient) {');
  const end = source.indexOf('\n}\n', start) + 2;
  const calls = [], context = { request: (...args) => calls.push(args) };
  vm.runInNewContext(source.slice(start, end).replace(/^export /, '') + '\nthis.create = createApi;', context);
  context.create('captured-host').deleteSession('native/id', 'claude', 'confirmed-native-a');
  const [host, method, path, body] = calls[0];
  assert.equal(host, 'captured-host'); assert.equal(method, 'DELETE');
  assert.equal(path, '/api/sessions/native%2Fid');
  assert.deepEqual({ ...body }, { engine: 'claude', source: 'confirmed-native-a', confirm: true });
});

function historyDeleteFixture() {
  const source = fs.readFileSync(new URL('../../js/agent-history.js', import.meta.url), 'utf8');
  const code = source.slice(source.indexOf('async function removeSession('), source.indexOf('// ---------- UI ----------'));
  let host = 'host-a';
  const confirmations = [], writes = [], menus = [], notices = [];
  const context = {
    currentHost: () => host, sameFavorite, vaultKey: model.vaultKey, resultQuery: '',
    historyRowMeta: () => ({ name: 'Claude' }), historyTitle: s => s.title,
    confirmDialog: () => { const task = deferred(); confirmations.push(task); return task.promise; },
    apiFor: capturedHost => ({
      sessionDetails: async () => session(),
      deleteSession: async (...args) => { writes.push({ host: capturedHost, args }); return { trash: 'private-trash' }; },
    }),
    chosen: () => '', paint() {}, load: async () => {},
    toast: (...args) => notices.push(args), toastError() {}, contextMenu: (...args) => menus.push(args),
  };
  vm.runInNewContext('let rows = [], total = 1;\n' + code + '\nthis.more = showMore; this.remove = removeSession; this.rows = value => { rows = value; };', context);
  return { ...context, confirmations, writes, menus, notices, host: value => { host = value; } };
}

test('sidebar confirmation keeps the source and host captured by its menu', async () => {
  const f = historyDeleteFixture(), original = session();
  f.rows([original]);
  const deleting = f.remove(original, 'host-a');
  f.confirmations[0].resolve(true); await deleting;
  assert.deepEqual(f.writes, [{ host: 'host-a', args: [original.id, original.engine, original.source] }]);
});

test('sidebar refuses a source or host change while the confirmation is open', async () => {
  for (const change of ['source', 'host']) {
    const f = historyDeleteFixture(), original = session();
    f.rows([original]); const deleting = f.remove(original, 'host-a');
    if (change === 'source') f.rows([session('shared', 'native-b')]); else f.host('host-b');
    f.confirmations[0].resolve(true); await deleting;
    assert.equal(f.writes.length, 0, change);
  }
});

test('sidebar stale menu refuses confirmation after its source was replaced', async () => {
  const f = historyDeleteFixture(), original = session();
  f.rows([original]);
  await f.more(original, { getBoundingClientRect: () => ({ left: 0, bottom: 0 }) });
  const remove = f.menus.at(-1)[2].find(item => item.danger);
  f.rows([session('shared', 'native-b')]);
  remove.onClick(); await settle();
  assert.equal(f.confirmations.length, 0); assert.equal(f.writes.length, 0);
});

// Drive the shipped sidebar read/select functions with delayed transport. The
// real query, scope, paging and merge helpers stay in the loop; only painting,
// timers and the API are fixtures, and late responses deliberately ignore abort.
function historyLoadFixture() {
  const source = fs.readFileSync(new URL('../../js/agent-history.js', import.meta.url), 'utf8');
  const timers = new Map(), reads = [], paints = [], listeners = new Map();
  let timerID = 0;
  const app = { wsId: 'ws', ws: { projectId: 'p' } };
  const document = { hidden: false, addEventListener(event, fn) { listeners.set(event, fn); } };
  const context = {
    ...historyModel, vaultKey: model.vaultKey, app, AbortController, document,
    activeHostID: () => 'host', mounted: true, active: true,
    root: { isConnected: true, closest: () => null },
    apiFor: host => ({
      sessionVault(query, signal) {
        const task = deferred(); reads.push({ host, query, signal, ...task }); return task.promise;
      },
    }),
    setTimeout(fn, delay) { timers.set(++timerID, { fn, delay }); return timerID; },
    clearTimeout(id) { timers.delete(id); },
    listEl: { querySelectorAll: () => [] },
    paintLive() {}, paintRows() {}, paint() { paints.push({}); },
  };
  const util = fs.readFileSync(new URL('../../js/util.js', import.meta.url), 'utf8');
  const coalescer = util.match(/^export const soon = .*;$/m)[0].replace('export ', '');
  const declarations = source.slice(source.indexOf('let generation ='), source.indexOf('\nconst currentHost'));
  const scopes = source.slice(source.indexOf('const currentHost'), source.indexOf('\n// ---------- reads ----------'));
  const readsSource = source.slice(source.indexOf('async function load('), source.indexOf('\nfunction retry()'));
  const selectSource = source.slice(source.indexOf('function selectRow('), source.indexOf('\nfunction rowNode('));
  const visibilityStart = source.indexOf("document.addEventListener('visibilitychange'");
  const visibilitySource = source.slice(visibilityStart, source.indexOf('\n  });', visibilityStart) + '\n  });'.length);
  vm.runInNewContext(`${coalescer}\n${declarations}\n${scopes}\n${readsSource}\n${selectSource}\n${visibilitySource}\n`
    + 'this.load = load; this.selectRow = selectRow; this.setActive = setActive;'
    + 'this.state = () => ({ rows: [...rows], total, nextOffset, loading, selectedKey, rowQuery, resultQuery, scan });'
    + 'this.changeQuery = value => { filters.q = value; };'
    + 'this.changeScope = value => { scope = value; };'
    + 'this.changeHost = value => { panelHost = value; };', context);
  return {
    app, reads, paints, load: context.load, state: context.state,
    changeQuery: context.changeQuery, changeScope: context.changeScope, changeHost: context.changeHost,
    setActive: context.setActive,
    visibility(hidden) { document.hidden = hidden; listeners.get('visibilitychange')(); },
    select(row) {
      const node = { classList: { toggle() {} } }; context.selectRow(node, row); return node;
    },
    poll() { const [id, { fn }] = [...timers].at(-1); timers.delete(id); fn(); },
    timerCount() { return timers.size; },
    timerDelays() { return [...timers.values()].map(timer => timer.delay); },
  };
}

async function unfinishedSidebarReplacement(f) {
  const all = await loadedSidebar(f, { scanning: true, generation: 1 });
  const updated = [...Array.from({ length: 10 }, (_, i) => session(`new${i}`)), ...all];
  f.select(all.at(-1));
  f.poll();
  await changingSidebarPasses(f, updated, 2, false);
  return { all, updated };
}

test('sidebar visibility resumes an unfinished replacement after the scan completes', async () => {
  const f = historyLoadFixture(), { all, updated } = await unfinishedSidebarReplacement(f);
  assert.equal(f.state().rows.length, 150);
  assert.equal(f.state().scan.scanning, false);
  assert.equal(f.state().nextOffset, 0);
  const reads = f.reads.length;
  f.visibility(true);
  assert.equal(f.timerCount(), 0, 'hiding cancels the scheduled retry');
  f.visibility(false);
  assert.equal(f.reads.length, reads + 1, `visibility left rows=${f.state().rows.length}, total=${f.state().total}, nextOffset=${f.state().nextOffset}, timers=${f.timerCount()}, newGET=${f.reads.length - reads}`);
  assert.equal(f.reads.at(-1).query.offset, 0);
  f.reads.at(-1).resolve(view(updated.slice(0, 100), 160, 100, { scan: { scanning: false, generation: 5 } }));
  await settle();
  assert.equal(f.state().rows.length, 150, 'restoring visibility keeps replacement atomic');
  assert.equal(f.reads.at(-1).query.offset, 100);
  f.reads.at(-1).resolve(view(updated.slice(100), 160, 0, { scan: { scanning: false, generation: 5 } }));
  await settle();
  assert.deepEqual(Array.from(f.state().rows, row => row.id), updated.map(row => row.id));
  assert.equal(f.state().total, 160);
  assert.equal(f.state().loading, false);
  assert.equal(f.state().selectedKey, model.vaultKey(all.at(-1)));
  assert.equal(f.timerCount(), 0);
  assert.ok(f.reads.every(read => read.query.refresh === undefined));
  const completedReads = f.reads.length;
  f.visibility(true);
  f.visibility(false);
  assert.equal(f.reads.length, completedReads, 'a stable replacement clears the resume state');
});

test('sidebar visibility preserves an unfinished replacement when its immediate retry is interrupted', async () => {
  const f = historyLoadFixture(), all = await loadedSidebar(f, { scanning: false, generation: 1 });
  f.load();
  f.reads.at(-1).resolve(view(all.slice(0, 100), 150, 100, { scan: { scanning: false, generation: 2 } }));
  await settle();
  f.reads.at(-1).resolve(view(all.slice(100), 150, 0, { scan: { scanning: false, generation: 3 } }));
  await settle();
  const stale = f.reads.at(-1), reads = f.reads.length;
  assert.equal(stale.query.offset, 0);
  f.visibility(true);
  f.visibility(false);
  assert.equal(f.reads.length, reads + 1);
  assert.equal(stale.signal.aborted, true);
  f.reads.at(-1).resolve(view(all.slice(0, 100), 150, 100, { scan: { scanning: false, generation: 3 } }));
  await settle();
  f.reads.at(-1).resolve(view(all.slice(100), 150, 0, { scan: { scanning: false, generation: 3 } }));
  await settle();
  const completedReads = f.reads.length;
  stale.resolve(view(all.slice(0, 100), 150, 100, { scan: { scanning: true, generation: 99 } }));
  await settle();
  f.visibility(true);
  f.visibility(false);
  assert.equal(f.reads.length, completedReads, 'the cancelled retry cannot revive a finished replacement');
  assert.equal(f.state().scan.generation, 3);
  assert.equal(f.state().loading, false);
  assert.equal(f.timerCount(), 0);
});

for (const change of ['query', 'scope', 'workspace', 'host']) test(`sidebar hidden ${change} change replaces only its new source on visibility`, async () => {
  const f = historyLoadFixture(), { all } = await unfinishedSidebarReplacement(f);
  f.poll();
  const stale = f.reads.at(-1), reads = f.reads.length;
  f.visibility(true);
  if (change === 'query') f.changeQuery('replacement');
  if (change === 'scope') f.changeScope('all');
  if (change === 'workspace') f.app.wsId = 'new-ws';
  if (change === 'host') f.changeHost('new-host');
  f.load();
  assert.equal(f.reads.length, reads, 'a hidden source change does not issue a GET');
  assert.equal(stale.signal.aborted, true);
  assert.equal(f.state().rows.length, 0);
  assert.equal(f.state().selectedKey, '');
  f.visibility(false);
  assert.equal(f.reads.length, reads + 1);
  const fresh = f.reads.at(-1);
  assert.equal(fresh.query.offset, 0);
  if (change === 'query') assert.equal(fresh.query.q, 'replacement');
  if (change === 'scope') assert.equal(fresh.query.ws, undefined);
  if (change === 'workspace') assert.equal(fresh.query.ws, 'new-ws');
  if (change === 'host') assert.equal(fresh.host, 'new-host');
  fresh.resolve(view([session('fresh')], 1, 0, { scan: { scanning: false, generation: 6 } }));
  await settle();
  const completedReads = f.reads.length;
  stale.resolve(view(all.slice(0, 100), 150, 100, { scan: { scanning: true, generation: 99 } }));
  await settle();
  f.visibility(true);
  f.visibility(false);
  assert.equal(f.reads.length, completedReads, 'the previous source leaves no resume state');
  assert.equal(f.state().rows.map(row => row.id).join(','), 'fresh');
  assert.equal(f.state().total, 1);
  assert.equal(f.timerCount(), 0);
});

for (const phase of ['timer', 'page']) test(`sidebar close cancels the unfinished replacement ${phase} before visibility returns`, async () => {
  const f = historyLoadFixture(), { all } = await unfinishedSidebarReplacement(f);
  let stale;
  if (phase === 'page') { f.poll(); stale = f.reads.at(-1); }
  const reads = f.reads.length;
  f.setActive(false);
  if (stale) assert.equal(stale.signal.aborted, true);
  assert.equal(f.timerCount(), 0);
  f.visibility(true);
  f.visibility(false);
  assert.equal(f.reads.length, reads, 'a closed panel does not resume');
  f.setActive(true);
  if (stale) stale.resolve(view(all.slice(0, 100), 150, 100, { scan: { scanning: true, generation: 99 } }));
  await settle();
  f.visibility(true);
  f.visibility(false);
  assert.equal(f.reads.length, reads, 'reactivation cannot restore the cancelled replacement');
  assert.equal(f.state().scan.generation, 5);
  assert.equal(f.timerCount(), 0);
});

async function loadedSidebar(f, scan = { scanning: true }) {
  const all = Array.from({ length: 150 }, (_, i) => session(`s${i}`));
  f.load();
  f.reads.at(-1).resolve(view(all.slice(0, 100), 150, 100, { scan }));
  await settle();
  f.load({ offset: f.state().nextOffset, append: true });
  f.reads.at(-1).resolve(view(all.slice(100), 150, 0, { scan }));
  await settle();
  assert.equal(f.state().rows.length, 150);
  return all;
}

test('sidebar scan refresh atomically reloads all appended pages without losing selection or server changes', async () => {
  const f = historyLoadFixture(), all = await loadedSidebar(f);
  f.select(all.at(-1));
  const painted = f.paints.length;
  f.poll();
  assert.equal(f.reads.at(-1).query.offset, 0);
  const first = all.slice(0, 100).map(row => row === all[0] ? { ...row, ws: 'new-ws', wsName: 'New workspace' } : row);
  f.reads.at(-1).resolve(view(first, 149, 100, { scan: { scanning: true } }));
  await settle();
  assert.equal(f.state().rows.length, 150, 'the old range stays mounted until its replacement is complete');
  assert.equal(f.paints.length, painted, 'a partial refresh cannot clamp the scroller to a shorter list');
  assert.equal(f.reads.at(-1).query.offset, 100, 'the appended page is refreshed too');
  f.reads.at(-1).resolve(view(all.slice(101), 149, 0, { scan: { scanning: true } }));
  await settle();
  const current = f.state();
  assert.equal(current.rows.length, 149);
  assert.equal(new Set(current.rows.map(model.vaultKey)).size, current.rows.length);
  assert.equal(current.rows.some(row => row.id === 's100'), false, 'a server-side deletion is not retained');
  assert.equal(current.rows.find(row => row.id === 's0').ws, 'new-ws', 'fresh ownership replaces the old row');
  assert.equal(current.selectedKey, model.vaultKey(all.at(-1)));
  assert.equal(current.nextOffset, 0);
});

test('sidebar drops a completed missing last page and rebases the next refresh', async () => {
  const f = historyLoadFixture(), all = await loadedSidebar(f);
  f.poll();
  f.reads.at(-1).resolve(view(all.slice(0, 100), 100, 0, { scan: { scanning: true, generation: 1 } }));
  await settle();
  assert.equal(f.reads.at(-1).query.offset, 100, 'partial totals do not truncate the requested range');
  f.reads.at(-1).resolve(view([], 100, 0, { scan: { scanning: false, generation: 2 } }));
  await settle();
  assert.equal(f.state().rows.length, 150, 'the scan transition does not publish a mixed shrink');
  assert.equal(f.reads.at(-1).query.offset, 0);
  f.reads.at(-1).resolve(view(all.slice(0, 100), 100, 0, { scan: { scanning: false, generation: 2 } }));
  await settle();
  assert.equal(f.state().rows.length, 100);
  assert.equal(f.state().total, 100);
  assert.equal(f.timerCount(), 0);
  const reads = f.reads.length;
  f.load({ refresh: true });
  assert.equal(f.reads.length, reads + 1);
  assert.equal(f.reads.at(-1).query.offset, 0, 'the completed shrink drops the obsolete page offset');
  f.reads.at(-1).resolve(view(all.slice(0, 100), 100, 0));
  await settle();
});

for (const [name, midPassScan, stableScan, expectedTimers, manual] of [
  ['scan completion', { scanning: false, generation: 2 }, { scanning: false, generation: 2 }, 0, true],
  ['generation change', { scanning: true, generation: 2 }, { scanning: true, generation: 2 }, 1, false],
]) test(`sidebar mid-pass ${name} re-reads before one stable replacement`, async () => {
  const f = historyLoadFixture(), all = await loadedSidebar(f);
  const added = Array.from({ length: 10 }, (_, i) => session(`new${i}`));
  const updated = [...added, ...all];
  f.select(all.at(-1));
  const painted = f.paints.length;
  if (manual) f.load({ refresh: true }); else f.poll();
  f.reads.at(-1).resolve(view(all.slice(0, 100), 150, 100, { scan: { scanning: true, generation: 1 } }));
  await settle();
  f.reads.at(-1).resolve(view(updated.slice(100), 160, 0, { scan: midPassScan }));
  await settle();
  assert.equal(f.reads.length, 5, `mixed pass stopped at rows=${f.state().rows.length}, total=${f.state().total}, timers=${f.timerCount()}`);
  assert.equal(f.reads.at(-1).query.offset, 0, 'the retry starts from the first loaded page');
  assert.equal(f.state().rows.length, 150, 'the mixed pass is not published');
  assert.equal(f.state().total, 150);
  assert.equal(f.paints.length, painted);
  assert.equal(f.timerCount(), 0);
  f.reads.at(-1).resolve(view(updated.slice(0, 100), 160, 100, { scan: stableScan }));
  await settle();
  assert.equal(f.reads.at(-1).query.offset, 100);
  assert.equal(f.state().rows.length, 150, 'the stable pass is atomic too');
  f.reads.at(-1).resolve(view(updated.slice(100), 160, 0, { scan: stableScan }));
  await settle();
  const current = f.state();
  assert.equal(current.rows.length, 160);
  assert.equal(current.total, 160);
  assert.equal(current.nextOffset, 0);
  assert.equal(current.selectedKey, model.vaultKey(all.at(-1)));
  assert.ok(added.every(row => current.rows.some(currentRow => model.vaultKey(currentRow) === model.vaultKey(row))));
  assert.equal(new Set(current.rows.map(model.vaultKey)).size, 160);
  assert.equal(f.paints.length, painted + 1);
  assert.equal(f.timerCount(), expectedTimers);
  assert.deepEqual(Array.from(f.reads, read => read.query.offset), [0, 100, 0, 100, 0, 100]);
  if (manual) assert.deepEqual(Array.from(f.reads.slice(2), read => read.query.refresh), ['1', undefined, undefined, undefined]);
});

test('sidebar query change cancels a delayed consistency retry', async () => {
  const f = historyLoadFixture(), all = await loadedSidebar(f);
  const updated = [session('new'), ...all];
  f.select(all.at(-1));
  f.poll();
  f.reads.at(-1).resolve(view(all.slice(0, 100), 150, 100, { scan: { scanning: true, generation: 1 } }));
  await settle();
  f.reads.at(-1).resolve(view(updated.slice(100), 151, 0, { scan: { scanning: true, generation: 2 } }));
  await settle();
  const stale = f.reads.at(-1);
  assert.equal(stale.query.offset, 0);
  f.changeQuery('replacement');
  f.load();
  assert.equal(stale.signal.aborted, true);
  assert.equal(f.state().rows.length, 0);
  assert.equal(f.state().selectedKey, '');
  const fresh = f.reads.at(-1);
  assert.equal(fresh.query.q, 'replacement');
  fresh.resolve(view([session('fresh')], 1, 0));
  await settle();
  stale.resolve(view(updated.slice(0, 100), 151, 100, { scan: { scanning: true, generation: 2 } }));
  await settle();
  assert.equal(f.state().rows.map(row => row.id).join(','), 'fresh');
  assert.equal(f.state().total, 1);
  assert.equal(f.timerCount(), 0);
});

for (const change of ['query', 'workspace', 'host']) test(`sidebar ${change} change cancels a delayed appended-page refresh`, async () => {
  const f = historyLoadFixture(), all = await loadedSidebar(f);
  f.select(all.at(-1));
  f.poll();
  f.reads.at(-1).resolve(view(all.slice(0, 100), 150, 100, { scan: { scanning: true } }));
  await settle();
  const stale = f.reads.at(-1);
  assert.equal(stale.query.offset, 100);
  if (change === 'query') f.changeQuery('replacement');
  if (change === 'workspace') f.app.wsId = 'new-ws';
  if (change === 'host') f.changeHost('new-host');
  f.load();
  assert.equal(stale.signal.aborted, true);
  assert.equal(f.state().rows.length, 0);
  assert.equal(f.state().selectedKey, '');
  const fresh = f.reads.at(-1);
  fresh.resolve(view([session('fresh')], 1, 0));
  await settle();
  stale.resolve(view(all.slice(100), 150, 0, { scan: { scanning: true } }));
  await settle();
  assert.equal(f.state().rows.map(row => row.id).join(','), 'fresh');
  assert.equal(f.state().selectedKey, '');
  if (change === 'query') assert.equal(fresh.query.q, 'replacement');
  if (change === 'workspace') assert.equal(fresh.query.ws, 'new-ws');
  if (change === 'host') assert.equal(fresh.host, 'new-host');
});

for (const change of ['addition', 'deletion']) {
  for (const transition of ['generation change', 'scan completion', 'generation and scan completion']) test(`sidebar append ${change} across ${transition} replaces the full range`, async () => {
    const f = historyLoadFixture();
    const all = Array.from({ length: 150 }, (_, i) => session(`s${i}`));
    const updated = change === 'addition'
      ? [...Array.from({ length: 10 }, (_, i) => session(`new${i}`)), ...all]
      : all.slice(1);
    const scanning = transition === 'generation change';
    // A scan can complete without another publish, so scanning itself is part
    // of the mounted snapshot even when its generation has not changed.
    const finalScan = { scanning, generation: transition === 'scan completion' ? 1 : 2 };
    f.load();
    f.reads.at(-1).resolve(view(all.slice(0, 100), 150, 100, { scan: { scanning: true, generation: 1 } }));
    await settle();
    f.select(all[99]);
    const painted = f.paints.length;
    f.load({ offset: f.state().nextOffset, append: true });
    f.reads.at(-1).resolve(view(updated.slice(100), updated.length, 0, { scan: finalScan }));
    await settle();
    assert.equal(f.reads.length, 3, `append published mixed rows=${f.state().rows.length}, total=${f.state().total}, timers=${f.timerCount()}`);
    assert.equal(f.reads.at(-1).query.offset, 0);
    assert.equal(f.state().rows.length, 100);
    assert.equal(f.paints.length, painted);
    f.reads.at(-1).resolve(view(updated.slice(0, 100), updated.length, 100, { scan: finalScan }));
    await settle();
    assert.equal(f.reads.at(-1).query.offset, 100);
    assert.equal(f.state().rows.length, 100, 'the first replacement page stays private');
    f.reads.at(-1).resolve(view(updated.slice(100), updated.length, 0, { scan: finalScan }));
    await settle();
    const current = f.state();
    assert.deepEqual(Array.from(current.rows, row => row.id), updated.map(row => row.id));
    assert.equal(new Set(current.rows.map(model.vaultKey)).size, updated.length);
    assert.equal(current.total, updated.length);
    assert.equal(current.nextOffset, 0);
    assert.equal(current.loading, false);
    assert.equal(current.selectedKey, model.vaultKey(all[99]));
    assert.equal(current.scan.scanning, scanning);
    assert.equal(f.paints.length, painted + 1);
    assert.equal(f.timerCount(), scanning ? 1 : 0);
    assert.deepEqual(f.reads.map(read => read.query.offset), [0, 100, 0, 100]);
  });
}

test('sidebar same-generation duplicate append rebuilds the range instead of losing a session', async () => {
  const f = historyLoadFixture();
  const all = Array.from({ length: 150 }, (_, i) => session(`s${i}`));
  const updated = [session('new'), ...all];
  const scan = { scanning: false, generation: 1 };
  f.load();
  f.reads.at(-1).resolve(view(all.slice(0, 100), 150, 100, { scan }));
  await settle();
  f.load({ offset: 100, append: true });
  f.reads.at(-1).resolve(view(updated.slice(100), 151, 0, { scan }));
  await settle();
  assert.equal(f.state().rows.length, 100, 'an overlapping append stays private');
  assert.equal(f.reads.at(-1).query.offset, 0, 'a duplicate page starts a full consistency read');
  f.reads.at(-1).resolve(view(updated.slice(0, 100), 151, 100, { scan }));
  await settle();
  assert.equal(f.reads.at(-1).query.offset, 100);
  f.reads.at(-1).resolve(view(updated.slice(100), 151, 0, { scan }));
  await settle();
  assert.deepEqual(Array.from(f.state().rows, row => row.id), updated.map(row => row.id));
  assert.equal(new Set(f.state().rows.map(model.vaultKey)).size, 151);
  assert.equal(f.state().nextOffset, 0);
  assert.equal(f.timerCount(), 0);
});

test('sidebar sustained duplicate pages stay bounded and preserve the mounted range', async () => {
  const f = historyLoadFixture();
  const all = await loadedSidebar(f, { scanning: false, generation: 1 });
  assert.equal(f.reads.length, 2, 'a clean append does not re-read the mounted page');
  const updated = [session('new'), ...all], scan = { scanning: false, generation: 2 };
  f.select(all.at(-1));
  f.load({ refresh: true });
  // Pass one has a duplicate inside page zero; keep it private too.
  f.reads.at(-1).resolve(view([...updated.slice(0, 99), updated[98]], 151, 100, { scan }));
  await settle();
  assert.equal(f.reads.at(-1).query.offset, 100);
  f.reads.at(-1).resolve(view(updated.slice(100), 151, 0, { scan }));
  await settle();
  assert.equal(f.reads.at(-1).query.offset, 0);
  assert.equal(f.state().rows.length, 150);
  // Pass two overlaps the previous page. Two changing passes must yield.
  f.reads.at(-1).resolve(view(updated.slice(0, 100), 151, 100, { scan }));
  await settle();
  assert.equal(f.reads.at(-1).query.offset, 100);
  f.reads.at(-1).resolve(view([updated[99], ...updated.slice(100, 150)], 151, 0, { scan }));
  await settle();
  assert.equal(f.reads.length, 6, 'two duplicate passes must not start a third immediate pass');
  assert.deepEqual(Array.from(f.reads.slice(2), read => read.query.offset), [0, 100, 0, 100]);
  assert.deepEqual(Array.from(f.state().rows, row => row.id), all.map(row => row.id));
  assert.equal(f.state().selectedKey, model.vaultKey(all.at(-1)));
  assert.equal(f.state().loading, false);
  assert.equal(f.timerCount(), 1);
  assert.deepEqual(f.timerDelays(), [700]);
  f.poll();
  assert.equal(f.reads.length, 7, 'the existing delayed retry starts one replacement');
  assert.equal(f.reads.at(-1).query.offset, 0);
  f.setActive(false);
  assert.equal(f.reads.at(-1).signal.aborted, true);
  assert.equal(f.timerCount(), 0);
});

for (const next of ['timer', 'append']) test(`sidebar deferred append preserves its requested range and mounted snapshot on ${next}`, async () => {
  const f = historyLoadFixture();
  const all = Array.from({ length: 150 }, (_, i) => session(`s${i}`));
  const updated = [...Array.from({ length: 10 }, (_, i) => session(`new${i}`)), ...all];
  f.load();
  f.reads.at(-1).resolve(view(all.slice(0, 100), 150, 100, { scan: { scanning: true, generation: 1 } }));
  await settle();
  f.select(all[99]);
  f.load({ offset: 100, append: true });
  for (const [offset, generation] of [[100, 2], [0, 2], [100, 3]]) {
    assert.equal(f.reads.at(-1).query.offset, offset);
    f.reads.at(-1).resolve(view(updated.slice(offset, offset + 100), 160, offset ? 0 : 100, { scan: { scanning: false, generation } }));
    await settle();
  }
  assert.equal(f.reads.length, 4, 'a mismatched append gets one immediate full re-read');
  assert.equal(f.state().loading, false);
  assert.equal(f.state().rows.length, 100);
  assert.equal(f.state().total, 150);
  assert.equal(f.state().scan.generation, 3);
  assert.equal(f.state().scan.scanning, false, 'progress reflects the latest read, not the mounted snapshot');
  assert.equal(f.timerCount(), 1);
  if (next === 'timer') f.poll();
  else {
    f.load({ offset: f.state().nextOffset, append: true });
    f.reads.at(-1).resolve(view(updated.slice(100), 160, 0, { scan: { scanning: false, generation: 3 } }));
    await settle();
    assert.equal(f.reads.length, 6, 'the displayed scan stamp cannot bless the older mounted rows');
  }
  assert.equal(f.reads.at(-1).query.offset, 0);
  f.reads.at(-1).resolve(view(updated.slice(0, 100), 160, 100, { scan: { scanning: false, generation: 3 } }));
  await settle();
  assert.equal(f.reads.at(-1).query.offset, 100, 'the delayed replacement includes the requested appended page');
  assert.equal(f.state().rows.length, 100);
  f.reads.at(-1).resolve(view(updated.slice(100), 160, 0, { scan: { scanning: false, generation: 3 } }));
  await settle();
  assert.deepEqual(Array.from(f.state().rows, row => row.id), updated.map(row => row.id));
  assert.equal(f.state().total, 160);
  assert.equal(f.state().selectedKey, model.vaultKey(all[99]));
  assert.equal(f.timerCount(), 0);
});

async function changingSidebarPasses(f, all, generation, scanning = true) {
  const started = f.reads.length;
  for (let page = 0; page < 4; page++) {
    const offset = page % 2 ? 100 : 0;
    const read = f.reads.at(-1);
    assert.equal(read.query.offset, offset);
    read.resolve(view(all.slice(offset, offset + 100), all.length, offset ? 0 : 100, {
      scan: { scanning, generation: generation + page, scanned: (generation + page) * 32, total: 2000 },
    }));
    await settle();
  }
  assert.equal(f.reads.length, started + 3, `unbounded retry: reads=${f.reads.length}, loading=${f.state().loading}, timers=${f.timerCount()}`);
  assert.equal(f.state().loading, false);
  assert.equal(f.state().scan.generation, generation + 3);
  assert.equal(f.state().scan.scanned, (generation + 3) * 32);
  assert.equal(f.state().scan.scanning, scanning);
  assert.equal(f.timerCount(), 1);
  assert.deepEqual(f.timerDelays(), [700]);
}

test('sidebar sustained generation churn yields between bounded loads and converges without rescanning', async () => {
  const f = historyLoadFixture(), all = await loadedSidebar(f);
  f.select(all.at(-1));
  for (let round = 0; round < 6; round++) {
    if (round === 0) f.load({ refresh: true }); else f.poll();
    await changingSidebarPasses(f, all, round * 4 + 1, round !== 5);
    assert.deepEqual(Array.from(f.state().rows, row => row.id), all.map(row => row.id));
    assert.equal(f.state().total, all.length);
    assert.equal(f.state().selectedKey, model.vaultKey(all.at(-1)));
  }
  const updated = [session('new'), ...all.slice(1)];
  f.poll();
  f.reads.at(-1).resolve(view(updated.slice(0, 100), 150, 100, { scan: { scanning: false, generation: 25 } }));
  await settle();
  assert.equal(f.state().rows[0].id, 's0', 'the stable replacement remains atomic');
  f.reads.at(-1).resolve(view(updated.slice(100), 150, 0, { scan: { scanning: false, generation: 25 } }));
  await settle();
  assert.deepEqual(Array.from(f.state().rows, row => row.id), updated.map(row => row.id));
  assert.equal(f.state().loading, false);
  assert.equal(f.state().scan.scanning, false);
  assert.equal(f.state().selectedKey, model.vaultKey(all.at(-1)));
  assert.equal(f.timerCount(), 0);
  assert.deepEqual(f.reads.slice(2, 6).map(read => read.query.refresh), ['1', undefined, undefined, undefined]);
  assert.ok(f.reads.slice(3).every(read => read.query.refresh === undefined));
});

for (const phase of ['timer', 'page']) {
  for (const change of ['query', 'scope', 'workspace', 'host']) test(`sidebar ${change} cancels the deferred churn ${phase}`, async () => {
    const f = historyLoadFixture(), all = await loadedSidebar(f);
    f.select(all.at(-1));
    f.poll();
    await changingSidebarPasses(f, all, 1, false);
    let stale;
    if (phase === 'page') {
      f.poll();
      f.reads.at(-1).resolve(view(all.slice(0, 100), 150, 100, { scan: { scanning: true, generation: 5 } }));
      await settle();
      stale = f.reads.at(-1);
      assert.equal(stale.query.offset, 100);
    }
    if (change === 'query') f.changeQuery('replacement');
    if (change === 'scope') f.changeScope('all');
    if (change === 'workspace') f.app.wsId = 'new-ws';
    if (change === 'host') f.changeHost('new-host');
    f.load();
    if (stale) assert.equal(stale.signal.aborted, true);
    assert.equal(f.state().rows.length, 0);
    assert.equal(f.state().selectedKey, '');
    assert.equal(f.timerCount(), 0);
    if (change === 'scope') assert.equal(f.reads.at(-1).query.ws, undefined);
    f.reads.at(-1).resolve(view([session('fresh')], 1, 0));
    await settle();
    const reads = f.reads.length;
    if (stale) stale.resolve(view(all.slice(100), 150, 0, { scan: { scanning: true, generation: 6 } }));
    await settle();
    assert.equal(f.state().rows.map(row => row.id).join(','), 'fresh');
    assert.equal(f.reads.length, reads, 'the cancelled page cannot restart consistency reads');
    assert.equal(f.timerCount(), 0);
    f.visibility(true);
    f.visibility(false);
    assert.equal(f.reads.length, reads, 'visibility cannot restore the cancelled replacement');
  });
}
