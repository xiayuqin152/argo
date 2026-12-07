import { beginNavigation } from '../../js/navigation.js';
// B-01 / B-04 (browser_ux): ask-user is the Agent waiting for you; the pane's
// top bar names each action without flickering.
import test from 'node:test';
import assert from 'node:assert/strict';
import { actionText, actionFrom, liveActionText, holdText, ACTION_HOLD_MS, busyActivity, browserAsk, ACTIVE_MS, assistPointText } from '../../js/browser-model.js';
import { visibleRuns } from '../../js/agentstate.js';
import { focusAttention } from '../../js/attention.js';

const NOW = 1_000_000;

test('B-04: the top bar says what is done to which element', () => {
  assert.equal(actionText('fill', '用户名'), '正在填写：用户名');
  assert.equal(actionText('select', ' 城市 '), '正在选择：城市');
  assert.equal(actionText('hover', ''), '正在指向');
  assert.equal(actionText('use'), '正在切换页面', 'use announces itself as the Agent bringing a page forward');
  assert.equal(actionText('type'), '正在输入');
  assert.equal(actionText('scroll'), '正在滚动');
  assert.equal(actionText('screenshot'), '正在截图');
  assert.equal(actionText('press', '搜索'), '正在按键：搜索');
  assert.equal(actionText('something-new'), '正在操作');
});

test('B-04: the shell cue names the element only for the op argo reported, while fresh', () => {
  const cue = actionFrom({ type: 'action', ws: 'w', tab: 't1', op: 'fill', target: '用户名' }, NOW);
  assert.deepEqual(cue, { tab: 't1', op: 'fill', target: '用户名', seen: NOW });
  assert.equal(actionFrom({ type: 'action', op: 'fill' }), null);
  assert.equal(actionFrom({ type: 'activity', tab: 't1', op: 'fill' }), null);
  assert.equal(actionFrom({ type: 'action', tab: 't1', op: 'fill', target: 'x'.repeat(90) }).target.length, 40);
  const act = { run: 'r', tab: 't1', op: 'fill', seen: NOW - 50 };
  assert.equal(liveActionText(act, cue, NOW), '正在填写：用户名');
  // A later op without its own cue does not inherit the previous element.
  assert.equal(liveActionText({ ...act, op: 'click', seen: NOW + 10 }, cue, NOW + 20), '正在点击');
  // A cue from an older command of the same op is not this command's target.
  assert.equal(liveActionText({ ...act, seen: NOW + 5000 }, cue, NOW + 5100), '正在填写');
  assert.equal(liveActionText(act, cue, NOW + ACTIVE_MS), '正在填写');
  assert.equal(liveActionText(act, null, NOW), '正在填写');
});

test('B-04: a burst of actions keeps each text for a moment instead of flickering', () => {
  let r = holdText(null, '正在填写：用户名', NOW);
  assert.deepEqual(r, { shown: { text: '正在填写：用户名', at: NOW }, wait: 0 });
  // 100 ms later another action: the first text stays, the second waits.
  const later = holdText(r.shown, '正在填写：密码', NOW + 100);
  assert.equal(later.shown.text, '正在填写：用户名');
  assert.equal(later.wait, ACTION_HOLD_MS - 100);
  // Same text again: nothing changes, nothing waits.
  assert.deepEqual(holdText(r.shown, '正在填写：用户名', NOW + 100), { shown: r.shown, wait: 0 });
  // Once the hold has passed the newest text shows at once.
  r = holdText(r.shown, '正在点击：登录', NOW + ACTION_HOLD_MS);
  assert.deepEqual(r, { shown: { text: '正在点击：登录', at: NOW + ACTION_HOLD_MS }, wait: 0 });
});

