// The sidebar's 「后台任务」 group model (UT-01). node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import * as B from '../../js/bgtasks-model.js';

const now = Date.parse('2026-11-05T12:00:00Z');
const at = (min) => new Date(now - min * 60000).toISOString();
const task = (id, extra = {}) => ({ id, name: id, cli: 'dscc', autonomy: 'workspace-shell', state: 'running', outcome: 'running', created: at(1), workdir: '/w', ...extra });

test('active tasks go under their owning session, unattached tasks remain at workspace level', () => {
  const rows = [
    task('lead-member', { run: 'lead' }),
    task('a', { team: 'nightly', created: at(5) }),
    task('unattached', { run: 'closed', created: at(3) }),
    task('queued', { team: 'nightly', state: 'queued' }),
    task('done', { state: 'done', outcome: 'reported_done' }),
    task('old', { state: 'done', outcome: 'failed', finished: at(2000) }),
    task('ask', { state: 'done', outcome: 'blocked', finished: at(3) }),
    task('continuing', { state: 'done', outcome: 'unreported', created: at(3000), finished: at(2000), autoPending: true }),
  ];
  const items = [{ run: 'lead' }];
  const ids = (filter, needle) => [...B.sidebarTasks(rows, items, { now, filter, needle })].map(([k, g]) => [k, g.map(t => t.id)]);
  assert.deepEqual(ids('all'), [['lead', ['lead-member']], ['', ['ask', 'queued', 'unattached', 'a', 'continuing']]]);
  assert.deepEqual(ids('working', 'nightly'), [['', ['queued', 'a']]]);
  assert.deepEqual(ids('attention'), [['', ['ask']]]);
  assert.deepEqual(ids('unseen'), []);
});

test('agent feed and workspace poll collapse rounds and do not revive completed work', () => {
  const rows = [task('old', { taskID: 'f', run: 'lead', created: at(3), state: 'failed' }), task('ended', { run: 'lead' })];
  const items = [{ run: 'lead', agent: { run: 'lead', members: [
    { name: 'now', started: at(1), task: task('now', { taskID: 'f', latest: 'now' }) },
    { name: 'ended', started: at(1), task: task('ended', { state: 'done', outcome: 'reported_done' }) },
    { name: 'outside', started: at(2), task: task('outside') },
    { name: 'native' },
  ] } }];
  assert.deepEqual(B.sidebarTasks(rows, items, { now }).get('lead').map(t => t.name), ['now', 'outside']);
});

test('row words: queue, auto-continue, outcome, attention', () => {
  assert.equal(B.rowState(task('q', { state: 'queued' })), '排队中');
  assert.equal(B.rowState(task('r', { autoRound: 1, autoLimit: 2 })), '运行中 · 自动续跑 1/2');
  assert.equal(B.rowState(task('p', { state: 'done', outcome: 'unreported', autoPending: true })), '即将自动续跑');
  assert.equal(B.rowState(task('n', { state: 'done', outcome: 'unreported', autoNext: 'x' })), '已自动续跑');
  assert.equal(B.rowState(task('d', { state: 'done', outcome: 'reported_done' })), '汇报完成');
  assert.equal(B.rowState(task('u', { state: 'done', outcome: 'unreported' })), '缺少汇报');
  assert.equal(B.rowTone(task('u', { state: 'done', outcome: 'unreported' })), 'error');
  assert.equal(B.rowTone(task('b', { state: 'done', outcome: 'blocked' })), 'waiting');
  assert.equal(B.rowTone(task('n', { state: 'done', outcome: 'unreported', autoNext: 'x' })), 'done');
  assert.equal(B.rowTone(task('q', { state: 'queued' })), 'queued');
  const g = B.sidebarTasks([task('u', { state: 'done', outcome: 'unreported', finished: at(1) }), task('c', { state: 'cancelled', outcome: 'cancelled', finished: at(1) })], [], { now });
  assert.deepEqual(g.get('').map(t => t.id), ['u']);
  const detail = B.rowDetail(task('q', { state: 'queued', queueMessage: '负载 30.0/48 超过阈值 0.50', autoRound: 1, autoLimit: 2 }));
  assert.match(detail, /排队原因：负载 30\.0\/48/);
  assert.match(detail, /自动续跑第 1\/2 次/);
  assert.match(detail, /dscc · 改文件 \+ 跑命令/, 'the level by its shared name, not the raw id');
});

