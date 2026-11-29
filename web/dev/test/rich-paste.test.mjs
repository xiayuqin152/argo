// node --test web/dev/test/  — rich-paste-model.js (FT59-04): rich clipboard
// HTML → Markdown for the Agent composer. The page passes DOMParser's tree;
// here a minimal element builder stands in for it (e2e-input checks the
// converter against Chromium's own clipboard HTML).
import test from 'node:test';
import assert from 'node:assert/strict';
import { htmlToMarkdown, richSummary } from '../../js/rich-paste-model.js';

const el = (tag, attrs, ...kids) => ({
  nodeType: 1, nodeName: tag.toUpperCase(),
  childNodes: kids.map((k) => (typeof k === 'string' ? { nodeType: 3, nodeValue: k } : k)),
  getAttribute: (k) => attrs?.[k] ?? null,
});
const body = (...kids) => el('body', null, ...kids);
const md = (...kids) => htmlToMarkdown(body(...kids)).text;

test('Feishu-style link and table become Markdown, with counts and the summary line', () => {
  const r = htmlToMarkdown(body(
    el('p', null, '见 ', el('a', { href: 'https://examplecorp.feishu.cn/docx/AbC?x=1' }, '实验配置'), '，字段如下表'),
    el('table', null, el('tbody', null,
      el('tr', null, el('th', null, '字段'), el('th', null, '含义')),
      el('tr', null, el('td', null, el('p', null, 'ab_id')), el('td', null, '实验 ', el('b', null, 'ID'), ' 😀'))))));
  assert.equal(r.text, '见 [实验配置](https://examplecorp.feishu.cn/docx/AbC?x=1)，字段如下表\n\n| 字段 | 含义 |\n| --- | --- |\n| ab_id | 实验 ID 😀 |');
  assert.deepEqual(r.counts, { links: 1, tables: 1, lists: 0, headings: 0, code: 0 });
  assert.equal(richSummary(r.counts), '已保留 1 个链接、1 张表');
});

test('plain rich text (bold, spans, divs) is left to the browser: text null', () => {
  assert.equal(md(el('div', null, el('b', null, 'only'), ' styled ', el('span', null, 'text'))), null);
  // An unsafe or relative href keeps its label and is not a kept link.
  assert.equal(md(el('a', { href: 'javascript:alert(1)' }, 'x'), el('a', { href: '/rel' }, 'y')), null);
  assert.equal(richSummary({ links: 0, tables: 0, lists: 0, headings: 0, code: 0 }), '');
});

test('links: destination escaped, label escaped, bare URL when the label is the URL', () => {
  assert.equal(md(el('a', { href: 'https://x.test/a b(1)' }, 'see [doc] *.log ?')), '[see \\[doc\\] *.log ?](https://x.test/a%20b%281%29)');
  assert.equal(md(el('a', { href: 'https://x.test/p' }, 'https://x.test/p')), 'https://x.test/p');
  assert.equal(md(el('a', { href: 'mailto:a@b.test' }, '邮件')), '[邮件](mailto:a@b.test)');
});

test('lists keep order, start and nesting; headings get their level', () => {
  assert.equal(md(
    el('h2', null, '步骤'),
    el('ol', { start: '3' }, el('li', null, '构建'), el('li', null, '部署', el('ul', null, el('li', null, 'ROW'), el('li', null, 'TTP'))))),
  '## 步骤\n\n3. 构建\n4. 部署\n   - ROW\n   - TTP');
});

test('code blocks keep whitespace and language, and pick a fence the code does not contain', () => {
  const code = el('pre', null, el('code', { class: 'language-go' }, 'func a() {\n\treturn ```x```\n}'));
  assert.equal(md(code), '````go\nfunc a() {\n\treturn ```x```\n}\n````');
  // Editors that render each line as a <div> or break with <br>.
  assert.equal(md(el('pre', null, el('div', null, 'a  b'), el('div', null, 'c'), 'd', el('br'), 'e')), '```\na  b\nc\nd\ne\n```');
  assert.equal(md(el('p', null, 'run ', el('code', null, 'make `x`'))), null, 'inline code alone is not rich enough to replace the plain paste');
});

test('tables: header-less rows, pipes, colspans, ragged rows, nested tables stay in their cell', () => {
  const t = el('table', null,
    el('tr', null, el('td', { colspan: '2' }, 'a|b'), el('td', null, 'c')),
    el('tr', null, el('td', null, 'd', el('table', null, el('tr', null, el('td', null, 'inner'))))));
  assert.equal(md(t), '| a\\|b |  | c |\n| --- | --- | --- |\n| d inner |  |  |');
  assert.deepEqual(htmlToMarkdown(body(t)).counts.tables, 1);
});

test('script/style/head content never reaches the message; whitespace collapses outside code', () => {
  assert.equal(md(el('style', null, 'p{}'), el('script', null, 'x()'), el('h1', null, '  标题\n  一 '), el('p', null, 'a  b')), '# 标题 一\n\na b');
});
