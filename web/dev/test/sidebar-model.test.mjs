// Workspace → Agent sidebar rows. node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { agentRows, sidebarGroupItem, agentBusy, agentWaiting, agentDisplayStatus, agentDisplayText, unmanagedDisplayStatus, childRunLines, titleParts, matchesAgent, agentRowSig, heldOrder, agentNameTags, tagsByRun, taggedName, rowTitle, selectsOnPress, rowWord, rowAge, rowModel, shortAgo, topicParts, nextRowTick, enterTarget, justStarted } from '../../js/sidebar-model.js';
import { setAskingCounts } from '../../js/agentstate.js';
import { attentionCounts } from '../../js/overview-model.js';

const now = Date.parse('2026-11-01T12:00:00Z');
const iso = (ms) => new Date(now - ms).toISOString();

test('managed summaries win by terminal id; unmanaged CLIs appear once; shells never do', () => {
  const managed = [
    { run: 'r1', terminal: 't1', title: '修复侧栏', profile: 'claude', engine: 'claude', state: 'waiting', stateText: '等你回答', stateStartedAt: iso(3 * 3600e3), attention: 5 },
    { run: 'r2', terminal: 't2', title: 'Lead', profile: 'codex', engine: 'codex', state: 'working', stateStartedAt: iso(60e3) },
  ];
  const terminals = [
    { id: 't1', ws: 'w', alive: true, agent: { run: 'r1' }, title: 'dup', created: iso(9e3) },
    { id: 't2', ws: 'w', alive: true, agent: { run: 'r2' }, title: 'dup2', created: iso(9e3) },
    { id: 't3', ws: 'w', alive: true, title: 'manual claude', created: iso(19 * 3600e3), unmanaged: { engine: 'claude', title: '手动整理的账单服务' } },
    { id: 't4', ws: 'w', alive: true, title: 'bash', created: iso(2 * 24 * 3600e3), unmanaged: undefined },
    { id: 't5', ws: 'other', alive: true, unmanaged: { engine: 'codex' } },
    { id: 't6', ws: 'w', alive: false, unmanaged: { engine: 'codex' } },
  ];
  const rows = agentRows('w', managed, terminals, now);
  assert.deepEqual(rows.map((r) => r.terminalId).sort(), ['t1', 't2', 't3']);
  // Attention first (waiting), then recency; managed rows keep their title.
  assert.equal(rows[0].terminalId, 't1');
  assert.equal(rows[0].titleSource, '修复侧栏');
  const manual = rows.find((r) => r.terminalId === 't3');
  assert.equal(manual.managed, false);
  assert.equal(manual.status, 'unknown');
  assert.equal(manual.stateText, '未托管，状态未知');
  assert.equal(manual.titleSource, '手动整理的账单服务');
});

test('a managed terminal shows before its summary socket arrives', () => {
  const terminals = [{ id: 't9', ws: 'w', alive: true, context: 'root:/p', created: iso(1e3), agent: { run: 'r9', profile: 'claude', engine: 'claude', state: 'done', stateText: '已完成', stateStartedAt: iso(2e3) } }];
  const rows = agentRows('w', [], terminals, now);
  assert.equal(rows.length, 1);
  assert.equal(rows[0].managed, true);
  assert.equal(rows[0].run, 'r9');
  assert.equal(rows[0].status, 'done');
  assert.equal(rows[0].context, 'root:/p');
});

test('search matches the exact title and engine; no relative age column', () => {
  const row = { titleSource: '修复 | 拉取 workspacekit 最新代码', profile: 'claude', engine: 'claude' };
  assert.equal(matchesAgent(row, 'WORKSPACEKIT'), true);
  assert.equal(matchesAgent(row, 'codex'), false);
  assert.equal(matchesAgent(row, ''), true);
  assert.equal('at' in row, false);
});

test('automatic titles split type/topic without a date; manual titles stay one exact topic', () => {
  assert.deepEqual(titleParts('修复 | 账单链路灰度核对'), { type: '修复', topic: '账单链路灰度核对' });
  assert.deepEqual(titleParts('探索 | 新会话 17:42'), { type: '探索', topic: '新会话 17:42' });
  assert.deepEqual(titleParts('我的手动标题'), { type: '', topic: '我的手动标题' });
  // A legacy date is stripped by loomd; a manual title that happens to look
  // like the old form is still shown as one unchanged topic here.
  assert.deepEqual(titleParts('1101 | 修复 | 用户自己的旧标题'), { type: '', topic: '1101 | 修复 | 用户自己的旧标题' });
  const row = agentRows('w', [{ run: 'r', terminal: 't', title: '修复 | 账单链路灰度核对', profile: 'claude', engine: 'claude', state: 'idle' }], [], now)[0];
  assert.equal(row.titleSource, '修复 | 账单链路灰度核对');
});

test('detached task cards do not occupy their leader CLI', () => {
  const a = { run: 'lead', terminal: 't1', state: 'done', stateText: '已完成', stateStartedAt: iso(1e3),
    members: [{ id: 'task:a', status: 'active', task: { id: 'a', state: 'running' } }] };
  assert.equal(agentDisplayStatus(a), 'done');
  assert.equal(agentDisplayText(a), '已完成');
  a.members[0].status = 'waiting';
  assert.equal(agentDisplayStatus(a), 'done');
  assert.equal(agentDisplayText(a), '已完成');
  assert.equal(a.members[0].task.state, 'running');
});

