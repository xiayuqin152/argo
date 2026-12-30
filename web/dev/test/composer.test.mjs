// node --test web/dev/test/  — composer rules of delivery-model.js:
// AG-02 drafts per terminal, AG-03 immediate writes while the Agent waits,
// AG-06 「插话」/「打断并发送」 availability.
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  WAITING_REFUSAL, sendNowBlocked, interjectActions, DRAFTS_MAX, DRAFT_BYTES, DRAFT_KEEP_MS, draftKey, loadDrafts, setDraft, sweepDrafts, composerKey,
  IMAGES_KEY, isImageType, withImages, imagesSummary, loadImages, setImages, needsQuestion, pasteImageHint, clearQuestion, answerTarget, replyText, withdrawFailure, composerPlaceholder,
} from '../../js/delivery-model.js';

function memoryStorage(init = {}) {
  const m = new Map(Object.entries(init));
  return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), raw: m };
}

test('AG-03: immediate sends are blocked only while the Agent waits on the user', () => {
  assert.equal(sendNowBlocked('waiting'), WAITING_REFUSAL);
  assert.equal(WAITING_REFUSAL, 'Agent 正在等你回答，请先回答或改为排队'); // loomd waitingRefusal
  for (const s of ['working', 'done', 'idle', 'error', undefined]) assert.equal(sendNowBlocked(s), '', s);
});

test('AG-06: 插话 and 打断并发送 show while working/waiting/error, enabled only while working', () => {
  const working = interjectActions('working', 'claude');
  assert.equal(working.show, true);
  assert.equal(working.now.disabled, false);
  assert.equal(working.interrupt.disabled, false);
  assert.match(working.interrupt.title, /Esc/);
  for (const s of ['waiting', 'error']) {
    const v = interjectActions(s, 'claude');
    assert.equal(v.show, true, s);
    assert.equal(v.now.disabled, true, s);
    assert.equal(v.interrupt.disabled, true, s);
  }
  assert.equal(interjectActions('waiting', 'claude').now.title, WAITING_REFUSAL);
  assert.match(interjectActions('error', 'claude').now.title, /出错/, 'an errored turn says why and where to send instead');
  for (const s of ['done', 'idle', undefined]) assert.equal(interjectActions(s, 'claude').show, false, String(s));
  // Only CLIs whose interrupt key was measured offer 打断并发送.
  assert.equal(interjectActions('working', 'codex').interrupt.disabled, false);
  const gemini = interjectActions('working', 'gemini');
  assert.equal(gemini.now.disabled, false);
  assert.equal(gemini.interrupt.disabled, true);
  assert.match(gemini.interrupt.title, /不支持/);
});

// AG-02 / FT83-01: closing never deletes; the draft (text, caret, the
// references already cut) is kept per Agent run in localStorage under the
// host's key, so a reload, a reconnect or an upgrade brings it back. Only
// a successful send or an emptied box removes it.
test('FT83-01: drafts persist per run and host, and empty removes them', () => {
  assert.equal(composerKey({ key: 'Escape' }), 'close');
  const st = memoryStorage();
  const key = draftKey('mac-1'), other = draftKey('dev box');
  assert.notEqual(key, other);
  assert.equal(draftKey(''), null);
  const d = loadDrafts(st, key);
  const refs = [{ label: 'a.go#L1-2', title: 'a.go', text: '```go\nfunc a() {}\n```' }];
  setDraft(d, st, key, 'run-1', { text: '这里为什么不用锁？', caret: 4, refs }, 1000);
  setDraft(d, st, key, 'run-2', { text: 'other', caret: 5, refs: [] }, 2000);
  assert.deepEqual(loadDrafts(st, key).get('run-1'), { at: 1000, text: '这里为什么不用锁？', caret: 4, refs });
  assert.equal(loadDrafts(st, other).size, 0, 'another host sees none');
  setDraft(d, st, key, 'run-1', { text: '', caret: 0, refs: [] }, 3000);
  assert.equal(loadDrafts(st, key).has('run-1'), false);
  setDraft(d, st, key, 'run-3', { text: '', caret: 0, refs }, 3000);
  assert.equal(loadDrafts(st, key).has('run-3'), true, 'references alone are a draft');
  const none = loadDrafts(st, null);
  setDraft(none, st, null, 'run-9', { text: 'x', caret: 1, refs: [] }, 1);
  assert.equal(none.get('run-9').text, 'x', 'no host: kept in memory only');
});

