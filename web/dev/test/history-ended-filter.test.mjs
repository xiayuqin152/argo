import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync, existsSync } from 'node:fs';
import vm from 'node:vm';
import * as history from '../../js/agent-history-model.js';
import { vaultKey, vaultQuery, vaultResumeTarget } from '../../js/session-vault-model.js';
import { snippetParts, matchRoleLabel, sessionCliChoice } from '../../js/sessions-model.js';
import { beginNavigation } from '../../js/navigation.js';

// Read actual implementation modules from the sparse candidate or fixed R5.
const overlay = new URL('../../js/', import.meta.url);
const base = process.env.ARGO_HISTORY_BASE_JS ? new URL(process.env.ARGO_HISTORY_BASE_JS) : overlay;
const read = name => readFileSync(existsSync(new URL(name, overlay)) ? new URL(name, overlay) : new URL(name, base), 'utf8');
const plain = value => JSON.parse(JSON.stringify(value));
const settle = async () => { for (let i = 0; i < 12; i++) await Promise.resolve(); };
const row = (id, extra = {}) => ({ engine: 'claude', id, ws: 'w1', context: 'root:/w1', project: 'p1', title: id, profile: 'fixture', messages: 2,
  source: 'native:' + id, updated: '2026-11-14T10:00:00Z', ended: '2026-11-14T09:00:00Z', endReason: 'exit', exitCode: 0, ...extra });
const page = (rows, extra = {}) => ({ sessions: rows, total: rows.length, nextOffset: 0, scan: { generation: 1, scanning: false }, ...extra });

test('default query is unchanged; end filters retain source scope and add only end', () => {
  const filters = { ws: 'w1', project: 'p1', engine: 'codex', task: 'worktree', who: 'mine', hideEmpty: true, favorites: true, body: true, q: ' needle ' };
  const before = vaultQuery(filters, 100);
  assert.equal(Object.hasOwn(before, 'end'), false);
  for (const end of ['any', 'exit']) {
    assert.deepEqual(history.historyQuery({ ...filters, end }, 100), { ...before, end });
  }
});

test('ended pages retain exact server order, including sub-millisecond times and identity ties', () => {
  const rows = [row('new', { ended: '2026-11-14T11:00:00Z' }),
    row('b', { ended: '2026-11-14T09:00:00.123456789Z', title: 'Z' }),
    row('a', { ended: '2026-11-14T09:00:00.123456788Z', title: 'A', updated: '2030-01-01' }),
    row('same', { ended: '2026-11-14T09:00:00.123456788Z', engine: 'codex' })];
  const sorted = history.sortHistoryRows(rows, 'ended');
  assert.deepEqual(sorted.map(vaultKey), ['claude\0new\0native:new', 'claude\0b\0native:b', 'claude\0a\0native:a', 'codex\0same\0native:same']);
  assert.notEqual(sorted, rows, 'callers still get an independent array');
  const labels = [
    [row('zero'), '正常退出'],
    [row('bad', { exitCode: 7 }), '退出码 7'],
    [row('unknown-code', { exitCode: null }), '退出码未知'],
    [row('closed', { endReason: 'user_close', exitCode: null }), '你关闭的'],
    [row('unknown', { endReason: '', exitCode: null }), '结束原因未知'],
  ];
  for (const [s, short] of labels) {
    assert.equal(history.historyRowMeta(s).ended.short, short);
    assert.doesNotMatch(history.historyRowMeta(s).ended.long, /成功完成/);
  }
  assert.equal(Object.hasOwn(history.historyRowMeta({ engine: 'claude' }), 'ended'), false);
  assert.match(history.historyCountText({ shown: 1, total: 1, end: 'any' }), /有结束记录/);
  assert.match(history.historyEmpty({ end: 'exit' }).title, /exit 0/);
});

