// Production board renderer, model, GET transport and polling; inert DOM and
// host/editor boundaries only. No server, browser, task or review-state writes.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { SourceTextModule, SyntheticModule } from 'node:vm';
import { teamFixture, settle } from '../team-workspace-fixture.mjs';
import * as model from '../../js/board-model.js';
import * as polling from '../../js/polling.js';
import * as time from '../../js/time-text.js';
import * as errors from '../../js/error-model.js';

globalThis.window = { addEventListener() {} };
globalThis.document = { addEventListener() {}, visibilityState: 'visible' };
const { createApi } = await import('../../js/api.js');

const delta = { files: 1, added: 2, deleted: 0 };
const row = (family, extra = {}) => ({ family, name: family, latest: family + '-round-2', rounds: 2,
  state: 'done', outcome: 'reported_done', summary: '已汇报', durationSec: 1,
  worktree: { repo: '/r', branch: family, base: 'main', baseCommit: 'base-commit', commits: 1,
    total: delta, committed: delta, uncommitted: { files: 0, added: 0, deleted: 0 } }, ...extra });
const recorded = (state) => ({ state, head: 'a'.repeat(40), at: '2026-11-16T01:02:03Z' });

async function fixture(t, rows) {
  const members = rows.map((r) => ({ id: 'task:' + r.latest, name: r.name, parentId: 'root', depth: 1,
    status: 'complete', ended: '2026-11-16T02:03:04Z',
    task: { id: r.latest, latest: r.latest, taskID: r.family, round: r.rounds, rounds: r.rounds,
      state: r.state, outcome: r.outcome, cli: 'Codex', autonomy: 'full',
      report: { status: 'done', summary: r.summary }, workdir: '/r' } }));
  const f = await teamFixture({ members, editor: true });
  f.context.document.head = new f.Element('head');
  const stored = new Map();
  f.context.localStorage = { getItem: (key) => stored.get(key) ?? null,
    setItem: (key, value) => stored.set(key, value), removeItem: (key) => stored.delete(key) };
  f.app.ws.roots = [{ path: '/r' }];
  const pane = f.createPane();
  t.after(() => pane.dispose());
  const requests = [], opens = [], dialogs = [], commands = new Map(), timers = new Map();
  let poller;
  const data = { rows, unreadable: [] };
  const api = createApi({ hostID: 'self', async fetch(path, init) {
    requests.push({ path, method: init.method });
    assert.equal(init.method, 'GET', 'browsing/filtering must never write');
    assert.equal(path, '/api/tasks/board?run=lead');
    return new Response(JSON.stringify(data), { status: 200 });
  } });
  const dependencies = {
    './util.js': f.util, './api.js': { api, apiFor: () => api },
    './host-client.js': { activeHostID: () => 'self' },
    './state.js': { app: f.app, hostFocused: () => true, stillFocused: () => true },
    './host-storage.js': { storageSlot: (prefix, hostID) => `${prefix}.${hostID || 'self'}` },
    './commands.js': { register: (id, command) => commands.set(id, command), shortcutOf: () => 'Ctrl+P' },
    './ui.js': { modal: (options) => new Promise((resolve) => {
      const ctl = { box: f.util.h('div'), close: resolve };
      options.init?.(ctl); dialogs.push({ ...options, close: resolve });
      f.context.document.body.append(options.body);
    }), toast() {}, toastError: (_prefix, e) => assert.fail(e.message) },
    './error-model.js': errors, './time-text.js': time,
    './caps.js': { hasCap: () => true, CAP: { editor: 'editor' } },
    './agents.js': { teamHeaderExtras: [], contextOfRun: () => 'root:/r' },
    './team.js': { openTranscript: () => assert.fail('filter must not open a transcript') },
    './press.js': { deferRender: () => false },
    './images.js': { previewArtifact: () => assert.fail('filter must not read a report file') },
    './board-model.js': model,
    './polling.js': { createVisiblePoller: (options) => (poller = polling.createVisiblePoller({ ...options,
      setTimer: (fn) => { const id = {}; timers.set(id, fn); return id; }, clearTimer: (id) => timers.delete(id) })),
    bindPageVisibility: (p) => polling.bindPageVisibility(p, f.context.document) },
  };
  const synthetic = (values) => new SyntheticModule(Object.keys(values), function () {
    for (const [key, value] of Object.entries(values)) this.setExport(key, value);
  }, { context: f.context });
  const module = new SourceTextModule(await readFile(new URL('../../js/board.js', import.meta.url), 'utf8'), {
    context: f.context, importModuleDynamically: async (name) => {
      assert.equal(name, './review.js');
      const editor = synthetic({ openReview: async (ctx, fields) => { opens.push({ ctx, ...fields }); return true; } });
      await editor.link(() => {}); await editor.evaluate(); return editor;
    },
  });
  await module.link((name) => { assert.ok(dependencies[name], 'unexpected dependency ' + name); return synthetic(dependencies[name]); });
  await module.evaluate();
  const open = async () => { await module.namespace.openBoard(pane); return dialogs.at(-1).body; };
  let body = await open();
  t.after(async () => { for (const dialog of dialogs) dialog.close(); await settle(); assert.equal(timers.size, 0); });
  return { ...f, pane, stored, requests, opens, commands, data,
    get body() { return body; },
    refresh: () => poller.refresh(),
    reopen: async () => { body = await open(); },
    families: () => body.querySelector('tbody').querySelectorAll('tr').map((r) => r.dataset.family),
    filter: (value) => { const input = body.querySelector('select'); input.value = value; f.dispatch(input, 'change'); },
    all: (checked) => { const input = body.querySelector('thead').querySelector('input'); input.checked = checked; f.dispatch(input, 'change'); },
    button: (label) => body.querySelectorAll('button').find((b) => b.textContent === label),
  };
}

