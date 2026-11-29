// node --test web/dev/test/ — 「切换默认 CLI」 (status-bar account switch,
// web/js/profile-switch-model.js): which engines offer a switch, what the
// default is, and which running Agents a switch leaves behind.
import test from 'node:test';
import assert from 'node:assert/strict';
import { groupProfiles, rememberCLI } from '../../js/clis.js';
import {
  switchGroups, runningCounts, barState, pickRows, switchRows, plan,
  affectedHeader, actionLabel, confirmHeader, confirmLabel,
} from '../../js/profile-switch-model.js';
import { batchText } from '../../js/restart-model.js';

const P = (name, engine, extra = {}) => ({ name, engine, command: name.toLowerCase(), available: true, source: 'path', hidden: false, ...extra });
const CATALOG = [P('claude', 'claude'), P('dscc', 'claude'), P('codex', 'codex'), P('gemini', 'other'), P('aider', 'other')];

test('only an engine with two or more usable CLIs that restart in place offers a switch', () => {
  const groups = switchGroups(CATALOG, []);
  assert.deepEqual(groups.map((g) => [g.engine, g.header, g.options.map((p) => p.name)]), [['claude', 'Claude 系', ['claude', 'dscc']]]);
  // Codex gets its own entry once it has a second CLI; the 其他 group never does.
  const both = switchGroups([...CATALOG, P('codex-alt', 'codex')], []);
  assert.deepEqual(both.map((g) => g.engine), ['claude', 'codex']);
  // Hidden and uninstalled CLIs are not choices: one left means nothing to switch.
  assert.deepEqual(switchGroups([P('claude', 'claude'), P('dscc', 'claude', { hidden: true })], []), []);
  assert.deepEqual(switchGroups([P('claude', 'claude'), P('dscc', 'claude', { available: false, source: 'config' })], []), []);
  assert.deepEqual(switchGroups([], []), []);
  assert.deepEqual(switchGroups(null, []), []);
});

test('the default is the CLI the ＋ menu leads its group with, and switching is putting one first', () => {
  const recentOf = (names) => names;
  for (const recent of [[], ['dscc'], ['codex', 'dscc', 'claude'], ['gemini']]) {
    const menuHead = groupProfiles(CATALOG, recentOf(recent)).find((g) => g.engine === 'claude').items[0];
    assert.equal(switchGroups(CATALOG, recent)[0].current.name, menuHead.name, JSON.stringify(recent));
  }
  assert.equal(switchGroups(CATALOG, [])[0].current.name, 'claude');
  assert.equal(switchGroups(CATALOG, rememberCLI([], 'dscc'))[0].current.name, 'dscc');
  // A launch of the other CLI moves the default too: it is the same list.
  assert.equal(switchGroups(CATALOG, rememberCLI(rememberCLI([], 'dscc'), 'claude'))[0].current.name, 'claude');
  // The default is never a CLI that cannot start.
  const broken = [P('claude', 'claude', { available: false, source: 'config' }), P('dscc', 'claude'), P('third', 'claude')];
  assert.equal(switchGroups(broken, ['claude'])[0].current.name, 'dscc');
});

test('the status bar item names each switchable engine\'s default and hides when there is none', () => {
  const label = (name) => ({ claude: 'Claude Code' }[name] || name);
  const one = barState(switchGroups(CATALOG, ['dscc']), label);
  assert.equal(one.text, 'dscc');
  assert.deepEqual(one.items, [{ engine: 'claude', name: 'dscc', text: 'dscc' }]);
  assert.equal(one.title, '新建 Agent 默认用的 CLI（点击切换）\nClaude 系：dscc');
  const two = barState(switchGroups([...CATALOG, P('codex-alt', 'codex')], []), label);
  assert.equal(two.text, 'Claude Code · codex');
  assert.equal(barState([], label), null);
});

test('running Agents are counted per CLI; closed terminals do not count', () => {
  const counts = runningCounts([
    { profile: 'claude', terminal: 't1' }, { profile: 'claude', terminal: 't2' }, { profile: 'dscc', terminal: 't3' }, { profile: 'dscc', terminal: '' }, null,
  ]);
  assert.deepEqual([...counts], [['claude', 2], ['dscc', 1]]);
});

test('menu rows: a radio per CLI with the default checked, running counts and greyed missing ones', () => {
  const catalog = [...CATALOG, P('ghost', 'claude', { available: false, source: 'config' })];
  const [group] = switchGroups(catalog, ['dscc']);
  const rows = pickRows(group, new Map([['dscc', 2], ['claude', 1]]), (n) => n.toUpperCase());
  assert.deepEqual(rows.map((r) => [r.id, r.label, r.checked, r.disabled, r.sub]), [
    ['cli:dscc', 'DSCC', true, false, '2 个在跑'],
    ['cli:claude', 'CLAUDE', false, false, '1 个在跑'],
    ['cli:ghost', 'GHOST', false, true, '不可用'],
  ]);
});