test('FT83-01: broken storage, the run cap, the 20 KB entry cap and full storage', () => {
  const key = draftKey('h');
  for (const raw of ['{oops', '[1,2]', JSON.stringify({ r: { text: 5 } })]) assert.equal(loadDrafts(memoryStorage({ [key]: raw }), key).size, 0, raw);
  const st = memoryStorage();
  const d = loadDrafts(st, key);
  for (let i = 0; i < DRAFTS_MAX + 5; i++) setDraft(d, st, key, 'r' + i, { text: 'x' + i, caret: 0, refs: [] }, i);
  const kept = loadDrafts(st, key);
  assert.equal(kept.size, DRAFTS_MAX);
  assert.equal(kept.has('r0'), false);
  // Over 20 KB: the references go first, then the entry is not stored.
  const big = [{ label: 'big', title: '', text: 'x'.repeat(DRAFT_BYTES) }];
  setDraft(d, st, key, 'big', { text: '问题', caret: 2, refs: big }, 1);
  assert.deepEqual(loadDrafts(st, key).get('big'), { at: 1, text: '问题', caret: 2, refs: [] });
  assert.equal(d.get('big').refs.length, 1, 'memory keeps them');
  setDraft(d, st, key, 'huge', { text: '长'.repeat(DRAFT_BYTES), caret: 0, refs: [] }, 1);
  assert.equal(loadDrafts(st, key).has('huge'), false);
  const full = { getItem: () => null, setItem: () => { throw new Error('QuotaExceeded'); } };
  const mem = loadDrafts(full, key);
  setDraft(mem, full, key, 'r', { text: 'kept in memory', caret: 0, refs: [] }, 1);
  assert.equal(mem.get('r').text, 'kept in memory');
});

test('FT83-01: drafts of an ended run go 7 days after it ended', () => {
  const key = draftKey('h'), st = memoryStorage();
  const d = loadDrafts(st, key);
  setDraft(d, st, key, 'live', { text: 'a', caret: 0, refs: [], ws: 'w1' }, 0);
  setDraft(d, st, key, 'ended', { text: 'b', caret: 0, refs: [], ws: 'w1' }, 0);
  setDraft(d, st, key, 'elsewhere', { text: 'd', caret: 0, refs: [], ws: 'w2' }, 0);
  const day = 24 * 3600e3;
  assert.equal(sweepDrafts(d, st, key, 'w1', new Set(['live']), 10 * day), true, 'first seen gone');
  assert.equal(loadDrafts(st, key).get('ended').gone, 10 * day);
  sweepDrafts(d, st, key, 'w1', new Set(['live']), 10 * day + DRAFT_KEEP_MS - 1);
  assert.equal(loadDrafts(st, key).has('ended'), true);
  sweepDrafts(d, st, key, 'w1', new Set(['live']), 10 * day + DRAFT_KEEP_MS);
  assert.deepEqual([...loadDrafts(st, key).keys()], ['live', 'elsewhere'], 'another workspace\'s runs are not judged');
  // A run seen again is no longer gone.
  setDraft(d, st, key, 'back', { text: 'c', caret: 0, refs: [], ws: 'w1' }, 0);
  sweepDrafts(d, st, key, 'w1', new Set(['live']), day);
  sweepDrafts(d, st, key, 'w1', new Set(['live', 'back']), 2 * day);
  assert.equal(loadDrafts(st, key).get('back').gone, undefined);
});

// ---------- AG-05: several code references in one message ----------
import { CodeContexts, MAX_CODE_CONTEXTS, joinCodeContexts, withCodeContext } from '../../js/code-context-model.js';