test('LD record filters render mixed family records, their head/time and explicit unknowns', async (t) => {
  const f = await fixture(t, [row('unreviewed'), row('pending', { review: recorded('pending') }),
    row('changes', { review: recorded('changes') }), row('accepted', { review: recorded('accepted') }),
    row('merged', { review: recorded('merged') }), row('unreadable', { review: recorded('accepted'), reviewError: 'review.json 不可读' }),
    row('failed', { state: 'failed', outcome: 'failed' }), row('partial', { outcome: 'partial' }),
    row('running', { state: 'running', outcome: 'running' })]);
  assert.equal(f.body.querySelector('select').getAttribute('aria-label'), 'LD 审查记录筛选');
  assert.deepEqual(f.body.querySelectorAll('option').map((o) => o.textContent), ['全部', '待审', '打回', '已验收', '已合入']);
  assert.match(f.body.textContent, /记录按任务族保存.*最新轮次与当前分支的审查范围请查看原报告/);
  assert.equal(f.families().length, 9);
  const unknown = f.body.querySelector('tbody').querySelectorAll('tr').find((r) => r.dataset.family === 'unreadable');
  assert.match(unknown.textContent, /审查状态未知/);
  assert.equal(unknown.querySelector('.board-review').querySelector('.tc-badge').title, 'review.json 不可读');
  assert.doesNotMatch(unknown.querySelector('.board-review').textContent, /已验收|head/);
  const control = f.body.querySelector('select');
  let focusRestores = 0;
  const focus = control.focus.bind(control);
  control.focus = () => { focusRestores++; focus(); };
  control.focus(); focusRestores = 0;
  for (const [filter, names] of [['pending', ['unreviewed', 'pending']], ['changes', ['changes']],
    ['accepted', ['accepted']], ['merged', ['merged']]]) {
    f.filter(filter); assert.deepEqual(f.families(), names);
    assert.match(f.body.textContent, new RegExp(`显示 ${names.length}/9 个任务族`));
  }
  assert.equal(focusRestores, 4, 'restore keyboard focus after moving the select into the new toolbar');
  assert.equal(f.context.document.activeElement, control);
  f.filter('accepted');
  const record = f.body.querySelector('.board-review');
  assert.match(record.textContent, /已验收head aaaaaaaa/);
  assert.equal(record.querySelector('code').title, '记录 head：' + 'a'.repeat(40));
  assert.equal(record.querySelector('time').getAttribute('datetime'), '2026-11-16T01:02:03Z');
  assert.equal(record.querySelector('time').textContent, time.fullText('2026-11-16T01:02:03Z'));
  assert.equal(f.requests.length, 1, 'filters reuse the loaded GET response');
});

