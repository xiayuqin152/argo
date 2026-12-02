// Read-only session page and S7 helpers (sessions_ux).
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  parseMarkdown, parseInline, safeHref, lastAnswerIndex, hitIndex, snippetHit, textRanges, queryTerms, stepsSummary, roleLabel, lineCount, FOLD_LINES,
} from '../../js/session-view-model.js';
import { pageRows, duplicateTitles, startLabel, sourcesNotice } from '../../js/sessions-model.js';
import { sanitizeUi } from '../../js/layout-model.js';

test('Markdown blocks: fences keep their text verbatim, lists, headings, quotes, tables', () => {
  const md = [
    '# 结论',
    '',
    '根因是 **限流**，见 `rate.go`。',
    '第二行同段',
    '',
    '```go',
    'if x < 1 { return "<b>" }',
    '',
    '# not a heading',
    '```',
    '- 一',
    '- 二 *强调*',
    '  续行',
    '1. 甲',
    '2. 乙',
    '> 引用 **粗**',
    '| 列 | 值 |',
    '|---|---:|',
    '| a | `1` |',
    '---',
  ].join('\n');
  const b = parseMarkdown(md);
  assert.deepEqual(b.map((x) => x.type), ['heading', 'para', 'code', 'list', 'list', 'quote', 'table', 'rule']);
  assert.equal(b[0].level, 1);
  assert.equal(b[2].lang, 'go');
  assert.equal(b[2].text, 'if x < 1 { return "<b>" }\n\n# not a heading');
  assert.deepEqual(b[1].inline.map((n) => n.type), ['text', 'strong', 'text', 'code', 'text']);
  assert.equal(b[1].inline[4].text, '。\n第二行同段');
  assert.equal(b[3].ordered, false);
  assert.equal(b[3].items.length, 2);
  assert.deepEqual(b[3].items[1].map((n) => n.type), ['text', 'em', 'text']);
  assert.equal(b[3].items[1][2].text, '\n续行');
  assert.equal(b[4].ordered, true);
  assert.equal(b[5].blocks[0].type, 'para');
  assert.equal(b[6].head.length, 2);
  assert.equal(b[6].rows[0][1][0].type, 'code');
});

test('an unterminated fence runs to the end; stray markers stay text', () => {
  const b = parseMarkdown('前面\n```\ncode line');
  assert.deepEqual(b.map((x) => x.type), ['para', 'code']);
  assert.equal(b[1].text, 'code line');
  assert.deepEqual(parseInline('a ** b ` c * d'), [{ type: 'text', text: 'a ** b ` c * d' }]);
  assert.deepEqual(parseInline('2 * 3 * 4').map((n) => n.type), ['text']);
});

test('links: only http(s); a javascript: link stays text', () => {
  assert.equal(safeHref('https://example.com/a?b=1'), 'https://example.com/a?b=1');
  assert.equal(safeHref('javascript:alert(1)'), '');
  assert.equal(safeHref('file:///etc/passwd'), '');
  const bad = parseInline('[点我](javascript:alert(1))');
  assert.ok(bad.every((n) => n.type === 'text'));
  const good = parseInline('看 [文档](https://example.com/d) 和 https://example.com/x。');
  assert.deepEqual(good.filter((n) => n.type === 'link').map((n) => n.href), ['https://example.com/d', 'https://example.com/x']);
});

const items = [
  { type: 'message', role: 'user', at: '2026-11-01T10:00:00Z', text: '查 429' },
  { type: 'steps', at: '2026-11-01T10:00:01Z', steps: [{ Text: 'rg 429' }, { Text: 'cat x' }] },
  { type: 'message', role: 'assistant', at: '2026-11-01T10:00:02Z', text: '第一次回答 429' },
  { type: 'message', role: 'user', at: '2026-11-01T10:00:03Z', text: '再看看' },
  { type: 'message', role: 'assistant', at: '2026-11-01T10:00:04.5Z', text: '结论：上游限流 NEEDLE' },
  { type: 'message', role: 'user', at: '2026-11-01T10:00:05Z', text: '好' },
];

test('the page opens at the last Agent answer', () => {
  assert.equal(lastAnswerIndex(items), 4);
  assert.equal(lastAnswerIndex(items.filter((it) => it.role !== 'assistant')), -1);
  assert.equal(lastAnswerIndex([]), -1);
});

test('a snippet locates its message by role and instant, then by its hit', () => {
  const m = { role: 'assistant', at: '2026-11-01T10:00:04.500Z', snippet: '…上游限流 NEEDLE', ranges: [[6, 12]] };
  assert.equal(snippetHit(m), 'NEEDLE');
  assert.equal(hitIndex(items, m), 4);
  // Without a usable instant the hit text decides.
  assert.equal(hitIndex(items, { role: 'assistant', snippet: '第一次回答 429', ranges: [[6, 9]] }), 2);
  // The role keeps a user prompt with the same words from winning.
  assert.equal(hitIndex(items, { role: 'user', at: '2026-11-01T10:00:00Z', snippet: '查 429', ranges: [[2, 5]] }), 0);
  assert.equal(hitIndex(items, { role: 'assistant', at: '2020-01-01T00:00:00Z', snippet: 'nothing', ranges: [[0, 7]] }), -1);
  assert.equal(hitIndex(items, null), -1);
});

