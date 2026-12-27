// Runs in a VM with in-memory HTTP/socket/terminal/DOM adapters. No browser,
// server or actual Agent CLI is started. Invoke with --experimental-vm-modules.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { SourceTextModule, SyntheticModule } from 'node:vm';
import * as model from '../js/background-model.js';

class Element {
  constructor(sel, attrs, children) { this.sel = sel; this.attrs = attrs || {}; this.children = children.flat().filter((x) => x != null); this.value = this.attrs.value || ''; }
  get options() { return this.children; }
  replaceChildren(...children) { this.children = children; }
  setAttribute(key, value) { this.attrs[key] = value; }
}
function h(sel, attrs, ...children) {
  if (attrs instanceof Element || typeof attrs !== 'object') { children.unshift(attrs); attrs = null; }
  return new Element(sel, attrs, children);
}
const find = (el, sel) => el?.sel === sel ? el : el?.children?.map((c) => find(c, sel)).find(Boolean);
const handlers = new Map();
const bus = {
  on(name, fn) { if (!handlers.has(name)) handlers.set(name, []); handlers.get(name).push(fn); },
  emit(name, value) { for (const fn of handlers.get(name) || []) fn(value); },
};
const profiles = [
  { name: 'Native', engine: 'claude', available: true, command: 'claude' },
  { name: 'Wrapper', engine: 'claude', available: true, command: 'gemcc' },
  { name: 'Codex', engine: 'codex', available: true, command: 'codex' },
  { name: 'Other', engine: 'other', available: true, command: 'gemini' },
];
const ws = { id: 'one', roots: [{ path: '/repo', name: 'repo' }] };
const app = { wsId: null, ws: null, profiles };
let finishAttach;
const sockets = [], requests = [], adopted = [], focused = [];
const hostClient = { host: 'self' };
let focusedHost = 'self', profileReads = 0, holdCatalog = null;
// The window's event socket (events.js): subscribing again for a feed replaces
// its subscription, unsubscribing leaves it.
const feed = { current: null };
const events = {
  subscribeFeed(src, ws, params, h) {
    assert.equal(src, 'background');
    if (feed.current) feed.current.closed = true;
    const sub = { src, ws, params, h };
    sockets.push(sub); feed.current = sub;
    return sub;
  },
  unsubscribeFeed(src) { assert.equal(src, 'background'); if (feed.current) feed.current.closed = true; feed.current = null; },
};
const actions = [], replies = [], menus = [], confirms = [], dialogs = [], toasts = [], viewed = [];
const api = {
  profiles: async () => { profileReads++; if (holdCatalog) await holdCatalog; return profiles; },
  attachBackground: (body) => { requests.push(body); return new Promise((resolve) => { finishAttach = resolve; }); },
  backgroundAction: async (action, body) => { actions.push([action, body]); return replies.shift()(); },
};
const refused = (output, value) => () => { throw Object.assign(new Error('rm 未执行'), { status: 409, body: { output, ...value } }); };
const deps = {
  './navigation.js': await import('../js/navigation.js'),
  './api.js': { api, apiFor: () => api, LiveSocket: class {} }, './events.js': events, './host-client.js': { activeClient: () => hostClient, activeHostID: () => focusedHost }, './state.js': { app, hostFocused: (hostID) => hostID === focusedHost, focusRef: () => ({ hostID: focusedHost, wsID: app.wsId }), stillFocused: (ref) => !!ref && ref.hostID === focusedHost && ref.wsID === app.wsId },
  './profiles-cache.js': { refreshProfiles: async () => { const hostID = focusedHost; const list = await api.profiles(); if (focusedHost === hostID) app.profiles = list; return list; } },
  './util.js': { bus, h, cliLogo: (name) => h('logo', name), icon: (name) => h('icon', name) },
  './ui.js': {
    toast: (msg, kind) => toasts.push([msg, kind || '']),
    toastError: (prefix, e, opts) => toasts.push([prefix + (e?.message || e), opts?.kind || 'err']),
    contextMenu: (x, y, items) => menus.push(items.filter((i) => i.label)),
    confirmDialog: async (title, message, opts) => { dialogs.push({ title, message, opts }); return confirms.shift(); },
    modal: async ({ title, body, buttons }) => { dialogs.push({ title, body, buttons }); return confirms.shift(); },
  },
  './error-model.js': await import('../js/error-model.js'),
  './terminals.js': { adoptTerminal: (...a) => adopted.push(a), focusTerminal: (id) => focused.push(id), defaultSize: () => ({ cols: 90, rows: 25 }) },
  './background-model.js': model,
  // The real table: the row's state words are what this check reads (FT112-01).
  './status-words.js': await import('../js/status-words.js'),
};
globalThis.window = { addEventListener() {} };
const source = await readFile(new URL('../js/background.js', import.meta.url), 'utf8');
const viewer = new SyntheticModule(['viewText'], function () { this.setExport('viewText', (text, opts) => viewed.push([text, opts])); });
await viewer.link(() => {}); await viewer.evaluate();
const mod = new SourceTextModule(source, { importModuleDynamically: (path) => { assert.equal(path, './data-viewer.js'); return viewer; } });
await mod.link((path) => {
  assert.ok(deps[path], 'unexpected dependency ' + path);
  return new SyntheticModule(Object.keys(deps[path]), function () { for (const [key, value] of Object.entries(deps[path])) this.setExport(key, value); });
});
await mod.evaluate();
const { withBackgroundAgents, backgroundControls, backgroundRow } = mod.namespace;
assert.equal(sockets.length, 0);
assert.equal(backgroundControls(), null);

