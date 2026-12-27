// 「资源」 tab model (U166): rows, sparkline history, platform notes, space summary.
import test from 'node:test';
import assert from 'node:assert/strict';
import { procsFeed, procRows, spaceSummary, notes, cpuText, SPARK_POINTS, argoParts, endConfirmation } from '../../js/hostprocs-model.js';
import { registerRelease, releaseBackground, releaseText, releaseKinds, _resetRelease } from '../../js/release-background.js';

const MB = 1024 ** 2, GB = 1024 ** 3;
const answer = (n, over = {}) => ({
  at: new Date(Date.UTC(2026, 10, 6, 2, 0, n * 5)).toISOString(), spanSec: n ? 5 : 0, cpus: 8,
  total: { cpu: n ? 92 : null, rss: 1500 * MB, processes: 9 },
  workspaces: [{ id: 'ws1', name: '前端', project: 'app', cpu: n ? 90 : null, rss: 500 * MB, processes: 4,
    items: [{ kind: 'agent', id: 'term-agent', run: 'run-1', pid: 101, start: 'start-agent', name: 'Claude', cpu: n ? 80 : null, rss: 400 * MB, processes: 2 }, { kind: 'terminal', id: 'term-shell', pid: 102, start: 'start-shell', name: 'bash', cpu: n ? 10 : null, rss: 100 * MB, processes: 2 }] }],
  shared: { id: 'shared', name: '共用', cpu: n ? 2 : null, rss: 1000 * MB, processes: 5, items: [{ kind: 'vscode', name: 'VS Code（所有工作区共用）', cpu: n ? 2 : null, rss: GB, processes: 5 }] },
  other: { id: 'other', name: '其他', cpu: null, rss: 0, processes: 0, items: [] },
  unsupported: ['browser'], ...over,
});

test('rows: total, workspaces then 共用, empty 其他 left out, per-core CPU text', () => {
  const v = procRows(answer(1), {});
  assert.deepEqual(v.total, { cpu: '92.0%', rss: '1.5 GB', processes: 9, cpus: 8 });
  assert.deepEqual(v.rows.map((r) => r.name), ['前端', '共用']);
  assert.deepEqual(v.rows[0].items.map((i) => `${i.kind} ${i.name} ${i.cpu} ${i.rss}`), ['Agent Claude 80.0% 400 MB', '终端 bash 10.0% 100 MB']);
  assert.equal(v.first, false);
  assert.equal(procRows(answer(0), {}).first, true, 'first read: memory only, CPU next poll');
  assert.equal(procRows(answer(0), {}).rows[0].items[0].cpu, '—');
  assert.deepEqual([cpuText(250.4), cpuText(0), cpuText(null)], ['250%', '0.0%', '—']);
  assert.equal(procRows(null, {}), null);
});