const scope = { ws: 'ws-a', context: 'root:/repo', terminal: 'term-a', run: 'run-a' };
const sel = (start, end, extra = {}) => ({ path: '/repo/a.js', version: 7, hasSelection: true, startLine: start, endLine: end, selectionEndLine: end, ...extra });

test('AG-05: ⌘L appends — an explicit reference displaced by the next selection is kept, in order', () => {
  const store = new CodeContexts();
  const a = store.stage(scope, sel(1, 3), true);
  assert.deepEqual(store.displaced, []);
  // Selecting the next piece (passive) displaces the explicit one: kept.
  const b = store.stage(scope, sel(10, 12));
  assert.deepEqual(store.displaced, [a]);
  const pa = store.pin(a);
  // ⌘L on the same selection is an update of the same reference, not a new one.
  const b2 = store.stage(scope, sel(10, 12), true);
  assert.deepEqual(store.displaced, []);
  assert.equal(b2.ref.startLine, 10);
  assert.notEqual(b2, b);
  // Clearing the selection (a click) keeps an explicit reference too.
  store.stage(scope, sel(0, 0, { hasSelection: false }));
  assert.deepEqual(store.displaced, [b2]);
  const pb = store.pin(b2);
  assert.deepEqual(store.pinned(scope).map((x) => x.key), [pa.key, pb.key]);
  assert.equal(store.get(scope), null);
  assert.equal(store.count(scope), 2);
});

test('AG-05: passive selections still only replace the live one; each pin is removable on its own', () => {
  const store = new CodeContexts();
  store.stage(scope, sel(1, 2));
  store.stage(scope, sel(3, 4));
  assert.deepEqual(store.displaced, [], 'a passive selection replacing a passive one keeps nothing');
  const a = store.stage(scope, sel(5, 6), true);
  store.stage(scope, sel(7, 8));
  const pa = store.pin(store.displaced[0]);
  const c = store.stage(scope, sel(9, 9), true);
  store.stage(scope, sel(11, 11));
  const pc = store.pin(store.displaced[0]);
  assert.equal(pa.ref.startLine, a.ref.startLine);
  assert.equal(pc.ref.startLine, c.ref.startLine);
  assert.equal(store.unpin(pa), true);
  assert.deepEqual(store.pinned(scope).map((x) => x.ref.startLine), [9]);
  assert.equal(store.unpin(pa), false);
  assert.equal(store.get(scope).ref.startLine, 11, 'removing a pin leaves the live reference');
  assert.equal(store.settle(pa, '@a.js#5-6'), false, 'a removed pin cannot be filled in later');
  assert.equal(store.settle(pc, '@a.js#9'), true);
  assert.equal(store.pinned(scope)[0].text, '@a.js#9');
});

test('AG-05: another Agent taking the editor keeps the first Agent\'s explicit reference', () => {
  const store = new CodeContexts();
  const a = store.stage(scope, sel(1, 3), true);
  const other = { ...scope, terminal: 'term-b', run: 'run-b' };
  store.stage(other, sel(20, 22));
  assert.deepEqual(store.displaced, [a]);
  const pa = store.pin(a);
  assert.deepEqual(store.pinned(scope), [pa]);
  assert.deepEqual(store.pinned(other), []);
});

test('AG-05: at most MAX_CODE_CONTEXTS references; invalidation drops pins with the live ones', () => {
  const store = new CodeContexts();
  for (let i = 0; i < MAX_CODE_CONTEXTS - 1; i++) {
    const e = store.stage(scope, sel(i * 10 + 1, i * 10 + 2), true);
    assert.ok(store.pin(e), 'pin ' + i);
  }
  const extra = store.stage(scope, sel(99, 99), true);
  assert.equal(store.pin(extra), null, 'the last slot stays for the live reference');
  assert.equal(store.count(scope), MAX_CODE_CONTEXTS);
  store.invalidate(scope.ws);
  assert.equal(store.count(scope), 0);
});

