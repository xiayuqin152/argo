import test from 'node:test';
import assert from 'node:assert/strict';
import { messageQuote, QUOTE_MAX } from '../../js/quote-model.js';

test('message quotes identify the actual speaker and fragment or full message', () => {
  for (const [speaker, source] of [['你', '你的聊天消息'], ['Claude', 'Claude 的聊天消息'], ['Codex', 'Codex 的聊天消息']]) {
    for (const selected of [false, true]) {
      const q = messageQuote('**old message**', { speaker, selected }).quote;
      assert.equal(q.kind, 'message');
      assert.ok(q.text.startsWith(`以下引用自${source}（${selected ? '选中片段' : '全文'}）：\n`));
      assert.ok(q.text.includes('**old message**'));
      assert.ok(!q.text.includes('最后回答'));
    }
  }
});

test('message quotes clean controls, redact credentials and fence multiline code safely', () => {
  const secret = 'SyntheticAa1234567890Zz0987654321';
  const q = messageQuote(`\x1b[31m  before\x1b[0m\r\n  \`\`\`\`\`js\r\n    line\r\n  \`\`\`\`\`\r\n  Authorization: Bearer ${secret}\x00`, { speaker: 'Claude' }).quote;
  assert.ok(q.text.includes('\n``````text\nbefore\n`````js\n  line\n`````\n'));
  assert.ok(q.text.endsWith('\n``````'));
  assert.ok(!JSON.stringify(q).includes(secret));
  assert.ok(q.text.includes('***'));
  assert.ok(!/[\x00\x1b\r]/.test(q.text));
});

test('message quotes bound UTF8 payload and long-line previews independently', () => {
  assert.ok(messageQuote('x'.repeat(QUOTE_MAX)).quote);
  assert.match(messageQuote('中'.repeat(Math.ceil(QUOTE_MAX / 3))).error, /64 KiB/);
  assert.match(messageQuote(' \n ').error, /正文/);
  const text = '中文'.repeat(2048), q = messageQuote(text).quote;
  assert.ok(q.title.length < 1100);
  assert.ok(q.title.includes('预览截短，发送全文'));
  assert.ok(q.text.includes(text));
});

import { messageSelection, bindMessageQuote, quoteDraftFits } from '../../js/agent-chat-quote.js';
import { DRAFT_BYTES, loadDrafts, setDraft, draftKey, cleanText } from '../../js/delivery-model.js';
const memoryStore = () => { const values = new Map(); return { getItem: k => values.get(k) || null, setItem: (k, v) => values.set(k, v) }; };

test('quote draft budget matches complete stored UTF8 entries at the exact byte boundary', () => {
  const now = 1794550000000, storage = memoryStore(), key = draftKey('private:chat');
  const quote = messageQuote('中'.repeat(4096)).quote;
  const draft = { text: '', caret: 0, refs: [quote], ws: '工作区' };
  const overhead = Buffer.byteLength(JSON.stringify({ at: now, ...draft }));
  draft.text = 'x'.repeat(DRAFT_BYTES - overhead);
  assert.equal(quoteDraftFits(draft, now), true);
  setDraft(new Map(), storage, key, 'one', draft, now);
  const restored = loadDrafts(storage, key).get('one');
  assert.deepEqual(restored, { at: now, ...draft });
  assert.equal(Buffer.byteLength(JSON.stringify(restored)), DRAFT_BYTES);
  assert.equal(quoteDraftFits({ ...draft, text: draft.text + '中' }, now), false);
  assert.equal(quoteDraftFits({ ...draft, ws: '工作区中' }, now), false);
});

