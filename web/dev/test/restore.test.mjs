// Restore prompt, web side (docs/api.md v1.22 #8). node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { summary, preview, restoreBody, dismissBody, shownItems, pendingCounts, mergePending, snapshotContexts, restoredLayout, mergeLayout, resultText, resultDetail, heldTerminal, barState, choiceRows, agentChoices, endedBody } from '../../js/restore-model.js';

const offer = {
  count: 3,
  agents: 1,
  shells: 2,
  terminals: [
    { id: 't1', kind: 'agent', title: 'Claude', cwd: '/h/proj' },
    { id: 't2', kind: 'shell', cwd: '/h/proj/sub' },
    { id: 't3', kind: 'shell', cwd: '/h/proj' },
  ],
};

test('summary: count and Agent/terminal split from the list', () => {
  assert.deepEqual(summary(offer), { count: 3, agents: 1, shells: 2, label: '上次有 3 个终端/Agent', detail: '1 个 Agent、2 个终端' });
  assert.equal(summary({ count: 2, terminals: [{ id: 'a', kind: 'shell' }, { id: 'b', kind: 'shell' }] }).detail, '2 个终端');
  assert.equal(summary({ count: 0, terminals: [] }).label, '');
});

test('summary: missing or bad values fall back to the list, never throw', () => {
  assert.equal(summary({ terminals: [{ id: 'a' }] }).count, 1);
  assert.equal(summary({ count: -1, terminals: [{ id: 'a' }, { id: 'b' }] }).count, 2);
  assert.equal(summary({ count: 'many', terminals: [] }).count, 0);
  assert.equal(summary(null).count, 0);
  assert.equal(summary({ terminals: [null, { kind: 'shell' }, { id: 'ok' }] }).shells, 1);
});

test('preview: one name per terminal, capped, says how many are left', () => {
  assert.equal(preview(offer.terminals), 'Claude、sub、proj');
  assert.equal(preview([{ id: 'x', title: 'x' }, { id: 'y', title: 'x' }]), 'x 等 2 项');
  assert.equal(preview([{ id: 'x', run: 'r-1' }]), 'r-1');
  assert.equal(preview([], 4), '');
  assert.equal(preview([{ id: 'a', title: 'a' }, { id: 'b', title: 'b' }, { id: 'c', title: 'c' }], 2), 'a、b 等 3 项');
});

test('restoreBody: only ws/ids/cols/rows leave the page', () => {
  assert.deepEqual(restoreBody('w'), { ws: 'w' });
  assert.deepEqual(restoreBody('w', { ids: ['a', 'a', 'b'], cols: 120, rows: 30 }), { ws: 'w', ids: ['a', 'b'], cols: 120, rows: 30 });
  // empty ids and out-of-range sizes are left out, not sent as junk.
  assert.deepEqual(restoreBody('w', { ids: [], cols: 0, rows: 1001 }), { ws: 'w' });
  // cwd/command are not a request field: nothing the page could be tricked
  // into putting in the body reaches the server.
  assert.deepEqual(restoreBody('w', { cwd: '/etc', command: ['sh', '-c', 'rm -rf /'] }), { ws: 'w' });
});

test('restoreBody: bad input throws a readable error', () => {
  for (const [ws, opts, re] of [
    ['', {}, /工作区/], [null, {}, /工作区/], ['w', { ids: 'a' }, /数组/], ['w', { ids: [''] }, /id/],
    ['w', { ids: [1] }, /id/],
  ]) {
    assert.throws(() => restoreBody(ws, opts), re, JSON.stringify([ws, opts]));
  }
});

// BG231-01: 「忽略」 names what the bar showed; the server refuses an empty list.
test('dismissBody: the validated selection plus dismiss, never empty', () => {
  assert.deepEqual(dismissBody('w', ['a', 'a']), { ws: 'w', ids: ['a'], dismiss: true });
  for (const ids of [undefined, []]) assert.throws(() => dismissBody('w', ids), /没有要忽略的终端/);
  assert.throws(() => dismissBody('', ['a']), /工作区/);
});

test('shownItems: the terminals and Agents the bar was drawn from', () => {
  const view = { count: 2, terminals: [{ id: 't1' }, { id: 't2' }, null, { id: 3 }] };
  const ended = { count: 1, agents: [{ run: 'r1' }, { run: '' }] };
  assert.deepEqual(shownItems(view, ended), { ids: ['t1', 't2'], runs: ['r1'] });
  assert.deepEqual(shownItems(null, undefined), { ids: [], runs: [] });
});