app.wsId = 'one'; app.ws = ws; bus.emit('workspace');
await Promise.resolve();
assert.equal(sockets.length, 1);
assert.equal(sockets[0].ws, 'one');
assert.deepEqual(sockets[0].params, {});
assert.equal(requests.length, 0, 'listing does not attach');
const controls = backgroundControls(), picker = find(controls, 'select');
assert.deepEqual(picker.options.map((o) => o.value), ['Native', 'Wrapper']);
const job = { id: 'job123', cwd: '/repo/src', name: 'fix auth', state: 'working' };
sockets[0].h.onData({ profile: 'Native', sessions: [job] });
assert.equal(backgroundControls(), controls);
assert.equal(find(backgroundControls(), 'select'), picker, 'events retain the focused picker');
assert.equal(picker.value, 'Native');
let card = withBackgroundAgents(new Map(), ws).get('root:/repo')[0];
assert.equal(card.state, 'working');
const row = backgroundRow(card, 2);
const pending = row.attrs.onclick();
await row.attrs.onclick();
assert.deepEqual(requests, [{ ws: 'one', profile: 'Native', id: 'job123', cols: 90, rows: 25 }]);
assert.equal(adopted.length, 0, 'wait for server-created terminal');
const terminal = { id: 'terminal1', ws: 'one', cwd: '/repo/src', context: 'root:/repo' };
finishAttach(terminal); await pending;
assert.deepEqual(adopted, [[{ ...terminal, hostID: 'self' }, { placement: 'tab', focus: false }]]);
assert.deepEqual(focused, ['terminal1']);

// FT149-01 row menu: logs / stop / rm, each a server action on this job.
const menuOf = (r) => {
  find(r, 'button.btn.sm.bg-more').attrs.onclick({ stopPropagation() {}, currentTarget: { getBoundingClientRect: () => ({ left: 0, bottom: 0 }) } });
  return Object.fromEntries(menus.at(-1).map((i) => [i.label, i]));
};
const settle = () => new Promise((resolve) => setTimeout(resolve, 0));
const target = { ws: 'one', profile: 'Native', id: 'job123' };
replies.push(async () => ({ text: '❯ 1. 红色' }));
menuOf(row)['看最近输出'].onClick(); await settle();
assert.deepEqual(actions.shift(), ['logs', target]);
assert.deepEqual(viewed, [['❯ 1. 红色', { title: 'fix auth · 最近输出', sub: 'Native · job123' }]]);
confirms.push(false);
menuOf(row)['停止…'].onClick(); await settle();
assert.match(dialogs.shift().message, /对话会保留，之后可以再接入/);
assert.equal(actions.length, 0, 'cancelled stop runs nothing');
confirms.push(true); replies.push(async () => ({ output: 'stopped job123' }));
menuOf(row)['停止…'].onClick(); await settle();
dialogs.shift();
assert.deepEqual(actions.shift(), ['stop', target]);
assert.deepEqual(toasts.pop(), ['已停止「fix auth」', '']);
// rm: the first call never carries a discard value. The user confirms the
// CLI's refusal; meanwhile a commit lands, so the CLI refuses the stale value
// with a new one, which is shown and confirmed again before it is sent.
confirms.push(true, true, true);
replies.push(refused('2 unpushed commits … --discard-unpushed V1', { discard: 'V1' }), refused('3 unpushed commits … --discard-unpushed V2', { discard: 'V2' }), async () => ({ output: 'removed job123' }));
menuOf(row)['删除…'].onClick(); await settle(); await settle();
assert.equal(dialogs.shift().opts.danger, true);
assert.deepEqual(actions.splice(0), [['rm', target], ['rm', { ...target, discard: 'V1' }], ['rm', { ...target, discard: 'V2' }]]);
const [firstRefusal, secondRefusal] = dialogs.splice(0);
assert.equal(find(firstRefusal.body, 'pre.bg-refusal').children[0], '2 unpushed commits … --discard-unpushed V1');
assert.equal(find(secondRefusal.body, 'pre.bg-refusal').children[0], '3 unpushed commits … --discard-unpushed V2');
assert.equal(secondRefusal.buttons.find((b) => b.danger).value, true);
assert.deepEqual(toasts.pop(), ['已删除「fix auth」', '']);
// Declining the refusal, or a refusal without a value, sends nothing more.
for (const value of [{ discard: 'V3' }, {}]) {
  confirms.push(true, false);
  replies.push(refused('The worktree has uncommitted changes.', value));
  menuOf(row)['删除…'].onClick(); await settle(); await settle();
  assert.equal(actions.splice(0).length, 1);
  const shown = dialogs.splice(0)[1];
  assert.equal(shown.buttons.length, value.discard ? 2 : 1, 'no value: nothing to confirm');
}
replies.push(async () => { throw Object.assign(new Error('CLI 超时'), { status: 500 }); });
menuOf(row)['看最近输出'].onClick(); await settle();
actions.shift();
assert.deepEqual(toasts.pop(), ['读取最近输出失败：CLI 超时', 'err']);
assert.equal(toasts.length, 0);