test('B-01: ask-user is not 「正在用浏览器」, and a waiting browser question names its tab', () => {
  assert.equal(busyActivity({ op: 'fill', seen: NOW }, NOW + 10), true);
  assert.equal(busyActivity({ op: 'ask-user', seen: NOW }, NOW + 10), false);
  assert.equal(busyActivity(null, NOW), false);
  const ask = { kind: 'browser', tab: 't3', text: '等你在浏览器里操作：请登录', questionID: 'browser-1' };
  assert.equal(browserAsk({ state: 'waiting', ask }), ask);
  assert.equal(browserAsk({ state: 'working', ask }), null);
  assert.equal(browserAsk({ state: 'waiting', ask: { ...ask, kind: 'question' } }), null);
  assert.equal(browserAsk({ state: 'waiting', ask: { ...ask, tab: '' } }), null);
});

test('B-01: a browser ask is being read when its tab is on screen, not its terminal', () => {
  const agents = [
    { run: 'a', terminal: 'term-a', state: 'waiting', ask: { kind: 'browser', tab: 't3' } },
    { run: 'b', terminal: 'term-b', state: 'waiting', ask: { kind: 'question' } },
  ];
  assert.deepEqual(visibleRuns(agents, () => true, () => false), ['b']);
  assert.deepEqual(visibleRuns(agents, () => false, (tab) => tab === 't3'), ['a']);
  assert.deepEqual(visibleRuns(agents, () => true), ['b']);
});

function io(over = {}) {
  const calls = [];
  const target = { ws: 'w2', run: 'r1', terminal: 'term1' };
  let ws = 'w1';
  return {
    calls,
    io: {
      agent: async () => ({ ...target }),
      beginNavigation,
      switchWorkspace: async (next) => { calls.push(['workspace', next]); ws = next; },
      focusRef: () => ({ hostID: 'host-a', wsID: ws }),
      stillFocused: (ref) => ref.hostID === 'host-a' && ref.wsID === ws,
      refreshAgents: async () => [{ ...target }],
      focusTerminal: (id) => { calls.push(['terminal', id]); return true; },
      openDrawer: (run) => { calls.push(['drawer', run]); },
      showTab: async (tab, run) => { calls.push(['tab', tab, run]); return true; },
      ...over,
    },
  };
}

test('B-01: a notification click opens the tab the Agent waits in, not the question drawer', async () => {
  const { io: a, calls } = io();
  assert.equal(await focusAttention({ ws: 'w2', run: 'r1', terminal: 'term1', tab: 't3' }, a), true);
  assert.deepEqual(calls, [['workspace', 'w2'], ['terminal', 'term1'], ['tab', 't3', 'r1']]);
  const { io: b, calls: plain } = io();
  await focusAttention({ ws: 'w2', run: 'r1', terminal: 'term1' }, b);
  assert.deepEqual(plain.at(-1), ['drawer', 'r1']);
  const { io: c } = io({ showTab: async () => false });
  await assert.rejects(focusAttention({ ws: 'w2', run: 'r1', terminal: 'term1', tab: 't3' }, c), /浏览器标签已关闭/);
  const { io: d } = io();
  await assert.rejects(focusAttention({ ws: 'w2', run: 'r1', terminal: 'term1', tab: '' }, d), /标签信息不完整/);
});

