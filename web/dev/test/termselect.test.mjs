// node --test web/dev/test/ — FT69-01 Chinese word selection, FT69-02 Agent copy tidy.
import test from 'node:test';
import assert from 'node:assert/strict';
import { WORD_SEPARATOR, cjkWordAt, tidyAgentCopy } from '../../js/termselect.js';

// One row as xterm cells: a wide character takes two columns (the second is width 0).
const row = (s) => {
  const cells = [];
  for (const ch of s) {
    const wide = /[\p{Script=Han}　-〿＀-￯]/u.test(ch);
    cells.push({ chars: ch, width: wide ? 2 : 1 });
    if (wide) cells.push({ chars: '', width: 0 });
  }
  return cells;
};
const pick = (s, col) => { const w = cjkWordAt(row(s), col); return w && { ...w, text: row(s).slice(w.x, w.x + w.len).map((c) => c.chars).join('') }; };

test('xterm stops a double-click at Chinese punctuation too', () => {
  assert.ok(WORD_SEPARATOR.startsWith(" ()[]{}',\"`"), "xterm's own separators kept");
  for (const ch of '，。；：！？、（）【】「」《》“”‘’') assert.ok(WORD_SEPARATOR.includes(ch), ch);
});

test('cjkWordAt: the word under a Han cell, in columns; either half of a wide cell', () => {
  const s = '问题出在广告请求的缓存命中率，建议先看指标';
  const at = s.indexOf('命') * 2;
  assert.deepEqual(pick(s, at), { x: at, len: 6, text: '命中率' });
  assert.deepEqual(pick(s, at + 1), pick(s, at), 'second column of the wide cell');
  assert.equal(pick(s, s.indexOf('广') * 2).text, '广告');
  assert.equal(pick(s, s.indexOf('议') * 2).text, '建议');
  assert.equal(pick('ok 中文abc', 3).text, '中文', 'ASCII before and after');
});

test('cjkWordAt: ASCII, punctuation, blanks and mixed tokens stay xterm\'s', () => {
  const s = 'see web/js/中文.go 和 https://x.test/a，好';
  assert.equal(cjkWordAt(row(s), 0), null, 'ASCII word');
  assert.equal(cjkWordAt(row(s), 5), null, 'a path');
  assert.equal(cjkWordAt(row('中文，好'), 4), null, 'punctuation');
  assert.equal(cjkWordAt(row('中文  '), 5), null, 'blank');
  assert.equal(cjkWordAt(row('中文'), 9), null, 'past the end');
  assert.equal(cjkWordAt([], 0), null);
});

test('tidyAgentCopy: Claude TUI marks, shared indent and trailing spaces go', () => {
  const sel = [
    '⏺ 问题出在缓存命中率。   ',
    '  建议先看指标：',
    '    - 命中率 ',
    '',
    '  ⎿  Read 3 files',
  ].join('\n');
  // A mark becomes blanks of its width, so a result block keeps its place under the answer.
  assert.equal(tidyAgentCopy(sel), ['问题出在缓存命中率。', '建议先看指标：', '  - 命中率', '', '   Read 3 files'].join('\n'));
  assert.equal(tidyAgentCopy('  ⎿  a  \n     b'), 'a\nb', 'a result line and its continuation');
  assert.equal(tidyAgentCopy('│ a\n│ b'), 'a\nb');
  assert.equal(tidyAgentCopy('› fix it\n  now'), 'fix it\nnow', 'Codex prompt mark');
});

test('tidyAgentCopy: marks only in columns 0–3 and with a space; content is never guessed at', () => {
  assert.equal(tidyAgentCopy('    ⏺ deep\n    x'), '⏺ deep\nx', 'column 4: content');
  assert.equal(tidyAgentCopy('⏺x\n  y'), '⏺x\n  y', 'no space after the mark');
  assert.equal(tidyAgentCopy('a › b\n  c'), 'a › b\n  c', 'mid-line');
  assert.equal(tidyAgentCopy('  ⏺ 单行  '), '  ⏺ 单行  ', 'one line: unchanged');
  assert.equal(tidyAgentCopy(''), '');
});

test('tidyAgentCopy: a selection starting mid-row counts its first line from that column', () => {
  // Selected from column 9 of `  - item one` onwards, then the next row.
  assert.equal(tidyAgentCopy('one\n  - item two', 9), 'one\n- item two');
  assert.equal(tidyAgentCopy('  ⏺ a\n  b', 2), '  ⏺ a\nb', 'from column 2: the glyph sits in column 4, content');
  assert.equal(tidyAgentCopy('x\r\n  y\r\n'), 'x\n  y\n', 'CRLF: trailing CR is trailing space');
});
