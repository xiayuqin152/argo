// Persona-style Inline Selection Comments ("划词加评论") unit & VM integration tests.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import * as delivery from '../../js/delivery-model.js';
import * as receipts from '../../js/agent-chat-model.js';
import * as ime from '../../js/ime.js';
import * as tools from '../../js/agent-chat-tools-model.js';
import * as quotes from '../../js/agent-chat-quote.js';
import * as railModel from '../../js/agentrail-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { parseMarkdown } from '../../js/markdown-model.js';
import { chatSourceFile } from '../../js/chat-source-links-model.js';
import {
  messageQuote,
  messageComment,
  commentPreviewParts,
  formatChatPayload,
  MAX_INLINE_COMMENTS,
  QUOTE_MAX,
  QUOTE_FOLD,
} from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';

const read = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const unmodule = (text) => text.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const clampSelectionBarPosition = vm.runInNewContext(
  `${unmodule(read('agent-chat-selection.js'))}\nclampSelectionBarPosition;`,
  { h() {}, icon() {}, copyText() {}, createImeGuard() {}, bindImeGuard() {}, selectionInChat() {} },
);
const section = (text, from, to) => {
  const a = text.indexOf(from), b = text.indexOf(to, a);
  assert.ok(a >= 0 && b > a, from);
  return text.slice(a, b);
};
const util = read('util.js');
const helpers = unmodule(section(util, 'export function h(', '// put(el,'))
  + section(util, 'function listen(', '\nconst OPAQUE')
  + unmodule(section(util, 'export class Emitter', '\nexport const bus'));

// ---------------------------------------------------------------------------
// 1. Pure data model & serialization tests (quote-model.js, agent-chat-model.js)
// ---------------------------------------------------------------------------

test('messageComment builds commented and excerpt-only items, identifies speakers, and bounds metadata', () => {
  for (const [speaker, source] of [['你', '你的聊天消息'], ['Claude', 'Claude 的聊天消息'], ['Codex', 'Codex 的聊天消息']]) {
    const withNote = messageComment('  selected line  ', { speaker, comment: '  这里再确认下  ', messageId: 'm1', offset: 120 }).quote;
    assert.equal(withNote.kind, 'comment');
    assert.equal(withNote.speaker, speaker);
    assert.equal(withNote.excerpt, 'selected line');
    assert.equal(withNote.comment, '这里再确认下');
    assert.equal(withNote.messageId, 'm1');
    assert.equal(withNote.offset, 120);
    assert.equal(withNote.label, '这里再确认下');
    assert.match(withNote.title, new RegExp(`^${source}（划词评论）\\n评论：这里再确认下\\n\\nselected line$`));
    assert.equal(withNote.text, `以下引用自${source}（选中片段）：\n\`\`\`text\nselected line\n\`\`\`\n评论：这里再确认下`);

    const excerptOnly = messageComment('only excerpt', { speaker, comment: '   \n  ' }).quote;
    assert.equal(excerptOnly.comment, '');
    assert.equal(excerptOnly.label, 'only excerpt');
    assert.equal('messageId' in excerptOnly, false);
    assert.equal('offset' in excerptOnly, false);
    assert.match(excerptOnly.title, new RegExp(`^${source}（划词引用）\\n\\nonly excerpt$`));
    assert.equal(excerptOnly.text, `以下引用自${source}（选中片段）：\n\`\`\`text\nonly excerpt\n\`\`\``);
  }
});

test('messageComment strips controls, redacts credentials before folding/fencing, uses safe backtick fences, and enforces 64 KiB UTF-8 cap', () => {
  const secret = 'SyntheticAa1234567890Zz0987654321';
  const raw = `\x1b[31m  first\x1b[0m\r\n  \`\`\`\`\`js\r\n    Bearer ${secret}\r\n  \`\`\`\`\`\x00`;
  const res = messageComment(raw, {
    speaker: `Authorization: Bearer ${secret}`,
    comment: `check Authorization: Bearer ${secret}`,
  });
  assert.ok(res.quote);
  const serialized = JSON.stringify(res.quote);
  assert.equal(serialized.includes(secret), false, 'secret must not leak in any quote field');
  assert.ok(res.quote.text.includes('``````text\n'));
  assert.ok(res.quote.text.includes('\n``````\n评论：'));
  assert.equal(/[\x00\x1b\r]/.test(res.quote.text), false);

  // Multiline PEM spanning past QUOTE_FOLD is redacted before preview folding.
  const key = 'a'.repeat(64);
  const pem = 'line\n'.repeat(QUOTE_FOLD - 1) + '-----BEGIN PRIVATE KEY-----\n' + key + '\n-----END PRIVATE KEY-----';
  const pemQuote = messageComment(pem, { comment: 'audit key' }).quote;
  assert.equal(JSON.stringify(pemQuote).includes(key), false);
  assert.ok(pemQuote.title.includes('***'));

  // Empty & UTF-8 64 KiB boundary checks.
  assert.match(messageComment('  \n\t ').error, /正文/);
  assert.ok(messageComment('x'.repeat(QUOTE_MAX)).quote);
  assert.match(messageComment('中'.repeat(Math.ceil(QUOTE_MAX / 3))).error, /64 KiB/);
  assert.match(messageComment('x'.repeat(QUOTE_MAX - 2), { comment: '123' }).error, /64 KiB/);

  // Long preview/note truncation in title while keeping full text.
  const longText = '中文'.repeat(2048);
  const longNote = '评'.repeat(500);
  const q = messageComment(longText, { comment: longNote }).quote;
  assert.ok(q.title.includes('预览截短，发送全文'));
  assert.ok(q.title.length < 1600);
  assert.ok(q.text.includes(longText));
  assert.ok(q.text.includes(longNote));
});

