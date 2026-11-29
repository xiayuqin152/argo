// node --test web/dev/test/ — quickcommands-model.js (docs/api.md v1.29):
// merging global/Project lists, fuzzy search, cwd selection, the Agent-TUI
// confirmation branch and the exact bytes a shell preset types.
import test from 'node:test';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import { runNodeTests } from './support/node-test-child.mjs';
import {
  MENU_MAX, mergeCommands, matchCommand, searchCommands, resolveCwd,
  needsAgentConfirm, runningCommand, shellInput, menuSlice, commandDetail, isMessage, launchCommands,
  suggestCommands, wantsSuggestions, suggestionDraft, parseRecent, recordUse, paletteRows, RECENT_MAX,
  blockedNotice, blockedText, isRecipe, recipeVarNames,
} from '../../js/quickcommands-model.js';

const shell = (name, extra = {}) => ({ id: name, name, kind: 'shell', command: 'make check', appendEnter: true, cwd: { kind: 'project' }, target: 'current', ...extra });
const agent = (name, extra = {}) => ({ id: name, name, kind: 'agent', cli: 'Claude Code', prompt: '', cwd: { kind: 'project' }, target: 'new', ...extra });

test('quick-command overlays share shortcut ownership, IME guards and focus handoffs', async () => {
  await runNodeTests(['--experimental-vm-modules', '--test', '--test-concurrency=1',
    fileURLToPath(new URL('./quickcommands-overlay.vm.mjs', import.meta.url))], {
    timeout: 15000,
    expectedNames: [
      'control: standalone quick palette keeps its IME confirm and escape',
      'negative: one Escape closes only the top overlay and returns focus to lower input',
      'floating palette keeps query and IME on an unrelated terminal update',
    ],
  });
});

test('quick-command menu refresh updates same-name actions while keeping selection', async () => {
  await runNodeTests(['--experimental-vm-modules', '--test', '--test-concurrency=1',
    fileURLToPath(new URL('./quickcommands-menu-refresh.vm.mjs', import.meta.url))], {
    timeout: 15000,
    expectedNames: [
      'same-label shell refresh updates the actual menu callback without moving focus',
      'same-label agent refresh replaces an opening prompt even when every visible field is equal',
      'failed provider keeps the cached menu usable and unchanged refreshes do not redraw it',
      'a closed menu stays retired when its provider answers',
    ],
  });
});

test('mergeCommands: the Project list comes first and each item says its scope', () => {
  const merged = mergeCommands([shell('全局')], [agent('项目')]);
  assert.deepEqual(merged.map((x) => [x.name, x.scope]), [['项目', 'project'], ['全局', 'global']]);
  assert.deepEqual(mergeCommands(undefined, undefined), []);
});

test('matchCommand/searchCommands: name first, then the shell line or CLI; order stays stable', () => {
  assert.ok(matchCommand(shell('跑单测'), '单测'));
  assert.ok(matchCommand(shell('build', { command: 'make test-all' }), 'test-all'));
  assert.equal(matchCommand(shell('build'), 'zzz'), null);
  const list = [shell('alpha', { command: 'echo x' }), shell('beta', { command: 'echo x' }), agent('gamma')];
  assert.deepEqual(searchCommands(list, '').map((x) => x.name), ['alpha', 'beta', 'gamma']);
  assert.deepEqual(searchCommands(list, 'mm').map((x) => x.name), ['gamma']);
  assert.deepEqual(searchCommands(list, 'zzz').map((x) => x.name), []);
  assert.deepEqual(searchCommands(list, 'et').map((x) => x.name), ['beta']);
  assert.equal(commandDetail(agent('a', { prompt: 'go' })), 'Claude Code · 带开场 prompt');
  assert.equal(commandDetail(shell('a', { command: 'make\n  check' })), 'make check');
});

test('resolveCwd: project default, explicit directory and the current terminal', () => {
  const opts = { projectPath: '/repo', terminalCwd: '/repo/sub' };
  assert.equal(resolveCwd(shell('a'), opts), '/repo');
  assert.equal(resolveCwd(shell('a', { cwd: { kind: 'current' } }), opts), '/repo/sub');
  assert.equal(resolveCwd(shell('a', { cwd: { kind: 'path', path: '/repo/x' } }), opts), '/repo/x');
  assert.equal(resolveCwd(shell('a', { cwd: { kind: 'current' } }), { projectPath: '/repo', terminalCwd: '' }), '');
  assert.equal(resolveCwd(shell('a'), {}), '');
});