test('live child keeps the owner spinning; ended/queued/waiting states stay honest', () => {
  const base = { run: 'r', terminal: 't', title: '1101 | 修复 | 子任务', profile: 'claude', engine: 'claude', state: 'done', stateText: '已完成', stateStartedAt: iso(60e3) };
  const child = (status, ended = '0001-01-01T00:00:00Z') => ({ id: 'c1', status, ended });
  const active = { ...base, members: [child('active')] };
  assert.equal(agentDisplayStatus(active), 'working');
  assert.equal(agentDisplayText(active), '1 个子 Agent 运行中');
  assert.equal(agentBusy(active), true);
  assert.equal(agentWaiting(active), false);
  const activeRow = agentRows('w', [active], [], now)[0];
  assert.equal(activeRow.status, 'working');
  assert.equal(activeRow.stateText, '1 个子 Agent 运行中');
  assert.equal(activeRow.attention >= 1, true);
  // Ended, done, queued or absent child work does not fake a spinner.
  for (const m of [child('active', iso(1e3)), child('done'), child('complete'), child('pending'), child('stopped')]) {
    const idle = { ...base, members: [m] };
    assert.equal(agentBusy(idle), false);
    assert.equal(agentDisplayStatus(idle), 'done');
  }
  assert.equal(agentBusy({ ...base, members: [] }), false);
  // Waiting-user is explicit and wins over a live child.
  const waitingLead = { ...base, state: 'waiting', stateText: '等你回答', members: [child('active')] };
  assert.equal(agentDisplayStatus(waitingLead), 'waiting');
  assert.equal(agentBusy(waitingLead), false);
  assert.equal(agentWaiting(waitingLead), true);
  const waitingChild = { ...base, members: [child('waiting')] };
  assert.equal(agentDisplayStatus(waitingChild), 'done');
  assert.equal(agentDisplayText(waitingChild), agentDisplayText(base));
  assert.equal(agentRows('w', [waitingChild], [], now)[0].attention, agentRows('w', [base], [], now)[0].attention);
  assert.equal(agentDisplayStatus({ ...base, state: 'error', members: [child('waiting')] }), 'error');
  assert.equal(agentWaiting({ ...base, members: [child('active'), child('waiting')] }), false);
  assert.equal(agentWaiting({ ...base, members: [child('waiting', iso(1e3))] }), false, 'a finished child does not wait');
  const task = (id, round, state) => ({ id: 'task:' + id, status: 'waiting', ended: '0001-01-01T00:00:00Z',
    task: { id, taskID: 'family', round, rounds: 2, latest: 'new', state } });
  const family = [task('old', 1, 'done'), task('new', 2, 'running')];
  assert.equal(agentWaiting({ ...base, members: family }), false, 'task cards do not occupy the lead count');
  assert.equal([{ ...base, members: [...family, child('waiting'), child('waiting')] }].filter(agentWaiting).length, 0,
    'child questions stay with their lead');
  // Workspace aggregation counts the same busy/waiting rows.
  assert.equal([active, { ...base, members: [] }].filter(agentBusy).length, 1);
  assert.equal([waitingChild, waitingLead, { ...base, members: [] }].filter(agentWaiting).length, 1);
  assert.equal(agentDisplayStatus({ ...base, state: 'error', stateText: '出错', members: [child('active')] }), 'error');
});

test('a user-pinned terminal title survives manual metadata refresh', () => {
  const base = { id: 't7', ws: 'w', alive: true, pinned: false, title: 'shell title', created: iso(60e3),
    unmanaged: { engine: 'claude', title: 'worker native title' } };
  assert.equal(agentRows('w', [], [base], now)[0].titleSource, 'worker native title');
  // The user renames it in Argo; the next /api/terminals read is pinned.
  const renamed = { ...base, pinned: true, title: '用户命名：账单排查' };
  assert.equal(agentRows('w', [], [renamed], now)[0].titleSource, '用户命名：账单排查');
  // A refresh with the same contract keeps the user title, not native title.
  assert.equal(agentRows('w', [], [{ ...renamed }], now + 1000)[0].titleSource, '用户命名：账单排查');
  // Pinned with no title still falls back instead of inventing an empty row.
  assert.equal(agentRows('w', [], [{ ...renamed, title: '' }], now)[0].titleSource, 'worker native title');
});

test('an unmanaged CLI shows the same title as its tab, never a second name', () => {
  const bare = { id: 't8', ws: 'w', alive: true, title: 'bash — svc-web', created: iso(60e3), unmanaged: { engine: 'claude' } };
  assert.equal(agentRows('w', [], [bare], now)[0].titleSource, 'bash — svc-web');
  const known = { ...bare, unmanaged: { engine: 'claude', title: '修复 | 原生会话标题' } };
  assert.equal(agentRows('w', [], [known], now)[0].titleSource, '修复 | 原生会话标题');
  const renamed = { ...known, pinned: true, title: '账单排查' };
  assert.equal(agentRows('w', [], [renamed], now)[0].titleSource, '账单排查');
  // Without a native title, a legacy terminal title loses its date on display,
  // while a pinned manual name keeps exactly what the user typed.
  const legacy = { id: 't10', ws: 'w', alive: true, title: '1101 | 修复 | 终端原生标题', created: iso(60e3), unmanaged: { engine: 'claude' } };
  assert.equal(agentRows('w', [], [legacy], now)[0].titleSource, '修复 | 终端原生标题');
  assert.equal(agentRows('w', [], [{ ...legacy, pinned: true, title: '1101 | 修复 | 用户原名' }], now)[0].titleSource, '1101 | 修复 | 用户原名');
  // Clearing the rename returns to the native title, exactly like the tab.
  assert.equal(agentRows('w', [], [{ ...renamed, title: 'bash — svc-web', pinned: false }], now)[0].titleSource, '修复 | 原生会话标题');
});

