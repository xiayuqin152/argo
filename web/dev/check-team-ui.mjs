// Executes the production DOM builder and transcript pane, with inert DOM,
// terminal and API adapters. No browser, server or agent process is started.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { createContext, SourceTextModule, SyntheticModule } from 'node:vm';
import * as model from '../js/team-model.js';

class Node {}
class Text extends Node { constructor(text) { super(); this.textContent = text; } }
class Element extends Node {
  constructor(tag) { super(); this.tagName = tag; this.attrs = {}; this.children = []; this.events = {}; this.dataset = {}; this.style = {}; this.className = ''; this.classList = { add: (...names) => { this.className = [...new Set([...this.className.split(/\s+/).filter(Boolean), ...names])].join(' '); } }; this.isConnected = true; }
  append(...kids) { this.children.push(...kids); }
  prepend(...kids) { this.children.unshift(...kids); }
  replaceChildren(...kids) { this.children = kids; }
  setAttribute(k, v) { this.attrs[k] = v; }
  addEventListener(k, fn) { this.events[k] = fn; }
  querySelector(selector) {
    const classMatch = selector.match(/^\.([\w-]+)$/);
    if (classMatch) return walk(this).slice(1).find((node) => node.className?.split(/\s+/).includes(classMatch[1])) || null;
    const match = selector.match(/^\[data-row="(\d+)"\]\[data-field="([^"]+)"\]$/);
    assert.ok(match, 'unsupported role-field selector: ' + selector);
    return walk(this).find((n) => String(n.dataset?.row) === match[1] && n.dataset?.field === match[2]) || null;
  }
  set textContent(v) { this.children = [new Text(v)]; }
  get textContent() { return this.children.map((c) => c.textContent).join(''); }
  set innerHTML(_) { assert.fail('task data entered an HTML sink'); }
  get value() { return this._value ?? this.attrs.value; } // an input shows its value attribute until typed into
  set value(v) { this._value = v; }
  remove() { this.removed = true; }
  focus() {}
}
const walk = (el) => [el, ...(el.children || []).flatMap(walk)];
const timers = [];
const delivered = [], session = new Map(); const sessionStorage = { getItem: (k) => session.get(k) ?? null, setItem: (k, v) => session.set(k, String(v)) }; // FT150-02
const headers = []; // FT89-01: the .keep-full elements document.querySelectorAll finds
const context = createContext({ Node, AbortController, navigator: { platform: 'Linux' }, window: { addEventListener() {} }, document: {
  createElement: (tag) => new Element(tag), createTextNode: (s) => new Text(s), querySelectorAll: () => headers,
  hidden: false, visibilityState: 'visible', addEventListener() {}, removeEventListener() {},
}, IntersectionObserver: class {
  constructor(fn) { this.fn = fn; }
  observe() { this.fn([{ isIntersecting: true }]); }
  disconnect() {}
}, sessionStorage, setTimeout: (fn) => timers.push(fn), clearTimeout() {},
  // keepfull's limits dialog refreshes live usage every 5 s; this check never advances it.
  setInterval: () => 0, clearInterval() {} });
