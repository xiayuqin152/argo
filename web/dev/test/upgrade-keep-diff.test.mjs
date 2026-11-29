// The U161 state comparison (web/dev/upgrade-keep-diff.mjs) must report
// every lost or changed item and only the documented migrations as equal.
import test from 'node:test';
import assert from 'node:assert/strict';
import { deepDiff, diffState, failing, mirrorDiff, notifyDiff, renderDiff, settingsDiff, storageDiff, walkDiff, BASELINE } from '../upgrade-keep-diff.mjs';

const view = (tabs, extra = {}) => ({ ws: 'w1', ctx: 'root:/r', sidebarHidden: false, sidebar: [{ id: 'ws:w1', label: '订单', expanded: 'true', selected: 'true' }], tabs, panes: [], editorTabs: [], settings: { termFont: 16, notify: false }, ...extra });
const tabs = [{ label: 'bash', panes: 2, selected: true }, { label: '构建日志', panes: 1, selected: false }];
const snapshot = ({ terminals = [{ id: 't1', ws: 'w1', title: 'bash', alive: true }], storage = { 'loom.settings': JSON.stringify({ termFont: 16, notify: false }), 'loom.ws.w1': JSON.stringify({ ctx: 'root:/r', contexts: { 'root:/r': { tabs: [{ id: 'a' }, { id: 'b' }] } } }) }, first = view(tabs), walk = [{ ws: 'w1', ctx: 'root:/r', view: view(tabs) }] } = {}) => ({
  api: { projects: [], workspaces: [], terminals, perWs: {}, settings: { phone: { agentTools: false } } },
  page: { first, storage, walk },
});

test('deepDiff reports removed, changed and added leaves positionally', () => {
  const d = deepDiff({ a: [1, 2], b: { c: 1 }, e: 1 }, { a: [1], b: { c: 2 }, f: 1 });
  assert.deepEqual(d.map((x) => [x.path, x.severity]), [['a[1]', 'loss'], ['b.c', 'changed'], ['e', 'loss'], ['f', 'added']]);
});

test('identical snapshots give no difference', () => {
  assert.deepEqual(diffState({ before: snapshot(), after: snapshot() }), []);
});

test('a lost terminal tab is reported in storage, first screen and walk', () => {
  const lost = [tabs[0]];
  const after = snapshot({
    storage: { 'loom.settings': JSON.stringify({ termFont: 16, notify: false }), 'loom.ws.w1': JSON.stringify({ ctx: 'root:/r', contexts: { 'root:/r': { tabs: [{ id: 'a' }] } } }) },
    first: view(lost), walk: [{ ws: 'w1', ctx: 'root:/r', view: view(lost) }],
  });
  const d = diffState({ before: snapshot(), after }).filter(failing);
  assert.ok(d.some((x) => x.area === '页面 localStorage' && x.item.includes('tabs[1]') && x.severity === 'loss'));
  assert.ok(d.some((x) => x.area === '首屏（重新加载后）' && x.item === '终端标签[1]'));
  assert.ok(d.some((x) => x.area === '逐个上下文打开' && x.item.endsWith('终端标签[1]')));
});

test('a dead or renamed terminal on argo is a change', () => {
  const d = diffState({ before: snapshot(), after: snapshot({ terminals: [{ id: 't1', ws: 'w1', title: 'zsh', alive: false }] }) }).filter(failing);
  assert.deepEqual(d.map((x) => x.item).sort(), ['t1.alive', 't1.title']);
});

test('the notify switch migrates to both halves; anything else is a change', () => {
  assert.deepEqual(settingsDiff({ notify: false, termFont: 16 }, { notifyNeedsYou: false, notifyDone: false, termFont: 16 }), []);
  const wrong = settingsDiff({ notify: false }, { notifyNeedsYou: true, notifyDone: false });
  assert.deepEqual(wrong.map((x) => [x.item, x.severity]), [['notifyNeedsYou（由旧 notify 迁移）', 'changed']]);
  const dropped = settingsDiff({ termFont: 16 }, {});
  assert.deepEqual(dropped.map((x) => [x.item, x.severity]), [['termFont', 'loss']]);
  assert.deepEqual(settingsDiff({}, { checkpointKeep: 30 }).map((x) => x.severity), ['added']);
});

