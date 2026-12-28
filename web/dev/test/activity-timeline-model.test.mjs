// node --test web/dev/test/ - feat/activity-timeline 纯模型规则。
import test from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import {
  EVENT_TYPES, TYPE_KEYS, timeWindow, cmpEvents, sortEvents, mergeEvents,
  filterEvents, pageOf, buildQuery, resolveTarget, agentOptions, workspaceOptions,
  localDateString, dayWindow, dayStep, historyAllowed, historyStatus, historyNoticeText,
  historyOpenSpec, isLifecycleNoise, noiseSummary, collapseNoise,
} from '../../js/activity-timeline-model.js';

const MODEL_URL = new URL('../../js/activity-timeline-model.js', import.meta.url).href;

const at = (min) => new Date(Date.UTC(2026, 10, 10, 1, 0, 0) + min * 60000).toISOString();
const ev = (id, min, extra = {}) => ({
  id, at: at(min), type: 'tool', ws: 'ws-1', run: 'r1', terminal: 't1',
  agent: '修复登录', text: 'Bash go test', target: { kind: 'session', ws: 'ws-1', run: 'r1', terminal: 't1' },
  ...extra,
});

test('EVENT_TYPES 覆盖九类事件且标签齐全', () => {
  assert.deepEqual([...TYPE_KEYS], ['message', 'tool', 'change', 'git', 'ask', 'effect', 'approval', 'browser', 'notify']);
  for (const [key, label] of EVENT_TYPES) assert.ok(label && typeof label === 'string', `${key} 有中文标签`);
});

test('browser 审计与会话事件共用排序、合并、过滤和查询', () => {
  const browser = ev('browser/host-a/epoch-a/1', 2, {
    type: 'browser', kind: 'tab_limit', hostID: 'host-a', epoch: 'epoch-a', tab: 't1',
    origin: 'https://platform.example', text: '标签达上限，复用最久未用页 t1 https://platform.example',
  });
  const items = mergeEvents([{ items: [browser, ev('tool-1', 1)] }, { items: [browser] }]);
  assert.deepEqual(items.map((e) => e.id), ['tool-1', browser.id]);
  assert.deepEqual(filterEvents(items, { types: ['browser'], run: 'r1', ws: 'ws-1', q: 'platform.example' }), [browser]);
  assert.deepEqual(buildQuery({ types: ['browser'], run: 'r1' }), { type: 'browser', run: 'r1' });
  assert.equal(resolveTarget(browser).terminal, 't1');
});

test('timeWindow 默认 2 小时、今天从本地零点开始', () => {
  const now = new Date(2026, 10, 10, 15, 30, 0); // 本地时间
  const w2 = timeWindow('2h', now);
  assert.equal(new Date(w2.to).getTime(), now.getTime());
  assert.equal(now.getTime() - new Date(w2.from).getTime(), 2 * 3600000);
  const wt = timeWindow('today', now);
  const start = new Date(wt.from);
  assert.equal(start.getHours(), 0);
  assert.equal(start.getMinutes(), 0);
  assert.equal(start.getDate(), 10);
  const wc = timeWindow('custom', now, { from: at(0), to: at(9) });
  assert.equal(wc.from, at(0));
  assert.equal(wc.to, at(9));
  // 带偏移量的 RFC3339 原样透传；datetime-local 转为 ISO RFC3339。
  const wOffset = timeWindow('custom', now, { from: '2026-11-10T09:00:00+08:00', to: '2026-11-10T10:30:00+08:00' });
  assert.equal(wOffset.from, '2026-11-10T09:00:00+08:00');
  assert.equal(wOffset.to, '2026-11-10T10:30:00+08:00');
  const wLocal = timeWindow('custom', now, { from: '2026-11-10T09:30', to: '2026-11-10T11:45' });
  assert.equal(wLocal.from, new Date('2026-11-10T09:30').toISOString());
  assert.equal(wLocal.to, new Date('2026-11-10T11:45').toISOString());
  // 空或非法自定义时间安全回退。
  const wInvalid = timeWindow('custom', now, { from: 'not-a-date', to: 'bad' });
  assert.equal(wInvalid.from, '');
  assert.equal(wInvalid.to, now.toISOString());
});