test('tasks without a lead waiting on the user reach the status bar (FT20-05)', () => {
  const { waitingTasks, waitingItem } = B;
  const t = (id, extra) => ({ id, name: id, state: 'done', outcome: 'blocked', ask: '选哪个？', created: '2026-11-06T00:00:00Z', ...extra });
  const tasks = [
    t('older', { finished: '2026-11-06T01:00:00Z' }), t('newer', { finished: '2026-11-06T02:00:00Z' }),
    t('led', { run: 'lead' }), t('dep', { state: 'queued', ask: '' }), t('running', { state: 'running' }),
    t('auto', { autoPending: true }), t('done', { outcome: 'reported_done', ask: '' }),
  ];
  assert.deepEqual(waitingTasks(tasks).map((x) => x.id), ['newer', 'older']);
  const item = waitingItem(tasks);
  assert.equal(item.text, '2 个后台任务等你回答');
  assert.equal(item.first, 'newer');
  assert.match(item.title, /^newer：选哪个？\nolder：选哪个？\n/);
  assert.equal(waitingItem([t('led', { run: 'x' })]), null);
});

// FT89-01: 「mycc 17/30 · dscc 6/6」; CLIs without a limit merge into one count.
test('capacity text', () => {
  const row = (key, running, limit, extra = {}) => ({ key, running, limit, queued: 0, free: Math.max(0, limit - running), ...extra });
  assert.equal(B.capacityText({ rows: [row('mycc', 17, 30), row('dscc', 6, 6)], other: 0, active: 23 }), 'mycc 17/30 · dscc 6/6');
  assert.equal(B.capacityText({ rows: [row('mycc', 17, 30)], other: 3, active: 20 }), 'mycc 17/30 · 其他 3 个运行中');
  assert.equal(B.capacityText({ rows: [], other: 17, active: 17 }), '17 个运行中');
  assert.equal(B.capacityText({ rows: [], other: 0, active: 0 }), '');
  assert.equal(B.capacityText(null), '');
});

// FT89-01: a reminder only for a 「保持满员」 CLI with free slots and nothing
// queued, while the lead has sat at its prompt for 3 minutes; dismissing it
// lasts until the running count changes. The sentence is the user's template.
test('fill reminders', () => {
  const cap = (extra = {}, row = {}) => ({ rows: [{ key: 'mycc', running: 17, limit: 30, queued: 0, free: 13, keepFull: true, ...row }, { key: 'dscc', running: 2, limit: 6, queued: 0, free: 4 }],
    other: 0, active: 19, fillText: '{cli} 运行 {running}/{limit}，空 {free} 个，按任务清单继续派', ...extra });
  const lead = (extra = {}) => ({ run: 'ld', leader: true, state: 'done', stateStartedAt: at(4), created: at(60), queued: 0, ...extra });
  const none = new Set();
  const [r] = B.fillReminders(cap(), lead(), now, none);
  assert.deepEqual([r.text, r.message, r.dismissKey], ['mycc 空了 13 个名额 · 4 分钟', 'mycc 运行 17/30，空 13 个，按任务清单继续派', 'ld:mycc:17']);
  for (const [why, c, l] of [
    ['not kept full', cap({}, { keepFull: false }), lead()],
    ['full', cap({}, { running: 30, free: 0 }), lead()],
    ['queued', cap({}, { queued: 1 }), lead()],
    ['load holds the queue', cap({ loadQueued: true }), lead()],
    ['lead working', cap(), lead({ state: 'working' })],
    ['lead asks the user', cap(), lead({ state: 'waiting' })],
    ['under 3 minutes', cap(), lead({ stateStartedAt: at(2) })],
    ['message already queued for the lead', cap(), lead({ queued: 1 })],
    ['not a lead', cap(), lead({ leader: false })],
  ]) assert.deepEqual(B.fillReminders(c, l, now, none), [], why);
  // a lead that never did anything counts from its creation
  assert.equal(B.fillReminders(cap(), lead({ stateStartedAt: '0001-01-01T00:00:00Z' }), now, none)[0].text, 'mycc 空了 13 个名额 · 60 分钟');
  const dismissed = new Set(['ld:mycc:17']);
  assert.deepEqual(B.fillReminders(cap(), lead(), now, dismissed), [], 'dismissed');
  assert.equal(B.fillReminders(cap({}, { running: 16, free: 14 }), lead(), now, dismissed).length, 1, 'shows again once the count changes');
  // the template is filled literally ($& and the like are not patterns)
  assert.equal(B.fillReminders(cap({ fillText: '$& {cli}{cli} {free}' }), lead(), now, none)[0].message, '$& myccmycc 13');
});