test('needsAgentConfirm: only a shell command aimed at a current-window Agent TUI asks', () => {
  assert.equal(needsAgentConfirm(shell('a'), { agent: true }), true);
  assert.equal(needsAgentConfirm(shell('a'), { unmanagedEngine: 'codex' }), true);
  assert.equal(needsAgentConfirm(shell('a'), { agent: false }), false);
  assert.equal(needsAgentConfirm(shell('a'), null), false);
  assert.equal(needsAgentConfirm(shell('a', { target: 'new' }), { agent: true }), false);
  assert.equal(needsAgentConfirm(agent('a'), { agent: true }), false);
});

test('shellInput: existing paste rules; Enter follows appendEnter', () => {
  assert.deepEqual(shellInput(shell('a')), { data: 'make check\r', submit: false });
  assert.deepEqual(shellInput(shell('a', { appendEnter: false })), { data: 'make check', submit: false });
  assert.deepEqual(shellInput(shell('a'), { bracketedMode: true }), { data: '\x1b[200~make check\x1b[201~\r', submit: false });
  assert.equal(shellInput(shell('a', { command: 'a\x1b[201~b' })).data, 'ab\r'); // cannot end a paste early (FT59-05: the whole sequence goes)
  assert.equal(shellInput(shell('a', { command: '  ' })).data, '');
});

test('shellInput: an Agent TUI gets the paste alone; argo presses Enter after the CLI\'s wait (ED-1)', () => {
  assert.deepEqual(shellInput(shell('a'), { agent: true }), { data: '\x1b[200~make check\x1b[201~', submit: true });
  assert.deepEqual(shellInput(shell('a', { appendEnter: false }), { agent: true }), { data: '\x1b[200~make check\x1b[201~', submit: false });
});

test('menuSlice: four visible rows, the rest behind 更多…', () => {
  const all = Array.from({ length: MENU_MAX + 2 }, (_, i) => shell('c' + i));
  const { visible, more } = menuSlice(all);
  assert.equal(visible.length, MENU_MAX);
  assert.equal(more.length, 2);
  const one = shell('one');
  assert.deepEqual(menuSlice([one]), { visible: [one], more: [] });
  assert.deepEqual(menuSlice([], 4), { visible: [], more: [] });
});

test('runningCommand uses the newest shell block, without a network request', () => {
  const blocks = (...entries) => ({ recs: new Map(entries.map(([seq, state, command]) => [seq, { b: { state, command } }])) });
  assert.equal(runningCommand(blocks([1, 'done', 'old'], [2, 'running', 'sleep 30'])), 'sleep 30');
  assert.equal(runningCommand(blocks([2, 'prompt', ''], [1, 'running', 'old'])), null);
  assert.equal(runningCommand(blocks([1, 'running', 'old'], [2, 'done', 'done'])), null);
  assert.equal(runningCommand(blocks()), null);
  assert.equal(runningCommand(undefined), null);
  assert.equal(runningCommand(blocks([1, 'running', 'x'.repeat(100)])), 'x'.repeat(80));
  assert.equal(runningCommand(blocks([1, 'running', '  '])), '命令');
});

test('message kind: detail and search use the text; the ＋ menu lists only launches', () => {
  const msg = { id: 'm', name: '自检', kind: 'message', text: '按 P7\n  自检后再汇报', target: 'current' };
  assert.equal(commandDetail(msg), '按 P7 自检后再汇报');
  assert.ok(matchCommand(msg, '汇报'));
  assert.equal(isMessage(msg), true);
  assert.deepEqual(launchCommands([shell('s'), msg, agent('a')]).map((x) => x.id), ['s', 'a']);
});

// ---------- FT32-04 suggestions from command blocks ----------
const DAY = 86400e3, NOW = Date.parse('2026-11-06T12:00:00Z');
const block = (command, { exit = 0, ago = DAY, state = 'done', cwd = '/repo' } = {}) => ({ state, exit, command, cwd, started: new Date(NOW - ago).toISOString() });