test('cmpEvents 按时间再按稳定 id 定序', () => {
  const list = [ev('b', 2), ev('a', 1), ev('c', 1), ev('d', 1)];
  const sorted = sortEvents(list).map((x) => x.id);
  assert.deepEqual(sorted, ['a', 'c', 'd', 'b']);
  // 不修改原数组。
  assert.equal(list[0].id, 'b');
  // 同毫秒同 id 视为相等。
  assert.equal(cmpEvents(ev('x', 1), ev('x', 1)), 0);
});

test('mergeEvents 跨页合并并按 id 去重', () => {
  const page1 = { items: [ev('a', 1), ev('b', 2)] };
  const page2 = { items: [ev('b', 2), ev('c', 3)] }; // b 是翻页边界重复
  const got = mergeEvents([page1, page2]).map((x) => x.id);
  assert.deepEqual(got, ['a', 'b', 'c']);
  assert.deepEqual(mergeEvents([]), []);
});

test('mergeEvents 在窗口滑动、同一事件 id 稳定时不重复展示（bughunt7 #8）', () => {
  // 后端修复后 id 由内容指纹决定：新增事件不会让旧事件改号。
  // 第一次加载拿到 e1..e3；新增 e0（更早）后第二次加载，旧的 e1..e3 id 不变。
  const first = { items: [ev('e1', 1), ev('e2', 2), ev('e3', 3)] };
  const second = { items: [ev('e0', 0), ev('e1', 1), ev('e2', 2), ev('e3', 3), ev('e4', 4)] };
  const merged = mergeEvents([first, second]);
  const ids = merged.map((x) => x.id);
  assert.deepEqual(ids, ['e0', 'e1', 'e2', 'e3', 'e4']);
  // 若 id 随窗口改号（旧 bug），这里会出现重复条目。
  assert.equal(new Set(ids).size, ids.length, '稳定 id 下合并结果无重复');
});

test('filterEvents 支持工作区、Agent、类型与关键字组合', () => {
  const items = [
    ev('m1', 1, { type: 'message', text: '修登录流程', run: 'r1' }),
    ev('c1', 2, { type: 'change', text: '/repo/login.go', path: '/repo/login.go', run: 'r1' }),
    ev('t1', 3, { type: 'tool', text: 'open platform', run: 'r2', ws: 'ws-2', agent: '浏览器巡检' }),
  ];
  assert.equal(filterEvents(items, { ws: 'ws-2' }).length, 1);
  assert.equal(filterEvents(items, { run: 'r1' }).length, 2);
  assert.equal(filterEvents(items, { types: new Set(['tool']) }).length, 1);
  assert.equal(filterEvents(items, { types: ['change', 'tool'] }).length, 2);
  // 关键字匹配文本、路径、Agent 名，大小写不敏感。
  assert.equal(filterEvents(items, { q: 'LOGIN' }).length, 1);
  assert.equal(filterEvents(items, { q: '巡检' })[0].id, 't1');
  // 组合条件。
  assert.equal(filterEvents(items, { ws: 'ws-1', types: new Set(['message']) }).length, 1);
  assert.deepEqual(filterEvents(items, { q: '不存在的关键字' }), []);
});

test('pageOf 做本地分页并报告 hasMore', () => {
  const items = [1, 2, 3, 4, 5].map((n) => ev('e' + n, n));
  const first = pageOf(items, 2, 0);
  assert.deepEqual(first.items.map((x) => x.id), ['e1', 'e2']);
  assert.equal(first.hasMore, true);
  const second = pageOf(items, 2, 2);
  assert.deepEqual(second.items.map((x) => x.id), ['e3', 'e4']);
  const last = pageOf(items, 2, 4);
  assert.deepEqual(last.items.map((x) => x.id), ['e5']);
  assert.equal(last.hasMore, false);
  // 非法入参回退默认值，不抛错。
  assert.equal(pageOf(items, 0, -3).items.length, 5);
});