test('quote pointer snapshots survive selection collapse and keyboard clears earlier pointer state', () => {
  const bodyText = {}, otherText = {}, toolbar = {};
  let text = 'fragment', control = false, rangeCount = 1;
  const range = { startContainer: bodyText, endContainer: bodyText, intersectsNode: n => control && n === toolbar };
  const body = { ownerDocument: { getSelection: () => ({ rangeCount, isCollapsed: !text, getRangeAt: () => range, toString: () => text }) }, contains: n => n === bodyText, querySelectorAll: () => [toolbar] };
  assert.equal(messageSelection(body), 'fragment');
  range.endContainer = otherText; assert.equal(messageSelection(body), ''); range.endContainer = bodyText;
  control = true; assert.equal(messageSelection(body), ''); control = false;
  rangeCount = 2; assert.equal(messageSelection(body), ''); rangeCount = 1;
  const handlers = {}, quoted = [];
  bindMessageQuote({ addEventListener: (name, fn) => { handlers[name] = fn; } }, body, t => quoted.push(t));
  let prevented = false;
  handlers.pointerdown({ button: 0, pointerType: 'mouse', preventDefault: () => { prevented = true; } });
  text = ''; handlers.click({ detail: 1 });
  assert.equal(prevented, true); assert.deepEqual(quoted, ['fragment']);
  text = 'touch'; prevented = false;
  handlers.pointerdown({ button: 0, pointerType: 'touch', preventDefault: () => { prevented = true; } });
  text = ''; handlers.click({ detail: 1 });
  assert.equal(prevented, false); assert.equal(quoted.at(-1), 'touch');
  text = 'old pointer'; handlers.pointerdown({ button: 0, pointerType: 'mouse', preventDefault() {} });
  text = 'keyboard'; handlers.keydown({ key: 'Enter', preventDefault() {} }); handlers.click({ detail: 0 });
  assert.equal(quoted.at(-1), 'keyboard');
  handlers.keydown({ isComposing: true, preventDefault: () => { prevented = true; } }); assert.equal(prevented, true);
  text = 'cancelled'; handlers.pointerdown({ button: 0, pointerType: 'touch' }); handlers.pointercancel();
  text = ''; handlers.click({ detail: 0 }); assert.equal(quoted.at(-1), '');
});