const card = (run, extra = {}) => ({ run, engine: 'claude', terminal: 't-' + run, state: 'done', title: '', ws: 'w1', profile: 'claude', ...extra });
const ROW = (run, extra = {}) => ({ run, from: 'claude', ok: true, ...extra });

test('affected Agents: idle ones start ticked, busy ones do not, the ones that cannot switch say why', () => {
  const check = { to: 'dscc', engine: 'claude', agents: [
    ROW('r-far', { ok: false, why: 'dscc 的会话目录（/a）和这个 Agent 的（/b）不同' }),
    ROW('r-working'), ROW('r-waiting'), ROW('r-idle'), ROW('r-gone'),
  ] };
  const cards = [card('r-far'), card('r-working', { state: 'working', title: '跑迁移' }), card('r-waiting', { state: 'waiting' }), card('r-idle', { title: '修登录' })];
  const rows = switchRows(check, cards, { label: (n) => n.toUpperCase(), wsName: (id) => (id === 'w1' ? '工作区一' : '') });
  assert.deepEqual(rows.map((r) => [r.run, r.name, r.ok, r.busy, r.checked, r.sub]), [
    ['r-idle', '修登录', true, '', true, '空闲 · CLAUDE'],
    ['r-working', '跑迁移', true, 'working', false, '正在运行 · CLAUDE'],
    ['r-waiting', 'CLAUDE', true, 'waiting', false, '在等你回答 · CLAUDE'],
    ['r-far', 'CLAUDE', false, '', false, '不能换 · CLAUDE'],
    ['r-gone', 'CLAUDE', false, '', false, '不能换 · CLAUDE'],
  ]);
  assert.match(rows[0].title, /修登录 · 现在用 CLAUDE\n工作区一/);
  assert.match(rows[1].title, /正在运行这一轮：重启前要确认/);
  assert.equal(rows.find((r) => r.run === 'r-far').why, 'dscc 的会话目录（/a）和这个 Agent 的（/b）不同');
  assert.equal(rows.find((r) => r.run === 'r-gone').why, '它的终端已经关闭');
});

test('an Agent without a terminal, or of an engine that cannot restart, cannot be ticked', () => {
  const rows = switchRows({ agents: [ROW('a'), ROW('b')] }, [card('a', { terminal: '' }), card('b', { engine: 'other' })]);
  assert.deepEqual(rows.map((r) => [r.run, r.ok]), [['a', false], ['b', false]]);
  assert.deepEqual(switchRows(null, []), []);
  assert.deepEqual(switchRows({ agents: [] }, [card('x')]), []);
});

test('the plan is the ticked rows that can switch; the busy ones among them are asked about', () => {
  const rows = switchRows({ agents: [ROW('a'), ROW('b'), ROW('c'), ROW('d', { ok: false, why: 'x' })] },
    [card('a'), card('b', { state: 'working' }), card('c', { state: 'waiting' }), card('d')]);
  const none = plan(rows, new Set());
  assert.deepEqual([none.list, none.busy], [[], []]);
  const all = plan(rows, new Set(['a', 'b', 'c', 'd']));
  assert.deepEqual(all.list.map((r) => r.run), ['a', 'b', 'c']); // d cannot switch, even ticked
  assert.deepEqual(all.busy.map((r) => r.run), ['b', 'c']);
  assert.deepEqual(plan(rows, new Set(['a'])).busy, []);
});

test('texts', () => {
  assert.equal(affectedHeader(3, 'dscc'), '默认已切到 dscc；3 个 Agent 还在用别的 CLI');
  assert.equal(actionLabel(0), '重启所选');
  assert.equal(actionLabel(2), '重启所选（2）');
  assert.equal(confirmHeader(2), '2 个 Agent 还在忙，确认重启吗');
  assert.equal(confirmLabel(3), '仍然重启 3 个');
});

test('a switch restart batch says which CLI the Agents are on now', () => {
  assert.equal(batchText([{ res: {} }, { res: {} }], 'dscc').text, '已在 dscc 上重启 2 个 Agent，接着原会话');
  assert.equal(batchText([{ res: {} }]).text, '已重启 1 个 Agent，接着原会话');
  assert.deepEqual(batchText([{ res: {} }, { busy: true }, { error: '「A」会话目录不同' }], 'dscc'),
    { text: '已在 dscc 上重启 1 个 Agent，接着原会话，1 个正在运行这一轮，没有重启，1 个失败：「A」会话目录不同', kind: 'err' });
});
