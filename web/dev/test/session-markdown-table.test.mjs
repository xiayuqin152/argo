// Tests for Persona-grade tiered Markdown table rendering, inline code chips,
// and TSV table copy in web/js/session-markdown.js and web/css/agent-chat.css.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { parseMarkdown } from '../../js/markdown-model.js';
import { chatSourceFile } from '../../js/chat-source-links-model.js';

const read = (rel) => fs.readFileSync(new URL(`../../${rel}`, import.meta.url), 'utf8');
const unmodule = (text) => text.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const section = (text, from, to) => {
  const a = text.indexOf(from), b = text.indexOf(to, a);
  assert.ok(a >= 0 && b > a, from);
  return text.slice(a, b);
};

function makeSandbox({ withCopyText = true } = {}) {
  const dom = createDOM();
  const util = read('js/util.js');
  const helpers = unmodule(section(util, 'export function h(', '// put(el,'))
    + section(util, 'function listen(', '\nconst OPAQUE');
  const copied = [], toasts = [], clipboardWrites = [];
  const ctxObj = {
    ...dom,
    parseMarkdown,
    chatSourceFile,
    openExternal() {},
    toast(msg, kind) { toasts.push({ msg, kind }); },
    navigator: { clipboard: { async writeText(text) { clipboardWrites.push(text); } } },
  };
  if (withCopyText) ctxObj.copyText = (text, done) => { copied.push({ text, done }); return true; };
  const context = vm.createContext(ctxObj);
  vm.runInContext(`${helpers}\nglobalThis.icon = (name) => h('span', { dataset: { icon: name } });`, context);
  const api = vm.runInContext(`${unmodule(read('js/session-markdown.js'))}\n({ renderMarkdown, inlineEmWidth });`, context);
  return { ...dom, ...api, copied, toasts, clipboardWrites };
}

test('inlineEmWidth scores CJK as 1em, ASCII as 0.55em, recurses inline wrappers, and returns Infinity for br/image', () => {
  const { inlineEmWidth } = makeSandbox();
  assert.equal(inlineEmWidth([]), 0);
  assert.ok(Math.abs(inlineEmWidth([{ type: 'text', text: 'abc' }]) - 1.65) < 1e-9);
  assert.equal(inlineEmWidth([{ type: 'text', text: '负责人' }]), 3);
  assert.ok(Math.abs(inlineEmWidth([{ type: 'text', text: '未命中行 (占比)' }]) - 7.65) < 1e-9);
  assert.ok(Math.abs(inlineEmWidth([{ type: 'strong', children: [{ type: 'code', text: '1.0.248' }] }]) - 3.85) < 1e-9);
  assert.equal(inlineEmWidth([{ type: 'text', text: 'hi' }, { type: 'br' }]), Infinity);
  assert.equal(inlineEmWidth([{ type: 'strong', children: [{ type: 'image', alt: 'x', src: 'a.png' }] }]), Infinity);
});

test('renderMarkdown applies tiered data-fit to short th (<=9em) and td (<=6em) while letting long headers and prose wrap', () => {
  const { renderMarkdown } = makeSandbox();
  const md = [
    '| # | 负责人 | 未命中行 (占比) | Detailed Long Header Column That Should Wrap |',
    '| --- | --- | --- | --- |',
    '| 1 | alex.chen.1027 (陈明) | 2,599 行 (43.4%) | 说明：使用 `1.0.248`、`codex_tokens`、`launchd` 和 `codex/example-audience-tag-raw` 以及 `git status` |',
    '| 2 | 已修复 | 43.4% | ![shot](img/demo.png) |',
  ].join('\n');
  const [wrap] = renderMarkdown(md, { imageURL: (src) => `/api/img/${src}` });
  assert.equal(wrap.className, 'sv-table-wrap');
  const scroll = wrap.children[0];
  assert.equal(scroll.className, 'sv-table-scroll');
  const table = scroll.children[0];
  assert.equal(table.tagName, 'TABLE');
  assert.equal(table.className, 'sv-table');

  const ths = table.querySelectorAll('th');
  assert.equal(ths.length, 4);
  assert.equal(ths[0].matches('[data-fit]'), true, '# <= 9em');
  assert.equal(ths[1].matches('[data-fit]'), true, '负责人 <= 9em');
  assert.equal(ths[2].matches('[data-fit]'), true, '未命中行 (占比) (7.65em) <= 9em');
  assert.equal(ths[3].matches('[data-fit]'), false, 'long header > 9em must wrap');

  const rows = table.querySelectorAll('tbody tr');
  const r0 = rows[0].querySelectorAll('td');
  assert.equal(r0[0].matches('[data-fit]'), true, '1 <= 6em');
  assert.equal(r0[1].matches('[data-fit]'), false, 'alex.chen.1027 (陈明) > 6em');
  assert.equal(r0[2].matches('[data-fit]'), false, '2,599 行 (43.4%) > 6em');
  assert.equal(r0[3].matches('[data-fit]'), false, 'long explanation > 6em');

  const codes = r0[3].querySelectorAll('code');
  assert.deepEqual(
    codes.map((c) => [c.textContent, c.matches('[data-chip]')]),
    [
      ['1.0.248', true],
      ['codex_tokens', true],
      ['launchd', true],
      ['codex/example-audience-tag-raw', false],
      ['git status', false],
    ],
  );

  const r1 = rows[1].querySelectorAll('td');
  assert.equal(r1[1].matches('[data-fit]'), true, '已修复 (3em) <= 6em');
  assert.equal(r1[2].matches('[data-fit]'), true, '43.4% (2.75em) <= 6em');
  assert.equal(r1[3].matches('[data-fit]'), false, 'cell with image returns Infinity -> no data-fit');
});