test('a moved write time is not a difference, a lost record is', () => {
  assert.deepEqual(storageDiff({ 'loom.layout.savedAt.w1': '10' }, { 'loom.layout.savedAt.w1': '12' }), []);
  assert.equal(storageDiff({ 'loom.layout.savedAt.w1': '10' }, { 'loom.layout.savedAt.w1': '9' })[0].severity, 'changed');
  assert.equal(storageDiff({ 'loom.closed.w1': '[]' }, {})[0].severity, 'loss');
});

test('host-scoped migration compares actual values on the source host, including same-ID controls', () => {
  const raw = JSON.stringify({ contexts: { c: { tabs: [{ id: 'one' }, { id: 'two' }] } }, sizes: { sidebar: 312 } });
  const before = { 'loom.ws.same': raw, 'loom.closed.same': '["closed"]', 'loom.sidebar.projects.collapsed': '["project"]' };
  const after = { 'loom.ws.host-a.same': raw, 'loom.closed.host-a.same': '["closed"]', 'loom.sidebar.projects.collapsed.host-a': '["project"]' };
  assert.ok(storageDiff(before, after, 'storage', 'host-a').every((d) => d.severity === 'equivalent'));
  const wrongHost = storageDiff(before, { ...after, 'loom.ws.host-a.same': undefined, 'loom.ws.host-b.same': raw }, 'storage', 'host-a');
  assert.ok(wrongHost.some((d) => d.item.includes('loom.ws.host-a.same') && failing(d)));
  const lostTab = storageDiff(before, { ...after, 'loom.ws.host-a.same': JSON.stringify({ contexts: { c: { tabs: [{ id: 'one' }] } }, sizes: { sidebar: 280 } }) }, 'storage', 'host-a');
  assert.ok(lostTab.some((d) => d.item.endsWith('tabs[1]') && d.severity === 'loss'));
  assert.ok(lostTab.some((d) => d.item.endsWith('sizes.sidebar') && d.severity === 'changed'));
});

test('migration follows recorded layout/page-state owners and does not drop conflicting legacy values', () => {
  const before = { 'loom.layout.owner': 'host-a', 'loom.pageState.meta': '{"host":"host-b"}', 'loom.ws.same': '{"tabs":[1]}', 'loom.closed.same': '["x"]' };
  const after = { 'loom.layout.owner': 'host-a', 'loom.pageState.meta': '{"host":"host-b"}', 'loom.ws.host-a.same': '{"tabs":[1]}', 'loom.closed.host-b.same': '["x"]' };
  assert.ok(storageDiff(before, after, 'storage', 'host-c').every((d) => d.severity === 'equivalent'));
  assert.ok(storageDiff({ ...before, 'loom.ws.host-a.same': '{"tabs":[2]}' }, after, 'storage', 'host-c').some(failing));
});

test('editor representation migration preserves manual tabs and continues to report lost terminal tabs or sizes', () => {
  const old = { editorState: 1, ctx: 'c', contexts: { c: { tabs: [1, 2], editor: { open: false } } }, sizes: { sidebar: 312 } };
  const next = { editorState: 2, ctx: 'c', contexts: { c: { tabs: [1, 2] } }, sizes: { sidebar: 312 }, editorTabs: { tabs: [], active: null, manual: true }, codeHidden: true };
  const before = { 'loom.ws.same': JSON.stringify(old) };
  assert.ok(storageDiff(before, { 'loom.ws.host-a.same': JSON.stringify(next) }, 'storage', 'host-a').every((d) => !failing(d)));
  const lost = { ...next, contexts: { c: { tabs: [1] } }, sizes: { sidebar: 280 }, codeHidden: false };
  const d = storageDiff(before, { 'loom.ws.host-a.same': JSON.stringify(lost) }, 'storage', 'host-a');
  for (const item of ['tabs[1]', 'sizes.sidebar', 'codeHidden']) assert.ok(d.some((x) => x.item.endsWith(item) && failing(x)));
});

