// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { cliIcon, groupProfiles, lastCLI, rememberCLI, cliLoad, checkoutNote, sameCheckoutText, UPSTREAM_WARN, sourceLabel, sessionHomeLabel, profileSubtitle, profileTitle, levelBlocked, showPermNote, PERM_NOTE_KEY } from '../../js/clis.js';

const P = (name, engine, extra = {}) => ({ name, engine, command: name.toLowerCase(), available: true, source: 'path', hidden: false, ...extra });

test('CLI icons resolve commands, display names and wrappers independently of the engine', () => {
  for (const [brand, names] of Object.entries({
    gemini: ['Gemini CLI', 'gemini', 'gemini-custom'],
    kiro: ['Kiro CLI', 'kiro-cli'],
    codex: ['Codex', 'openai', 'codex-alt'],
    claude: ['Claude Code', 'anthropic', 'claude-dev'],
    opencode: ['OpenCode'], cursor: ['cursor-agent'],
    agy: ['agy', 'Antigravity', '/bin/agy-real', 'AGY CLI', 'sandbox.agy'],
    trae: ['TraeX', 'trae-work', 'trae-ide'], kimi: ['kimi', 'Moonshot'],
    deepseek: ['DeepSeek CLI', 'dsh'], copilot: ['GitHub Copilot CLI'],
    '': ['', 'unmarked', 'stAGY', '/home/claude/bin/custom', 'toString'],
  })) {
    for (const name of names) assert.equal(cliIcon(name), brand, name);
  }
});

test('source labels are compact Chinese', () => {
  assert.equal(sourceLabel('path'), 'PATH');
  assert.equal(sourceLabel('wrapper'), '包装');
  assert.equal(sourceLabel('alias'), 'alias');
  assert.equal(sourceLabel('usage'), '使用记录');
  assert.equal(sourceLabel('config'), '手动配置');
  assert.equal(sourceLabel('detected'), '自动检测');
  assert.equal(sourceLabel(''), '');
});

test('session home labels distinguish engine defaults and explicit declarations', () => {
  assert.equal(sessionHomeLabel('/home/u/.claude', 'default'), '/home/u/.claude（默认）');
  assert.equal(sessionHomeLabel('/home/u/.codex-alt', 'declared'), '/home/u/.codex-alt（已声明）');
  assert.equal(sessionHomeLabel('', ''), '无法确定（请声明 native_home）');
});
test('＋ menu groups: Claude 系, Codex 系, 其他; recent first; hidden and broken left out', () => {
  const list = [
    P('Claude Code', 'claude'), P('Codex', 'codex'), P('OpenCode', 'other'), P('Gemini CLI', 'other'),
    P('Aider', 'other'), P('Odd', 'weird'),
    P('Hidden CC', 'claude', { hidden: true }), P('Broken CC', 'claude', { available: false }),
    P('Missing', 'codex', { available: false, source: 'config' }),
  ];
  const groups = groupProfiles(list, ['OpenCode', 'Codex', 'Claude Code']);
  assert.deepEqual(groups.map((g) => g.header), ['Claude 系', 'Codex 系', '其他']);
  assert.deepEqual(groups.map((g) => g.items.map((p) => p.name)), [
    ['Claude Code'],
    ['Codex', 'Missing'],
    ['OpenCode', 'Gemini CLI', 'Aider', 'Odd'],
  ]);
  assert.deepEqual(groupProfiles([P('Codex', 'codex')]).map((g) => g.header), ['Codex 系']);
  assert.deepEqual(groupProfiles([]), []);
});

test('recently used CLIs', () => {
  assert.deepEqual(rememberCLI(['a', 'b', 'c'], 'b'), ['b', 'a', 'c']);
  assert.deepEqual(rememberCLI([], 'x'), ['x']);
  assert.deepEqual(rememberCLI(['a', 'b', 'c'], 'd', 3), ['d', 'a', 'b']);
});

test('「再开一个」: the last startable CLI across groups (FT43-01)', () => {
  const list = [P('Claude Code', 'claude'), P('Codex', 'codex'), P('Hidden', 'codex', { hidden: true }),
    P('Gone', 'codex', { available: false, source: 'config' })];
  const cases = [
    // [recent, expected]
    [['Codex', 'Claude Code'], 'Codex'], // the Codex group sorts after Claude 系, the pick does not
    [['Gone', 'Hidden', 'Removed', 'Claude Code'], 'Claude Code'], // unavailable, hidden, no longer listed
    [['Gone'], null],
    [[], null],
  ];
  for (const [recent, want] of cases) assert.equal(lastCLI(list, recent)?.name ?? null, want, recent.join(','));
});

