import test from 'node:test';
import assert from 'node:assert/strict';
import { capChatReceipts, chatReceiptStatus, chatDiffLines, chatScope } from '../../js/agent-chat-model.js';
const row = (text, offset = 100, id = 'u1') => ({ text, offset, id, role: 'user', type: 'message' });
const p = (text) => ({ text });

test('receipts keep local delivery state without claiming another client same text', () => {
 const pending = capChatReceipts([p('same'), p('other')]);
 assert.equal(pending.length, 2);
 assert.equal(chatReceiptStatus({ ok: true }), '已投递 · 等待原生确认');
 assert.equal(chatReceiptStatus({ ok: true, queued: true }), '已排队 · 等待 Agent 接收');
 assert.equal(chatReceiptStatus({ ok: true, pasted: true }), '已粘贴 · 请到终端确认');
 assert.equal(chatReceiptStatus({ ok: false, notSent: true, error: 'refused' }), 'refused');
});

test('receipt history is bounded to the latest twenty without replay on close', () => {
 const pending = Array.from({ length: 25 }, (_, i) => ({ id: `send-${i}`, text: `message-${i}` }));
 const capped = capChatReceipts(pending);
 assert.equal(capped.length, 20);
 assert.equal(capped[0].id, 'send-5');
 assert.equal(capped.at(-1).id, 'send-24');
 assert.equal(capChatReceipts([]).length, 0);
});

test('diff content starting with --/++ inside a hunk remains a change', () => {
 const lines = chatDiffLines('--- a/x\n+++ b/x\n@@ -1 +1 @@\n--- old\n+++ new');
 assert.deepEqual(lines.map((l) => l.kind), ['head', 'head', 'head', 'del', 'add']);
});
test('view selection is scoped to host, workspace and pane', () => {
 const pane = { hostID: 'a', ws: 'w', id: 't' };
 assert.notEqual(chatScope(pane), chatScope({ ...pane, hostID: 'b' }));
 assert.notEqual(chatScope(pane), chatScope({ ...pane, ws: 'other' }));
});
test('failed and accepted receipts remain distinct local states', () => {
 const failed = { ...p('refused'), failed: 'guard refused' };
 const remaining = capChatReceipts([failed, p('accepted')]);
 assert.equal(remaining.length, 2);
 assert.equal(remaining[0], failed);
 assert.equal(chatReceiptStatus({ ok: false, notSent: true, error: 'guard refused' }), 'guard refused');
});

import { projectChat, toolPresentation, readRunLabel, chatElapsed, resolveToolFile } from '../../js/agent-chat-tools-model.js';
const call = (id, name, args) => ({ id, call: id, type: 'tool', name, text: typeof args === 'string' ? args : JSON.stringify(args) });
const result = (id, text, failed = false) => ({ id: `result:${id}`, call: id, type: 'result', text, failed });
test('historical relative files use recorded cwd or stay unresolved', () => {
 assert.deepEqual(resolveToolFile({ cwd: '/repo/a' }, 'x.go'), { path: '/repo/a/x.go', open: true });
 assert.deepEqual(resolveToolFile({ cwd: '/repo/a' }, '/abs/x.go'), { path: '/abs/x.go', open: true });
 assert.deepEqual(resolveToolFile({}, 'x.go'), { path: 'x.go', open: false });
 assert.deepEqual(resolveToolFile({ cwd: 'relative' }, 'x.go'), { path: 'x.go', open: false });
});