test('table copy button sits outside <table>, copies clean TSV via copyText, and supports browser table.rows as well as clipboard fallback', async () => {
  const s1 = makeSandbox({ withCopyText: true });
  const md = [
    '| 指标 | 数值 | 备注 |',
    '| --- | --- | --- |',
    '| 命中率 | **98.5%** | `ok` |',
  ].join('\n');
  const [wrap] = s1.renderMarkdown(md);
  const table = wrap.querySelector('table.sv-table');
  const btn = wrap.querySelector('button.icon-btn.sv-table-copy');
  assert.ok(btn);
  assert.equal(table.contains(btn), false);
  assert.equal(btn.getAttribute('type'), 'button');
  assert.equal(btn.getAttribute('title'), '复制表格 (TSV)');
  assert.equal(btn.getAttribute('aria-label'), '复制表格');

  // Works with fake DOM fallback (querySelectorAll).
  btn.click();
  assert.deepEqual(s1.copied, [{ text: '指标\t数值\t备注\n命中率\t98.5%\tok', done: '已复制表格' }]);

  // Also works when real browser table.rows / tr.cells collections exist (and strips tabs/newlines).
  const trs = table.querySelectorAll('tr');
  for (const tr of trs) tr.cells = tr.querySelectorAll('th, td');
  trs[1].cells[2].textContent = 'line1\n\tline2';
  table.rows = trs;
  btn.click();
  assert.deepEqual(s1.copied[1], { text: '指标\t数值\t备注\n命中率\t98.5%\tline1 line2', done: '已复制表格' });

  // VM sandbox without copyText falls back cleanly to navigator.clipboard.writeText + toast.
  const s2 = makeSandbox({ withCopyText: false });
  const [wrap2] = s2.renderMarkdown(md);
  wrap2.querySelector('.sv-table-copy').click();
  await new Promise(setImmediate);
  assert.deepEqual(s2.clipboardWrites, ['指标\t数值\t备注\n命中率\t98.5%\tok']);
  assert.deepEqual(s2.toasts, [{ msg: '已复制表格', kind: undefined }]);
});

test('agent-chat.css defines Persona-grade prose wrapping and tiered table sizing rules', () => {
  const css = read('css/agent-chat.css');
  assert.match(css, /\.chat-message \.sv-text \{[^}]*overflow-wrap:\s*break-word;[^}]*word-break:\s*normal;/);
  assert.match(css, /\.chat-message \.sv-text :not\(pre\) > code \{[^}]*-webkit-box-decoration-break:\s*clone;[^}]*box-decoration-break:\s*clone;/);
  assert.match(css, /\.chat-message \.sv-table-wrap \{[^}]*width:\s*fit-content;[^}]*max-width:\s*100%;/);
  assert.match(css, /\.chat-message \.sv-table-scroll \{[^}]*overflow-x:\s*auto;/);
  assert.match(css, /\.chat-message \.sv-table \{[^}]*line-height:\s*1\.65;/);
  assert.match(css, /\.chat-message \.sv-table th\[data-fit\],\s*\.chat-message \.sv-table td\[data-fit\] \{[^}]*white-space:\s*nowrap;/);
  assert.match(css, /\.chat-message \.sv-table th:not\(\[data-fit\]\) \{[^}]*min-width:\s*7\.5em;[^}]*max-width:\s*22em;/);
  assert.match(css, /\.chat-message \.sv-table td:not\(\[data-fit\]\) \{[^}]*min-width:\s*7\.5em;[^}]*max-width:\s*44em;/);
  assert.match(css, /\.chat-message \.sv-table th code,\s*\.chat-message \.sv-table td code \{[^}]*padding:\s*0\.5px 5px;/);
  assert.match(css, /\.chat-message \.sv-table td code\[data-chip\] \{[^}]*white-space:\s*nowrap;/);
  assert.match(css, /\.chat-message \.sv-table th:last-child \{[^}]*padding-right:\s*34px;/);
  assert.match(css, /@media \(hover: none\) and \(pointer: coarse\) \{[^}]*\.chat-message \.sv-table-copy/);
});