test('AG-05: references are sent one per line after the question, in order', () => {
  assert.equal(withCodeContext('问题', joinCodeContexts(['@a.js#1-3', null, '@b.js#10'])), '问题\n\n@a.js#1-3\n@b.js#10');
  assert.equal(withCodeContext('问题', joinCodeContexts([])), '问题');
});

test('AG-12: a pending reference moves to another Agent, live or as a pin, never lost or duplicated', () => {
  const other = { ...scope, terminal: 'term-b', run: 'run-b' };
  const store = new CodeContexts();
  const live = store.stage(scope, sel(1, 3));
  // The live one becomes the other Agent's live one when it has none …
  const m1 = store.move(live, other);
  assert.equal(store.get(scope), null);
  assert.equal(store.get(other), m1);
  assert.equal(m1.terminal, 'term-b');
  // … and a pin when that Agent already has a live reference.
  const live2 = store.stage(scope, sel(5, 6), false, { ws: 'ws-a', tabID: 'editor-2' }); // another editor tab
  const m2 = store.move(live2, other);
  assert.equal(m2.pinned, true);
  assert.deepEqual(store.pinned(other).map((x) => x.ref.startLine), [5]);
  // A quote keeps its text; moving to its own Agent does nothing.
  const q = store.addQuote(scope, { text: '引用全文', label: 'q' });
  assert.equal(store.move(q, scope), null);
  const mq = store.move(q, other);
  assert.equal(mq.text, '引用全文');
  assert.equal(store.isPinned(q), false);
  assert.equal(store.move(q, other), null, 'a moved-away entry cannot move again');
  // A full Agent takes nothing more.
  for (let i = 0; i < MAX_CODE_CONTEXTS; i++) store.addQuote(scope, { text: 'x' + i, label: 'x' });
  while (store.addQuote(other, { text: 'y', label: 'y' }));
  assert.equal(store.count(other), MAX_CODE_CONTEXTS);
  assert.equal(store.move(store.pinned(scope)[0], other), null);
});

// AG-22, measured: Claude Code 2.1.289 reads "@calc.py#12-14" itself (its
// request carries a Read of the file); Codex 0.163 sends the bare text to the
// model. So a selection goes with its code for every CLI but Claude.
import { contextReference, needsCodeText } from '../../js/code-context-model.js';
test('AG-22: selections carry their code for CLIs that do not read mentions', () => {
  const snap = { mode: 'selection', path: '/repo/calc.py', startLine: 12, endLine: 14, language: 'python' };
  const code = 'a = 1\nb = ```x```\n';
  assert.equal(needsCodeText('claude'), false);
  assert.equal(needsCodeText('codex'), true);
  assert.equal(contextReference(snap, '/repo', '', ''), '@calc.py#12-14');
  assert.equal(contextReference(snap, '/repo', '', code), '@calc.py#12-14\n````python\na = 1\nb = ```x```\n````');
  assert.equal(contextReference({ ...snap, mode: 'file' }, '/repo', '', code), '@calc.py', 'a whole file stays a mention');
  assert.equal(contextReference({ ...snap, dirty: true }, '/repo', '/up/calc.py', 'x'), '@calc.py#12-14（未保存快照：@/up/calc.py#12-14）\n```python\nx\n```');
});