import fs from 'node:fs';
import vm from 'node:vm';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';
const source = fs.readFileSync(new URL('../../js/agent-chat.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replace('export class AgentChat', 'class AgentChat').replace('export function', 'function');
const draftNow = 1794550000000;
function chatFixture(deliver = async () => ({ ok: true })) {
  const storage = memoryStore(); let activeHost = 'host', attempts = 0;
  const h = (selector, attrs, ...children) => {
    if (attrs?.selector || typeof attrs === 'string') { children.unshift(attrs); attrs = null; }
    return { selector, attrs, children, dataset: attrs?.dataset || {}, isConnected: true };
  };
  const context = { window: { localStorage: storage }, document: { querySelector: () => true }, Date: { now: () => draftNow }, cleanText, loadDrafts, setDraft, draftKey,
    messageQuote, quoteDraftFits, MAX_CODE_CONTEXTS, bus: { emit() {} }, activeHostID: () => activeHost, newAttemptID: () => `attempt-${++attempts}`, LINK_WAIT_MS: 1,
    chatReceiptStatus: r => r.ok ? 'sent' : r.error, h, icon: () => ({}), renderMarkdown: t => [t], openLocalPath() {},
    bindMessageQuote: (button, body, fn) => { button.quote = fn; button.body = body; } };
  vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;globalThis.delivery = setChatDelivery;`, context);
  context.delivery(deliver);
  const c = Object.create(context.AgentChat.prototype);
  Object.assign(c, { p: { hostID: 'host', ws: 'workspace', id: 'pane', info: {} }, identity: { engine: 'claude', session: 'one', run: 'run' },
    input: { value: 'existing draft', selectionStart: 4, disabled: false, setSelectionRange(a, b) { this.selectionStart = a; this.selectionEnd = b; } },
    attachments: [], pending: [], sendBtn: { disabled: false }, notice: { textContent: '' }, draftWarning: { textContent: '', hidden: true },
    list: { contains: () => true }, renders: 0, bottoms: 0, focusCount: 0,
    renderAttachments() { this.renders++; }, renderPending() {}, resizeInput() {}, bottom() { this.bottoms++; }, focus() { this.focusCount++; }, poll() {},
  });
  c.api = { terminalChat: async () => ({ identity: c.identity }) };
  return { c, storage, context, host: h => { activeHost = h; }, stored: () => loadDrafts(storage, c.draftStoreKey).get(c.draftID) };
}

function concurrentDraftFixture() {
  const arrivals = [];
  const f = chatFixture(request => {
    let resolve; const result = new Promise(done => { resolve = done; });
    arrivals.shift()({ request, resolve });
    return result;
  });
  return { ...f, async start(text, refs = []) {
    f.c.input.value = text; f.c.attachments = refs;
    const fits = f.c.saveDraft();
    const key = f.c.draftStoreKey, id = f.c.draftID, snapshot = loadDrafts(f.storage, key).get(id);
    const arrived = new Promise(resolve => { arrivals.push(resolve); });
    const sending = f.c.send(), write = await arrived;
    return { key, id, snapshot, fits, request: write.request, async finish(ok) {
      write.resolve(ok ? { ok: true } : { ok: false, notSent: true, error: 'fixture refusal' }); await sending;
    } };
  } };
}

test('Chat quotes preserve input, caret and viewport, and reject quote or attachment limits', () => {
  const { c } = chatFixture();
  for (let i = 0; i < 5; i++) c.addMessageQuote(`quote-${i}`, { speaker: 'Claude' });
  assert.equal(c.attachments.length, 5); assert.equal(c.input.value, 'existing draft'); assert.equal(c.input.selectionStart, 4); assert.equal(c.bottoms, 0);
  c.addMessageQuote('sixth', {}); assert.equal(c.attachments.length, 5); assert.match(c.notice.textContent, /5 条引用/);
  c.attachments = Array.from({ length: 20 }, () => ({ label: 'file', text: 'path' }));
  c.addMessageQuote('quote', {}); assert.equal(c.attachments.length, 20); assert.match(c.notice.textContent, /20 个附件/);
  c.attachments = []; c.input.value = '中'.repeat(6000);
  c.addMessageQuote('quote'.repeat(1000), {}); assert.equal(c.attachments.length, 0); assert.equal(c.input.value.length, 6000); assert.match(c.notice.textContent, /20 KiB/);
});

test('Chat preserves the last complete quote draft while oversized edits warn, then resumes saving and clears', () => {
  const { c, stored } = chatFixture();
  c.addMessageQuote('中文'.repeat(2048), { speaker: 'Claude' });
  const saved = stored(); assert.equal(saved.refs.length, 1); assert.equal(saved.text, 'existing draft');
  c.input.value = '中'.repeat(4000); assert.equal(c.saveDraft(), false);
  assert.deepEqual(stored(), saved); assert.equal(c.input.value.length, 4000); assert.equal(c.attachments.length, 1);
  c.notice.textContent = '附件已就绪'; assert.equal(c.draftWarning.hidden, false); assert.match(c.draftWarning.textContent, /尚未保存/);
  c.input.value = 'shortened'; c.saveDraft(); assert.equal(c.draftWarning.hidden, true); assert.equal(stored().text, 'shortened'); assert.equal(stored().refs.length, 1);
  c.input.value = ''; c.attachments = []; c.saveDraft(); assert.equal(stored(), undefined); assert.equal(c.draftWarning.hidden, true);
});

for (const [kind, text, refs] of [
  ['plain ASCII', 'x'.repeat(25 << 10), []],
  ['plain Chinese', '中'.repeat(7000), []],
  ['file attachment', 'x'.repeat(25 << 10), [{ kind: 'file', label: 'file.txt', text: '@/tmp/file.txt' }]],
]) test(`Chat warns for oversized ${kind} drafts and restores the previous complete draft`, () => {
  const { c, storage, stored } = chatFixture();
  c.attachments = refs; assert.equal(c.saveDraft(), true);
  const saved = stored(), raw = storage.getItem(c.draftStoreKey);
  c.input.value = text; assert.equal(c.saveDraft(), false);
  assert.equal(c.input.value, text); assert.equal(c.attachments, refs); assert.deepEqual(stored(), saved);
  assert.equal(storage.getItem(c.draftStoreKey), raw); assert.equal(c.draftWarning.hidden, false);
  assert.match(c.draftWarning.textContent, /20 KiB.*尚未保存.*上次完整草稿/);
  c.input.value = ''; c.attachments = []; c.restoreDraft();
  assert.equal(c.input.value, saved.text); assert.deepEqual(c.attachments, saved.refs);
  assert.equal(c.draftCaret, saved.caret); assert.equal(c.draftWarning.hidden, true);
  c.input.value = text; assert.equal(c.saveDraft(), false);
  c.input.value = 'shortened'; assert.equal(c.saveDraft(), true);
  assert.equal(stored().text, 'shortened'); assert.equal(c.draftWarning.hidden, true);
  c.input.value = ''; c.attachments = []; assert.equal(c.saveDraft(), true); assert.equal(stored(), undefined);
});

test('Chat accepts exactly 20 KiB of Chinese draft JSON and rejects one or three extra UTF8 bytes', () => {
  const { c, stored } = chatFixture(); c.p.ws = '工作区';
  const overhead = Buffer.byteLength(JSON.stringify({ at: draftNow, text: '', caret: 4, refs: [], ws: c.p.ws }));
  const available = DRAFT_BYTES - overhead;
  const text = '中'.repeat(Math.floor(available / 3)) + 'x'.repeat(available % 3);
  c.input.value = text; assert.equal(c.saveDraft(), true);
  const saved = stored(); assert.equal(saved.text, text); assert.equal(Buffer.byteLength(JSON.stringify(saved)), DRAFT_BYTES);
  for (const extra of ['x', '中']) {
    c.input.value = text + extra; assert.equal(c.saveDraft(), false);
    assert.deepEqual(stored(), saved); assert.equal(c.draftWarning.hidden, false);
  }
  c.input.value = ''; c.restoreDraft(); assert.equal(c.input.value, text);
});

test('failed oversized plain delivery restores current text, warning and the previous complete persisted draft', async () => {
  let ok = false; const sent = [];
  const { c, stored } = chatFixture(async request => { sent.push(request); return ok ? { ok: true } : { ok: false, notSent: true, error: 'fixture refusal' }; });
  c.saveDraft(); const saved = stored(), text = 'x'.repeat(25 << 10);
  c.input.value = text; c.saveDraft(); await c.send();
  assert.equal(sent.length, 1); assert.equal(sent[0].text, text); assert.equal(c.input.value, text);
  assert.equal(c.draftWarning.hidden, false); assert.deepEqual(stored(), saved);
  c.input.value = ''; c.restoreDraft(); assert.equal(c.input.value, saved.text);
  c.input.value = text; c.saveDraft(); ok = true; await c.send();
  assert.equal(sent.length, 2); assert.equal(c.input.value, ''); assert.equal(stored(), undefined); assert.equal(c.draftWarning.hidden, true);
});

test('failed oversized quote delivery restores current content, warning and the last complete persisted snapshot', async () => {
  let ok = false; const sent = [];
  const { c, stored } = chatFixture(async request => { sent.push(request); return ok ? { ok: true } : { ok: false, notSent: true, error: 'private failure' }; });
  c.addMessageQuote('中文'.repeat(2048), { speaker: 'Claude' }); const saved = stored(), refs = c.attachments;
  c.input.value = '中'.repeat(4000); c.saveDraft();
  await c.send();
  assert.equal(sent.length, 1); assert.ok(sent[0].text.startsWith('中'.repeat(4000) + '\n'));
  assert.equal(sent[0].submit, true); assert.equal(sent[0].source, 'chat'); assert.equal(sent[0].valid(), true);
  assert.equal(c.input.value, '中'.repeat(4000)); assert.equal(c.attachments, refs); assert.equal(c.draftWarning.hidden, false); assert.deepEqual(stored(), saved);
  ok = true; await c.send();
  assert.equal(sent.length, 2); assert.equal(c.input.value, ''); assert.equal(c.attachments.length, 0); assert.equal(stored(), undefined); assert.equal(c.draftWarning.hidden, true);
});

for (const quoted of [false, true]) test(`failed ${quoted ? 'quoted' : 'plain'} send restores its captured complete slot independently of the current input`, async t => {
  for (const change of ['oversized input', 'session', 'host', 'workspace', 'disposed']) await t.test(change, async () => {
    let release, entered; const started = new Promise(resolve => { entered = resolve; });
    const { c, storage } = chatFixture(() => { entered(); return new Promise(resolve => { release = resolve; }); });
    c.attachments = quoted ? [messageQuote('原有引用', { speaker: 'Claude' }).quote] : [];
    const overhead = Buffer.byteLength(JSON.stringify({ at: draftNow, text: '', caret: 4, refs: c.attachments, ws: c.p.ws }));
    const available = DRAFT_BYTES - overhead;
    c.input.value = '中'.repeat(Math.floor(available / 3)) + 'x'.repeat(available % 3);
    assert.equal(c.saveDraft(), true);
    const key = c.draftStoreKey, id = c.draftID, saved = loadDrafts(storage, key).get(id);
    assert.equal(Buffer.byteLength(JSON.stringify(saved)), DRAFT_BYTES);
    setDraft(loadDrafts(storage, key), storage, key, 'unrelated', { text: 'other pane', caret: 3, refs: [], ws: c.p.ws }, draftNow);
    const unrelated = loadDrafts(storage, key).get('unrelated');
    c.input.value = 'x'.repeat(25 << 10); assert.equal(c.saveDraft(), false);
    const sending = c.send(); await started;
    assert.equal(loadDrafts(storage, key).get(id), undefined);
    if (change === 'session') c.identity = { ...c.identity, session: 'two' };
    if (change === 'host') c.p.hostID = 'other';
    if (change === 'workspace') c.p.ws = 'other';
    if (change === 'disposed') c.disposed = true;
    const newer = change === 'oversized input' ? '中'.repeat(7000) : 'new current input';
    const refs = [{ label: 'new.txt', text: '@/tmp/new.txt' }];
    c.input.value = newer; c.input.selectionStart = c.input.selectionEnd = 3; c.attachments = refs;
    if (change !== 'disposed') assert.equal(c.saveDraft(), change !== 'oversized input');
    const current = loadDrafts(storage, c.draftStoreKey).get(c.draftID);
    const warning = { ...c.draftWarning }, renders = c.renders;
    release({ ok: false, notSent: true, error: 'late fixture refusal' }); await sending;
    const restored = loadDrafts(storage, key).get(id);
    assert.ok(restored, 'the original complete persisted draft must survive the failed send');
    assert.deepEqual(restored, saved); assert.equal(Buffer.byteLength(JSON.stringify(restored)), DRAFT_BYTES);
    assert.equal(c.input.value, newer); assert.equal(c.attachments, refs);
    assert.deepEqual([c.input.selectionStart, c.input.selectionEnd], [3, 3]); assert.equal(c.renders, renders);
    assert.deepEqual(c.draftWarning, warning); assert.deepEqual(loadDrafts(storage, key).get('unrelated'), unrelated);
    if (change === 'oversized input') assert.equal(c.draftWarning.hidden, false);
    if (['session', 'host', 'workspace'].includes(change)) assert.deepEqual(loadDrafts(storage, c.draftStoreKey).get(c.draftID), current);
  });
});

test('a failed send never overwrites a newer complete draft in its captured slot', async t => {
  for (const input of ['empty', 'complete', 'oversized']) await t.test(input, async () => {
    let release, entered; const started = new Promise(resolve => { entered = resolve; });
    const { c, storage, stored } = chatFixture(() => { entered(); return new Promise(resolve => { release = resolve; }); });
    assert.equal(c.saveDraft(), true);
    c.input.value = 'x'.repeat(25 << 10); assert.equal(c.saveDraft(), false);
    const sending = c.send(); await started;
    // Another page may save this slot while this page's input is still empty.
    const replacement = { text: '新的完整草稿', caret: 2, refs: [messageQuote('新的引用').quote], ws: c.p.ws };
    setDraft(loadDrafts(storage, c.draftStoreKey), storage, c.draftStoreKey, c.draftID, replacement, draftNow + 1);
    const saved = stored(), raw = storage.getItem(c.draftStoreKey);
    c.input.value = input === 'oversized' ? '中'.repeat(7000) : input === 'complete' ? replacement.text : '';
    if (input === 'complete') c.attachments = replacement.refs;
    if (input === 'oversized') assert.equal(c.saveDraft(), false);
    const text = c.input.value, refs = c.attachments, warning = { ...c.draftWarning };
    release({ ok: false, notSent: true, error: 'late fixture refusal' }); await sending;
    assert.deepEqual(stored(), saved); assert.equal(storage.getItem(c.draftStoreKey), raw);
    assert.equal(c.input.value, text); assert.equal(c.attachments, refs); assert.deepEqual(c.draftWarning, warning);
  });
});

test('same-slot concurrent sends recover the latest failed draft in either completion order', async t => {
  for (const order of ['AB', 'BA']) for (const aOK of [false, true]) for (const bOK of [false, true]) {
    await t.test(`${order}/A ${aOK ? 'sent' : 'failed'}/B ${bOK ? 'sent' : 'failed'}`, async () => {
      const f = concurrentDraftFixture();
      const a = await f.start('draft A', [messageQuote('quote A').quote]);
      const refs = [messageQuote('quote B').quote], b = await f.start('draft B', refs);
      for (const which of order) await (which === 'A' ? a.finish(aOK) : b.finish(bOK));
      assert.equal(f.c.input.value, bOK ? '' : 'draft B');
      assert.equal(f.stored()?.text, bOK ? undefined : 'draft B');
      if (bOK) assert.equal(f.c.attachments.length, 0);
      else assert.equal(f.c.attachments, refs);
      if (!bOK) {
        assert.deepEqual(f.stored().refs, refs);
        assert.ok(Buffer.byteLength(JSON.stringify(f.stored())) <= DRAFT_BYTES);
      }
    });
  }
});

test('same-slot concurrent failures preserve newer user drafts and other-page saves', async t => {
  for (const order of ['AB', 'BA']) for (const change of ['complete input', 'oversized input', 'other page']) await t.test(`${order}/${change}`, async () => {
    const f = concurrentDraftFixture(), a = await f.start('draft A'), b = await f.start('draft B');
    if (change === 'other page') {
      setDraft(loadDrafts(f.storage, b.key), f.storage, b.key, b.id, { text: 'other page draft', caret: 2, refs: [], ws: f.c.p.ws }, draftNow + 1);
    } else {
      f.c.input.value = change === 'oversized input' ? '中'.repeat(7000) : 'user draft C';
      assert.equal(f.c.saveDraft(), change === 'complete input');
    }
    const text = f.c.input.value, warning = { ...f.c.draftWarning };
    for (const which of order) await (which === 'A' ? a : b).finish(false);
    assert.equal(f.c.input.value, text); assert.deepEqual(f.c.draftWarning, warning);
    assert.equal(f.stored().text, change === 'other page' ? 'other page draft' : change === 'complete input' ? 'user draft C' : 'draft B');
  });
});

test('concurrent failures restore the captured slot across scope changes and disposal', async t => {
  for (const order of ['AB', 'BA']) for (const change of ['session', 'host', 'workspace', 'disposed']) await t.test(`${order}/${change}`, async () => {
    const f = concurrentDraftFixture(), a = await f.start('draft A'), b = await f.start('draft B');
    if (change === 'session') f.c.identity = { ...f.c.identity, session: 'two' };
    if (change === 'host') { f.c.p.hostID = 'other'; f.host('other'); }
    if (change === 'workspace') f.c.p.ws = 'other';
    if (change === 'disposed') f.c.disposed = true;
    const newer = change === 'disposed' ? null : await f.start('current scope draft');
    const input = f.c.input.value;
    for (const which of order) await (which === 'A' ? a : b).finish(false);
    assert.equal(loadDrafts(f.storage, b.key).get(b.id)?.text, 'draft B');
    assert.equal(f.c.input.value, input);
    if (newer) {
      assert.equal(loadDrafts(f.storage, newer.key).get(newer.id), undefined);
      await newer.finish(false);
      assert.equal(f.c.input.value, 'current scope draft'); assert.equal(f.stored().text, 'current scope draft');
      assert.equal(loadDrafts(f.storage, b.key).get(b.id).text, 'draft B');
    }
  });
});

test('concurrent oversized sends retain the last complete UTF8 draft while restoring the latest input', async t => {
  for (const order of ['AB', 'BA']) for (const bothOversized of [false, true]) await t.test(`${order}/${bothOversized ? 'both oversized' : 'B oversized'}`, async () => {
    const f = concurrentDraftFixture();
    f.c.input.value = '中'.repeat(5000); f.c.attachments = [messageQuote('完整引用').quote];
    assert.equal(f.c.saveDraft(), true);
    const a = await f.start(bothOversized ? '中'.repeat(7000) : '完整草稿 A', f.c.attachments);
    const text = '文'.repeat(7000), refs = [messageQuote('引用 B').quote], b = await f.start(text, refs);
    assert.equal(b.fits, false); assert.equal(b.snapshot, undefined);
    for (const which of order) await (which === 'A' ? a : b).finish(false);
    assert.equal(f.c.input.value, text); assert.equal(f.c.attachments, refs); assert.equal(f.c.draftWarning.hidden, false);
    assert.deepEqual(f.stored(), a.snapshot); assert.ok(Buffer.byteLength(JSON.stringify(f.stored())) <= DRAFT_BYTES);
  });
});

test('removing concurrent send receipts does not change which attempt owns draft recovery', async t => {
  for (const order of ['AB', 'BA']) await t.test(order, async () => {
    const f = concurrentDraftFixture(), a = await f.start('draft A'), b = await f.start('draft B');
    f.c.pending = [];
    for (const which of order) await (which === 'A' ? a : b).finish(false);
    assert.equal(f.c.input.value, 'draft B'); assert.equal(f.stored().text, 'draft B');
  });
});

test('a late failed quote send cannot restore into a changed identity, host, workspace or newer draft', async t => {
  for (const change of ['identity', 'host', 'workspace', 'draft']) await t.test(change, async () => {
    let release, request, entered; const started = new Promise(resolve => { entered = resolve; });
    const { c } = chatFixture(r => { request = r; entered(); return new Promise(resolve => { release = resolve; }); });
    c.addMessageQuote('old quote', { speaker: 'Claude' });
    const sending = c.send(); await started;
    if (change === 'identity') c.identity = { ...c.identity };
    if (change === 'host') c.p.hostID = 'other';
    if (change === 'workspace') c.p.ws = 'other';
    if (change === 'draft') { c.input.value = 'new draft'; c.saveDraft(); }
    release({ ok: false, notSent: true, error: 'late refusal' }); await sending;
    assert.equal(c.attachments.length, 0); assert.equal(c.input.value, change === 'draft' ? 'new draft' : '');
    if (change !== 'draft') assert.equal(request.valid(), false);
  });
});

test('the native send-boundary guard rejects a superseded identity before any delivery', async () => {
  let release, deliveries = 0;
  const { c } = chatFixture(async () => { deliveries++; return { ok: true }; });
  c.addMessageQuote('old quote', {}); const old = c.identity;
  c.api.terminalChat = () => new Promise(resolve => { release = resolve; });
  const sending = c.send(); c.identity = { ...old }; release({ identity: old }); await sending;
  assert.equal(deliveries, 0); assert.equal(c.attachments.length, 0); assert.equal(c.input.value, '');
});

test('message action guards reject stale bodies, sessions, hosts and workspaces without a row-object identity check', () => {
  const { c, host } = chatFixture();
  const buttonOf = node => node.selector?.includes('chat-quote') ? node : node.children?.map(buttonOf).find(Boolean);
  const item = { type: 'message', role: 'user', text: '**historic requirement**' };
  const action = buttonOf(c.itemNode(item));
  action.quote('fragment'); assert.equal(c.attachments.length, 1); assert.match(c.attachments[0].text, /你的聊天消息（选中片段）/);
  c.attachments = []; c.identity = { ...c.identity }; action.quote('stale'); assert.equal(c.attachments.length, 0);
  for (const change of ['body', 'host', 'workspace', 'activeHost', 'disposed']) {
    const action = buttonOf(c.itemNode(item));
    if (change === 'body') action.body.isConnected = false;
    if (change === 'host') c.p.hostID = 'other';
    if (change === 'workspace') c.p.ws = 'other';
    if (change === 'activeHost') host('other');
    if (change === 'disposed') c.disposed = true;
    action.quote('stale'); assert.equal(c.attachments.length, 0, change);
    c.p.hostID = 'host'; c.p.ws = 'workspace'; host('host'); c.disposed = false;
  }
});
