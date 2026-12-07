// node --test web/dev/test/  — delivery-model.js (docs/api.md v1.22 #6):
// the pure rules of the one delivery path into Agent terminals.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import {
  TEXT_MAX, DRAFT_BYTES, DRAFTS_MAX, draftKey, loadDrafts, setDraft, isImageType, cleanText, directPayload, editInput, resolveTarget, queueLabel, queueListKey, queuedMessage, sourceLabel, preview,
  sentPreview, queuedPosition, composerKey, atQuery, applyCompletion, laterChoices, parseLaterTime, laterText, queuedActions, completionList, sessionQuery, sessionItems, dropAtWord, sessionQuote, pastedOutNote, PASTED_OUT_SHOWN_MS, slashQuery, slashMatches, applySlash, slashOf, DISCUSS_PREFIX, discussKey, loadDiscuss, setDiscuss, DISCUSS_MAX, automationOrigin, textSize, sizeLabel, attachmentNote, plainPasteKey,
} from '../../js/delivery-model.js';

// FT59-05: the same cases as loomd's cleanQueueText (queue_test.go).
const cleanCases = JSON.parse(fs.readFileSync(new URL('../../../internal/server/testdata/clean-text.json', import.meta.url), 'utf8')).cases;
test('cleanText: ANSI sequences go whole, a \\r overwrite keeps the last state, other controls go (shared with Argo)', () => {
  assert.ok(cleanCases.length > 10);
  for (const [name, input, want] of cleanCases) assert.equal(cleanText(input), want, name);
  assert.equal(cleanText(null), '');
  assert.equal(cleanText(42), '');
  assert.equal(TEXT_MAX, 256 << 10);
});

test('directPayload: a plain terminal only gets a paste when it turned on mode 2004', () => {
  assert.equal(directPayload('@a.go '), '@a.go ');
  assert.equal(directPayload('@a.go ', { bracketedMode: true }), '\x1b[200~@a.go \x1b[201~');
  assert.equal(directPayload('hi', { submit: true }), 'hi\r');
  assert.equal(directPayload('hi', { bracketedMode: true, submit: true }), '\x1b[200~hi\x1b[201~\r');
});

// FT40-04: a command left on a shell's command line never carries an
// Enter; a newline or tab only goes in inside a bracketed paste.
test('editInput: never submits; multi-line text needs bracketed paste', () => {
  const cmd = "extcli gpcp sdp command execute --job-id 7 --command 'grep -n \"a b\" x.log'";
  assert.deepEqual(editInput(cmd), { data: cmd });
  assert.deepEqual(editInput(cmd + '\n'), { data: cmd }, 'a trailing newline is dropped');
  assert.deepEqual(editInput('a\r\nb\n', { bracketedMode: true }), { data: '\x1b[200~a\nb\x1b[201~' });
  assert.deepEqual(editInput('x\x1b[201~\ry', { bracketedMode: true }), { data: '\x1b[200~x\ny\x1b[201~' }, 'cannot end the paste early (FT59-05: the whole sequence goes), the CR stays a line break');
  for (const t of ['a\nb', 'a\tb', 'a\rb']) assert.match(editInput(t).error, /括号粘贴/, JSON.stringify(t));
  assert.ok(editInput(' \n ').error);
});

test('directPayload: agent terminals always get a bracketed paste (argo does it too)', () => {
  assert.equal(directPayload('go', { agent: true }), '\x1b[200~go\x1b[201~');
  assert.equal(directPayload('go', { agent: true, bracketedMode: true, submit: true }), '\x1b[200~go\x1b[201~\r');
  assert.equal(directPayload(' \x1b\r\n '), ''); // nothing visible left
  assert.equal(directPayload('a\x1b[201~b', { agent: true }), '\x1b[200~ab\x1b[201~');
});

test('resolveTarget: terminal, run, or the context pick; runs only through their terminal', () => {
  const terms = new Map([
    ['t1', {}],
    ['t2', { agent: { run: 'r2' } }],
  ]);
  const agents = new Map([['r2', { terminal: 't2' }]]);
  const env = { terms, agents, pick: () => ({ id: 't2' }) };
  assert.deepEqual(resolveTarget({ terminal: 't1' }, env), { terminal: 't1', run: null });
  assert.deepEqual(resolveTarget({ terminal: 't2' }, env), { terminal: 't2', run: 'r2' });
  assert.deepEqual(resolveTarget({ run: 'r2' }, env), { terminal: 't2', run: 'r2' });
  assert.deepEqual(resolveTarget({ ctx: 'c' }, env), { terminal: 't2', run: 'r2' });
  assert.match(resolveTarget({ terminal: 'gone' }, env).error, /不在当前工作区/);
  assert.match(resolveTarget({ run: 'gone' }, env).error, /不在当前工作区/);
  assert.match(resolveTarget({}, { ...env, pick: () => null }).error, /没有终端/);
  assert.match(resolveTarget(null, env).error, /缺少目标/);
});

