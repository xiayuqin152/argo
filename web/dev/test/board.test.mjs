// Review board model (UT-07). node --test web/dev/test/board.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';
import { runNodeTests } from './support/node-test-child.mjs';
import * as B from '../../js/board-model.js';
import * as polling from '../../js/polling.js';
import * as time from '../../js/time-text.js';
import * as errors from '../../js/error-model.js';

const change = (files, added, deleted) => ({ files, added, deleted });
const row = (family, extra = {}) => ({ family, name: family, latest: family, state: 'done', outcome: 'reported_done', rounds: 1, ...extra });
const tree = (extra = {}) => ({ repo: '/r', branch: 'b', base: 'main', baseCommit: 'abc', commits: 2, committed: change(1, 3, 1), uncommitted: change(1, 2, 0), total: change(2, 5, 1), ...extra });

test('cells say what the family did', () => {
  const r = row('a', { worktree: tree(), summary: '修好了' });
  assert.equal(B.changesText(r), '+5 −1');
  assert.equal(B.uncommittedText(r), '1 文件 +2 −0');
  assert.equal(B.summaryText(r), '修好了');
  assert.equal(B.uncommittedText(row('b', { worktree: tree({ uncommitted: change(0, 0, 0) }) })), '无');
  assert.equal(B.uncommittedText(row('b', { worktree: tree({ removed: true }) })), '工作树已删除');
  assert.equal(B.changesText(row('c')), '—');
  assert.equal(B.changesText(row('d', { worktree: tree(), statsError: 'x' })), '—');
  assert.equal(B.summaryText(row('d', { worktree: tree(), statsError: '目录不存在' })), '改动统计失败：目录不存在');
  assert.equal(B.summaryText(row('e', { state: 'failed', error: '503' })), '出错：503');
  assert.equal(B.summaryText(row('f', { outcome: 'unreported', reportError: '缺少 result 帧' })), '缺少 result 帧');
  assert.equal(B.summaryText(row('g', { state: 'running', outcome: 'running' })), '进行中');
  assert.equal(B.stateText(row('h')), '已完成 · 汇报完成');
});

test('the board refreshes until every family ended', () => {
  assert.equal(B.boardSettled([row('a'), row('b', { state: 'failed' })]), true);
  assert.equal(B.boardSettled([row('a'), row('b', { state: 'queued' })]), false);
});

test('the queue opens the selected reviewable rows in board order, once each', () => {
  const rows = [row('a', { worktree: tree() }), row('b'), row('c', { worktree: tree({ branch: 'c', baseCommit: '' }) }), row('d', { worktree: tree(), statsError: 'x' })];
  const items = B.queueOf(rows, new Set(['c', 'b', 'a', 'd']));
  assert.deepEqual(items.map((i) => i.family), ['a', 'c']);
  // an empty baseCommit compares from the base ref
  assert.deepEqual(items[1], { family: 'c', name: 'c', repo: '/r', base: 'main', head: 'c' });
  const q = B.reviewQueue(items);
  assert.equal(q.left, 2);
  assert.deepEqual(q.next(), { item: items[0], n: 1, total: 2 });
  assert.equal(q.next().n, 2);
  assert.equal(q.left, 0);
  assert.equal(q.next(), null);
  assert.deepEqual(B.queueOf(rows, new Set(['c'])).map((i) => i.family), ['c']);
});