// UN-L:browser_agent: below 460 px every pane uses the short grant label (the
// old rule only did so for a single-tab pane, so a 300 px pane with tabs cut
// 「允许 Agent」 to 「允…」); the narrowest panes drop back/forward first.
test('toolbar plan: short grant label in every narrow pane, nav buttons go before it', async () => {
  const { toolbarPlan } = await import('../../js/browser-model.js');
  for (const [width, single, grant, want] of [
    [600, false, 'none', '允许 Agent'], [459, false, 'none', '允许'], [459, true, 'none', '允许'],
    [300, false, 'mine', '停止'], [300, false, 'other', '已授权'], [800, true, 'other', '已授权其他工作区'],
  ]) assert.equal(toolbarPlan({ width, single, grant }).control, want, `${width} ${single} ${grant}`);
  assert.equal(toolbarPlan({ width: 320 }).hidden.backBtn, false);
  assert.equal(toolbarPlan({ width: 299 }).hidden.backBtn, true);
  assert.equal(toolbarPlan({ width: 330, history: true }).hidden.fwdBtn, true);
  assert.equal(toolbarPlan({ width: 400, single: true }).hidden.pickBtn, true);
  for (const o of [{ width: 600 }, { width: 400, single: true }, { width: 600, recording: true }, { width: 600, native: false }]) {
    assert.equal(toolbarPlan(o).hidden.pickMenuBtn, toolbarPlan(o).hidden.pickBtn, `FT42-02 the 引用 menu goes with 选取元素 ${JSON.stringify(o)}`);
  }
  assert.equal(toolbarPlan({ width: 400, recording: true }).hidden.controlBtn, true);
  assert.equal(toolbarPlan({ width: 400, native: false }).hidden.controlBtn, true);
  for (const [width, problems, hidden] of [[600, 'record', false], [400, 'record', true], [300, 'list', false], [600, null, true]]) {
    assert.equal(toolbarPlan({ width, problems }).hidden.problemsBtn, hidden, `FT119-01 ${width} ${problems}`);
  }
  // Single-tab compact actions and the Agent history pill occupy extra width in
  // .bw-bar, so the narrow threshold scales up to keep collapse/close unclipped.
  assert.equal(toolbarPlan({ width: 460 }).narrow, false);
  assert.equal(toolbarPlan({ width: 459 }).narrow, true);
  const compact470 = toolbarPlan({ width: 470, single: true, grant: 'mine' });
  assert.equal(compact470.narrow, true);
  assert.equal(compact470.control, '停止');
  assert.equal(compact470.hidden.inspectBtn, true);
  assert.equal(compact470.hidden.extBtn, true);
  assert.equal(compact470.hidden.pickBtn, true);
  assert.equal(compact470.hidden.pickMenuBtn, true);
  assert.equal(compact470.hidden.recordBtn, true);
  assert.equal(compact470.hidden.demoLibBtn, true);
  assert.equal(compact470.hidden.backBtn, false);
  assert.equal(toolbarPlan({ width: 524, single: true, grant: 'mine' }).narrow, false);
  const compactHistory520 = toolbarPlan({ width: 520, single: true, history: true, grant: 'mine' });
  assert.equal(compactHistory520.narrow, true);
  assert.equal(compactHistory520.control, '停止');
  assert.equal(compactHistory520.hidden.inspectBtn, true);
  assert.equal(compactHistory520.hidden.pickBtn, true);
  assert.equal(compactHistory520.hidden.recordBtn, true);
  assert.equal(compactHistory520.hidden.backBtn, false);
  assert.equal(toolbarPlan({ width: 612, single: true, history: true }).narrow, false);
  assert.equal(toolbarPlan({ width: 390, single: true, history: true }).hidden.backBtn, true);
  assert.equal(toolbarPlan({ width: 540, single: false, history: true }).narrow, true);
  assert.equal(toolbarPlan({ width: 548, single: false, history: true }).narrow, false);
});

test('B-11: a crashed and reloaded page is named in the toast', async () => {
  const { crashText } = await import('../../js/browser-model.js');
  assert.equal(crashText({ message: '网页进程已崩溃，已重新加载' }, { id: 't1', name: '', title: '告警', url: 'https://a/' }), '告警：网页进程已崩溃，已重新加载');
  assert.equal(crashText({}, null), '网页进程已崩溃，已重新加载');
});

