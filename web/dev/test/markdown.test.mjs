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

test('inline edge cases: unclosed destination, mixed image/link nesting, ****a**, backslash line terminators, and escape merging', () => {
  // Unclosed angle destination must not poison subsequent valid links.
  assert.deepEqual(parseInline('[a](<foo [b](https://a.com)'), [
    { type: 'text', text: '[a](<foo ' },
    { type: 'link', href: 'https://a.com/', relative: false, children: [{ type: 'text', text: 'b' }] },
  ]);

  // Image vs link rejection tracking must stay independent.
  assert.deepEqual(parseInline('![foo [bar](https://a.com)', { images: true }), [
    { type: 'text', text: '!' },
    { type: 'link', href: 'https://a.com/', relative: false, children: [{ type: 'text', text: 'foo [bar' }] },
  ]);
  assert.deepEqual(parseInline('[foo ![alt](img.png)', { images: true }), [
    { type: 'text', text: '[foo ' },
    { type: 'image', alt: 'alt', src: 'img.png' },
  ]);
  assert.deepEqual(parseInline('![a](https://a.com)', { images: true }), [
    { type: 'text', text: '!' },
    { type: 'link', href: 'https://a.com/', relative: false, children: [{ type: 'text', text: 'a' }] },
  ]);

  // ****a** preserves empty-match fallback (noDoubleStar only set on indexOf === -1).
  assert.deepEqual(parseInline('****a**'), [
    { type: 'text', text: '*' },
    { type: 'strong', children: [{ type: 'text', text: '*a' }] },
  ]);

  // Backslash before CR, U+2028, U+2029, or EOF fails link label match.
  for (const term of ['\r', String.fromCharCode(0x2028), String.fromCharCode(0x2029)]) {
    const src = `[a\\${term}b](https://a.com)`;
    const out = parseInline(src);
    assert.ok(out.every((n) => n.type === 'text' || n.href === 'https://a.com/'), 'does not parse broken label as [a...] link');
    assert.ok(!out.some((n) => n.type === 'link' && n.children[0]?.text?.startsWith('a')));
  }
  assert.deepEqual(parseInline('[unterminated\\'), [{ type: 'text', text: '[unterminated\\' }]);

  // Adjacent text merges across backslash escapes and unmatched backtick runs.
  assert.deepEqual(parseInline('a\\*b\\`c``d\\#e'), [{ type: 'text', text: 'a*b`c``d#e' }]);

  // Adversarial repeated brackets and unmatched markers finish in linear time.
  const t0 = performance.now();
  const brackets = '['.repeat(5000) + 'tail](javascript:x) ' + '[ok](https://example.com)';
  const res = parseInline(brackets);
  const stars = '**' + ' * '.repeat(5000) + 'end';
  const starRes = parseInline(stars);
  const ticks = '`````' + ' a'.repeat(5000) + ' ```` end';
  const tickRes = parseInline(ticks);
  assert.ok(performance.now() - t0 < 2000, 'adversarial inline inputs must stay linear');
  assert.equal(res.at(-1).type, 'link');
  assert.equal(res.at(-1).href, 'https://example.com/');
  assert.deepEqual(starRes, [{ type: 'text', text: stars }]);
  assert.deepEqual(tickRes, [{ type: 'text', text: ticks }]);
});