const synthetic = (exports) => new SyntheticModule(Object.keys(exports), function () {
  for (const [key, value] of Object.entries(exports)) this.setExport(key, value);
}, { context });
const util = new SourceTextModule(await readFile(new URL('../js/util.js', import.meta.url), 'utf8'), { context });
const timeText = await import('../js/time-text.js');
const brandIcons = await import('../js/cli-brand-icons.js');
await util.link((path) => synthetic(path === './perf.js' ? { count() {} } : path === './page-state.js' ? { hydratePageState() {}, mirrorWrite() {} } : path === './time-text.js' ? { ...timeText } : path === './cli-brand-icons.js' ? { ...brandIcons } : { cliIcon() {}, fuzzy() {} }));
await util.evaluate();
const { h, put, bus, basename } = util.namespace;
const extras = [], orders = [], sections = [], types = new Map(), previews = [], calls = [], saved = [];
const custom = [{ name: 'coder', cli: 'Codex', desc: '写', autonomy: 'full' }, { name: 'mine', cli: 'Codex', desc: '我的', autonomy: 'readonly' }];
const defaults = [{ name: 'coder', cli: 'Codex', desc: '', autonomy: 'full' }];
let rolesNow = { roles: custom, custom: true };
const defaultProfiles = [{ name: 'Codex', command: 'codex', engine: 'codex', sessionHome: '/home/u/.codex', sessionHomeSource: 'default' }];
let profilesNow = defaultProfiles, saveRolesHook = null, editProfileHook = null, focusedHost = 'self';
const hostApis = new Map();
const confirms = []; let resets = 0;
let modalHook = null, toastHook = null; const fixSends = []; let fixRefuse = null; // FT115-02 // BG106-01: answers for confirmDialog, DELETE calls
const openedChanges = []; // FT84-01
const teamHeaders = [], railPanes = {}, focused = [], sessionsOpened = [], splits = []; const leadAgents = new Map(); let ledgerNow = null; // FT159-01/02
const toasts = [], enqueued = []; // FT30-03: page toasts; the Lead queue
const progress = [], taskReads = []; // FT136-03
const seenModel = await import('../js/seen-all-model.js'), seenCalls = [], wsCards = new Map(); // FT51-02
const pageState = { settings: {}, ws: null, agents: leadAgents, agentsByWs: wsCards };
const menus = [], modals = [], mutations = []; let modalAnswer = null, offer = null; // FT29-05
let enqueueFails = 1;
let editor = false;
let tasksReply = null;
class Terminal {
  constructor() { this.output = ''; this.resets = 0; }
  loadAddon() {}
  write(s) { this.output += s; }
  reset() { this.output = ''; this.resets++; }
  dispose() {}
}
const responses = [
  { generation: 0, next: 1000, text: '旧轮\n', status: 'running', ended: false },
  { generation: 1, next: 2000, text: '新轮更长\n', status: 'running', ended: false },
];
const deps = {
  './model-tiers.js': {}, // independent settings section covered by e2e-model-tiers
  '/vendor/xterm/xterm.mjs': { Terminal }, '/vendor/xterm/addon-fit.mjs': { FitAddon: class {} },
  './termsrch-addon.js': { SearchAddon: class {} },
  './termsrch.js': { closeTerminalSearch() {} }, './termsrch-model.js': await import('../js/termsrch-model.js'),
  './term-fit.js': { OverlayScrollbarFitAddon: class {} },
  './util.js': { h, put, bus, basename, icon: (s) => h('span', s), cliLogo: () => h('span') },

  './host-client.js': { SELF_HOST: 'self', activeHostID: () => focusedHost, workspaceKey: (host, ws) => `${host}\0${ws}` },
  './term-scheme.js': { bindXtermTheme: () => () => {} },
  './settings.js': { settingsSections: [] }, './agents.js': { memberExtras: extras, teamHeaderExtras: [], contextOfRun: () => 'root:/repo' },
  './api.js': { api: { taskTranscript: async (...args) => { calls.push(args); return responses.shift(); },
    roles: async () => rolesNow, profiles: async () => profilesNow,
    resetRoles: async () => { resets++; return (rolesNow = { roles: defaults, custom: false, backup: rolesNow.custom ? '/cfg/loom/roles.json.bak-20261106-120000' : '' }); }, defaultRoles: async () => ({ roles: defaults }),
    saveRoles: async (roles) => { saved.push(roles); return saveRolesHook ? saveRolesHook(roles) : (rolesNow = { roles, custom: true }); },
    editProfile: async (body) => editProfileHook(body),
    taskCheckFix: async (id) => ({ text: `Argo 在你的目录里跑了 \`go test\`（${id}）` }),
    runLeadPrompt: async (run) => ({ text: '新版全文 ' + run, hash: 'h2', roles: '  - coder → Codex' }),
    ledger: async () => ledgerNow, splitLedgerItem: async (run, item, texts) => { splits.push([run, item, texts]); return ledgerNow; },
    taskMutation: async () => offer, startTaskMutation: async (...args) => { mutations.push(args); },
    enqueue: async (run, body) => { if (enqueueFails-- > 0) throw new Error('队列不可用'); enqueued.push([run, body]); return { delivered: false, queued: 1 }; },
    sendTask: async (id, text) => { if (fixRefuse) throw new Error(fixRefuse); fixSends.push([id, text]); return { id: 'next1' }; },
    tasks: async (ws) => { taskReads.push(ws); return tasksReply(); } } },
  './tasks.js': { progressExtras: progress },
  './seen-all.js': { unseenIn: (list) => seenModel.unseenOf(list, (run) => leadAgents.get(run)), markSeen: async (list) => { seenCalls.push(list.map((a) => a.run)); return list.length; } }, // FT51-02
  './board-model.js': await import('../js/board-model.js'),
  './team-board-model.js': await import('../js/team-board-model.js'),
  './team-timeline-model.js': await import('../js/team-timeline-model.js'),
  './settings.js': { addSettingsSection: (cat, fn) => sections.push(fn) }, './agents.js': { memberExtras: extras, memberOrder: orders, teamHeaderExtras: teamHeaders, contextOfRun: () => 'root:/repo', openChange: (ch, ctx, terminal) => openedChanges.push([ch.path, ctx, terminal]) },
  './changes-model.js': await import('../js/changes-model.js'),
  './navigation.js': await import('../js/navigation.js'),
  './state.js': { app: pageState, hostFocused: host => host === focusedHost,
    focusRef: () => ({ hostID: focusedHost, wsID: pageState.wsId }),
    stillFocused: (ref) => !!ref && ref.hostID === focusedHost && ref.wsID === pageState.wsId },
  './terminals.js': { registerPaneType: (kind, api) => types.set(kind, api), addPane() {}, revealPane() {}, closePane() {}, notePaneFocus() {}, paneOf: (id) => railPanes[id], allPanes: () => [], focusTerminal: (id) => focused.push(id), openTerminal: (id) => focused.push(id), visiblePane: () => true },
  './pane-close.js': { createPaneCloseButton: () => h('button.icon-btn.pane-close-x', { type: 'button', hidden: true }) },
  './sessions.js': { openSessions: (o) => sessionsOpened.push(o) },
  './delivery.js': { deliver: async (o) => { delivered.push(o); return { ok: true, delivered: true }; } },
  './ui.js': { toast: (s, kind) => (toastHook ? toastHook(s) : toasts.push([s, kind])), toastError: (s, e) => toasts.push([s + (e?.message || e), 'err']), modal: async (o) => (modalHook ? modalHook(o) : (modals.push(o), modalAnswer)), contextMenu: (x, y, items) => menus.push(items), confirmDialog: async (title) => { assert.ok(confirms.length, 'unexpected confirm: ' + title); return confirms.shift()(); } }, './caps.js': { hasCap: (c) => editor && c === 'editor', CAP: { editor: 'editor' } },
  './images.js': { previewArtifact: async (file) => previews.push(file) }, './team-model.js': model,
  './autonomy.js': await import('../js/autonomy.js'),
  './clis.js': { ...await import('../js/clis.js'), sourceLabel: () => '' },
  './add-cli.js': { addCliDialog: async () => null },
  './ledger-model.js': await import('../js/ledger-model.js'),
  './error-model.js': await import('../js/error-model.js'),
  './delivery-model.js': await import('../js/delivery-model.js'),
  './multisend-model.js': await import('../js/multisend-model.js'),
  './draft.js': await import('../js/draft.js'),
  './failure-diagnostics-model.js': await import('../js/failure-diagnostics-model.js'),
  './clipboard.js': { copyText: async () => true },
};
deps['./api.js'].apiFor = (host) => {
  if (host === 'self') return deps['./api.js'].api;
  assert.ok(hostApis.has(host), 'unexpected host: ' + host);
  return hostApis.get(host);
};
const catalogModule = new SourceTextModule(await readFile(new URL('../js/profiles-cache.js', import.meta.url), 'utf8'), { context });
await catalogModule.link((path) => synthetic(path === './host-storage.js' ? { storageSlot: key => key } : deps[path]));
await catalogModule.evaluate();
const memberSnapshots = new SourceTextModule(await readFile(new URL('../js/agent-members-model.js', import.meta.url), 'utf8'), { context });
await memberSnapshots.link((path) => path === './team-model.js' ? synthetic(model) : assert.fail('unexpected dependency ' + path));
await memberSnapshots.evaluate();
const counts = new SourceTextModule(await readFile(new URL('../js/lead-badge-model.js', import.meta.url), 'utf8'), { context });
await counts.link((path) => path === './agent-members-model.js' ? memberSnapshots : assert.fail('unexpected dependency ' + path));
await counts.evaluate();
const workspace = new SourceTextModule(await readFile(new URL('../js/team-workspace.js', import.meta.url), 'utf8'), { context });
await workspace.link((path) => path === './util.js' ? util : path === './lead-badge-model.js' ? counts
  : deps[path] ? synthetic(deps[path]) : assert.fail('unexpected dependency ' + path));
await workspace.evaluate();
const errors = new SourceTextModule(await readFile(new URL('../js/error-detail.js', import.meta.url), 'utf8'), { context });
await errors.link((path) => path === './util.js' ? util : path === './error-model.js' ? synthetic(deps[path]) : assert.fail('unexpected dependency ' + path));
await errors.evaluate();
const comparison = new SourceTextModule(await readFile(new URL('../js/task-report-comparison.js', import.meta.url), 'utf8'), { context });
await comparison.link((path) => path === './util.js' ? util : synthetic(deps[path] || assert.fail('unexpected dependency ' + path)));
await comparison.evaluate();
const mod = new SourceTextModule(await readFile(new URL('../js/team.js', import.meta.url), 'utf8'), { context });
await mod.link(async (path) => {
  if (path === './profiles-cache.js') return catalogModule;
  if (path === './team-workspace.js') return workspace;
  if (path === './error-detail.js') return errors;
  if (path === './task-report-comparison.js') return comparison;
  if (path === './polling.js') return new SourceTextModule(await readFile(new URL('../js/polling.js', import.meta.url), 'utf8'), { context });
  assert.ok(deps[path], path);
  return synthetic(deps[path]);
});
await mod.evaluate();