test('B-07: download rows are this workspace\'s newest, with the actions their state allows', async () => {
  const { downloadRows, TRANSFER_LIMIT } = await import('../../js/browser-model.js');
  const d = (id, state, extra = {}) => ({ id, ws: 'w1', tab: 't1', name: id + '.csv', state, receivedBytes: 5, totalBytes: 10, ...extra });
  const list = [d('a', 'completed'), d('b', 'inProgress'), d('c', 'failed', { error: '断网' }), d('x', 'completed', { ws: 'w2' }),
    d('e', 'completed', { agent: true }), d('f', 'completed', { totalBytes: TRANSFER_LIMIT + 1 }), d('g', 'canceled')];
  const rows = downloadRows(list, 'w1');
  assert.deepEqual(rows.map((r) => r.id), ['g', 'f', 'e', 'c', 'b'], 'newest first, at most 5, other workspaces out');
  const acts = (id) => rows.find((r) => r.id === id).actions.map((a) => a.action + (a.disabled ? '!' : ''));
  assert.deepEqual(acts('b'), ['cancel']);
  assert.deepEqual(acts('c'), ['clear']);
  assert.deepEqual(acts('e'), ['clear'], 'an Agent download is already on the dev machine');
  assert.deepEqual(acts('f'), ['reveal', 'open', 'agent!', 'path!', 'clear'], 'over the transfer limit');
  assert.equal(rows.find((r) => r.id === 'c').text, 'c.csv：失败（断网）');
  assert.deepEqual(downloadRows(list, 'w1', { hidden: new Set(['g', 'f']) }).map((r) => r.id), ['e', 'c', 'b', 'a']);
  assert.deepEqual(downloadRows([d('a', 'completed')], 'w1')[0].actions.map((a) => a.action), ['reveal', 'open', 'agent', 'path', 'clear']);
});

test('B-07: the 每次询问保存位置 state comes only from the shell', async () => {
  const { downloadState } = await import('../../js/browser-downloads.js');
  assert.deepEqual(downloadState({ browserDownloads: { askLocation: true } }), { askLocation: true });
  assert.equal(downloadState({ browserDownloads: { askLocation: 'yes' } }), null);
  assert.equal(downloadState({}), null);
});

test('FT65-02: sleeping tabs and the 网页休眠 switch come only from the shell', async () => {
  const { sleepingFrom } = await import('../../js/browser-model.js');
  const { sleepState } = await import('../../js/browser-sleep.js');
  assert.deepEqual([...sleepingFrom({ ws: 'w1', tabs: ['a', '', 7, 'b'] })], ['a', 'b']);
  assert.equal(sleepingFrom({ ws: 'w1' }), null);
  assert.equal(sleepingFrom({ tabs: [] }), null);
  assert.deepEqual(sleepState({ browserSleep: { enabled: false } }), { enabled: false });
  assert.equal(sleepState({ browserSleep: { enabled: 'no' } }), null);
  assert.equal(sleepState({}), null);
});

test('browserLockAccess: 锁屏或熄屏时仍允许 Agent 使用浏览器 comes from the shell and toggles via bridge', async () => {
  const { lockAccessState } = await import('../../js/browser-lock-access.js');
  assert.deepEqual(lockAccessState({ browserLockAccess: { allowWhenLocked: true } }), { allowWhenLocked: true });
  assert.deepEqual(lockAccessState({ browserLockAccess: { allowWhenLocked: false } }), { allowWhenLocked: false });
  assert.equal(lockAccessState({ browserLockAccess: { allowWhenLocked: 1 } }), null);
  assert.equal(lockAccessState({}), null);
});

test('FT46-02: closed web tabs from the shell, malformed ones dropped', async () => {
  const { closedTabsFrom, closedAgo } = await import('../../js/browser-model.js');
  const list = closedTabsFrom({ tabs: [{ key: 'c2', url: 'https://a.example/?q=1', title: 'A', closedAt: '2026-11-06T01:00:00Z' },
    { key: 'c1', url: 'javascript:alert(1)' }, { url: 'https://b/' }, null] });
  assert.deepEqual(list, [{ key: 'c2', url: 'https://a.example/?q=1', title: 'A', closedAt: '2026-11-06T01:00:00Z' }]);
  assert.deepEqual(closedTabsFrom({}), []);
  const t = Date.parse('2026-11-06T01:00:00Z');
  assert.equal(closedAgo('2026-11-06T01:00:00Z', t + 20_000), '刚刚');
  assert.equal(closedAgo('2026-11-06T01:00:00Z', t + 5 * 60_000), '5 分钟前');
  assert.equal(closedAgo('2026-11-06T01:00:00Z', t + 3 * 3600_000), '3 小时前');
  assert.equal(closedAgo('', t), '');
});