test('hit marking, fold threshold and labels', () => {
  assert.deepEqual(textRanges('Needle a NEEDLE', 'needle'), [[0, 6], [9, 15]]);
  assert.deepEqual(textRanges('abc', ''), []);
  // S4: every word is marked; a word inside a longer one marks the longer.
  assert.deepEqual(textRanges('redis 超时，redis-超时', ['超时', 'redis-超时', 'redis']), [[0, 5], [6, 8], [9, 17]]);
  assert.equal(stepsSummary(items[1].steps), '2 个工具调用');
  assert.equal(roleLabel({ role: 'user' }), '你');
  assert.equal(roleLabel({ role: 'assistant' }), 'Agent');
  assert.equal(roleLabel({ role: 'delegated · x', label: '派给 x' }), '派给 x');
  assert.equal(lineCount('a\nb'), 2);
  assert.equal(FOLD_LINES, 40);
});

test('the Mac shell snapshot keeps a session pane leaf (state_page sanitizer)', () => {
  const leaf = { k: 'session', id: 'claude:x', engine: 'claude', sid: 'x', title: '会话', ws: 'w' };
  const ui = sanitizeUi({ contexts: { 'root:/p': { tabs: [{ id: 'tab-session-claude:x', tree: leaf, focus: 'session:claude:x' }], active: 'tab-session-claude:x' } } });
  assert.deepEqual(ui.contexts['root:/p'].tabs[0].tree, leaf);
});

test('S4: the page splits a query into the same terms as Argo', () => {
  assert.deepEqual(queryTerms('redis  超时'), ['redis', '超时']);
  assert.deepEqual(queryTerms('"redis 超时" 根因 根因'), ['redis 超时', '根因']);
  assert.deepEqual(queryTerms('「上游 限流」 “a b”'), ['上游 限流', 'a b']);
  assert.deepEqual(queryTerms('"a b'), ['"a', 'b']);
});

test('S11/S6/FT32-02 library helpers', () => {
  const list = Array.from({ length: 205 }, (_, i) => ({ title: i % 2 ? '同名' : `t${i}` }));
  assert.deepEqual([pageRows(list, 100).rows.length, pageRows(list, 100).rest, pageRows(list, 300).rest], [100, 105, 0]);
  assert.deepEqual([...duplicateTitles([{ title: 'a' }, { title: 'b' }, { title: 'a' }])], ['a']);
  assert.equal(startLabel('2026-11-06T01:05:00', new Date(2026, 10, 7, 9)), '开始于 昨天 01:05');
  assert.equal(startLabel(''), '');
  assert.deepEqual(sourcesNotice({
    dirs: [{ path: '~/.claude/projects', sessions: 2 }, { path: '~/.codex/sessions', sessions: 0 }],
    here: 0, elsewhere: 1, unassigned: 1, undeclared: [{ profile: 'dscc', engine: 'claude' }],
  }), [
    '找过这些目录：~/.claude/projects（2 个会话）、~/.codex/sessions（0 个会话）',
    '其中 1 个属于其他工作区',
    '1 个的工作目录不在任何工作区里',
    'dscc 未声明 native_home，按引擎默认目录查找；若 wrapper 改了 CLAUDE_CONFIG_DIR / CODEX_HOME，请在「设置 → CLI 配置」填写实际目录',
  ]);
  assert.deepEqual(sourcesNotice({ error: 'boom' }), ['读取会话目录失败：boom']);
});

test('session-view-model inline edge cases and zero-alloc lineCount', () => {
  assert.equal(lineCount(''), 0);
  assert.equal(lineCount(null), 0);
  assert.equal(lineCount('single'), 1);
  assert.equal(lineCount('\n'), 2);
  assert.equal(lineCount('a\nb\nc\n'), 4);

  // Unclosed destination must not block later valid link.
  assert.deepEqual(parseInline('[a](bad [b](https://a.com)'), [
    { type: 'text', text: '[a](bad ' },
    { type: 'link', href: 'https://a.com/', children: [{ type: 'text', text: 'b' }] },
  ]);

  // AST shape stays standalone (no link.relative or table.source).
  const link = parseInline('[doc](https://example.com/a)')[0];
  assert.equal(Object.hasOwn(link, 'relative'), false);
  const table = parseMarkdown('| a | b |\n|---|---|\n| 1 | 2 |')[0];
  assert.equal(Object.hasOwn(table, 'source'), false);

  // ****a** and escape/unmatched-tick text merging.
  assert.deepEqual(parseInline('****a**'), [
    { type: 'text', text: '*' },
    { type: 'strong', children: [{ type: 'text', text: '*a' }] },
  ]);
  assert.deepEqual(parseInline('a\\*b``c\\#d'), [{ type: 'text', text: 'a*b``c#d' }]);

  // Adversarial brackets stay linear.
  const t0 = performance.now();
  const out = parseInline('['.repeat(5000) + 'x](javascript:1) [ok](https://example.com)');
  assert.ok(performance.now() - t0 < 2000);
  assert.equal(out.at(-1).type, 'link');
  assert.equal(out.at(-1).href, 'https://example.com/');
});