const attack = '<img src=x onerror="throw 1"><script>throw 2</script>';
const card = extras[0]({ task: { id: 't1', state: 'running', outcome: 'blocked', autonomy: 'readonly', workdir: '/repo',
  progress: attack, question: { id: 't1:r0:2', question: { text: attack } }, unacked: 1,
  artifacts: [{ path: 'notes.md', label: attack }], report: null,
} }, { run: 'lead', terminal: 'term1' }, { detail: true, open() {} });
assert.ok(card.textContent.includes(attack));
assert.ok(walk(card).some((n) => n.attrs?.title === '权限级别' && n.textContent === '只读'), 'the level badge uses the shared name');
assert.ok(card.textContent.includes('未确认 1'));
assert.equal(walk(card).filter((n) => ['img', 'script', 'iframe'].includes(n.tagName)).length, 0);
assert.equal(previews.length, 0, 'references do not trigger reading or downloading');
const button = walk(card).find((n) => n.tagName === 'button' && n.attrs.title === '/repo/notes.md');
button.events.click({ stopPropagation() {} });
await Promise.resolve();
assert.equal(previews.length, 1);
assert.equal(previews[0].path, '/repo/notes.md');
assert.equal(previews[0].ctx, 'root:/repo', 'preview retains existing context authorization');
// AG-21: the question says who answers it and goes to the Lead's terminal.
assert.ok(card.textContent.includes('由 Lead 回答（argo task reply）'));
walk(card).find((n) => n.tagName === 'button' && n.textContent === '切到 Lead').events.click({ stopPropagation() {} });
assert.deepEqual(focused, ['term1']);

// UT-03: a family shows its round, and its history button expands the
// older rounds through the team's member order.
const round = (id, n, name, cli) => ({ id: 'task:' + id, name, cli, task: { id, taskID: 'a', round: n, rounds: 3, latest: 'c', cli, state: 'done', outcome: 'reported_done', autonomy: 'full', workdir: '/repo', report: null } });
const family = [{ id: 0 }, round('a', 1, '首轮修复目标', 'Claude'), round('b', 2, '第二轮审查目标', 'Codex'), round('c', 3, '当轮整合目标', 'Kimi')];
const groupedLatest = orders[0](family, { run: 'lead' })[1];
assert.equal(groupedLatest.name, '当轮整合目标');
assert.equal(groupedLatest.familyName, '首轮修复目标');
assert.deepEqual(orders[0](family, { run: 'lead' }).map((r) => r.id), [0, 'task:c']);
let refreshed = 0;
const latestCard = extras[0](groupedLatest, { run: 'lead', terminal: 'term1' }, { detail: false, open() {}, refresh: () => refreshed++ });
assert.ok(latestCard.textContent.includes('第 3 轮'));
const roundBadge = walk(latestCard).find((n) => n.textContent === '第 3 轮');
assert.match(roundBadge.attrs.title, /原任务：首轮修复目标/);
assert.match(roundBadge.attrs.title, /这是最新一轮/);
const toggle = walk(latestCard).find((n) => n.tagName === 'button' && n.textContent === '历史 2 轮');
assert.ok(toggle, 'history button');
toggle.events.click({ stopPropagation() {} });
assert.equal(refreshed, 1);
const expanded = orders[0](family, { run: 'lead' });
assert.deepEqual(expanded.map((r) => r.id), [0, 'task:c', 'task:b', 'task:a']);
assert.deepEqual(expanded.slice(2).map((r) => r.name), ['第二轮审查目标', '首轮修复目标']);
const reopened = extras[0](expanded[1], { run: 'lead', terminal: 'term1' }, { detail: false, open() {}, refresh: () => refreshed++ });
walk(reopened).find((n) => n.tagName === 'button' && n.textContent === '收起历史').events.click({ stopPropagation() {} });
assert.deepEqual(orders[0](family, { run: 'lead' }).map((r) => r.id), [0, 'task:c']);
// an older round's own card has no toggle; a detail card neither
const old = extras[0](expanded[3], { run: 'lead' }, { detail: false, open() {}, refresh() {} });
assert.ok(old.textContent.includes('第 1 轮') && !walk(old).some((n) => n.tagName === 'button' && /历史/.test(n.textContent)));
assert.doesNotMatch(walk(old).find((n) => n.textContent === '第 1 轮').attrs.title, /原任务：/);
assert.ok(!walk(extras[0](expanded[1], { run: 'lead' }, { detail: true, open() {} })).some((n) => n.tagName === 'button' && /历史/.test(n.textContent)));

// UT-13: in the list a task is one line: the question comes first, task data
// stays text, and a click opens the member.
let opened = null;
const compact = extras[0]({ task: { id: 't9', state: 'running', outcome: 'blocked', autonomy: 'full', workdir: '/repo', progress: 'p',
  question: { id: 'q', question: { text: attack } }, report: null } }, { run: 'lead' }, { detail: false, open: (id) => { opened = id; } });
assert.ok(walk(compact).some((n) => n.textContent === '待答复：' + attack), 'the question is the line');
assert.equal(walk(compact).filter((n) => ['img', 'script'].includes(n.tagName)).length, 0);
assert.deepEqual(walk(compact).filter((n) => n.tagName === 'button').map((n) => n.textContent), ['更多'], 'only 「更多」 (FT29-05, a menu, not the member) in the one-line view');
compact.events.click();
assert.equal(opened, 'task:t9');
// AG-21: with the Lead's terminal known, the line keeps 「切到 Lead」; it
// focuses that terminal and does not open the member.
opened = null;
const asked = extras[0]({ task: { id: 't8', state: 'running', outcome: 'running', autonomy: 'full', workdir: '/repo', question: { id: 'q8', question: { text: 'Q' } }, report: null } },
  { run: 'lead', terminal: 'term8' }, { detail: false, open: (id) => { opened = id; } });
const focusedBefore = focused.length;
walk(asked).find((n) => n.tagName === 'button' && n.textContent === '切到 Lead').events.click({ stopPropagation() {} });
assert.deepEqual([focused.slice(focusedBefore), opened], [['term8'], null]);

// FT51-02: the team header offers 「全部标为已看」 only while the team's
// workspace has a finished-unseen Agent, and hands it the workspace's cards.
{
  const since = new Date(Date.now() - 60000).toISOString();
  const cards = [{ run: 'w1', ws: 'ws1', state: 'done', unread: true, stateStartedAt: since }, { run: 'w2', ws: 'ws1', state: 'waiting', unread: true, stateStartedAt: since }];
  wsCards.set('ws1', cards);
  const seenBtn = () => teamHeaders.map((fn) => fn({ agent: { run: 'ld', ws: 'ws1' } }, null)).find((n) => n?.tagName === 'button' && n.textContent === '全部标为已看');
  seenBtn().events.click();
  assert.deepEqual(seenCalls, [['w1', 'w2']], 'the workspace list; the model leaves the waiting one alone');
  cards[0].unread = false;
  assert.equal(seenBtn(), undefined, 'no button without a finished-unseen Agent');
  wsCards.clear();
}

// FT46-03: 「恢复默认」 can be undone for RESET_UNDO_MS with the replaced
// table; the window ends by itself.
const flush = () => new Promise(setImmediate);
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((ok, fail) => { resolve = ok; reject = fail; });
  return { promise, resolve, reject };
};
const btn = (root, label) => walk(root).find((n) => n.tagName === 'button' && n.textContent === label);
const cliBox = sections[1]();
await flush();
assert.ok(cliBox.textContent.includes('会话目录：/home/u/.codex（默认）'), 'settings shows the effective session home and source');