// Production panel + event handlers + real row models, controlled only at
// DOM/API/clock boundaries. This starts no service, browser or terminal.
function fixture() {
  class Element {
    constructor(selector) { this.selector = selector; this.children = []; this.dataset = {}; this.isConnected = true; this.value = ''; this.classList = { toggle() {} }; }
    append(...children) { this.children.push(...children); }
    replaceChildren(...children) { this.children = children.flat(Infinity); }
    setAttribute(name, value) { this[name] = value; }
    closest() { return null; }
    querySelectorAll() { return []; }
    getBoundingClientRect() { return { left: 0, bottom: 0 }; }
    focus() {}
    get textContent() { return this.children.map(n => n instanceof Element ? n.textContent : String(n ?? '')).join(''); }
    set textContent(text) { this.children = [text]; }
  }
  const h = (selector, attrs, ...children) => {
    if (!attrs || attrs instanceof Element || Array.isArray(attrs) || typeof attrs !== 'object') { children.unshift(attrs); attrs = {}; }
    const node = Object.assign(new Element(selector), attrs);
    node.replaceChildren(...children.filter(v => v != null && v !== false));
    return node;
  };
  const events = new Map(), reads = [], emitted = [], menus = [], timers = new Map();
  let timerID = 0, host = 'a';
  const bus = {
    on(name, fn) { if (!events.has(name)) events.set(name, []); events.get(name).push(fn); },
    emit(name, value) { emitted.push([name, value]); for (const fn of events.get(name) || []) fn(value); },
  };
  const app = { wsId: 'w1', ws: { projectId: 'p1' }, workspaces: [{ id: 'w1', projectId: 'p1' }, { id: 'w2', projectId: 'p2' }], agents: new Map(), agentsByWs: { bound: () => new Map() } };
  const context = {
    ...history, vaultKey, vaultResumeTarget, snippetParts, matchRoleLabel, h, bus, app, document: { hidden: false, addEventListener() {} }, AbortController,
    morph: (parent, next) => parent.replaceChildren(...next),
    activeHostID: () => host,
    apiFor: hostID => ({ sessionVault(query, signal) {
      return new Promise((resolve, reject) => reads.push({ hostID, query, signal, resolve, reject }));
    } }),
    hostDirectory: () => ({ list: () => [{ id: 'a', name: 'A' }, { id: 'b', name: 'B', kind: 'remote' }] }),
    cachedProfiles: () => [], refreshProfiles: async () => [], icon: () => '', cliLogo: () => '', cliLabel: x => x,
    timeTag: at => h('time.ahp-when', { at }, at),
    sessionDragAttrs: () => ({}), sessionFavoriteButton: () => null, toast() {},
    contextMenu(_x, _y, items) { const menu = { items, _setItems(next) { this.items = next; } }; menus.push(menu); return menu; },
    rightPanel: () => 'history', setRightPanel() {},
    setTimeout(fn) { timers.set(++timerID, fn); return timerID; }, clearTimeout: id => timers.delete(id),
  };
  const soon = read('util.js').match(/^export const soon = .*;$/m)[0].replace('export ', '');
  const source = read('agent-history.js').replace(/^import [^;]*;\n/gm, '').replace(/^export /gm, '');
  vm.runInNewContext(soon + '\n' + source + '\nthis.init = initAgentHistoryPanel;', context);
  const root = new Element('root');
  context.init(root); bus.emit('right-panel', 'history');
  const all = (node, predicate) => [node, ...node.children.filter(n => n instanceof Element).flatMap(n => all(n, () => true))].filter(predicate);
  const find = predicate => all(root, predicate)[0];
  return {
    app, bus, emitted, reads, root, context, all, find,
    async answer(rows, extra) { reads.at(-1).resolve(page(rows, extra)); await settle(); },
    filter(label) { find(n => n['aria-label'] === '筛选会话').onclick(); menus.at(-1).items.find(i => i.label === label).onClick(); },
    more() { find(n => n.selector === 'button.btn.sm.ahp-more').onclick(); },
    host(id) { const select = find(n => n.selector === 'select.ahp-host'); select.value = id; select.onchange(); },
    workspace(id) { app.wsId = id; app.ws = { projectId: app.workspaces.find(w => w.id === id).projectId }; bus.emit('workspace'); for (const [id, fn] of [...timers]) { timers.delete(id); fn(); } },
    titles: () => all(root, n => n.selector === 'span.ahp-row-title').map(n => n.textContent),
  };
}