// Split position lives in the page's per-workspace layout, not in ptyd. On
// the first load after a restart the page drops the dead terminals' leaves
// before the user clicks 「恢复」, so the layout is rebuilt from the copy
// taken when the workspace was opened.
test('restoredLayout: saved tab/split trees come back with the new ids', () => {
  const saved = {
    'root:/a': {
      active: 'tab-split',
      tabs: [
        { id: 'tab-old-x', tree: { k: 'terminal', id: 'old-x' }, focus: 'terminal:old-x' },
        {
          id: 'tab-split',
          tree: { d: 'h', r: 0.3, a: { k: 'terminal', id: 'old-a' }, b: { d: 'v', r: 0.6, a: { k: 'terminal', id: 'old-b' }, b: { k: 'browser', id: 'b1' } } },
          focus: 'terminal:old-b',
        },
      ],
    },
    'root:/b': { tabs: [{ id: 't2', tree: { k: 'terminal', id: 'not-restored' }, focus: 'terminal:not-restored' }] },
  };
  const snap = snapshotContexts(saved);
  // What the page does on load: the dead leaves are gone from the live layout.
  saved['root:/a'].tabs = [];
  const restored = [
    { from: 'old-a', id: 'new-a', kind: 'shell' },
    { from: 'old-b', id: 'new-b', kind: 'agent' },
    { from: 'gone', id: 'never-in-layout' },
  ];
  const layout = restoredLayout(snap, restored);
  assert.deepEqual(layout, {
    'root:/a': {
      active: 'tab-split',
      tabs: [{ id: 'tab-split', tree: { d: 'h', r: 0.3, a: { k: 'terminal', id: 'new-a' }, b: { k: 'terminal', id: 'new-b' } }, focus: 'terminal:new-b' }],
    },
  });
  const live = { 'root:/a': { tabs: [{ id: 'tab-n', tree: { k: 'terminal', id: 'n' }, focus: 'terminal:n' }], active: 'tab-n' } };
  assert.equal(mergeLayout(live, layout), 1);
  assert.deepEqual(live['root:/a'].tabs.map((t) => t.id), ['tab-n', 'tab-split']);
  assert.equal(live['root:/a'].active, 'tab-split');
  assert.equal(mergeLayout(live, layout), 0); // twice is a no-op
});

test('restoredLayout: nothing to do is harmless', () => {
  assert.deepEqual(restoredLayout({ c: { tabs: [{ tree: { k: 'terminal', id: 'a' } }] } }, []), {});
  assert.deepEqual(restoredLayout(null, [{ from: 'a', id: 'b' }]), {});
  assert.deepEqual(restoredLayout({ c: { tabs: [] } }, null), {});
  assert.deepEqual(restoredLayout({ c: { tabs: [{ tree: { k: 'terminal', id: 'a' } }] } }, [{ from: 1, id: 'b' }]), {});
  assert.deepEqual(snapshotContexts(null), {});
  assert.equal(mergeLayout(null, {}), 0);
});

test('resultText: reopen/skip/fail counts and the first failure reason', () => {
  assert.equal(resultText(null), '没有需要恢复的终端');
  assert.equal(resultText({ restored: [{}, {}], skipped: [], failed: [] }), '已恢复 2 个');
  assert.equal(resultText({ restored: [{}], skipped: [{}, {}], failed: [{}] }), '已恢复 1 个，跳过 2 个，失败 1 个');
  // FT149-03: picks that left the offer between the confirm and the click.
  assert.equal(resultText({ restored: [{}], skipped: [], failed: [], gone: ['r2'] }), '已恢复 1 个，1 个已不在可续接列表');
  assert.equal(resultText({ restored: [], skipped: [], failed: [{ error: '原目录不可用' }] }), '失败 1 个：原目录不可用');
  assert.equal(resultText({ restored: [], skipped: [{}, {}], failed: [] }), '跳过 2 个');
});

test('agents still running after ptyd died are reported, not reopened', async () => {
  const M = await import('../../js/restore-model.js');
  const s = M.summary({ count: 2, terminals: [{ id: 'a', kind: 'agent', running: true }, { id: 'b', kind: 'shell' }] });
  assert.ok(s.detail.includes('1 个 Agent 仍在运行'), s.detail);
  assert.ok(M.resultText({ restored: [{}], skipped: [{ reason: 'running' }], failed: [] }).includes('1 个仍在运行'));
});

test('resultDetail: the original text of the failure resultText names (err_proto)', () => {
  const res = { restored: [], failed: [{ from: 'a', error: '' }, { from: 'b', error: '没有执行权限：/u/bin/claude', detail: 'fork/exec /u/bin/claude: permission denied', code: 'exec_permission' }] };
  assert.equal(resultText(res), '失败 2 个：没有执行权限：/u/bin/claude');
  assert.equal(resultDetail(res), 'fork/exec /u/bin/claude: permission denied');
  assert.equal(resultDetail({ failed: [{ error: 'x' }] }), '');
  assert.equal(resultDetail(null), '');
});

test('heldTerminal: the terminal a refused reopen names, or none', () => {
  assert.equal(heldTerminal(null), '');
  assert.equal(heldTerminal({ failed: [{ from: 'a', error: 'x' }] }), '');
  assert.equal(heldTerminal({ failed: [{ from: 'a', error: 'x' }, { from: 'b', error: '已在 Argo 的某个终端里打开', terminal: 't9' }] }), 't9');
});

