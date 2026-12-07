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

test('parseMarkdown opt-in sealed-prefix reuse skips sealed blocks, isolates quotes, and keeps default shape clean', () => {
  // Default mode omits raw/sealedEnd properties.
  const plain = parseMarkdown('# H\n\nBody');
  assert.equal('raw' in plain[0], false);
  assert.equal('sealedEnd' in plain[0], false);

  // includeRaw seals closed code/heading/rule and blank-line-separated blocks, never unsealed trailing/adjacent tables.
  const t1 = '# Title\n```js\nconst a = 1;\n```\n> quote line\n\n| A | B |\n| --- | --- |\n| 1 | 2 |';
  const b1 = parseMarkdown(t1, { includeRaw: true });
  assert.deepEqual(b1.map((x) => x.type), ['heading', 'code', 'quote', 'table']);
  assert.ok(b1[0].sealedEnd > 0, 'heading followed by next block is sealed');
  assert.ok(b1[1].sealedEnd > b1[0].sealedEnd, 'closed fence followed by next block is sealed');
  assert.ok(b1[2].sealedEnd > b1[1].sealedEnd, 'quote followed by blank line + next block is sealed');
  assert.equal(b1[3].sealedEnd, 0, 'last block is never sealed');
  assert.equal('raw' in b1[2].blocks[0], false, 'quote recursion strips includeRaw/reuse');

  // Extending the table without a blank line reuses blocks 0..2 and reparses block 3 cleanly.
  const t2 = `${t1}\n| 3 | 4 |`;
  const b2 = parseMarkdown(t2, { reuse: b1, prevText: t1, includeRaw: true });
  assert.equal(b2[0].type, 'reused');
  assert.equal(b2[1].type, 'reused');
  assert.equal(b2[2].type, 'reused');
  assert.equal(b2[3].type, 'table');
  assert.equal(b2[3].rows.length, 2);

  // Adding blank line + paragraph reuses the 2-row table via suffix match and seals it.
  const reuse2 = [b1[0], b1[1], b1[2], b2[3]];
  const t3 = `${t2}\n\nDone`;
  const b3 = parseMarkdown(t3, { reuse: reuse2, prevText: t2, includeRaw: true });
  assert.deepEqual(b3.slice(0, 4).map((x) => x.type), ['reused', 'reused', 'reused', 'reused']);
  assert.ok(b3[3].sealedEnd > 0, 'table sealed once separated by blank line');
  assert.equal(b3[4].type, 'para');
});