test('FT30-03 the row tooltip carries the base distance', () => {
  const t = { id: 't1', name: 'n', cli: 'claude', autonomy: 'full', state: 'running', workdir: '/w', worktree: { base: 'main', distance: { behind: 2, ahead: 1 } } };
  assert.match(B.rowDetail(t), /\n落后 main 2 · 领先 1\n/);
});

test('a continuation that will not happen needs the lead (BG1-18)', () => {
  const stale = task('s', { state: 'done', outcome: 'unreported', finished: at(1), autoPending: false, autoError: 'runner 已退出，没有自动续跑' });
  assert.equal(B.rowTone(stale), 'error');
  assert.match(B.rowDetail(stale), /没有自动续跑/);
  assert.match(B.rowDetail(task('u', { autonomy: 'readonly', scopeError: '没有 systemd-run' })), /未隔离：没有 systemd-run/);
  assert.doesNotMatch(B.rowDetail(task('f', { autonomy: 'full', scopeError: '没有 systemd-run' })), /未隔离/);
});

// FT176-01 / FT20-02: the limits form opens on the capacity, checks what was
// typed and sends the values it was opened on as base — including the CPU
// and memory dispatch limits admission enforces.
test('limits form: open, check, keep an untouched gate exactly', () => {
  const cap = { total: 40, maxLoad: 0.725, maxCPU: 0.75, maxMem: 0.5, rows: [{ key: 'mycc', limit: 30 }, { key: 'dscc', limit: 6 }] };
  const form = B.limitsForm(cap);
  assert.deepEqual(form, { rows: [{ key: 'mycc', limit: '30' }, { key: 'dscc', limit: '6' }], total: '40', load: '73', cpu: '75', mem: '50',
    upstream: false, upstreamErrors: '5', upstreamSessions: '3', upstreamHold: '10m' });
  const base = B.limitsBase(cap);
  assert.deepEqual(base, { limit: 40, limits: { mycc: 30, dscc: 6 }, maxLoad: 0.725, maxCPU: 0.75, maxMem: 0.5,
    upstream: false, upstreamErrors: 5, upstreamSessions: 3, upstreamHold: '10m' });
  const edit = (f) => B.limitsEdit(base, { ...form, ...f });
  assert.deepEqual(edit({}).next, { limit: 40, limits: { mycc: 30, dscc: 6 }, maxLoad: 0.725, maxCPU: 0.75, maxMem: 0.5,
    upstream: false, upstreamErrors: 5, upstreamSessions: 3, upstreamHold: '10m' });
  assert.deepEqual(edit({ load: '75', rows: [...form.rows, { key: ' gemini ', limit: '2' }, { key: '', limit: '' }] }).next,
    { limit: 40, limits: { mycc: 30, dscc: 6, gemini: 2 }, maxLoad: 0.75, maxCPU: 0.75, maxMem: 0.5,
      upstream: false, upstreamErrors: 5, upstreamSessions: 3, upstreamHold: '10m' });
  assert.equal(edit({ load: '' }).next.maxLoad, 0);
  assert.deepEqual(edit({ upstream: true, upstreamErrors: '8', upstreamSessions: '4', upstreamHold: '15m' }).next,
    { limit: 40, limits: { mycc: 30, dscc: 6 }, maxLoad: 0.725, maxCPU: 0.75, maxMem: 0.5,
      upstream: true, upstreamErrors: 8, upstreamSessions: 4, upstreamHold: '15m' });
  // The dispatch limits are percentages too; untouched keeps base exactly.
  assert.equal(edit({ cpu: '85', mem: '60' }).next.maxCPU, 0.85);
  assert.equal(edit({ cpu: '85', mem: '60' }).next.maxMem, 0.6);
  assert.equal(B.limitsEdit({ ...base, maxCPU: 0.725 }, { ...form, cpu: '73' }).next.maxCPU, 0.725);
  for (const [f, error] of [
    [{ total: '0' }, '全局上限要填正整数'],
    [{ total: '1.5' }, '全局上限要填正整数'],
    [{ rows: [{ key: 'mycc', limit: '0' }] }, 'mycc 的上限要填正整数'],
    [{ rows: [{ key: '', limit: '3' }] }, '有一行没有填 CLI 或引擎的名字'],
    [{ rows: [{ key: 'mycc', limit: '3' }, { key: 'MyCC', limit: '4' }] }, 'MyCC 与 mycc 重复'],
    [{ load: '-5' }, '负载门槛要填数字（百分比），留空表示不检查负载'],
    [{ cpu: '' }, 'CPU 派活上限要填 1–100 的数字（百分比）'],
    [{ cpu: '0' }, 'CPU 派活上限要在 1–100% 之间'],
    [{ cpu: '101' }, 'CPU 派活上限要在 1–100% 之间'],
    [{ mem: 'abc' }, '内存派活上限要填 1–100 的数字（百分比）'],
    [{ mem: '0' }, '内存派活上限要在 1–100% 之间'],
  ]) assert.equal(edit(f).error, error, JSON.stringify(f));
  assert.equal(B.limitsForm({ total: 10, rows: [] }).load, '');
});