test('suggestCommands: ≥3 successful runs in 7 days, newest cwd, existing and failed ones left out', () => {
  const blocks = [
    ...[1, 2, 3, 4].map((d) => block('go test ./internal/server/...', { ago: d * DAY, cwd: d === 1 ? '/repo/sub' : '/repo' })),
    ...[1, 2, 3].map(() => block('  ./mac/build.sh  ')),
    ...[1, 2, 3].map(() => block('make check')), // already a quick command
    ...[1, 2, 3].map(() => block('false', { exit: 1 })),
    block('ls *.go [ab]?'), block('ls *.go [ab]?'), // twice only
    ...[1, 2].map(() => block('old', { ago: 8 * DAY })), block('old'),
    ...[1, 2, 3].map(() => block('sleep 9', { state: 'running', exit: undefined })),
    ...[1, 2, 3].map(() => block('', {})),
    ...[1, 2, 3].map(() => ({ state: 'done', exit: 0, command: 'no time' })),
  ];
  const got = suggestCommands(blocks, { now: NOW, existing: [shell('s', { command: ' make check ' })] });
  assert.deepEqual(got.map((x) => [x.command, x.count, x.cwd]), [['go test ./internal/server/...', 4, '/repo/sub'], ['./mac/build.sh', 3, '/repo']]);
  const many = Array.from({ length: 7 }, (_, i) => [1, 2, 3].map(() => block('cmd' + i))).flat();
  assert.equal(suggestCommands(many, { now: NOW }).length, 5);
  assert.deepEqual(suggestCommands([], { now: NOW }), []);
});

test('wantsSuggestions / suggestionDraft: fewer than three launches; the draft only fills the form', () => {
  assert.equal(wantsSuggestions([]), true);
  assert.equal(wantsSuggestions([shell('a'), agent('b'), { id: 'm', kind: 'message', text: 'x' }]), true, 'messages do not count');
  assert.equal(wantsSuggestions([shell('a'), shell('b'), agent('c')]), false);
  const long = '测'.repeat(39) + '😀😀 tail';
  const d = suggestionDraft({ command: long, cwd: '/repo/sub' }, '/repo');
  assert.equal(d.name, '测'.repeat(39) + '😀…', 'the name is cut on code points, never inside a surrogate pair');
  assert.deepEqual([d.command, d.cwd, d.appendEnter, d.target], [long, { kind: 'path', path: '/repo/sub' }, true, 'current']);
  assert.deepEqual(suggestionDraft({ command: 'make', cwd: '/repo' }, '/repo').cwd, { kind: 'project' });
  assert.deepEqual(suggestionDraft({ command: 'make' }, '/repo').cwd, { kind: 'project' });
});

// ---------- FT43-04 recently used ----------
test('parseRecent / recordUse: id → time, newest first, capped, bad shapes rejected', () => {
  assert.deepEqual(parseRecent({ a: 3, b: 'x', c: 9, '': 1 }), new Map([['c', 9], ['a', 3]]));
  for (const bad of [null, [], 'x', 5]) assert.equal(parseRecent(bad), null);
  let r = new Map();
  for (let i = 0; i < RECENT_MAX + 5; i++) r = recordUse(r, 'id' + i, i);
  assert.equal(r.size, RECENT_MAX);
  assert.deepEqual([...r.keys()].slice(0, 2), ['id' + (RECENT_MAX + 4), 'id' + (RECENT_MAX + 3)]);
  r = recordUse(r, 'id10', 1000);
  assert.equal([...r.keys()][0], 'id10');
});

test('paletteRows: empty query puts up to three recent ones on top and keeps the full list in order; a query breaks ties by use', () => {
  const items = ['a', 'b', 'c', 'd', 'e'].map((n) => shell(n, { command: 'echo same' }));
  const recent = new Map([['d', 50], ['gone', 40], ['b', 30], ['e', 20], ['a', 10]]);
  const rows = paletteRows(items, '', recent);
  assert.deepEqual(rows.map((r) => (r.recent ? '*' : '') + r.item.id), ['*d', '*b', '*e', 'a', 'b', 'c', 'd', 'e']);
  assert.deepEqual(paletteRows(items, '', new Map()).map((r) => r.item.id), ['a', 'b', 'c', 'd', 'e']);
  // Same score for every item (the shell line matches): use order, then the list order.
  assert.deepEqual(paletteRows(items, 'same', recent).map((r) => r.item.id), ['d', 'b', 'e', 'a', 'c']);
  assert.ok(paletteRows(items, 'same', recent).every((r) => !r.recent));
});

