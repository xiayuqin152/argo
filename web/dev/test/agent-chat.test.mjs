import test from 'node:test';
import assert from 'node:assert/strict';
import {
  capChatReceipts, chatReceiptStatus, chatDiffLines, chatScope,
  CHAT_DELIVERED_GRACE_MS, normalizeEchoText, chatEchoMatchSpan, reconcileChatReceipts,
} from '../../js/agent-chat-model.js';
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

test('r29-6: resolveToolFile expands ~/ against valid home, normalizes POSIX paths, and never concatenates ~/ onto cwd', () => {
 assert.deepEqual(resolveToolFile({ cwd: '/repo/a' }, '~/shots/bug.png', '/home/tester'), { path: '/home/tester/shots/bug.png', open: true });
 assert.deepEqual(resolveToolFile({ cwd: '/repo/a' }, '~/shots/bug.png', '/home/tester/'), { path: '/home/tester/shots/bug.png', open: true });
 assert.deepEqual(resolveToolFile({ cwd: '/repo/a' }, '~/shots/bug.png', '/'), { path: '/shots/bug.png', open: true });
 assert.deepEqual(resolveToolFile({}, '~/shots/bug.png', '/home/tester'), { path: '/home/tester/shots/bug.png', open: true });
 assert.deepEqual(resolveToolFile({ cwd: '/repo/a' }, '~/shots/../clean/./bug.png', '/home/tester'), { path: '/home/tester/clean/bug.png', open: true });
 assert.deepEqual(resolveToolFile({ cwd: '/repo/a' }, '~/shots/bug.png', 'C:\\Users\\dev'), { path: 'C:\\Users\\dev/shots/bug.png', open: true });
 assert.deepEqual(resolveToolFile({ cwd: '/repo/a' }, '~/shots/bug.png', ''), { path: '~/shots/bug.png', open: false });
 assert.deepEqual(resolveToolFile({ cwd: '/repo/a' }, '~/shots/bug.png', 'relative/home'), { path: '~/shots/bug.png', open: false });
 assert.deepEqual(resolveToolFile({ cwd: '/repo/a' }, '../b/./x.go'), { path: '/repo/b/x.go', open: true });
 assert.deepEqual(resolveToolFile({ cwd: '/repo/a' }, '/abs/../clean/x.go'), { path: '/clean/x.go', open: true });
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

test('chatReceiptStatus reports steer outcomes and queued fallback notes without breaking existing statuses', () => {
 assert.equal(chatReceiptStatus({ ok: true, steered: true }), '已插话 · 等待 Agent 看到');
 assert.equal(chatReceiptStatus({ ok: true, queued: true, note: '等待审批确认，已改为排队' }), '等待审批确认，已改为排队');
 assert.equal(chatReceiptStatus({ ok: true, queued: true, note: '' }), '已排队 · 等待 Agent 接收');
});

test('normalizeEchoText and chatEchoMatchSpan handle exact, merged rapid sends, duplicate isolation, and ClipMasked prefix', () => {
 assert.equal(normalizeEchoText('<attached_images>\n/tmp/a.png\n</attached_images>\n<pasted_content>hello</pasted_content> [Image #1]  world'), 'hello world');

 // Exact short match works, but short text never matches a longer residual.
 assert.equal(chatEchoMatchSpan('ok', 'ok')?.residual, '');
 assert.equal(chatEchoMatchSpan('ok', 'okay then'), null);

 // Merged rapid sends consume only their slice; duplicate identical send cannot reuse consumed text.
 const m1 = chatEchoMatchSpan('rapid one', 'rapid one\nrapid two');
 assert.equal(m1?.kind, 'substring');
 assert.equal(m1?.residual, 'rapid two');
 assert.equal(chatEchoMatchSpan('rapid one', m1.residual), null);
 const m2 = chatEchoMatchSpan('rapid two', m1.residual);
 assert.equal(m2?.kind, 'exact');
 assert.equal(m2?.residual, '');

 // Removing a middle slice keeps a NUL boundary so unrelated halves never stitch into a false match.
 const mid = chatEchoMatchSpan('middle123', 'aaaa middle123 bbbb');
 assert.equal(mid?.kind, 'substring');
 assert.equal(chatEchoMatchSpan('aaaabbbb', mid.residual), null);
 assert.equal(chatEchoMatchSpan('aaaa bbbb', mid.residual), null);
 assert.equal(chatEchoMatchSpan('aaaa', mid.residual)?.residual, 'bbbb');

 // ClipMasked prefix match requires trailing '…' OR allowPrefix=true, and >=8 non-whitespace codepoints.
 const longSent = 'abcdefghij'.repeat(20);
 assert.equal(chatEchoMatchSpan(longSent, 'abcdefghij'.repeat(5) + '…')?.kind, 'prefix');
 assert.equal(chatEchoMatchSpan(longSent, 'abcdefghij'.repeat(5)), null);
 assert.equal(chatEchoMatchSpan(longSent, 'abcdefghij'.repeat(5), { allowPrefix: true })?.kind, 'prefix');
 assert.equal(chatEchoMatchSpan(longSent, 'abcdefg…'), null);
 assert.equal(chatEchoMatchSpan('please run tests and fix failures', 'please run tests'), null);

 // Space-padded short strings (<8 non-whitespace codepoints) cannot bypass substring or prefix guards.
 assert.equal(chatEchoMatchSpan('a b c d e', 'a b c d e extra'), null);
 assert.equal(chatEchoMatchSpan('a b c d e f g h i', 'a b c d e…'), null);
 assert.equal(chatEchoMatchSpan('a b c d e', 'a b c d e')?.kind, 'exact');
});

test('reconcileChatReceipts enforces boundaryOffset, 1-to-1 claiming, state guards, and idle grace', () => {
 const id = { run: 'r1', engine: 'claude', session: 's1' };
 const mk = (extra) => ({ id: 'a1', text: 'hello world', kind: 'delivered', status: '已投递 · 等待原生确认', boundaryOffset: 200, deliveredAt: 1000, context: { identity: id, source: 'src1' }, ...extra });
 const claimed = new Map();

 // Pre-send record (offset < boundaryOffset) must NOT clear receipt.
 const pre = reconcileChatReceipts([mk()], [row('hello world', 100, 'u0')], { identity: id, source: 'src1', claimed, now: 2000 });
 assert.equal(pre.changed, false);
 assert.equal(pre.remaining.length, 1);

 // Two identical sends with only one post-boundary record: only first clears.
 const dup1 = mk({ id: 'a1' }), dup2 = mk({ id: 'a2' });
 const oneEcho = reconcileChatReceipts([dup1, dup2], [row('hello world', 200, 'u1')], { identity: id, source: 'src1', claimed, now: 2000 });
 assert.equal(oneEcho.changed, true);
 assert.deepEqual(oneEcho.remaining.map((r) => r.id), ['a2']);

 // Multi-block user record at same offset is joined before matching.
 const multi = mk({ id: 'm1', text: 'line one\nline two', boundaryOffset: 300 });
 const multiRes = reconcileChatReceipts([multi], [row('line one', 300, 'u2:0'), row('line two', 300, 'u2:1')], { identity: id, source: 'src1', claimed, now: 2000 });
 assert.equal(multiRes.changed, true);
 assert.equal(multiRes.remaining.length, 0);

 // Protected receipt kinds and cross-session/source receipts never auto-clear, even with matching echo or past grace.
 const protectedList = [
  mk({ id: 'sending', kind: 'sending', status: undefined }),
  mk({ id: 'failed', kind: 'failed', failed: 'refused', notSent: true }),
  mk({ id: 'unknown', kind: 'unknown', unknown: true }),
  mk({ id: 'pasted', kind: 'pasted' }),
  mk({ id: 'queued', kind: 'queued', queueDelivered: false }),
  mk({ id: 'other-sess', context: { identity: { ...id, session: 's2' }, source: 'src1' } }),
  mk({ id: 'other-src', context: { identity: id, source: 'src2' } }),
 ];
 const kept = reconcileChatReceipts(protectedList, [row('hello world', 400, 'u3')], { identity: id, source: 'src1', claimed: new Map(), now: 1000 + CHAT_DELIVERED_GRACE_MS + 5000, working: false });
 assert.equal(kept.changed, false);
 assert.equal(kept.remaining.length, protectedList.length);

 // Idle grace expires delivered & steered only when !working, never native-accepted.
 const graceList = [
  mk({ id: 'deliv', kind: 'delivered', text: '/compact', deliveredAt: 1000 }),
  mk({ id: 'steer', kind: 'steered', text: '/status', deliveredAt: 1000 }),
  mk({ id: 'native', kind: 'native-accepted', text: 'codex queued', deliveredAt: 1000 }),
 ];
 const whileWorking = reconcileChatReceipts(graceList, [], { identity: id, source: 'src1', now: 1000 + CHAT_DELIVERED_GRACE_MS, working: true });
 assert.equal(whileWorking.changed, false);
 assert.equal(whileWorking.remaining.length, 3);
 const whenIdle = reconcileChatReceipts(graceList, [], { identity: id, source: 'src1', now: 1000 + CHAT_DELIVERED_GRACE_MS, working: false });
 assert.equal(whenIdle.changed, true);
 assert.deepEqual(whenIdle.remaining.map((r) => r.id), ['native']);

 // Unclipped shorter message never steals or clears a longer pending send; exact runs before prefix.
 const longer = mk({ id: 'long', text: 'please run tests and fix failures', boundaryOffset: 500 });
 const shorter = mk({ id: 'short', text: 'please run tests', boundaryOffset: 500 });
 const exactOnly = reconcileChatReceipts([longer, shorter], [row('please run tests', 500, 'u4')], { identity: id, source: 'src1', claimed: new Map(), now: 2000 });
 assert.equal(exactOnly.changed, true);
 assert.deepEqual(exactOnly.remaining.map((r) => r.id), ['long']);

 // Truncated record (row.truncated === true without trailing ellipsis) reconciles via prefix fallback.
 const truncEcho = reconcileChatReceipts([longer], [{ ...row('please run tests', 520, 'u5'), truncated: true }], { identity: id, source: 'src1', claimed: new Map(), now: 2000 });
 assert.equal(truncEcho.changed, true);
 assert.equal(truncEcho.remaining.length, 0);

 // Image-only receipt reconciles 1-to-1 against post-boundary image-block-only user record.
 const img1 = mk({ id: 'img1', text: '请用 Read查看图片：@/tmp/a.png', draft: '', attachments: [{ label: 'a.png', title: '/tmp/a.png' }], boundaryOffset: 600 });
 const img2 = mk({ id: 'img2', text: '请用 Read查看图片：@/tmp/b.png', draft: '', attachments: [{ label: 'b.png', title: '/tmp/b.png' }], boundaryOffset: 600 });
 const imgRec = reconcileChatReceipts([img1, img2], [{ ...row('', 600, 'u6:0'), images: [{ index: 0, type: 'image/png' }] }], { identity: id, source: 'src1', claimed: new Map(), now: 2000 });
 assert.equal(imgRec.changed, true);
 assert.deepEqual(imgRec.remaining.map((r) => r.id), ['img2']);
});

test('r29-5 + hot-scan: Pass 1a exact beats Pass 1b substring, merged <8 cp rapid sends reconcile, Pass 3 rejects non-image attachments, and hot path skips ineligible/pre-boundary scans', () => {
 const id = { run: 'r1', engine: 'claude', session: 's1' };
 const mk = (extra) => ({ id: 'a1', text: 'hello world', kind: 'delivered', status: '已投递 · 等待原生确认', boundaryOffset: 200, deliveredAt: 1000, context: { identity: id, source: 'src1' }, ...extra });

 // 1. chatEchoMatchSpan exactOnly mode rejects substring and prefix matches.
 assert.equal(chatEchoMatchSpan('rapid one', 'rapid one extra', { exactOnly: true }), null);
 assert.equal(chatEchoMatchSpan('abcdefghij'.repeat(5), 'abcdefghij'.repeat(2) + '…', { exactOnly: true }), null);
 assert.equal(chatEchoMatchSpan('rapid one', 'rapid one', { exactOnly: true })?.kind, 'exact');

 // 2. Pass 1a exact runs across ALL eligible receipts before Pass 1b substring:
 // shorter receipt listed first must NOT steal longer receipt's exact echo.
 const shorter = mk({ id: 'short', text: 'please run tests', boundaryOffset: 200 });
 const longer = mk({ id: 'long', text: 'please run tests and fix failures', boundaryOffset: 200 });
 const exactWins = reconcileChatReceipts([shorter, longer], [row('please run tests and fix failures', 200, 'u-long')], { identity: id, source: 'src1', claimed: new Map(), now: 2000 });
 assert.equal(exactWins.changed, true);
 assert.deepEqual(exactWins.remaining.map((r) => r.id), ['short']);

 // 3. Merged rapid sends where the second receipt is <8 codepoints reconcile via Pass 1b substring + exact-on-residual.
 const r1 = mk({ id: 'rapid1', text: 'please run tests', boundaryOffset: 300 });
 const r2 = mk({ id: 'rapid2', text: 'ok', boundaryOffset: 300 });
 const merged = reconcileChatReceipts([r1, r2], [row('please run tests\nok', 300, 'u-merged')], { identity: id, source: 'src1', claimed: new Map(), now: 2000 });
 assert.equal(merged.changed, true);
 assert.equal(merged.remaining.length, 0);

 // 4. Pass 3 tight image-only classification rejects file refs, quotes, non-image kinds, and mixed attachments, while accepting image prompt prefixes.
 const imgOnlyRow = [{ ...row('', 400, 'u-img:0'), images: [{ index: 0, type: 'image/png' }] }];
 const nonImageReceipts = [
  mk({ id: 'file-ref', text: '文件引用：@/tmp/notes.txt', draft: '', attachments: [{ label: 'notes.txt', title: '/tmp/notes.txt', text: '文件引用：@/tmp/notes.txt' }], boundaryOffset: 400 }),
  mk({ id: 'file-ref-png', text: '文件引用：@/tmp/shot.png', draft: '', attachments: [{ label: 'shot.png', title: '/tmp/shot.png', text: '文件引用：@/tmp/shot.png' }], boundaryOffset: 400 }),
  mk({ id: 'msg-quote', text: '以下引用自 你：\n> hello', draft: '', attachments: [{ kind: 'message', label: '引用', title: 'shot.png', text: '以下引用自 你：\n> hello' }], boundaryOffset: 400 }),
  mk({ id: 'code-ctx', text: 'code snippet', draft: '', attachments: [{ kind: 'code', label: 'a.png', title: '/repo/a.png', text: 'code snippet' }], boundaryOffset: 400 }),
  mk({ id: 'restored-ref', text: 'restored', draft: '', attachments: [{ kind: 'restored', label: 'a.png', title: '/repo/a.png', text: 'restored' }], boundaryOffset: 400 }),
  mk({ id: 'mixed-att', text: '请用 Read查看图片：@/tmp/a.png\n文件引用：@/tmp/b.txt', draft: '', attachments: [{ label: 'a.png', title: '/tmp/a.png', text: '请用 Read查看图片：@/tmp/a.png' }, { label: 'b.txt', title: '/tmp/b.txt', text: '文件引用：@/tmp/b.txt' }], boundaryOffset: 400 }),
 ];
 const keptNonImg = reconcileChatReceipts(nonImageReceipts, imgOnlyRow, { identity: id, source: 'src1', claimed: new Map(), now: 2000 });
 assert.equal(keptNonImg.changed, false);
 assert.equal(keptNonImg.remaining.length, nonImageReceipts.length);

 const promptPrefixImg = mk({ id: 'img-prefix', text: '请用图片查看工具查看图片："/tmp/blob-no-ext"', draft: '', attachments: [{ label: 'blob', title: '/tmp/blob-no-ext', text: '请用图片查看工具查看图片："/tmp/blob-no-ext"' }], boundaryOffset: 400 });
 const clearedPrefixImg = reconcileChatReceipts([promptPrefixImg], imgOnlyRow, { identity: id, source: 'src1', claimed: new Map(), now: 2000 });
 assert.equal(clearedPrefixImg.changed, true);
 assert.equal(clearedPrefixImg.remaining.length, 0);

 // 5. Early return when no receipts are eligible never iterates rows.
 let iterated = 0;
 const trackedRows = {
  [Symbol.iterator]() {
   iterated++;
   return [][Symbol.iterator]();
  },
 };
 const ineligible = [mk({ id: 'u', kind: 'unknown', unknown: true }), mk({ id: 'f', kind: 'failed', failed: 'err' })];
 const early = reconcileChatReceipts(ineligible, trackedRows, { identity: id, source: 'src1', now: 2000 });
 assert.equal(early.changed, false);
 assert.equal(early.remaining.length, 2);
 assert.equal(iterated, 0, 'rows must not be iterated when no receipts are eligible');

 // 6. minBoundary filtering skips pre-boundary rows and still executes idle grace expiry when byOffset.size === 0.
 const expired = mk({ id: 'exp', text: '/compact', boundaryOffset: 500, deliveredAt: 1000 });
 const preRows = [row('/compact', 100, 'u-old-1'), row('/compact', 499, 'u-old-2')];
 const beforeGrace = reconcileChatReceipts([expired], preRows, { identity: id, source: 'src1', now: 2000, working: false });
 assert.equal(beforeGrace.changed, false);
 assert.equal(beforeGrace.remaining.length, 1);
 const afterGrace = reconcileChatReceipts([expired], preRows, { identity: id, source: 'src1', now: 1000 + CHAT_DELIVERED_GRACE_MS, working: false });
 assert.equal(afterGrace.changed, true);
 assert.equal(afterGrace.remaining.length, 0, 'idle grace still expires when all rows precede minBoundary');
});

test('toolPresentation carries result images and Read/view_image image paths', () => {
 const toolCall = { ...call('img1', 'Read', { file_path: '/tmp/shot.png' }), offset: 512 };
 const toolRes = { ...result('img1', ''), offset: 600, images: [{ index: 0, type: 'image/png', width: 100, height: 80, size: 1234 }] };
 const pres = toolPresentation(toolCall, toolRes);
 assert.equal(pres.imagePath, '/tmp/shot.png');
 assert.equal(pres.imageOffset, 512);
 assert.deepEqual(pres.images, [{ index: 0, type: 'image/png', width: 100, height: 80, size: 1234, itemId: 'result:img1', offset: 600 }]);

 const viewed = toolPresentation({ ...call('img2', 'functions.view_image', { image_path: 'charts/out.webp' }), offset: 700 });
 assert.equal(viewed.kind, 'read');
 assert.equal(viewed.imagePath, 'charts/out.webp');
 assert.equal(viewed.imageOffset, 700);

 const codeRead = toolPresentation({ ...call('code1', 'Read', { file_path: 'main.go' }), offset: 800 });
 assert.equal(codeRead.imagePath, undefined);
});

test('projectChat merges consecutive user items sharing numeric offset while preserving original image itemId and cache reuse', () => {
 const imgBlock = { id: 'u1:0', offset: 1024, type: 'message', role: 'user', text: '', images: [{ index: 0, type: 'image/png', width: 64, height: 64 }] };
 const txtBlock = { id: 'u1:1', offset: 1024, type: 'message', role: 'user', text: '看看这张图', at: '2026-12-06T00:00:00Z' };
 const imgOnly0 = { id: 'u2:0', offset: 2048, type: 'message', role: 'user', text: '', images: [{ index: 0, type: 'image/jpeg' }] };
 const imgOnly1 = { id: 'u2:1', offset: 2048, type: 'message', role: 'user', text: '', images: [{ index: 0, type: 'image/webp' }] };
 const rows = [imgBlock, txtBlock, { id: 'a1', type: 'message', role: 'assistant', text: '好的' }, imgOnly0, imgOnly1];

 const p1 = projectChat(rows);
 assert.equal(p1.groups.length, 3);
 assert.equal(p1.groups[0].kind, 'user');
 assert.equal(p1.groups[0].id, 'u1:1');
 assert.equal(p1.groups[0].text, '看看这张图');
 assert.deepEqual(p1.groups[0].mergedIds, ['u1:0', 'u1:1']);
 assert.deepEqual(p1.groups[0].images, [{ index: 0, type: 'image/png', width: 64, height: 64, itemId: 'u1:0', offset: 1024 }]);

 // Image-only multi-block user record falls back to block 0's id.
 assert.equal(p1.groups[2].id, 'u2:0');
 assert.equal(p1.groups[2].text, '');
 assert.deepEqual(p1.groups[2].mergedIds, ['u2:0', 'u2:1']);
 assert.deepEqual(p1.groups[2].images.map((im) => [im.itemId, im.index]), [['u2:0', 0], ['u2:1', 0]]);

 // Cache reuse on unchanged poll.
 const p2 = projectChat([...rows, { id: 'a2', type: 'message', role: 'assistant', text: '更多' }], p1);
 assert.equal(p2.groups[0], p1.groups[0]);
 assert.equal(p2.groups[2], p1.groups[2]);

 // Replacing one block in a merged user group invalidates that group.
 const p3 = projectChat([imgBlock, { ...txtBlock, text: '改了' }, rows[2], imgOnly0, imgOnly1], p2);
 assert.notEqual(p3.groups[0], p2.groups[0]);
 assert.equal(p3.groups[0].text, '改了');
 assert.equal(p3.groups[2], p2.groups[2]);

 // Consecutive user items without numeric offsets are NOT merged.
 const noOff = projectChat([
  { id: 'x1', type: 'message', role: 'user', text: 'one' },
  { id: 'x2', type: 'message', role: 'user', text: 'two' },
 ]);
 assert.equal(noOff.groups.length, 2);
});

test('Bug 04: whitespace-preserving tiered receipt matching separates A B vs AB and A  B vs A B while preserving framing, CRLF, multi-block, merged sends, and guards', () => {
 for (const [engine, kind, status] of [
  ['claude', 'steered', '已插话 · 等待 Agent 看到'],
  ['codex', 'native-accepted', 'Codex 已接收'],
 ]) {
  const id = { run: `r-${engine}`, engine, session: `s-${engine}` };
  const mk = (extra) => ({
   id: 'a1', text: '', kind, status, boundaryOffset: 100, deliveredAt: 1000,
   context: { identity: id, source: 'src1' }, ...extra,
  });

  // 1. ["打印字符串 'A B'", "打印字符串 'AB'"] with echo "打印字符串 'AB'" clears ONLY receipt #2.
  const r1 = mk({ id: 'r-space', text: "打印字符串 'A B'", boundaryOffset: 100 });
  const r2 = mk({ id: 'r-compact', text: "打印字符串 'AB'", boundaryOffset: 100 });
  const resAB = reconcileChatReceipts([r1, r2], [row("打印字符串 'AB'", 120, 'u-ab')], { identity: id, source: 'src1', claimed: new Map(), now: 2000 });
  assert.equal(resAB.changed, true, `${engine}: receipt #2 clears`);
  assert.deepEqual(resAB.remaining.map((r) => r.id), ['r-space'], `${engine}: 'A B' receipt must not be cleared by 'AB' echo`);

  // 2. Single pending "打印字符串 'A B'" with echo "打印字符串 'AB'" stays pending.
  const singleRes = reconcileChatReceipts([r1], [row("打印字符串 'AB'", 120, 'u-ab-single')], { identity: id, source: 'src1', claimed: new Map(), now: 2000 });
  assert.equal(singleRes.changed, false, `${engine}: single 'A B' stays pending on 'AB' echo`);
  assert.deepEqual(singleRes.remaining.map((r) => r.id), ['r-space']);

  // 3. ["打印字符串 'A  B'", "打印字符串 'A B'"] with echo "打印字符串 'A B'" clears ONLY receipt #2 (Pass 1a strict beats Pass 1b collapsed).
  const rDouble = mk({ id: 'r-double', text: "打印字符串 'A  B'", boundaryOffset: 100 });
  const rSingle = mk({ id: 'r-single', text: "打印字符串 'A B'", boundaryOffset: 100 });
  const resTier = reconcileChatReceipts([rDouble, rSingle], [row("打印字符串 'A B'", 130, 'u-single')], { identity: id, source: 'src1', claimed: new Map(), now: 2000 });
  assert.equal(resTier.changed, true, `${engine}: strict exact wins`);
  assert.deepEqual(resTier.remaining.map((r) => r.id), ['r-double'], `${engine}: double-space receipt stays pending`);
 }

 const id = { run: 'r1', engine: 'claude', session: 's1' };
 const mk = (extra) => ({
  id: 'a1', text: '', kind: 'delivered', status: '已投递 · 等待原生确认', boundaryOffset: 100, deliveredAt: 1000,
  context: { identity: id, source: 'src1' }, ...extra,
 });

 // 4. CRLF and trailing spaces normalize strictly (Pass 1a).
 const crlfRes = reconcileChatReceipts(
  [mk({ id: 'crlf', text: 'first line\r\nsecond line   ' })],
  [row('  first line\nsecond line\r\n', 110, 'u-crlf')],
  { identity: id, source: 'src1', claimed: new Map(), now: 2000 },
 );
 assert.equal(crlfRes.changed, true);
 assert.equal(crlfRes.remaining.length, 0);

 // 5. Multi-block '\n' vs space and <image>/[Image #1] framing double spaces match via Pass 1b collapsed exact.
 const frameRes = reconcileChatReceipts(
  [
   mk({ id: 'multi-nl', text: 'alpha beta\ngamma delta' }),
   mk({ id: 'img-frame', text: 'check screenshot please' }),
  ],
  [
   row('alpha beta  gamma delta', 120, 'u-multi'),
   row('<image name=[Image #1] path="/tmp/x.png"></image> [Image #1]  check  [Image #2]  screenshot   please', 130, 'u-img'),
  ],
  { identity: id, source: 'src1', claimed: new Map(), now: 2000 },
 );
 assert.equal(frameRes.changed, true);
 assert.equal(frameRes.remaining.length, 0);

 // 6. Hyphenated custom tags remain untouched by stripEchoFraming.
 assert.equal(normalizeEchoText('<image-preview>a  b</image-preview> <pasted_content-foo>c</pasted_content-foo>'), '<image-preview>a b</image-preview> <pasted_content-foo>c</pasted_content-foo>');

 // 7. Merged rapid sends with collapsed substring back-map to strict residual preserving internal whitespace for subsequent strict matching.
 const claimedMerged = new Map();
 const mergedRes = reconcileChatReceipts(
  [
   mk({ id: 'm-first', text: 'rapid  alpha  one' }),
   mk({ id: 'm-second', text: "check 'A  B'" }),
   mk({ id: 'm-third', text: "check 'A B'" }),
  ],
  [row("rapid alpha one\ncheck 'A B'", 140, 'u-merged')],
  { identity: id, source: 'src1', claimed: claimedMerged, now: 2000 },
 );
 assert.equal(mergedRes.changed, true);
 assert.deepEqual(mergedRes.remaining.map((r) => r.id), ['m-second'], 'collapsed back-mapped residual still prefers strict match');

 // 8. NUL stitch guard blocks both 'aaaabbbb' and 'aaaa bbbb' across removed middle slice.
 const claimedMid = new Map();
 const midRows = [row('aaaa middle123 bbbb', 150, 'u-mid')];
 const midFirst = reconcileChatReceipts(
  [mk({ id: 'mid', text: 'middle123' }), mk({ id: 'stitch-tight', text: 'aaaabbbb' }), mk({ id: 'stitch-space', text: 'aaaa bbbb' })],
  midRows,
  { identity: id, source: 'src1', claimed: claimedMid, now: 2000 },
 );
 assert.equal(midFirst.changed, true);
 assert.deepEqual(midFirst.remaining.map((r) => r.id), ['stitch-tight', 'stitch-space']);
 assert.equal(claimedMid.get('150:u-mid'), 'aaaa\u0000bbbb');

 // 9. Short space-padded string ('a b c d e', 5 non-ws codepoints) cannot substring-match or prefix-match.
 const shortPadRes = reconcileChatReceipts(
  [mk({ id: 'pad-sub', text: 'a b c d e' })],
  [row('a b c d e extra words here', 160, 'u-pad')],
  { identity: id, source: 'src1', claimed: new Map(), now: 2000 },
 );
 assert.equal(shortPadRes.changed, false);
 assert.equal(shortPadRes.remaining.length, 1);

 const shortTruncRes = reconcileChatReceipts(
  [mk({ id: 'pad-trunc', text: 'a b c d e f g h i j' })],
  [{ ...row('a b c d e', 170, 'u-pad-trunc'), truncated: true }],
  { identity: id, source: 'src1', claimed: new Map(), now: 2000 },
 );
 assert.equal(shortTruncRes.changed, false);
 assert.equal(shortTruncRes.remaining.length, 1);

 // 10. Pass 2a strict prefix beats Pass 2b collapsed prefix on truncated records.
 const prefRes = reconcileChatReceipts(
  [
   mk({ id: 'pref-single', text: 'alpha beta gamma delta epsilon' }),
   mk({ id: 'pref-double', text: 'alpha  beta  gamma delta epsilon' }),
  ],
  [{ ...row('alpha  beta  gamma', 180, 'u-pref'), truncated: true }],
  { identity: id, source: 'src1', claimed: new Map(), now: 2000 },
 );
 assert.equal(prefRes.changed, true);
 assert.deepEqual(prefRes.remaining.map((r) => r.id), ['pref-single']);

 // 11. matchCollapsedPrefix preserves trailing whitespace before ellipsis so whitespace-distinct receipts never cross-match.
 assert.equal(chatEchoMatchSpan('请帮我打印字符串AB的内容', '请帮我打印字符串 …'), null);
 assert.equal(chatEchoMatchSpan('请帮我打印字符串AB的内容', '请帮我打印字符串\n…'), null);
 const wsPrefixHit = chatEchoMatchSpan('请帮我打印字符串\nXY 的内容', '请帮我打印字符串 …');
 assert.ok(wsPrefixHit && wsPrefixHit.kind === 'prefix', 'newline before XY collapses to single space matching trailing space before ellipsis');

 const wsPrefixSingle = reconcileChatReceipts(
  [mk({ id: 'ws-ab', text: '请帮我打印字符串AB的内容' })],
  [{ ...row('请帮我打印字符串 …', 190, 'u-ws-pref1'), truncated: true }],
  { identity: id, source: 'src1', claimed: new Map(), now: 2000 },
 );
 assert.equal(wsPrefixSingle.changed, false, 'trailing space before ellipsis must not clear non-space receipt');
 assert.deepEqual(wsPrefixSingle.remaining.map((r) => r.id), ['ws-ab']);

 const wsPrefixPair = reconcileChatReceipts(
  [
   mk({ id: 'ws-ab', text: '请帮我打印字符串AB的内容' }),
   mk({ id: 'ws-nl-xy', text: '请帮我打印字符串\nXY 的内容' }),
  ],
  [{ ...row('请帮我打印字符串 …', 195, 'u-ws-pref2'), truncated: true }],
  { identity: id, source: 'src1', claimed: new Map(), now: 2000 },
 );
 assert.equal(wsPrefixPair.changed, true);
 assert.deepEqual(wsPrefixPair.remaining.map((r) => r.id), ['ws-ab'], 'whitespace-separated receipt claims trailing-space truncated prefix');

 // 12. Pass 1c/1d sweep strict exact and full-residual collapsed exact after each substring cut (no tier-steal).
 const t1 = reconcileChatReceipts(
  [mk({ id: 'r1', text: 'A  B' }), mk({ id: 'r2', text: 'A B' }), mk({ id: 'r3', text: 'please run tests' })],
  [row('A B\nplease run tests', 200, 'u-t1')],
  { identity: id, source: 'src1', claimed: new Map(), now: 2000 },
 );
 assert.equal(t1.changed, true);
 assert.deepEqual(t1.remaining.map((r) => r.id), ['r1'], 'Pass 1c strict cut sweeps strict exact before Pass 1d collapsed exact');

 const t2 = reconcileChatReceipts(
  [mk({ id: 'r1', text: 'please  run  tests' }), mk({ id: 'r2', text: 'A  B' }), mk({ id: 'r3', text: 'A B' })],
  [row('please run tests\nA B', 210, 'u-t2')],
  { identity: id, source: 'src1', claimed: new Map(), now: 2000 },
 );
 assert.equal(t2.changed, true);
 assert.deepEqual(t2.remaining.map((r) => r.id), ['r2'], 'Pass 1d collapsed cut sweeps strict exact for <8cp residual before earlier collapsed-exact receipt');

 const claimedT3 = new Map();
 const t3 = reconcileChatReceipts(
  [mk({ id: 'r1', text: 'prefix1234' }), mk({ id: 'r2', text: 'alpha  beta  gamma' }), mk({ id: 'r3', text: 'alpha beta gamma delta' })],
  [row('prefix1234\nalpha beta  gamma delta', 220, 'u-t3')],
  { identity: id, source: 'src1', claimed: claimedT3, now: 2000 },
 );
 assert.equal(t3.changed, true);
 assert.deepEqual(t3.remaining.map((r) => r.id), ['r2'], 'post-Pass-1c collapsed-exact sweep beats Pass 1d collapsed-substring');
 assert.equal(claimedT3.get('220:u-t3'), '');

 const claimedT4 = new Map();
 const t4 = reconcileChatReceipts(
  [mk({ id: 'r1', text: 'prefix1234' }), mk({ id: 'r2', text: 'alpha beta gamma' }), mk({ id: 'r3', text: 'alpha beta gamma delta' })],
  [row('prefix1234\nalpha beta gamma delta', 230, 'u-t4')],
  { identity: id, source: 'src1', claimed: claimedT4, now: 2000 },
 );
 assert.equal(t4.changed, true);
 assert.deepEqual(t4.remaining.map((r) => r.id), ['r2'], 'intra-Pass-1c strict-exact sweep beats later strict-substring');
 assert.equal(claimedT4.get('230:u-t4'), '');

 const claimedT5 = new Map();
 const t5 = reconcileChatReceipts(
  [mk({ id: 'r1', text: 'prefix  1234' }), mk({ id: 'r2', text: 'alpha  beta  gamma' }), mk({ id: 'r3', text: 'alpha beta gamma delta' })],
  [row('prefix 1234\nalpha beta  gamma delta', 240, 'u-t5')],
  { identity: id, source: 'src1', claimed: claimedT5, now: 2000 },
 );
 assert.equal(t5.changed, true);
 assert.deepEqual(t5.remaining.map((r) => r.id), ['r2'], 'intra-Pass-1d >=8cp collapsed-exact sweep beats later collapsed-substring');
 assert.equal(claimedT5.get('240:u-t5'), '');
});