let roleBox = sections[0]();
await flush();
assert.ok(btn(roleBox, '先看看默认表'), 'a read-only preview of the defaults');
// BG106-01: 「恢复默认」 asks first; cancelling changes nothing, and the
// message names the backup the server kept.
confirms.push(() => false);
btn(roleBox, '恢复默认').events.click();
await flush();
assert.equal(resets, 0, 'a cancelled reset sent nothing');
confirms.push(() => true);
btn(roleBox, '恢复默认').events.click();
await flush();
assert.equal(resets, 1);
assert.ok(roleBox.textContent.includes('已恢复默认角色表，原表留底为 roles.json.bak-20261106-120000'), roleBox.textContent);
btn(roleBox, '撤销').events.click();
await flush();
assert.deepEqual(saved, [custom.map((r) => ({ ...r, check: '' }))], 'undo writes the replaced table back (as cleanRoles shapes it)');
assert.ok(roleBox.textContent.includes('已撤销') && !btn(roleBox, '撤销'));
confirms.push(() => true);
btn(roleBox, '恢复默认').events.click();
await flush();
assert.ok(btn(roleBox, '撤销'));
while (timers.length) timers.shift()();
assert.ok(!btn(roleBox, '撤销'), 'the undo window ends');
rolesNow = { roles: defaults, custom: false };
roleBox = sections[0]();
await flush();
assert.ok(!btn(roleBox, '恢复默认'), 'nothing to reset or undo on the default table');
// The table changed while the dialog was open (another window already reset
// it): the server kept no backup, so none is named.
rolesNow = { roles: custom, custom: true };
roleBox = sections[0]();
await flush();
confirms.push(() => { rolesNow = { roles: defaults, custom: false }; return true; });
btn(roleBox, '恢复默认').events.click();
await flush();
assert.ok(roleBox.textContent.includes('已恢复默认角色表') && !roleBox.textContent.includes('留底为'), roleBox.textContent);
assert.equal(confirms.length, 0);

// The real save handler must acknowledge its submitted snapshot while leaving
// later field, add and delete drafts editable, on both success and failure.
const roleField = (root, row, name) => walk(root).find((n) => n.dataset?.row === row && n.dataset?.field === name);
const typeRole = (root, row, name, value) => { const el = roleField(root, row, name); el.value = value; el.events.input(); };
const roleDraft = (root) => walk(root).filter((n) => ['name', 'desc', 'check'].includes(n.dataset?.field)).map((n) => [n.dataset.row, n.dataset.field, n.value]);
const action = (root, label) => walk(root).find((n) => n.attrs?.['aria-label'] === label);
for (const change of ['field', 'add', 'delete']) for (const fails of [false, true]) {
  rolesNow = { roles: custom, custom: true };
  const box = sections[0](); await flush();
  typeRole(box, 0, 'desc', '保存时的用途');
  const reply = deferred(); saveRolesHook = () => reply.promise;
  btn(box, '保存').events.click();
  const submitted = saved.at(-1);
  assert.equal(btn(box, '保存中…').attrs.disabled, '');
  assert.equal(Object.hasOwn(roleField(box, 0, 'desc').attrs, 'disabled'), false, 'fields remain editable during save');
  if (change === 'field') typeRole(box, 0, 'desc', ' 保存后的新用途 ');
  if (change === 'add') walk(box).find((n) => n.tagName === 'button' && n.textContent.endsWith('添加角色')).events.click();
  if (change === 'delete') action(box, '删除角色 mine').events.click();
  const draft = roleDraft(box);
  assert.equal(submitted.length, 2, 'add/delete must not mutate the submitted table');
  assert.equal(submitted[0].desc, '保存时的用途');
  if (fails) reply.reject(new Error('role write refused'));
  else reply.resolve({ roles: submitted, custom: true });
  await flush();
  assert.deepEqual(roleDraft(box), draft, `old role response preserves ${change}, failure=${fails}`);
  assert.ok(box.textContent.includes(fails ? '保存提交时的角色表失败（之后的修改仍保留）：role write refused' : '已保存提交时的角色表；之后的修改还未保存'));
  assert.ok(btn(box, '保存') && !Object.hasOwn(btn(box, '保存').attrs, 'disabled'), 'save is available after either outcome');
  if (change === 'add') typeRole(box, 2, 'name', 'added');
  saveRolesHook = null;
  btn(box, '保存').events.click(); await flush();
  const next = saved.at(-1);
  assert.equal(next.length, change === 'add' ? 3 : change === 'delete' ? 1 : 2);
  assert.equal(next[0].desc, change === 'field' ? '保存后的新用途' : '保存时的用途');
  assert.equal(next[0].autonomy, 'full');
  if (change !== 'delete') assert.equal(next[1].autonomy, 'readonly');
  if (change === 'add') { assert.equal(next[2].name, 'added'); assert.equal(next[2].autonomy, 'full', 'new roles keep the existing full default'); }
  assert.ok(box.textContent.includes('已保存') && !box.textContent.includes('还未保存') && !box.textContent.includes('失败'));
  assert.equal(roleField(box, 0, 'desc').value, next[0].desc, 'an unchanged draft adopts the canonical response');
  console.log(`role save ${change}: ${fails ? 'failure' : 'success'}, draft retained and next save passed`);
}
{
  const box = sections[0](); await flush();
  const reply = deferred(); saveRolesHook = () => reply.promise;
  const draft = roleDraft(box);
  btn(box, '保存').events.click(); reply.reject(new Error('same draft refused')); await flush();
  assert.deepEqual(roleDraft(box), draft);
  assert.ok(box.textContent.includes('保存失败：same draft refused') && !box.textContent.includes('之后的修改'));
  saveRolesHook = null;
  btn(box, '保存').events.click(); await flush();
  assert.ok(box.textContent.includes('已保存') && !box.textContent.includes('失败'));
  console.log('role save unchanged failure: retry passed');
}

const codex = { name: 'Codex', command: 'codex', engine: 'codex', fallbackModels: [] };
const claude = { name: 'Claude', command: 'claude', engine: 'claude', fallbackModels: [] };
const editFallback = async (box, value) => {
  modalHook = async (o) => {
    walk(o.body).find((n) => n.tagName === 'input').value = value;
    return o.buttons[1].onClick();
  };
  action(box, 'Claude 的备用模型').events.click(); await flush(); modalHook = null;
};
const applyProfile = (catalog, body) => catalog.map((p) => p.command !== body.command ? p : body.action === 'fallback'
  ? { ...p, fallbackModels: [...body.fallbackModels] } : { ...p, hidden: body.action === 'hide' });