test('merge preflight cells and card lines (FT30-02)', () => {
  const pf = {
    supported: true,
    rows: [
      { family: 'a', head: 'h1', into: 'next', conflicts: [] },
      { family: 'b', head: 'h2', into: 'next', conflicts: ['x.go', 'y.go', 'z.go', 'w.go'] },
      { family: 'c', head: 'h3', into: 'next', conflicts: [], error: '分支 c 不存在' },
    ],
    pairs: [{ a: 'a', b: 'b', files: ['f.js'] }],
  };
  const names = new Map([['a', '导出'], ['b', '测试']]);
  assert.deepEqual(B.preflightCell('a', null), null, 'no column before a preflight');
  assert.equal(B.preflightCell('a', pf, names).text, '与 1 个任务冲突');
  assert.match(B.preflightCell('a', pf, names).title, /与「测试」冲突：f\.js/);
  assert.equal(B.preflightCell('b', pf, names).text, '与 next 冲突 4 · 与 1 个任务冲突');
  assert.equal(B.preflightCell('c', pf, names).tone, 'bad');
  assert.equal(B.preflightCell('d', pf, names).text, '—');
  assert.equal(B.preflightCell('a', { ...pf, pairs: [] }).text, '可合并');
  assert.match(B.preflightCell('a', { supported: false, git: 'git version 2.30.1' }).title, /2\.38\+.*2\.30\.1/);

  B.rememberPreflight(pf, [{ family: 'a', name: '导出' }, { family: 'b', name: '测试' }]);
  assert.deepEqual(B.preflightLines('b').map((l) => l.text), ['合并预检：与 next 冲突：x.go、y.go、z.go 等 4 个', '合并预检：与「导出」冲突 1 个文件：f.js']);
  assert.equal(B.preflightLines('c')[0].tone, 'warn');
  assert.deepEqual(B.preflightLines('none'), []);
  B.rememberPreflight({ supported: true, rows: [{ family: 'a', head: 'h9', into: 'next', conflicts: [] }], pairs: [] }, []);
  assert.deepEqual(B.preflightLines('a'), [{ text: '合并预检：可以干净合并到 next', tone: 'ok' }], 'a newer preflight replaces the line');
});

test('review cell and mergeable rows (UT-09, UT-10)', () => {
  const tree = { branch: 'b' };
  assert.equal(B.reviewCell(row('a')).text, '待审（无记录）');
  assert.equal(B.reviewCell(row('a', { reviewError: '坏了' })).tone, 'bad');
  const c = B.reviewCell(row('a', { review: { state: 'merged', head: 'a'.repeat(40), merge: 'b'.repeat(40), into: '/i', notes: { attached: 't2' } } }));
  assert.equal(c.text, '已合入');
  assert.equal(c.title, `head ${'a'.repeat(8)}\nmerge ${'b'.repeat(8)}\n合到 /i\n审查意见已随 t2 发出`);
  assert.equal(B.reviewCell(row('a', { review: { state: 'changes', notes: {} } })).title, '审查意见待随下一次 send 发出');
  assert.equal(B.mergeable(row('a', { worktree: tree })), true);
  for (const r of [row('a'), row('a', { worktree: tree, state: 'running' }), row('a', { worktree: { removed: true } }), row('a', { worktree: tree, review: { state: 'merged' } })]) {
    assert.equal(B.mergeable(r), false, JSON.stringify(r));
  }
});

test('preflight WeakMap index preserves first-match, self-pair dedup, and mutation invalidation', () => {
  const pf = {
    supported: true,
    rows: [
      { family: 'a', head: 'h1', into: 'main', conflicts: ['first.js'] },
      { family: 'a', head: 'h2', into: 'main', conflicts: [] }, // duplicate family: first-match wins
      { family: 'b', head: 'h3', into: 'main', conflicts: [] },
    ],
    pairs: [
      { a: 'a', b: 'a', files: ['self.js'] }, // self-pair must only appear once
      { a: 'a', b: 'b', files: ['ab.js'] },
    ],
  };
  const names = new Map([['a', '甲'], ['b', '乙']]);
  const cellA = B.preflightCell('a', pf, names);
  assert.equal(cellA.text, '与 main 冲突 1 · 与 2 个任务冲突');
  assert.match(cellA.title, /与 main 冲突：first\.js/);
  assert.match(cellA.title, /与「甲」冲突：self\.js\n与「乙」冲突：ab\.js/);

  // In-place array length mutation invalidates the cached index.
  pf.rows.push({ family: 'c', head: 'h4', into: 'main', conflicts: [] });
  pf.pairs.push({ a: 'b', b: 'c', files: ['bc.js'] });
  assert.equal(B.preflightCell('c', pf, names).text, '与 1 个任务冲突');
  assert.equal(B.preflightCell('b', pf, names).text, '与 2 个任务冲突');

  // Reassigning pairs array invalidates the cached index.
  pf.pairs = [];
  assert.equal(B.preflightCell('b', pf, names).text, '可合并');
  assert.equal(B.preflightCell('c', pf, names).text, '可合并');
});