// FT22-01: pasted or dropped images are chips; their paths go after the text
// in chip order, exactly as the old inline insert wrote them.
test('FT22-01: image chips append their text in order and survive a reload', () => {
  const shot = (id, text) => ({ id, text, name: 'image.png', w: 1440, h: 900, thumb: 'data:image/jpeg;base64,AA==' });
  const a = shot('i1', '/run/user/1/uploads/2026-11-06/3f9a/image.png');
  const b = shot('i2', '@"/run/user/1/uploads/2026-11-06/77c1/报错 页.png"');
  for (const [text, want] of [
    ['看下这两个报错', `看下这两个报错 ${a.text} ${b.text}`],
    ['第一行\n第二行\n\n', `第一行\n第二行 ${a.text} ${b.text}`],
    ['', `${a.text} ${b.text}`],
  ]) assert.equal(withImages(text, [a, b]), want);
  assert.equal(withImages('只有文字 ', []), '只有文字 ');
  assert.deepEqual([imagesSummary(0), imagesSummary(3)], ['', '附图 3 张']);
  for (const [type, ok] of [['image/png', true], ['image/jpeg', true], ['image/webp', true], ['image/svg+xml', false], ['application/pdf', false], ['', false]]) assert.equal(isImageType(type), ok, type);

  const storage = memoryStorage();
  const images = loadImages(storage);
  setImages(images, storage, 'term-1', [a, b]);
  setImages(images, storage, 'term-2', []);
  assert.deepEqual(loadImages(storage).get('term-1'), [a, b]);
  assert.equal(loadImages(storage).has('term-2'), false);
  const broken = memoryStorage({ [IMAGES_KEY]: JSON.stringify({ t: [{ id: 'x' }, a], u: 'nope' }) });
  assert.deepEqual([...loadImages(broken)], [['t', [a]]], 'entries without a path are dropped');
  assert.equal(loadImages(memoryStorage({ [IMAGES_KEY]: '{' })).size, 0);
});

// AG-17: references or images without a question are not submitted with
// Enter; AG-18: an image the paste path cannot take says so.
test('AG-17/18: a send needs a question; unsupported pasted images get a hint', () => {
  for (const [text, attached, want] of [['', 1, true], ['  \n', 2, true], ['为什么', 1, false], ['', 0, false]]) assert.equal(needsQuestion(text, attached), want, JSON.stringify([text, attached]));
  for (const [types, hasText, want] of [
    [['image/png'], false, ''],
    [['image/webp'], false, ''], // FT22-02: loomd takes WebP and GIF too
    [['image/tiff'], false, '只支持粘贴 PNG/JPEG/GIF/WebP 图片（剪贴板里是 TIFF）；其他格式可以拖进来作为文件'],
    [['image/gif', 'image/png'], false, ''],
    [['image/tiff'], true, ''], // the text goes in as before
    [['text/plain'], false, ''],
  ]) assert.equal(pasteImageHint(types, hasText), want, types.join());
});

// AG-16: the clear question names what will be withdrawn.
test('AG-16: clear asks with the counts', () => {
  assert.equal(clearQuestion({ items: [{}, {}], later: [] }), '撤回这 2 条排队消息？它们不会送达。');
  assert.equal(clearQuestion({ items: [{}], later: [{}, {}] }), '撤回这 3 条消息（其中 2 条定时）？它们不会送达。');
});

// FT75-01: 「插话」 is when "steer" for Claude (its own input queue takes a
// paste while it works, measured r6) and stays "now" for Codex (its native
// queue); ⌘⇧Enter / Ctrl+Shift+Enter is the key, Shift+Enter alone a newline.
test('FT75-01: 插话 is steer for Claude, now for Codex, on Mod+Shift+Enter', () => {
  assert.equal(interjectActions('working', 'claude').now.when, 'steer');
  assert.match(interjectActions('working', 'claude').now.title, /下一步/);
  assert.equal(interjectActions('working', 'codex').now.when, 'steer', 'FT94-01: Codex too');
  assert.equal(interjectActions('working', 'gemini').now.when, 'now');
  for (const [e, mac, want] of [
    [{ key: 'Enter', metaKey: true, shiftKey: true }, true, 'steer'],
    [{ key: 'Enter', ctrlKey: true, shiftKey: true }, false, 'steer'],
    [{ key: 'Enter', ctrlKey: true, shiftKey: true }, true, 'newline'],
    [{ key: 'Enter', shiftKey: true }, true, 'newline'],
    [{ key: 'Enter', metaKey: true }, true, 'queue'],
  ]) assert.equal(composerKey(e, { isMac: mac }), want, JSON.stringify(e));
});

