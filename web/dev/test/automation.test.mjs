import test from 'node:test';
import assert from 'node:assert/strict';
import { AutomationSettings, AutomationNotices, handoffCache, recordRow } from '../../js/automation-model.js';

const status = (more = {}) => ({ crossReview: false, failureFeedback: false, reviewHandoff: false, toolMemoryLimit: '', unavailable: {}, ...more });

test('automation switches default off and save one daemon-owned field at a time', async () => {
  const saved = [];
  const model = new AutomationSettings({ get: async () => status(), put: async (patch) => { saved.push(patch); return status(patch); } });
  assert.deepEqual(model.values, { crossReview: false, failureFeedback: false, reviewHandoff: false });
  assert.equal(await model.toggle('crossReview'), false, 'unloaded state cannot grant automation');
  await model.load();
  assert.equal(await model.toggle('crossReview'), true);
  assert.deepEqual(saved, [{ crossReview: true }]);
  assert.equal(model.values.crossReview, true);
  assert.equal(model.values.failureFeedback, false);
});

test('saving failure retains confirmed switches; busy toggles cannot overlap', async () => {
  let rejectSave;
  const model = new AutomationSettings({ get: async () => status(), put: () => new Promise((_, reject) => { rejectSave = reject; }) });
  await model.load();
  const pending = model.toggle('failureFeedback');
  assert.equal(model.busy, true);
  assert.equal(model.values.failureFeedback, false);
  assert.equal(await model.toggle('crossReview'), false);
  rejectSave(new Error('磁盘写入失败'));
  assert.equal(await pending, false);
  assert.equal(model.values.failureFeedback, false);
  assert.equal(model.error, '磁盘写入失败');
});

test('unavailable integrations are visible; a previously enabled switch can still be turned off', async () => {
  let calls = 0;
  const unavailable = { crossReview: '团队角色表尚未接入' };
  const model = new AutomationSettings({ get: async () => status({ unavailable }), put: async () => { calls++; return status({ unavailable }); } });
  await model.load();
  assert.equal(await model.toggle('crossReview'), false);
  assert.equal(calls, 0);
  model.accept(status({ crossReview: true, unavailable }));
  assert.equal(await model.toggle('crossReview'), true);
  assert.equal(model.values.crossReview, false);
});

test('FT150-03: the memory limit is saved trimmed; a refused value keeps the saved one', async () => {
  const saved = [];
  let cur = status();
  const model = new AutomationSettings({ get: async () => cur, put: async (patch) => {
    saved.push(patch);
    if (patch.toolMemoryLimit === '8') throw new Error('设置值无效：内存上限 "8" 太小，至少 256M');
    return (cur = status(patch));
  } });
  await model.load();
  assert.equal(await model.setToolMemoryLimit(' 8G '), true);
  assert.equal(model.toolMemoryLimit, '8G');
  assert.equal(await model.setToolMemoryLimit('8G'), false, 'unchanged value is not saved again');
  assert.equal(await model.setToolMemoryLimit('8'), false);
  assert.equal(model.toolMemoryLimit, '8G');
  assert.match(model.error, /至少 256M/);
  assert.equal(await model.setToolMemoryLimit(''), true);
  assert.deepEqual(saved, [{ toolMemoryLimit: '8G' }, { toolMemoryLimit: '8' }, { toolMemoryLimit: '' }]);
});

test('read errors and malformed responses leave automation unconfirmed', async () => {
  for (const get of [async () => { throw new Error('offline'); }, async () => ({ crossReview: true }), async () => ({ crossReview: false, failureFeedback: false })]) {
    const model = new AutomationSettings({ get, put: async () => assert.fail('should not save') });
    await model.load();
    assert.equal(model.loaded, false);
    assert.deepEqual(model.values, { crossReview: false, failureFeedback: false, reviewHandoff: false });
    assert.ok(model.error);
  }
});

test('failure notifications survive an offline page and dedupe history, reconnects and reloads', () => {
  const sent = [], saved = [];
  const inbox = new AutomationNotices({ notify: (n) => sent.push(n.id), save: (ids) => saved.push(ids) });
  const n = { id: 'n1', title: '失败自动回传已停止', body: '同一失败已尝试回传三次' };
  inbox.receive({ type: 'history', notices: [n] });
  inbox.receive({ type: 'notice', notice: n });
  inbox.receive({ type: 'history', notices: [n] });
  new AutomationNotices({ seen: saved.at(-1), notify: () => assert.fail('reload repeated notice') }).receive({ type: 'history', notices: [n] });
  assert.deepEqual(sent, ['n1']);
  inbox.receive({ type: 'notice', notice: { ...n, id: 'n2' } });
  assert.deepEqual(sent, ['n1', 'n2']);
  inbox.receive({ type: 'history', notices: null });
  inbox.receive({ type: 'notice', notice: { id: 'invalid' } });
  assert.equal(sent.length, 2);
});

