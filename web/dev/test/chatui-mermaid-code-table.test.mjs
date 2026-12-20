import test from 'node:test';
import assert from 'node:assert/strict';
import { parseMarkdown } from '../../js/markdown-model.js';
import {
  isDiffLanguage,
  isMermaidLanguage,
  parseDiffLines,
  parseTableRuleAlignments,
  resolveTableColumnAlignments,
  isBoldSummaryRow,
  sanitizeMermaidSVG,
} from '../../js/chat-code-model.js';

test('parseMarkdown marks unclosed streaming code fences with unclosed: true and leaves closed fences clean', () => {
  const streaming = parseMarkdown('```mermaid\ngraph LR\n  A --> B');
  assert.equal(streaming.length, 1);
  assert.equal(streaming[0].type, 'code');
  assert.equal(streaming[0].lang, 'mermaid');
  assert.equal(streaming[0].unclosed, true);

  const closed = parseMarkdown('```mermaid\ngraph LR\n  A --> B\n```');
  assert.equal(closed.length, 1);
  assert.equal(closed[0].unclosed, undefined);
});

test('parseDiffLines classifies file headers, hunks, additions, deletions, and context lines', () => {
  assert.equal(isDiffLanguage('diff'), true);
  assert.equal(isDiffLanguage('patch'), true);
  assert.equal(isDiffLanguage('typescript'), false);
  assert.equal(isMermaidLanguage('Mermaid'), true);

  const lines = parseDiffLines([
    'diff --git a/app.go b/app.go',
    '--- a/app.go',
    '+++ b/app.go',
    '@@ -10,4 +10,5 @@ func run() {',
    ' contextLine()',
    '-oldCall()',
    '+newCall()',
  ].join('\n'));
  assert.deepEqual(lines.map((l) => l.kind), ['meta', 'meta', 'meta', 'hunk', 'ctx', 'del', 'add']);
});

test('resolveTableColumnAlignments honors explicit GFM alignment first and auto-right-aligns numeric columns, while isBoldSummaryRow marks bold totals', () => {
  const md = [
    '| 阶段 | 方案说明 | 耗时 | 变化 |',
    '| :--- | :---: | --- | --- |',
    '| 召回 A | 并行拆分 | 120 ms | -35.2% |',
    '| 召回 B | 缓存命中 | 88 ms | -18.0% |',
    '| **合计** | **双路并行** | **208 ms** | **-35.0%** |',
  ].join('\n');
  const [tbl] = parseMarkdown(md);
  assert.deepEqual(parseTableRuleAlignments(tbl.source), ['left', 'center', '', '']);
  // Note: row 2 has **208 ms** -> cellText strips formatting so numericColumns still sees '208 ms'!
  assert.deepEqual(resolveTableColumnAlignments(tbl), ['left', 'center', 'right', 'right']);
  assert.equal(isBoldSummaryRow(tbl.rows, 0), false);
  assert.equal(isBoldSummaryRow(tbl.rows, 1), false);
  assert.equal(isBoldSummaryRow(tbl.rows, 2), true);
});

test('sanitizeMermaidSVG strips scripts, inline event handlers, and javascript: hrefs while keeping valid SVG', () => {
  const dirty = '<svg viewBox="0 0 100 50" onload="evil()"><script>alert(1)</script><a href="javascript:alert(2)"><rect width="10" height="10" onclick="bad()"/></a></svg>';
  const clean = sanitizeMermaidSVG(dirty);
  assert.ok(clean.startsWith('<svg'));
  assert.doesNotMatch(clean, /<script/i);
  assert.doesNotMatch(clean, /\bonload=|\bonclick=/i);
  assert.doesNotMatch(clean, /javascript:/i);
});
