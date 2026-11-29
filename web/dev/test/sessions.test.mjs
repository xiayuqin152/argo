// History session library pure helpers (docs/api.md v1.22 item 7).
import test from 'node:test';
import assert from 'node:assert/strict';
import { sortSessions, filterSessions, sessionMeta, shortCwd, engineLabel, snippetParts, bodySessions, bodySearchNotice, matchRoleLabel, sessionCliChoice } from '../../js/sessions-model.js';

const list = [
  { engine: 'claude', id: 'a', title: '登录排查', firstPrompt: '看看登录失败', updated: '2026-10-31T10:00:00Z', messages: 4 },
  { engine: 'codex', id: 'b', title: '构建修复', firstPrompt: '修一下构建', updated: '2026-10-31T12:00:00Z', messages: 0 },
  { engine: 'claude', id: 'c', title: '', firstPrompt: '登录超时了', updated: '2026-10-30T12:00:00Z', messages: 1 },
];

test('newest first, missing timestamps last', () => {
  const sorted = sortSessions([...list, { engine: 'claude', id: 'd', title: '无时间' }]);
  assert.deepEqual(sorted.map((s) => s.id), ['b', 'a', 'c', 'd']);
});

test('search covers the title and the first prompt, case-insensitively', () => {
  assert.deepEqual(filterSessions(list, '登录').map((s) => s.id), ['a', 'c']);
  assert.deepEqual(filterSessions(list, '修一下').map((s) => s.id), ['b']);
  assert.deepEqual(filterSessions(list, '').length, 3);
  assert.deepEqual(filterSessions(list, 'zzz'), []);
});

test('row labels', () => {
  assert.equal(engineLabel('claude'), 'Claude');
  assert.equal(engineLabel('other'), 'other');
  assert.equal(sessionMeta({ engine: 'claude', messages: 4 }), 'Claude · 4 条消息');
  assert.equal(sessionMeta({ engine: 'codex', messages: 0 }), 'Codex');
  assert.equal(shortCwd('/srv/data/home/u/workspaces/acme/repos/loom/worktrees/f-sessions'), '…/worktrees/f-sessions');
  assert.equal(shortCwd('/a/b'), '/a/b');
  assert.equal(shortCwd(''), '');
});

test('snippet ranges are rune offsets, so CJK and emoji highlight correctly', () => {
  const snippet = '前文限流根因后文😀限流根因结尾';
  const chars = Array.from(snippet);
  const start = snippet.indexOf('限流根因'); // byte/UTF-16 offset in this BMP text
  assert.deepEqual(snippetParts(snippet, [[start, start + 4]]).filter((p) => p.hit).map((p) => p.text), ['限流根因']);
  // A code point offset after an emoji is not a UTF-16 index; Array.from is required.
  const emojiAt = snippet.indexOf('😀');
  const afterEmoji = Array.from(snippet.slice(0, emojiAt)).length + 1 /* emoji */;
  assert.equal(chars[afterEmoji], '限');
  const parts = snippetParts(snippet, [[afterEmoji, afterEmoji + 4]]);
  assert.equal(parts.filter((p) => p.hit).map((p) => p.text).join(''), '限流根因');
  assert.equal(parts.map((p) => p.text).join(''), snippet);
});

test('snippet ranges are clamped and ignore malformed entries', () => {
  assert.deepEqual(snippetParts('abc', [[1, 2], [9, 10], [-1, 2], [2, 2], ['x', 3]]), [
    { text: 'a', hit: false }, { text: 'b', hit: true }, { text: 'c', hit: false },
  ]);
  assert.deepEqual(snippetParts('', [[0, 1]]), []);
});

test('body matches stay inside the dialog workspace and take its title/context', () => {
  const known = [{ engine: 'claude', id: 'a', title: '登录排查', cwd: '/w/a', context: 'root:/w', firstPrompt: 'x' }];
  const found = [
    { engine: 'claude', id: 'a', title: 'native', cwd: '/w/a', updated: '2026-11-01T10:00:00Z', matches: [{ role: 'user', snippet: 'x', ranges: [[0, 1]] }] },
    { engine: 'codex', id: 'b', title: '别的仓库', cwd: '/other', updated: '2026-11-01T11:00:00Z', matches: [] },
  ];
  const out = bodySessions(found, known);
  assert.equal(out.length, 1);
  assert.equal(out[0].title, '登录排查');
  assert.equal(out[0].context, 'root:/w');
  assert.equal(out[0].matches[0].snippet, 'x');
  assert.deepEqual(bodySessions(found, known, known), []);
});