test('selection, count and real batch queue use visible rows and keep the exact latest execution', async (t) => {
  const f = await fixture(t, [row('pending-a'), row('pending-b'), row('no-tree', { worktree: null }),
    row('accepted', { review: recorded('accepted') })]);
  f.filter('pending');
  assert.match(f.body.textContent, /显示 3\/4 个任务族 · 已选 2 个可对比任务/);
  f.all(false);
  assert.equal(f.button('依次打开改动（0）').disabled, true);
  f.filter('accepted');
  assert.match(f.body.textContent, /已选 1 个可对比任务/, 'hidden selection did not change');
  f.filter('merged');
  assert.deepEqual(f.families(), []);
  assert.match(f.body.textContent, /显示 0\/4 个任务族 · 已选 0 个可对比任务/);
  assert.match(f.body.textContent, /没有匹配的 LD 审查记录/);
  assert.ok(f.body.querySelector('thead').querySelector('input').getAttribute('disabled') !== null);
  f.filter('pending'); f.all(true);
  const before = f.requests.length;
  await f.dispatch(f.button('依次打开改动（2）'), 'click'); await settle();
  assert.deepEqual(f.opens.map((open) => open.head), ['pending-a']);
  assert.equal(f.commands.get('taskBoardNext').enabled(), true);
  await f.commands.get('taskBoardNext').run();
  assert.deepEqual(f.opens.map((open) => open.head), ['pending-a', 'pending-b']);
  assert.ok(f.opens.every((open) => open.mode === 'refs' && open.base === 'base-commit'));
  assert.equal(f.commands.get('taskBoardNext').enabled(), false);
  assert.equal(f.requests.length, before);
  await f.reopen(); f.filter('accepted');
  const report = f.body.querySelectorAll('button').find((b) => b.getAttribute('aria-label') === 'accepted 的汇报');
  await f.dispatch(report, 'click'); await settle(); await settle();
  assert.equal(f.pane.selected, 'task:accepted-round-2', 'family review must not redirect the latest report');
});

test('a result actually opened in the team stays LD pending and filtering produces zero write requests', async (t) => {
  const f = await fixture(t, [row('read-but-unreviewed')]);
  const report = f.body.querySelectorAll('button').find((b) => b.getAttribute('aria-label') === 'read-but-unreviewed 的汇报');
  await f.dispatch(report, 'click'); await settle(); await settle();
  assert.equal(f.pane.selected, 'task:read-but-unreviewed-round-2');
  assert.equal(f.stored.has('loom.teamResultOpened'), false, 'reading does not persist a review decision');
  await f.reopen();
  for (const filter of ['all', 'pending', 'changes', 'accepted', 'merged', 'pending']) f.filter(filter);
  assert.deepEqual(f.families(), ['read-but-unreviewed']);
  assert.match(f.body.textContent, /待审（无记录）/);
  assert.equal(f.data.rows[0].review, undefined);
  assert.deepEqual(f.requests, [{ path: '/api/tasks/board?run=lead', method: 'GET' }, { path: '/api/tasks/board?run=lead', method: 'GET' }]);
});

test('a GET refresh retains the filter while counts, visible selections and current execution update', async (t) => {
  const f = await fixture(t, [row('a'), row('b', { review: recorded('accepted') })]);
  f.filter('pending');
  f.data.rows = [row('a', { latest: 'a-round-3', rounds: 3, review: recorded('accepted') }),
    row('b', { latest: 'b-round-3', rounds: 3 })];
  await f.refresh();
  assert.deepEqual(f.families(), ['b']);
  assert.equal(f.body.querySelector('select').value, 'pending');
  assert.match(f.body.textContent, /显示 1\/2 个任务族 · 已选 1 个可对比任务/);
  const report = f.body.querySelectorAll('button').find((b) => b.getAttribute('aria-label') === 'b 的汇报');
  await f.dispatch(report, 'click'); await settle(); await settle();
  assert.equal(f.pane.selected, 'task:b-round-3');
  assert.equal(f.requests.length, 2);
  assert.ok(f.requests.every((request) => request.method === 'GET'));
});