test('buildQuery 只带非空参数，类型逗号连接', () => {
  const q = buildQuery({
    from: 'f', to: 't', ws: 'w', run: 'r', types: ['tool', 'ask'], q: '关键字', limit: 500, cursor: 'cur',
  });
  assert.deepEqual(q, {
    from: 'f', to: 't', ws: 'w', run: 'r', type: 'tool,ask', q: '关键字', limit: '500', cursor: 'cur',
  });
  assert.deepEqual(buildQuery({ types: [] }), {});
});

test('resolveTarget 解析会话与文件落点', () => {
  const session = resolveTarget(ev('s', 1));
  assert.deepEqual(session, { kind: 'session', ws: 'ws-1', run: 'r1', terminal: 't1' });
  const fileEv = ev('f', 1, {
    type: 'change', path: '/repo/x.go',
    target: { kind: 'file', ws: 'ws-9', path: '/repo/x.go', line: 7 },
  });
  const seen = [];
  const file = resolveTarget(fileEv, { contextOf: (ws, p) => { seen.push([ws, p]); return 'ctx-a'; } });
  assert.deepEqual(file, { kind: 'file', ws: 'ws-9', path: '/repo/x.go', line: 7, ctx: 'ctx-a' });
  assert.deepEqual(seen, [['ws-9', '/repo/x.go']]);
  // 解析不到 ctx 时不伪造，交给 UI 提示。
  const noCtx = resolveTarget(fileEv, { contextOf: () => null });
  assert.equal(noCtx.ctx, null);
  assert.equal(noCtx.path, '/repo/x.go');
});

test('agentOptions 与 workspaceOptions 去重并排序', () => {
  const items = [
    ev('1', 1, { run: 'r2', ws: 'ws-b', agent: 'Zeta' }),
    ev('2', 2, { run: 'r1', ws: 'ws-a', agent: 'Alpha' }),
    ev('3', 3, { run: 'r2', ws: 'ws-b', agent: 'Zeta' }), // 同 run 去重
  ];
  assert.deepEqual(agentOptions(items).map((x) => x.run), ['r1', 'r2']);
  assert.deepEqual(workspaceOptions(items).map((x) => x.ws), ['ws-a', 'ws-b']);
  assert.deepEqual(agentOptions([]), []);
});

// feat/notify-outbox: delivery records are a first-class timeline type and
// share the same filtering and query rules.
test('notify 投递记录与其它事件共用过滤与查询', () => {
  const notify = ev('notify/t1-3', 3, {
    type: 'notify', kind: 'sent', agent: '研发群',
    text: '通知外发 · 研发群：Argo · 演示工作区 · 完成登录页 等你回答',
  });
  const items = sortEvents([notify, ev('tool-1', 1)]);
  assert.deepEqual(filterEvents(items, { types: ['notify'] }), [notify]);
  assert.deepEqual(filterEvents(items, { q: '研发群' }), [notify]);
  assert.deepEqual(buildQuery({ types: ['notify'], ws: 'ws-1' }), { type: 'notify', ws: 'ws-1' });
});

test('按天时间窗使用本地自然日，跨月/跨年/非法日期安全', () => {
  const now = new Date(2026, 11, 28, 15, 30, 0);
  assert.equal(localDateString(now), '2026-12-28');
  const w = timeWindow('day', now, { day: '2026-12-20' });
  const from = new Date(w.from), to = new Date(w.to);
  assert.equal(from.getFullYear(), 2026);
  assert.equal(from.getMonth(), 11);
  assert.equal(from.getDate(), 20);
  assert.equal(from.getHours(), 0);
  assert.equal(to.getDate(), 21);
  assert.equal(to.getHours(), 0);
  // 未指定日期默认今天整日；非法日期返回空 from 让面板跳过请求。
  const today = timeWindow('day', now, {});
  assert.equal(new Date(today.from).getDate(), 28);
  assert.equal(new Date(today.to).getDate(), 29);
  assert.equal(dayWindow('2026-02-30', now).from, '');
  assert.deepEqual(dayStep('2026-12-31', 1, now), '2027-01-01');
  assert.deepEqual(dayStep('2026-03-01', -1, now), '2026-02-28');
  assert.deepEqual(dayStep('2026-12-20', 5, now), '2026-12-25');
});

