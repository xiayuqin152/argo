// Shared read-only Markdown parser (moved from sessions_ux S1, tests kept).
import test from 'node:test';
import assert from 'node:assert/strict';
import { parseMarkdown, parseInline, safeHref } from '../../js/markdown-model.js';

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