test('opening or viewing an Agent never reorders the sidebar (OR-006)', () => {
  // Real-time-relative stamps: the done-unread attention window is measured
  // against Date.now() inside the state model.
  const liveNow = Date.now();
  const ago = (ms) => new Date(liveNow - ms).toISOString();
  const summary = (run, terminal, state, unread, createdAge, updatedAge = createdAge) => ({
    run, terminal, title: run, profile: 'claude', engine: 'claude', state,
    stateText: state === 'done' ? '已完成' : '运行中',
    created: ago(createdAge), updated: ago(updatedAge), stateStartedAt: ago(createdAge), unread,
  });
  let managed = [
    summary('A', 'tA', 'done', true, 4e3),   // oldest, completed and unseen
    summary('B', 'tB', 'done', true, 3e3),
    summary('D', 'tD', 'done', true, 2e3),
    summary('C', 'tC', 'working', false, 1e3),
  ];
  const order = (rows) => rows.map((r) => r.run).join('');
  // The manifest creation time orders rows even before the terminal listing
  // has arrived. It never falls back to `updated`.
  assert.equal(order(agentRows('w', managed, [], liveNow)), 'ABDC');
  // The terminal listing arrives, with creation times that do not match the
  // manifest's (ptyd keeps its own). Rows must not move.
  const terminals = [
    { id: 'tA', ws: 'w', alive: true, created: ago(900), agent: { run: 'A' } },
    { id: 'tB', ws: 'w', alive: true, created: ago(800), agent: { run: 'B' } },
    { id: 'tD', ws: 'w', alive: true, created: ago(700), agent: { run: 'D' } },
    { id: 'tC', ws: 'w', alive: true, created: ago(600), agent: { run: 'C' } },
  ];
  assert.equal(order(agentRows('w', managed, terminals, liveNow)), 'ABDC');
  // Focusing A marks it seen and the next summary read moves `updated`; the
  // row must stay in place.
  managed[0] = { ...managed[0], unread: false, updated: ago(10) };
  assert.equal(order(agentRows('w', managed, terminals, liveNow)), 'ABDC');
  // A summary without a creation time (an unreadable run) has no stable order
  // key: rows stay title-ordered instead of drifting with `updated`.
  const noCreated = managed.map((a) => { const { created, ...rest } = a; return rest; });
  const titled = noCreated.map((a, i) => ({ ...a, updated: ago([1e3, 4e3, 3e3, 2e3][i]) }));
  assert.equal(order(agentRows('w', titled, [], liveNow)), 'ABCD');
  titled[0] = { ...titled[0], updated: ago(0) }; // clicked / refreshed again
  assert.equal(order(agentRows('w', titled, [], liveNow)), 'ABCD');
  // U172: no state pins a row. A waiting Agent and an erroring one stay at
  // their creation place; a newly created Agent goes to the end.
  managed[2] = { ...managed[2], state: 'waiting', stateText: '等你回答', stateStartedAt: ago(5) };
  managed[1] = { ...managed[1], state: 'error', stateText: '出错', stateStartedAt: ago(5) };
  assert.equal(order(agentRows('w', managed, terminals, liveNow)), 'ABDC');
  managed.push(summary('E', 'tE', 'waiting', false, 10));
  terminals.push({ id: 'tE', ws: 'w', alive: true, created: ago(10), agent: { run: 'E' } });
  assert.equal(order(agentRows('w', managed, terminals, liveNow)), 'ABDCE');
});

test('row word: state text and suspected stuck only (OR-023, EX1-01)', () => {
  const t0 = Date.parse('2026-11-06T00:00:00Z');
  const at = (ms) => new Date(t0 - ms).toISOString();
  const row = (state, extra = {}, rowExtra = {}) => {
    const [r] = agentRows('w', [{ run: 'r', terminal: 't', title: 'x', state, stateText: { waiting: '等你回答', error: '额度用尽', working: '运行中', done: '已完成' }[state], ...extra }], [], t0);
    return { ...r, ...rowExtra };
  };
  const cases = [
    ['waiting', row('waiting', { stateStartedAt: at(5e3) }), { text: '等你回答', tone: 'waiting' }],
    ['error', row('error', { stateStartedAt: at(5e3) }), { text: '额度用尽', tone: 'error' }],
    // How long a row has been running or idle is the time column (rowAge), never a word.
    ['working < 1 min', row('working', { stateStartedAt: at(59e3) }), null],
    ['working 12 min', row('working', { stateStartedAt: at(12 * 60e3 + 30e3) }), null],
    ['working 65 min', row('working', { stateStartedAt: at(65 * 60e3) }), null],
    ['stuck flag', row('working', { stateStartedAt: at(30 * 60e3), stuck: { suspected: true, reason: 'tool', since: at(20 * 60e3) } }), { text: '疑似卡住 20 分', tone: 'stuck' }],
    ['open call past 10 min', row('working', { stateStartedAt: at(30 * 60e3), busy: { tool: 'Bash', since: at(11 * 60e3) } }), { text: '疑似卡住 11 分', tone: 'stuck' }],
    ['declared 30 min wait at 20 min is not stuck (wait_aware)', row('working', { stateStartedAt: at(25 * 60e3), busy: { tool: 'Bash', since: at(20 * 60e3), expect: 1800 } }), null],
    ['untimed hand-off is never stuck', row('working', { stateStartedAt: at(30 * 60e3), busy: { tool: 'Task', since: at(25 * 60e3), untimed: true } }), null],
    ['done 23 h', row('done', { stateStartedAt: at(23 * 3600e3) }), null],
    ['done 4 days', row('done', { stateStartedAt: at(4 * 86400e3 + 5e3) }), null],
    ['unmanaged', { managed: false, status: 'working', agent: null }, null],
  ];
  for (const [name, r, want] of cases) assert.deepEqual(rowWord(r, t0), want, name);
  // A hand-started CLI's row says it too, from its terminal's unmanaged block
  // (loomd reports a loop there, never a silent or long-open call).
  const manual = (state, unmanaged) => agentRows('w', [], [{ id: 't', ws: 'w', alive: true, created: at(0), unmanaged: { engine: 'codex', state, ...unmanaged } }], t0)[0];
  const loop = { suspected: true, reason: 'loop', since: at(7 * 60e3), action: '跑测试 ./x', failures: 6 };
  assert.deepEqual(rowWord(manual('working', { stuck: loop }), t0), { text: '疑似卡住 7 分', tone: 'stuck' }, 'unmanaged loop');
  assert.equal(rowWord(manual('working', {}), t0), null, 'unmanaged, no loop');
  assert.equal(rowWord(manual('done', { stuck: loop }), t0), null, 'a finished turn is not looping');
  // A busy child keeps a finished lead's row working; the lead's own done time is not a running time.
  assert.equal(rowWord(row('done', { stateStartedAt: at(30 * 60e3), members: [{ id: 'c', status: 'active', ended: '0001-01-01T00:00:00Z' }] }), t0), null);
});

// The right-hand time column is Orca's formatShortTimeAgo: 「now」 under a
// minute, then minutes, hours and days, each floored.
test('shortAgo: 刚刚 / Nm / Nh / Nd at their boundaries', () => {
  const M = 60e3, H = 60 * M, D = 24 * H;
  for (const [ms, want] of [[-5e3, '刚刚'], [0, '刚刚'], [59e3, '刚刚'], [M, '1m'], [59 * M + 59e3, '59m'], [H, '1h'], [23 * H + 59 * M, '23h'], [D, '1d'], [9 * D + 5 * H, '9d'], [NaN, '刚刚']]) assert.equal(shortAgo(ms), want, String(ms));
});