test('message previews never split an emoji surrogate pair at truncation boundaries', () => {
  const wellFormed = (text) => !/(?:[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(?:^|[^\uD800-\uDBFF])[\uDC00-\uDFFF])/u.test(text);
  const excerpt = '文'.repeat(999) + '😀尾';
  const note = '评'.repeat(399) + '😀尾';
  const comment = messageComment(excerpt, { comment: note }).quote;
  const noteLabel = messageComment('selected', { comment: '评'.repeat(58) + '😀尾' }).quote;
  const excerptLabel = messageComment('😀'.repeat(41)).quote;
  const quoted = messageQuote(excerpt).quote;
  for (const [field, text] of [
    ['comment tooltip excerpt', comment.title],
    ['comment tooltip note', messageComment('selected', { comment: note }).quote.title],
    ['comment chip note', noteLabel.label],
    ['comment chip excerpt', excerptLabel.label],
    ['message quote tooltip', quoted.title],
  ]) assert.equal(wellFormed(text), true, `${field} must not contain a lone surrogate`);
  assert.ok(comment.text.includes(excerpt), 'preview clipping must not truncate the payload');
  assert.ok(quoted.text.includes(excerpt), 'message quote payload retains the full emoji text');
});

test('formatChatPayload keeps byte-for-byte parity for 0 or 1 comments and formats 2+ comments as 1..N numbered list', () => {
  const file = { label: 'a.js', title: '/repo/a.js', text: '文件引用：@/repo/a.js' };
  const c1 = messageComment('first snippet', { speaker: 'Claude', comment: '改成常量' }).quote;
  const c2 = messageComment('code ``` block', { speaker: '你', comment: '' }).quote;
  const c3 = messageComment('third snippet', { speaker: 'Codex', comment: '补充单测' }).quote;

  // 0 comments
  assert.equal(formatChatPayload('hello', [file]), 'hello\n文件引用：@/repo/a.js');
  // 1 comment -> identical to [draft, ...attachments].join('\n')
  assert.equal(formatChatPayload('hello', [file, c1]), `hello\n${file.text}\n${c1.text}`);
  assert.equal(formatChatPayload('', [c1]), c1.text);

  // 2+ comments -> numbered section with draft + other attachments separated cleanly
  const multi = formatChatPayload('请按下面意见修改', [file, c1, c2, c3]);
  assert.ok(multi.startsWith('请按下面意见修改\n\n文件引用：@/repo/a.js\n\n以下是我对前面消息的 3 条划词评论：\n\n'));
  assert.ok(multi.includes('1. 以下引用自Claude 的聊天消息（选中片段）：\n```text\nfirst snippet\n```\n评论：改成常量'));
  assert.ok(multi.includes('2. 以下引用自你的聊天消息（选中片段）：\n````text\ncode ``` block\n````'));
  assert.equal(multi.includes('2. 以下引用自你的聊天消息（选中片段）：\n````text\ncode ``` block\n````\n评论：'), false);
  assert.ok(multi.includes('3. 以下引用自Codex 的聊天消息（选中片段）：\n```text\nthird snippet\n```\n评论：补充单测'));

  // 2 comments with empty draft and fallback entry without excerpt
  const fallback = formatChatPayload('', [c1, { kind: 'comment', text: 'fallback text', label: 'fb' }]);
  assert.ok(fallback.startsWith('以下是我对前面消息的 2 条划词评论：\n\n1. '));
  assert.ok(fallback.includes('\n\n2. fallback text'));
});

test('reconcileChatReceipts never misclassifies comment-only sends mentioning .png/.jpg as image-only in Pass 3', () => {
  const identity = { engine: 'claude', session: 'sess-1' };
  const c = messageComment('check diagram.png', { speaker: 'Claude', comment: 'looks wrong' }).quote;
  // Give it a title ending with .png to ensure NON_IMAGE_ATTACHMENT_KINDS blocks Pass 3 regardless.
  const commentWithPngTitle = { ...c, title: 'diagram.png' };
  const pending = [{
    id: 'att-1',
    kind: 'delivered',
    text: commentWithPngTitle.text,
    draft: '',
    attachments: [commentWithPngTitle],
    boundaryOffset: 0,
    context: { identity, source: '' },
  }];
  const rows = [{ type: 'message', role: 'user', offset: 10, id: 'u1', text: '', images: [{ index: 0 }] }];
  const res = receipts.reconcileChatReceipts(pending, rows, { identity, source: '', claimed: new Map() });
  assert.equal(res.changed, false);
  assert.equal(res.remaining.length, 1);
});

// ---------------------------------------------------------------------------
// 2. Pure selection filtering & positioning geometry tests
// ---------------------------------------------------------------------------

test('selectionInChat validates single-message .sv-text selections and rejects controls, .sv-code-head, cross-message and collapsed selections', () => {
  const dom = createDOM();
  const { document } = dom;
  const list = document.createElement('div');
  list.className = 'chat-list';
  document.body.append(list);

  const makeMsg = (id, offset, role) => {
    const article = document.createElement('article');
    article.className = 'sv-msg chat-message';
    article.dataset.id = id;
    article.dataset.offset = String(offset);
    article.dataset.role = role;
    const body = document.createElement('div');
    body.className = 'sv-text';
    const p = document.createElement('p');
    const txt = document.createTextNode('hello prose');
    p.append(txt);
    const codeWrap = document.createElement('div');
    codeWrap.className = 'sv-code';
    const codeHead = document.createElement('div');
    codeHead.className = 'sv-code-head';
    const copyBtn = document.createElement('button');
    codeHead.append(document.createTextNode('js'), copyBtn);
    const pre = document.createElement('pre');
    const code = document.createElement('code');
    const codeTxt = document.createTextNode('const a = 1;');
    code.append(codeTxt);
    pre.append(code);
    codeWrap.append(codeHead, pre);
    const tblWrap = document.createElement('div');
    tblWrap.className = 'sv-table-wrap';
    const tblBtn = document.createElement('button');
    tblBtn.className = 'sv-table-copy';
    const tbl = document.createElement('table');
    tbl.className = 'sv-table';
    const td = document.createElement('td');
    const tdTxt = document.createTextNode('cell value');
    td.append(tdTxt);
    tbl.append(td);
    tblWrap.append(tblBtn, tbl);
    body.append(p, codeWrap, tblWrap);
    article.append(body);
    list.append(article);
    return { article, body, txt, codeHead, copyBtn, codeTxt, tdTxt };
  };

  const m1 = makeMsg('msg-1', 42, 'assistant');
  const m2 = makeMsg('msg-2', 84, 'user');
  const toolPre = document.createElement('pre');
  toolPre.className = 'chat-tool-text';
  const toolTxt = document.createTextNode('tool output');
  toolPre.append(toolTxt);
  list.append(toolPre);

  let currentSel = null;
  Object.defineProperty(dom.Node.prototype, 'ownerDocument', { get: () => document, configurable: true });
  document.getSelection = () => currentSel;

  const setSel = (start, end, text, { collapsed = false, rangeCount = 1, intersects = () => false } = {}) => {
    const range = { startContainer: start, endContainer: end, intersectsNode: intersects };
    currentSel = { rangeCount, isCollapsed: collapsed, getRangeAt: () => range, toString: () => text };
  };

  // Prose selection in assistant message
  setSel(m1.txt, m1.txt, 'hello prose');
  const hit1 = quotes.selectionInChat(list);
  assert.ok(hit1);
  assert.equal(hit1.text, 'hello prose');
  assert.equal(hit1.messageId, 'msg-1');
  assert.equal(hit1.offset, 42);
  assert.equal(hit1.role, 'assistant');

  // Code block <pre><code> selection (sibling of .sv-code-head) is eligible
  setSel(m1.codeTxt, m1.codeTxt, 'const a = 1;');
  assert.equal(quotes.selectionInChat(list)?.text, 'const a = 1;');

  // Table cell <td> selection is eligible
  setSel(m1.tdTxt, m1.tdTxt, 'cell value');
  assert.equal(quotes.selectionInChat(list)?.text, 'cell value');

  // User message selection works
  setSel(m2.txt, m2.txt, 'hello prose');
  assert.equal(quotes.selectionInChat(list)?.role, 'user');

  // Collapsed or whitespace-only -> null
  setSel(m1.txt, m1.txt, 'hello', { collapsed: true });
  assert.equal(quotes.selectionInChat(list), null);
  setSel(m1.txt, m1.txt, '   \n ');
  assert.equal(quotes.selectionInChat(list), null);

  // Cross-message selection -> null
  setSel(m1.txt, m2.txt, 'spanning');
  assert.equal(quotes.selectionInChat(list), null);

  // Intersecting .sv-code-head or button -> null
  setSel(m1.txt, m1.codeTxt, 'across head', { intersects: (n) => n === m1.codeHead });
  assert.equal(quotes.selectionInChat(list), null);
  setSel(m1.copyBtn, m1.copyBtn, 'copy');
  assert.equal(quotes.selectionInChat(list), null);

  // Selection inside tool output (not inside .sv-text) -> null
  setSel(toolTxt, toolTxt, 'tool output');
  assert.equal(quotes.selectionInChat(list), null);
});

test('clampSelectionBarPosition handles below, above flip, clamped, rail avoidance, and off-viewport hiding', () => {
  const stageRect = { left: 100, top: 50, width: 700, height: 500 };

  // Default below selection end, centered on endRect
  const below = clampSelectionBarPosition({
    endRect: { left: 300, right: 420, top: 200, bottom: 220 },
    fullRect: { left: 260, right: 420, top: 180, bottom: 220 },
    stageRect,
    barWidth: 280,
    barHeight: 36,
    railRight: 54,
  });
  assert.equal(below.visible, true);
  assert.equal(below.placement, 'below');
  assert.equal(below.top, 220 - 50 + 8);
  assert.equal(below.left, Math.round((300 - 100) + 60 - 140));

  const lastLine = {
    endRect: { left: 300, right: 420, top: 200, bottom: 220 },
    actionsRect: { top: 223, bottom: 259 },
    stageRect, barWidth: 280, barHeight: 44,
  };
  const afterButtons = clampSelectionBarPosition(lastLine);
  assert.equal(afterButtons.top, 259 - stageRect.top + 8);
  const beforeText = clampSelectionBarPosition({ ...lastLine, stageRect: { ...stageRect, height: 245 } });
  assert.equal(beforeText.placement, 'above');
  assert.equal(beforeText.top, 200 - stageRect.top - 8 - 44);

  // Near bottom -> flips above fullRect
  const above = clampSelectionBarPosition({
    endRect: { left: 300, right: 420, top: 510, bottom: 530 },
    fullRect: { left: 260, right: 420, top: 490, bottom: 530 },
    stageRect,
    barWidth: 280,
    barHeight: 36,
    railRight: 54,
  });
  assert.equal(above.visible, true);
  assert.equal(above.placement, 'above');
  assert.equal(above.top, 490 - 50 - 8 - 36);

  // Tall selection filling viewport -> clamps safely inside stage
  const clamped = clampSelectionBarPosition({
    endRect: { left: 200, right: 300, top: 520, bottom: 540 },
    fullRect: { left: 200, right: 300, top: 55, bottom: 540 },
    stageRect,
    barWidth: 280,
    barHeight: 36,
    railRight: 54,
  });
  assert.equal(clamped.visible, true);
  assert.equal(clamped.placement, 'clamped');
  assert.equal(clamped.top, 500 - 8 - 36);

  // Near left edge -> avoids .chat-rail (railRight: 54)
  const nearLeft = clampSelectionBarPosition({
    endRect: { left: 105, right: 140, top: 200, bottom: 220 },
    fullRect: { left: 105, right: 140, top: 200, bottom: 220 },
    stageRect,
    barWidth: 280,
    barHeight: 36,
    railRight: 54,
  });
  assert.equal(nearLeft.left, 54);

  // Near right edge -> clamps inside stageWidth - padX - barWidth
  const nearRight = clampSelectionBarPosition({
    endRect: { left: 750, right: 790, top: 200, bottom: 220 },
    fullRect: { left: 750, right: 790, top: 200, bottom: 220 },
    stageRect,
    barWidth: 280,
    barHeight: 36,
    railRight: 54,
  });
  assert.equal(nearRight.left, 700 - 12 - 280);

  // Scrolled off-viewport above or below -> hidden
  assert.equal(clampSelectionBarPosition({
    endRect: { left: 200, right: 300, top: 10, bottom: 30 },
    fullRect: { left: 200, right: 300, top: 10, bottom: 30 },
    stageRect,
    barWidth: 280,
    barHeight: 36,
  }).visible, false);
  assert.equal(clampSelectionBarPosition({
    endRect: { left: 200, right: 300, top: 580, bottom: 600 },
    fullRect: { left: 200, right: 300, top: 580, bottom: 600 },
    stageRect,
    barWidth: 280,
    barHeight: 36,
  }).visible, false);
});

// ---------------------------------------------------------------------------
// 3. Full AgentChat + ChatSelectionBar VM Integration Harness
// ---------------------------------------------------------------------------

function createHighlightMock() {
  const map = new Map();
  class MockHighlight {
    constructor(...ranges) {
      this.ranges = ranges;
    }
  }
  return {
    CSS: { highlights: map },
    Highlight: MockHighlight,
    map,
  };
}

function createChatFixture(t, { sharedHighlights = null, sharedDom = null, paneId = 'pane-1', noHighlightApi = false } = {}) {
  const dom = sharedDom || createDOM();
  const { document, window, Node } = dom;
  if (!Node.prototype._patchedForInlineComments) {
    Node.prototype._patchedForInlineComments = true;
    Node.prototype.insertBefore = function (node, before) {
      if (node === before) return node;
      node.remove();
      const at = before == null ? this.childNodes.length : this.childNodes.indexOf(before);
      assert.ok(at >= 0);
      this.childNodes.splice(at, 0, node);
      node.parentNode = this;
      return node;
    };
    Node.prototype.replaceWith = function (node) { this.parentNode.insertBefore(node, this); this.remove(); };
    Node.prototype.after = function (node) {
      this.parentNode.insertBefore(node, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null);
    };
    Object.defineProperty(Node.prototype, 'ownerDocument', { get: () => document, configurable: true });
    Object.defineProperty(Node.prototype, 'childElementCount', { get() { return this.children.length; }, configurable: true });
    Node.prototype.select = function () { this._selected = true; };
  }
  if (!document.head) {
    document.head = document.createElement('head');
    document.prepend(document.head);
  }
  window.localStorage = dom.storage;

  const hl = sharedHighlights || createHighlightMock();
  const timers = new Map();
  const frames = new Map();
  const observers = new Set();
  const copied = [];
  const delivered = [];
  let clockID = 0;
  let attemptSeq = 0;
  let selectionObj = null;
  let removedRangesCount = 0;
  let deliverResult = () => ({ ok: true, delivered: true });

  document.getSelection = () => selectionObj;

  class Observer {
    constructor(fn) { this.fn = fn; observers.add(this); }
    observe() {}
    disconnect() { observers.delete(this); }
  }

  let chatPage = {
    identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
    source: 'src-1',
    items: [
      { id: 'u1', offset: 10, type: 'message', role: 'user', text: 'Please analyze the cache miss breakdown.' },
      { id: 'a1', offset: 20, type: 'message', role: 'assistant', text: 'First paragraph about hot turns.\n\nSecond paragraph about cold starts.' },
      { id: 'a2', offset: 30, type: 'message', role: 'assistant', text: 'Summary conclusion with `inline code`.' },
    ],
    start: 10,
    end: 40,
    newer: false,
  };

  const api = {
    async terminalChat(_id, query = {}) {
      if (query.identity) return { identity: chatPage.identity, end: chatPage.end };
      if ('after' in query) return structuredClone({ ...chatPage, items: [], start: chatPage.end });
      return structuredClone(chatPage);
    },
    async agentApprovals() { return { items: [] }; },
    async terminalUserTurns() { return { notModified: false, etag: '"e1"', data: { userTurns: [] } }; },
  };

  const context = vm.createContext({
    ...dom,
    ...delivery,
    ...receipts,
    ...ime,
    ...tools,
    ...quotes,
    ...railModel,
    ChatWindow,
    parseMarkdown,
    chatSourceFile,
    messageQuote,
    messageComment,
  commentPreviewParts,
    formatChatPayload,
    MAX_INLINE_COMMENTS,
    MAX_CODE_CONTEXTS,
    CSS: noHighlightApi ? undefined : hl.CSS,
    Highlight: noHighlightApi ? undefined : hl.Highlight,
    console,
    AbortController,
    TextEncoder,
    URL,
    IntersectionObserver: Observer,
    ResizeObserver: Observer,
    activeHostID: () => 'host',
    visiblePane: () => true,
    apiFor: () => api,
    approvalSnapshotVersion: () => 0,
    app: { wsId: 'workspace', home: '/home/tester', agents: { bound: () => new Map([['run-1', { run: 'run-1', engine: 'claude', state: 'done', queued: 0 }]]) } },
    isMac: false,
    asset: (v) => v,
    newAttemptID: () => `att-${++attemptSeq}`,
    LINK_WAIT_MS: 0,
    setTimeout: (fn) => { const id = ++clockID; timers.set(id, fn); return id; },
    clearTimeout: (id) => timers.delete(id),
    requestAnimationFrame: (fn) => { const id = ++clockID; frames.set(id, fn); return id; },
    cancelAnimationFrame: (id) => frames.delete(id),
    openLocalPath() {},
    openExternal() {},
    copyText: (text, msg) => { copied.push({ text, msg }); return true; },
    toast() {},
  });

  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter();globalThis.icon = (name, cls = '') => { const el = h('span.i'); if (cls) el.classList.add(cls); el.dataset.icon = name; return el; };`, context);
  vm.runInContext(unmodule(read('session-markdown.js')), context);
  vm.runInContext(unmodule(read('agent-chat-tools.js')), context);
  vm.runInContext(unmodule(read('agent-chat-navigation.js')), context);
  vm.runInContext(unmodule(read('agent-chat-rail.js')), context);
  vm.runInContext(unmodule(read('agent-chat-selection.js')), context);
  vm.runInContext(`${unmodule(read('agent-chat.js'))}\nglobalThis.AgentChat = AgentChat;globalThis.setChatDelivery = setChatDelivery;`, context);

  context.setChatDelivery(async (req) => {
    delivered.push(req);
    return typeof deliverResult === 'function' ? deliverResult(req) : deliverResult;
  });

  const createdChats = [];
  const mountPaneChat = (id) => {
    const p = {
      hostID: 'host',
      ws: 'workspace',
      id,
      key: `terminal:${id}`,
      ctx: 'root:/repo',
      agent: { run: 'run-1', engine: 'claude' },
      info: { alive: true },
      el: context.h('section'),
      head: context.h('header', context.h('div.acts')),
      host: context.h('div'),
      markSeen() {},
      flushOutbox() {},
      refit() {},
      focus() {},
    };
    p.el.append(p.head, p.host);
    document.body.append(p.el);
    const c = new context.AgentChat(p);
    c.visible = true;
    c.active = true;
    c.el.hidden = false;
    c.approvalsLoaded = true;
    c.resizeInput = () => {};
    c.schedulePoll = () => {};
    c.stage.getBoundingClientRect = () => ({ left: 0, top: 0, right: 800, bottom: 600, width: 800, height: 600 });
    c.scroller.getBoundingClientRect = () => ({ left: 0, top: 0, right: 800, bottom: 600, width: 800, height: 600 });
    c.scroller.scrollTop = 100;
    createdChats.push(c);
    return { pane: p, chat: c };
  };

  const { pane, chat } = mountPaneChat(paneId);
  const scrollCalls = [];
  chat.scroller.scrollTo = (opts) => {
    scrollCalls.push(opts);
    chat.scroller.scrollTop = opts.top;
  };

  const makeRange = (startNode, endNode, rect = { left: 120, right: 320, top: 200, bottom: 222, width: 200, height: 22 }) => {
    const r = {
      startContainer: startNode,
      endContainer: endNode,
      _rect: rect,
      intersectsNode: () => false,
      getBoundingClientRect() { return this._rect; },
      getClientRects() { return [this._rect]; },
      cloneRange() { return makeRange(this.startContainer, this.endContainer, this._rect); },
    };
    return r;
  };

  const selectInArticle = (article, text, rect) => {
    const body = article.querySelector('.sv-text');
    const leaf = body.querySelector('p')?.childNodes[0] || body.childNodes[0] || body;
    const range = makeRange(leaf, leaf, rect);
    selectionObj = {
      rangeCount: 1,
      isCollapsed: false,
      getRangeAt: () => range,
      toString: () => text,
      removeAllRanges() {
        removedRangesCount++;
        selectionObj = { rangeCount: 0, isCollapsed: true, toString: () => '', removeAllRanges() {} };
      },
    };
    return range;
  };

  const collapseSelection = () => {
    selectionObj = { rangeCount: 0, isCollapsed: true, toString: () => '', removeAllRanges() {} };
  };

  const flushFrames = () => {
    const fns = [...frames.values()];
    frames.clear();
    for (const fn of fns) fn();
  };

  t.after(() => {
    for (const c of createdChats) {
      if (!c.disposed) c.dispose();
    }
    assert.equal(timers.size, 0, 'no leaked timers after dispose');
    assert.equal(frames.size, 0, 'no leaked rAFs after dispose');
    assert.equal(observers.size, 0, 'no leaked observers after dispose');
    if (!sharedDom) {
      assert.equal([...document.listeners.values(), ...window.listeners.values()].flat().length, 0, 'no leaked document/window listeners after dispose');
    }
  });

  return {
    dom,
    document,
    window,
    dispatch: dom.dispatch,
    context,
    chat,
    pane,
    mountPaneChat,
    hl,
    timers,
    frames,
    observers,
    copied,
    delivered,
    scrollCalls,
    removedRangesCount: () => removedRangesCount,
    setDeliverResult: (r) => { deliverResult = r; },
    setPage: (next) => { chatPage = { ...chatPage, ...next }; },
    makeRange,
    selectInArticle,
    collapseSelection,
    flushFrames,
  };
}

test('floating selection bar triggers on pointer drag and keyboard selection, never steals focus, guards drag flicker and IME, and supports CSS Custom Highlight', async (t) => {
  const f = createChatFixture(t);
  await f.chat.load('latest');
  f.flushFrames();
  f.flushFrames();
  const bar = f.chat.selectionBar;
  assert.ok(bar, 'ChatSelectionBar mounted on AgentChat');
  assert.equal(bar.el.parentNode, f.chat.stage);
  assert.equal(bar.el.hidden, true);

  const msgs = f.chat.list.querySelectorAll('.chat-message');
  assert.equal(msgs.length, 3);
  const assistantMsg = msgs[1];

  // Focus starts on composer input; dragging to select MUST NOT steal focus.
  f.chat.input.focus();
  assert.equal(f.document.activeElement, f.chat.input);

  // Mid-drag selectionchange is suppressed while selecting === true.
  f.dispatch(f.chat.list, 'pointerdown', { button: 0 });
  const range = f.selectInArticle(assistantMsg, 'First paragraph about hot turns.');
  f.dispatch(f.document, 'selectionchange');
  assert.equal(bar.open, false);
  assert.equal(f.frames.size, 0);

  // Pointer release coalesces evaluation into 1 rAF and opens bar without stealing focus.
  f.dispatch(f.document, 'pointerup');
  assert.equal(f.frames.size, 1);
  f.flushFrames();
  assert.equal(bar.open, true);
  assert.equal(bar.el.hidden, false);
  assert.equal(bar.badge.textContent, '1');
  assert.equal(f.document.activeElement, f.chat.input, 'opening bar never steals focus (native Cmd+C remains intact)');
  assert.equal(f.hl.map.has('chat-selection-pending'), false, 'pending highlight stays off until input is interacted with');

  // Clicking bar input synchronously enables ::highlight(chat-selection-pending) BEFORE native selection collapses!
  f.dispatch(bar.input, 'pointerdown', { button: 0, pointerType: 'mouse' });
  assert.equal(f.hl.map.has('chat-selection-pending'), true, 'pending highlight paints before focus transfer');
  bar.input.focus();
  f.collapseSelection();
  f.dispatch(f.document, 'selectionchange');
  assert.equal(bar.open, true, 'bar stays open when native selection collapses due to bar input focus');

  // IME composition guard: Enter while composing + post-composition confirm does NOT submit!
  bar.input.value = '检查一下热轮次';
  f.dispatch(bar.input, 'compositionstart');
  f.dispatch(bar.input, 'keydown', { key: 'Enter', isComposing: true, keyCode: 229 });
  assert.equal(f.chat.attachments.length, 0);
  f.dispatch(bar.input, 'compositionend');
  // Unmarked redispatch of confirming Enter right after compositionend
  f.dispatch(bar.input, 'keydown', { key: 'Enter', isComposing: false, keyCode: 13 });
  assert.equal(f.chat.attachments.length, 0, 'WebKit post-composition Enter must not submit');
  f.dispatch(bar.input, 'keyup', { key: 'Enter' });
  f.flushFrames();

  // Real Enter submits the comment, clears native selection, closes bar, and registers anchor highlight!
  f.dispatch(bar.input, 'keydown', { key: 'Enter' });
  assert.equal(bar.open, false);
  assert.equal(bar.el.hidden, true);
  assert.equal(f.chat.attachments.length, 1);
  assert.equal(f.chat.attachments[0].kind, 'comment');
  assert.equal(f.chat.attachments[0].comment, '检查一下热轮次');
  assert.equal(f.chat.attachments[0].messageId, 'a1');
  assert.equal(f.chat.attachments[0].offset, 20);
  assert.equal(f.hl.map.has('chat-selection-pending'), false, 'pending highlight cleared on submit');
  assert.equal(f.hl.map.has('chat-comment-anchor'), true, 'anchor highlight registered for saved comment');
  assert.equal(f.hl.map.get('chat-comment-anchor').ranges.length, 1);

  // Keyboard selection (Shift+Arrow keyup + selectionchange) opens bar with badge "2".
  f.selectInArticle(msgs[2], 'Summary conclusion');
  f.dispatch(f.chat.list, 'keyup', { key: 'ArrowRight', shiftKey: true });
  f.flushFrames();
  assert.equal(bar.open, true);
  assert.equal(bar.badge.textContent, '2');

  // Submitting with empty comment input creates an excerpt-only comment!
  bar.submitBtn.click();
  assert.equal(bar.open, false);
  assert.equal(f.chat.attachments.length, 2);
  assert.equal(f.chat.attachments[1].comment, '');
  assert.equal(f.chat.attachments[1].excerpt, 'Summary conclusion');
  assert.equal(f.hl.map.get('chat-comment-anchor').ranges.length, 2);
});

test('floating bar copy button uses zero timers, Esc and outside-click dismiss cleanly, and .chat-quote stays 100% compatible', async (t) => {
  const f = createChatFixture(t);
  await f.chat.load('latest');
  const bar = f.chat.selectionBar;
  const msgs = f.chat.list.querySelectorAll('.chat-message');

  // Open bar via pointer selection
  f.dispatch(f.chat.list, 'pointerdown', { button: 0 });
  f.selectInArticle(msgs[1], 'hot turns');
  f.dispatch(f.document, 'pointerup');
  f.flushFrames();
  assert.equal(bar.open, true);

  // Copy button copies text with 0 timers, keeps bar open, and clears data-copied on animationend.
  bar.copyBtn.click();
  await Promise.resolve();
  assert.equal(f.timers.size, 0, 'copy feedback uses zero timers');
  assert.equal(f.copied.at(-1).text, 'hot turns');
  assert.equal(bar.copyBtn.dataset.copied, 'true');
  assert.equal(bar.open, true);
  f.dispatch(bar.copyBtn, 'animationend', { animationName: 'chat-copy-hold' });
  assert.equal(bar.copyBtn.dataset.copied, undefined);

  // Esc inside bar input closes bar and restores focus to scroller.
  bar.input.focus();
  f.dispatch(bar.input, 'keydown', { key: 'Escape' });
  assert.equal(bar.open, false);
  assert.equal(f.document.activeElement, f.chat.scroller);

  // Re-open bar, then click existing `.chat-quote` button: outside pointerdown closes bar
  // WITHOUT clearing native selection so `.chat-quote` snapshots the selected text!
  f.dispatch(f.chat.list, 'pointerdown', { button: 0 });
  f.selectInArticle(msgs[1], 'hot turns');
  f.dispatch(f.document, 'pointerup');
  f.flushFrames();
  assert.equal(bar.open, true);
  const removedBefore = f.removedRangesCount();
  const quoteBtn = msgs[1].querySelector('.chat-quote');
  f.dispatch(quoteBtn, 'pointerdown', { button: 0, pointerType: 'mouse' });
  assert.equal(bar.open, false, 'outside pointerdown closes floating bar');
  assert.equal(f.removedRangesCount(), removedBefore, 'outside pointerdown does NOT clear native selection');
  f.dispatch(quoteBtn, 'click', { detail: 1 });
  assert.equal(f.chat.attachments.length, 1);
  assert.equal(f.chat.attachments[0].kind, 'message');
  assert.ok(f.chat.attachments[0].text.includes('hot turns'));

  // Scroll event coalesces via rAF and hides bar when selection scrolls off-viewport.
  f.dispatch(f.chat.list, 'pointerdown', { button: 0 });
  const range = f.selectInArticle(msgs[1], 'hot turns', { left: 100, right: 200, top: 200, bottom: 220, width: 100, height: 20 });
  f.dispatch(f.document, 'pointerup');
  f.flushFrames();
  assert.equal(bar.open, true);
  // Simulate scrolling selection above the stage viewport
  bar.pendingRange._rect = { left: 100, right: 200, top: -60, bottom: -40, width: 100, height: 20 };
  f.dispatch(f.chat.scroller, 'scroll');
  assert.equal(f.frames.size, 1);
  f.flushFrames();
  assert.equal(bar.open, false, 'bar closes when scrolled out of stage viewport');
  void range;
});

test('dead or locked sessions degrade floating bar to copy-only and refuse adding comments', async (t) => {
  const f = createChatFixture(t);
  await f.chat.load('latest');
  const bar = f.chat.selectionBar;
  const msgs = f.chat.list.querySelectorAll('.chat-message');

  // Mark CLI dead/exited
  f.chat.applyLifecycle({ alive: false, exited: true, exitCode: 0 });
  f.chat.input.disabled = true;
  f.chat.updateComposer();

  f.dispatch(f.chat.list, 'pointerdown', { button: 0 });
  f.selectInArticle(msgs[1], 'historical text');
  f.dispatch(f.document, 'pointerup');
  f.flushFrames();

  assert.equal(bar.open, true);
  assert.equal(bar.el.dataset.readonly, 'true');
  assert.equal(bar.badge.hidden, true);
  assert.equal(bar.input.hidden, true);
  assert.equal(bar.submitBtn.hidden, true);
  assert.equal(bar.copyBtn.hidden, false);

  // Copy still works in dead session
  bar.copyBtn.click();
  await Promise.resolve();
  assert.equal(f.copied.at(-1).text, 'historical text');

  // Submit & addMessageComment refuse safely
  assert.equal(bar.submit(), false);
  assert.equal(f.chat.addMessageComment('historical text', { comment: 'no' }), false);
  assert.equal(f.chat.attachments.length, 0);
  assert.match(f.chat.notice.textContent, /请稍后添加评论/);
});

test('rendered comment attachment summaries never split emoji surrogate pairs', async (t) => {
  const f = createChatFixture(t);
  await f.chat.load('latest');
  const leaf = f.chat.list.querySelectorAll('.chat-message')[1].querySelector('.sv-text').childNodes[0];
  const excerpt = '😀'.repeat(41), note = '评'.repeat(58) + '😀尾';
  assert.equal(f.chat.addMessageComment(excerpt, { speaker: 'Claude' }, f.makeRange(leaf, leaf)), true);
  assert.equal(f.chat.addMessageComment('选段', { speaker: 'Claude', comment: note }, f.makeRange(leaf, leaf)), true);

  const chips = f.chat.attachmentList.querySelectorAll('.chat-attachment-comment');
  const rendered = [
    chips[0].querySelector('.chat-comment-excerpt-only').textContent,
    chips[1].querySelector('.chat-comment-note').textContent,
  ];
  const loneSurrogate = /(?:[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(?:^|[^\uD800-\uDBFF])[\uDC00-\uDFFF])/u;
  for (const text of rendered) assert.equal(loneSurrogate.test(text), false, 'rendered chip text must remain well-formed Unicode');
  assert.ok(f.chat.attachments[0].text.includes(excerpt), 'chip clipping leaves the excerpt payload intact');
  assert.ok(f.chat.attachments[1].text.includes(note), 'chip clipping leaves the comment payload intact');
});

test('multi-comment chips renumber 1..N on delete, locate source with zero-timer flash, support inline editing + focusout commit, send numbered payload, and recover on failed send', async (t) => {
  const f = createChatFixture(t);
  await f.chat.load('latest');
  const msgs = f.chat.list.querySelectorAll('.chat-message');
  const r1 = f.makeRange(msgs[0].querySelector('.sv-text').childNodes[0], msgs[0].querySelector('.sv-text').childNodes[0]);
  const r2 = f.makeRange(msgs[1].querySelector('.sv-text').childNodes[0], msgs[1].querySelector('.sv-text').childNodes[0]);
  const r3 = f.makeRange(msgs[2].querySelector('.sv-text').childNodes[0], msgs[2].querySelector('.sv-text').childNodes[0]);

  assert.equal(f.chat.addMessageComment('cache miss breakdown', { speaker: '你', comment: '看这里', messageId: 'u1', offset: 10 }, r1), true);
  assert.equal(f.chat.addMessageComment('hot turns', { speaker: 'Claude', comment: '删掉这一条', messageId: 'a1', offset: 20 }, r2), true);
  assert.equal(f.chat.addMessageComment('inline code', { speaker: 'Claude', comment: '', messageId: 'a2', offset: 30 }, r3), true);

  let chips = f.chat.attachmentList.querySelectorAll('.chat-attachment-comment');
  assert.equal(chips.length, 3);
  assert.deepEqual(chips.map((c) => c.dataset.commentIndex), ['1', '2', '3']);
  assert.deepEqual(chips.map((c) => c.querySelector('.chat-comment-badge').textContent), ['1', '2', '3']);
  assert.equal(chips[0].querySelector('.chat-comment-note').textContent, '看这里');
  assert.equal(chips[0].querySelector('.chat-comment-excerpt').textContent, '「cache miss breakdown」');
  assert.equal(chips[2].querySelector('.chat-comment-excerpt-only').textContent, '「inline code」');
  assert.equal(f.hl.map.get('chat-comment-anchor').ranges.length, 3);

  // Delete comment #2 -> remaining renumber to 1 and 2 automatically!
  chips[1].querySelector('.chat-attachment-comment-remove').click();
  chips = f.chat.attachmentList.querySelectorAll('.chat-attachment-comment');
  assert.equal(chips.length, 2);
  assert.deepEqual(chips.map((c) => c.dataset.commentIndex), ['1', '2']);
  assert.deepEqual(chips.map((c) => c.querySelector('.chat-comment-badge').textContent), ['1', '2']);
  assert.equal(chips[1].querySelector('.chat-attachment-comment-remove').getAttribute('aria-label'), '移除评论 2');
  assert.equal(f.hl.map.get('chat-comment-anchor').ranges.length, 2);

  // Clicking chip #2 locates source message a2 (smooth scroll + .chat-location + zero-timer flash) AND opens inline edit mode!
  f.chat.scroller.scrollTop = 100;
  msgs[2].getBoundingClientRect = () => ({ left: 0, top: 424, right: 600, bottom: 480, width: 600, height: 56 });
  chips[1].querySelector('.chat-attachment-comment-body').click();
  assert.equal(f.scrollCalls.length, 1);
  assert.equal(f.scrollCalls[0].top, 100 + (424 - 0 - 24));
  assert.equal(msgs[2].classList.contains('chat-location'), true);
  assert.equal(msgs[2].dataset.commentFlash, 'true');
  assert.equal(f.timers.size, 0, 'locate flash uses zero timers');
  f.dispatch(msgs[2], 'animationend', { animationName: 'chat-comment-flash' });
  assert.equal(msgs[2].dataset.commentFlash, undefined);

  // Verify inline edit mode DOM, IME guard, > 20 KiB budget guard, and Escape cancel
  let editChip = f.chat.attachmentList.querySelector('.chat-attachment-comment.is-editing');
  assert.ok(editChip);
  let editInput = editChip.querySelector('.chat-comment-edit');
  assert.equal(f.document.activeElement, editInput);
  editInput.value = '正在输入';
  f.dispatch(editInput, 'compositionstart');
  f.dispatch(editInput, 'keydown', { key: 'Enter', isComposing: true, keyCode: 229 });
  assert.ok(f.chat.attachmentList.querySelector('.is-editing'), 'IME Enter must not commit inline edit');
  f.dispatch(editInput, 'compositionend');
  f.dispatch(editInput, 'keydown', { key: 'Enter', isComposing: false, keyCode: 13 });
  assert.ok(f.chat.attachmentList.querySelector('.is-editing'), 'post-composition Enter must not commit inline edit');
  f.dispatch(editInput, 'keyup', { key: 'Enter' });
  f.flushFrames();
  editInput.value = '中'.repeat(7000);
  f.dispatch(editInput, 'keydown', { key: 'Enter' });
  assert.ok(f.chat.attachmentList.querySelector('.is-editing'), 'oversized edit keeps editor open');
  assert.match(f.chat.notice.textContent, /20 KiB/);
  editInput.value = '临时输入但取消';
  f.dispatch(editInput, 'keydown', { key: 'Escape' });
  assert.equal(f.chat.attachmentList.querySelector('.is-editing'), null);
  assert.equal(f.chat.attachments[1].comment, '', 'Escape leaves original comment untouched');

  // Re-open edit on chip #2 and save with Enter -> remaps anchor & updates chip & draft!
  f.chat.attachmentList.querySelectorAll('.chat-attachment-comment')[1].querySelector('.chat-attachment-comment-body').click();
  editChip = f.chat.attachmentList.querySelector('.chat-attachment-comment.is-editing');
  editInput = editChip.querySelector('.chat-comment-edit');
  editInput.value = '这里把 inline code 改名';
  f.dispatch(editInput, 'keydown', { key: 'Enter' });
  assert.equal(f.chat.attachmentList.querySelector('.is-editing'), null);
  assert.equal(f.chat.attachments[1].comment, '这里把 inline code 改名');
  assert.equal(f.hl.map.get('chat-comment-anchor').ranges.length, 2, 'anchor remapped to edited comment object');

  // Edit chip #1 and blur directly to Send button -> focusout commits silently without stealing focus!
  f.chat.attachmentList.querySelectorAll('.chat-attachment-comment')[0].querySelector('.chat-attachment-comment-body').click();
  editChip = f.chat.attachmentList.querySelector('.chat-attachment-comment.is-editing');
  editInput = editChip.querySelector('.chat-comment-edit');
  editInput.value = '先看这里（已更新）';
  f.dispatch(editChip, 'focusout', { relatedTarget: f.chat.sendBtn });
  assert.equal(f.chat.attachments[0].comment, '先看这里（已更新）');
  assert.equal(f.chat.attachmentList.querySelector('.is-editing'), null);

  // Clicking an off-page comment chip does not scroll/throw and still opens inline edit mode.
  const offPage = messageComment('off-page excerpt', { speaker: 'Claude', comment: '远端消息', messageId: 'missing-id', offset: 9999 }).quote;
  f.chat.attachments.push(offPage);
  f.chat.renderAttachments();
  const scrollBefore = f.scrollCalls.length;
  f.chat.attachmentList.querySelectorAll('.chat-attachment-comment')[2].querySelector('.chat-attachment-comment-body').click();
  assert.equal(f.scrollCalls.length, scrollBefore, 'off-page comment skips scrolling silently');
  assert.ok(f.chat.attachmentList.querySelector('.chat-attachment-comment.is-editing'));
  // Remove off-page chip for clean 2-comment send test
  f.chat.editingComment = null;
  f.chat.attachments = f.chat.attachments.slice(0, 2);
  f.chat.saveDraft();
  f.chat.renderAttachments();

  // Draft persistence across restoreDraft()
  f.chat.input.value = '请逐条处理';
  f.chat.saveDraft();
  f.chat.input.value = '';
  f.chat.attachments = [];
  f.chat.restoreDraft();
  assert.equal(f.chat.input.value, '请逐条处理');
  assert.equal(f.chat.attachments.length, 2);
  assert.equal(f.chat.attachments[0].comment, '先看这里（已更新）');
  assert.equal(f.chat.attachments[1].comment, '这里把 inline code 改名');
  // Re-register anchors on restored objects for failed-send anchor recovery test
  f.chat.selectionBar.registerCommentAnchor(f.chat.attachments[0], r1);
  f.chat.selectionBar.registerCommentAnchor(f.chat.attachments[1], r3);
  f.chat.renderAttachments();
  assert.equal(f.hl.map.get('chat-comment-anchor').ranges.length, 2);

  // Failed send (notSent: true) restores comment chips AND re-applies anchor highlights!
  f.setDeliverResult(() => ({ ok: false, notSent: true, error: 'temporary failure' }));
  await f.chat.send();
  assert.equal(f.delivered.length, 1);
  assert.ok(f.delivered[0].text.startsWith('请逐条处理\n\n以下是我对前面消息的 2 条划词评论：\n\n1. '));
  assert.ok(f.delivered[0].text.includes('评论：先看这里（已更新）'));
  assert.ok(f.delivered[0].text.includes('2. 以下引用自Claude 的聊天消息（选中片段）：'));
  assert.ok(f.delivered[0].text.includes('评论：这里把 inline code 改名'));
  assert.equal(f.chat.attachments.length, 2, 'failed send restores comment chips');
  assert.equal(f.hl.map.get('chat-comment-anchor').ranges.length, 2, 'failed send restores anchor highlights');

  // Successful send clears composer chips and clears CSS.highlights completely!
  f.setDeliverResult(() => ({ ok: true, delivered: true }));
  await f.chat.send();
  assert.equal(f.delivered.length, 2);
  assert.equal(f.chat.attachments.length, 0);
  assert.equal(f.hl.map.has('chat-comment-anchor'), false, 'successful send clears anchor highlights');
});

test('inline comment cap (10), total attachment cap (20), draft byte budget (20 KiB), multi-pane highlight aggregation, and lifecycle cleanup', async (t) => {
  const f1 = createChatFixture(t, { paneId: 'pane-1' });
  const peer = f1.mountPaneChat('pane-2');
  const chat2 = peer.chat;
  await f1.chat.load('latest');
  await chat2.load('latest');

  // Cap: max 10 inline comments
  const msg1 = f1.chat.list.querySelector('.chat-message');
  const leaf1 = msg1.querySelector('.sv-text').childNodes[0];
  for (let i = 0; i < MAX_INLINE_COMMENTS; i++) {
    assert.equal(f1.chat.addMessageComment(`snippet ${i}`, { speaker: 'Claude', comment: `c${i}` }, f1.makeRange(leaf1, leaf1)), true);
  }
  assert.equal(f1.chat.addMessageComment('eleventh', { speaker: 'Claude', comment: 'too many' }), false);
  assert.match(f1.chat.notice.textContent, /10 条划词评论/);

  // Inline comments and message quotes have independent caps, both bounded by total 20 attachments.
  f1.chat.attachments = Array.from({ length: 20 }, (_, i) => ({ label: `f${i}.txt`, text: `文件引用：@/tmp/f${i}.txt` }));
  assert.equal(f1.chat.addMessageComment('snippet', { speaker: 'Claude', comment: 'over 20' }), false);
  assert.match(f1.chat.notice.textContent, /20 个附件/);

  // Draft 20 KiB UTF-8 budget check
  f1.chat.attachments = [];
  f1.chat.input.value = '中'.repeat(6000);
  assert.equal(f1.chat.addMessageComment('x'.repeat(5000), { speaker: 'Claude', comment: 'y'.repeat(1000) }), false);
  assert.match(f1.chat.notice.textContent, /20 KiB/);

  // Multi-pane highlight aggregation (same module realm): pane 1 + pane 2 both have anchors;
  // disposing pane 2 preserves pane 1's anchor!
  f1.chat.input.value = '';
  f1.chat.attachments = [];
  assert.equal(f1.chat.addMessageComment('pane1', { speaker: 'Claude', comment: 'p1' }, f1.makeRange(leaf1, leaf1)), true);
  const msg2 = chat2.list.querySelector('.chat-message');
  const leaf2 = msg2.querySelector('.sv-text').childNodes[0];
  assert.equal(chat2.addMessageComment('pane2', { speaker: 'Claude', comment: 'p2' }, f1.makeRange(leaf2, leaf2)), true);
  assert.equal(f1.hl.map.get('chat-comment-anchor').ranges.length, 2);

  chat2.dispose();
  assert.equal(f1.hl.map.get('chat-comment-anchor').ranges.length, 1, 'disposing pane 2 preserves pane 1 highlight');

  // setActive(false) hides pane 1 highlight; setActive(true) restores it!
  f1.chat.setActive(false);
  assert.equal(f1.hl.map.has('chat-comment-anchor'), false);
  f1.chat.setActive(true);
  assert.equal(f1.hl.map.get('chat-comment-anchor').ranges.length, 1);

  // resetWindow() / invalidateSession() clears bar & highlights cleanly
  f1.chat.resetWindow();
  assert.equal(f1.hl.map.has('chat-comment-anchor'), false);
});

test('regression: touch taps, gutter drags, button clicks in list, right-edge re-open width, ultra-narrow clamp, and CSS hover contrast', async (t) => {
  // CSS hover contrast & copy-check specificity guard
  const css = fs.readFileSync(new URL('../../css/agent-chat.css', import.meta.url), 'utf8');
  assert.match(css, /\.chat-selection-submit:hover:not\(:disabled\)\s*\{[^}]*color:\s*var\(--primary-foreground\)/);
  assert.match(css, /\.chat-comment-edit-save:hover:not\(:disabled\)\s*\{[^}]*color:\s*var\(--primary-foreground\)/);
  assert.match(css, /\.chat-selection-copy:hover:not\(:disabled\):not\(\[data-copied="true"\]\)/);

  // Ultra-narrow clamp keeps submit button inside stage width instead of overflowing right
  const ultraNarrow = clampSelectionBarPosition({
    endRect: { left: 260, right: 300, top: 200, bottom: 220 },
    fullRect: { left: 260, right: 300, top: 200, bottom: 220 },
    stageRect: { left: 0, top: 0, width: 320, height: 500 },
    barWidth: 280,
    barHeight: 36,
    railRight: 54,
  });
  assert.equal(ultraNarrow.visible, true);
  assert.equal(ultraNarrow.left, 28);
  assert.ok(ultraNarrow.left + 280 <= 320);

  const f = createChatFixture(t);
  await f.chat.load('latest');
  const bar = f.chat.selectionBar;
  const msgs = f.chat.list.querySelectorAll('.chat-message');

  // Drag starting in .chat-scroll gutter suppresses mid-drag flicker and opens bar on pointerup
  f.dispatch(f.chat.scroller, 'pointerdown', { button: 0 });
  f.selectInArticle(msgs[1], 'hot turns');
  f.dispatch(f.document, 'selectionchange');
  assert.equal(bar.open, false);
  f.dispatch(f.document, 'pointerup');
  f.flushFrames();
  assert.equal(bar.open, true);

  // Clicking an interactive button inside .chat-list (.chat-copy) closes bar and does NOT re-open on pointerup
  const copyMsgBtn = msgs[1].querySelector('.chat-copy');
  f.dispatch(copyMsgBtn, 'pointerdown', { button: 0, pointerType: 'mouse' });
  assert.equal(bar.open, false);
  f.dispatch(f.document, 'pointerup');
  f.flushFrames();
  assert.equal(bar.open, false, 'clicking .chat-copy must not re-open dismissed selection bar');

  // Touch tap directly on submitBtn survives native selection collapse before click fires!
  f.dispatch(f.chat.list, 'pointerdown', { button: 0 });
  f.selectInArticle(msgs[1], 'touch selected');
  f.dispatch(f.document, 'pointerup');
  f.flushFrames();
  assert.equal(bar.open, true);
  f.dispatch(bar.submitBtn, 'pointerdown', { button: 0, pointerType: 'touch' });
  f.collapseSelection();
  f.dispatch(f.document, 'selectionchange');
  assert.equal(bar.open, true, 'touch tap on submitBtn must keep bar open until click fires');
  f.dispatch(f.document, 'pointerup', { pointerType: 'touch' });
  bar.submitBtn.click();
  assert.equal(bar.open, false);
  assert.equal(f.chat.attachments.length, 1);
  assert.equal(f.chat.attachments[0].excerpt, 'touch selected');

  // Touch drag-off without click clears interacting on rAF and closes bar when selection collapsed
  f.dispatch(f.chat.list, 'pointerdown', { button: 0 });
  f.selectInArticle(msgs[1], 'cancel touch');
  f.dispatch(f.document, 'pointerup');
  f.flushFrames();
  assert.equal(bar.open, true);
  f.dispatch(bar.copyBtn, 'pointerdown', { button: 0, pointerType: 'touch' });
  f.collapseSelection();
  f.dispatch(f.document, 'selectionchange');
  f.dispatch(f.document, 'pointerup', { pointerType: 'touch' });
  f.flushFrames();
  assert.equal(bar.open, false, 'cancelled touch pointer gesture closes bar cleanly');

  // position() resets style.left to 0px BEFORE measuring width so right-edge shrink-to-fit cannot squash bar
  let observedLeftDuringMeasure = null;
  bar.el.getBoundingClientRect = () => {
    observedLeftDuringMeasure = bar.el.style.left;
    return { left: 0, top: 0, right: 280, bottom: 36, width: 280, height: 36 };
  };
  bar.el.style.left = '508px';
  f.dispatch(f.chat.list, 'pointerdown', { button: 0 });
  f.selectInArticle(msgs[1], 'measure test', { left: 600, right: 760, top: 200, bottom: 222, width: 160, height: 22 });
  f.dispatch(f.document, 'pointerup');
  f.flushFrames();
  assert.equal(observedLeftDuringMeasure, '0px');
  assert.equal(bar.el.style.left, `${800 - 12 - 280}px`);
});

test('regression: inline edit switching/removal/send flush, near-bottom locate guard, streaming DOM disconnect, multi-pane isolation, and missing CSS.highlights', async (t) => {
  // Missing CSS.highlights / Highlight degrades with zero throws
  const fNoHl = createChatFixture(t, { paneId: 'pane-no-hl', noHighlightApi: true });
  await fNoHl.chat.load('latest');
  const mNoHl = fNoHl.chat.list.querySelectorAll('.chat-message');
  fNoHl.dispatch(fNoHl.chat.list, 'pointerdown', { button: 0 });
  fNoHl.selectInArticle(mNoHl[1], 'no highlight api');
  fNoHl.dispatch(fNoHl.document, 'pointerup');
  fNoHl.flushFrames();
  assert.equal(fNoHl.chat.selectionBar.open, true);
  fNoHl.dispatch(fNoHl.chat.selectionBar.input, 'pointerdown', { button: 0 });
  fNoHl.chat.selectionBar.input.value = 'graceful';
  fNoHl.chat.selectionBar.submitBtn.click();
  assert.equal(fNoHl.chat.attachments.length, 1);
  await fNoHl.chat.send();
  assert.equal(fNoHl.delivered.length, 1);

  // Full fixture for edit switching, removal, send flush, streaming disconnect & multi-pane isolation
  const f = createChatFixture(t, { paneId: 'pane-a' });
  const peer = f.mountPaneChat('pane-b');
  await f.chat.load('latest');
  await peer.chat.load('latest');
  const msgs = f.chat.list.querySelectorAll('.chat-message');
  const r1 = f.makeRange(msgs[0].querySelector('.sv-text').childNodes[0], msgs[0].querySelector('.sv-text').childNodes[0]);
  const r2 = f.makeRange(msgs[1].querySelector('.sv-text').childNodes[0], msgs[1].querySelector('.sv-text').childNodes[0]);
  assert.equal(f.chat.addMessageComment('first', { speaker: '你', comment: 'one', messageId: 'u1', offset: 10 }, r1), true);
  assert.equal(f.chat.addMessageComment('second', { speaker: 'Claude', comment: 'two', messageId: 'a1', offset: 20 }, r2), true);

  // Short non-scrollable chat: locating a comment keeps stuck=true and jump hidden!
  f.chat.scroller.scrollTop = 0;
  f.chat.scroller.scrollHeight = 400;
  f.chat.scroller.clientHeight = 600;
  f.chat.stuck = true;
  f.chat.jump.hidden = true;
  msgs[0].getBoundingClientRect = () => ({ left: 0, top: 24, right: 600, bottom: 80, width: 600, height: 56 });
  f.chat.attachmentList.querySelectorAll('.chat-attachment-comment')[0].querySelector('.chat-attachment-comment-body').click();
  assert.equal(f.chat.stuck, true);
  assert.equal(f.chat.jump.hidden, true);

  // Single-click from editing chip #1 to chip #2 saves chip #1 AND opens chip #2 for editing!
  let editInput = f.chat.attachmentList.querySelector('.chat-comment-edit');
  editInput.value = 'one-updated';
  const chip2Body = f.chat.attachmentList.querySelectorAll('.chat-attachment-comment')[1].querySelector('.chat-attachment-comment-body');
  chip2Body.click();
  assert.equal(f.chat.attachments[0].comment, 'one-updated', 'switching chips commits previous edit');
  editInput = f.chat.attachmentList.querySelector('.chat-comment-edit');
  assert.ok(editInput, 'chip #2 immediately enters edit mode on single click');
  assert.equal(editInput.value, 'two');

  // Removing chip #1 while editing chip #2 preserves chip #2's unsaved edit!
  editInput.value = 'two-updated';
  const chip1Remove = f.chat.attachmentList.querySelectorAll('.chat-attachment-comment')[0].querySelector('.chat-attachment-comment-remove');
  chip1Remove.click();
  assert.equal(f.chat.attachments.length, 1);
  assert.equal(f.chat.attachments[0].comment, 'two-updated', 'removing another chip preserves active edit');

  // Early return in send() while editing a comment chip (e.g. slash command + attachments)
  // flushes the edit, unbinds IME, and re-renders the chip out of .is-editing so it stays interactive!
  f.chat.attachmentList.querySelector('.chat-attachment-comment-body').click();
  editInput = f.chat.attachmentList.querySelector('.chat-comment-edit');
  assert.ok(editInput);
  editInput.value = 'flushed-before-early-return';
  f.chat.input.value = '/help';
  await f.chat.send();
  assert.equal(f.delivered.length, 0, 'slash + attachment refuses send');
  assert.match(f.chat.notice.textContent, /斜杠命令不能携带附件或引用/);
  assert.equal(f.chat.attachments[0].comment, 'flushed-before-early-return', 'edit committed before early return');
  assert.equal(f.chat.attachmentList.querySelector('.is-editing'), null, 'chip exited .is-editing DOM state');
  assert.equal(f.chat.unbindCommentEditIme, null, 'IME guard unbound on early return');
  // Chip remains clickable to re-enter edit mode cleanly!
  f.chat.attachmentList.querySelector('.chat-attachment-comment-body').click();
  editInput = f.chat.attachmentList.querySelector('.chat-comment-edit');
  assert.ok(editInput, 'chip can re-enter edit mode after send early return');
  assert.equal(editInput.value, 'flushed-before-early-return');
  f.chat.input.value = '';

  // Invoking send() directly while editing flushes the active edit before serializing payload!
  editInput.value = 'flushed-on-send';
  await f.chat.send();
  assert.equal(f.delivered.length, 1);
  assert.ok(f.delivered[0].text.includes('评论：flushed-on-send'));

  // Multi-pane selectionchange isolation: selecting inside pane B does NOT schedule rAF on pane A
  const peerMsg = peer.chat.list.querySelectorAll('.chat-message')[1];
  f.frames.clear();
  peer.chat.selectionBar.selecting = true;
  f.selectInArticle(peerMsg, 'pane b text');
  f.dispatch(f.document, 'selectionchange');
  assert.equal(f.frames.size, 0, 'selection inside pane B must not schedule rAF on pane A');
  peer.chat.selectionBar.selecting = false;

  // Streaming DOM replacement disconnects old text node -> onItemsChanged clears stale anchor highlight
  const streamingLeaf = msgs[1].querySelector('.sv-text').childNodes[0];
  assert.equal(f.chat.addMessageComment('stream target', { speaker: 'Claude', comment: 'live', messageId: 'a1', offset: 20 }, f.makeRange(streamingLeaf, streamingLeaf)), true);
  assert.equal(f.hl.map.get('chat-comment-anchor').ranges.length, 1);
  streamingLeaf.remove();
  f.chat.selectionBar.onItemsChanged();
  assert.equal(f.hl.map.has('chat-comment-anchor'), false, 'detached Range dropped from CSS.highlights on DOM update');

  // resetWindow() while editing a comment chip clears .is-editing DOM cleanly so the chip stays clickable.
  f.chat.attachmentList.querySelector('.chat-attachment-comment-body').click();
  assert.ok(f.chat.attachmentList.querySelector('.chat-attachment-comment.is-editing'));
  f.chat.resetWindow();
  assert.equal(f.chat.attachmentList.querySelector('.is-editing'), null, 'resetWindow exits .is-editing DOM state');
  assert.equal(f.chat.unbindCommentEditIme, null);
  f.chat.attachmentList.querySelector('.chat-attachment-comment-body').click();
  assert.ok(f.chat.attachmentList.querySelector('.chat-attachment-comment.is-editing'), 'chip remains interactive after resetWindow');
});