sockets[0].h.onState('retry');
card = withBackgroundAgents(new Map(), ws).get('root:/repo')[0];
assert.equal(card.state, 'unknown');
assert.equal(find(backgroundRow(card, 2), 'button.btn.sm').attrs.disabled, true);
await backgroundRow(card, 2).attrs.onclick();
assert.equal(requests.length, 1, 'an unknown/disconnected job cannot attach');
sockets[0].h.onData({ profile: 'Native', sessions: [], error: 'unsupported --json' });
assert.equal(withBackgroundAgents(new Map(), ws).get('root:/repo').length, 1, 'failed query keeps last known jobs');
assert.match(find(backgroundControls(), 'div.bg-message').textContent, /unsupported --json/);
assert.equal(find(backgroundControls(), 'div.bg-message').attrs.role, 'alert');
sockets[0].h.onData({ profile: 'Native', sessions: [] });
assert.equal(withBackgroundAgents(new Map(), ws).size, 0, 'successful empty push removes jobs');

picker.value = 'Wrapper'; picker.attrs.onchange({ target: picker });
await Promise.resolve();
assert.equal(sockets[0].closed, true);
assert.equal(sockets[1].ws, 'one');
assert.deepEqual(sockets[1].params, { profile: 'Wrapper' });
sockets[0].h.onData({ profile: 'Native', sessions: [job] });
assert.equal(withBackgroundAgents(new Map(), ws).size, 0, 'late messages from the old CLI are discarded');
sockets[1].h.onData({ profile: 'Wrapper', sessions: [job] });
card = withBackgroundAgents(new Map(), ws).get('root:/repo')[0];
const oldWorkspaceAttach = backgroundRow(card, 2).attrs.onclick();
app.wsId = 'two'; app.ws = { id: 'two', roots: [{ path: '/other', name: 'other' }] };
bus.emit('workspace');
finishAttach({ id: 'old-workspace', cwd: job.cwd }); await oldWorkspaceAttach;
assert.equal(adopted.length, 1, 'late attach does not add a terminal to a different workspace');
assert.equal(sockets[1].closed, true);
assert.equal(sockets[2].ws, 'two');
assert.deepEqual(sockets[2].params, {}, 'workspace switch uses default CLI');
assert.equal(withBackgroundAgents(new Map(), app.ws).size, 0);
// The CLI catalog belongs to the focused host: a workspace switch reuses it,
// focusing another host reads that host's, and an answer that arrives after the
// page moved on is not taken for the host that is now focused.
const tick = () => new Promise((resolve) => setTimeout(resolve, 0));
await tick();
assert.equal(profileReads, 1, 'the catalog was read once for the host, not again on a workspace switch');
focusedHost = 'host-b'; bus.emit('host', 'host-b'); bus.emit('workspace');
await tick();
assert.equal(profileReads, 2, 'focusing another host reads that host\'s catalog');
let releaseCatalog;
holdCatalog = new Promise((resolve) => { releaseCatalog = resolve; });
focusedHost = 'host-c'; bus.emit('host', 'host-c'); bus.emit('workspace');
await tick();
assert.equal(profileReads, 3, 'the third host\'s read is in flight');
focusedHost = 'host-d'; bus.emit('host', 'host-d');
holdCatalog = null; releaseCatalog(); await tick();
bus.emit('workspace'); await tick();
assert.equal(profileReads, 4, 'a catalog that arrived after the focus moved on was not cached for the new host');
bus.emit('workspace'); await tick();
assert.equal(profileReads, 4, 'and the new host\'s own catalog is cached once read');
const before = sockets.length;
app.wsId = null; app.ws = null; bus.emit('workspace');
assert.equal(sockets[sockets.length - 1].closed, true);
assert.equal(sockets.length, before, 'no workspace: no socket');
assert.equal(backgroundControls(), null);
console.log('background UI interaction checks passed');