test('switching end filter resets paging, aborts and ignores late success/failure', async () => {
  const f = fixture();
  await f.answer([row('default')], { total: 101, nextOffset: 100 });
  f.more(); const oldMore = f.reads.at(-1);
  assert.equal(oldMore.query.offset, 100);
  f.filter('已结束');
  assert.equal(oldMore.signal.aborted, true);
  assert.equal(f.reads.at(-1).query.offset, 0);
  assert.equal(f.reads.at(-1).query.end, 'any');
  assert.equal(f.reads.at(-1).query.ws, 'w1');
  assert.deepEqual(f.titles(), []);
  const oldEnd = f.reads.at(-1);
  f.filter('正常退出（exit 0）');
  assert.equal(oldEnd.signal.aborted, true);
  assert.equal(f.reads.at(-1).query.end, 'exit');
  await f.answer([row('exit0')]);
  oldMore.resolve(page([row('stale-page')])); oldEnd.reject(new Error('old filter error')); await settle();
  assert.deepEqual(f.titles(), ['exit0']);
  assert.equal(f.find(n => n.selector === 'div.ahp-banner').textContent, '');
  assert.equal(f.find(n => n.selector === 'button.ahp-sort').disabled, true);
  assert.match(f.find(n => n.selector === 'button.ahp-sort').textContent, /结束时间/);
  assert.match(f.find(n => n.selector === 'span.ahp-count').textContent, /有结束记录/);
  f.filter('全部结束状态');
  assert.equal(Object.hasOwn(f.reads.at(-1).query, 'end'), false);
  assert.equal(f.reads.at(-1).query.offset, 0);
  assert.equal(f.find(n => n.selector === 'button.ahp-sort').disabled, false);
  assert.match(f.find(n => n.selector === 'button.ahp-sort').textContent, /最后更新/);
  assert.equal(f.emitted.some(([name]) => name === 'session-launch'), false);
});

test('end filter remains isolated by host/workspace and read-only opening preserves native source identity', async () => {
  const f = fixture();
  await f.answer([]); f.filter('已结束');
  const oldWS = f.reads.at(-1);
  f.workspace('w2');
  assert.equal(oldWS.signal.aborted, true);
  assert.equal(f.reads.at(-1).query.ws, 'w2');
  assert.equal(f.reads.at(-1).query.end, 'any');
  const oldHost = f.reads.at(-1);
  f.host('b');
  assert.equal(oldHost.signal.aborted, true);
  assert.equal(f.reads.at(-1).hostID, 'b');
  assert.equal(f.reads.at(-1).query.ws, undefined, 'another host has its own scope');
  const selected = row('source', { ws: 'original', context: 'root:/original', matches: [{ role: 'assistant', offset: 456, snippet: 'needle', ranges: [[0, 6]] }] });
  await f.answer([selected]);
  oldWS.resolve(page([row('old-workspace')])); oldHost.resolve(page([row('old-host')])); await settle();
  assert.deepEqual(f.titles(), ['source']);
  const button = f.find(n => n['aria-label'] === '查看记录');
  button.onclick({ stopPropagation() {} });
  const opened = f.emitted.filter(([name]) => name === 'session-open');
  assert.deepEqual(plain(opened), [['session-open', { hostID: 'b', session: selected, ws: 'original', ctx: 'root:/original', match: selected.matches[0], query: '' }]]);
  assert.equal(f.emitted.some(([name]) => name === 'session-launch'), false);
  assert.equal(f.find(n => n.selector === 'time.ahp-when').at, selected.ended);
  const meta = f.find(n => n.selector === 'div.ahp-row-meta');
  assert.match(meta.textContent, /正常退出/);
  assert.equal(meta.children.length, 6, 'reuse the existing metadata cells, adding no row');
});