test('resource identities drive end actions; orphans are separate and shared processes are protected', () => {
  const a = answer(1);
  a.workspaces[0].items.push(
    { kind: 'task', id: 'task-1', pid: 103, start: 'task-start', name: '构建', cpu: 2, rss: 20, processes: 1 },
    { kind: 'terminal', id: 'stale-no-start', pid: 104, name: '身份不全', cpu: 1, rss: 10, processes: 1 },
    { kind: 'agent', id: 'agent-no-run', pid: 105, start: 'x', name: '缺 run', cpu: 1, rss: 10, processes: 1 });
  a.shared.items.push({ kind: 'loomd', name: 'loomd', cpu: 1, rss: 50, processes: 1 });
  a.other = { id: 'other', name: '其他', cpu: 1, rss: 30, processes: 2, items: [
    { kind: 'terminal', id: 'orphan-1', ws: 'deleted-ws', pid: 201, start: 'orphan-start', orphan: true, name: '遗留 shell', cpu: 1, rss: 20, processes: 1 },
    { kind: 'agent', id: 'not-orphan', run: 'run-x', pid: 202, start: 'agent-start', orphan: true, name: '不能批量清理的 Agent', cpu: 0, rss: 10, processes: 1 },
  ] };
  const v = procRows(a, {});
  const wsItems = v.rows[0].items;
  assert.deepEqual(wsItems.slice(0, 3).map((it) => [it.kindKey, it.id, it.run, it.canEnd]), [
    ['agent', 'term-agent', 'run-1', true], ['terminal', 'term-shell', '', true], ['task', 'task-1', '', true],
  ]);
  assert.equal(wsItems.find((it) => it.id === 'stale-no-start').canEnd, false, '没有启动时间不能结束');
  assert.equal(wsItems.find((it) => it.id === 'agent-no-run').canEnd, false, 'Agent 必须有 run id');
  assert.ok(v.rows.flatMap((r) => r.items).filter((it) => ['vscode', 'loomd'].includes(it.kindKey)).every((it) => !it.canEnd), '共享进程没有结束动作');
  assert.deepEqual(v.orphans.map((it) => it.id), ['orphan-1'], '孤儿判定只接收普通终端');
  assert.equal(v.orphans[0].workspace, '原工作区 deleted-ws（已失效）');
  assert.equal(v.orphans[0].canEnd, true);
  assert.ok(v.rows.flatMap((r) => r.items).every((it) => it.id !== 'orphan-1'), '孤儿不在「其他」里重复出现');

  const q = endConfirmation([wsItems[0]]);
  assert.equal(q.title, '结束Agent？');
  assert.match(q.targets[0], /Claude.*前端/);
  assert.match(q.warning, /丢失当前回合上下文/);
  const batch = endConfirmation([v.orphans[0], { ...v.orphans[0], id: 'orphan-2', name: '第二个' }]);
  assert.equal(batch.title, '结束全部 2 个孤儿终端？');
  assert.equal(batch.targets.length, 2);
  assert.match(batch.targets[1], /第二个/);
});

test('the Mac shell\'s own process joins 共用 only for the Mac host', () => {
  const argo = { cpuPercent: 3.5, rssBytes: 120 * MB };
  const mac = procRows(answer(1), {}, { argo, inShell: true });
  assert.match(mac.rows[1].items.at(-1).name, /^Argo（Mac 壳主进程，不含网页进程）$/);
  assert.equal(mac.rows[1].items.at(-1).rss, '120 MB');
  assert.equal(procRows(answer(1), {}).rows[1].items.length, 1);
});

test('what is not counted is said, per platform', () => {
  for (const [unsupported, inShell, want] of [
    [['browser'], false, [/由你的浏览器渲染/]],
    [['browser'], true, [/Mac 壳的 WebKit 网页进程.*未统计/]],
    [['browser', 'processCPU'], true, [/macOS.*不提供进程 CPU/, /WebKit/]],
    [[], false, []],
  ]) {
    const got = notes(unsupported, inShell);
    assert.equal(got.length, want.length);
    want.forEach((re, i) => assert.match(got[i], re));
  }
});

test('sparkline history: one point per poll with CPU, bounded, dropped with its row', () => {
  let st = procsFeed.initial;
  st = procsFeed.reduce(st, answer(0));
  assert.deepEqual(st.sparks.ws1, [], 'no CPU yet, no point');
  for (let n = 1; n <= SPARK_POINTS + 10; n++) st = procsFeed.reduce(st, answer(n));
  assert.equal(st.sparks.ws1.length, SPARK_POINTS);
  assert.ok(procRows(answer(1), st.sparks).rows[0].spark.series[0].values.length === SPARK_POINTS);
  st = procsFeed.reduce(st, answer(99, { workspaces: [] }));
  assert.equal(st.sparks.ws1, undefined, 'a row that left keeps no history');
});

test('space summary adds measured sizes and counts what could not be measured', () => {
  const list = { worktrees: [
    { main: true, sizeBytes: 3 * GB },
    { main: false, safe: true, stale: true, sizeBytes: GB },
    { main: false, safe: false, stale: true, sizeBytes: null, sizeNote: '文件太多，未计算' },
  ] };
  const s = spaceSummary(list, [{ bytes: 200 * MB, refs: 4 }, null, { bytes: 0, refs: 0 }], 1);
  assert.deepEqual(s, { worktrees: 3, linked: 2, stale: 1, size: '4 GB', unmeasured: 1, checkpoints: '200 MB', refs: 4, failed: 1, at: 1 });
  assert.equal(spaceSummary(null, [], 0).worktrees, 0);
});