// All edits share the same queue: both directions, clearing a fallback,
// earlier failure followed by a legal edit, and later failure after success.
for (const scenario of [
  { first: 'hide', second: 'fallback' },
  { first: 'show', second: 'fallback', models: '' },
  { first: 'hide', second: 'fallback', fail: 0 },
  { first: 'fallback', second: 'show', fail: 0 },
  { first: 'fallback', second: 'hide', fail: 1 },
]) {
  const startsHidden = [scenario.first, scenario.second].includes('show');
  let catalog = [{ ...codex, hidden: startsHidden }, { ...claude, fallbackModels: ['claude-old'] }];
  profilesNow = catalog;
  const box = sections[1](); await flush();
  const requests = [];
  editProfileHook = (body) => { const reply = deferred(); requests.push({ body, reply }); return reply.promise; };
  const send = async (kind) => {
    if (kind === 'fallback') await editFallback(box, scenario.models ?? 'claude-new');
    else { action(box, `${kind === 'show' ? '显示' : '隐藏'} Codex`).events.click(); await flush(); }
  };
  await send(scenario.first); await send(scenario.second);
  assert.equal(requests.length, 1, 'the second catalog edit waits for the first response');
  for (let i = 0; i < 2; i++) {
    assert.equal(requests[i].body.action, i ? scenario.second : scenario.first);
    if (scenario.fail === i) requests[i].reply.reject(new Error('profile write refused'));
    else { catalog = applyProfile(catalog, requests[i].body); requests[i].reply.resolve(catalog); }
    await flush();
    assert.equal(requests.length, 2, 'a failed first request still releases the queued edit');
    assert.ok(action(box, `${catalog[0].hidden ? '显示' : '隐藏'} Codex`));
    assert.equal(action(box, 'Claude 的备用模型').textContent, catalog[1].fallbackModels.length ? '备用：' + catalog[1].fallbackModels.join(', ') : '备用模型');
  }
  if (scenario.fail !== undefined) assert.ok(toasts.some(([text]) => text.includes('profile write refused')), 'failed edits remain visible');
  // A drained queue accepts a new edit, including after its last item failed.
  action(box, `${catalog[0].hidden ? '显示' : '隐藏'} Codex`).events.click(); await flush();
  assert.equal(requests.length, 3);
  catalog = applyProfile(catalog, requests[2].body); requests[2].reply.resolve(catalog); await flush();
  assert.ok(action(box, `${catalog[0].hidden ? '显示' : '隐藏'} Codex`));
  console.log(`profile queue ${scenario.first}/${scenario.second}, failure=${scenario.fail ?? 'none'}: ordered responses and next edit passed`);
  editProfileHook = null; toasts.length = 0;
}

// main closes settings on host/workspace navigation; reopening creates fresh
// sections. Late writes and queued requests belong to the original section
// and its captured host API, including after a rejected earlier write.
for (const move of ['workspace', 'host']) for (const fails of [false, true]) {
  const oldHost = 'settings-a', newHost = move === 'host' ? 'settings-b' : oldHost;
  const roleReply = deferred(), roleWrites = [], profileWrites = [];
  for (const host of new Set([oldHost, newHost])) hostApis.set(host, {
    roles: async () => ({ roles: custom, custom: true }),
    profiles: async () => [codex, { ...claude, fallbackModels: [host] }],
    saveRoles: async (roles) => {
      roleWrites.push({ host, roles });
      return roleWrites.length === 1 ? roleReply.promise : { roles, custom: true };
    },
    editProfile: async (body) => { const reply = deferred(); profileWrites.push({ host, body, reply }); return reply.promise; },
  });
  focusedHost = oldHost; pageState.ws = { id: 'old-ws', hostID: oldHost }; pageState.wsId = 'old-ws';
  const oldRoles = sections[0](), oldCli = sections[1](); await flush();
  typeRole(oldRoles, 0, 'desc', '旧页面提交内容'); btn(oldRoles, '保存').events.click();
  action(oldCli, '隐藏 Codex').events.click(); await editFallback(oldCli, 'old-view-model');
  assert.equal(profileWrites.length, 1);
  focusedHost = newHost; pageState.ws = { id: 'new-ws', hostID: newHost }; pageState.wsId = 'new-ws';
  const newRoles = sections[0](), newCli = sections[1](); await flush();
  typeRole(newRoles, 0, 'desc', '新页面未保存草稿');
  const freshDraft = roleDraft(newRoles), freshCli = newCli.textContent;
  if (fails) { roleReply.reject(new Error('old role refused')); profileWrites[0].reply.reject(new Error('old profile refused')); }
  else { roleReply.resolve({ roles: roleWrites[0].roles, custom: true }); profileWrites[0].reply.resolve([{ ...codex, hidden: true }, claude]); }
  await flush();
  assert.equal(profileWrites.length, 2, 'the old queued edit runs after navigation and either first outcome');
  assert.equal(profileWrites[1].host, oldHost, 'queued work keeps its original host');
  assert.equal(profileWrites[1].body.action, 'fallback');
  profileWrites[1].reply.resolve([{ ...codex, hidden: !fails }, { ...claude, fallbackModels: ['old-view-model'] }]); await flush();
  assert.deepEqual(roleDraft(newRoles), freshDraft, 'late role responses leave the new section draft intact');
  assert.ok(!newRoles.textContent.includes('已保存') && !newRoles.textContent.includes('失败'));
  assert.equal(newCli.textContent, freshCli, 'late profile catalogs stay in their original section');
  assert.equal(action(oldCli, 'Claude 的备用模型').textContent, '备用：old-view-model');
  btn(newRoles, '保存').events.click(); await flush();
  assert.equal(roleWrites[1].host, newHost);
  assert.equal(roleWrites[1].roles[0].desc, '新页面未保存草稿');
  assert.ok(newRoles.textContent.includes('已保存'));
  console.log(`${move} navigation, old response ${fails ? 'failure' : 'success'}: original host/section retained, new draft saved`);
  hostApis.clear(); toasts.length = 0;
}
focusedHost = 'self'; pageState.ws = null; delete pageState.wsId; profilesNow = defaultProfiles;

// FT115-02: a failed check puts its last lines on the detail card; the
// latest round gets 「让它按复核结果接着修」, whose dialog sends the
// edited text once; a refusal (409: a successor appeared meanwhile) stays
// in the dialog and sends nothing.
{
  const tail = ['ok  a', '--- FAIL: TestX', 'FAIL\tloom/x', 'exit status 1'];
  const failedCheck = { id: 'f1', latest: 'f1', state: 'done', outcome: 'reported_done', autonomy: 'full', workdir: '/repo', report: null,
    check: { state: 'failed', command: 'go test', exitCode: 1, tail } };
  const dcard = extras[0]({ task: failedCheck }, { run: 'lead' }, { detail: true, open() {} });
  const pre = walk(dcard).find((n) => n.tagName === 'pre' && n.textContent.includes('--- FAIL: TestX'));
  assert.ok(pre && pre.textContent.endsWith('exit status 1'), 'failure lines on the card');
  const fix = walk(dcard).find((n) => n.tagName === 'button' && n.textContent.endsWith('让它按复核结果接着修'));
  assert.ok(fix, 'the fix button');
  const toasts = [];
  toastHook = (t) => toasts.push(t);
  let shown = null, errText = null, fixDialogs = 0;
  modalHook = async (o) => {
    fixDialogs++;
    const area = walk(o.body).find((n) => n.tagName === 'textarea');
    shown = area.textContent;
    area.value = shown + '\n先看 TestX。';
    const out = await o.buttons[1].onClick();
    errText = walk(o.body).find((n) => n.attrs?.role === 'alert')?.textContent;
    return out || null;
  };
  fix.events.click({ stopPropagation() {} });
  await flush(); await flush();
  assert.equal(shown, 'Argo 在你的目录里跑了 `go test`（f1）', 'the dialog previews Argo\'s text');
  assert.equal(JSON.stringify(fixSends), JSON.stringify([['f1', 'Argo 在你的目录里跑了 `go test`（f1）\n先看 TestX。']]), 'the edited text is sent to that round');
  assert.ok(toasts.some((t) => t.includes('next1')));
  const acceptedDialogs = fixDialogs;
  fix.events.click({ stopPropagation() {} });
  await flush(); await flush();
  assert.equal(fixSends.length, 1, 'an accepted task is not sent again');
  assert.equal(fixDialogs, acceptedDialogs, 'an accepted task does not reopen the send dialog');
  const refusedCheck = { ...failedCheck, id: 'f-refuse', latest: 'f-refuse' };
  const refusedCard = extras[0]({ task: refusedCheck }, { run: 'lead' }, { detail: true, open() {} });
  const refusedFix = walk(refusedCard).find((n) => n.tagName === 'button' && n.textContent.endsWith('让它按复核结果接着修'));
  assert.ok(refusedFix, 'the independent refusal fixture has a fix button');
  fixRefuse = 'task f-refuse already has successor f-refuse-next';
  refusedFix.events.click({ stopPropagation() {} });
  await flush(); await flush();
  assert.equal(fixSends.length, 1, 'a refused send sends nothing more');
  assert.ok(errText.includes('already has successor'), 'the refusal stays in the dialog: ' + errText);
  assert.equal(fixDialogs, acceptedDialogs + 1, 'the independent refusal opens its own send dialog');
  const older = extras[0]({ task: { ...failedCheck, latest: 'f2' } }, { run: 'lead' }, { detail: true, open() {} });
  assert.ok(!walk(older).some((n) => n.tagName === 'button' && n.textContent.endsWith('让它按复核结果接着修')), 'no button on an older round');
  const passed = extras[0]({ task: { ...failedCheck, check: { state: 'passed', tail } } }, { run: 'lead' }, { detail: true, open() {} });
  assert.ok(!walk(passed).some((n) => n.tagName === 'pre'), 'no failure lines for a passed check');
  modalHook = toastHook = fixRefuse = null;
}

