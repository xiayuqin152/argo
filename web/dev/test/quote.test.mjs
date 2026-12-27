// node --test web/dev/test/  — quote-model.js: 「引用给 Agent」 for terminal
// output (U158) and web pages (B-05).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import {
  tidyQuote, turnOf, quoteSource, quoteBlock, quotePreview, terminalQuote, messageQuote, messageComment, webQuote, QUOTE_MAX, QUOTE_FOLD, answerQuote, pathQuote, requirementsQuote, quoteTargetOrder, workspaceTerminals } from '../../js/quote-model.js';
import { CodeContexts, MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';
import { pickTarget } from '../../js/linkage.js';

test('quotes mask source credentials in previews and messages', () => {
  const secret = 'SyntheticAa1234567890Zz0987654321';
  const text = 'Authorization: Bearer ' + secret;
  for (const result of [
    terminalQuote(text, { agent: text }),
    answerQuote({ source: text, text }),
    pathQuote({ path: '/r/a.go', lines: [text], agent: text }),
    webQuote({ kind: 'selection', text, title: text, url: 'https://example.org/?password=' + secret }),
    webQuote({ kind: 'page', title: text, url: 'https://example.org/?password=' + secret }),
    requirementsQuote([text]),
  ]) {
    assert.ok(result.quote, result.error);
    assert.ok(!JSON.stringify(result.quote).includes(secret), 'quote metadata and payload must be masked');
    assert.ok(result.quote.text.includes('***'));
  }
  const key = 'a'.repeat(64);
  const pem = 'line\n'.repeat(QUOTE_FOLD - 1) + '-----BEGIN PRIVATE KEY-----\n' + key + '\n-----END PRIVATE KEY-----';
  const quote = terminalQuote(pem, {}).quote;
  assert.ok(!quote.text.includes(key));
  assert.ok(quote.title.includes('***'), 'redact the multiline key before folding its preview');
});

test('tidyQuote: no ANSI or control characters, CRLF folded, the TUI gutter removed', () => {
  assert.equal(tidyQuote('\n  \x1b[1m⏺ 第一行\x1b[0m  \r\n    缩进的第二行\r\n\n'), '⏺ 第一行\n  缩进的第二行');
  assert.equal(tidyQuote('a\x07b\x1b]0;title\x07c'), 'abc');
  assert.equal(tidyQuote('x y'), 'x y');
});

test('tidyQuote handles huge line counts and still applies the byte limit after cleaning', () => {
  const oversized = 'A\n'.repeat(130000);
  for (const result of [
    terminalQuote(oversized, { agent: 'X' }),
    messageQuote(oversized),
    messageComment(oversized),
  ]) assert.match(result.error, /64 KiB/, 'oversized cleaned text returns the existing error instead of RangeError');

  const wrapped = '\n'.repeat(130000) + '  保留😀中文' + '\r\n'.repeat(130000);
  for (const result of [
    terminalQuote(wrapped, { agent: 'X' }),
    messageQuote(wrapped),
    messageComment(wrapped),
  ]) {
    assert.ok(result.quote, result.error);
    assert.ok(result.quote.text.includes('保留😀中文'));
  }
});

test('turnOf: the output belongs to the last prompt at or above it', () => {
  const turns = [{ nativeId: 'a', at: '2026-11-05T10:00:00Z' }, { nativeId: 'b', at: '2026-11-05T10:05:00Z' }, { nativeId: 'c', at: '' }];
  const rows = new Map([['a', 3], ['b', 40], ['c', 90]]);
  assert.deepEqual(turnOf(turns, rows, 55), { n: 2, at: '2026-11-05T10:05:00Z' });
  assert.deepEqual(turnOf(turns, rows, 90), { n: 3, at: '' });
  assert.equal(turnOf(turns, rows, 2), null, 'output above every located prompt has no turn');
  assert.equal(turnOf(turns, new Map([['b', 40]]), 50).n, 2, 'turns that are no longer on screen keep their numbers');
});

test('quoteSource: the turn with its time, or when it was quoted', () => {
  const at = new Date(2026, 10, 5, 21, 5).toISOString();
  assert.deepEqual(quoteSource({ agent: 'Claude Code「修登录」', turn: { n: 3, at }, now: new Date(2026, 10, 5, 23, 0).getTime() }), { long: 'Claude Code「修登录」 · 第 3 轮（21:05）', short: '第 3 轮' });
  assert.deepEqual(quoteSource({ agent: 'Codex', now: new Date(2026, 10, 5, 9, 7).getTime() }), { long: 'Codex · 选取于 09:07', short: '09:07' });
});

test('terminalQuote: the full plain text, fenced, with its source; the chip folds it', () => {
  const lines = Array.from({ length: 30 }, (_, i) => `  第 ${i + 1} 行`);
  const { quote } = terminalQuote(lines.join('\n'), { agent: 'Claude Code', turn: { n: 2, at: '' } });
  assert.equal(quote.kind, 'terminal');
  assert.equal(quote.label, '引用 第 2 轮 · 30 行');
  assert.equal(quote.text, '以下引用自 Claude Code · 第 2 轮 的输出：\n```text\n' + lines.map((s) => s.slice(2)).join('\n') + '\n```');
  assert.match(quote.title, /第 12 行\n…（共 30 行，折叠显示，发送全文）$/);
  assert.equal(quote.title.includes('第 13 行'), false);
  // A quote that itself has fences gets a longer fence.
  assert.equal(quoteBlock('来源：', 'a ``` b ```` c'), '来源：\n`````text\na ``` b ```` c\n`````');
  assert.equal(quotePreview('a\nb', QUOTE_FOLD), 'a\nb');
  assert.deepEqual(terminalQuote(' \n \x1b[0m', { agent: 'X' }), { error: '没有选中文字' });
  assert.match(terminalQuote('中'.repeat(QUOTE_MAX / 3 + 1), { agent: 'X' }).error, /64 KiB/);
});

test('U158 quote command stages the focused shell selection in the existing Agent; the menu keeps its explicit source', async () => {
  const source = fs.readFileSync(new URL('../../js/quote.js', import.meta.url), 'utf8');
  const start = source.indexOf('export async function quoteSelection(p) {');
  const end = source.indexOf('\n// FT131-01', start);
  assert.ok(start >= 0 && end > start, 'production quote command and menu registration');
  const code = source.slice(start, end).replace(/^export /gm, '');
  const term = text => ({
    hasSelection: () => true, getSelection: () => text,
    getSelectionPosition: () => ({ start: { x: 0, y: 0 }, end: { x: text.length, y: 0 } }),
    buffer: { active: { type: 'normal' } },
  });
  const agent = { id: 'agent-A', kind: 'terminal', agent: { run: 'A' }, info: { alive: true }, term: term('OLD-AGENT-A 中文旧选区'), label: () => 'Agent A' };
  const shell = { id: 'shell-B', kind: 'terminal', agent: null, info: { alive: true }, term: term('NEW-SHELL-B 中文新选区'), label: () => '终端「Shell B」' };
  const panes = { [agent.id]: agent, [shell.id]: shell };
  let focused = shell;
  const staged = [], commands = {}, terminalMenuExtras = [];
  const context = {
    app: { ui: { ctx: 'ctx' } }, focusedPane: () => focused, paneOf: id => panes[id],
    focusRef: () => ({ hostID: 'host', wsID: 'ws' }), stillFocused: () => true, navigationIntent: () => () => true,
    // B is the most recently focused terminal; the linkage helper still prefers A.
    targetTerminal: () => pickTarget([{ id: shell.id, agent: false, alive: true }, { id: agent.id, agent: true, alive: true }]),
    codeReferenceTarget: () => agent, turnFor: async () => null, sourceName: p => p.label(), terminalQuote,
    addQuote: (id, quote) => { staged.push({ id, quote }); return true; },
    toast: message => { throw new Error(message); },
    commands, register: (id, definition) => { commands[id] = definition; }, shortcutOf: () => '', terminalMenuExtras,
  };
  vm.runInNewContext(`${code}\nglobalThis.quoteCommand = commands.quoteSelection; globalThis.quoteMenu = terminalMenuExtras[0];`, context);
  assert.equal(context.quoteCommand.enabled(), true);
  assert.equal(context.quoteCommand.run(), true);
  await Promise.resolve();
  // addQuote is the composer-staging boundary; this route has no send call.
  assert.equal(staged.length, 1);
  assert.equal(staged[0].id, agent.id, 'the destination remains the existing Agent composer');
  assert.ok(staged[0].quote.text.includes('NEW-SHELL-B 中文新选区'));
  assert.ok(!staged[0].quote.text.includes('OLD-AGENT-A'));

  focused = { kind: 'browser' };
  assert.equal(context.quoteCommand.enabled(), false, 'a non-terminal focused pane has no terminal quote');
  assert.equal(context.quoteCommand.run(), false);
  assert.equal(staged.length, 1);

  const item = context.quoteMenu(agent, agent.term.getSelection());
  assert.equal(item.label, '引用给 Agent');
  await item.onClick();
  assert.equal(staged.length, 2, 'the right-click route still quotes its explicit pane');
  assert.equal(staged[1].id, agent.id);
  assert.ok(staged[1].quote.text.includes('OLD-AGENT-A 中文旧选区'));
});

test('webQuote: a selection with title, URL and tab; a page as title + URL + tab id', () => {
  const sel = webQuote({ kind: 'selection', text: '  报错信息\n  第二行 ', title: '构建日志', url: 'https://ci.example/1', tab: 't4' }).quote;
  assert.equal(sel.text, '以下引用自网页「构建日志」（https://ci.example/1，Argo 浏览器标签 t4）：\n```text\n报错信息\n第二行\n```');
  assert.equal(sel.label, '网页引用 · 2 行');
  const page = webQuote({ kind: 'page', title: '文档', url: 'https://docs.example/a', tab: 't4' }).quote;
  assert.equal(page.text, '引用此页：「文档」https://docs.example/a（Argo 浏览器标签 t4，可以用 `argo browser --tab t4` 操作它）');
  assert.deepEqual(webQuote({ kind: 'selection', text: '   ' }), { error: '网页里没有选中文字' });
  assert.deepEqual(webQuote({ kind: 'page', url: '' }), { error: '这个标签没有网页地址' });
});

test('quotes share the reference chips: order, limit, and editor invalidation leaves them', () => {
  const scope = { ws: 'w', context: 'root:/r', terminal: 't', run: 'r' };
  const store = new CodeContexts();
  const ref = store.stage(scope, { path: '/r/a.js', version: 1, hasSelection: true, startLine: 1, endLine: 2, selectionEndLine: 2 }, true);
  const pin = store.pin(ref);
  const q = store.addQuote(scope, terminalQuote('一段输出', { agent: 'A' }).quote);
  assert.deepEqual(store.pinned(scope).map((x) => (x.quote ? 'quote' : 'ref')), ['ref', 'quote']);
  assert.equal(q.text.startsWith('以下引用自 A'), true);
  // An editor source change drops editor references, never a quote.
  store.invalidate();
  assert.deepEqual(store.pinned(scope).map((x) => x.key), [q.key]);
  assert.equal(store.isPinned(pin), false);
  for (let i = 1; i < MAX_CODE_CONTEXTS; i++) assert.ok(store.addQuote(scope, { text: 'q' + i, label: 'q' }), 'quote ' + i);
  assert.equal(store.addQuote(scope, { text: 'one too many', label: 'x' }), null);
  assert.equal(store.unpin(q), true);
});

test('FT2-03 answerQuote: the answer\'s Markdown as it is, from 〈title〉· 最后回答; empty or oversized refused', () => {
  const r = answerQuote({ source: '审查 | 登录', text: '1. 判空\n```go\nx()\n```' });
  assert.equal(r.quote.kind, 'answer');
  assert.equal(r.quote.label, '回答 · 审查 | 登录');
  assert.equal(r.quote.text, '以下引用自「审查 | 登录」· 最后回答：\n````text\n1. 判空\n```go\nx()\n```\n````');
  assert.match(answerQuote({ source: 'A', text: 'x', turn: 3 }).quote.text, /^以下引用自「A」· 第 3 轮回答：/); // an earlier turn shown in the layer
  assert.match(answerQuote({ source: 'A', text: '  ' }).error, /还没有回答/);
  assert.match(answerQuote({ source: 'A', text: 'x'.repeat(QUOTE_MAX + 1) }).error, /64 KiB/);
});

test('FT131-01 pathQuote: path:line and the peek lines without numbers, from the Agent\'s reply', () => {
  const r = pathQuote({ path: '/r/a*b?[c].go', line: 62, lines: ['func f() {', '\tif x == nil {', '}'], agent: 'Codex「审查」' });
  assert.equal(r.quote.label, 'a*b?[c].go:62 · 3 行');
  assert.equal(r.quote.text, '以下引用自 Codex「审查」 的回复 提到的 /r/a*b?[c].go:62：\n```text\nfunc f() {\n\tif x == nil {\n}\n```');
  assert.equal(pathQuote({ path: '/r/x.go', line: 3, lines: [] }).quote.text, '以下引用自 终端输出 提到的 /r/x.go:3：\n```text\n\n```');
  assert.match(pathQuote({ path: '', line: 1, lines: ['x'] }).error, /路径/);
  // BG362-01: the 64 KiB of every quote; one minified line can be most of the 1 MiB peek read.
  for (const [lines, ok] of [
    [['a'.repeat(QUOTE_MAX)], true], // exactly 64 KiB
    [['a'.repeat(QUOTE_MAX + 1)], false], // one byte over
    [['a'.repeat(QUOTE_MAX - 3) + '中'], true], // a 3-byte character ending at the limit
    [['a'.repeat(QUOTE_MAX - 2) + '中'], false], // the same character crossing it
    [['a'.repeat(QUOTE_MAX / 2), 'b'.repeat(QUOTE_MAX / 2 - 1)], true], // the joining newline counts
    [['a'.repeat(QUOTE_MAX / 2), 'b'.repeat(QUOTE_MAX / 2)], false],
  ]) {
    const r = pathQuote({ path: '/r/dist/app.min.js', line: 1, lines });
    assert.equal(!r.error, ok, `${lines.map((l) => l.length).join('+')} chars`);
    if (!ok) assert.match(r.error, /64 KiB.*压缩.*编辑器/);
  }
});

test('FT36-01 requirementsQuote: the chosen own words, oldest first, numbered; nothing chosen refused', () => {
  const r = requirementsQuote(['只改 handler 层，不要动 idl', '测试要精简\n每条一个用例']);
  assert.equal(r.quote.kind, 'requirements');
  assert.equal(r.quote.label, '我的要求 · 2 条');
  assert.equal(r.quote.text, '以下是我之前提过的要求，压缩后再发一遍，请继续遵守：\n1. 只改 handler 层，不要动 idl\n2. 测试要精简\n   每条一个用例');
  assert.match(requirementsQuote([]).error, /勾选/);
});

test('quoteTargetOrder: live Agents but the source; the preferred one first, else the most recent (agentTarget rule)', () => {
  const order = [{ id: 'src', agent: true }, { id: 'sh', agent: false }, { id: 'b', agent: true }, { id: 'dead', agent: true, alive: false }, { id: 'c', agent: true }];
  assert.deepEqual(quoteTargetOrder(order, { exclude: 'src' }).map((t) => t.id), ['b', 'c']);
  assert.deepEqual(quoteTargetOrder(order, { exclude: 'src', prefer: 'c' }).map((t) => t.id), ['c', 'b']);
  assert.deepEqual(quoteTargetOrder(order, { prefer: 'src' }).map((t) => t.id), ['src', 'b', 'c']); // FT131-01: the path's own Agent
  assert.deepEqual(quoteTargetOrder(order, { exclude: 'src', prefer: 'sh' }).map((t) => t.id), ['b', 'c']);
  assert.deepEqual(quoteTargetOrder([], {}), []);
});

// U12: a hand-started CLI is an Agent pane (isAgentPane), so it is offered like
// a managed one, also when it sits in another context of the workspace.
test('workspaceTerminals: the other contexts\' terminals join, hand-started CLIs count as Agents', () => {
  const pane = (id, extra = {}) => ({ id, kind: 'terminal', ws: 'w1', isAgentPane: false, info: { alive: true }, ...extra });
  const order = [{ id: 'src', agent: true, alive: true }];
  const panes = [
    pane('src', { isAgentPane: true }), // already in order
    pane('manual', { isAgentPane: true }), // hand-started CLI in another context
    pane('shell'),
    pane('gone', { isAgentPane: true, info: { alive: false } }),
    pane('elsewhere', { ws: 'w2', isAgentPane: true }),
    pane('web', { kind: 'browser', isAgentPane: true }),
  ];
  const all = workspaceTerminals(order, panes, 'w1');
  assert.deepEqual(all.map((t) => [t.id, t.agent]), [['src', true], ['manual', true], ['shell', false], ['gone', true]]);
  assert.deepEqual(quoteTargetOrder(all, { exclude: 'src' }).map((t) => t.id), ['manual'], 'the menu lists the manual CLI; shells and ended panes stay out');
  assert.deepEqual(order, [{ id: 'src', agent: true, alive: true }], 'the input order is not modified');
});