test('queue badge and the queued toast', () => {
  assert.equal(queueLabel(0), '');
  assert.equal(queueLabel(3), '排队 3 条');
  // AG-14 / BG14-01: the hold is the reason; 「正在工作」 only while it works.
  const res = { queue: { state: 'waiting', items: [{}, {}], hold: 'Agent 在等你回答，回答后它继续工作，完成后再送达' } };
  assert.equal(queuedMessage(res, 'Claude Code'), 'Claude Code 现在不能写入，已排队，第 2 条（Agent 在等你回答，回答后它继续工作，完成后再送达）');
  assert.equal(queuedMessage({ queue: { items: [{}] } }, 'X'), 'X 正在工作，已排队，第 1 条');
  assert.equal(queuedMessage({}, 'X'), 'X 正在工作，已排队，第 0 条');
  // AG-13: queue rows name their source in the user's words.
  assert.deepEqual(['composer', 'reference', 'note', 'drop', 'paste', 'fork', 'automation', 'custom', ''].map(sourceLabel),
    ['输入框', '引用', '审阅评论', '拖入', '粘贴', '分叉', '自动化', 'custom', '']);
  // BG14-01: a CLI without hooks that is not at its input box is not working.
  const held = { queue: { state: 'done', items: [{}], hold: 'Gemini CLI 没停在空输入框上' } };
  assert.equal(queuedMessage(held, 'Gemini CLI'), 'Gemini CLI 现在不能写入，已排队，第 1 条（Gemini CLI 没停在空输入框上）');
  assert.equal(queuedMessage({ queue: { state: 'done', items: [{}] } }, 'Gemini CLI'), 'Gemini CLI 现在不能写入，已排队，第 1 条');
});

test('preview: one line, truncated', () => {
  assert.equal(preview('a\n\n b\tc  '), 'a b c');
  assert.equal(preview('x'.repeat(100), 10), 'xxxxxxxxx…');
  assert.equal(preview(null), '');
});

test('sentPreview: the first one or two lines of the last send', () => {
  assert.equal(sentPreview('第一行\n第二行\n第三行'), '第一行 / 第二行');
  assert.equal(sentPreview('\n  只有一行  \n\n'), '只有一行');
  assert.equal(sentPreview('a'.repeat(200), 20), 'a'.repeat(19) + '…');
  assert.equal(sentPreview(null), '');
});

test('queuedPosition: the 1-based place of the receipt in the queue', () => {
  const receipt = { item: { id: 'b' }, queue: { items: [{ id: 'a' }, { id: 'b' }, { id: 'c' }] } };
  assert.equal(queuedPosition(receipt), 2);
  assert.equal(queuedPosition({ item: { id: 'gone' }, queue: { items: [] } }), 0);
  assert.equal(queuedPosition({ queue: { items: [{ id: 'a' }] } }), 0);
  assert.equal(queuedPosition(null), 0);
});

test('composerKey: Enter sends, Shift/Alt+Enter is a newline, Mod+Enter queues, Esc closes, IME untouched', () => {
  const k = (key, mods = {}) => composerKey({ key, ...mods }, { isMac: false });
  assert.equal(k('Enter'), 'send');
  assert.equal(k('Enter', { shiftKey: true }), 'newline');
  assert.equal(k('Enter', { altKey: true }), 'newline');
  assert.equal(k('Enter', { ctrlKey: true }), 'queue');
  assert.equal(composerKey({ key: 'Enter', metaKey: true }, { isMac: true }), 'queue');
  assert.equal(k('Escape'), 'close');
  assert.equal(k('a'), null);
  assert.equal(composerKey({ key: 'Enter', isComposing: true }, {}), null);
  assert.equal(composerKey({ key: 'Enter', keyCode: 229 }, {}), null);
});

test('atQuery: the @token before the caret, only after whitespace or at the start', () => {
  assert.deepEqual(atQuery('@src/ma', 7), { start: 0, q: 'src/ma' });
  assert.deepEqual(atQuery('see @src/ma', 11), { start: 4, q: 'src/ma' });
  assert.deepEqual(atQuery('a@b', 3), null); // an email is not a token
  assert.deepEqual(atQuery('@a b', 4), null); // the token ended at the space
  assert.deepEqual(atQuery('plain', 5), null);
});

test('applyCompletion: @path, trailing slash for directories, quoted on whitespace', () => {
  assert.deepEqual(applyCompletion('see @ma', 4, 7, { path: 'src/main.go', dir: false }),
    { value: 'see @src/main.go ', caret: 17 });
  assert.deepEqual(applyCompletion('@sr', 0, 3, { path: 'src', dir: true }),
    { value: '@src/', caret: 5 });
  assert.deepEqual(applyCompletion('@a', 0, 2, { path: 'a b/c.go', dir: false }),
    { value: '@"a b/c.go" ', caret: 12 });
});

test('FT59-02 textSize: lines and the UTF-8 bytes argo counts after cleaning', () => {
  assert.deepEqual(textSize(''), { lines: 0, bytes: 0 });
  assert.deepEqual(textSize('a\r\nb\n'), { lines: 3, bytes: 4 }); // CRLF folds to LF, as loomd counts it
  assert.deepEqual(textSize('中😀\x1b'), { lines: 1, bytes: 7 }); // ESC dropped; 3 + 4 bytes
  // Exactly the server's limit is still one message; one byte more is not.
  assert.equal(textSize('x'.repeat(TEXT_MAX)).bytes > TEXT_MAX, false);
  assert.equal(textSize('中'.repeat((TEXT_MAX / 3 | 0) + 1)).bytes > TEXT_MAX, true);
});

test('FT59-02 sizeLabel: shown above 20 lines or 8 KiB only', () => {
  assert.equal(sizeLabel({ lines: 20, bytes: 8 << 10 }), '');
  assert.equal(sizeLabel({ lines: 21, bytes: 300 }), '21 行 · 300 B');
  assert.equal(sizeLabel({ lines: 4000, bytes: 409600 }), '4000 行 · 400 KiB');
  assert.equal(sizeLabel({ lines: 1, bytes: (8 << 10) + 1 }), '1 行 · 8 KiB');
});

test('FT59-02 attachmentNote: the uploaded path as a mention plus one line saying why', () => {
  assert.equal(attachmentNote('/run/u/2026/ab/message.txt', { lines: 4000, bytes: 409600 }),
    '@/run/u/2026/ab/message.txt\n（正文共 4000 行 · 400 KiB，超过单条消息 256 KiB 的上限，已存为附件；请先读这个文件）');
  assert.ok(attachmentNote('/tmp/a b [1]*.txt', { lines: 1, bytes: 1 }).startsWith('@"/tmp/a b [1]*.txt"\n'));
});