test('role labels and timeout notice', () => {
  assert.equal(matchRoleLabel('user'), '你');
  assert.equal(matchRoleLabel('assistant'), 'Agent');
  assert.equal(matchRoleLabel(''), '');
  assert.equal(bodySearchNotice({ truncated: true }), '搜索语料量太大，结果不完整；请尝试更具体的关键词或稍后重试');
  assert.equal(bodySearchNotice({ truncated: false }), '');
  assert.equal(bodySearchNotice(null), '');
});

test('「用…」 picker preselects the session\'s own CLI and never invents one', () => {
  const profiles = [
    { name: 'claude', engine: 'claude', available: true },
    { name: 'dscc', engine: 'claude', available: true },
    { name: 'mycc', engine: 'claude', available: false },
    { name: 'hidden', engine: 'claude', available: true, hidden: true },
    { name: 'codex', engine: 'codex', available: true },
    { name: 'traecodex', engine: 'codex', available: true },
  ];
  const own = sessionCliChoice(profiles, { engine: 'claude', profile: 'dscc' });
  assert.equal(own.value, 'dscc');
  assert.equal(own.placeholder, '');
  assert.deepEqual(own.options.map((o) => o.value), ['claude', 'dscc', 'mycc']);
  assert.equal(own.options.find((o) => o.value === 'mycc').disabled, true);
  assert.equal(sessionCliChoice(profiles, { engine: 'codex', profile: 'traecodex' }).value, 'traecodex');
  // Undecided: nothing preselected, the official CLI is not the default.
  const open = sessionCliChoice(profiles, { engine: 'claude', profile: '' });
  assert.equal(open.value, '');
  assert.match(open.placeholder, /选择/);
  const missing = sessionCliChoice(profiles, { engine: 'claude', profileMissing: 'gemcc' }, (n) => n.toUpperCase());
  assert.equal(missing.value, '');
  assert.match(missing.placeholder, /原 GEMCC 已不在/);
  // A preselected CLI the page's catalog does not know yet is still shown.
  const fresh = sessionCliChoice([], { engine: 'claude', profile: 'dscc' });
  assert.deepEqual(fresh.options.map((o) => o.value), ['dscc']);
  assert.equal(fresh.value, 'dscc');
  // A hidden profile appears only when it is the session's own.
  assert.ok(sessionCliChoice(profiles, { engine: 'claude', profile: 'hidden' }).options.some((o) => o.value === 'hidden'));
});

test('a CLI whose native home is not the session\'s is marked and disabled', () => {
  const profiles = [
    { name: 'claude', engine: 'claude', available: true },
    { name: 'mycc', engine: 'claude', available: true },
    { name: 'gemini', engine: 'claude', available: false },
  ];
  const choice = sessionCliChoice(profiles, { engine: 'claude', profile: 'claude', resumeProfiles: ['claude', 'gemini'] });
  assert.equal(choice.value, 'claude');
  assert.equal(choice.options.find((o) => o.value === 'claude').disabled, false);
  const kiro = choice.options.find((o) => o.value === 'mycc');
  assert.equal(kiro.disabled, true);
  assert.match(kiro.label, /会话目录不同/);
  const gemini = choice.options.find((o) => o.value === 'gemini');
  assert.equal(gemini.disabled, true);
  assert.match(gemini.label, /不可用/);
  // The origin's declaration may have changed: the server still refuses it,
  // so the picker shows why instead of offering a terminal that cannot find
  // the session.
  const changed = sessionCliChoice(profiles, { engine: 'claude', profile: 'mycc', resumeProfiles: ['claude'] });
  assert.equal(changed.value, 'mycc');
  assert.equal(changed.options.find((o) => o.value === 'mycc').disabled, true);
  // Rows from an older daemon carry no list: nothing is marked on a guess.
  assert.equal(sessionCliChoice(profiles, { engine: 'claude', profile: 'claude' }).options.find((o) => o.value === 'mycc').disabled, false);
});