// FT159-01: 「定位原话」 locates the item through the Lead pane's AgentRail
// (turns, locate, jumpTo) and only then closes the dialog; a turn the buffer
// no longer has gets the honest note and 「在历史会话里打开」 with the
// original's first words. FT159-02: 「拆分…」 prefills the parts cut at 、；。,
// sends the edited lines, and refuses a done item before any request.
{
  const jumps = [];
  focused.length = 0; // AG-21 above focused the Lead's terminal already
  const rail = { turnsLoaded: true, turns: [{ nativeId: 'u1' }, { nativeId: 'u2' }], locate: (i) => (i === 0 ? 7 : null), jumpTo: (row) => jumps.push(row), notFoundText: () => '这条用户消息已不在终端的回滚记录中', loadTurns: async () => {} };
  railPanes.leadterm = { rail };
  leadAgents.set('ld', { run: 'ld', terminal: 'leadterm' });
  ledgerNow = { run: 'ld', open: 3, items: [
    { id: '1', nativeId: 'u1', summary: '先做 A', text: '先做 A', status: 'open' },
    { id: '2', nativeId: 'u2', summary: '监控做到底栏、TPS 要准', text: '监控做到底栏、TPS 要准', status: 'open' },
    { id: '3', summary: '已完成的', text: '已完成的', status: 'done' },
  ] };
  let ledgerBox = null, closed = 0;
  modalHook = async (o) => { if (o.title === '需求台账') { ledgerBox = o.body; o.init?.({ close: () => { closed++; } }); } return null; };
  const pill = teamHeaders.map((fn) => fn({ run: 'ld' }, { ledger: ledgerNow })).find((n) => n?.textContent === '待办 3');
  pill.events.click({ stopPropagation() {} });
  await flush(); await flush();
  const rowOf = (id) => walk(ledgerBox).find((n) => n.dataset?.item === id);
  const button = (root, label) => walk(root).find((n) => n.tagName === 'button' && n.textContent === label);
  button(rowOf('1'), '定位原话').events.click();
  await flush();
  assert.equal(JSON.stringify([jumps, focused, closed]), JSON.stringify([[7], ['leadterm'], 1]), 'located: dialog closed, terminal focused, row 7');
  button(rowOf('2'), '定位原话').events.click();
  await flush();
  assert.ok(rowOf('2').textContent.includes('这条用户消息已不在终端的回滚记录中'), 'not located: the rail\'s own words');
  assert.equal(jumps.length, 1, 'no guessed jump');
  assert.equal(closed, 1, 'the dialog stays open when nothing was located');
  button(rowOf('2'), '在历史会话里打开').events.click();
  assert.equal(sessionsOpened[0].query, '监控做到底栏、TPS 要准');
  assert.ok(!button(rowOf('3'), '定位原话'), 'no button without a native id');
  button(rowOf('3'), '拆分…').events.click();
  assert.ok(rowOf('3').textContent.includes('先把状态改回待办') && !walk(rowOf('3')).some((n) => n.tagName === 'textarea'), 'a done item is refused before any request');
  button(rowOf('2'), '拆分…').events.click();
  const area = walk(rowOf('2')).find((n) => n.tagName === 'textarea');
  assert.equal(area.textContent, '监控做到底栏\nTPS 要准', 'prefilled at 、');
  area.value = '监控做到底栏\nTPS 要比 kaboo 准\n';
  button(rowOf('2'), '拆分').events.click();
  await flush();
  assert.equal(JSON.stringify(splits), JSON.stringify([['ld', '2', ['监控做到底栏', 'TPS 要比 kaboo 准']]]));
  modalHook = null;
}

// FT150-02: after a role change the status line names the running Leaders
// and 「发给它们」 sends each the table through deliver() (queued when busy);
// a Leader whose session started with an older lead prompt gets a header
// note and 「发一份新版说明」, which sends the new text once per hash.
{
  leadAgents.set('L1', { run: 'L1', leader: true, state: 'working' });
  leadAgents.set('L2', { run: 'L2', leader: true, exitCode: 0, endReason: 'exit' });
  rolesNow = { roles: custom, custom: true };
  const box = sections[0]();
  await flush();
  btn(box, '保存').events.click();
  await flush();
  assert.ok(box.textContent.includes('已保存 · 1 个主 Agent 还在用旧的角色表'), box.textContent); // L1 runs; L2 ended, ld is not a Leader
  btn(box, '发给它们').events.click();
  await flush(); await flush();
  assert.equal(JSON.stringify(delivered.map((d) => [d.run, d.text, d.submit, d.when])), JSON.stringify([
    ['L1', '团队角色表已更新，以下面这份为准（之前的作废）：\n  - coder → Codex', true, 'auto']]));
  assert.ok(box.textContent.includes('已发给 1 个'));
  delivered.length = 0;
  const note = () => teamHeaders.map((fn) => fn({ run: 'L1' }, { leadPrompt: { started: 'h1', current: 'h2' } })).find((n) => n?.textContent?.includes('仍是旧版'));
  const head = note();
  btn(head, '发一份新版说明').events.click();
  await flush(); await flush();
  assert.equal(JSON.stringify(delivered.map((d) => [d.run, d.text.endsWith('新版全文 L1'), d.source])), JSON.stringify([['L1', true, 'lead-prompt']]));
  assert.ok(note().textContent.includes('已发送新版说明') && !btn(note(), '发一份新版说明'), 'sent once for this version');
  assert.equal(teamHeaders.map((fn) => fn({ run: 'L1' }, { leadPrompt: null })).filter((n) => n?.textContent?.includes('仍是旧版')).length, 0);
  leadAgents.delete('L1'); leadAgents.delete('L2');
}