test('按天时间窗在夏令时切换日保持本地零点（23/25 小时）', () => {
  const script = `
    import { dayWindow, dayStep } from ${JSON.stringify(MODEL_URL)};
    const spring = dayWindow('2026-03-08');
    const fall = dayWindow('2026-11-01');
    const step = dayStep('2026-03-07', 1);
    const out = {
      springHours: (Date.parse(spring.to) - Date.parse(spring.from)) / 3600000,
      springStart: new Date(spring.from).getHours(),
      springEnd: new Date(spring.to).getHours(),
      fallHours: (Date.parse(fall.to) - Date.parse(fall.from)) / 3600000,
      fallEnd: new Date(fall.to).getHours(),
      step,
    };
    console.log(JSON.stringify(out));
  `;
  const run = spawnSync(process.execPath, ['--input-type=module', '-e', script], {
    env: { ...process.env, TZ: 'America/New_York' }, encoding: 'utf8',
  });
  assert.equal(run.status, 0, run.stderr);
  const out = JSON.parse(run.stdout.trim());
  assert.equal(out.springHours, 23);
  assert.equal(out.springStart, 0);
  assert.equal(out.springEnd, 0);
  assert.equal(out.fallHours, 25);
  assert.equal(out.fallEnd, 0);
  assert.equal(out.step, '2026-03-08');
});

test('history 查询仅在未限类型或含 message 时显式开启', () => {
  assert.equal(historyAllowed([]), true);
  assert.equal(historyAllowed(['message']), true);
  assert.equal(historyAllowed(['message', 'tool']), true);
  assert.equal(historyAllowed(new Set(['tool'])), false);
  assert.equal(historyAllowed(['browser']), false);
  assert.deepEqual(buildQuery({ history: true }), { history: '1' });
  assert.equal(buildQuery({ history: true, types: ['message'] }).history, '1');
  assert.deepEqual(buildQuery({ history: true, types: ['tool'] }), { type: 'tool' });
  assert.deepEqual(buildQuery({ history: false }), {});
});

test('history 状态与范围说明覆盖未请求、完整、部分与旧版服务端', () => {
  const off = historyStatus(false, { partial: true });
  assert.deepEqual(off, { requested: false, supported: false, partial: false, reason: '', unsupported: false });
  assert.match(historyNoticeText({ enabled: false, status: off }), /实时仅显示每个在列会话最近 100 条提问.*未读取历史会话/);

  const ok = historyStatus(true, { partial: false });
  assert.equal(ok.requested, true);
  assert.equal(ok.supported, true);
  assert.equal(ok.partial, false);
  assert.match(historyNoticeText({ enabled: true, status: ok }), /实时仅显示每个在列会话最近 100 条提问.*已包含历史会话/);

  const partial = historyStatus(true, { partial: true, reason: '部分会话目录不可读' });
  assert.equal(partial.partial, true);
  assert.match(historyNoticeText({ enabled: true, status: partial }), /部分可读 · 部分会话目录不可读/);

  const old = historyStatus(true, undefined);
  assert.equal(old.unsupported, true);
  assert.match(historyNoticeText({ enabled: true, status: old }), /可能不支持「含历史会话」/);
  assert.match(historyNoticeText({ enabled: false, allowed: false }), /当前类型不含「用户消息」/);
  assert.match(historyNoticeText({ loading: true }), /读取中…/);
});