test('FT59-04 plainPasteKey: Mod+Shift+V only', () => {
  assert.equal(plainPasteKey({ key: 'V', code: 'KeyV', metaKey: true, shiftKey: true }, { isMac: true }), true);
  assert.equal(plainPasteKey({ key: 'v', code: 'KeyV', ctrlKey: true, shiftKey: true }, { isMac: false }), true);
  assert.equal(plainPasteKey({ key: 'v', code: 'KeyV', metaKey: true }, { isMac: true }), false);
  assert.equal(plainPasteKey({ key: 'V', code: 'KeyV', ctrlKey: true, shiftKey: true }, { isMac: true }), false);
});

// FT23-02: 「稍后发送」's choices, the typed time and the queue row's text.
test('later: fixed delays, the quota reset only when known, typed times roll to tomorrow', () => {
  const now = new Date(2026, 10, 6, 1, 0).getTime();
  const reset = new Date(2026, 10, 6, 4, 12).getTime();
  const [half, two, quota] = laterChoices(now, reset);
  assert.deepEqual([half.label, half.at - now, two.label, two.at - now], ['30 分钟后', 30 * 60e3, '2 小时后', 2 * 3600e3]);
  assert.deepEqual([quota.label, quota.at, quota.sub], ['额度重置后', reset + 60e3, '04:13']);
  const unknown = laterChoices(now, null)[2];
  assert.equal(unknown.at, null);
  assert.match(unknown.title, /重置时间未知/);
  for (const [text, want] of [
    ['07:00', new Date(2026, 10, 6, 7, 0)],
    [' 0:30 ', new Date(2026, 10, 7, 0, 30)], // already past today
    ['01:00', new Date(2026, 10, 7, 1, 0)], // exactly now is not the future
    ['７：０５', new Date(2026, 10, 6, 7, 5)], // full-width digits and colon from a Chinese IME
  ]) assert.equal(parseLaterTime(text, now)?.getTime(), want.getTime(), text);
  for (const bad of ['', '24:00', '7:60', '7点', '07:00:00']) assert.equal(parseLaterTime(bad, now), null, bad);
  assert.equal(laterText(new Date(2026, 10, 6, 4, 12).toISOString(), now), '04:12 发送');
  assert.equal(laterText(new Date(2026, 10, 7, 7, 0).toISOString(), now), '明天 07:00 发送');
});

// FT53-04: in Chinese text the @ follows a Han character or Chinese
// punctuation directly; after an ASCII letter or digit (a@b.com) it is not
// a file reference.
test('atQuery after Chinese text, not after ASCII', () => {
  for (const [text, want] of [
    ['帮我看下@foo', { start: 4, q: 'foo' }],
    ['对比一下。@internal/server', { start: 5, q: 'internal/server' }],
    ['（@a.go', { start: 1, q: 'a.go' }],
    ['写信给 a@b.com', null],
    ['v2@x', null],
    ['看 @y', { start: 2, q: 'y' }],
  ]) assert.deepEqual(atQuery(text, text.length), want, text);
});

test('queuedActions: a pasted message (BG129-01) sends only its Enter, is not editable, warns on withdraw', () => {
  assert.deepEqual(queuedActions({ id: 'a' }), { send: '立即发送', sendTitle: '不等 Agent 做完，现在就写进终端', editable: true, withdrawn: '已撤回' });
  const p = queuedActions({ id: 'b', pasted: { at: 'x' } });
  assert.equal(p.send, '发送（回车）');
  assert.equal(p.editable, false);
  assert.match(p.mark, /待确认/);
  assert.match(p.withdrawn, /输入框里还留着/);
});

test('completionList: the cut note of /api/complete (FT121-01) is apart from the entries', () => {
  assert.deepEqual(completionList([{ path: 'a.go', dir: false }, { path: '', note: '只列出了部分文件，输入更完整的路径' }]),
    { items: [{ path: 'a.go', dir: false }], cut: '只列出了部分文件，输入更完整的路径' });
  assert.deepEqual(completionList(null), { items: [], cut: '' });
});

test('pastedOutNote: a 待确认 message sent from the terminal (BG200-02) is noted for a while', () => {
  const at = '2026-11-06T01:00:00Z', t = Date.parse(at);
  assert.equal(pastedOutNote({ text: '再跑测试', at, edited: true }, t + 1000), '「再跑测试」已在终端里发出（发出前改过）');
  assert.equal(pastedOutNote({ text: '再跑测试', at }, t), '「再跑测试」已在终端里发出');
  assert.equal(pastedOutNote({ text: '再跑测试', at }, t + PASTED_OUT_SHOWN_MS + 1), '');
  assert.equal(pastedOutNote(null, t), '');
});