// FT89-01: the team header shows the limits; 「提醒 LD 补满」 sends the
// filled sentence once through the queue path and the reminder goes;
// 「关掉」 hides it until the running count changes; the sidebar chip sends
// too; the settings checkbox saves the kept keys with the sentence.
{
  const listeners = {}, sent = [], put = [], headerExtras = [], rowExtras = [], kfSections = [];
  const limitsCalls = [], limitsAnswers = [], kfToasts = []; let kfModal = async () => null; // FT176-01
  let sidebarRenders = 0;
  const row = (running) => ({ key: 'mycc', running, limit: 30, queued: 0, free: 30 - running, keepFull: true });
  let cap = { total: 40, maxLoad: 0, maxCPU: 0.75, maxMem: 0.5, rows: [row(17), { key: 'dscc', running: 6, limit: 6, queued: 0, free: 0 }], other: 0, active: 23, fillText: '{cli} 运行 {running}/{limit}，空 {free} 个' };
  const lead = { run: 'ld', leader: true, state: 'done', stateStartedAt: new Date(Date.now() - 5 * 60000).toISOString(), queued: 0 };
  const kfDeps = {
    './delivery-model.js': deps['./delivery-model.js'],
    './util.js': { h, icon: (s) => h('span', s), bus: { on: (ev, fn) => { listeners[ev] = fn; } } },
    './api.js': { api: { enqueue: async (run, body) => { sent.push([run, body]); return { delivered: true }; },
      taskCapacity: async () => cap, setTaskCapacity: async (body) => { put.push(body); return cap; },
      setTaskLimits: async (base, next) => { limitsCalls.push([base, next]); const a = limitsAnswers.shift(); if (a instanceof Error) throw a; return a; } } },
    './state.js': { app: { agents: new Map([['ld', lead]]) } },
    './ui.js': { toast: (...a) => kfToasts.push(a), toastError: (s, e) => kfToasts.push([s + (e?.message || e), 'err']), modal: async (o) => kfModal(o) }, './settings.js': { addSettingsSection: (cat, fn) => kfSections.push(fn) }, './agents.js': { teamHeaderExtras: headerExtras },
    './error-model.js': await import('../js/error-model.js'),
    './sidebar.js': { addAgentRowExtra: (fn) => rowExtras.push(fn), render: () => sidebarRenders++ },
    './bgtasks.js': { bgCapacity: () => cap, refreshBgTasks() {} }, './bgtasks-model.js': await import('../js/bgtasks-model.js'),
  };
  const kf = new SourceTextModule(await readFile(new URL('../js/keepfull.js', import.meta.url), 'utf8'), { context });
  await kf.link((path) => { assert.ok(kfDeps[path], path); return synthetic(kfDeps[path]); });
  await kf.evaluate();
  const head = headerExtras[0]({ agent: lead });
  headers.push(head);
  assert.ok(head.textContent.startsWith('mycc 17/30 · dscc 6/6'), head.textContent);
  assert.ok(head.textContent.includes('mycc 空了 13 个名额 · 5 分钟'));
  btn(head, 'send提醒 LD 补满').events.click();
  await flush();
  assert.equal(JSON.stringify(sent), JSON.stringify([['ld', { text: 'mycc 运行 17/30，空 13 个', submit: true, source: 'keep-full', when: 'auto' }]]));
  assert.ok(!head.textContent.includes('空了'), 'a sent reminder goes');
  assert.ok(sidebarRenders > 0, 'the sidebar chip goes too');
  cap = { ...cap, rows: [row(16), cap.rows[1]] };
  listeners.bgtasks();
  assert.ok(head.textContent.includes('mycc 空了 14 个名额'), 'back once the count changed');
  walk(head).find((n) => n.attrs?.['aria-label'] === '关掉 mycc 的补满提醒').events.click();
  assert.ok(!head.textContent.includes('空了'), 'dismissed');
  assert.equal(sent.length, 1, 'dismissing sends nothing');
  cap = { ...cap, rows: [row(15), cap.rows[1]] };
  const chip = rowExtras[0](lead);
  assert.equal(chip.label, 'mycc 空了 15 个名额 · 5 分钟');
  chip.node.events.click({ stopPropagation() {} });
  await flush();
  assert.equal(sent[1][1].text, 'mycc 运行 15/30，空 15 个');
  assert.equal(rowExtras[0]({ ...lead, state: 'working' }), null, 'no chip while the lead works');
  const set = kfSections[0]();
  await flush();
  const box = walk(set).find((n) => n.attrs?.['aria-label'] === 'dscc 保持满员');
  box.events.change({ target: { checked: true } });
  await flush();
  assert.equal(JSON.stringify(put), JSON.stringify([{ keepFull: ['mycc', 'dscc'], fillText: cap.fillText }]));

  // FT176-01: the pill opens the limits form. The first save meets values
  // LD changed after the form opened (409): the form shows them and the
  // second save sends them as base. The saved toast's 「告诉 LD」 sends the
  // fixed note; nothing is sent before that click.
  const field = (root, label) => walk(root).find((n) => n.attrs?.['aria-label'] === label);
  const conflict = Object.assign(new Error('名额设置在你打开表单之后被改过，请重新打开再改'), { status: 409, body: { current: { limit: 40, limits: { mycc: 30, dscc: 5 }, maxLoad: 0, maxCPU: 0.75, maxMem: 0.5 } } });
  limitsAnswers.push(conflict, { changes: ['dscc 5 → 4', '负载门槛 关 → 75%'], backup: '/cfg/config.json.limits-bak-1', drainError: 'queue busy' });
  const seen = [];
  kfModal = async (o) => {
    field(o.body, 'dscc 的上限').value = '4';
    field(o.body, '负载门槛（百分比）').value = '75';
    const save = o.buttons.find((b) => b.label === '保存');
    assert.equal(await save.onClick({}), false, 'a 409 keeps the form open');
    seen.push(walk(o.body).find((n) => n.attrs?.role === 'alert').textContent, field(o.body, 'dscc 的上限').value, field(o.body, '负载门槛（百分比）').value);
    field(o.body, 'dscc 的上限').value = '4';
    field(o.body, '负载门槛（百分比）').value = '75';
    return save.onClick({});
  };
  const sentBefore = sent.length;
  walk(head).find((n) => n.tagName === 'button' && n.textContent.startsWith('mycc ')).events.click();
  await flush(); await flush();
  assert.deepEqual(seen, ['名额设置在你打开表单之后被改过，请重新打开再改（已换成最新值）', '5', '']);
  assert.equal(JSON.stringify(limitsCalls), JSON.stringify([
    [{ limit: 40, limits: { mycc: 30, dscc: 6 }, maxLoad: 0, maxCPU: 0.75, maxMem: 0.5, upstream: false, upstreamErrors: 5, upstreamSessions: 3, upstreamHold: '10m' }, { limit: 40, limits: { mycc: 30, dscc: 4 }, maxLoad: 0.75, maxCPU: 0.75, maxMem: 0.5, upstream: false, upstreamErrors: 5, upstreamSessions: 3, upstreamHold: '10m' }],
    [{ limit: 40, limits: { mycc: 30, dscc: 5 }, maxLoad: 0, maxCPU: 0.75, maxMem: 0.5 }, { limit: 40, limits: { mycc: 30, dscc: 4 }, maxLoad: 0.75, maxCPU: 0.75, maxMem: 0.5, upstream: false, upstreamErrors: 5, upstreamSessions: 3, upstreamHold: '10m' }]]));
  assert.equal(sent.length, sentBefore, 'nothing goes to LD before 「告诉 LD」');
  const [savedToast, drainToast] = kfToasts.slice(-2);
  assert.equal(savedToast[0], '已保存后台任务名额：dscc 5 → 4；负载门槛 关 → 75%');
  assert.equal(drainToast[1], 'warn');
  assert.ok(drainToast[0].includes('queue busy'));
  assert.equal(savedToast[2].action.label, '告诉 LD');
  savedToast[2].action.run();
  await flush();
  assert.equal(JSON.stringify(sent.at(-1)), JSON.stringify(['ld', { text: (await import('../js/bgtasks-model.js')).limitsLdText(['dscc 5 → 4', '负载门槛 关 → 75%']), submit: true, source: 'limits', when: 'auto' }]));
}
// FT84-01: a reported file opens by loomd's answer (changedScopes[i]); an
// answer missing for a row keeps the diff.
editor = true;
const reported = extras[0]({ task: { id: 't2', state: 'done', outcome: 'done', autonomy: 'readonly', workdir: '/repo',
  report: { summary: 'ok', changed: ['a.go', 'docs/r.md', 'new.go', 'old.go'] },
  changedScopes: [{ scope: 'checkout', head: true }, { scope: 'checkout', head: false }, { scope: 'checkout', head: false }] } },
{ run: 'lead', terminal: 'term1' }, { detail: true, open() {} });
const rows = walk(reported).filter((n) => n.attrs?.['data-open']);
assert.deepEqual(rows.map((n) => n.attrs['data-open']), ['diff', 'markdown', 'open', 'diff']);
rows[1].events.click({ stopPropagation() {} });
assert.equal(JSON.stringify(openedChanges), JSON.stringify([['/repo/docs/r.md', 'root:/repo', 'term1']]));
editor = false;