test('rowAge: a managed row counts from its state, a hand-started one from its last signal; none without a time', () => {
  const t0 = Date.parse('2026-11-06T00:00:00Z');
  const iso = (ms) => new Date(t0 - ms).toISOString();
  const D = 86400e3, H = 3600e3, M = 60e3;
  const managed = (extra) => agentRows('w', [{ run: 'r', terminal: 't', title: 'x', state: 'done', created: iso(20 * D), ...extra }], [], t0)[0];
  assert.equal(rowAge(managed({ stateStartedAt: iso(9 * D) }), t0), '9d', 'the state start wins over the run creation');
  assert.equal(rowAge(managed({}), t0), '20d', 'no state start: the run was created then');
  assert.equal(rowAge(managed({ stateStartedAt: iso(20 * H) }), t0), '20h');
  const hand = (u) => agentRows('w', [], [{ id: 't1', ws: 'w', alive: true, created: iso(30 * D), unmanaged: { engine: 'claude', ...u } }], t0)[0];
  assert.equal(rowAge(hand({ stateAt: iso(7 * D) }), t0), '7d', 'last terminal signal');
  assert.equal(rowAge(hand({}), t0), '30d', 'no signal yet: the terminal was started then');
  assert.equal(rowAge(hand({ stateAt: '0001-01-01T00:00:00Z' }), t0), '30d', 'a zero time is no signal');
  assert.equal(rowAge({ at: '' }, t0), '');
  assert.equal(rowAge({ at: '0001-01-01T00:00:00Z' }, t0), '');
  assert.equal(rowAge(null, t0), '');
  assert.equal(rowAge(managed({ stateStartedAt: iso(30 * M) }), t0), '30m');
});

test('rowModel: only a running row names its model, from the usage of a managed or hand-started CLI', () => {
  const t0 = Date.parse('2026-11-06T00:00:00Z');
  const [run] = agentRows('w', [{ run: 'r', terminal: 't', title: 'x', state: 'working', usage: { model: 'gpt-6.1-sol' } }], [], t0);
  assert.equal(run.status, 'working');
  assert.equal(rowModel(run), 'gpt-6.1-sol');
  const [done] = agentRows('w', [{ run: 'r', terminal: 't', title: 'x', state: 'done', usage: { model: 'gpt-6.1-sol' } }], [], t0);
  assert.equal(rowModel(done), '', 'a finished row names none');
  const [bare] = agentRows('w', [{ run: 'r', terminal: 't', title: 'x', state: 'working' }], [], t0);
  assert.equal(rowModel(bare), '', 'no usage reported, nothing invented');
  const [hand] = agentRows('w', [], [{ id: 't1', ws: 'w', alive: true, created: new Date(t0).toISOString(), unmanaged: { engine: 'codex', state: 'working', usage: { model: 'claude-opus-4-1' } } }], t0);
  assert.equal(rowModel(hand), 'claude-opus-4-1');
  assert.equal(rowModel(null), '');
});

test('topicParts: the summary after the first 「 - 」 is its own part; the text stays whole', () => {
  assert.deepEqual(topicParts('完成 argo 项目 - 已改好 - 并通过'), { lead: '完成 argo 项目', tail: ' - 已改好 - 并通过' });
  assert.deepEqual(topicParts('没有摘要'), { lead: '没有摘要', tail: '' });
  assert.deepEqual(topicParts('- 开头不是分隔'), { lead: '- 开头不是分隔', tail: '' });
  assert.deepEqual(topicParts('a-b 连字符不拆'), { lead: 'a-b 连字符不拆', tail: '' });
  assert.deepEqual(topicParts(''), { lead: '', tail: '' });
  assert.deepEqual(topicParts(undefined), { lead: '', tail: '' });
  for (const t of ['完成 - 摘要', 'x']) { const { lead, tail } = topicParts(t); assert.equal(lead + tail, t); }
});

test('next row tick: the time column\'s next change, StuckAfter crossing; none without a time', () => {
  const t0 = Date.parse('2026-11-06T00:00:00Z');
  const at = (ms) => new Date(t0 - ms).toISOString();
  const rows = (list) => agentRows('w', list.map((x, i) => ({ run: 'r' + i, terminal: 't' + i, title: 'x', ...x })), [], t0);
  const M = 60e3, H = 60 * M, D = 24 * H;
  assert.equal(nextRowTick(rows([{ state: 'working', stateStartedAt: at(90e3) }]), t0), t0 + 30e3, 'under an hour: the next minute');
  assert.equal(nextRowTick(rows([{ state: 'working', stateStartedAt: at(9.5 * M), busy: { tool: 'Bash', since: at(9 * M + 50e3) } }]), t0), t0 + 10e3, 'the stuck threshold is sooner than the next minute');
  // A declared 30 min wait: the stuck word comes at 31 min, not at 10 (the minute tick is sooner).
  assert.equal(nextRowTick(rows([{ state: 'working', stateStartedAt: at(30.5 * M), busy: { tool: 'Bash', since: at(30 * M + 50e3), expect: 1800 } }]), t0), t0 + 10e3);
  assert.equal(nextRowTick(rows([{ state: 'done', stateStartedAt: at(2.5 * H) }]), t0), t0 + 0.5 * H, 'under a day: the next hour');
  assert.equal(nextRowTick(rows([{ state: 'done', stateStartedAt: at(D + 1000) }]), t0), t0 + D - 1000, 'from a day on: the next day');
  assert.equal(nextRowTick(rows([{ state: 'waiting', stateStartedAt: at(5e3) }]), t0), t0 + 55e3, 'a waiting row has a time column too');
  assert.equal(nextRowTick(rows([{ state: 'done', stateStartedAt: at(2 * H) }, { state: 'done', stateStartedAt: at(5 * M + 20e3) }]), t0), t0 + 40e3, 'the earliest of the rows');
  assert.equal(nextRowTick(rows([{ state: 'done', stateStartedAt: '0001-01-01T00:00:00Z', created: '0001-01-01T00:00:00Z' }]), t0), null, 'no time, nothing to wait for');
  assert.equal(nextRowTick([], t0), null);
});