// FT118-01: "/" as the first character completes the CLI's built-in
// commands from loomd's table; a message that is one is noted as a command.
const SLASH = [
  { name: 'compact', desc: '压缩上下文' },
  { name: 'clear', aliases: ['reset', 'new'], desc: '清空上下文' },
  { name: 'model', desc: '选择模型', picker: true },
  { name: 'context', desc: '查看上下文占用' },
];
test('slashQuery: only a leading slash word, up to the caret', () => {
  assert.deepEqual(slashQuery('/co', 3), { start: 0, q: 'co' });
  assert.deepEqual(slashQuery('/', 1), { start: 0, q: '' });
  assert.equal(slashQuery('/compact now', 12), null); // past the command word
  assert.equal(slashQuery('看下 /co', 6), null);
  assert.equal(slashQuery('/tmp/a.log', 10), null); // a path, not a command
  assert.equal(slashQuery('x\n/co', 5), null);
});
test('slashMatches: names and aliases by prefix, table order', () => {
  assert.deepEqual(slashMatches(SLASH, 'c').map((c) => c.name), ['compact', 'clear', 'context']);
  assert.deepEqual(slashMatches(SLASH, 'ne').map((c) => [c.name, c.via]), [['clear', 'new']]);
  assert.deepEqual(slashMatches(SLASH, 'zz'), []);
  assert.deepEqual(slashMatches(null, 'c'), []);
});
test('applySlash: the command word replaced, a space after it', () => {
  assert.deepEqual(applySlash('/co', 3, { name: 'compact' }), { value: '/compact ', caret: 9 });
  assert.deepEqual(applySlash('/mo 后面', 3, { name: 'model' }), { value: '/model  后面', caret: 7 });
});
test('slashOf: a message that is a command, picker only without arguments', () => {
  assert.equal(slashOf(SLASH, '/compact').name, 'compact');
  assert.equal(slashOf(SLASH, ' /new ').name, 'clear');
  assert.equal(slashOf(SLASH, '/model').picker, true);
  assert.equal(slashOf(SLASH, '/model opus').picker, false);
  assert.equal(slashOf(SLASH, '/compacts'), null);
  assert.equal(slashOf(SLASH, '先 /compact'), null);
  assert.equal(slashOf(undefined, '/compact'), null);
});

// FT172-01: 「只讨论」 is remembered per Agent run, per host, until turned off.
test('discuss switch: per host key, set/unset, bounded, bad data is off', () => {
  const store = new Map();
  const storage = { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v) };
  const key = discussKey('mac-1');
  assert.equal(key, 'loom.discuss:mac-1');
  assert.equal(discussKey(''), null);
  const on = loadDiscuss(storage, key);
  setDiscuss(on, storage, key, 'run-a', true);
  setDiscuss(on, storage, key, 'run-b', true);
  setDiscuss(on, storage, key, 'run-a', false);
  assert.deepEqual([...loadDiscuss(storage, key)], ['run-b']);
  assert.deepEqual([...loadDiscuss(storage, discussKey('mac-2'))], []);
  for (let i = 0; i < DISCUSS_MAX + 5; i++) setDiscuss(on, storage, key, 'r' + i, true);
  const back = loadDiscuss(storage, key);
  assert.equal(back.size, DISCUSS_MAX);
  assert.equal(back.has('r' + (DISCUSS_MAX + 4)), true); // the oldest go first
  store.set(key, '{bad');
  assert.deepEqual([...loadDiscuss(storage, key)], []);
  store.set(key, JSON.stringify(['ok', 3, '']));
  assert.deepEqual([...loadDiscuss(storage, key)], ['ok']);
});

// FT126-04: an automation message names the switch and why; it links to
// the failure where Loom knows it, and offers to turn the switch off.
test('automationOrigin: label, why, where it came from', () => {
  const o = { switch: 'failureFeedback', label: '失败回传 2/3', why: '命令 go test（exit 1）', kind: 'command', ref: 'term:t-ab:12' };
  assert.deepEqual(automationOrigin({ source: 'automation', origin: o }), {
    text: 'Argo 自动化 · 失败回传 2/3', title: '命令 go test（exit 1）\n点击查看', jump: { kind: 'term', id: 't-ab', seq: 12 }, off: { failureFeedback: false }, offName: '失败自动回传' });
  assert.deepEqual(automationOrigin({ source: 'automation', origin: { ...o, kind: 'mr_check', ref: 'mr:ad/style!2207' } }).jump, { kind: 'mr', repo: 'ad/style', number: 2207 });
  assert.equal(automationOrigin({ source: 'automation', origin: { ...o, kind: 'scm', ref: '' } }).jump, null);
  // Review findings (FT126-03): the switch's message can turn it off, a click's has no switch.
  assert.deepEqual(automationOrigin({ source: 'automation', origin: { switch: 'reviewHandoff', label: '交叉审阅意见 第 1 轮', kind: 'review' } }).offName, '审阅意见自动交给 coder');
  assert.equal(automationOrigin({ source: 'automation', origin: { label: '交叉审阅意见 第 1 轮', kind: 'review' } }).off, null);
  assert.equal(automationOrigin({ source: 'automation', origin: { ...o, ref: '' } }).title, '命令 go test（exit 1）');
  assert.equal(automationOrigin({ source: 'automation', origin: { ...o, switch: 'other' } }).off, null); // not a switch it knows
  assert.equal(automationOrigin({ source: 'composer', origin: o }), null);
  assert.equal(automationOrigin({ source: 'automation' }), null);
});

test('FT177-01 @ sessions: workers folded behind one row, path queries files only, the @word leaves, the chip folds the block', () => {
  const a = { id: 'a', title: '定 PPE 参数' }, b = { id: 'b', title: 'x' }, w1 = { id: 'w1', worker: true }, w2 = { id: 'w2', worker: true };
  for (const [list, open, want] of [
    [[a, w1, b, w2], false, [{ session: a }, { session: b }, { fold: 2, open: false }]],
    [[a, w1, b, w2], true, [{ session: a }, { session: b }, { fold: 2, open: true }, { session: w1 }, { session: w2 }]],
    [[a], false, [{ session: a }]],
    [null, false, []],
  ]) assert.deepEqual(sessionItems(list, open), want);
  for (const [q, want] of [['', true], ['PPE', true], ['src/', false], ['/tmp', false]]) assert.equal(sessionQuery(q), want, q);
  for (const [value, start, caret, want] of [
    ['看 @PPE 再说', 2, 6, { value: '看 再说', caret: 2 }],
    ['@PPE', 0, 4, { value: '', caret: 0 }],
    ['看@PPE 的', 1, 5, { value: '看 的', caret: 1 }], // no space before: the one after stays
  ]) assert.deepEqual(dropAtWord(value, start, caret), want);
  const text = '参考会话：定 PPE 参数（Codex · 2026-11-06 09:30）· 记录 /r.jsonl · 只读，以工作区现状为准\n改过的文件：无';
  assert.deepEqual(sessionQuote({ title: '定 PPE 参数', text }), { kind: 'session', label: '会话 定 PPE 参数', title: text, text });
  assert.equal(sessionQuote({ title: '很'.repeat(30), text }).label, '会话 ' + '很'.repeat(23) + '…');
});