test('Mac mirror compares migrated tabs and settings on the injected host without accepting a colliding host', () => {
  const before = { 'loom.lastWs': '"same"', 'loom.ws.same': '{"contexts":{"c":{"tabs":[1,2]}},"selected":["/r"],"codeFocused":false}' };
  const mirror = { first: { hostID: 'host-a' }, storage: { 'loom.lastWs.host-a': '"same"', 'loom.ws.host-a.same': '{"contexts":{"c":{"tabs":[1,2]}},"selected":["/r"]}' } };
  assert.ok(mirrorDiff(before, mirror).every((d) => d.severity === 'equivalent'));
  const wrong = { ...mirror, first: { hostID: 'host-b' } };
  assert.ok(mirrorDiff(before, wrong).some(failing));
  const lost = { ...mirror, storage: { ...mirror.storage, 'loom.ws.host-a.same': '{"contexts":{"c":{"tabs":[1]}}}' } };
  assert.ok(mirrorDiff(before, lost).some((d) => d.item.endsWith('tabs[1]') && d.severity === 'loss'));
  assert.ok(mirrorDiff(before, lost).some((d) => d.item.endsWith('selected') && d.severity === 'loss'));
});

test('Mac mirror maps the browser page\'s self-host layout slots onto the injected host and still reports a lost record', () => {
  const ws = '{"contexts":{"c":{"tabs":[1,2]}},"selected":["/r"]}';
  const before = { 'loom.lastWs.self': '"w1"', 'loom.ws.self.w1': ws, 'loom.ws.self.w2': ws, 'loom.hostCatalog.self': '{}' };
  const mirror = { first: { hostID: 'host-a' }, storage: { 'loom.lastWs.host-a': '"w1"', 'loom.ws.host-a.w1': ws, 'loom.ws.host-a.w2': ws } };
  assert.ok(mirrorDiff(before, mirror).every((d) => d.severity === 'equivalent'), 'self 槽位按镜像主机逐项相同');
  const lost = { ...mirror, storage: { 'loom.lastWs.host-a': '"w1"', 'loom.ws.host-a.w1': ws } };
  assert.deepEqual(mirrorDiff(before, lost).filter(failing).map((d) => d.item), ['loom.ws.host-a.w2']);
});

test('a context the new page no longer opens is a loss', () => {
  const d = walkDiff([{ ws: 'w1', ctx: 'task:x', view: view(tabs) }], []);
  assert.deepEqual(d.map((x) => [x.item, x.severity]), [['w1 task:x', 'loss']]);
});

test('notification switches: an old shell value wins, else the migrated page value', () => {
  assert.deepEqual(notifyDiff({ oldPage: { notify: false }, adopted: { needsYou: false, done: false } }), []);
  assert.equal(notifyDiff({ oldPage: { notify: false }, adopted: { needsYou: true, done: true } }).length, 2);
  assert.deepEqual(notifyDiff({ oldPage: { notify: true }, oldShell: { stored: true, needsYou: false, done: true }, adopted: { needsYou: false, done: true } }), []);
  assert.equal(notifyDiff({ oldPage: { notify: false }, adopted: null })[0].severity, 'changed');
});

test('the Mac mirror may omit default-valued keys but not layout', () => {
  const before = { 'loom.ws.w1': JSON.stringify({ ctx: 'c', codeFocused: false, codeFocusRestore: null, selected: ['/r'] }) };
  const omitted = mirrorDiff(before, { storage: { 'loom.ws.w1': JSON.stringify({ ctx: 'c', selected: ['/r'] }) } });
  assert.deepEqual(omitted.map((x) => x.severity), ['equivalent', 'equivalent']);
  const lost = mirrorDiff(before, { storage: { 'loom.ws.w1': JSON.stringify({ ctx: 'c', codeFocused: false, codeFocusRestore: null }) } });
  assert.deepEqual(lost.map((x) => [x.item, x.severity]), [['loom.ws.w1 › selected', 'loss']]);
});

test('what the old version loses on its own reload is listed apart and marked', () => {
  const before = snapshot();
  const baseline = { page: { ...before.page, first: view(tabs, { sidebarHidden: true }) } };
  const after = snapshot({ first: view(tabs, { sidebarHidden: true }) });
  const d = diffState({ before, after, baseline });
  const upgradeRow = d.find((x) => x.area === '首屏（重新加载后）');
  assert.equal(upgradeRow.note, '旧版重新加载也如此');
  assert.ok(d.some((x) => x.area === BASELINE + '首屏（重新加载后）' && !failing(x)));
  assert.match(renderDiff(d), /基线：旧版自身重新加载/);
});