test('GFM task lists render ul.sv-task-list > li.sv-task[data-checked] without changing parseMarkdown AST', () => {
  const { renderMarkdown } = makeSandbox();
  const md = '- [x] done\n- [ ] todo\n- [X] **bold** task';
  const ast = parseMarkdown(md);
  assert.equal(ast.length, 1);
  assert.equal(ast[0].type, 'list');
  assert.equal(ast[0].ordered, false);

  const [ul] = renderMarkdown(md);
  assert.equal(ul.tagName, 'UL');
  assert.equal(ul.classList.contains('sv-task-list'), true);
  const items = ul.querySelectorAll('li.sv-task');
  assert.equal(items.length, 3);
  assert.equal(items[0].dataset.checked, 'true');
  assert.equal(items[1].dataset.checked, 'false');
  assert.equal(items[2].dataset.checked, 'true');
  const box0 = items[0].querySelector('.sv-task-box');
  const box1 = items[1].querySelector('.sv-task-box');
  assert.equal(box0.getAttribute('role'), 'img');
  assert.equal(box0.getAttribute('aria-label'), '已完成');
  assert.equal(box0.children.length, 1);
  assert.equal(box0.children[0].dataset.icon, 'check');
  assert.equal(box1.getAttribute('aria-label'), '未完成');
  assert.equal(box1.children.length, 0);
  assert.equal(items[0].querySelector('.sv-task-body').textContent, 'done');
  assert.equal(items[1].querySelector('.sv-task-body').textContent, 'todo');
  assert.equal(items[2].querySelector('.sv-task-body strong').textContent, 'bold');

  // Regular unordered and ordered lists stay plain ul/ol.
  const [plainUl, plainOl] = renderMarkdown('- normal\n\n1. [x] ordered');
  assert.equal(plainUl.classList.contains('sv-task-list'), false);
  assert.equal(plainOl.tagName, 'OL');
  assert.equal(plainOl.classList.contains('sv-task-list'), false);
});

test('zero-timer copy feedback sets data-copied on .sv-table-copy and .sv-copy and cleans up on animationend without leaking listeners', async () => {
  const s = makeSandbox({ withCopyText: true });
  const [tableWrap, codeWrap] = s.renderMarkdown('| A | B |\n| --- | --- |\n| 1 | 2 |\n\n```js\nconst x = 1;\n```');
  const tableCopy = tableWrap.querySelector('.sv-table-copy');
  const codeCopy = codeWrap.querySelector('.sv-copy');
  assert.equal(tableCopy.children.length, 2, 'table copy has copy + check glyphs');
  assert.equal(codeCopy.children.length, 2, 'code copy has copy + check glyphs');

  for (const btn of [tableCopy, codeCopy]) {
    btn.click();
    await Promise.resolve();
    await Promise.resolve();
    assert.equal(btn.dataset.copied, 'true');
    assert.equal((btn.listeners.get('animationend') || []).length, 1);
    // Repeated click deduplicates listener (no leak in overlay-dom).
    btn.click();
    await Promise.resolve();
    await Promise.resolve();
    assert.equal(btn.dataset.copied, 'true');
    assert.equal((btn.listeners.get('animationend') || []).length, 1);
    // Unrelated animationName does not clear copied state.
    s.dispatch(btn, 'animationend', { animationName: 'other-anim' });
    assert.equal(btn.dataset.copied, 'true');
    // Matching chat-copy-hold clears data-copied and removes listener.
    s.dispatch(btn, 'animationend', { animationName: 'chat-copy-hold' });
    assert.equal(btn.dataset.copied, undefined);
    assert.equal((btn.listeners.get('animationend') || []).length, 0);
  }
});

test('inlineEmWidth supports limit early-exit and surrogate pairs consistently', () => {
  const { inlineEmWidth } = makeSandbox();
  assert.equal(inlineEmWidth([{ type: 'text', text: '🚀🎉' }]), 2);
  assert.ok(inlineEmWidth([{ type: 'text', text: 'a'.repeat(100) }], 6) > 6);
  assert.ok(inlineEmWidth([{ type: 'text', text: 'abcdef' }], 3.3) <= 3.3);
  assert.ok(inlineEmWidth([{ type: 'text', text: 'abcde' }, { type: 'strong', children: [{ type: 'text', text: 'fg' }] }], 3.3) > 3.3);
});