test('FT42-03: element.md carries the table as TSV with the true row count', async () => {
  const { pickDetails } = await import('../../js/browser-model.js');
  const sel = { pageRef: '@page:a/x#t', url: 'https://a/x', title: '表', selector: '#t' };
  const full = pickDetails({ ...sel, table: { tsv: 'PSM\tQPS\na.b\t12', header: true, rows: 1, kept: 1 } });
  assert.match(full, /## 表格内容（TSV）\n\n共 1 行，第一行是表头。\n\n```tsv\nPSM\tQPS\na\.b\t12\n```/);
  const cut = pickDetails({ ...sel, table: { tsv: 'r0', header: false, rows: 600, kept: 500 } });
  assert.match(cut, /共 600 行，只取前 500 行。/);
  const ticks = pickDetails({ ...sel, table: { tsv: 'a```b', header: false, rows: 1, kept: 1 } });
  assert.match(ticks, /````tsv\na```b\n````/, 'a fence the content cannot close');
  assert.ok(!pickDetails(sel).includes('表格内容'));
});

test('B-12: picking dev-machine files for a page chooser keeps the upload limits', async () => {
  const { remotePickToggle, REMOTE_PICK_BYTES, REMOTE_PICK_FILES } = await import('../../js/browser-model.js');
  const f = (n, size = 1) => ({ name: n, path: '/w/' + n, size });
  let r = remotePickToggle([], f('a'));
  assert.deepEqual(r.chosen.map((c) => c.name), ['a']);
  assert.deepEqual(remotePickToggle(r.chosen, f('b')).chosen.map((c) => c.name), ['b'], 'one file unless the page allows several');
  r = remotePickToggle(r.chosen, f('b'), { multiple: true });
  assert.deepEqual(r.chosen.map((c) => c.name), ['a', 'b']);
  assert.deepEqual(remotePickToggle(r.chosen, f('a'), { multiple: true }).chosen.map((c) => c.name), ['b'], 'a second click unpicks');
  assert.match(remotePickToggle([], f('big', REMOTE_PICK_BYTES + 1)).error, /50 MiB/);
  const ten = Array.from({ length: REMOTE_PICK_FILES }, (_, i) => f('x' + i));
  assert.match(remotePickToggle(ten, f('y'), { multiple: true }).error, /最多 10/);
  assert.deepEqual(remotePickToggle([], { name: 'd', path: '/w/d', dir: true }).chosen, [], 'folders open, they are not picked');
});

test('FT61-05: a keyboard-closed tab hands focus right, else left, else none', async () => {
  const { neighbourAfterClose: n } = await import('../../js/browser-model.js');
  assert.equal(n(['a', 'b', 'c'], 'b'), 'c');
  assert.equal(n(['a', 'b', 'c'], 'c'), 'b');
  assert.equal(n(['a', 'b', 'c'], 'a'), 'b');
  assert.equal(n(['a'], 'a'), null);
  assert.equal(n(['a', 'b'], 'gone'), null);
});

test('FT119-01: the toolbar offers recording, then counts only when there is something', async () => {
  const { problemsButton: b } = await import('../../js/browser-model.js');
  assert.equal(b({ recording: false }).mode, 'record');
  assert.equal(b(undefined).label, '记录报错');
  assert.equal(b({ recording: true, errors: 0, failed: 0 }), null);
  assert.deepEqual([b({ recording: true, errors: 2, failed: 1 }).label, b({ recording: true, errors: 2, failed: 1 }).title], ['⚠ 3', '这个网页有 2 个错误、1 个失败的请求；点开查看，可发给 Agent']);
  assert.equal(b({ recording: true, errors: 0, failed: 4 }).title, '这个网页有 4 个失败的请求；点开查看，可发给 Agent');
  assert.equal(b({ recording: true, errors: 1 }, { available: false }), null, 'an old shell: nothing');
});

test('FT119-01: the Agent gets one fenced block with stacks; a page cannot close the fence', async () => {
  const { problemsText } = await import('../../js/browser-model.js');
  const clock = (at) => at.slice(11, 19);
  const text = problemsText([
    { kind: 'console', text: 'Uncaught TypeError: x (app.js:1:2)', stack: 'f@https://a.test/app.js:1:2\n  g@https://a.test/app.js:3:4', at: '2026-11-06T10:00:01.000Z' },
    { kind: 'network', method: 'POST', url: 'https://a.test/save', status: 500, duration: 120, at: '2026-11-06T10:00:02.000Z', frameURL: 'https://sso.test/', body: '{"error":"name 必填"}' },
    { kind: 'network', method: 'GET', url: 'https://cdn.test/x.js', status: 0, error: 'TypeError', at: '2026-11-06T10:00:03.000Z' },
    { kind: 'console', text: '页面打出 ``` 想提前结束', at: '2026-11-06T10:00:04.000Z' },
  ], { url: 'https://a.test/', title: '结算' }, clock);
  assert.equal(text, [
    '网页报错（4 条，结算 https://a.test/）：',
    '````text',
    '[10:00:01] 错误 Uncaught TypeError: x (app.js:1:2)',
    '    f@https://a.test/app.js:1:2',
    '    g@https://a.test/app.js:3:4',
    '[10:00:02] 请求失败 POST https://a.test/save → 500 · 120 ms（框架 https://sso.test/）',
    '    响应：{"error":"name 必填"}',
    '[10:00:03] 请求失败 GET https://cdn.test/x.js → 失败（TypeError）',
    '[10:00:04] 错误 页面打出 ``` 想提前结束',
    '````',
    '',
  ].join('\n'));
});