test('blockedNotice: the button of a refused quick command; the queue only where it holds the command (FT142-02, BG205-01)', () => {
  for (const [code, ctx, action, label] of [
    ['dialog', { run: 'r1', state: 'waiting' }, 'queue', '答完后自动发'],
    ['dialog', { run: 'r1', state: 'working' }, 'queue', '答完后自动发'],
    // The queue would deliver now, into the dialog the screen shows.
    ['dialog', { run: 'r1', state: 'done' }, 'focus', '去处理'],
    ['dialog', {}, 'focus', '去处理'],
    // The paste is in the box: never invite a second send.
    ['dialog_enter', { run: 'r1', state: 'waiting' }, 'focus', '去处理'],
    // No dialog seen (screen unreadable, CLI off its input box): look at it.
    ['guard', { run: 'r1', state: 'waiting' }, 'focus', '去处理'],
  ]) assert.deepEqual(blockedNotice(code, ctx), { action, label }, `${code} ${JSON.stringify(ctx)}`);
  assert.equal(blockedNotice('', {}), null);
});

test('blockedText: Argo\'s reason as it is, after the command it refused (BG205-01)', () => {
  const why = '读不到终端画面（screen op failed），常用命令没有发送；请先在终端里看一下';
  assert.equal(blockedText(shell('a', { command: '/compact' }), why), `常用命令「/compact」：${why}`);
  assert.equal(blockedText(shell('a', { command: 'x'.repeat(60) }), why), `常用命令「${'x'.repeat(39)}…」：${why}`);
});

// FT144-02: a suggestion is not pinned to the last task worktree it ran in.
test('suggestionDraft directory: one plain directory keeps it; several directories or a task worktree run in the current terminal', () => {
  const task = ['/w/pack/wt/fix-card', '/w/pack/wt/fix-skip'];
  const runs = (...cwds) => suggestCommands(cwds.map((cwd) => block('make test', { cwd })), { now: NOW, min: 1 })[0];
  const draft = (s) => suggestionDraft(s, '/w/pack/main', { taskRoots: task });
  assert.deepEqual(draft(runs('/w/pack/main/tools', '/w/pack/main/tools')).cwd, { kind: 'path', path: '/w/pack/main/tools' });
  assert.equal(draft(runs('/w/pack/main/tools')).note, '');
  assert.deepEqual(draft(runs('/w/pack/main')).cwd, { kind: 'project' });
  const two = draft(runs('/w/pack/wt/fix-card', '/w/pack/wt/fix-skip/sub', '/w/pack/wt/fix-card'));
  assert.deepEqual(two.cwd, { kind: 'current' });
  assert.equal(two.note, '这条命令在 2 个目录里跑过：fix-card、fix-skip');
  const inTask = draft(runs('/w/pack/wt/fix-skip'));
  assert.deepEqual(inTask.cwd, { kind: 'current' }, 'a task worktree goes away with its task');
  assert.equal(inTask.note, '这条命令在 1 个目录里跑过：fix-skip');
  const many = draft(runs('/a/x*[1]', '/b/x2', '/c/x3', '/d/x4'));
  assert.equal(many.note, '这条命令在 4 个目录里跑过：x*[1]、x2、x3 等');
  assert.deepEqual(draft(runs('/w/pack/wt/fix-cardX')).cwd, { kind: 'path', path: '/w/pack/wt/fix-cardX' }, 'a root is matched on a directory boundary');
});

// feat/agent-recipes: an agent item whose prompt carries {vars} is a recipe.
test('recipeVarNames / isRecipe / commandDetail identify templated agent prompts', () => {
  assert.deepEqual(recipeVarNames('修 {branch} 上 {branch} 的 {file}'), ['branch', 'file']);
  assert.deepEqual(recipeVarNames('plain prompt'), []);
  assert.deepEqual(recipeVarNames('{BRANCH} literal'), []);
  const recipe = agent('修检查', { prompt: '看 {mr} 和 {selection}' });
  assert.equal(isRecipe(recipe), true);
  assert.equal(isRecipe(agent('普通', { prompt: 'no vars' })), false);
  assert.equal(isRecipe(shell('s')), false);
  assert.equal(isRecipe(agent('空')), false);
  const detail = commandDetail(recipe);
  assert.ok(detail.includes('配方 {mr} {selection}'), detail);
  assert.ok(commandDetail(agent('普通', { prompt: 'go' })).includes('带开场 prompt'));
});