test('UX-19 queueListKey ignores header-only fields and detects semantic list/identity/moved changes', () => {
  const base = { run: 'r1', ws: 'w1', identity: { run: 'r1', session: 's1' }, items: [{ id: 'a', text: 'hi' }], later: [], state: 'working', hold: '5 秒后', notice: '', ended: false, pastedOut: null };
  assert.equal(queueListKey(base), queueListKey({ ...base, state: 'waiting', hold: '4 秒后', notice: 'n', ended: true, pastedOut: { text: 'x', at: 't' } }));
  assert.notEqual(queueListKey(base), queueListKey({ ...base, items: [{ id: 'a', text: 'edited' }] }));
  assert.notEqual(queueListKey(base), queueListKey({ ...base, identity: { run: 'r1', session: 's2' } }));
  assert.notEqual(queueListKey({ ...base, items: [], moved: { count: 1 } }), queueListKey({ ...base, items: [], moved: null }));
});

test('UX-21 DISCUSS_PREFIX matches handoff.DiscussPrefix', () => {
  assert.equal(DISCUSS_PREFIX, '只读调查，不修改文件。只回答，不执行修改或会改变外部状态的命令。');
});

test('r10-web-dlv-04: textSize matches TextEncoder across ASCII/CJK/emoji/lone surrogates and 50-draft cache invalidates on external storage writes', () => {
  const enc = new TextEncoder();
  for (const sample of ['plain ascii\nline 2', '中文内容\n😀🎉\nend', 'lone high \uD800 and low \uDC00', '']) {
    const got = textSize(sample);
    assert.equal(got.bytes, enc.encode(cleanText(sample)).length, sample);
  }
  const backing = new Map();
  let parseCount = 0;
  const storage = {
    getItem: (k) => (backing.has(k) ? backing.get(k) : null),
    setItem: (k, v) => { backing.set(k, String(v)); },
  };
  const key = draftKey('host-cache-test');
  const map = new Map();
  for (let i = 0; i < DRAFTS_MAX; i++) {
    setDraft(map, storage, key, `run-${i}`, { text: `draft-${i}-${'x'.repeat(200)}`, caret: i, refs: [] }, 1000 + i);
  }
  const origParse = JSON.parse;
  JSON.parse = (...args) => { parseCount++; return origParse(...args); };
  try {
    // Cached loadDrafts hits memory without JSON.parse when raw string is unchanged.
    const loaded1 = loadDrafts(storage, key);
    const loaded2 = loadDrafts(storage, key);
    assert.equal(parseCount, 0, 'cached loadDrafts avoids JSON.parse on unchanged storage');
    assert.equal(loaded1.size, DRAFTS_MAX);
    assert.equal(loaded2.get('run-0').text.startsWith('draft-0-'), true);
    // External write (e.g., another tab) changes raw string -> cache misses and parses new state.
    backing.set(key, JSON.stringify({ ext: { at: 9999, text: 'from other tab', caret: 4, refs: [] } }));
    const loaded3 = loadDrafts(storage, key);
    assert.equal(parseCount, 1);
    assert.equal(loaded3.get('ext')?.text, 'from other tab');
  } finally {
    JSON.parse = origParse;
  }
  // 20 KiB cap still enforced on mutated entry.
  const capMap = new Map();
  setDraft(capMap, storage, key, 'huge', { text: 'a'.repeat(DRAFT_BYTES + 100), caret: 0, refs: [] }, 5000);
  assert.equal(loadDrafts(storage, key).get('huge'), undefined);
});