test('＋ 菜单副标题只保留影响选择的信息，来源和路径进悬停（OR-007）', () => {
  const claude = { name: 'Claude Code', engine: 'claude', available: true, path: '/usr/local/bin/claude', version: '2.1.289', source: 'detected' };
  assert.equal(profileSubtitle(claude), '');
  assert.equal(profileTitle(claude), '/usr/local/bin/claude · 2.1.289 · 自动检测');
  // Unavailable and "cannot be team leader" are the only subtitles.
  assert.equal(profileSubtitle({ ...claude, available: false }), '不可用');
  assert.equal(profileSubtitle({ ...claude, engine: 'other' }, true), '不支持团队 Leader');
  assert.equal(profileSubtitle({ ...claude, engine: 'other' }, false), '');
  // FT101-01: a web-search hint is shown unless a stronger reason is.
  assert.equal(profileSubtitle(claude, false, 'full', '联网搜索不可用'), '联网搜索不可用');
  assert.equal(profileSubtitle({ ...claude, available: false }, false, 'full', '联网搜索不可用'), '不可用');
  assert.equal(profileSubtitle({ ...claude, engine: 'other' }, true, 'full', '联网搜索不可用'), '不支持团队 Leader');
  assert.equal(profileSubtitle({ ...claude, fixedPermission: '包装脚本固定了权限' }, false, 'workspace', '联网搜索不可用'), '不支持此权限档');
  // An alias has no path: the hover title still names the source.
  assert.equal(profileTitle({ ...claude, path: '', command: 'cc', source: 'alias' }), 'cc · 2.1.289 · alias');
});

test('＋ 菜单行的负载副标题：0 或没有数据的项不写，上游出错到阈值才标警告（FT21-01）', () => {
  const cases = [
    // [hint, sub, warn, title]
    [undefined, '', false, ''],
    [{ working: 0, upstream: 0 }, '', false, ''],
    [{ working: 3, rate: 41.2, upstream: UPSTREAM_WARN - 1, model: 'deepseek-v4' }, '上游出错 1 · 在跑 3 · 41 t/s', false, '近 1 小时上游出错 1 个 · 在跑 3 个 · 近 15 分钟 41.2 t/s · 模型 deepseek-v4（最近一次调用）'],
    [{ working: 0, upstream: UPSTREAM_WARN }, '上游出错 2', true, '近 1 小时上游出错 2 个'],
    [{ rate: 12.4 }, '12 t/s', false, '近 15 分钟 12.4 t/s'],
  ];
  for (const [hint, sub, warn, title] of cases) assert.deepEqual(cliLoad(hint), { sub, warn, title }, JSON.stringify(hint));
});

test('同一个检出里的 Agent：仓库行计数与新 Agent 的一次性提示（FT33-01）', () => {
  assert.equal(checkoutNote(undefined), '');
  assert.equal(checkoutNote([]), '');
  assert.equal(checkoutNote([{ run: 'a' }, { task: 't' }]), '已有 2 个 Agent');
  assert.equal(sameCheckoutText([]), '');
  assert.equal(sameCheckoutText([{ title: '订单导出' }]), '和「订单导出」在同一个检出里改文件');
  assert.equal(sameCheckoutText([{ title: 'A' }, { title: 'B' }]), '和 2 个 Agent（「A」等）在同一个检出里改文件');
  assert.equal(sameCheckoutText([{ title: '' }]), '和另一个 Agent 在同一个检出里改文件');
});

test('启动权限档：低档只给能生效的 CLI（FT8-03）', () => {
  const claude = { name: 'Claude Code', engine: 'claude', available: true };
  const wrapped = { ...claude, name: 'dscc', fixedPermission: 'dscc 启动时自带 --dangerously-skip-permissions' };
  const rows = [
    [claude, 'full', '', ''], [claude, 'readonly', '', ''],
    [wrapped, 'full', '', ''], [wrapped, 'workspace', wrapped.fixedPermission, '不支持此权限档'],
    [{ ...claude, engine: 'other' }, 'full', '', ''], [{ ...claude, engine: 'other' }, 'readonly', '不支持权限档', '不支持此权限档'],
  ];
  for (const [p, level, blocked, sub] of rows) {
    assert.equal(levelBlocked(p, level), blocked, `${p.name}/${p.engine} ${level}`);
    assert.equal(profileSubtitle(p, false, level), sub, `${p.name}/${p.engine} ${level}`);
  }
});

test('「完全自主」说明只出现一次，低档启动不出现（FT8-03）', () => {
  assert.equal(showPermNote({}, 'full'), true);
  assert.equal(showPermNote(null, 'full'), true);
  assert.equal(showPermNote('broken', 'full'), true);
  assert.equal(showPermNote({ [PERM_NOTE_KEY]: true }, 'full'), false);
  assert.equal(showPermNote({}, 'readonly'), false);
});