// FT20-02: the form's live line compares this host's sampled CPU/memory with
// what is typed and names the queued tasks' admission reasons.
test('limits live line: current sample, typed limits, queue reasons', () => {
  const cap = { queuedByReason: { cpu: 2, mem: 1, sample: 0, load: 1 } };
  const form = { cpu: '75', mem: '50' };
  assert.equal(B.limitsLiveText(form, { cpu: 82.34, mem: 41 }, cap),
    '这台机器现在 CPU 82.3%（超过上限，新任务排队）；内存 41.0%；2 个任务在等 CPU 降下来，1 个任务在等内存降下来');
  // Typing a higher limit makes the same reading fit; zero queued tasks add
  // nothing.
  assert.equal(B.limitsLiveText({ cpu: '85', mem: '50' }, { cpu: 82.34, mem: 41 }, {}),
    '这台机器现在 CPU 82.3%；内存 41.0%');
  assert.equal(B.limitsLiveText(form, null, cap), '2 个任务在等 CPU 降下来，1 个任务在等内存降下来');
  assert.equal(B.limitsLiveText({ cpu: '75', mem: '50' }, { cpu: null, mem: 41 }, { queuedByReason: { sample: 1 } }),
    '这台机器现在 CPU —；内存 41.0%；1 个任务在等采样恢复');
  assert.equal(B.limitsLiveText({}, null, { queuedByReason: { upstream: 2 } }), '2 个任务因上游异常排队');
});

test('limits saved toast and the fixed note for LD', () => {
  assert.equal(B.limitsSavedText([]), '名额没有变化');
  assert.equal(B.limitsSavedText(['mycc 20 → 30', '负载门槛 关 → 75%']), '已保存后台任务名额：mycc 20 → 30；负载门槛 关 → 75%');
  assert.equal(B.limitsLdText(['dscc 6 → 4']), '【Argo 名额变更】config.json 的 tasks 已改：dscc 6 → 4。Argo 队列下一次准入起按新值（已在运行的任务不受影响）。如果你自己的脚本也管这些上限、负载门槛或 CPU/内存派活上限，请停用它，以 Argo 为准。');
});