test('ST-10: Enter in the filter opens the matching Agent unless a workspace name matched', () => {
  const ws = (nameHit = false) => ({ kind: 'ws', nameHit });
  const agent = { kind: 'agent' }, project = { kind: '' };
  assert.equal(enterTarget([project, ws(), agent, agent]), 2, 'agent title matched: first agent, not its workspace');
  assert.equal(enterTarget([project, ws(true), agent]), 1, 'workspace name matched: the workspace');
  assert.equal(enterTarget([project, ws(), ws(true), agent]), 2, 'the matching workspace, not the first one');
  assert.equal(enterTarget([project, ws()]), 1, 'only a workspace row');
  assert.equal(enterTarget([project]), 0);
  assert.equal(enterTarget([]), -1);
});

test('managed and unmanaged rows share one creation timeline', () => {
  const liveNow = Date.now();
  const ago = (ms) => new Date(liveNow - ms).toISOString();
  const managed = [
    { run: 'A', terminal: 'tA', title: 'A', state: 'done', created: ago(5e3), updated: ago(10) },
    { run: 'B', terminal: 'tB', title: 'B', state: 'done', created: ago(1e3), updated: ago(10) },
  ];
  const terminals = [
    { id: 'tA', ws: 'w', alive: true, created: ago(1), agent: { run: 'A' } },
    { id: 'tB', ws: 'w', alive: true, created: ago(1), agent: { run: 'B' } },
    { id: 'tU', ws: 'w', alive: true, title: 'bash — 手工会话', created: ago(3e3), unmanaged: { engine: 'claude' } },
  ];
  // A (manifest 5s) → unmanaged terminal (3s) → B (manifest 1s). The managed
  // rows use their manifest time, not the terminal's own created time.
  assert.deepEqual(agentRows('w', managed, terminals, liveNow).map((r) => r.managed ? r.run : r.terminalId), ['A', 'tU', 'B']);
});

// ST-09: an Agent row's stamp holds only what its handlers capture. A summary
// refresh that changes nothing the row shows (updated, usage, activity) must
// leave the stamp equal, or patchChildren replaces the row under the pointer.
test('agent row stamp ignores summary fields the row does not capture', () => {
  const a = { run: 'r1', terminal: 't1', title: 'T', profile: 'claude', state: 'working', stateStartedAt: iso(60e3), created: iso(9e5), updated: iso(5e3), usage: { in: 1 } };
  const [before] = agentRows('w', [a], [], now);
  const [after] = agentRows('w', [{ ...a, updated: iso(1e3), usage: { in: 2 }, activity: '读文件' }], [], now);
  assert.equal(JSON.stringify(agentRowSig('w', after)), JSON.stringify(agentRowSig('w', before)));
  // An Agent that never did anything has no stateStartedAt: its shown time is
  // its creation, not the moving `updated`.
  const idle = { ...a, state: 'done', stateStartedAt: '0001-01-01T00:00:00Z' };
  const [i1] = agentRows('w', [idle], [], now);
  const [i2] = agentRows('w', [{ ...idle, updated: iso(1) }], [], now);
  assert.equal(i1.at, a.created);
  assert.equal(i2.at, i1.at);
  // What a handler does use still changes it.
  const [moved] = agentRows('w', [{ ...a, context: 'root:/other' }], [], now);
  assert.notEqual(JSON.stringify(agentRowSig('w', moved)), JSON.stringify(agentRowSig('w', before)));
  assert.notEqual(JSON.stringify(agentRowSig('w2', before)), JSON.stringify(agentRowSig('w', before)));
});

// ST-02: while the pointer is over the sidebar the held order wins.
test('held order: rows keep creation order; new rows append; gone rows drop', () => {
  const mk = (run, state, ago, since = ago) => ({ run, terminal: 't' + run, title: run, state, stateStartedAt: iso(since), created: iso(ago) });
  const first = agentRows('w', [mk('a', 'done', 3e3), mk('b', 'done', 2e3), mk('c', 'done', 1e3)], [], now);
  const held = first.map((r) => r.terminalId);
  assert.deepEqual(held, ['ta', 'tb', 'tc']);
  // a turns waiting: it stays at its creation place (U172) …
  const live = agentRows('w', [mk('a', 'waiting', 3e3, 100), mk('b', 'done', 2e3), mk('c', 'done', 1e3), mk('d', 'done', 10)], [], now);
  assert.deepEqual(live.map((r) => r.terminalId), ['ta', 'tb', 'tc', 'td']);
  // … and the held order keeps known rows, appends the new row d.
  assert.deepEqual(heldOrder(live, held).map((r) => r.terminalId), ['ta', 'tb', 'tc', 'td']);
  assert.equal(heldOrder(live, held).find((r) => r.terminalId === 'ta').status, 'waiting', 'state still updates in place');
  assert.deepEqual(heldOrder(live.filter((r) => r.terminalId !== 'tb'), held).map((r) => r.terminalId), ['ta', 'tc', 'td']);
  assert.equal(heldOrder(live, null), live, 'no hold: live order');
});

test('ST-20: only an Agent started just now reopens a collapsed workspace', () => {
  const t0 = Date.parse('2026-11-06T00:00:00Z');
  const it = (id, ago) => ({ terminalId: id, createdAt: new Date(t0 - ago).toISOString() });
  const seen = new Set(['a']);
  assert.equal(justStarted(seen, [it('a', 5e3), it('b', 10e3)], t0), true, 'new and fresh');
  assert.equal(justStarted(seen, [it('a', 5e3), it('b', 3 * 60e3)], t0), false, 'new to this page but started minutes ago');
  assert.equal(justStarted(seen, [it('a', 5e3)], t0), false, 'nothing new');
  assert.equal(justStarted(undefined, [it('b', 1e3)], t0), false, 'first look at the workspace (page load)');
  assert.equal(justStarted(seen, [{ terminalId: 'c', createdAt: '' }], t0), false, 'no creation time');
});