// BG46-01: another host arrives through the Mac shell as numbers only. The
// tab still has one row per group, named by position and kind, and says why.
test('numbers-only answers get placeholder names and stable row ids', () => {
  const strip = (g) => ({ cpu: g.cpu, rss: g.rss, processes: g.processes, items: g.items.map((it) => ({ kind: it.kind, cpu: it.cpu, rss: it.rss, processes: it.processes })) });
  const a = answer(1);
  const bare = { at: a.at, spanSec: 5, cpus: 8, total: { cpu: 92, rss: a.total.rss, processes: 9 },
    workspaces: [strip(a.workspaces[0]), strip(a.workspaces[0])], shared: strip(a.shared), other: strip(a.other), unsupported: ['browser'] };
  const v = procRows(bare, {});
  assert.deepEqual(v.rows.map((r) => [r.id, r.name]), [['ws#0', '工作区 1'], ['ws#1', '工作区 2'], ['shared', '共用']]);
  assert.deepEqual(v.rows[0].items.map((i) => i.name), ['Agent', '终端']);
  assert.equal(v.anonymous, true);
  assert.ok(v.rows.flatMap((r) => r.items).every((it) => !it.canEnd), '匿名远程数字没有可执行身份');
  assert.equal(procRows(answer(1), {}).anonymous, false);
  // The sparkline history follows the same ids.
  const st = procsFeed.reduce(procsFeed.initial, bare);
  assert.deepEqual(Object.keys(st.sparks).sort(), ['other', 'shared', 'ws#0', 'ws#1']);
});

test('FT65-05: Argo\'s own parts, counted from the page', () => {
  const p = argoParts({ editors: 3, editorShown: true, tabs: 4, terminals: 12, terminalMax: 40, inShell: true });
  assert.equal(p.text, '编辑器 3 个（隐藏 2 个） · 网页标签 4 个 · 实时终端 12 个');
  assert.equal(p.hidden, 2);
  assert.match(p.title, /实时终端最多 40 个/);
  assert.match(p.title, /公开 API 拿不到这些网页进程各自的内存/);
  // No editor shown: every live one is hidden. A plain browser has no web tabs.
  const b = argoParts({ editors: 1, editorShown: false, tabs: 0, terminals: 2, terminalMax: 40, inShell: false });
  assert.equal(b.text, '编辑器 1 个（隐藏 1 个） · 实时终端 2 个');
  assert.equal(argoParts({ editors: 0, editorShown: false, tabs: 0, terminals: 0, terminalMax: 40, inShell: true }).text, '编辑器 0 个 · 网页标签 0 个 · 实时终端 0 个');
  // Native tabs (no embedded editor count passed): omit editor segment cleanly without "undefined".
  assert.equal(argoParts({ tabs: 4, terminals: 12, terminalMax: 40, inShell: true }).text, '网页标签 4 个 · 实时终端 12 个');
  assert.equal(argoParts({ tabs: 0, terminals: 2, terminalMax: 40, inShell: false }).text, '实时终端 2 个');
});

test('FT65-05: 释放后台的 runs every registered part once and says what it freed', async () => {
  _resetRelease();
  assert.deepEqual(releaseKinds(), [], 'nothing registered: the page shows no button');
  const calls = [];
  // A part that fails does not stop the others.
  registerRelease('web', { label: '网页标签', release: async () => { calls.push('web'); throw new Error('壳未响应'); } });
  registerRelease('editor', { label: '编辑器', release: async () => { calls.push('editor'); return { released: 2, kept: 1 }; } });
  const r = await releaseBackground();
  assert.deepEqual(calls, ['web', 'editor']);
  assert.equal(releaseText(r), '已释放 2 个编辑器；1 个编辑器有未保存的改动或在使用中，保留；网页标签释放失败：壳未响应');
  assert.equal(releaseText([{ label: '编辑器', released: 0, kept: 0 }]), '后台没有可释放的');
  _resetRelease();
});