test('explicit resume keeps current workspace/newTab and exact source host/session/profile API', async () => {
  const section = (source, from, until) => {
    const a = source.indexOf(from), b = source.indexOf(until, a + from.length);
    assert.ok(a >= 0 && b > a);
    return source.slice(a, b).replace(/^export /gm, '');
  };
  const candidate = section(read('agent-history.js'), 'function chosen(s)', 'function showLocation(');
  const main = section(read('main.js'), "bus.on('session-launch',", '// The history panel\'s row click');
  const launch = section(read('sessions.js'), 'export async function launchNativeSession(', '// History is the right sidebar');
  // Preserve the panel's real selection state and profile resolution. A saved
  // profile is not a user override; a sole candidate is only an autoProfile hint.
  for (const [label, saved, choice, expected] of [
    ['explicit same-name', 'fixture', 'fixture', { profile: 'fixture' }],
    ['explicit other CLI', 'fixture', 'chosen', { profile: 'chosen' }],
    ['saved default', 'fixture', undefined, {}],
    ['unknown CLI default', '', undefined, { autoProfile: 'automatic' }],
  ]) {
    let activeHost = 'a', panelHost = 'a';
    const app = { wsId: 'current', workspaces: [{ id: 'current' }, { id: 'original' }] };
    const handlers = new Map(), pending = [], requests = [], picked = new Map();
    const selected = row('ended-native', { ws: 'original', context: 'root:/original', profile: saved, resumeProfiles: ['automatic'] });
    if (choice !== undefined) {
      picked.set(`a\0${vaultKey(selected)}`, choice);
      picked.set(`b\0${vaultKey(selected)}`, choice);
    }
    const context = {
      app, vaultResumeTarget, vaultKey, picked, sessionCliChoice, cliLabel: name => name,
      profiles: [{ name: 'automatic', engine: 'claude', available: true }],
      currentHost: () => panelHost, hostIsActive: () => activeHost === panelHost, activeHostID: () => activeHost,
      focusRef: () => ({ hostID: activeHost, wsID: app.wsId }), stillFocused: ref => ref.hostID === activeHost && ref.wsID === app.wsId, beginNavigation,
      bus: { on(name, fn) { handlers.set(name, fn); }, emit(name, payload) { pending.push(handlers.get(name)(payload)); } },
      async focusHost(host, { ws }) { activeHost = host; app.wsId = ws; }, async switchWorkspace(ws) { app.wsId = ws; },
      apiFor: host => ({ async resumeSession(id, body) { requests.push({ host, id, body }); return { id: 'inert-terminal', ws: body.ws }; } }),
      adoptTerminal: () => ({ key: 'inert' }), revealPane() {}, sessionDropPlacement() {}, placePaneTabBefore() {},
      toast() {}, toastError: (prefix, error) => { throw new Error(prefix + error.message); }, openTerminal: () => { throw new Error('unexpected terminal branch'); },
    };
    vm.runInNewContext(launch + '\n' + main + '\n' + candidate + '\nthis.resumeRow = resumeSession;', context);
    await context.resumeRow(selected); await Promise.all(pending.splice(0));
    panelHost = 'b'; await context.resumeRow(selected); await Promise.all(pending.splice(0));
    assert.deepEqual(plain(requests), [
      { host: 'a', id: selected.id, body: { ws: 'current', engine: 'claude', source: selected.source, ...expected, context: '', newTab: true } },
      { host: 'b', id: selected.id, body: { ws: 'original', engine: 'claude', source: selected.source, ...expected, context: '', newTab: true } },
    ], label);
    assert.deepEqual([...picked], choice === undefined ? [] : [[`a\0${vaultKey(selected)}`, choice], [`b\0${vaultKey(selected)}`, choice]], label + ' preserves selection intent');
  }
});