test('FT34-04: a handed row says where its work went; a question or an error still shows', () => {
  const now = Date.now();
  const to = { run: 'f', name: 'Codex' };
  const row = (state) => agentRows('w', [{ run: 'r', terminal: 't', profile: 'claude', engine: 'claude', state, handedTo: to }], [], now)[0];
  assert.equal(row('done').stateText, '已交接给 Codex');
  assert.equal(row('done').handed, true);
  for (const state of ['waiting', 'error']) assert.notEqual(row(state).stateText, '已交接给 Codex', state);
  assert.equal(agentRows('w', [{ run: 'r', terminal: 't', state: 'done' }], [], now)[0].handed, false);
});

test('FT79-01: a completed question reads and counts like waiting without changing done state', () => {
  const at = (m) => new Date(Date.UTC(2026, 10, 6, 8, m)).toISOString();
  const rows = agentRows('w', [
    { run: 'old', terminal: 't1', created: at(0), state: 'done', stateStartedAt: at(1) },
    { run: 'asks', terminal: 't2', created: at(2), state: 'done', unread: true, stateStartedAt: at(3), endsAsking: '要 push 吗？' },
    { run: 'new', terminal: 't3', created: at(4), state: 'working', stateStartedAt: at(5) },
  ], []);
  assert.deepEqual(rows.map((r) => r.run), ['old', 'asks', 'new']);
  assert.equal(rows[1].stateText, '已完成 · 在问你');
  const card = rows[1].agent;
  const counts = (a) => ({ overview: attentionCounts([a]).waiting, sidebar: [a].filter(agentWaiting).length });
  assert.deepEqual(counts(card), { overview: 1, sidebar: 1 });
  assert.equal(card.state, 'done');
  assert.equal(agentDisplayStatus(card), 'done');
  assert.deepEqual(counts({ ...card, unread: false }), { overview: 0, sidebar: 0 });
  for (const state of ['done', 'error', 'working']) {
    assert.deepEqual(counts({ ...card, state, endsAsking: undefined }), { overview: 0, sidebar: 0 }, state);
  }
  assert.deepEqual(counts({ ...card, state: 'waiting', endsAsking: undefined }), { overview: 1, sidebar: 1 });
  setAskingCounts(false);
  try {
    assert.deepEqual(counts(card), { overview: 0, sidebar: 0 });
    assert.deepEqual(counts({ ...card, state: 'waiting', endsAsking: undefined }), { overview: 1, sidebar: 1 });
  } finally { setAskingCounts(true); }
});

// FT137-02: one name per Agent everywhere. The sidebar's suffix, keyed by
// run, is what the multi-send menu, its results and the answer title show.
test('tagsByRun / taggedName: the sidebar row and every other place read the same name', () => {
  const card = (run, terminal, profile, context, created) => ({ run, terminal, title: 'fix-card', profile, context, created, state: 'done' });
  const cards = [
    card('r1', 't1', 'Codex', 'root:/w/a/fix-card', '2026-11-06T07:41:00Z'),
    card('r2', 't2', 'Claude Code', 'root:/w/a/fix-card', '2026-11-06T07:41:00Z'),
    card('r3', 't3', 'Claude Code', 'root:/w/a/fix-card', '2026-11-06T07:52:00Z'),
    { run: 'r4', terminal: 't4', title: 'other', profile: 'Codex', created: '2026-11-06T07:41:00Z' },
  ];
  const rows = agentRows('w', cards, []);
  const clock = (iso) => iso.slice(11, 16);
  const tags = agentNameTags('w', rows, { clock });
  const byRun = tagsByRun(rows, tags);
  const sidebar = Object.fromEntries(rows.map((r) => [r.run, taggedName(rowTitle(r), tags.get(r.terminalId))]));
  const elsewhere = Object.fromEntries(cards.map((a) => [a.run, taggedName(a.title, byRun.get(a.run))]));
  assert.deepEqual(elsewhere, sidebar);
  assert.deepEqual(elsewhere, { r1: 'fix-card · Codex · 07:41', r2: 'fix-card · Claude Code · 07:41', r3: 'fix-card · Claude Code · 07:52', r4: 'other' });
  assert.equal(byRun.has('r4'), false);
});

// U12: the name tag of a hand-started CLI (no run) is read by its terminal key,
// so the multi-send menu and the quote menu name it as the sidebar row does.
test('tagsByRun keys a hand-started CLI by terminal:<id>', () => {
  const cards = [{ run: 'r1', terminal: 't1', title: 'fix-card', profile: 'Codex', context: 'root:/w/a', created: '2026-11-06T07:41:00Z', state: 'done' }];
  const terminals = [{ id: 't2', ws: 'w', alive: true, title: 'fix-card', context: 'root:/w/a', created: '2026-11-06T07:52:00Z', unmanaged: { engine: 'codex', name: 'Codex', title: 'fix-card' } }];
  const rows = agentRows('w', cards, terminals);
  const tags = agentNameTags('w', rows, { clock: (iso) => iso.slice(11, 16) });
  const byRun = tagsByRun(rows, tags);
  assert.equal(byRun.get('r1'), '07:41'); // same title, CLI and place: only the start time tells them apart
  assert.equal(byRun.get('terminal:t2'), '07:52');
  assert.equal(byRun.has(''), false);
});

// FT70-04: how many children run and the longest of them, from members'
// started; the tooltip lists each one. Ended, queued and task members do not
// count.
test('the row says how many children run and for how long', () => {
  const at = (min) => new Date(now - min * 60e3).toISOString();
  const zero = '0001-01-01T00:00:00Z';
  const a = { run: 'r', terminal: 't', state: 'done', stateText: '已完成', stateStartedAt: at(30), members: [
    { id: 'c2', name: '查日志', status: 'active', started: at(3), ended: zero },
    { id: 'c1', name: '查缓存', status: 'active', started: at(18), ended: zero },
    { id: 'c3', name: '已结束', status: 'active', started: at(40), ended: at(1) },
    { id: 'c4', name: '排队', status: 'pending', started: at(50), ended: zero },
    { id: 'task:x', status: 'active', task: { id: 'x' }, started: at(60), ended: zero },
  ] };
  assert.equal(agentDisplayText(a, now), '2 个子 Agent 运行中 · 最久 18 分钟');
  assert.deepEqual(childRunLines(a, now), ['查缓存 · 已 18 分钟', '查日志 · 已 3 分钟']);
  assert.equal(agentRows('w', [a], [], now)[0].stateText, '2 个子 Agent 运行中 · 最久 18 分钟');
  a.members[1].started = at(65);
  assert.equal(agentDisplayText(a, now), '2 个子 Agent 运行中 · 最久 1 小时 5 分钟');
  // The lead's own state still wins while it works or waits.
  assert.equal(agentDisplayText({ ...a, state: 'working', stateText: '读 index.cc' }, now), '读 index.cc');
  assert.deepEqual(childRunLines({ ...a, members: [] }, now), []);
});