const pane = types.get('transcript').create({ id: 't1' }, 'root:/repo');
await new Promise(setImmediate);
assert.equal(pane.term.output, '旧轮\r\n');
await pane.poll();
assert.equal(pane.term.output, '新轮更长\r\n', 'new generation resets even with a larger next cursor');
assert.equal(pane.term.resets, 2);
assert.deepEqual(calls[1].slice(0, 3), ['t1', 1000, 0]);
pane.dispose();
assert.equal(calls[1][3].signal.aborted, true, 'dispose aborts the in-flight transcript read');
assert.deepEqual(toasts, []);

// FT30-03: a task behind its base says so and lets its Lead sync it; a failed
// send can be retried; a task up to date with its base offers no sync.
const behind = (distance) => extras[0]({ task: { id: 't2', state: 'running', autonomy: 'full', workdir: '/wt', report: null,
  worktree: { repo: '/repo', branch: 'fix/x', base: 'integrate/argo-next', distance } } }, { run: 'lead', terminal: 'term1', title: 'Lead' }, { detail: false, open() {} });
const syncOf = (c) => walk(c).find((n) => n.tagName === 'button' && n.textContent.includes('让 Lead 同步到最新 base'));
const late = behind({ behind: 20, ahead: 5 });
assert.ok(walk(late).some((n) => n.textContent === '落后 integrate/argo-next 20 · 领先 5'));
const sync = syncOf(late);
sync.events.click({ stopPropagation() {}, currentTarget: sync });
await new Promise(setImmediate);
assert.equal(sync.disabled, false, 'a failed send leaves the button usable');
assert.match(toasts.at(-1)[0], /发给 Lead 失败：队列不可用/);
sync.events.click({ stopPropagation() {}, currentTarget: sync });
await new Promise(setImmediate);
assert.equal(JSON.stringify(enqueued), JSON.stringify([['lead', { text: model.syncText({ id: 't2', worktree: { branch: 'fix/x', base: 'integrate/argo-next', distance: { behind: 20 } } }), submit: true, source: 'task-base', when: 'auto' }]]));
assert.equal(sync.disabled, true);
assert.equal(syncOf(behind({ behind: 0, ahead: 3 })), undefined);

// FT29-05: 「更多」 → 「变异验证」 is greyed out with the server's reason; when
// it can run, the dialog's confirmation starts exactly the command and
// commit the offer named; an offer that turned unavailable starts nothing.
const mutationCard = (task) => extras[0]({ task: { id: 't3', state: 'done', autonomy: 'full', workdir: '/wt', report: null, ...task } }, { run: 'lead', terminal: 'term1' }, { detail: false, open() {} });
const more = (c) => {
  const b = walk(c).find((n) => n.tagName === 'button' && n.textContent === '更多');
  b.events.click({ stopPropagation() {}, currentTarget: { getBoundingClientRect: () => ({ left: 0, bottom: 0 }) } });
  return menus.at(-1)[0];
};
const greyed = more(mutationCard({ mutationOff: '这个任务没有 check' }));
assert.deepEqual([greyed.label, greyed.disabled, greyed.sub], ['变异验证', true, '这个任务没有 check']);
const done = mutationCard({ mutation: { state: 'green', command: 'make test', reverted_total: 1 } });
assert.ok(walk(done).some((n) => n.textContent === '变异验证：去掉修复后测试仍通过 ✗（可能是假绿）'));
offer = { command: 'make test', commit: 'c0ffee0123456789', base: 'ba5e000123456789', branch: 'fix/x' };
modalAnswer = true;
more(done).onClick();
await new Promise(setImmediate);
assert.deepEqual(mutations, [['t3', 'make test', 'c0ffee0123456789']]);
assert.ok(walk(modals.at(-1).body).some((n) => n.textContent === 'make test'));
offer = { reason: '任务还在运行，结束后再做' };
more(done).onClick();
await new Promise(setImmediate);
assert.equal(mutations.length, 1);
assert.match(toasts.at(-1)[0], /任务还在运行/);
modalAnswer = null; // later checks see the plain stub again

// FT136-03: the 任务进度 复核 cell — the rows share one task-list read; a
// failed read is 「复核未知」 with the reason, not a missing cell.
tasksReply = () => ({ tasks: [{ id: 'k1', workdir: '/w/a', check: { state: 'failed', exitCode: 2 } }] });
const [a, b] = await Promise.all([progress[0]({ id: 'ws1' }, '/w/a'), progress[0]({ id: 'ws1' }, '/w/b')]);
assert.deepEqual(taskReads, ['ws1'], 'one read for all rows');
assert.equal(a.text, '复核失败');
assert.equal(a.need, '复核');
assert.equal(typeof a.onClick, 'function');
assert.equal(b, null, 'no task ran in b');
timers.splice(0).forEach((fn) => fn()); // the next dialog reads again
tasksReply = () => { throw new Error('读取任务失败'); };
const c = await progress[0]({ id: 'ws1' }, '/w/a');
assert.deepEqual([c.text, c.need, c.unknown?.what, c.unknown?.why], ['复核未知', '', '复核', '读取任务失败']);
assert.equal(taskReads.length, 2);
console.log('task DOM safety, lazy artifact references, retry cursor, base sync, mutation menu and progress check cell checks passed');