test('a refused dedupe save warns once and keeps in-memory dedupe', () => {
  let warned = 0;
  const sent = [];
  const inbox = new AutomationNotices({ notify: (n) => sent.push(n.id), save: () => false, warn: () => { warned += 1; } });
  inbox.receive({ type: 'notice', notice: { id: 'n1', title: '失败', body: '一' } });
  inbox.receive({ type: 'notice', notice: { id: 'n2', title: '失败', body: '二' } });
  inbox.receive({ type: 'notice', notice: { id: 'n1', title: '失败', body: '一' } });
  assert.deepEqual(sent, ['n1', 'n2'], 'duplicate ids still stay deduped in memory');
  assert.equal(warned, 1, 'the storage warning is shown once per page session');
});

test('handoff cache: a load that started before a change does not undo it (FT126-01)', async () => {
  let release;
  const slowGet = new Promise((r) => { release = r; });
  const c = handoffCache({ on: () => true, get: () => slowGet, put: async (id, seq, on) => ({ terminal: id, all: false, blocks: on ? [seq] : [] }) });
  const pane = { id: 't1' };
  assert.equal(c.cached(pane), null);
  const load = c.load(pane); // the first menu: GET still out
  await c.set(pane, 4, true); // the user's click answers first
  release({ terminal: 't1', all: false, blocks: [] }); // the GET read the state before the click
  await load;
  assert.deepEqual(c.cached(pane), { all: false, blocks: [4] });
  assert.deepEqual(await c.load(pane), { all: false, blocks: [] }, 'a later load is taken as is');
});

test('handoff cache: the change shows at once and a refused one is put back (FT126-01)', async () => {
  let answer;
  const c = handoffCache({ on: () => true, get: async () => ({ all: false, blocks: [] }), put: () => new Promise((res, rej) => { answer = { res, rej }; }) });
  const pane = { id: 't2' };
  await c.load(pane);
  const on = c.set(pane, 9, true);
  assert.deepEqual(c.cached(pane), { all: false, blocks: [9] }, 'reopened menu before the answer: checked');
  answer.res({ all: false, blocks: [9] });
  await on;
  const all = c.set(pane, 0, true);
  assert.equal(c.cached(pane).all, true);
  answer.rej(new Error('磁盘满'));
  await assert.rejects(all, /磁盘满/);
  assert.deepEqual(c.cached(pane), { all: false, blocks: [9] }, 'refused: previous state back');
});

test('handoff cache: set returns Argo\'s answer, including what it did with an earlier failure (BG184-01)', async () => {
  const c = handoffCache({ on: () => true, get: async () => ({ all: false, blocks: [] }), put: async () => ({ terminal: 't3', all: false, blocks: [], forwarded: 'sent' }) });
  const pane = { id: 't3' };
  assert.equal((await c.set(pane, 5, true)).forwarded, 'sent');
  assert.deepEqual(c.cached(pane), { all: false, blocks: [] }, 'nothing left to hand off');
});

// FT126-03: only what needs the user pops up; the records list follows updates.
const round = (more = {}) => ({ id: 'r1', level: 'info', kind: 'review', title: '交叉审阅 1/2：P1×1 · feature', body: 'repo · reviewer 任务 t',
  at: '2026-11-06T08:00:00Z', review: { branch: 'feature', member: 'task:c', counts: { P1: 1 }, ...more } });

test('errors and unhanded findings notify; a clean round, a handed one and updates do not', () => {
  for (const [name, n, want] of [
    ['error (older argo: no level)', { id: 'e', title: '失败', body: 'x' }, true],
    ['findings to hand off', round(), true],
    ['already handed', round({ handedAt: '2026-11-06T08:01:00Z' }), false],
    ['no findings', round({ counts: {} }), false],
  ]) {
    const sent = [];
    new AutomationNotices({ notify: (x) => sent.push(x.id) }).receive({ type: 'notice', notice: n });
    assert.equal(sent.length === 1, want, name);
  }
  const sent = [];
  let changes = 0;
  const inbox = new AutomationNotices({ notify: (x) => sent.push(x.id), changed: () => { changes += 1; } });
  inbox.receive({ type: 'history', notices: [round(), { id: 'e', title: '失败', body: 'x', at: '2026-11-06T07:00:00Z' }] });
  inbox.receive({ type: 'notice', notice: round({ handedAt: '2026-11-06T08:01:00Z' }) });
  assert.deepEqual(sent, ['r1', 'e'], 'the update of r1 is not a second toast');
  assert.equal(changes, 2);
  assert.deepEqual(inbox.list.map((n) => n.id), ['r1', 'e'], 'newest first');
  assert.ok(inbox.list[0].review.handedAt, 'the list holds the update');
  inbox.receive({ type: 'history', notices: [] });
  assert.deepEqual(inbox.list, [], 'history replaces the list');
});

test('a record row names time, type, object and result; errors are marked', () => {
  const r = recordRow(round({ handedAt: '2026-11-06T08:01:00Z' }));
  assert.equal(r.type, '交叉审阅');
  assert.equal(r.object, 'feature · task:c');
  assert.match(r.result, /已交给 coder/);
  assert.match(r.time, /\d{2}:\d{2}/);
  assert.equal(r.error, false);
  const e = recordRow({ id: 'e', title: '失败', body: 'x', at: 'bad' });
  assert.deepEqual([e.type, e.error, e.time], ['错误', true, '—']);
});