test('BUG-5: non-image composer drop and screenshotToAgent survive concurrent send incrementing owner.generation', async () => {
  const deliverySrc = fs.readFileSync(new URL('../../js/delivery.js', import.meta.url), 'utf8');
  const deferred = () => { let resolve; const promise = new Promise((r) => { resolve = r; }); return { promise, resolve }; };

  // 1) Non-image drop (.log) while a send increments owner.generation mid-upload:
  // must still stage @path into the next draft and clear '正在上传文件…'.
  const dropStart = deliverySrc.indexOf("  el.addEventListener('drop', async (e) => {");
  const dropEnd = deliverySrc.indexOf('  function hideList()', dropStart);
  assert.ok(dropStart > 0 && dropEnd > dropStart);
  const uploadDeferred = deferred();
  const staged = [];
  const owner = { id: 't1', hostID: 'h1', generation: 1, pending: 0 };
  const ownerMap = new Map([['t1', owner]]);
  const notice = { textContent: '', dataset: { kind: '' } };
  const focused = [];
  const composerObj = { el: {}, notice, ta: { focus: () => focused.push(true) } };
  const composerMap = new Map([['t1', composerObj]]);
  let dropHandler = null;
  const dropCtx = vm.createContext({
    FormData: class { append() {} },
    el: {
      classList: { remove() {} },
      addEventListener(type, fn) { if (type === 'drop') dropHandler = fn; },
    },
    dropWanted: () => true,
    id: 't1', hostID: 'h1', run: 'run-1', p: { ws: 'w1', info: { cwd: '/repo' } },
    M: { draftKey, isImageType },
    hostIdentity: () => 'h1',
    owner,
    imageOwners: { bound: () => ownerMap },
    currentImageOwner: (o, gen) => ownerMap.get(o.id) === o && o.generation === gen,
    composers: { bound: () => composerMap },
    hasFiles: () => true,
    checkFiles: () => '',
    notice,
    hostApi: { upload: () => uploadDeferred.promise },
    dropText: (paths) => paths.map((p) => '@' + p).join(' '),
    stageDropText: (_dropOwner, text) => { staged.push(text); return composerObj; },
    activeHostID: () => 'h1',
    document: { contains: () => true },
    toast: () => {},
    toastError: () => {},
    showError: () => {},
  });
  vm.runInContext(deliverySrc.slice(dropStart, dropEnd), dropCtx);
  const dropping = dropHandler({
    dataTransfer: { types: ['Files'], files: [{ name: 'build.log', type: 'text/plain', size: 120 }] },
    preventDefault() {}, stopPropagation() {},
  });
  assert.equal(notice.textContent, '正在上传文件…');
  // Simulate concurrent send() incrementing owner.generation while upload is in flight!
  owner.generation++;
  uploadDeferred.resolve([{ path: '/repo/build.log' }]);
  await dropping;
  assert.deepEqual(staged, ['@/repo/build.log'], 'non-image @path is staged into next draft despite generation bump');
  assert.notEqual(notice.textContent, '正在上传文件…', 'uploading notice does not get stuck');
  assert.match(notice.textContent, /已加入/);

  // 2) screenshotToAgent while a send increments owner.generation during screenCapture():
  // must attach screenshot with fresh generation instead of warning that Agent ended.
  const shotStart = deliverySrc.indexOf('export async function screenshotToAgent(');
  const shotEnd = deliverySrc.indexOf("register('agentScreenshot'", shotStart);
  assert.ok(shotStart > 0 && shotEnd > shotStart);
  const capDeferred = deferred();
  const uploadedShots = [], toasts = [];
  const shotOwner = { id: 't1', hostID: 'h1', generation: 3, pending: 0 };
  const shotOwners = new Map([['t1', shotOwner]]);
  const shotCtx = vm.createContext({
    SHELL_CAP: { screenCapture: 'sc' },
    shellHas: () => true,
    shellUpgradeToast: () => '',
    SCREEN_DENIED_TEXT: 'denied',
    activeHostID: () => 'h1',
    imageOwner: () => shotOwner,
    imageOwners: { bound: () => shotOwners },
    paneOf: () => ({ agent: { run: 'run-1' }, info: { alive: true } }),
    screenCapture: () => capDeferred.promise,
    clipboardImageFile: (png, name) => ({ png, name, type: 'image/png' }),
    toggleComposer: () => true,
    uploadImages: async (o, files, _warn, gen) => { uploadedShots.push({ o, files, gen }); },
    toast: (msg, kind) => { toasts.push({ msg, kind }); },
  });
  const screenshotToAgent = vm.runInContext(deliverySrc.slice(shotStart, shotEnd).replace('export ', '') + '\nscreenshotToAgent;', shotCtx);
  const capturing = screenshotToAgent('t1');
  // Concurrent send() while framing the screenshot bumps owner.generation!
  shotOwner.generation++;
  capDeferred.resolve({ png: 'fake-png-bytes' });
  await capturing;
  assert.deepEqual(toasts, [], 'must not emit false Agent-ended toast');
  assert.equal(uploadedShots.length, 1, 'screenshot uploads cleanly');
  assert.equal(uploadedShots[0].gen, 4, 'captures latest generation right before uploadImages');
});