// FT76-03: while the Agent waits on one plain single-choice question, the
// composer answers it through /reply; other dialogs are the terminal's.
test('FT76-03: which waiting questions the composer answers', () => {
  const q = (ask) => ({ state: 'waiting', ask: { kind: 'question', questionID: 'q1', text: '要不要顺便改测试？', options: ['要', '不要'], ...ask } });
  for (const [name, card, want] of [
    ['plain single choice', q({}), { mode: 'reply', text: '将作为对「要不要顺便改测试？」的回答' }],
    ['one question without options', q({ options: [] }), { mode: 'reply', text: '将作为对「要不要顺便改测试？」的回答' }],
    ['permission', q({ kind: 'permission' }), { mode: 'terminal', text: '这个问题请在终端里回答' }],
    ['multiSelect', q({ multi: true }), { mode: 'terminal', text: '这个问题请在终端里回答' }],
    ['previews', q({ preview: true }), { mode: 'terminal', text: '这个问题请在终端里回答' }],
    ['two questions', q({ questions: 2 }), { mode: 'terminal', text: '这个问题请在终端里回答' }],
    ['no question id', q({ questionID: '' }), { mode: 'terminal', text: '这个问题请在终端里回答' }],
    ['Codex async batch', q({ questions: 2, async: true }), { mode: 'reply', text: '将作为对「要不要顺便改测试？」的回答' }],
    ['Codex finished', q({ questions: 2, followUp: true }), { mode: 'reply', text: '本轮已结束，回复将作为新消息发送。' }],
    ['Codex async blocked', q({ async: true, terminalOnly: '已有审批' }), { mode: 'terminal', text: '已有审批' }],
    // BG1-21: whatever /reply would refuse (Codex approvals, queued dialogs) says why.
    ['terminal-only', q({ terminalOnly: '这个终端里有多个待处理的对话框，按键可能落到别的对话框上：请在终端里回答' }), { mode: 'terminal', text: '这个终端里有多个待处理的对话框，按键可能落到别的对话框上：请在终端里回答' }],
    ['working', { state: 'working', ask: q({}).ask }, null],
    ['waiting without an ask', { state: 'waiting' }, null],
  ]) assert.deepEqual(answerTarget(card), want, name);
  const long = q({ text: '长'.repeat(60) });
  assert.equal(answerTarget(long).text, `将作为对「${'长'.repeat(39)}…」的回答`);
  // An answer equal to an option (ignoring surrounding space) is that option.
  assert.equal(replyText('  要 \n', ['要', '不要']), '要');
  assert.equal(replyText('要，只改 handler 的测试', ['要', '不要']), '要，只改 handler 的测试');
});

// BG76-01: 「已送达」 only when loomd says so; anything else as it is.
test('BG76-01: a failed withdraw says what argo said', () => {
  for (const [e, want] of [
    [{ status: 404, body: { delivered: true }, message: '这条消息已经送达' }, { delivered: true, text: '已送达，无法撤回' }],
    [{ status: 404, body: {}, message: '这条排队消息不存在' }, { delivered: false, text: '撤回失败：这条排队消息不存在' }],
    [{ status: 409, body: {}, message: '定时消息文件是第 2 版…' }, { delivered: false, text: '撤回失败：定时消息文件是第 2 版…' }],
  ]) assert.deepEqual(withdrawFailure(e), want);
});

// FT94-01: while Claude or Codex works, the composer says where Enter goes.
test('FT94-01: the placeholder says Enter waits and Mod+Shift+Enter steers', () => {
  assert.equal(composerPlaceholder('working', 'codex', 'Codex', true), '发给 Codex：Enter 排到这一轮之后 · ⌘⇧Enter 现在插话');
  assert.equal(composerPlaceholder('working', 'claude', 'A', false), '发给 A：Enter 排到这一轮之后 · Ctrl+Shift+Enter 现在插话');
  for (const [state, engine] of [['done', 'codex'], ['waiting', 'codex'], ['working', 'gemini']]) {
    assert.equal(composerPlaceholder(state, engine, 'A', true), '发给 A：Enter 发送，Shift+Enter 换行，@ 补全文件，Esc 收起（草稿保留）', state + engine);
  }
});