test('FT51-03: closing a group keeps taken-over tabs and the one being operated; strip ranges', async () => {
  const { closeGroupPlan, closeOthers, closeRight } = await import('../../js/browser-model.js');
  const g = [{ id: 'a' }, { id: 'b', takeover: true }, { id: 'c' }, { id: 'd' }];
  const p = closeGroupPlan(g, 'c');
  assert.deepEqual([p.close, p.kept, p.label], [['a', 'd'], { taken: 1, busy: 1 }, '关闭这 2 个（保留你接管的 1 个，保留正在操作的 1 个）']);
  assert.equal(closeGroupPlan([{ id: 'a' }, { id: 'b' }]).label, '关闭这 2 个');
  assert.deepEqual(closeGroupPlan([{ id: 'b', takeover: true }]).close, []);
  assert.equal(closeGroupPlan([{ id: 'b', takeover: true }]).label, '没有可关的（保留你接管的 1 个）');
  assert.deepEqual([closeOthers(['a', 'b', 'c'], 'b'), closeRight(['a', 'b', 'c'], 'b'), closeRight(['a', 'b', 'c'], 'c'), closeRight(['a'], 'gone')], [['a', 'c'], ['c'], [], []]);
});

// ask-user --point: the help bar says what the pane shows for the control the
// Agent named; a request without point, or a state this page does not know, adds nothing.
test('ask-user --point: the help bar words the outline state', () => {
  assert.match(assistPointText('shown'), /橙色框标出/);
  assert.match(assistPointText('offscreen'), /可见区域之外.*滚动/);
  assert.match(assistPointText('gone'), /不在页面上/);
  for (const none of [undefined, null, '', 'unknown', 'constructor', '__proto__']) assert.equal(assistPointText(none), '', String(none));
});