test('selectsOnPress (N7): only a plain primary press of a mouse or pen', () => {
  const plain = { button: 0, pointerType: 'mouse', ctrlKey: false, metaKey: false, shiftKey: false, altKey: false };
  for (const [change, want] of [[{}, true], [{ pointerType: 'pen' }, true], [{ pointerType: 'touch' }, false], [{ button: 2 }, false], [{ button: 1 }, false],
    [{ ctrlKey: true }, false], [{ metaKey: true }, false], [{ shiftKey: true }, false], [{ altKey: true }, false]]) {
    assert.equal(selectsOnPress({ ...plain, ...change }), want, JSON.stringify(change));
  }
});

test('sidebarGroupItem omits volatile telemetry while keeping sidebar-rendered agent fields', () => {
  const base = {
    run: 'r1', terminal: 't1', title: '修复缓存', profile: 'claude', engine: 'claude',
    state: 'working', stateText: '运行中', stateStartedAt: iso(60e3), created: iso(120e3),
    updated: iso(10e3), activity: '读 fileA.js', usage: { model: 'claude-sonnet-4-6', in: 100, out: 50 },
    busy: { tool: 'Read', since: iso(5e3) }, patrol: { active: true }, reply: 'draft',
    overlaps: ['x'], checkout: { branch: 'main' }, lastCheck: iso(1e3),
  };
  const keyOf = (agent) => JSON.stringify(sidebarGroupItem(agentRows('w', [agent], [], now)[0]));
  const before = keyOf(base);
  const volatileChanged = keyOf({
    ...base,
    updated: iso(1e3), activity: '写 fileB.js', usage: { model: 'claude-sonnet-4-6', in: 9999, out: 4321 },
    busy: { tool: 'Bash', since: iso(2e3) }, patrol: { active: false }, reply: 'newer',
    overlaps: ['y', 'z'], checkout: { branch: 'feat' }, lastCheck: iso(0),
  });
  assert.equal(volatileChanged, before, 'volatile telemetry must not change sidebarGroupItem');

  // Rendered/cache-relevant fields must invalidate the projected key.
  assert.notEqual(keyOf({ ...base, title: '新标题' }), before, 'title');
  assert.notEqual(keyOf({ ...base, leader: true }), before, 'leader');
  assert.notEqual(keyOf({ ...base, said: { text: '正在跑测试', at: iso(1e3) } }), before, 'said while working');
  assert.notEqual(keyOf({ ...base, risky: [{ kind: 'destructive', what: 'rm', text: 'rm -rf' }] }), before, 'risky');
  const risky3 = keyOf({ ...base, risky: [{ text: '1' }, { text: '2' }, { text: '3' }] });
  const risky4 = keyOf({ ...base, risky: [{ text: '1' }, { text: '2' }, { text: '3' }, { text: '4' }] });
  assert.equal(risky4, risky3, 'risky projects only the first 3 entries');

  // Fork + earlyEnd, interrupted, backgroundNames (done + bg > 0), endsAsking (only when asking), quota on error.
  const ended = { ...base, state: 'done', stateText: '已完成', earlyEnd: { seconds: 2 } };
  assert.notEqual(keyOf({ ...ended, fork: true }), keyOf(ended), 'fork flag for earlyEnd');
  assert.notEqual(keyOf({ ...ended, interrupted: true }), keyOf(ended), 'interrupted flag');
  const bgDone = { ...ended, backgroundCommands: 1, backgroundNames: ['npm run dev'] };
  assert.notEqual(keyOf({ ...bgDone, backgroundNames: ['vite'] }), keyOf(bgDone), 'backgroundNames when done with bg > 0');
  assert.equal(keyOf({ ...base, backgroundCommands: 1, backgroundNames: ['a'] }), keyOf({ ...base, backgroundCommands: 1, backgroundNames: ['b'] }), 'backgroundNames ignored while working');
  const askDone = { ...ended, unread: true, endsAsking: '要继续吗？' };
  assert.notEqual(keyOf({ ...askDone, endsAsking: '要提交吗？' }), keyOf(askDone), 'endsAsking when asking');
  assert.equal(keyOf({ ...ended, unread: false, endsAsking: 'a' }), keyOf({ ...ended, unread: false, endsAsking: 'b' }), 'endsAsking ignored when not asking');
  const errQuota = { ...base, state: 'error', stateText: '额度用尽', quota: true, quotaResetsAt: '2026-11-01T15:00:00Z', resetsClock: '15:00' };
  assert.notEqual(keyOf({ ...errQuota, resetsClock: '16:00' }), keyOf(errQuota), 'quota reset clock on error');
  assert.notEqual(keyOf({ ...base, plan: { items: [{ text: 'step1', status: 'in_progress' }], done: 0, total: 2 } }), before, 'plan');
  assert.notEqual(keyOf({ ...base, continue: { plan: { status: 'stopped', reason: 'limit' } } }), before, 'continue.plan');
});