test('delivery-background-send-zombie-refs: background send strips consumed pins once (retry-idempotent) and background stageDropText leaves active draftBox intact', async () => {
  const deliverySrc = fs.readFileSync(new URL('../../js/delivery.js', import.meta.url), 'utf8');
  const draftSlice = deliverySrc.slice(
    deliverySrc.indexOf('let draftBox ='),
    deliverySrc.indexOf("window.addEventListener('pagehide'"),
  ).replace(/^export /gm, '');
  const performStart = deliverySrc.indexOf('  async function perform(a) {');
  const performSlice = deliverySrc.slice(
    performStart,
    deliverySrc.indexOf('\n  // FT59-02:', performStart),
  );
  assert.ok(draftSlice.length > 0 && performSlice.length > 0);

  const backing = new Map();
  const localStore = {
    getItem: (k) => (backing.has(k) ? backing.get(k) : null),
    setItem: (k, v) => { backing.set(k, String(v)); },
  };
  let activeHost = 'host-a';
  const app = { wsId: 'ws-a', terms: new Map() };
  const hostPanes = new Map([
    ['host-a:t1', { id: 't1', hostID: 'host-a', ws: 'ws-a', agent: { run: 'run-1' }, info: { cwd: '/repo-a' } }],
    ['host-b:t1', { id: 't1', hostID: 'host-b', ws: 'ws-b', agent: { run: 'run-1' }, info: { cwd: '/repo-b' } }],
  ]);
  const composerMaps = new Map([['host-a', new Map()], ['host-b', new Map()]]);
  const composers = {
    get: (id) => composerMaps.get(activeHost)?.get(id),
    bound: (h) => composerMaps.get(h),
  };
  const cutRefCalls = [];
  let hostARefs = [];
  let hostBRefs = [{ label: 'B.js', title: '', text: 'host-b secret ref' }];
  const pinnedCodeContexts = (id) => (activeHost === 'host-a' ? hostARefs : hostBRefs);
  const markCalls = [];
  const ctx = vm.createContext({
    window: { addEventListener() {} },
    localStore,
    M: { draftKey, loadDrafts, setDraft, isDeliveryUnknown: () => false, UNKNOWN_DELIVERY_MESSAGE: '未知', nativeLabel: () => '', laterText: () => '' },
    app,
    composers,
    activeHostID: () => activeHost,
    hostIdentity: () => activeHost,
    paneOf: (id, h = activeHost) => hostPanes.get(`${h}:${id}`) || null,
    pinnedCodeContexts: (id) => { cutRefCalls.push({ host: activeHost, id }); return pinnedCodeContexts(id); },
    codeContextLabel: (pin) => pin.label || 'ref',
    markDraft: (id) => markCalls.push({ host: activeHost, id }),
    bus: { emit() {} },
    JSON, Map, Array, Math, String, Number, Set, Error,
  });
  vm.runInContext(
    draftSlice + '\nglobalThis.api = { draftsNow, saveDraft, settleOwnedDraft, stageDropText, dropConsumedRefs, getDraftBox: () => draftBox };',
    ctx,
  );

  const keyA = draftKey('host-a');
  const keyB = draftKey('host-b');
  const ownerA = { terminal: 't1', hostID: 'host-a', run: 'run-1', ws: 'ws-a', key: keyA };

  // Seed active host-b draftBox so we can prove host-a background operations never clobber it.
  activeHost = 'host-b';
  app.wsId = 'ws-b';
  const boxB = ctx.api.draftsNow(keyB);
  setDraft(boxB.map, localStore, keyB, 'run-1', { text: 'host-b live draft', caret: 5, refs: hostBRefs, ws: 'ws-b' });

  // 1. Background workspace/host send strips consumed pin and deletes empty draft (zero zombie refs).
  setDraft(loadDrafts(localStore, keyA), localStore, keyA, 'run-1', {
    text: 'sent text',
    caret: 9,
    refs: [{ label: 'a.js', title: '', text: 'code A' }],
    ws: 'ws-a',
  });
  ctx.api.settleOwnedDraft(ownerA, 'sent text', false, [{ text: 'code A' }]);
  assert.equal(loadDrafts(localStore, keyA).get('run-1'), undefined, 'empty draft deleted after stripping consumed ref');

  // 2. Background send when user typed new text keeps new text WITHOUT zombie ref.
  setDraft(loadDrafts(localStore, keyA), localStore, keyA, 'run-1', {
    text: 'new follow-up text',
    caret: 18,
    refs: [{ label: 'a.js', title: '', text: 'code A' }],
    ws: 'ws-a',
  });
  ctx.api.settleOwnedDraft(ownerA, 'sent text', false, [{ text: 'code A' }]);
  const keptText = loadDrafts(localStore, keyA).get('run-1');
  assert.equal(keptText?.text, 'new follow-up text');
  assert.deepEqual([...(keptText?.refs || [])], [], 'consumed ref stripped while keeping newer text');

  // 3. Background send preserves newly added pins (including duplicate-text multiset subtraction).
  setDraft(loadDrafts(localStore, keyA), localStore, keyA, 'run-1', {
    text: 'draft with pins',
    caret: 15,
    refs: [
      { label: 'a1.js', title: '', text: 'code A' },
      { label: 'a2.js', title: '', text: 'code A' },
      { label: 'b.js', title: '', text: 'code B' },
    ],
    ws: 'ws-a',
  });
  ctx.api.settleOwnedDraft(ownerA, 'sent text', false, [{ text: 'code A' }]);
  const keptPins = loadDrafts(localStore, keyA).get('run-1');
  assert.deepEqual(Array.from(keptPins?.refs || [], (r) => r.label), ['a2.js', 'b.js'], 'removes exactly one matching saved ref per consumed pin');

  // 4. Retry idempotence in perform(a): a.pinsSettled ensures retrying partial multi-send never strips a newly added identical pin.
  let deliverMode = 'partial';
  const ta = { value: '', selectionStart: 0, selectionEnd: 0, setSelectionRange() {} };
  const perfCtx = vm.createContext({
    showLast() {},
    writesPaused: () => false,
    currentSendOwner: () => true,
    app,
    id: 't1', hostID: 'host-a', run: 'run-1', ws: 'ws-a',
    paneOf: (id, h = activeHost) => hostPanes.get(`${h}:${id}`) || null,
    deliverEach: async (done, targets, fn) => {
      const res = [];
      for (const t of targets) {
        if (done.has(t.key)) { res.push({ ...t, r: done.get(t.key) }); continue; }
        const r = await fn(t);
        if (r.ok) done.set(t.key, r);
        res.push({ ...t, r });
      }
      return res;
    },
    deliver: async (req) => {
      if (req.run === 'run-1') return { ok: true, delivered: true, run: 'run-1' };
      return deliverMode === 'partial' ? { ok: false, notSent: true, error: 'busy' } : { ok: true, delivered: true, run: 'run-2' };
    },
    LINK_WAIT_MS: 0,
    finishCodeContext() {},
    finishPins() {},
    addons: [],
    settleOwnedDraft: ctx.api.settleOwnedDraft,
    draftOwner: ownerA,
    ta, drops: [], hideList() {}, hideRich() {},
    saveImages() {}, imagesOf: () => [],
    sendSummary: () => ({ kind: 'delivered', state: 'ok' }),
    agentName: (x) => x,
    M: { isDeliveryUnknown: () => false, UNKNOWN_DELIVERY_MESSAGE: '未知', nativeLabel: () => '', laterText: () => '' },
    errorLine: (e) => e.message,
  });
  const perform = vm.runInContext(performSlice + '\nperform;', perfCtx);
  setDraft(loadDrafts(localStore, keyA), localStore, keyA, 'run-1', {
    text: 'multi msg', caret: 9, refs: [{ label: 'a.js', title: '', text: 'dup pin' }], ws: 'ws-a',
  });
  const attempt = {
    id: 'att-retry', at: 1, draft: 'multi msg', textFor: () => 'multi msg', submit: true, when: 'auto',
    notBefore: null, readonly: false, prepared: null, pins: [{ text: 'dup pin' }], images: [],
    targets: [{ key: 'run-1', terminal: 't1', run: 'run-1' }, { key: 'run-2', run: 'run-2' }],
    done: new Map(),
  };
  await perform(attempt);
  assert.equal(attempt.pinsSettled, true);
  assert.equal(loadDrafts(localStore, keyA).get('run-1'), undefined);
  // User adds a NEW pin with identical text before retrying target 2 while still on host-b!
  setDraft(loadDrafts(localStore, keyA), localStore, keyA, 'run-1', {
    text: 'later draft', caret: 11, refs: [{ label: 'new.js', title: '', text: 'dup pin' }], ws: 'ws-a',
  });
  deliverMode = 'all';
  await perform(attempt);
  assert.deepEqual(Array.from(loadDrafts(localStore, keyA).get('run-1')?.refs || [], (r) => r.label), ['new.js'], 'retry does not strip newly added pin');

  // 5. Background-host stageDropText does NOT clobber active host-b draftBox and does NOT read host-b cutReferences.
  const hostACompTa = { value: 'hello', selectionStart: 5, selectionEnd: 5, setSelectionRange(s, e) { this.selectionStart = s; this.selectionEnd = e; } };
  let cancelCalls = 0;
  composerMaps.get('host-a').set('t1', {
    run: 'run-1', ws: 'ws-a', draftOwner: ownerA, ta: hostACompTa,
    insertText(ins) { hostACompTa.value += ' ' + ins; hostACompTa.selectionStart = hostACompTa.selectionEnd = hostACompTa.value.length; },
    keepDraft: { cancel() { cancelCalls++; } },
  });
  setDraft(loadDrafts(localStore, keyA), localStore, keyA, 'run-1', {
    text: 'hello', caret: 5, refs: [{ label: 'kept-a.js', title: '', text: 'host-a ref' }], ws: 'ws-a',
  });
  cutRefCalls.length = 0;
  markCalls.length = 0;
  ctx.api.stageDropText(ownerA, '@/tmp/file.txt');
  assert.equal(ctx.api.getDraftBox(), boxB, 'background stageDropText never replaces focused host draftBox');
  assert.equal(boxB.map.get('run-1')?.text, 'host-b live draft');
  assert.equal(cutRefCalls.length, 0, 'background stageDropText never reads focused host cutReferences');
  assert.equal(markCalls.length, 0);
  assert.equal(cancelCalls, 1, 'stageDropText cancels debounced keepDraft after insertText');
  const savedA = loadDrafts(localStore, keyA).get('run-1');
  assert.equal(savedA?.text, 'hello @/tmp/file.txt');
  assert.deepEqual(JSON.parse(JSON.stringify(savedA?.refs || [])), [{ label: 'kept-a.js', title: '', text: 'host-a ref' }]);
});