// FT166-02: the bar also offers the Agents a ptyd restart ended when there is
// no restore list; with both, one bar names both and 「恢复」 does both.
test('the bar: restore list, ended Agents, both, or nothing', () => {
  const ended = { count: 2, agents: [{ run: 'r1', title: 'lead', reason: 'ptyd_restart' }, { run: 'r2', profile: 'Codex', reason: 'ptyd_restart' }] };
  const none = { count: 0, agents: [] };
  assert.equal(barState({ count: 0, terminals: [] }, none), null);
  assert.equal(barState(null, null), null, 'a failed read shows nothing');
  const r = barState(offer, none);
  assert.deepEqual([r.mode, r.label, r.detail], ['restore', '上次有 3 个终端/Agent', '1 个 Agent、2 个终端']);
  const e = barState({ count: 0, terminals: [] }, ended);
  assert.deepEqual([e.mode, e.label, e.names, e.primary], ['ended', '2 个 Agent 因 ptyd 重启结束', 'lead、Codex', '全部续接']);
  const b = barState(offer, ended);
  assert.deepEqual([b.mode, b.label, b.primary], ['both', '上次有 3 个终端/Agent', '恢复']);
  assert.match(b.detail, /另有 2 个 Agent 可续接$/);
  assert.equal(barState(offer, null).mode, 'restore', 'ended unread: the list alone');
});

// FT166-01: 「选择…」 lists every offered terminal; 「只选 Agent」 leaves the
// shells and the Agents that are still running (they are not reopened).
test('choices name each terminal, its kind, where it ran and what comes back', () => {
  const list = [
    { id: 'a1', kind: 'agent', title: 'lead', profile: 'Claude Code', session: 's-1', cwd: '/h/proj/web/' },
    { id: 'a2', kind: 'agent', profile: 'Codex', cwd: '/h/proj' },
    { id: 'a3', kind: 'agent', title: 'old', profile: 'Claude Code', session: 's-3', running: true, cwd: '/h/x' },
    { id: 's1', kind: 'shell', cwd: '/h/proj/sub' },
    { kind: 'shell' }, // no id: not offerable
  ];
  assert.deepEqual(choiceRows(list), [
    { id: 'a1', name: 'lead', kind: 'agent', where: 'web', running: false, note: 'Claude Code · 续接原会话' },
    { id: 'a2', name: 'Codex', kind: 'agent', where: 'proj', running: false, note: 'Codex · 新会话' },
    { id: 'a3', name: 'old', kind: 'agent', where: 'x', running: true, note: 'Claude Code · 仍在运行，不会重开' },
    { id: 's1', name: 'sub', kind: 'shell', where: 'sub', running: false, note: '' },
  ]);
  assert.deepEqual(agentChoices(choiceRows(list)), ['a1', 'a2']);
});

test('the ended body carries only the chosen runs and the dismissal', () => {
  assert.deepEqual(endedBody('w1'), { ws: 'w1' });
  assert.deepEqual(endedBody('w1', { runs: ['r1'], dismiss: true }), { ws: 'w1', runs: ['r1'], dismiss: true });
  for (const runs of [undefined, []]) assert.throws(() => endedBody('w1', { runs, dismiss: true }), /没有要忽略的 Agent/);
  assert.deepEqual(endedBody('w1', { runs: ['r1', 'r1', 'r2'] }), { ws: 'w1', runs: ['r1', 'r2'] });
  assert.throws(() => endedBody(''), /缺少工作区/);
  assert.throws(() => endedBody('w1', { runs: [''] }), /Agent 不合法/);
});

test('pendingCounts: offered terminals per workspace, malformed entries skipped', () => {
  const view = { terminals: [{ id: 'a', ws: 'w1' }, { id: 'b', ws: 'w1' }, { id: 'c', ws: 'w2' }, { id: 'd' }, { ws: 'w3' }, null] };
  assert.deepEqual([...pendingCounts(view)], [['w1', 2], ['w2', 1]]);
  assert.equal(pendingCounts(null).size, 0);
});

test('mergePending: per workspace the read sent last wins', () => {
  const all = (at, pairs, prev) => mergePending(prev, at, new Map(pairs), null);
  const n = (m) => Object.fromEntries([...m].map(([ws, v]) => [ws, v.n]));
  // An all-workspace read sent at 1; the bar dismissed w1 and re-read it (sent
  // at 2, nothing left) before the older read landed with w1's old count.
  let m = all(0, [['w1', 3], ['w2', 1]]);
  m = mergePending(m, 2, new Map(), 'w1');
  m = all(1, [['w1', 3], ['w2', 2]], m);
  assert.deepEqual(n(m), { w1: 0, w2: 2 });
  // A ws-scoped read touches only its workspace; a later all-read clears a
  // workspace that left the list.
  m = mergePending(m, 3, new Map([['w2', 5]]), 'w3');
  assert.deepEqual(n(m), { w1: 0, w2: 2, w3: 0 });
  assert.deepEqual(n(all(4, [['w1', 1]], m)), { w1: 1, w2: 0, w3: 0 });
});