// WF-20 chips.
import { applySessionFilters, inDay, sessionEngines, DAY_FILTERS } from '../../js/sessions-model.js';

test('day chips are local calendar days; 7 天 includes today and the six before', () => {
  const now = new Date(2026, 10, 5, 9, 30);
  const at = (d, h = 12) => new Date(2026, 10, d, h).toISOString();
  assert.ok(inDay(at(5, 0), 'today', now) && !inDay(at(4, 23), 'today', now));
  assert.ok(inDay(at(4, 0), 'yesterday', now) && inDay(at(4, 23), 'yesterday', now) && !inDay(at(5, 1), 'yesterday', now) && !inDay(at(3), 'yesterday', now));
  assert.ok(inDay(new Date(2026, 9, 30, 0, 1).toISOString(), '7d', now) && !inDay(new Date(2026, 9, 29, 23, 59).toISOString(), '7d', now));
  assert.ok(inDay('nonsense', '', now) && !inDay('nonsense', 'today', now));
  assert.deepEqual(DAY_FILTERS.map((d) => d.label), ['全部时间', '今天', '昨天', '7 天']);
});

test('CLI, day and task chips combine', () => {
  const now = new Date(2026, 10, 5, 9, 30);
  const rows = [
    { engine: 'claude', id: 'a', cwd: '/w/repos/a/worktrees/t1/src', updated: new Date(2026, 10, 5, 8).toISOString() },
    { engine: 'codex', id: 'b', cwd: '/w/repos/b/worktrees/t1', updated: new Date(2026, 10, 4, 8).toISOString() },
    { engine: 'claude', id: 'c', cwd: '/w/repos/a/main', updated: new Date(2026, 10, 5, 7).toISOString() },
    { engine: 'claude', id: 'd', cwd: '/w/repos/a/worktrees/t10', updated: new Date(2026, 10, 5, 7).toISOString() },
  ];
  const roots = ['/w/repos/a/worktrees/t1', '/w/repos/b/worktrees/t1'];
  assert.deepEqual(applySessionFilters(rows, {}, now).map((s) => s.id), ['a', 'b', 'c', 'd']);
  assert.deepEqual(applySessionFilters(rows, { engine: 'claude' }, now).map((s) => s.id), ['a', 'c', 'd']);
  assert.deepEqual(applySessionFilters(rows, { day: 'today' }, now).map((s) => s.id), ['a', 'c', 'd']);
  assert.deepEqual(applySessionFilters(rows, { roots }, now).map((s) => s.id), ['a', 'b'], 't10 is not inside t1');
  assert.deepEqual(applySessionFilters(rows, { engine: 'claude', day: 'today', roots }, now).map((s) => s.id), ['a']);
  assert.deepEqual(sessionEngines(rows), ['claude', 'codex']);
});

// FT90-01 我开的 / 全部.
import { WHO_FILTERS, originTag, hiddenProgramsText } from '../../js/sessions-model.js';

test('我开的 leaves out only sessions argo marks headless; tags name the worker', () => {
  const rows = [
    { id: 'me', kind: 'interactive' },
    { id: 'old' }, // an older loomd: no kind, so the user's
    { id: 'p', kind: 'headless' },
    { id: 'w', kind: 'headless', worker: 'session_origin' },
  ];
  assert.deepEqual(applySessionFilters(rows, { who: 'mine' }).map((s) => s.id), ['me', 'old']);
  assert.deepEqual(applySessionFilters(rows, { who: 'all' }).map((s) => s.id), ['me', 'old', 'p', 'w']);
  assert.deepEqual(rows.map(originTag), ['', '', '程序调用', 'worker · session_origin']);
  assert.equal(hiddenProgramsText(261), '另有 261 个程序调用的会话');
  assert.equal(hiddenProgramsText(0), '');
  assert.deepEqual(WHO_FILTERS.map((f) => f.label), ['我开的', '全部']);
});