test('real pointerdown + click lifecycle does not shell persistent board body elements', async (t) => {
  if (!vm.SourceTextModule) {
    await runNodeTests(['--jitless', '--experimental-vm-modules', '--test', '--test-concurrency=1',
      '--test-name-pattern=real pointerdown \\+ click lifecycle does not shell persistent board body elements',
      fileURLToPath(import.meta.url)], {
      timeout: 15000,
      expectedNames: ['real pointerdown + click lifecycle does not shell persistent board body elements'],
    });
    return;
  }
  const { teamFixture, settle } = await import('../team-workspace-fixture.mjs');
  const boardRowData = (family, extra = {}) => ({
    family, name: family, latest: family + '-r1', rounds: 1,
    state: 'done', outcome: 'reported_done', summary: 'ok', durationSec: 1,
    worktree: {
      repo: '/r', branch: family, base: 'main', baseCommit: 'base-commit', commits: 1,
      total: change(1, 2, 0), committed: change(1, 2, 0), uncommitted: change(0, 0, 0),
    },
    ...extra,
  });
  const rowsData = [boardRowData('alpha')];
  const f = await teamFixture({
    members: [{
      id: 'task:alpha-r1', name: 'alpha', parentId: 'root', depth: 1, status: 'complete',
      ended: '2026-11-16T02:03:04Z',
      task: {
        id: 'alpha-r1', latest: 'alpha-r1', taskID: 'alpha', round: 1, rounds: 1,
        state: 'done', outcome: 'reported_done', cli: 'Codex', autonomy: 'full',
        report: { status: 'done', summary: 'ok' }, workdir: '/r',
      },
    }],
    editor: true,
  });
  f.context.document.head = new f.Element('head');
  f.context.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
  f.app.ws.roots = [{ path: '/r' }];
  const pane = f.createPane();
  t.after(() => pane.dispose());

  // Load real press.js into the same VM context as real util.js so pointerdown +
  // click listeners on document exercise both guards simultaneously.
  const pressMod = new vm.SourceTextModule(
    await readFile(new URL('../../js/press.js', import.meta.url), 'utf8'),
    { context: f.context },
  );
  await pressMod.link(() => { throw new Error('unexpected press.js import'); });
  await pressMod.evaluate();

  let currentRows = rowsData;
  let preflightCalls = 0;
  let resolveSecondPreflight = null;
  const dialogs = [];
  const timers = new Map();
  let poller = null;
  const api = {
    taskBoard: async () => ({ rows: currentRows, unreadable: [] }),
    taskPreflight: () => {
      preflightCalls++;
      if (preflightCalls === 1) return Promise.reject(new Error('first preflight failure'));
      if (preflightCalls === 2) {
        return new Promise((_res, rej) => {
          resolveSecondPreflight = () => rej(new Error('second preflight failure'));
        });
      }
      return Promise.resolve({ supported: true, rows: [], pairs: [] });
    },
  };
  const dependencies = {
    './util.js': f.util,
    './api.js': { api, apiFor: () => api },
    './host-client.js': { activeHostID: () => 'self' },
    './state.js': { app: f.app, hostFocused: () => true, stillFocused: () => true },
    './host-storage.js': { storageSlot: (prefix, hostID) => `${prefix}.${hostID || 'self'}` },
    './commands.js': { register() {}, shortcutOf: () => 'Ctrl+P' },
    './ui.js': {
      modal: (options) => new Promise((resolve) => {
        const ctl = { box: f.util.h('div'), close: resolve };
        options.init?.(ctl);
        dialogs.push({ ...options, close: resolve });
        f.context.document.body.append(options.body);
      }),
      toast() {},
      toastError: (_prefix, e) => assert.fail(e.message),
    },
    './error-model.js': errors,
    './time-text.js': time,
    './caps.js': { hasCap: () => true, CAP: { editor: 'editor' } },
    './agents.js': { teamHeaderExtras: [], contextOfRun: () => 'root:/r' },
    './team.js': { openTranscript() {} },
    './press.js': { ...pressMod.namespace },
    './images.js': { previewArtifact: async () => {} },
    './board-model.js': B,
    './polling.js': {
      createVisiblePoller: (options) => (poller = polling.createVisiblePoller({
        ...options,
        setTimer: (fn) => { const id = {}; timers.set(id, fn); return id; },
        clearTimer: (id) => timers.delete(id),
      })),
      bindPageVisibility: (p) => polling.bindPageVisibility(p, f.context.document),
    },
  };
  const synthetic = (values) => new vm.SyntheticModule(Object.keys(values), function () {
    for (const [k, v] of Object.entries(values)) this.setExport(k, v);
  }, { context: f.context });
  const boardMod = new vm.SourceTextModule(
    await readFile(new URL('../../js/board.js', import.meta.url), 'utf8'),
    { context: f.context },
  );
  await boardMod.link((name) => {
    assert.ok(dependencies[name], 'unexpected dependency ' + name);
    return synthetic(dependencies[name]);
  });
  await boardMod.evaluate();

  await boardMod.namespace.openBoard(pane);
  const body = dialogs.at(-1).body;
  t.after(async () => { for (const d of dialogs) d.close(); await settle(); assert.equal(timers.size, 0); });

  const doc = f.context.document;
  const waitTask = () => new Promise((r) => setTimeout(r, 10));
  const realClick = (target) => {
    doc.dispatchEvent({ type: 'pointerdown', button: 0, target });
    doc.dispatchEvent({ type: 'click', target });
    return f.dispatch(target, 'click');
  };

  // 1. Trigger first preflight failure -> preflightErrEl shown cleanly.
  const preflightBtn = body.querySelectorAll('button').find((b) => b.textContent === '合并预检');
  assert.ok(preflightBtn);
  const p1 = realClick(preflightBtn);
  await p1;
  await waitTask();
  const errEl1 = body.querySelector('.error-text');
  assert.ok(errEl1, 'first preflight error banner is shown');
  assert.match(errEl1.textContent, /first preflight failure/);
  assert.equal(errEl1.getAttribute('inert'), null);
  assert.equal(errEl1.getAttribute('aria-hidden'), null);

  // 2. Click preflight again via real pointerdown + click while errEl1 is in body:
  // press.js flushes draw() in a microtask while util.js press is still active.
  const p2 = realClick(preflightBtn);
  await Promise.resolve(); // flush press.js microtask while util.js press guard is still held
  await waitTask(); // release util.js pressEnd macrotask
  resolveSecondPreflight();
  await p2;
  await waitTask();
  const errEl2 = body.querySelector('.error-text');
  assert.equal(errEl2, errEl1, 'same persistent preflightErrEl node is reused');
  assert.match(errEl2.textContent, /second preflight failure/);
  assert.equal(errEl2.getAttribute('inert'), null, 're-shown preflightErrEl must not be inert');
  assert.equal(errEl2.getAttribute('aria-hidden'), null, 're-shown preflightErrEl must not be aria-hidden');

  // 3. Filter to empty result -> emptyFilterMsg shown; change filter away during
  // a real pointerdown + click lifecycle; filter back to empty -> still active.
  const select = body.querySelector('select');
  select.value = 'merged';
  f.dispatch(select, 'change');
  const empty1 = body.querySelector('.team-msg');
  assert.ok(empty1, 'emptyFilterMsg is shown');
  assert.equal(empty1.getAttribute('inert'), null);
  assert.equal(empty1.getAttribute('aria-hidden'), null);

  doc.dispatchEvent({ type: 'pointerdown', button: 0, target: select });
  doc.dispatchEvent({ type: 'click', target: select });
  select.value = 'all';
  f.dispatch(select, 'change');
  await Promise.resolve(); // flush press.js microtask while util.js press guard is still held
  await waitTask();
  assert.equal(body.querySelector('.team-msg'), null, 'emptyFilterMsg removed when rows match');

  select.value = 'merged';
  f.dispatch(select, 'change');
  const empty2 = body.querySelector('.team-msg');
  assert.equal(empty2, empty1, 'same persistent emptyFilterMsg node is reused');
  assert.equal(empty2.getAttribute('inert'), null, 're-shown emptyFilterMsg must not be inert');
  assert.equal(empty2.getAttribute('aria-hidden'), null, 're-shown emptyFilterMsg must not be aria-hidden');

  // 4. Transition to empty rows while util.js press is active inside body, then
  // back to non-empty rows: persistent controls must remain interactive.
  select.value = 'all';
  f.dispatch(select, 'change');
  doc.dispatchEvent({ type: 'pointerdown', button: 0, target: preflightBtn });
  doc.dispatchEvent({ type: 'click', target: preflightBtn });
  currentRows = [];
  await poller.refresh(); // runs during active util.js press window
  await waitTask();
  currentRows = rowsData;
  await poller.refresh();
  await waitTask();
  assert.equal(body.querySelector('.board-filter').getAttribute('inert'), null);
  assert.equal(body.querySelector('.board-filter').getAttribute('aria-hidden'), null);
  assert.equal(typeof preflightBtn._on?.click, 'function', 'persistent button handler stays intact');
});