test('resolveTarget 与 historyOpenSpec 解析只读历史目标并明确缺源提示', () => {
  const hist = ev('history/claude/s1', 5, {
    type: 'message', ws: 'ws-a',
    target: { kind: 'history', ws: 'ws-b', engine: 'claude', session: 'sess-1', source: 'opaque-src', offset: 128 },
  });
  assert.deepEqual(resolveTarget(hist), {
    kind: 'history', ws: 'ws-b', engine: 'claude', session: 'sess-1', source: 'opaque-src', offset: 128,
  });
  const spec = historyOpenSpec(hist, resolveTarget(hist));
  assert.deepEqual(spec, {
    ok: true, ws: 'ws-b',
    session: { engine: 'claude', id: 'sess-1', source: 'opaque-src' },
    match: { offset: 128, at: hist.at },
  });
  // 无 offset 时不伪造跳转目标；非法负数忽略。
  const noOffset = ev('h2', 6, { target: { kind: 'history', ws: 'ws-b', engine: 'codex', session: 's2', source: 'src2' } });
  assert.equal(historyOpenSpec(noOffset, resolveTarget(noOffset)).match, null);
  const neg = ev('h3', 7, { target: { kind: 'history', ws: 'ws-b', engine: 'codex', session: 's2', source: 'src2', offset: -1 } });
  assert.equal(resolveTarget(neg).offset, null);
  // 缺 source（旧版服务端数据）与缺会话标识都给出明确原因。
  const noSource = ev('h4', 8, { target: { kind: 'history', ws: 'ws-b', engine: 'claude', session: 's3' } });
  const missing = historyOpenSpec(noSource, resolveTarget(noSource));
  assert.equal(missing.ok, false);
  assert.equal(missing.reason, 'missing-source');
  assert.match(missing.message, /缺少会话来源/);
  const incomplete = historyOpenSpec(noSource, { ws: 'ws-b', engine: '', session: '', source: 'x' });
  assert.equal(incomplete.reason, 'incomplete');
});

test('浏览器连接生命周期噪声折叠只针对 ws=* 且无 run/tab 的 grant/revoke', () => {
  const noiseA = ev('b1', 1, { type: 'browser', ws: '*', run: '', tab: '', kind: 'grant', text: '授权 连接' });
  const noiseB = ev('b2', 2, { type: 'browser', ws: '*', run: '', kind: 'revoke', text: '撤销授权 连接' });
  const realTabGrant = ev('b3', 3, { type: 'browser', ws: '*', tab: 't1', kind: 'grant', text: '授权 t1' });
  const realWsGrant = ev('b4', 4, { type: 'browser', ws: 'ws-1', tab: '', kind: 'grant', text: '授权 ws' });
  const realRunRevoke = ev('b5', 5, { type: 'browser', ws: '*', run: 'r1', kind: 'revoke', text: '撤销 r1' });
  const openTab = ev('b6', 6, { type: 'browser', ws: '*', kind: 'open', tab: 't2', text: '打开 t2' });
  const normal = ev('n1', 7, { type: 'tool', text: '工具' });
  assert.equal(isLifecycleNoise(noiseA), true);
  assert.equal(isLifecycleNoise(noiseB), true);
  for (const evt of [realTabGrant, realWsGrant, realRunRevoke, openTab, normal]) assert.equal(isLifecycleNoise(evt), false);

  const list = [noiseA, noiseB, realTabGrant, realWsGrant, openTab, normal];
  assert.deepEqual(noiseSummary([noiseA, noiseB]), { count: 2, grant: 1, revoke: 1 });
  assert.deepEqual(collapseNoise(list, { searching: true }).map(e => e.event), list);
  const collapsed = collapseNoise(list);
  assert.deepEqual(collapsed.map((e) => e.kind), ['noise', 'event', 'event', 'event', 'event']);
  assert.equal(collapsed[0].key, 'noise:b1');
  assert.deepEqual(collapsed[0].events.map((e) => e.id), ['b1', 'b2']);
  assert.equal(collapsed[0].expanded, false);
  const expanded = collapseNoise(list, { expanded: new Set(['noise:b1']) });
  assert.equal(expanded[0].expanded, true);
  // 非相邻噪声分开成组，事件顺序不变。
  const split = collapseNoise([noiseA, realTabGrant, noiseB]);
  assert.deepEqual(split.map((e) => e.kind), ['noise', 'event', 'noise']);
});