test('composer-min-height-poisoning: delivery composer measures minHeight from empty clientHeight so wrapped single-line drafts shrink on backspace', () => {
  const deliverySrc = fs.readFileSync(new URL('../../js/delivery.js', import.meta.url), 'utf8');
  const growSlice = deliverySrc.slice(
    deliverySrc.indexOf('  let lastHeight = 0, minHeight = 0'),
    deliverySrc.indexOf('  function showSize('),
  );
  assert.ok(growSlice.length > 0);

  let heightVal = '';
  let clientH = 32;
  let scrollH = 140;
  const heightWrites = [];
  const ta = {
    value: '',
    isConnected: true,
    get clientHeight() { return clientH; },
    get scrollHeight() { return scrollH; },
    style: {
      get height() { return heightVal; },
      set height(v) {
        heightVal = v;
        heightWrites.push(v);
        if (v === '' || v === 'auto') clientH = 32;
        else if (v.endsWith('px')) clientH = parseFloat(v);
      },
    },
  };
  const ctx = vm.createContext({
    ta,
    bus: { emit() {} },
    debounce: (fn) => { const d = (...a) => fn(...a); d.cancel = () => {}; return d; },
    showSize() {},
    Number, Math, Set,
  });
  const { grow } = vm.runInContext(growSlice + '\n({ grow });', ctx);

  // 1. Restored wrapped single-line draft (scrollHeight=140, newlines=0) must NOT poison minHeight.
  ta.value = 'w'.repeat(160);
  grow();
  assert.equal(ta.style.height, '140px');
  // Deleting text down to a single line shrinks back to 32px!
  ta.value = 'short';
  scrollH = 32;
  grow({ inputType: 'deleteContentBackward' });
  assert.equal(ta.style.height, '32px', 'wrapped single-line draft shrinks back to 1-line height');

  // 2. Empty textarea with wrapped placeholder (scrollHeight=84, clientHeight=32) records minHeight=32 (NOT 84).
  ta.value = '';
  scrollH = 84;
  grow();
  assert.equal(ta.style.height, '');

  // 3. Wrapped single-line text still shrinks after empty measurement, while 1-line text uses fast path.
  ta.value = 'w'.repeat(160);
  scrollH = 140;
  grow();
  assert.equal(ta.style.height, '140px');
  ta.value = 'ok';
  scrollH = 32;
  grow({ inputType: 'deleteContentBackward' });
  assert.equal(ta.style.height, '32px', 'wrapped placeholder did not poison minHeight');

  heightWrites.length = 0;
  ta.value = 'o';
  scrollH = 32;
  grow({ inputType: 'deleteContentBackward' });
  assert.equal(heightWrites.includes('auto'), false, '1-line fast path skips height=auto reflow once minHeight is measured');
});