test('native results pair by call id across out-of-order batches and never become separate rows', () => {
 const a = call('a', 'Bash', { command: 'go test ./x' }), b = call('b', 'exec_command', { cmd: 'pwd' });
 const before = projectChat([a, b]);
 assert.equal(before.groups[0].children[0].done, false);
 const after = projectChat([a, b, result('b', 'cwd'), result('a', 'Exit code 1\nFAIL', true)]);
 const children = after.groups[0].children;
 assert.equal(children.length, 2);
 assert.equal(children[0].label, '运行 go test ./x');
 assert.equal(children[0].failed, true);
 assert.equal(children[0].exit, 1);
 assert.equal(children[1].output, 'cwd');
 assert.equal(after.orphans, 0);
 assert.equal(projectChat([result('outside-page', 'old')]).orphans, 1);
 assert.equal(projectChat([result('outside-page', 'old')]).groups.length, 0);
});
test('Claude and Codex semantic tools hide raw argument envelopes', () => {
 const edit = toolPresentation({ ...call('e', 'Edit', { file_path: 'example.go' }), diff: '--- a/example.go\n+++ b/example.go\n-old\n+new\n' });
 assert.equal(edit.label, '编辑 example.go'); assert.equal(edit.added, 1); assert.equal(edit.removed, 1);
 const patch = toolPresentation(call('p', 'functions.apply_patch', '*** Begin Patch\n*** Update File: x.go\n@@\n-old\n+new\n*** End Patch'));
 assert.deepEqual(patch.paths, ['x.go']); assert.equal(patch.added, 1);
 const shell = toolPresentation(call('s', 'shell', { command: ['go', 'test', './x'] }), result('s', '{"output":"FAIL","metadata":{"exit_code":2}}'));
 assert.equal(shell.label, '运行 go test ./x'); assert.equal(shell.output, 'FAIL'); assert.equal(shell.exit, 2); assert.equal(shell.failed, true);
 assert.equal(toolPresentation(call('js', 'exec', 'const r = await tools.exec_command({cmd: "pwd"})')).label, '执行 JavaScript');
 const unknown = toolPresentation(call('u', 'UnknownTool', { nested: { private: 'value' }, limit: 12 }));
 assert.equal(unknown.label, 'UnknownTool · 12'); assert.ok(!unknown.label.includes('{'));
});
test('consecutive readonly calls collapse into a counted run within one assistant turn', () => {
 const reads = Array.from({ length: 5 }, (_, i) => call(`r${i}`, 'Read', { file_path: `${i}.go` }));
 const page = projectChat([row('question'), ...reads.flatMap((c) => [c, result(c.call, 'body')]), { id: 'a', type: 'message', role: 'assistant', text: 'one' }, { id: 'b', type: 'message', role: 'assistant', text: 'two' }, row('next', 300, 'u2')]);
 assert.equal(page.groups.length, 3);
 assert.equal(page.groups[1].children.length, 3);
 const run = page.groups[1].children[0]; assert.equal(run.kind, 'reads'); assert.equal(readRunLabel(run.children), '读取了 5 个文件');
 assert.equal(toolPresentation(call('g', 'Grep', { pattern: 'foo' }), result('g', 'Found 12 matches')).label, '搜索 “foo”（12 处）');
});
test('questions and plans retain semantic lists; failed empty results still complete the call', () => {
 const q = toolPresentation(call('q', 'AskUserQuestion', { questions: [{ question: '继续？', options: [{ label: '是' }] }] }));
 assert.equal(q.kind, 'question'); assert.equal(q.questions[0].options[0].label, '是');
 const plan = toolPresentation(call('p', 'update_plan', { plan: [{ step: 'test', status: 'completed' }] }));
 assert.equal(plan.steps[0].status, 'completed');
 const failed = toolPresentation(call('r', 'Read', { file_path: 'a.go' }), result('r', '', true));
 assert.equal(failed.failed, true); assert.equal(failed.done, true);
 assert.equal(chatElapsed('2026-11-11T00:00:00Z', Date.parse('2026-11-11T00:01:05Z')), '1 分 5 秒');
});
test('real Codex exec commands classify only a literal read-only shell subset', () => {
 for (const [cmd, label] of [["sed -n '1,20p' a.go", '读取 a.go'], ['cat a.go b.go', '读取 a.go、b.go'], ["cat 'a b.go'", '读取 a b.go'], ['ls -la src', '列出 src'], ['rg -n "foo" src', '搜索 “foo”']]) {
  const it = toolPresentation(call(cmd, 'exec_command', { cmd }));
  assert.equal(it.label, label); assert.equal(it.readonly, true);
 }
 for (const cmd of ['cat a.go; rm b.go', 'cat a.go > b.go', 'cat $(echo a.go)', 'cat *.go', 'cat {a,b}.go', "sed -n '1p;w out' a.go", 'rg --pre command foo .', 'ls --unknown src', 'cat "unterminated']) {
  const it = toolPresentation(call(cmd, 'exec_command', { cmd }));
  assert.equal(it.kind, 'command', cmd); assert.equal(it.readonly, false, cmd);
 }
});
test('malformed native tool parameters remain inspectable as unknown tools', () => {
 for (const [name, args] of [['AskUserQuestion', { questions: [null] }], ['AskUserQuestion', { questions: [{ options: 'bad' }] }], ['update_plan', { plan: {} }], ['exec_command', { cmd: {} }], ['Read', { path: {} }], ['AskUserQuestion', { questions: [{ question: { innerHTML: 'unsafe' } }] }], ['AskUserQuestion', { questions: [{ question: 'choose', options: [null] }] }]]) {
  const it = toolPresentation(call('bad', name, args));
  assert.equal(it.kind, 'other'); assert.ok(it.label.includes('参数格式无法识别'));
 }
});
test('Codex web.run preserves native search and open semantics', () => {
 assert.equal(toolPresentation(call('w', 'web.run', { search_query: [{ search: 'documentation' }] })).label, '搜索网页 documentation');
 assert.equal(toolPresentation(call('o', 'web.run', { open: [{ ref_id: 'https://example.test/docs' }] })).label, '浏览 https://example.test/docs');
});