test('released/exited managed cards yield to live unmanaged CLIs in agentRows while active cards and idle released shells stay', () => {
  const liveUnmanaged = {
    id: 't-rel', ws: 'w', alive: true, title: 'manual claude', created: iso(60e3),
    unmanaged: { engine: 'claude', name: 'Claude Code', state: 'working', stateText: '运行中', title: '手启会话' },
  };
  const idleShell = { id: 't-idle', ws: 'w', alive: true, title: 'sh', created: iso(120e3) };
  const activeTerm = {
    id: 't-act', ws: 'w', alive: true, title: 'active', created: iso(180e3),
    unmanaged: { engine: 'codex', state: 'working' },
  };
  for (const releasedMarker of [{ released: true }, { endReason: 'exit' }, { exitCode: 0 }]) {
    const managed = [
      { run: 'r-rel', terminal: 't-rel', title: '旧托管会话', state: 'done', stateText: '已完成', created: iso(200e3), ...releasedMarker },
      { run: 'r-idle', terminal: 't-idle', title: '空闲释放壳', state: 'done', stateText: '已完成', created: iso(190e3), ...releasedMarker },
      { run: 'r-act', terminal: 't-act', title: '活跃托管会话', state: 'working', stateText: '运行中', created: iso(180e3) },
    ];
    const rows = agentRows('w', managed, [liveUnmanaged, idleShell, activeTerm], now);
    assert.equal(rows.length, 3);
    const relRow = rows.find((r) => r.terminalId === 't-rel');
    assert.equal(relRow.managed, false, `yields for ${JSON.stringify(releasedMarker)}`);
    assert.equal(relRow.run, '');
    assert.equal(relRow.titleSource, '手启会话');
    assert.equal(relRow.status, 'working');

    const idleRow = rows.find((r) => r.terminalId === 't-idle');
    assert.equal(idleRow.managed, true, 'idle released shell keeps managed card');
    assert.equal(idleRow.run, 'r-idle');

    const actRow = rows.find((r) => r.terminalId === 't-act');
    assert.equal(actRow.managed, true, 'active managed card still wins');
    assert.equal(actRow.run, 'r-act');
  }
});

test('unmanagedDisplayStatus preserves done without stateAt and unknown, and promotes active subagents/workflows', () => {
  const zero = '0001-01-01T00:00:00Z';
  assert.equal(unmanagedDisplayStatus(null), null);
  assert.equal(unmanagedDisplayStatus({}), null);
  assert.equal(unmanagedDisplayStatus({ engine: 'claude', state: 'done' }), 'done');
  assert.equal(unmanagedDisplayStatus({ engine: 'claude', state: 'done', stateAt: zero }), 'done');
  assert.equal(unmanagedDisplayStatus({ engine: 'claude' }), 'unknown');
  assert.equal(unmanagedDisplayStatus({ engine: 'claude', state: 'unknown' }), 'unknown');
  assert.equal(unmanagedDisplayStatus({
    engine: 'claude', state: 'done',
    workflows: [{ id: 'wf1', status: 'running' }],
  }), 'working');
  assert.equal(unmanagedDisplayStatus({
    engine: 'codex', state: 'done',
    members: [{ id: 's1', status: 'active', ended: zero }],
  }), 'working');
  assert.equal(unmanagedDisplayStatus({
    engine: 'codex', state: 'done',
    members: [{ id: 's1', status: 'waiting', ended: zero }],
  }), 'done');
});

test('matchesAgent finds a row by its trusted latest task title while keeping existing fields', () => {
  const card = (extra = {}) => ({
    run: 'r', terminal: 't', title: '自定义会话', profile: 'claude', engine: 'claude', state: 'done',
    created: iso(60e3), ...extra,
  });
  const row = (extra = {}) => agentRows('w', [card(extra)], [], now)[0];
  // Existing title/engine/tag matching stays.
  assert.equal(matchesAgent({ ...row(), nameTag: 'feat-b · Gemini CLI' }, 'gemini cli'), true);
  assert.equal(matchesAgent(row(), '自定义'), true);
  assert.equal(matchesAgent(row(), 'claude'), true);
  // Latest task: Chinese, English, case-insensitive, query trimmed, with or without a copied ellipsis.
  assert.equal(matchesAgent(row({ latestTitle: '修复 | 账单链路灰度核对' }), ' 账单链路 '), true);
  assert.equal(matchesAgent(row({ latestTitle: 'Feature | Export Billing' }), 'EXPORT billing'), true);
  assert.equal(matchesAgent(row({ latestTitle: '修复 | 账单链路…' }), '账单链路'), true);
  assert.equal(matchesAgent(row({ latestTitle: '修复 | 账单链路…' }), '链路…'), true);
  assert.equal(matchesAgent(row({ latestTitle: '修复 | 账单链路' }), '不存在'), false);
  // The visible hover range is 140 runes; clipped text beyond it is not searched.
  const long = '任务' + '甲'.repeat(200) + '乙';
  assert.equal(matchesAgent(row({ latestTitle: long }), '甲'.repeat(100)), true);
  assert.equal(matchesAgent(row({ latestTitle: long }), '乙'), false);
  // Reply/ask/said/activity text never participates.
  const reply = row({ reply: '秘密回复词', latestTitle: '修复 | 账单链路' });
  assert.equal(matchesAgent(reply, '秘密回复'), false);
  const said = row({ state: 'working', said: { text: '正在读秘密文件' }, latestTitle: '修复 | 账单链路' });
  assert.equal(matchesAgent(said, '秘密文件'), false);
  // Old cards without latestTitle and hand-started rows keep their behavior.
  assert.equal(matchesAgent(row(), '账单'), false);
  const manual = agentRows('w', [], [{ id: 'tu', ws: 'w', alive: true, title: '手动终端', created: iso(60e3), unmanaged: { engine: 'codex', latestTitle: '忽略' } }], now)[0];
  assert.equal(matchesAgent(manual, '手动'), true);
  assert.equal(matchesAgent(manual, '忽略'), false);
});

test('matchesAgent refuses a same-id latest task from another host', () => {
  const card = { run: 'r', terminal: 't', title: '同名任务', profile: 'claude', engine: 'claude', state: 'done', latestTitle: '其他主机的最近任务', hostID: 'host-b' };
  const row = agentRows('w', [card], [], now)[0];
  assert.equal(matchesAgent(row, '其他主机', { trusted: false }), false);
  assert.equal(matchesAgent(row, '其他主机'), true, 'trusted default follows the row card');
  const mismatched = { ...row, hostID: 'host-a', agent: { ...card } };
  assert.equal(matchesAgent(mismatched, '其他主机'), false, 'card host mismatch yields no hint');
  assert.equal(matchesAgent(mismatched, '同名'), true, 'title matching still works');
});
