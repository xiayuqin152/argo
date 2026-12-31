// Stage 3 unit & VM tests: ChatRail + cmdblocks delegation, Persona-style
// Chat images (composer, user bubbles, assistant Markdown/trailing, tool &
// turn strips), immediate send/steer + inline queue strip, and automatic
// .chat-pending receipt reconciliation.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { File } from 'node:buffer';
import { createDOM } from './support/overlay-dom.mjs';
import * as agentReply from '../../js/agent-reply.js';
import * as delivery from '../../js/delivery-model.js';
import * as receipts from '../../js/agent-chat-model.js';
import * as ime from '../../js/ime.js';
import * as tools from '../../js/agent-chat-tools-model.js';
import * as quotes from '../../js/agent-chat-quote.js';
import * as railModel from '../../js/agentrail-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { parseMarkdown } from '../../js/markdown-model.js';
import { chatSourceFile } from '../../js/chat-source-links-model.js';
import { messageQuote } from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';
import { checkFiles, safeForTerminal, mention, hasFiles, isVscodeDrag, vscodePaths } from '../../js/drop-format.js';
import { pastedImages, unsupportedImagesText } from '../../js/clip-model.js';
import { isRemoteDrag, readRemoteDrag } from '../../js/xfer-format.js';
import { isImage, fileURL, extractChatImagePaths, chatImageURL, unwrapPastedContent, stripNativeImagePlaceholders } from '../../js/images-model.js';
import { setHostDirectory, setActiveHost, SELF_HOST } from '../../js/host-client.js';
import { installCommandBlocks } from '../../js/cmdblocks.js';

const read = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const unmodule = (text) => text.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const section = (text, from, to) => {
  const a = text.indexOf(from), b = text.indexOf(to, a);
  assert.ok(a >= 0 && b > a, from);
  return text.slice(a, b);
};
const util = read('util.js');
const helpers = unmodule(section(util, 'export function h(', '// put(el,'))
  + section(util, 'function listen(', '\nconst OPAQUE')
  + unmodule(section(util, 'export class Emitter', '\nexport const bus'));
const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(setImmediate); };

function chatFixture(t, { managed = true, engine = 'claude', hostID = SELF_HOST, isMac = false } = {}) {
  const dom = createDOM(), { document, window, Node } = dom;
  Node.prototype.insertBefore = function (node, before) {
    if (node === before) return node;
    node.remove();
    const at = before == null ? this.childNodes.length : this.childNodes.indexOf(before);
    assert.ok(at >= 0);
    this.childNodes.splice(at, 0, node); node.parentNode = this; return node;
  };
  Node.prototype.replaceWith = function (node) { this.parentNode.insertBefore(node, this); this.remove(); };
  Node.prototype.after = function (node) { this.parentNode.insertBefore(node, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null); };
  Object.defineProperty(Node.prototype, 'ownerDocument', { get: () => document });
  Object.defineProperty(Node.prototype, 'childElementCount', { get() { return this.children.length; } });
  document.head = document.createElement('head'); document.prepend(document.head);
  document.getSelection = () => null;
  document.hasFocus = () => true;
  window.localStorage = dom.storage;

  const timers = new Map(), timerDelays = new Map(), frames = new Map(), observers = new Set();
  const copied = [], openedImages = [], openedImageCalls = [], delivered = [], openQueueCalls = [], setQueuedCalls = [];
  const createdBlobs = [], revokedBlobs = [];
  let clockID = 0, attemptSeq = 0, blobSeq = 0, seenCalls = 0, nowMs = 1_700_000_000_000;

  class Observer {
    constructor(fn) { this.fn = fn; observers.add(this); }
    observe() {}
    disconnect() { observers.delete(this); }
  }
  const run = managed ? 'run-1' : '';
  const cards = new Map();
  if (managed) cards.set(run, { run, engine, state: 'done', queued: 0 });

  let userTurnsResponse = { notModified: false, etag: '"ut-1"', data: { userTurns: [] } };
  let queueResponse = { run, state: 'done', items: [], later: [], sent: [], sentOffsets: {} };
  let boundaryEnd = 0;
  let chatPage = { identity: { ...(managed ? { run } : {}), engine, session: 'sess-1' }, source: 'src-1', items: [], start: 0, end: 0, newer: false };
  const apiCalls = { userTurns: [], queue: [], sendQueued: [], flushQueue: [], withdrawQueued: [], chat: [] };

  const api = {
    async terminalChat(id, query = {}) {
      apiCalls.chat.push({ id, query });
      if (query.identity) return { identity: chatPage.identity, end: boundaryEnd };
      if ('after' in query) return structuredClone({ ...chatPage, items: [], start: chatPage.end });
      return structuredClone(chatPage);
    },
    async terminalUserTurns(id, query = {}, opts = {}) {
      apiCalls.userTurns.push({ id, query, etag: opts.conditional?.etag });
      if (typeof userTurnsResponse === 'function') return userTurnsResponse(id, query, opts);
      return structuredClone(userTurnsResponse);
    },
    async agentApprovals() { return { items: [] }; },
    async pasteImage(file) { return { path: `/state/uploads/2026-12-06/abc/${file.name || 'img.png'}` }; },
    async upload(form) {
      const f = form.get('file');
      return [{ path: `/state/uploads/2026-12-06/abc/${f?.name || 'doc.txt'}` }];
    },
    async queue(r, opts = {}) {
      apiCalls.queue.push({ run: r, signal: opts.signal });
      return typeof queueResponse === 'function' ? queueResponse(r, opts) : structuredClone(queueResponse);
    },
    async sendQueued(r, id) {
      apiCalls.sendQueued.push({ run: r, id });
      queueResponse = {
        ...queueResponse,
        items: (queueResponse.items || []).filter((x) => x.id !== id),
        sent: [...(queueResponse.sent || []), id],
        sentOffsets: { ...(queueResponse.sentOffsets || {}), [id]: boundaryEnd },
      };
      return { delivered: true, queue: structuredClone(queueResponse) };
    },
    async flushQueue(r) {
      apiCalls.flushQueue.push({ run: r });
      const ids = (queueResponse.items || []).map((x) => x.id);
      queueResponse = {
        ...queueResponse,
        items: [],
        sent: [...(queueResponse.sent || []), ...ids],
        sentOffsets: { ...(queueResponse.sentOffsets || {}), ...Object.fromEntries(ids.map((i) => [i, boundaryEnd])) },
      };
      return { delivered: true, queue: structuredClone(queueResponse) };
    },
    async withdrawQueued(r, id) {
      apiCalls.withdrawQueued.push({ run: r, id });
      queueResponse = {
        ...queueResponse,
        items: (queueResponse.items || []).filter((x) => x.id !== id),
        later: (queueResponse.later || []).filter((x) => x.id !== id),
      };
      return { queue: structuredClone(queueResponse) };
    },
  };

  class FakeURL extends URL {
    static createObjectURL(file) {
      const u = `blob:http://127.0.0.1/blob-${++blobSeq}`;
      createdBlobs.push({ url: u, name: file?.name });
      return u;
    }
    static revokeObjectURL(u) { revokedBlobs.push(u); }
  }
  const FakeDate = { now: () => nowMs };

  let deliverResult = () => ({ ok: true, delivered: true });
  const context = vm.createContext({
    ...dom, ...delivery, ...agentReply, ...receipts, ...ime, ...tools, ...quotes, ...railModel,
    checkFiles, safeForTerminal, mention, hasFiles, isVscodeDrag, vscodePaths,
    pastedImages, unsupportedImagesText, isRemoteDrag, readRemoteDrag,
    isImage, fileURL, extractChatImagePaths, chatImageURL, unwrapPastedContent, stripNativeImagePlaceholders,
    ChatWindow, parseMarkdown, chatSourceFile, messageQuote, MAX_CODE_CONTEXTS,
    console, AbortController, FormData, TextEncoder, Map, URL: FakeURL, Date: FakeDate,
    IntersectionObserver: Observer, ResizeObserver: Observer,
    activeHostID: () => hostID, visiblePane: () => true, apiFor: () => api,
    approvalSnapshotVersion: () => 0,
    app: { wsId: 'workspace', home: '/home/tester', agents: { bound: () => cards } },
    isMac, asset: (v) => v,
    newAttemptID: () => `att-${++attemptSeq}`, LINK_WAIT_MS: 0,
    setTimeout: (fn, ms = 0) => { const id = ++clockID; timers.set(id, fn); timerDelays.set(id, ms); return id; },
    clearTimeout: (id) => { timers.delete(id); timerDelays.delete(id); },
    requestAnimationFrame: (fn) => { const id = ++clockID; frames.set(id, fn); return id; },
    cancelAnimationFrame: (id) => frames.delete(id),
    openLocalPath() {}, openExternal() {},
    copyText: (text, msg) => copied.push({ text, msg }),
    toast() {},
    viewImage: async (file, opts) => { openedImages.push(file); openedImageCalls.push({ file, opts }); },
  });
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter();globalThis.icon = () => h('span');`, context);
  vm.runInContext(unmodule(read('session-markdown.js')), context);
  vm.runInContext(unmodule(read('agent-chat-tools.js')), context);
  vm.runInContext(unmodule(read('agent-chat-navigation.js')), context);
  vm.runInContext(unmodule(read('agent-chat-rail.js')), context);
  vm.runInContext(`${unmodule(read('agent-chat.js'))}\nglobalThis.AgentChat = AgentChat;globalThis.setChatDelivery = setChatDelivery;`, context);
  context.setChatDelivery(async (req) => {
    delivered.push(req);
    return typeof deliverResult === 'function' ? deliverResult(req) : deliverResult;
  }, {
    openQueue: (r, opts) => openQueueCalls.push(opts ? [r, opts] : r),
    setQueued: (...args) => setQueuedCalls.push(args),
  });

  const pane = {
    hostID, ws: 'workspace', id: 'term-1', key: 'terminal:term-1', ctx: 'root:/repo',
    agent: managed ? { run, engine } : null,
    info: managed ? {} : { unmanaged: { engine, state: 'done', session: { id: 'sess-1' } } },
    el: context.h('section'), head: context.h('header', context.h('div.acts')), host: context.h('div'),
    markSeen() { seenCalls++; }, flushOutbox() {}, refit() {}, focus() {},
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);

  const chat = new context.AgentChat(pane);
  chat.visible = true;
  chat.active = true;
  chat.el.hidden = false;
  chat.approvalsLoaded = true;
  chat.resizeInput = () => {};
  chat.schedulePoll = () => {};

  t.after(() => {
    if (!chat.disposed) chat.dispose();
    assert.equal(timers.size, 0, 'all timers cleaned up on dispose');
    assert.equal(frames.size, 0, 'all rAFs cleaned up on dispose');
    assert.equal(observers.size, 0, 'all observers disconnected on dispose');
    assert.equal([...document.listeners.values(), ...window.listeners.values()].flat().length, 0, 'all document/window listeners removed on dispose');
  });

  return {
    ...dom, context, chat, pane, api, apiCalls, cards, timers, timerDelays, frames, copied, openedImages, openedImageCalls,
    delivered, openQueueCalls, setQueuedCalls, createdBlobs, revokedBlobs,
    seenCalls: () => seenCalls,
    setNow: (ms) => { nowMs = ms; },
    setBoundaryEnd: (n) => { boundaryEnd = n; },
    setDeliverResult: (r) => { deliverResult = r; },
    setUserTurns: (r) => { userTurnsResponse = r; },
    setQueue: (q) => { queueResponse = q; },
    setPage: (items, extra = {}) => {
      chatPage = {
        identity: { ...(managed ? { run } : {}), engine, session: 'sess-1' },
        source: 'src-1',
        items,
        start: items[0]?.offset || 0,
        end: (items.at(-1)?.offset || 0) + 100,
        newer: false,
        ...extra,
      };
      boundaryEnd = chatPage.end;
    },
    flushTimers: () => {
      const fns = [...timers.values()];
      timers.clear();
      timerDelays.clear();
      for (const fn of fns) fn();
    },
    flushFrames: () => {
      const fns = [...frames.values()];
      frames.clear();
      for (const fn of fns) fn();
    },
  };
}

test('ChatRail loads user turns with ETag, falls back cleanly, supports preview copy/insert, jump & cmdblocks step', async (t) => {
  const f = chatFixture(t, { managed: true });
  const items = [
    { id: 'u1:0', offset: 50, type: 'message', role: 'user', text: '', images: [{ index: 0, type: 'image/png', width: 64, height: 64 }] },
    { id: 'u1:1', offset: 50, type: 'message', role: 'user', text: 'first prompt' },
    { id: 'a1', offset: 100, type: 'message', role: 'assistant', text: 'answer one' },
    { id: 'u2:0', offset: 200, type: 'message', role: 'user', text: 'second prompt' },
    { id: 'a2', offset: 300, type: 'message', role: 'assistant', text: 'answer two' },
  ];
  f.setUserTurns((_id, _q, opts) => {
    if (opts?.conditional?.etag === '"ut-1"') return { notModified: true, etag: '"ut-1"', data: opts.conditional.data };
    return {
      notModified: false,
      etag: '"ut-1"',
      data: {
        userTurns: [
          { id: 'u0:0', nativeId: 'u0', offset: 0, text: 'older off-page turn', answer: 'Off-page **assistant** reply excerpt.', by: 'argo', reason: 'error_resume', error: '503' },
          { id: 'u1:1', nativeId: 'u1', offset: 50, text: 'first prompt', answer: 'server answer one' },
          { id: 'u2:0', nativeId: 'u2', offset: 200, text: 'second prompt', answer: 'server answer two' },
        ],
      },
    };
  });
  f.setPage(items);
  await f.chat.load('latest');
  await flush();

  const rail = f.chat.rail;
  assert.ok(rail, 'ChatRail is mounted on AgentChat');
  assert.equal(rail.el.parentNode, f.chat.stage, 'ChatRail mounts inside .chat-stage');
  assert.equal(rail.el.dataset.state, 'available');
  assert.equal(rail.turns.length, 3);
  assert.equal(rail.shown.length, 3);
  assert.equal(f.apiCalls.userTurns.length, 1);
  assert.equal(f.apiCalls.userTurns[0].query.session, 'sess-1');

  // Argo auto-turn tick gets .argo class, .argo-tag preview, and off-page turn.answer excerpt.
  const ticks = rail.el.querySelectorAll('.agent-rail-tick');
  assert.equal(ticks[0].classList.contains('argo'), true);
  f.dispatch(ticks[0].querySelector('.bar'), 'pointerover', { relatedTarget: null });
  assert.equal(rail.activeIndex, 0);
  assert.match(rail.preview.textContent, /Argo 自动续跑.*503/);
  assert.equal(rail.preview.querySelector('.chat-rail-card-excerpt')?.textContent, 'Off-page assistant reply excerpt.');

  // Preview Copy & Insert icon buttons (exact aria-labels) + live assistant answer excerpt.
  f.dispatch(ticks[1], 'focusin');
  assert.equal(rail.focusIndex, 1);
  assert.equal(rail.preview.querySelector('.chat-rail-card-title')?.textContent, 'first prompt');
  assert.equal(rail.preview.querySelector('.chat-rail-card-excerpt')?.textContent, 'answer one');
  const btns = rail.preview.querySelectorAll('button.agent-rail-act');
  btns.find((b) => b.getAttribute('aria-label') === '复制全文').click();
  assert.equal(f.copied.at(-1).text, 'first prompt');
  btns.find((b) => b.getAttribute('aria-label') === '放进输入框').click();
  assert.equal(f.chat.input.value, 'first prompt');
  assert.equal(rail.preview.hidden, true);

  // Clicking an in-DOM merged user bubble scrolls synchronously and highlights without network.
  const beforeChatCalls = f.apiCalls.chat.length;
  let highlighted = null;
  f.chat.navigation.highlight = (node, q) => { highlighted = { id: node.dataset.id, q }; };
  f.dispatch(ticks[1].querySelector('.bar'), 'click', { detail: 0 });
  assert.equal(f.apiCalls.chat.length, beforeChatCalls, 'in-DOM jump avoids network');
  assert.deepEqual(highlighted, { id: 'u1:1', q: '' });

  // Clicking an off-page turn delegates to locateMessage.
  const located = [];
  f.chat.locateMessage = async (loc, q) => located.push({ loc, q });
  await rail.activate(0);
  assert.deepEqual(JSON.parse(JSON.stringify(located)), [{ loc: { id: 'u0:0', offset: 0 }, q: '' }]);

  // cmdblocks.js delegates prevCommand/nextCommand to p.chat.rail when chat.active is true.
  const cmds = new Map();
  const paneMock = { chat: { active: true, rail }, rail: { navigable: () => true, step: () => 'term-rail' }, blocks: { jump: () => 'blocks', hasTarget: () => false, current: () => null } };
  installCommandBlocks({
    register: (id, def) => cmds.set(id, def),
    focused: () => paneMock,
    isMac: true,
    toast: (msg) => msg,
  });
  assert.equal(cmds.get('prevCommand').enabled(), true);
  assert.equal(cmds.get('prevCommand').run(), true, 'at index 0 or stepping uses ChatRail');
  assert.equal(cmds.get('nextCommand').run(), true);
  // When chat is inactive, delegates to terminal rail.
  paneMock.chat.active = false;
  assert.equal(cmds.get('prevCommand').run(), true);
  await flush();

  // Passive scroll listener schedules rAF and marks seen on wheel/touchmove.
  const beforeSeen = f.seenCalls();
  f.dispatch(f.chat.scroller, 'wheel');
  f.dispatch(f.chat.scroller, 'touchmove');
  assert.equal(f.seenCalls(), beforeSeen + 2, 'wheel/touchmove on .chat-scroll marks pane seen');
  assert.equal(f.frames.size, 0);
  f.dispatch(f.chat.scroller, 'scroll');
  assert.equal(f.frames.size, 1, 'scroll coalesces via rAF');
  f.flushFrames();
  assert.equal(f.frames.size, 0);
});

test('Persona-style Chat images: composer blob previews, VS Code drop, user bubbles, assistant Markdown/trailing, tool & turn strips, offline fallback', async (t) => {
  const f = chatFixture(t, { managed: true });
  f.setPage([]);
  await f.chat.load('latest');

  // 1. Composer addFiles creates blob preview, stores native image path with image: true (ZERO <attached_images>), and prunes on removal.
  const pngFile = new File(['png fixture bytes'], 'shot.png', { type: 'image/png' });
  await f.chat.addFiles([pngFile]);
  assert.equal(f.chat.attachments.length, 1);
  assert.deepEqual(Object.keys(f.chat.attachments[0]).sort(), ['image', 'label', 'text', 'title']);
  assert.equal(f.chat.attachments[0].image, true);
  assert.equal(f.chat.attachments[0].text, f.chat.attachments[0].title);
  assert.doesNotMatch(f.chat.attachments[0].text, /<attached_images>/);
  assert.equal(f.createdBlobs.length, 1);
  const thumb = f.chat.attachmentList.querySelector('.chat-attachment.chat-attachment-image');
  assert.ok(thumb, 'image attachment renders square thumbnail tile');
  assert.equal(thumb.querySelector('img').getAttribute('src'), f.createdBlobs[0].url);
  // Both preview and remove buttons preventDefault on mousedown so composer stays focused, and remove renders icon rather than raw '×'.
  const previewBtn = thumb.querySelector('.chat-attachment-preview');
  const removeBtn = thumb.querySelector('.chat-attachment-remove');
  assert.equal(removeBtn.textContent, '', 'remove button renders icon glyph instead of raw text ×');
  assert.equal(removeBtn.children.length, 1);
  assert.equal(f.dispatch(previewBtn, 'mousedown').defaultPrevented, true);
  assert.equal(f.dispatch(removeBtn, 'mousedown').defaultPrevented, true);
  // Clicking preview button opens viewImage.
  previewBtn.click();
  assert.equal(f.openedImages.at(-1).url, f.createdBlobs[0].url);
  // Removing attachment revokes blob URL when not referenced by pending receipts.
  removeBtn.click();
  assert.equal(f.chat.attachments.length, 0);
  assert.deepEqual(f.revokedBlobs, [f.createdBlobs[0].url]);

  // 2. VS Code drop classifies raster images (.png/.jpg/.gif/.webp) as native image: true with fileURL preview, while .svg stays 文件引用：.
  f.dispatch(f.chat.composer, 'drop', {
    dataTransfer: {
      types: ['application/vnd.code.uri-list'],
      files: [],
      getData: (k) => (k === 'application/vnd.code.uri-list' ? 'file:///repo/assets/diagram.png\nfile:///repo/assets/logo.svg' : ''),
    },
  });
  assert.equal(f.chat.attachments.length, 2);
  assert.equal(f.chat.attachments[0].image, true);
  assert.equal(f.chat.attachments[0].text, '/repo/assets/diagram.png');
  assert.equal(f.chat.attachments[1].image, undefined);
  assert.equal(f.chat.attachments[1].text, '文件引用：@/repo/assets/logo.svg');
  const droppedImg = f.chat.attachmentList.querySelector('.chat-attachment.chat-attachment-image img');
  assert.ok(droppedImg && droppedImg.getAttribute('src').includes('/api/image?'));
  f.chat.attachments = [];
  f.chat.renderAttachments();

  // 3. User bubbles (native merged + extracted path), assistant inline Markdown + trailing image, tool_result images & Read imagePath turn strip.
  const items = [
    // Merged Claude user record: native image block (u1:0) + caption + boilerplate attachment line (u1:1)
    { id: 'u1:0', offset: 100, type: 'message', role: 'user', cwd: '/repo', text: '', images: [{ index: 0, type: 'image/png', width: 200, height: 120 }] },
    { id: 'u1:1', offset: 100, type: 'message', role: 'user', cwd: '/repo', text: '请用 Read查看图片：@/tmp/extra.png\n帮我看这两张图' },
    // Tool 1: Read with native tool_result raster image
    { id: 'c1', call: 'c1', offset: 200, type: 'tool', name: 'Read', cwd: '/repo', text: JSON.stringify({ file_path: '/repo/chart.png' }) },
    { id: 'r1', call: 'c1', offset: 250, type: 'result', text: '', images: [{ index: 0, type: 'image/png', width: 320, height: 180 }] },
    // Tool 2: Read image-only without native result images (falls back to imagePath)
    { id: 'c2', call: 'c2', offset: 300, type: 'tool', name: 'Read', cwd: '/repo', text: JSON.stringify({ file_path: 'docs/arch.webp' }) },
    { id: 'r2', call: 'c2', offset: 350, type: 'result', text: '' },
    // Assistant message with inline Markdown image (local) + remote image (blocked) + prose/code path mentions (must NOT be scraped!) + native image
    { id: 'a1', offset: 400, type: 'message', role: 'assistant', cwd: '/repo', text: '内联图：![架构](docs/arch.webp)\n远端图：![remote](https://evil.example/a.png)\n示例 `@/path/paste-*.png` 另见 /tmp/prose-only.jpg', images: [{ path: '/tmp/native-extra.jpg' }, { path: '/repo/docs/arch.webp' }] },
    // Image-only user bubble (hides empty .chat-message-content)
    { id: 'u2:0', offset: 500, type: 'message', role: 'user', cwd: '/repo', text: '', images: [{ index: 0, type: 'image/jpeg', width: 100, height: 100 }] },
  ];
  f.setPage(items);
  await f.chat.load('latest');

  // Verify merged user bubble: 2 thumbnails (Mode A item=u1:0&index=0 + Mode B path=/tmp/extra.png), boilerplate line stripped, raw text preserved for copy!
  const userNodes = f.chat.list.querySelectorAll('.chat-message[data-role="user"]');
  assert.equal(userNodes.length, 2);
  const u1Imgs = userNodes[0].querySelectorAll('.chat-message-images img');
  assert.equal(u1Imgs.length, 2);
  assert.match(u1Imgs[0].getAttribute('src'), /item=u1%3A0&index=0/);
  assert.match(u1Imgs[1].getAttribute('src'), /path=%2Ftmp%2Fextra\.png/);
  assert.doesNotMatch(userNodes[0].querySelector('.chat-message-content').textContent, /请用 Read查看图片/);
  assert.match(userNodes[0].querySelector('.chat-message-content').textContent, /帮我看这两张图/);
  assert.match(userNodes[0]._msgText, /请用 Read查看图片/, 'raw text kept for copy/quote');
  assert.deepEqual(userNodes[0]._chatIds, ['u1:0', 'u1:1']);

  // Verify image-only user bubble hides empty .chat-message-content.
  assert.equal(userNodes[1].querySelector('.chat-message-content').hidden, true);
  assert.equal(userNodes[1].querySelectorAll('.chat-message-images img').length, 1);

  // Verify turn-level .chat-turn-images sits between the single process and assistant message, deduplicated (2 unique tool images).
  const turnBody = f.chat.list.querySelector('.chat-turn-body');
  const stripIdx = turnBody.children.findIndex((el) => el.classList.contains('chat-turn-images'));
  const actIdx = turnBody.children.findIndex((el) => el.classList.contains('chat-process'));
  const msgIdx = turnBody.children.findIndex((el) => el.classList.contains('chat-message'));
  assert.ok(actIdx >= 0 && stripIdx === actIdx + 1 && msgIdx === stripIdx + 1, 'turn images strip sits between activity and reply');
  assert.equal(turnBody.children[stripIdx].querySelectorAll('img').length, 2);

  // Verify Read tool bodies render images instead of "工具已返回，没有文本输出".
  const readsDetails = turnBody.querySelector('.chat-tool');
  readsDetails.open = true;
  f.dispatch(readsDetails, 'toggle');
  const readTools = [...readsDetails.querySelector('.chat-read-run').children];
  assert.equal(readTools.length, 2);
  for (const rt of readTools) {
    rt.open = true;
    f.dispatch(rt, 'toggle');
    assert.equal(rt.querySelectorAll('.chat-tool-images img').length, 1);
    assert.equal(rt.querySelector('.chat-tool-empty'), null, 'image Read result must not say 没有文本输出');
  }

  // Verify assistant message: inline Markdown image rendered (local only, remote blocked), trailing strip ONLY projects native it.images (deduped against inline, never scraping prose/code paths!).
  const asst = f.chat.list.querySelector('.chat-message[data-role="assistant"]');
  const mdImgs = asst.querySelectorAll('.chat-md-image img');
  assert.equal(mdImgs.length, 1, 'only safe local Markdown image renders');
  assert.match(mdImgs[0].getAttribute('src'), /path=%2Frepo%2Fdocs%2Farch\.webp/);
  const trailingImgs = asst.querySelectorAll('.chat-message-images img');
  assert.equal(trailingImgs.length, 1, 'trailing strip projects only native it.images deduped against inline Markdown');
  assert.match(trailingImgs[0].getAttribute('src'), /path=%2Ftmp%2Fnative-extra\.jpg/);

  // Clicking inline image opens viewImage; img error turns tile into quiet .chat-image-failed icon glyph.
  asst.querySelector('.chat-md-image').click();
  assert.match(f.openedImages.at(-1).url, /arch\.webp/);
  f.dispatch(mdImgs[0], 'error');
  const failedMd = asst.querySelector('.chat-md-image');
  assert.equal(failedMd.classList.contains('chat-image-failed'), true);
  assert.ok(failedMd.querySelector('.chat-image-failed-icon'), 'failed image shows quiet icon glyph');
  assert.equal(failedMd.textContent, '', 'failed image does not render noisy text paragraph');
  assert.equal(failedMd.getAttribute('aria-label'), '图片无法读取或已过期');

  // Offline remote host degrades cleanly to quiet .chat-image-failed without throwing.
  const OFFLINE = '00000000-0000-4000-8000-0000000000ff';
  setHostDirectory([{ id: OFFLINE, name: 'Offline', kind: 'remote', state: 'offline' }]);
  try {
    f.chat.p.hostID = OFFLINE;
    const offlineEntry = f.chat.buildChatImageEntry({ offset: 100, item: 'u1:0', index: 0, name: 'off.png' });
    assert.equal(offlineEntry.failed, true);
    const failedTile = f.chat.makeImageTile(offlineEntry);
    assert.equal(failedTile.classList.contains('chat-image-failed'), true);
    assert.ok(failedTile.querySelector('.chat-image-failed-icon'));
    assert.equal(failedTile.textContent, '');
    assert.equal(failedTile.getAttribute('aria-label'), '图片无法读取或已过期');
  } finally {
    setHostDirectory([]);
    setActiveHost(SELF_HOST);
  }
});

test('Immediate send / steer controls, shortcuts, and retryIntent mode-switch attempt IDs', async (t) => {
  const f = chatFixture(t, { managed: true, engine: 'claude', isMac: true });
  f.setPage([]);
  await f.chat.load('latest');

  // Idle + empty queue: both immediate-send buttons hidden.
  f.chat.renderQuestion();
  assert.equal(f.chat.interjectBtn.hidden, true);
  assert.equal(f.chat.interruptSendBtn.hidden, true);

  // Working (Claude, always default 'cli' mode + empty queue): Enter steers by default,
  // secondary button offers 排队 (queue), plus 打断并发送 (interrupt); toolbar has no clutter toggle button.
  f.cards.get('run-1').state = 'working';
  f.chat.input.value = 'steer this turn';
  f.chat.updateComposer();
  f.chat.renderQuestion();
  assert.equal(f.chat.enterModeBtn, undefined);
  assert.equal(f.chat.slashBtn, undefined);
  assert.equal(f.chat.footerRail, undefined);
  assert.equal(f.chat.interjectBtn.hidden, false);
  assert.equal(f.chat.interjectBtn.textContent, '排队');
  assert.equal(f.chat.interjectBtn.dataset.when, 'queue');
  assert.equal(f.chat.interjectBtn.disabled, false);
  assert.equal(f.chat.interruptSendBtn.hidden, false);
  assert.equal(f.chat.interruptSendBtn.disabled, false);
  assert.match(f.chat.keyboardHint.textContent, /Enter 发给 CLI.*排队/);

  // Bare Enter while working (default 'cli' mode + empty queue) sends when: 'steer'.
  f.setDeliverResult({ ok: true, steered: true, delivered: true });
  f.dispatch(f.chat.input, 'keydown', { key: 'Enter' });
  await flush();
  assert.equal(f.delivered.at(-1).when, 'steer');
  assert.equal(f.chat.pending.at(-1).kind, 'steered');
  assert.equal(f.chat.pending.at(-1).status, '已插话 · 等待 Agent 看到');

  // With queued messages pending while working, Enter falls back to auto/queue and secondary button offers 插话 (steer).
  f.cards.get('run-1').queued = 1;
  f.chat.input.value = 'steer via shortcut';
  f.chat.updateComposer();
  f.chat.renderQuestion();
  assert.equal(f.chat.interjectBtn.textContent, '插话');
  assert.equal(f.chat.interjectBtn.dataset.when, 'steer');
  assert.match(f.chat.keyboardHint.textContent, /插话/);

  // Mod+Shift+Enter while working sends when: 'steer'.
  f.setDeliverResult({ ok: true, steered: true, delivered: true });
  f.dispatch(f.chat.input, 'keydown', { key: 'Enter', metaKey: true, shiftKey: true });
  await flush();
  assert.equal(f.delivered.at(-1).when, 'steer');
  assert.equal(f.chat.pending.at(-1).kind, 'steered');
  assert.equal(f.chat.pending.at(-1).status, '已插话 · 等待 Agent 看到');
  f.cards.get('run-1').queued = 0;

  // Mod+Enter for managed run sends when: 'queue'.
  f.chat.input.value = 'explicit queue';
  f.chat.updateComposer();
  f.setDeliverResult({ ok: true, queued: true, item: { id: 'q-mod', text: 'explicit queue' } });
  f.dispatch(f.chat.input, 'keydown', { key: 'Enter', metaKey: true });
  await flush();
  assert.equal(f.delivered.at(-1).when, 'queue');

  // Waiting: 插话 disabled with WAITING_REFUSAL; Mod+Shift+Enter refuses with notice.
  f.cards.get('run-1').state = 'waiting';
  f.chat.input.value = 'blocked while waiting';
  f.chat.updateComposer();
  f.chat.renderQuestion();
  assert.equal(f.chat.interjectBtn.disabled, true);
  assert.equal(f.chat.interjectBtn.title, delivery.WAITING_REFUSAL);
  const beforeDelivered = f.delivered.length;
  f.dispatch(f.chat.input, 'keydown', { key: 'Enter', metaKey: true, shiftKey: true });
  await flush();
  assert.equal(f.delivered.length, beforeDelivered);
  assert.equal(f.chat.notice.textContent, delivery.WAITING_REFUSAL);

  // Error: 立即发送 (when: 'now') enabled.
  f.cards.get('run-1').state = 'error';
  f.chat.input.value = 'wake after error';
  f.chat.updateComposer();
  f.chat.renderQuestion();
  assert.equal(f.chat.interjectBtn.hidden, false);
  assert.equal(f.chat.interjectBtn.textContent, '立即发送');
  assert.equal(f.chat.interjectBtn.disabled, false);
  f.setDeliverResult({ ok: false, notSent: true, error: 'temporary refusal' });
  await f.chat.send('auto');
  assert.equal(f.chat.retryIntent?.id, f.delivered.at(-1).attempt);
  const firstAttempt = f.delivered.at(-1).attempt;
  // Switching from 'auto' to 'now' mints a fresh attempt ID!
  f.setDeliverResult({ ok: true, delivered: true });
  await f.chat.sendImmediate();
  assert.equal(f.delivered.at(-1).when, 'now');
  assert.notEqual(f.delivered.at(-1).attempt, firstAttempt, 'mode switch mints a new attempt ID');

  // Unmanaged CLI hides immediate-send controls even while working.
  const u = chatFixture(t, { managed: false, engine: 'claude' });
  u.setPage([]);
  await u.chat.load('latest');
  u.pane.info.unmanaged.state = 'working';
  u.chat.renderQuestion();
  assert.equal(u.chat.interjectBtn.hidden, true);
  assert.equal(u.chat.interruptSendBtn.hidden, true);
});

test('Codex terminal-only async questions keep bare Enter on native auto delivery', async (t) => {
  const askModel = await import('../../js/ask-model.js');
  for (const [phase, async] of [['active', true], ['ended', false]]) {
    const f = chatFixture(t, { managed: true, engine: 'codex' });
    f.context.askChoices = askModel.askChoices;
    f.context.askLabels = askModel.askLabels;
    f.context.questionAnswered = () => {};
    f.setPage([]);
    await f.chat.load('latest');
    const ask = {
      kind: 'question', text: 'Choose in Codex?', questionID: `q-${phase}`, options: ['Yes', 'No'],
      terminalOnly: '请在 Codex 终端选择', async,
    };
    Object.assign(f.cards.get('run-1'), { state: 'waiting', ask });
    const text = `ordinary ${phase} input`;
    f.chat.input.value = text;
    f.chat.updateComposer();
    f.chat.renderQuestion();
    assert.equal(f.chat.currentSendDecision().enter, 'auto');
    let replies = 0;
    f.api.replyAgent = async () => { replies++; return { status: 'sent', id: ask.questionID }; };
    f.setDeliverResult({ ok: true, item: { id: `native-${phase}`, native: { state: 'accepted' } } });
    f.dispatch(f.chat.input, 'keydown', { key: 'Enter' });
    await flush();

    assert.equal(replies, 0, 'bare Enter must not answer the native question');
    assert.equal(f.delivered.length, 1);
    const req = f.delivered[0];
    assert.equal(req.text, text);
    assert.equal(req.source, 'chat');
    assert.equal(req.when, 'auto');
    assert.equal(req.submit, true);
    assert.equal(req.run, 'run-1');
    assert.equal(req.terminal, 'term-1');
    assert.equal(req.target.engine, 'codex');
    const receipt = f.chat.pending.at(-1);
    assert.equal(receipt.kind, 'native-accepted');
    assert.equal(receipt.status, 'Codex 已接收');
    assert.equal(receipt.confirmed, true);
    assert.equal(receipt.queueItemId, undefined);
    assert.doesNotMatch(f.chat.receiptStatus.textContent, /排队中|已排队/);
    assert.equal(f.cards.get('run-1').state, 'waiting');
    assert.equal(f.cards.get('run-1').ask, ask);
    f.chat.renderQuestion();
    assert.match(f.chat.cards.textContent, /Choose in Codex\?/);
  }
});

test('Inline queue strip renders pending/pasted/later/unknown, folds >4 rows, serializes actions, and skips hidden/empty fetches', async (t) => {
  const f = chatFixture(t, { managed: true });
  f.setPage([]);
  await f.chat.load('latest');

  // Idle with queued=0 skips GET /queue.
  await f.chat.syncQueue();
  assert.equal(f.apiCalls.queue.length, 0);

  // Sending a queued item applies res.queue immediately, shows .chat-queue, and deduplicates from .chat-pending.
  const qView = {
    run: 'run-1',
    state: 'working',
    hold: 'Agent 正在工作，完成后按顺序送达',
    items: [
      { id: 'q1', text: 'first queued item', source: 'chat' },
      { id: 'q2', text: 'pasted item', source: 'chat', pasted: true },
      { id: 'q3', text: 'parked item', source: 'composer', parked: true },
      { id: 'q4', text: 'unknown item', deliveryUnknown: 'lost ack' },
    ],
    later: [{ id: 'l1', text: 'later item', not_before: '2026-12-06T23:59:00Z', source: 'chat' }],
    sent: [],
    sentOffsets: {},
  };
  f.setQueue(qView);
  f.chat.input.value = 'first queued item';
  f.chat.updateComposer();
  f.setDeliverResult({ ok: true, queued: true, item: { id: 'q1', text: 'first queued item' }, queue: qView });
  await f.chat.send('auto');

  assert.equal(f.chat.queuePanel.hidden, false);
  assert.equal(f.setQueuedCalls.length, 1);
  // Live queued item q1 is visually deduplicated out of .chat-pending while shown in .chat-queue.
  assert.equal(f.chat.receipts.hidden, true);
  assert.equal(f.chat.pending.some((p) => p.queueItemId === 'q1'), true, 'local receipt still tracked in memory');

  // >4 rows fold to 3 + "还有 2 条" button; expanding reveals all 5.
  assert.equal(f.chat.queuePanel.querySelectorAll('.chat-queue-row').length, 3);
  const moreBtn = f.chat.queuePanel.querySelector('.chat-queue-more');
  assert.match(moreBtn.textContent, /还有 2 条/);
  moreBtn.click();
  assert.equal(f.chat.queuePanel.querySelectorAll('.chat-queue-row').length, 5);

  // Unknown item blocks 立即发送 and 全部立即发送 and exposes read-only 查看队列 only.
  assert.equal(f.chat.queuePanel.querySelector('.chat-queue-flush').disabled, true);
  assert.equal(f.chat.queuePanel.querySelector('.chat-queue-send-now').disabled, true);
  const unknownRow = f.chat.queuePanel.querySelector('.chat-queue-row.is-unknown');
  assert.equal(unknownRow.querySelector('.chat-queue-send-now'), null);
  unknownRow.querySelector('.chat-queue-detail').click();
  assert.equal(f.openQueueCalls.length, 1);
  assert.equal(f.openQueueCalls[0][0], 'run-1');
  assert.equal(f.openQueueCalls[0][1]?.hostID, SELF_HOST);

  // Without unknown items and not waiting, 立即发送 and 撤回 work cleanly.
  const cleanQueue = {
    run: 'run-1',
    state: 'working',
    items: [
      { id: 'q1', text: 'first queued item', source: 'chat' },
      { id: 'q2', text: 'second queued item', source: 'chat' },
    ],
    later: [],
    sent: [],
    sentOffsets: {},
  };
  f.setQueue(cleanQueue);
  f.chat.applyQueueView(cleanQueue);
  const sendNowBtn = f.chat.queuePanel.querySelector('.chat-queue-row[data-id="q1"] .chat-queue-send-now');
  assert.equal(sendNowBtn.disabled, false);
  sendNowBtn.click();
  await flush();
  assert.deepEqual(f.apiCalls.sendQueued, [{ run: 'run-1', id: 'q1' }]);
  // q1 transitioned from queued -> delivered via qv.sent!
  assert.equal(f.chat.pending.find((p) => p.queueItemId === 'q1')?.kind, 'delivered');

  // Withdrawing q2 via inline 撤回 button hides queuePanel once empty.
  f.chat.queuePanel.querySelector('.chat-queue-row[data-id="q2"] .chat-queue-withdraw').click();
  await flush();
  assert.deepEqual(f.apiCalls.withdrawQueued, [{ run: 'run-1', id: 'q2' }]);
  assert.equal(f.chat.queuePanel.hidden, true);
});

test('Automatic .chat-pending reconciliation enforces boundaryOffset, queue sentOffsets, detached tail, history mode, idle grace, and protects failed/unknown', async (t) => {
  const f = chatFixture(t, { managed: true });
  // Initial transcript with an existing identical prompt at offset 0 (end = 100).
  f.setPage([{ id: 'old-u', offset: 0, type: 'message', role: 'user', text: 'same prompt' }], { end: 100 });
  await f.chat.load('latest');

  // Send 'same prompt': boundaryOffset captured as 100 -> pre-existing offset 0 row MUST NOT clear it!
  f.setBoundaryEnd(100);
  f.chat.input.value = 'same prompt';
  f.chat.updateComposer();
  f.setDeliverResult({ ok: true, delivered: true });
  await f.chat.send();
  await flush();
  assert.equal(f.chat.pending.length, 1);
  assert.equal(f.chat.pending[0].boundaryOffset, 100);
  assert.equal(f.chat.receipts.hidden, false);

  // Detached scrolled-up tail poll receives post-boundary echo at offset 120 -> clears even while detached!
  f.chat.stuck = false;
  f.api.terminalChat = async (_id, q = {}) => {
    if (q.identity) return { identity: f.chat.identity, end: 200 };
    if ('after' in q) {
      return {
        identity: f.chat.identity,
        source: 'src-1',
        items: [{ id: 'new-u', offset: 120, type: 'message', role: 'user', text: 'same prompt' }],
        start: 100,
        end: 200,
        newer: false,
      };
    }
    return { identity: f.chat.identity, source: 'src-1', items: [], start: 0, end: 200, newer: false };
  };
  await f.chat.load('tail');
  assert.equal(f.chat.pending.length, 0, 'detached tail echo clears receipt');
  assert.equal(f.chat.receipts.hidden, true);

  // Native unknown & failed receipts NEVER auto-clear, even with matching post-boundary echo or past grace.
  f.chat.stuck = true;
  f.chat.input.value = 'never clear me';
  f.chat.updateComposer();
  f.setDeliverResult({ ok: true, item: { id: 'nat-u', native: { state: 'unknown', note: 'uncertain' } } });
  await f.chat.send();
  await flush();
  assert.equal(f.chat.pending[0].kind, 'unknown');
  assert.equal(f.chat.pending[0].unknown, true);

  f.chat.input.value = '/compact';
  f.chat.updateComposer();
  f.setDeliverResult({ ok: true, delivered: true });
  await f.chat.send();
  await flush();
  assert.equal(f.chat.pending.length, 2);

  // Empty tail poll before 60s grace keeps /compact; after 60s while idle, /compact expires while unknown stays!
  f.api.terminalChat = async (_id, q = {}) => (
    'after' in q
      ? { identity: f.chat.identity, source: 'src-1', items: [], start: 200, end: 200, newer: false }
      : { identity: f.chat.identity, source: 'src-1', items: [], start: 0, end: 200, newer: false }
  );
  await f.chat.load('tail');
  assert.equal(f.chat.pending.length, 2);

  f.setNow(1_700_000_000_000 + receipts.CHAT_DELIVERED_GRACE_MS + 1000);
  await f.chat.load('tail');
  assert.equal(f.chat.pending.length, 1, 'idle grace expires non-echoing delivered command only');
  assert.equal(f.chat.pending[0].kind, 'unknown', 'unknown receipt stays intact');

  // Sending while in history mode switches mode back to 'latest'.
  f.chat.mode = 'history';
  f.chat.input.value = 'from history';
  f.chat.updateComposer();
  await f.chat.send();
  await flush();
  assert.equal(f.chat.mode, 'latest');
});

test('Edge cases: ChatRail fallback & step boundaries, Markdown unsafe imageURL rejection, pastedOut & sentOffsets reconciliation, and blob retention across failed retry', async (t) => {
  const f = chatFixture(t, { managed: true });
  // 1. ChatRail gracefully falls back to chat.items when terminalUserTurns throws.
  f.setUserTurns(async () => { throw new Error('404 not implemented'); });
  f.setPage([
    { id: 'u1:0', offset: 0, type: 'message', role: 'user', text: 'turn one' },
    { id: 'a1', offset: 100, type: 'message', role: 'assistant', text: 'reply one' },
  ]);
  await f.chat.load('latest');
  await flush();
  assert.equal(f.chat.rail.turns.length, 1);
  assert.equal(f.chat.rail.el.dataset.state, 'available');
  f.chat.rail.navIndex = 0;
  assert.equal(f.chat.rail.step(-1), '已经是第一条用户消息');
  let bottomCalls = 0;
  const origBottom = f.chat.bottom.bind(f.chat);
  f.chat.bottom = () => { bottomCalls++; origBottom(); };
  assert.equal(f.chat.rail.step(1), true);
  assert.equal(bottomCalls, 1, 'step(+1) past last turn returns to bottom');

  // 2. session-markdown rejects unsafe URLs returned by imageURL callback.
  const unsafeBlocks = f.context.renderMarkdown('![bad](local.png)', {
    source: { hostID: SELF_HOST, ws: 'workspace', terminal: 'term-1', cwd: '/repo' },
    imageURL: () => 'https://evil.example/a.png',
  });
  assert.equal(unsafeBlocks[0].querySelector('img'), null);
  assert.ok(unsafeBlocks[0].querySelector('.chat-md-image-fallback'));

  // 3. Blob URL is retained while a failed receipt references the attachment, then revoked once dismissed.
  const imgFile = new File(['bytes'], 'keep-for-retry.png', { type: 'image/png' });
  await f.chat.addFiles([imgFile]);
  const blobUrl = f.createdBlobs.at(-1).url;
  f.chat.input.value = 'will fail';
  f.chat.updateComposer();
  f.setDeliverResult({ ok: false, notSent: true, error: 'refused' });
  await f.chat.send();
  await flush();
  assert.equal(f.revokedBlobs.includes(blobUrl), false, 'blob preview kept while failed receipt holds attachment');
  f.chat.attachments = [];
  f.chat.pending = [];
  f.chat.renderPending();
  assert.equal(f.revokedBlobs.includes(blobUrl), true, 'blob preview revoked once no attachment or receipt references it');

  // 4. Pasted receipt clears via pastedOut.id, and queued -> sent uses server sentOffsets.
  f.chat.input.value = 'pasted prompt';
  f.chat.updateComposer();
  f.setDeliverResult({ ok: true, pasted: true, item: { id: 'p-1', text: 'pasted prompt' } });
  await f.chat.send();
  await flush();
  assert.equal(f.chat.pending.at(-1).kind, 'pasted');
  f.chat.applyQueueView({ run: 'run-1', state: 'done', items: [], later: [], sent: [], pastedOut: { id: 'p-1', text: 'pasted prompt', at: new Date().toISOString() } });
  assert.equal(f.chat.pending.length, 0, 'pastedOut.id clears pasted receipt');

  f.setBoundaryEnd(100);
  f.chat.input.value = 'queued delayed prompt';
  f.chat.updateComposer();
  f.setDeliverResult({ ok: true, queued: true, item: { id: 'q-delay', text: 'queued delayed prompt' } });
  await f.chat.send();
  await flush();
  // Server later delivers q-delay at byte offset 500; an earlier echo at 250 must NOT clear it, while 500 does!
  f.chat.applyQueueView({ run: 'run-1', state: 'done', items: [], later: [], sent: ['q-delay'], sentOffsets: { 'q-delay': 500 } });
  assert.equal(f.chat.pending[0].kind, 'delivered');
  assert.equal(f.chat.pending[0].boundaryOffset, 500);
  assert.equal(f.chat.reconcilePending([{ id: 'other-u', offset: 250, type: 'message', role: 'user', text: 'queued delayed prompt' }]), false);
  assert.equal(f.chat.reconcilePending([{ id: 'real-u', offset: 500, type: 'message', role: 'user', text: 'queued delayed prompt' }]), true);
  assert.equal(f.chat.pending.length, 0);
});

test('Stage 5 regressions: send/syncQueue race, cross-host scoping, queueLoading unwedge, sending blob retention, ChatRail jumpLock & a11y, queue notices, ~/ paths, terminal-state wakeup', async (t) => {
  // 1. Stale in-flight syncQueue() racing with send() MUST NOT overwrite newer result.queue or drop queued receipt.
  const f = chatFixture(t, { managed: true, hostID: 'host-a' });
  f.setPage([]);
  await f.chat.load('latest');
  f.cards.set('run-1', { run: 'run-1', state: 'working', queued: 1 });

  let resolveStaleQueue;
  f.api.queue = () => new Promise((resolve) => { resolveStaleQueue = resolve; });
  const staleSync = f.chat.syncQueue({ force: true });
  assert.equal(f.chat.queueLoading, true);

  const postSendQueue = {
    run: 'run-1',
    state: 'working',
    items: [{ id: 'q-new', text: 'freshly queued', source: 'chat' }],
    later: [],
    sent: [],
    sentOffsets: {},
  };
  f.chat.input.value = 'freshly queued';
  f.chat.updateComposer();
  f.setDeliverResult({
    ok: true,
    queued: true,
    note: '没有插话：终端里有权限框还没回答，已排队',
    item: { id: 'q-new', text: 'freshly queued' },
    queue: postSendQueue,
  });
  await f.chat.send('steer');
  // Resolve the earlier pre-send GET /queue AFTER send() applied postSendQueue!
  resolveStaleQueue({ run: 'run-1', state: 'working', items: [], later: [], sent: [], sentOffsets: {} });
  await staleSync;
  await flush();

  assert.equal(f.chat.queueView.items.length, 1, 'stale syncQueue did not roll back queueView');
  assert.equal(f.chat.queueView.items[0].id, 'q-new');
  assert.equal(f.chat.pending.some((p) => p.queueItemId === 'q-new'), true, 'queued receipt survived stale syncQueue');
  assert.equal(f.chat.notice.textContent, '没有插话：终端里有权限框还没回答，已排队', 'steer fallback note surfaced');
  assert.equal(f.setQueuedCalls.at(-1)[4], 'host-a', 'setQueued scoped to pane hostID');

  // 2. runQueueAction surfaces native/unknown outcome notices instead of blindly saying '已发送'.
  f.api.sendQueued = async () => ({
    delivered: false,
    item: { id: 'q-new', text: 'freshly queued', native: { state: 'unknown', note: 'uncertain' } },
    queue: { run: 'run-1', state: 'working', items: [{ id: 'q-new', text: 'freshly queued', native: { state: 'unknown' } }], later: [], sent: [] },
  });
  await f.chat.runQueueAction(() => f.api.sendQueued('run-1', 'q-new'), '已发送');
  assert.equal(f.chat.notice.textContent, '接收结果未知', 'native unknown notice shown instead of 已发送');

  f.api.sendQueued = async () => ({
    delivered: false,
    unknown: true,
    queue: { run: 'run-1', state: 'working', items: [{ id: 'q-new', text: 'freshly queued', deliveryUnknown: 'lost' }], later: [], sent: [] },
  });
  await f.chat.runQueueAction(() => f.api.sendQueued('run-1', 'q-new'), '已发送');
  assert.equal(f.chat.notice.textContent, delivery.UNKNOWN_DELIVERY_MESSAGE);

  // 3. syncQueue() never wedges queueLoading=true when sameSession(context) becomes false while identity is null.
  const f2 = chatFixture(t, { managed: true });
  f2.cards.set('run-1', { run: 'run-1', state: 'working', queued: 1 });
  let resolveRun1Queue;
  f2.api.queue = () => new Promise((resolve) => { resolveRun1Queue = resolve; });
  assert.equal(f2.chat.identity ?? null, null);
  const pSync = f2.chat.syncQueue({ force: true });
  assert.equal(f2.chat.queueLoading, true);
  // Pane run changes before first load sets identity!
  f2.pane.agent = { run: 'run-2', engine: 'claude' };
  resolveRun1Queue({ run: 'run-1', state: 'working', items: [], later: [] });
  await pSync;
  assert.equal(f2.chat.queueLoading, false, 'queueLoading unwedged after sameSession mismatch with null identity');

  // 4. Blob preview is retained while a send is in-flight in this.sending even if receipt is dismissed before failure restore.
  const f3 = chatFixture(t, { managed: true });
  f3.setPage([]);
  await f3.chat.load('latest');
  const imgFile = new File(['png'], 'inflight.png', { type: 'image/png' });
  await f3.chat.addFiles([imgFile]);
  const inflightBlob = f3.createdBlobs.at(-1).url;
  let resolveDeliver;
  f3.setDeliverResult(() => new Promise((resolve) => { resolveDeliver = resolve; }));
  f3.chat.input.value = 'send with blob';
  f3.chat.updateComposer();
  const sendPromise = f3.chat.send();
  await flush();
  // Dismiss receipt while deliverMessage is still in-flight!
  f3.chat.pending = [];
  f3.chat.renderPending();
  assert.equal(f3.revokedBlobs.includes(inflightBlob), false, 'blob stays alive while referenced by in-flight this.sending');
  // Now fail delivery so attachments restore into composer.
  resolveDeliver({ ok: false, notSent: true, error: 'offline' });
  await sendPromise;
  await flush();
  assert.equal(f3.chat.attachments.length, 1, 'attachment restored into composer');
  assert.equal(f3.revokedBlobs.includes(inflightBlob), false, 'blob still alive for restored composer thumbnail');

  // 5. ChatRail preview has NO aria-hidden, cross-page activate preserves navIndex across locateMessage scrolls & rejects failed locate.
  assert.equal(f3.chat.rail.preview.getAttribute('aria-hidden') ?? null, null, 'ChatRail preview must not have aria-hidden');
  f3.chat.rail.visible = true;
  f3.chat.rail.turns = [
    { id: 'off-0', nativeId: 'off-0', offset: 0, text: 'off page 0' },
    { id: 'off-1', nativeId: 'off-1', offset: 100, text: 'off page 1' },
  ];
  f3.chat.rail.el.dataset.state = 'available';
  // Failed locateMessage (target node not rendered): returns false and does not announce success.
  f3.chat.rail.status.textContent = '';
  f3.chat.locateMessage = async () => {};
  assert.equal(await f3.chat.rail.activate(0), false);
  assert.equal(f3.chat.rail.status.textContent, '');
  // Successful cross-page locateMessage firing intermediate scroll events preserves navIndex & does not eat next user scroll.
  f3.chat.locateMessage = async (item) => {
    f3.chat.scroller.scrollTop = 0;
    f3.dispatch(f3.chat.scroller, 'scroll');
    const node = f3.context.h('article.chat-message', { dataset: { id: item.id, role: 'user', offset: String(item.offset) } });
    f3.chat.list.replaceChildren(node);
    f3.chat.scroller.scrollTop = 240;
    f3.dispatch(f3.chat.scroller, 'scroll');
  };
  assert.equal(await f3.chat.rail.activate(0), true);
  assert.equal(f3.chat.rail.navIndex, 0, 'navIndex preserved across programmatic scrolls during locateMessage');
  assert.equal(f3.chat.rail.status.textContent, '已跳到这条用户消息');
  // Next genuine user scroll clears navIndex immediately (not eaten by stale jumpLock).
  f3.chat.scroller.scrollTop = 300;
  f3.dispatch(f3.chat.scroller, 'scroll');
  assert.equal(f3.chat.rail.navIndex, null, 'genuine user scroll after jump clears navIndex');

  // 6. ~/ image paths resolve against app.home in userBubbleMedia, assistantMarkdownOpts, and native it.images (never scraping assistant prose!).
  const f4 = chatFixture(t, { managed: true });
  f4.setPage([
    { id: 'u-tilde', offset: 10, type: 'message', role: 'user', cwd: '/repo', text: '请用 Read查看图片：~/pics/user.png' },
    { id: 'a-tilde', offset: 20, type: 'message', role: 'assistant', cwd: '/repo', text: 'See ![inline](~/pics/md.png) and `@/path/paste-*.png` and ~/pics/prose.png' },
  ]);
  await f4.chat.load('latest');
  const uMedia = f4.chat.userBubbleMedia({ id: 'u-tilde', offset: 10, cwd: '/repo', text: '请用 Read查看图片：~/pics/user.png' });
  assert.equal(uMedia.entries.length, 1);
  assert.equal(uMedia.entries[0].path, '/home/tester/pics/user.png');
  const inlinePaths = new Set();
  const mdOpts = f4.chat.assistantMarkdownOpts({ id: 'a-tilde', offset: 20, cwd: '/repo' }, inlinePaths);
  const mdResolved = mdOpts.imageURL('~/pics/md.png', 'inline');
  assert.equal(mdResolved?.path, '/home/tester/pics/md.png');
  assert.equal(mdOpts.imageURL('/tmp/paste-*.png', 'wildcard'), null, 'wildcard Markdown image path rejected');
  // assistantExtraImages MUST NOT scrape prose/code paths!
  const proseOnlyImgs = f4.chat.assistantExtraImages({ id: 'a-tilde', offset: 20, cwd: '/repo', text: 'See ![inline](~/pics/md.png) and `@/path/paste-*.png` and ~/pics/prose.png' }, inlinePaths);
  assert.deepEqual([...proseOnlyImgs], [], 'assistantExtraImages ignores raw prose & code paths');
  // assistantExtraImages DOES project native it.images (including ~/ resolved against app.home).
  const nativeImgs = f4.chat.assistantExtraImages({ id: 'a-tilde', offset: 20, cwd: '/repo', text: 'reply', images: [{ path: '~/pics/native.png' }, { path: '~/pics/md.png' }] }, inlinePaths);
  assert.deepEqual([...nativeImgs.map((e) => e.path)], ['/home/tester/pics/native.png']);
  // When home is unavailable (e.g. non-active host), ~/ MUST return null instead of concatenating onto cwd!
  f4.context.app.home = '';
  const noHomeOpts = f4.chat.assistantMarkdownOpts({ id: 'a-tilde', offset: 20, cwd: '/repo' }, new Set());
  assert.equal(noHomeOpts.imageURL('~/pics/md.png', 'inline'), null);
  assert.deepEqual([...f4.chat.assistantExtraImages({ id: 'a-tilde', offset: 20, cwd: '/repo', text: 'reply', images: [{ path: '~/pics/native.png' }] }, new Set())], []);

  // 7. Unmanaged AgentChat subscribes to terminal-state and wakes immediately (and unsubscribes on dispose).
  const f5 = chatFixture(t, { managed: false });
  f5.setPage([]);
  await f5.chat.load('latest');
  let pollScheduled = 0;
  let railActivity = 0;
  f5.chat.schedulePoll = (ms) => { if (ms === 150) pollScheduled++; };
  f5.chat.rail.onAgentActivity = () => { railActivity++; };
  f5.context.bus.emit('terminal-state', { hostID: SELF_HOST, ws: 'workspace', terminal: 'term-1', terminalState: true });
  assert.equal(pollScheduled, 1);
  assert.equal(railActivity, 1);
  f5.chat.dispose();
  f5.context.bus.emit('terminal-state', { hostID: SELF_HOST, ws: 'workspace', terminal: 'term-1', terminalState: true });
  assert.equal(pollScheduled, 1, 'terminal-state unsubscribed on dispose');

  // 8. delivery.js setQueued updates only the target host's card and skips rendering/emitting when backgrounded.
  const deliverySrc = read('delivery.js');
  const setQueuedStart = deliverySrc.indexOf('function setQueued(');
  const setQueuedEnd = deliverySrc.indexOf('\n// ---------- badges', setQueuedStart);
  const hostAMap = new Map([['run-1', { run: 'run-1', queued: 0, nativeHistory: 0, nativeSourcesError: '' }]]);
  const hostBMap = new Map([['run-1', { run: 'run-1', queued: 0, nativeHistory: 0, nativeSourcesError: '' }]]);
  let activeHost = 'host-b';
  let renderCalls = 0, sidebarCalls = 0;
  const emitted = [];
  const sqCtx = vm.createContext({
    activeHostID: () => activeHost,
    app: { agents: { bound: (h) => (h === 'host-a' ? hostAMap : hostBMap) } },
    render: () => { renderCalls++; },
    renderSidebar: () => { sidebarCalls++; },
    bus: { emit: (...a) => emitted.push(a) },
  });
  vm.runInContext(`${deliverySrc.slice(setQueuedStart, setQueuedEnd)}\nglobalThis.setQueued = setQueued;`, sqCtx);
  sqCtx.setQueued('run-1', 3, 1, '', 'host-a');
  assert.equal(hostAMap.get('run-1').queued, 3, 'Host A card updated');
  assert.equal(hostAMap.get('run-1').nativeHistory, 1);
  assert.equal(hostBMap.get('run-1').queued, 0, 'Active Host B card untouched');
  assert.equal(renderCalls, 0, 'background host update does not re-render active host');
  assert.equal(sidebarCalls, 0);
  assert.equal(emitted.length, 0);
  activeHost = 'host-a';
  sqCtx.setQueued('run-1', 4, 1, '', 'host-a');
  assert.equal(hostAMap.get('run-1').queued, 4);
  assert.equal(renderCalls, 1);
  assert.equal(sidebarCalls, 1);
  assert.equal(emitted.length, 1);
});

test('Persona NavRail upgrade: navRailMark Gaussian wave, clean titles, 3-tier answer excerpts, card click jump & pointer drag-scrub', async (t) => {
  const f = chatFixture(t, { managed: true });
  const { navRailMark, cleanTurnText, plainMarkdownExcerpt } = f.context;

  // 1. navRailMark idle vs Gaussian hover bell-curve math.
  assert.deepEqual({ ...navRailMark(0, 7, 2, null) }, { width: 7, height: 1.5, opacity: 0.45, isCurrent: false, isPreview: false, state: 'idle' });
  assert.deepEqual({ ...navRailMark(2, 7, 2, null) }, { width: 16, height: 2, opacity: 1, isCurrent: true, isPreview: false, state: 'current' });
  assert.equal(navRailMark(2, 7, 2, null, { isArgo: true }).width, 10.4, 'argo tick scales by 0.65');

  // Hovering a non-current tick peaks at 22px, decays symmetrically, and yields focal highlight from the non-hovered current tick.
  const waveNonCurrent = Array.from({ length: 7 }, (_, i) => navRailMark(i, 7, 1, 3));
  assert.equal(waveNonCurrent[3].width, 22);
  assert.equal(waveNonCurrent[3].height, 2);
  assert.equal(waveNonCurrent[3].opacity, 1);
  assert.equal(waveNonCurrent[3].state, 'preview');
  assert.equal(waveNonCurrent[1].height, 1.5, 'non-hovered current tick yields 2px height to hovered peak');
  assert.equal(waveNonCurrent[1].state, 'wave', 'non-hovered current tick shares wave tone instead of stark foreground');
  assert.equal(waveNonCurrent[1].opacity, 0.68, 'non-hovered current tick softens opacity to 0.68');
  assert.equal(waveNonCurrent[2].width, waveNonCurrent[4].width, 'symmetric Gaussian bell at d=1');
  assert.equal(waveNonCurrent[1].width, waveNonCurrent[5].width, 'symmetric Gaussian bell at d=2');
  assert.ok(waveNonCurrent[3].width > waveNonCurrent[2].width && waveNonCurrent[2].width > waveNonCurrent[1].width && waveNonCurrent[1].width > waveNonCurrent[0].width && waveNonCurrent[0].width > 7);

  // Hovering the current tick peaks at 28px with 2.5px height.
  const waveCurrent = navRailMark(2, 7, 2, 2);
  assert.equal(waveCurrent.width, 28);
  assert.equal(waveCurrent.height, 2.5);
  assert.equal(waveCurrent.opacity, 1);

  // 2. Clean title strips attachment boilerplate and leading quotes, and plainMarkdownExcerpt strips Markdown.
  assert.deepEqual({ ...cleanTurnText('> quoted line\nActual question here\n请用 Read查看图片：@/tmp/a.png\nSecond line of prompt') }, {
    title: 'Actual question here',
    rest: 'Second line of prompt',
  });
  assert.deepEqual({ ...cleanTurnText('<attached_images>\n/tmp/a.png\n</attached_images>\n请用图片查看工具查看图片：@"/tmp/b.jpg"') }, {
    title: '[图片]',
    rest: '',
  });
  assert.equal(plainMarkdownExcerpt('## Summary\n- Fixed **bug** in `agent-chat.js` with [link](https://example.com)\n```js\nconst x = 1;\n```'), 'Summary Fixed bug in agent-chat.js with link const x = 1;');

  // 3. ChatRail preview renders clean title, 3-tier answer excerpt (live > server turn.answer > prompt rest, plus working indicator), Gaussian bar styles, card click jump & drag-scrub.
  const items = [
    { id: 'u2:0', offset: 200, type: 'message', role: 'user', text: '> prev quote\n修复图片缩略图\n请用 Read查看图片：@/tmp/shot.png' },
    { id: 'a2', offset: 250, type: 'message', role: 'assistant', text: '### 已修复\n更新了 `agent-chat.css` 里的 **specificity** 规则。' },
    { id: 'u3:0', offset: 300, type: 'message', role: 'user', text: '多行问题第一行\n多行问题第二行说明' },
    { id: 'u4:0', offset: 400, type: 'message', role: 'user', text: '正在执行中的最后一条' },
  ];
  f.setUserTurns({
    notModified: false,
    etag: '"ut-wave"',
    data: {
      userTurns: [
        { id: 'u0:0', nativeId: 'u0', offset: 0, text: '远端历史问题', answer: '这是服务端 /user-turns 返回的 **回答摘要**。' },
        { id: 'u1:0', nativeId: 'u1', offset: 100, text: '仅图片\n请用 Read查看图片：@/tmp/x.png', answer: '' },
        { id: 'u2:0', nativeId: 'u2', offset: 200, text: '> prev quote\n修复图片缩略图\n请用 Read查看图片：@/tmp/shot.png', answer: 'stale server answer' },
        { id: 'u3:0', nativeId: 'u3', offset: 300, text: '多行问题第一行\n多行问题第二行说明' },
        { id: 'u4:0', nativeId: 'u4', offset: 400, text: '正在执行中的最后一条' },
      ],
    },
  });
  f.setPage(items);
  await f.chat.load('latest');
  await flush();

  const rail = f.chat.rail;
  assert.equal(rail.turns.length, 5);
  assert.equal(rail.track.parentNode, rail.el, 'ticks mount inside .chat-rail-track');
  assert.equal(rail.track.querySelectorAll('.agent-rail-tick').length, 5);

  // Tier 1: live assistant turn beats stale server turn.answer and strips Markdown.
  rail.setCurrentIndex(2);
  rail.hover(2, false);
  assert.equal(rail.preview.querySelector('.chat-rail-card-title').textContent, '修复图片缩略图');
  assert.equal(rail.preview.querySelector('.chat-rail-card-excerpt').textContent, '已修复 更新了 agent-chat.css 里的 specificity 规则。');

  // Gaussian bell-curve GPU scaleX styles applied to .bar elements (current+hovered = 28px -> scaleX(1.75)).
  const bars = [...rail.track.querySelectorAll('.agent-rail-tick .bar')];
  const barScaleX = (el) => parseFloat(el.style.transform.match(/scaleX\(([^)]+)\)/)[1]);
  assert.equal(bars[2].style.transform, 'scaleX(1.75)');
  assert.equal(bars[2].dataset.navMark, 'preview');
  assert.equal(bars[1].style.transform, bars[3].style.transform);
  assert.ok(barScaleX(bars[1]) > barScaleX(bars[0]));

  // Tier 2: off-page turn falls back to server turn.answer.
  rail.hover(0, false);
  assert.equal(rail.preview.querySelector('.chat-rail-card-title').textContent, '远端历史问题');
  assert.equal(rail.preview.querySelector('.chat-rail-card-excerpt').textContent, '这是服务端 /user-turns 返回的 回答摘要。');

  // Tier 3: multi-line user prompt with no assistant reply falls back to remaining prompt lines.
  rail.hover(3, false);
  assert.equal(rail.preview.querySelector('.chat-rail-card-title').textContent, '多行问题第一行');
  assert.equal(rail.preview.querySelector('.chat-rail-card-excerpt').textContent, '多行问题第二行说明');

  // Active last turn while working shows '正在回复…'.
  f.cards.get('run-1').state = 'working';
  rail.hover(4, false);
  assert.equal(rail.preview.querySelector('.chat-rail-card-excerpt').textContent, '正在回复…');

  // Clicking the preview card surface jumps to that turn; clicking action button does NOT jump.
  const jumped = [];
  const origActivate = rail.activate.bind(rail);
  rail.activate = async (idx) => { jumped.push(idx); return origActivate(idx); };
  rail.hover(2, false);
  rail.preview.querySelector('button[aria-label="复制全文"]').click();
  assert.deepEqual(jumped, [], 'clicking Copy button stops propagation and does not jump');
  rail.preview.querySelector('.chat-rail-card').click();
  assert.deepEqual(jumped, [2], 'clicking card surface jumps to that turn');

  // Closing preview resets bars back to idle (7px -> scaleX(0.4375)) and current (16px -> scaleX(1)).
  rail.close();
  assert.equal(bars[2].style.transform, 'scaleX(1)');
  assert.equal(bars[2].dataset.navMark, 'current');
  assert.equal(bars[0].style.transform, 'scaleX(0.4375)');
  assert.equal(bars[0].dataset.navMark, 'idle');

  // Pointer drag-scrubbing scrubs across ticks on pointermove and activates once on pointerup.
  rail.track.getBoundingClientRect = () => ({ top: 100, bottom: 145, left: 10, right: 46, width: 36, height: 45 });
  const tickEls = [...rail.track.querySelectorAll('.agent-rail-tick')];
  for (const el of tickEls) Object.defineProperty(el, 'offsetHeight', { value: 9, configurable: true });
  jumped.length = 0;
  f.dispatch(tickEls[0], 'pointerdown', { button: 0, pointerId: 1, clientY: 104 });
  assert.equal(rail.activeIndex, 0);
  f.dispatch(rail.track, 'pointermove', { pointerId: 1, clientY: 130 });
  assert.equal(rail.activeIndex, 3, 'pointermove scrubs to tick 3');
  f.dispatch(rail.track, 'pointerup', { pointerId: 1, clientY: 130 });
  assert.deepEqual(jumped, [3], 'pointerup jumps to scrubbed tick 3');
  // Trailing mouse click event (detail: 1) after pointerup is suppressed (no double-jump).
  f.dispatch(tickEls[3], 'click', { detail: 1 });
  assert.deepEqual(jumped, [3], 'trailing click after pointerup does not double-activate');

  // AgentChat.bottom() only hides .chat-jump in mode === 'latest' (never oscillates in history mode).
  f.chat.mode = 'history';
  f.chat.jump.hidden = false;
  f.chat.bottom();
  assert.equal(f.chat.jump.hidden, false, 'bottom() keeps jump button visible in history mode');
  f.chat.mode = 'latest';
  f.chat.bottom();
  assert.equal(f.chat.jump.hidden, true, 'bottom() hides jump button in latest mode');

  // Input select clears pending draftCaret only when focused (protects active selection from queued rAF while keeping background select intact).
  f.chat.draftCaret = 2;
  f.document.activeElement = f.document.body;
  f.dispatch(f.chat.input, 'select');
  assert.equal(f.chat.draftCaret, 2, 'background select preserves pending draftCaret');
  f.document.activeElement = f.chat.input;
  f.dispatch(f.chat.input, 'select');
  assert.equal(f.chat.draftCaret, null, 'active select clears pending draftCaret');
});

test('Multi-image gallery wiring across composer, user bubbles, assistant Markdown/extra (incl. streaming reuse), turn & tool strips + inline strip arrow-key nav', async (t) => {
  const f = chatFixture(t, { managed: true });
  const scrolled = [];
  const origScroll = f.Node.prototype.scrollIntoView;
  f.Node.prototype.scrollIntoView = function (arg) {
    scrolled.push({ node: this, arg });
    return origScroll.call(this, arg);
  };
  f.setPage([]);
  await f.chat.load('latest');

  // 1. Composer attachments: 2 images + 1 non-image file -> gallery has only the 2 images; ArrowLeft/ArrowRight moves focus between previews.
  const imgA = new File(['a'], 'a.png', { type: 'image/png' });
  const txtDoc = new File(['doc'], 'notes.txt', { type: 'text/plain' });
  const imgB = new File(['b'], 'b.png', { type: 'image/png' });
  await f.chat.addFiles([imgA, txtDoc, imgB]);
  const composerPreviews = f.chat.attachmentList.querySelectorAll('button.chat-attachment-preview');
  assert.equal(composerPreviews.length, 2);
  composerPreviews[1].click();
  const compCall = f.openedImageCalls.at(-1);
  assert.equal(compCall.opts.index, 1);
  assert.equal(compCall.opts.images.length, 2);
  assert.equal(compCall.opts.images[0].name, 'a.png');
  assert.equal(compCall.opts.images[1].name, 'b.png');
  composerPreviews[0].focus();
  assert.equal(f.document.activeElement, composerPreviews[0]);
  const compRight = f.dispatch(composerPreviews[0], 'keydown', { key: 'ArrowRight' });
  assert.equal(compRight.defaultPrevented, true);
  assert.equal(f.document.activeElement, composerPreviews[1]);
  assert.equal(scrolled.at(-1).node, composerPreviews[1]);
  // Modifier key does not move focus.
  const compMod = f.dispatch(composerPreviews[1], 'keydown', { key: 'ArrowLeft', metaKey: true });
  assert.equal(compMod.defaultPrevented, false);
  assert.equal(f.document.activeElement, composerPreviews[1]);
  f.dispatch(composerPreviews[1], 'keydown', { key: 'ArrowLeft' });
  assert.equal(f.document.activeElement, composerPreviews[0]);
  f.chat.attachments = [];
  f.chat.renderAttachments();

  // 2. Transcript surfaces: user bubble, turn strip, tool body multi-image strip, and assistant inline + extra shared gallery.
  const items = [
    { id: 'u1:0', offset: 100, type: 'message', role: 'user', cwd: '/repo', text: '', images: [{ index: 0, type: 'image/png' }] },
    { id: 'u1:1', offset: 100, type: 'message', role: 'user', cwd: '/repo', text: '请用 Read查看图片：@/tmp/u-two.png\n请用 Read查看图片：@/tmp/u-three.png\n看这三张' },
    { id: 'c1', call: 'c1', offset: 200, type: 'tool', name: 'Read', cwd: '/repo', text: JSON.stringify({ file_path: '/repo/t1.png' }) },
    { id: 'r1', call: 'c1', offset: 250, type: 'result', text: '', images: [{ index: 0, type: 'image/png' }, { index: 1, type: 'image/png' }] },
    { id: 'c2', call: 'c2', offset: 300, type: 'tool', name: 'Read', cwd: '/repo', text: JSON.stringify({ file_path: 'docs/t2.webp' }) },
    { id: 'r2', call: 'c2', offset: 350, type: 'result', text: '' },
    {
      id: 'a1',
      offset: 400,
      type: 'message',
      role: 'assistant',
      cwd: '/repo',
      text: '第一张 ![图一](docs/one.png)\n\n第二张 ![图二](docs/two.png)',
      images: [{ path: '/tmp/extra-three.jpg' }, { path: '/tmp/extra-four.jpg' }],
    },
  ];
  f.setPage(items);
  await f.chat.load('latest');

  // 2a. User message bubble passes 3-image gallery & supports inline strip arrow navigation.
  const userThumbs = f.chat.list.querySelector('.chat-message[data-role="user"] .chat-message-images').querySelectorAll('button.chat-image-thumb');
  assert.equal(userThumbs.length, 3);
  userThumbs[2].click();
  assert.equal(f.openedImageCalls.at(-1).opts.index, 2);
  assert.equal(f.openedImageCalls.at(-1).opts.images.length, 3);
  assert.match(f.openedImageCalls.at(-1).opts.images[2].url, /u-three\.png/);
  userThumbs[0].focus();
  f.dispatch(userThumbs[0], 'keydown', { key: 'ArrowRight' });
  assert.equal(f.document.activeElement, userThumbs[1]);
  f.dispatch(userThumbs[1], 'keydown', { key: 'ArrowRight' });
  assert.equal(f.document.activeElement, userThumbs[2]);
  f.dispatch(userThumbs[2], 'keydown', { key: 'ArrowLeft' });
  assert.equal(f.document.activeElement, userThumbs[1]);

  // 2b. Turn viewed-image strip passes 3-image gallery & supports arrow navigation.
  const turnThumbs = f.chat.list.querySelector('.chat-turn-images').querySelectorAll('button.chat-image-thumb');
  assert.equal(turnThumbs.length, 3);
  turnThumbs[1].click();
  assert.equal(f.openedImageCalls.at(-1).opts.index, 1);
  assert.equal(f.openedImageCalls.at(-1).opts.images.length, 3);
  turnThumbs[0].focus();
  f.dispatch(turnThumbs[0], 'keydown', { key: 'ArrowRight' });
  assert.equal(f.document.activeElement, turnThumbs[1]);

  // 2c. Tool body multi-image strip passes tool gallery & supports arrow navigation.
  const readsDetails = f.chat.list.querySelector('.chat-tool');
  readsDetails.open = true;
  f.dispatch(readsDetails, 'toggle');
  const firstRead = readsDetails.querySelector('.chat-read-run').children[0];
  firstRead.open = true;
  f.dispatch(firstRead, 'toggle');
  const toolThumbs = firstRead.querySelector('.chat-tool-images').querySelectorAll('button.chat-image-thumb');
  assert.equal(toolThumbs.length, 2);
  toolThumbs[1].click();
  assert.equal(f.openedImageCalls.at(-1).opts.index, 1);
  assert.equal(f.openedImageCalls.at(-1).opts.images.length, 2);
  toolThumbs[0].focus();
  f.dispatch(toolThumbs[0], 'keydown', { key: 'ArrowRight' });
  assert.equal(f.document.activeElement, toolThumbs[1]);
  f.dispatch(toolThumbs[1], 'keydown', { key: 'ArrowLeft' });
  assert.equal(f.document.activeElement, toolThumbs[0]);

  // 2d. Assistant message combines inline Markdown images + trailing native extra images in one shared gallery.
  const asst = f.chat.list.querySelector('.chat-message[data-role="assistant"]');
  const mdBtns = asst.querySelectorAll('button.chat-md-image');
  const extraBtns = asst.querySelector('.chat-message-images').querySelectorAll('button.chat-image-thumb');
  assert.equal(mdBtns.length, 2);
  assert.equal(extraBtns.length, 2);
  mdBtns[1].click();
  assert.equal(f.openedImageCalls.at(-1).opts.index, 1);
  assert.equal(f.openedImageCalls.at(-1).opts.images.length, 4);
  assert.deepEqual(
    [...f.openedImageCalls.at(-1).opts.images.map((x) => x.name)],
    ['图一', '图二', 'extra-three.jpg', 'extra-four.jpg'],
  );
  extraBtns[1].click();
  assert.equal(f.openedImageCalls.at(-1).opts.index, 3);
  assert.equal(f.openedImageCalls.at(-1).opts.images.length, 4);
  extraBtns[0].focus();
  f.dispatch(extraBtns[0], 'keydown', { key: 'ArrowRight' });
  assert.equal(f.document.activeElement, extraBtns[1]);

  // 2e. Streaming update reusing leading block DOM keeps shared gallery synchronized!
  const firstBlockBefore = asst.querySelector('.sv-text').childNodes[0];
  Object.defineProperty(firstBlockBefore, 'outerHTML', { value: '<p>same-prefix</p>', configurable: true });
  const origRenderMarkdown = f.context.renderMarkdown;
  f.context.renderMarkdown = (...args) => {
    const blocks = origRenderMarkdown(...args);
    if (blocks[0]) Object.defineProperty(blocks[0], 'outerHTML', { value: '<p>same-prefix</p>', configurable: true });
    return blocks;
  };
  const streamedItems = items.map((it) => (it.id === 'a1'
    ? { ...it, text: `${it.text}\n\n第三张 ![图三](docs/three.png)` }
    : it));
  f.setPage(streamedItems);
  await f.chat.load('latest');
  assert.equal(asst.querySelector('.sv-text').childNodes[0], firstBlockBefore, 'leading block reused during streaming');
  // Clicking reused inline image #0 sees all 5 images!
  firstBlockBefore.querySelector('button.chat-md-image').click();
  assert.equal(f.openedImageCalls.at(-1).opts.index, 0);
  assert.equal(f.openedImageCalls.at(-1).opts.images.length, 5);
  assert.deepEqual(
    [...f.openedImageCalls.at(-1).opts.images.map((x) => x.name)],
    ['图一', '图二', '图三', 'extra-three.jpg', 'extra-four.jpg'],
  );
  // Clicking trailing extra image #1 sees shifted index 4 in the same 5-image gallery!
  const updatedExtraBtns = asst.querySelector('.chat-message-images').querySelectorAll('button.chat-image-thumb');
  updatedExtraBtns[1].click();
  assert.equal(f.openedImageCalls.at(-1).opts.index, 4);
  assert.equal(f.openedImageCalls.at(-1).opts.images.length, 5);
});

test('Adaptive fluid Chat width CSS + pane-head icon controls + persisted ChatNavigation wideBtn toggle, multi-pane sync, and dispose cleanup', (t) => {
  // 1. Verify CSS rules for fluid default width, .chat-wide override, pane-head alignment, collapsible .chat-navigation, and narrow-pane hiding.
  const css = fs.readFileSync(new URL('../../css/agent-chat.css', import.meta.url), 'utf8');
  assert.match(css, /\.agent-chat\s*\{[^}]*--chat-width:\s*clamp\(920px,\s*86cqw,\s*1360px\);/);
  assert.match(css, /\.agent-chat\.chat-wide\s*\{[^}]*--chat-width:\s*100%;/);
  assert.match(css, /\.chat-navigation\[hidden\]\s*\{\s*display:\s*none;\s*\}/);
  assert.match(css, /\.pane-term\.chat-active \.pane-head \.pane-model,\s*\.pane-term\.chat-active \.pane-head \.dq-toggle\s*\{\s*display:\s*none;\s*\}/);
  assert.match(css, /@container\s+pane\s*\(max-width:\s*640px\)\s*\{[^}]*\.chat-wide-toggle\s*\{[^}]*display:\s*none;/);

  // 2. Verify ChatNavigation actions mount into pane.head before .agent-chat-toggle, stay hidden until chat is active, and use icon-only buttons with aria-label.
  const f = chatFixture(t, { managed: true });
  f.context.icon = (name) => f.context.h('span.i', { dataset: { icon: name } });

  const makePane = (id) => {
    const p = {
      hostID: SELF_HOST, ws: 'workspace', id, key: `terminal:${id}`, ctx: 'root:/repo',
      agent: { run: 'run-1', engine: 'claude' }, info: {},
      el: f.context.h('section'), head: f.context.h('header', f.context.h('div.acts')), host: f.context.h('div'),
      markSeen() {}, flushOutbox() {}, refit() {}, focus() {},
    };
    p.el.append(p.head, p.host);
    f.document.body.append(p.el);
    return p;
  };

  const nav1 = f.chat.navigation;
  const actions = f.pane.head.querySelector('.chat-navigation-actions');
  assert.equal(actions, nav1.actions, 'chat-navigation-actions mounts inside pane.head');
  assert.equal(nav1.el.querySelector('.chat-navigation-actions'), null, 'chat-navigation drawer no longer renders a permanent 4th action strip');
  assert.equal(nav1.el.hidden, true, 'chat-navigation drawer stays hidden (0px) when search/outline panel is closed');
  assert.equal(actions.hidden, true, 'pane-head nav actions stay hidden while pane is in terminal mode');
  assert.equal(f.chat.terminalBtn.getAttribute('aria-label'), '终端');
  assert.equal(f.chat.chatBtn.getAttribute('aria-label'), '聊天');
  assert.equal(f.chat.terminalBtn.textContent, '', 'terminal switcher button is icon-only');
  assert.equal(f.chat.chatBtn.textContent, '', 'chat switcher button is icon-only');
  assert.equal(nav1.searchBtn.getAttribute('aria-label'), '查找');
  assert.equal(nav1.outlineBtn.getAttribute('aria-label'), '提问目录');
  assert.equal(nav1.wideBtn.getAttribute('aria-label'), '铺满');
  assert.equal(nav1.searchBtn.textContent, '', 'search button is icon-only');
  assert.equal(nav1.outlineBtn.textContent, '', 'outline button is icon-only');
  assert.equal(nav1.wideBtn.textContent, '', 'wide button is icon-only');
  assert.deepEqual([...actions.children], [nav1.searchBtn, nav1.outlineBtn, nav1.wideBtn], 'wideBtn placed after outlineBtn inside .chat-navigation-actions');
  f.chat.setActive(true);
  assert.equal(actions.hidden, false, 'pane-head nav actions become visible when chat view is active');
  // Ctrl+F from pane-head navigation actions opens Chat search when chat is active.
  f.chat.identity = { engine: 'claude', session: 'sess-1' };
  f.chat.waiting = false;
  nav1.query.select = () => {};
  nav1.updateReady(true);
  f.dispatch(nav1.outlineBtn, 'keydown', { key: 'f', ctrlKey: true });
  assert.equal(nav1.panel.hidden, false, 'Ctrl+F on pane-head nav button opens search panel');
  assert.equal(nav1.el.hidden, false);
  assert.equal(nav1.mode, 'search');
  nav1.close();
  f.chat.setActive(false);
  assert.equal(actions.hidden, true, 'pane-head nav actions hide again when switching back to terminal view');
  assert.equal(nav1.wideBtn.disabled, false);
  nav1.updateReady(false);
  assert.equal(nav1.searchBtn.disabled, true);
  assert.equal(nav1.outlineBtn.disabled, true);
  assert.equal(nav1.wideBtn.disabled, false, 'wideBtn stays enabled when updateReady(false)');
  assert.equal(nav1.wideBtn.getAttribute('aria-pressed'), 'false');
  assert.equal(nav1.wideBtn.title, '铺满当前窗格宽度');
  assert.equal(f.chat.el.classList.contains('chat-wide'), false);
  f.document.documentElement ??= f.context.h('html');
  f.context.app.settings = { chatWidth: 'comfortable', chatTextSize: 'standard', chatFoldPrompts: true };
  let savedWidth;
  f.context.saveSettings = () => {
    savedWidth = f.context.app.settings.chatWidth;
    vm.runInContext('applyReadingSettings(app.settings)', f.context);
  };

  let resize1 = 0, resize2 = 0;
  f.chat.scheduleResizeInput = () => { resize1++; };
  const chat2 = new f.context.AgentChat(makePane('term-2'));
  chat2.resizeInput = () => {};
  chat2.schedulePoll = () => {};
  chat2.scheduleResizeInput = () => { resize2++; };
  const nav2 = chat2.navigation;
  assert.equal(vm.runInContext('liveNavs.size', f.context), 2);
  assert.equal(nav2.wideBtn.querySelector('.i').dataset.icon, 'maximize');

  // Toggle ON via pane 1 -> persists full width and syncs both panes immediately.
  nav1.wideBtn.click();
  assert.equal(savedWidth, 'full');
  for (const [chat, nav] of [[f.chat, nav1], [chat2, nav2]]) {
    assert.equal(chat.el.classList.contains('chat-wide'), true);
    assert.equal(nav.wideBtn.getAttribute('aria-pressed'), 'true');
    assert.equal(nav.wideBtn.title, '恢复自适应适中页宽');
    assert.equal(nav.wideBtn.querySelector('.i').dataset.icon, 'restore');
  }
  assert.equal(resize1, 1);
  assert.equal(resize2, 1);

  // A third AgentChat created while full width is active starts wide immediately.
  const chat3 = new f.context.AgentChat(makePane('term-3'));
  chat3.resizeInput = () => {};
  chat3.schedulePoll = () => {};
  let resize3 = 0;
  chat3.scheduleResizeInput = () => { resize3++; };
  assert.equal(vm.runInContext('liveNavs.size', f.context), 3);
  assert.equal(chat3.el.classList.contains('chat-wide'), true);
  assert.equal(chat3.navigation.wideBtn.getAttribute('aria-pressed'), 'true');
  assert.equal(chat3.navigation.wideBtn.title, '恢复自适应适中页宽');
  assert.equal(chat3.navigation.wideBtn.querySelector('.i').dataset.icon, 'restore');

  // Dispose pane 2 -> removed from liveNavs; subsequent toggle only updates live panes 1 & 3.
  let nav2ApplyCalls = 0;
  const origNav2Apply = nav2.applyWide.bind(nav2);
  nav2.applyWide = (...args) => { nav2ApplyCalls++; return origNav2Apply(...args); };
  chat2.dispose();
  assert.equal(vm.runInContext('liveNavs.size', f.context), 2);

  chat3.navigation.wideBtn.click();
  assert.equal(savedWidth, 'comfortable');
  assert.equal(nav2ApplyCalls, 0, 'disposed ChatNavigation is removed from liveNavs and never called again');
  assert.equal(chat2.el.classList.contains('chat-wide'), true, 'disposed pane DOM untouched');
  for (const [chat, nav] of [[f.chat, nav1], [chat3, chat3.navigation]]) {
    assert.equal(chat.el.classList.contains('chat-wide'), false);
    assert.equal(nav.wideBtn.getAttribute('aria-pressed'), 'false');
    assert.equal(nav.wideBtn.title, '铺满当前窗格宽度');
    assert.equal(nav.wideBtn.querySelector('.i').dataset.icon, 'maximize');
  }
  assert.equal(resize1, 2);
  assert.equal(resize2, 1);
  assert.equal(resize3, 1);

  chat3.dispose();
  assert.equal(vm.runInContext('liveNavs.size', f.context), 1);
  f.chat.dispose();
  assert.equal(vm.runInContext('liveNavs.size', f.context), 0);
});

test('ChatRail validates the first read and never restores ticks from a previous session', async (t) => {
  const f = chatFixture(t, { managed: false });
  const { chat } = f;
  const data = { userTurns: [{ id: 'u1', nativeId: 'u1', text: 'current', offset: 0 }] };
  f.setUserTurns({ notModified: false, etag: '"first"', data });
  f.setPage([]);
  await chat.load('latest');
  await flush();
  const rail = chat.rail;
  assert.equal(f.apiCalls.userTurns[0].etag, '');
  for (const changed of [true, false]) {
    let finish;
    f.setUserTurns(() => new Promise((resolve, reject) => {
      finish = () => changed ? reject({ status: 409 }) : resolve({ notModified: false, etag: '"old"', data: { userTurns: [] } });
    }));
    const pending = rail.loadTurns();
    chat.identity = { ...chat.identity, session: changed ? 'sess-2' : 'sess-3' };
    rail.onSessionReset();
    f.setUserTurns({ notModified: false, etag: '"fresh"', data });
    await rail.loadTurns();
    assert.equal(f.apiCalls.userTurns.at(-1).etag, '');
    finish();
    await pending;
    f.setUserTurns({ notModified: true, etag: '"fresh"' });
    await rail.loadTurns();
    assert.equal(f.apiCalls.userTurns.at(-1).etag, '"fresh"');
    assert.equal(rail.turns[0]?.text, 'current');
    assert.equal(rail.turnsStale, false);
  }

  f.setUserTurns({ notModified: false, etag: '', data });
  await rail.loadTurns();
  f.setUserTurns(() => { throw { status: 409, code: 'session_changed' }; });
  await rail.loadTurns();
  assert.equal(f.apiCalls.userTurns.at(-1).etag, '', 'untagged 200 invalidates the previous ETag');
  assert.equal(rail.turns.length, 0);
  assert.equal(rail.el.hidden, true);
  assert.equal(rail.loadTimer, 0);
  assert.equal(rail.turnsStale, true);
});

test('r29-1-client: ChatRail debounces activity bursts, deduplicates revisions (incl. mid-flight), and skips history/trim refetches', async (t) => {
  const f = chatFixture(t, { managed: true });
  let turnsData = [
    { id: 'u1:0', nativeId: 'u1', offset: 100, text: 'turn 1' },
    { id: 'u2:0', nativeId: 'u2', offset: 200, text: 'turn 2' },
  ];
  let pendingResolve = null;
  let holdNext = false;
  f.setUserTurns(() => {
    if (holdNext) {
      holdNext = false;
      return new Promise((resolve) => { pendingResolve = resolve; });
    }
    return { notModified: false, etag: '"ut-r29"', data: { userTurns: turnsData } };
  });
  const latestItems = [
    { id: 'u1:0', offset: 100, type: 'message', role: 'user', text: 'turn 1' },
    { id: 'u2:0', offset: 200, type: 'message', role: 'user', text: 'turn 2' },
    { id: 'a2', offset: 250, type: 'message', role: 'assistant', text: 'reply 2' },
  ];
  f.setPage(latestItems, { start: 100, end: 300 });

  // 1. Initial load (!remoteLoaded) fetches immediately without 400ms delay.
  await f.chat.load('latest');
  await flush();
  assert.equal(f.apiCalls.userTurns.length, 1);
  assert.equal(f.chat.rail.remoteLoaded, true);
  assert.equal(f.timers.size, 0);

  // 2. Burst of activity events coalesces into a single 400ms debounced fetch and commits rev-3.
  f.chat.rail.onAgentActivity({ revision: 'rev-1' });
  f.chat.rail.onAgentActivity({ revision: 'rev-2' });
  f.chat.rail.onAgentActivity({ revision: 'rev-3' });
  assert.equal(f.apiCalls.userTurns.length, 1, 'activity burst does not fire synchronously');
  assert.equal(f.timers.size, 1);
  assert.equal([...f.timerDelays.values()][0], 400);
  f.flushTimers();
  await flush();
  assert.equal(f.apiCalls.userTurns.length, 2);
  assert.equal(f.chat.rail.lastEventRev, 'rev-3', 'commits pendingEventRev even when /user-turns omits revision');

  // 3. Repeating the committed revision is deduplicated with zero fetches and zero timers.
  f.chat.rail.onAgentActivity({ revision: 'rev-3' });
  assert.equal(f.apiCalls.userTurns.length, 2);
  assert.equal(f.timers.size, 0);

  // 4. Mid-flight newer revision schedules one 400ms follow-up (not 0ms recursion) and commits newer rev.
  holdNext = true;
  f.chat.rail.onAgentActivity({ revision: 'rev-4' });
  f.flushTimers();
  await flush();
  assert.equal(f.apiCalls.userTurns.length, 3);
  assert.equal(f.chat.rail.loading, true);
  f.chat.rail.onAgentActivity({ revision: 'rev-5' });
  pendingResolve({ notModified: false, etag: '"ut-r29-4"', data: { userTurns: turnsData } });
  await flush();
  assert.equal(f.chat.rail.lastEventRev, 'rev-4');
  assert.equal(f.chat.rail.pendingEventRev, 'rev-5', 'newer mid-flight revision preserved');
  assert.equal(f.apiCalls.userTurns.length, 3, 'follow-up waits for 400ms debounce instead of 0ms recursion');
  assert.equal(f.timers.size, 1);
  assert.equal([...f.timerDelays.values()][0], 400);
  f.flushTimers();
  await flush();
  assert.equal(f.apiCalls.userTurns.length, 4);
  assert.equal(f.chat.rail.lastEventRev, 'rev-5');
  assert.equal(f.chat.rail.pendingEventRev, '');

  // 5. History jumps (before / after / around) and 300-block trim of older user turns trigger ZERO refetches.
  const callsBeforeHistory = f.apiCalls.userTurns.length;
  f.api.terminalChat = async (_id, q = {}) => {
    if ('before' in q) {
      return {
        identity: f.chat.identity, source: 'src-1', start: 0, end: 100, newer: true,
        items: [{ id: 'u0:0', offset: 0, type: 'message', role: 'user', text: 'older turn 0' }],
      };
    }
    if ('around' in q) {
      return {
        identity: f.chat.identity, source: 'src-1', start: 0, end: 100, newer: true,
        items: [{ id: 'u0:0', offset: 0, type: 'message', role: 'user', text: 'older turn 0' }],
      };
    }
    if ('after' in q) {
      return {
        identity: f.chat.identity, source: 'src-1', start: 100, end: 300, newer: false,
        items: latestItems,
      };
    }
    return {
      identity: f.chat.identity, source: 'src-1', start: 100, end: 300, newer: false,
      items: latestItems,
    };
  };
  await f.chat.load('before');
  assert.equal(f.apiCalls.userTurns.length, callsBeforeHistory);
  assert.equal(f.timers.size, 0);
  await f.chat.locateMessage({ id: 'u0:0', offset: 0 });
  assert.equal(f.apiCalls.userTurns.length, callsBeforeHistory);
  assert.equal(f.timers.size, 0);
  await f.chat.load('after');
  assert.equal(f.apiCalls.userTurns.length, callsBeforeHistory);
  assert.equal(f.timers.size, 0);
  // Returning to latest with unchanged newest user turn also triggers 0 refetches.
  await f.chat.latest();
  assert.equal(f.apiCalls.userTurns.length, callsBeforeHistory);
  assert.equal(f.timers.size, 0);

  // 300-block window trim removing older u1:0 while newest u2:0 stays unchanged triggers 0 refetches.
  const trimmedItems = [
    { id: 'u2:0', offset: 200, type: 'message', role: 'user', text: 'turn 2' },
    { id: 'a2', offset: 250, type: 'message', role: 'assistant', text: 'reply 2' },
    { id: 'a3', offset: 310, type: 'message', role: 'assistant', text: 'more output' },
  ];
  f.api.terminalChat = async () => ({
    identity: f.chat.identity, source: 'src-1', start: 200, end: 350, newer: false,
    items: trimmedItems,
  });
  await f.chat.latest();
  assert.equal(f.apiCalls.userTurns.length, callsBeforeHistory, 'trimming older user messages must not refetch');
  assert.equal(f.timers.size, 0);

  // 6. Returning to latest with a brand-new user turn schedules a coalesced fetch and updates turns.
  turnsData = [...turnsData, { id: 'u3:0', nativeId: 'u3', offset: 400, text: 'turn 3' }];
  f.api.terminalChat = async () => ({
    identity: f.chat.identity, source: 'src-1', start: 200, end: 450, newer: false,
    items: [...trimmedItems, { id: 'u3:0', offset: 400, type: 'message', role: 'user', text: 'turn 3' }],
  });
  await f.chat.latest();
  assert.equal(f.timers.size, 1);
  assert.equal([...f.timerDelays.values()][0], 400);
  f.flushTimers();
  await flush();
  assert.equal(f.apiCalls.userTurns.length, callsBeforeHistory + 1);
  assert.equal(f.chat.rail.turns.length, 3);
});

test('r29-4: ChatRail.onScroll preserves .current/navIndex on clamped near-bottom activate(), cancels stale scrollFrame, and clears navIndex on user scroll', async (t) => {
  const f = chatFixture(t, { managed: true });
  const items = [
    { id: 'u0:0', offset: 0, type: 'message', role: 'user', text: 'first turn' },
    { id: 'a0', offset: 50, type: 'message', role: 'assistant', text: 'reply 0' },
    { id: 'u1:0', offset: 100, type: 'message', role: 'user', text: 'second turn' },
    { id: 'a1', offset: 150, type: 'message', role: 'assistant', text: 'reply 1' },
    { id: 'u2:0', offset: 200, type: 'message', role: 'user', text: 'last near-bottom turn' },
  ];
  f.setUserTurns({
    notModified: false,
    etag: '"ut-jump"',
    data: {
      userTurns: [
        { id: 'u0:0', nativeId: 'u0', offset: 0, text: 'first turn' },
        { id: 'u1:0', nativeId: 'u1', offset: 100, text: 'second turn' },
        { id: 'u2:0', nativeId: 'u2', offset: 200, text: 'last near-bottom turn' },
      ],
    },
  });
  f.setPage(items);
  await f.chat.load('latest');
  await flush();

  const rail = f.chat.rail;
  const userNodes = f.chat.list.querySelectorAll('.chat-message[data-role="user"]');
  assert.equal(userNodes.length, 3);

  // Model clamped scroller (maxScroll = 300): jumping to last turn (y=500) clamps scrollTop to 300,
  // leaving u1 above threshold (top=20) and u2 below threshold (top=200).
  let scrollTopVal = 0;
  Object.defineProperty(f.chat.scroller, 'scrollTop', {
    get: () => scrollTopVal,
    set: (v) => { scrollTopVal = Math.max(0, Math.min(300, Number(v) || 0)); },
    configurable: true,
  });
  f.chat.scroller.getBoundingClientRect = () => ({ top: 0, bottom: 400, left: 0, right: 600, width: 600, height: 400 });
  const nodeOffsets = [0, 320, 500];
  userNodes.forEach((node, i) => {
    node.getBoundingClientRect = () => ({ top: nodeOffsets[i] - scrollTopVal, bottom: nodeOffsets[i] - scrollTopVal + 40, left: 0, right: 600, width: 600, height: 40 });
  });

  // Queue a stale pre-jump scrollFrame before activating!
  f.dispatch(f.chat.scroller, 'scroll');
  assert.equal(rail.scrollFrame > 0, true, 'pre-jump scroll queued a rAF');

  // Activate last turn (index 2): scrollTop clamps to 300, pre-jump scrollFrame is cancelled, jumpLock arms with jumpScrollTop=300.
  assert.equal(await rail.activate(2), true);
  assert.equal(scrollTopVal, 300);
  assert.equal(rail.scrollFrame, 0, 'pre-jump scrollFrame cancelled by armPostJumpLock');
  assert.equal(rail.jumpLock, true);
  assert.equal(rail.jumpScrollTop, 300);
  assert.equal(rail.currentIndex, 2);
  assert.equal(rail.navIndex, 2);

  // Async programmatic scroll event arrives at clamped scrollTop=300, then frames flush:
  // .current / aria-current / currentIndex / navIndex MUST stay on last turn (index 2), NOT snap back to index 1!
  f.dispatch(f.chat.scroller, 'scroll');
  f.flushFrames();
  assert.equal(rail.currentIndex, 2, 'clamped near-bottom jump keeps currentIndex on last turn');
  assert.equal(rail.navIndex, 2, 'clamped near-bottom jump keeps navIndex on last turn');
  const ticks = rail.track.querySelectorAll('.agent-rail-tick');
  assert.equal(ticks[2].classList.contains('current'), true);
  assert.equal(ticks[2].getAttribute('aria-current'), 'true');
  assert.equal(ticks[1].classList.contains('current'), false);

  // Subsequent genuine user scroll clears navIndex and updates currentIndex from scroll position.
  scrollTopVal = 290;
  f.dispatch(f.chat.scroller, 'scroll');
  f.flushFrames();
  assert.equal(rail.navIndex, null, 'user scroll clears navIndex');
  assert.equal(rail.currentIndex, 1, 'user scroll updates currentIndex from viewport');

  // Same-frame user scroll (>1px away from jumpScrollTop while jumpLock is still armed) clears navIndex and updates current.
  scrollTopVal = 0;
  assert.equal(await rail.activate(2), true);
  assert.equal(rail.jumpLock, true);
  scrollTopVal = 10; // user scrolled far away on same frame before jump scroll settled
  f.dispatch(f.chat.scroller, 'scroll');
  f.flushFrames();
  assert.equal(rail.navIndex, null, 'same-frame user scroll >1px away clears navIndex');
  assert.equal(rail.currentIndex, 0);
});

test('r29-6: userBubbleMedia, collectTurnImages, buildToolImages, and toolNode edit links expand ~/ via hostHome()', async (t) => {
  const f = chatFixture(t, { managed: true });
  const opened = [];
  f.context.openLocalPath = (arg) => opened.push(arg);
  const items = [
    { id: 'u1:0', offset: 100, type: 'message', role: 'user', cwd: '/repo', text: 'check screenshot', images: [{ path: '~/shots/user-bug.png' }] },
    { id: 'c1', call: 'c1', offset: 200, type: 'tool', name: 'Read', cwd: '/repo', text: JSON.stringify({ file_path: '~/shots/tool-fallback.png' }) },
    { id: 'r1', call: 'c1', offset: 250, type: 'result', text: '' },
    { id: 'c2', call: 'c2', offset: 300, type: 'tool', name: 'Read', cwd: '/repo', text: JSON.stringify({ file_path: '/repo/other.png' }) },
    { id: 'r2', call: 'c2', offset: 350, type: 'result', text: '', images: [{ path: '~/shots/tool-native.webp' }] },
    { id: 'e1', call: 'e1', offset: 400, type: 'tool', name: 'Edit', cwd: '/repo', text: JSON.stringify({ file_path: '~/notes/todo.md', patch: '-a\n+b\n' }) },
    { id: 'er1', call: 'e1', offset: 450, type: 'result', text: 'ok' },
  ];
  f.setPage(items);
  await f.chat.load('latest');

  // 1. userBubbleMedia resolves native it.images ~/ path against app.home (NOT /repo/~/...).
  const userImg = f.chat.list.querySelector('.chat-message[data-role="user"] .chat-message-images img');
  assert.ok(userImg);
  assert.match(userImg.getAttribute('src'), /path=%2Fhome%2Ftester%2Fshots%2Fuser-bug\.png/);

  // 2. collectTurnImages resolves both fallback imagePath and native tool result images with ~/.
  const turnImgs = [...f.chat.list.querySelectorAll('.chat-turn-images img')].map((el) => el.getAttribute('src'));
  assert.equal(turnImgs.length, 2);
  assert.match(turnImgs[0], /path=%2Fhome%2Ftester%2Fshots%2Ftool-fallback\.png/);
  assert.match(turnImgs[1], /path=%2Fhome%2Ftester%2Fshots%2Ftool-native\.webp/);

  // 3. Expanded buildToolImages resolves ~/ with opts.home, and toolNode edit button opens expanded path.
  const readsDetails = f.chat.list.querySelector('.chat-tool[data-tool="reads"]');
  readsDetails.open = true;
  f.dispatch(readsDetails, 'toggle');
  const readTools = [...readsDetails.querySelector('.chat-read-run').children];
  for (const rt of readTools) { rt.open = true; f.dispatch(rt, 'toggle'); }
  assert.match(readTools[0].querySelector('.chat-tool-images img').getAttribute('src'), /path=%2Fhome%2Ftester%2Fshots%2Ftool-fallback\.png/);
  assert.match(readTools[1].querySelector('.chat-tool-images img').getAttribute('src'), /path=%2Fhome%2Ftester%2Fshots%2Ftool-native\.webp/);

  const editBtn = f.chat.list.querySelector('.chat-tool[data-tool="edit"] button.chat-file');
  assert.ok(editBtn, '~/ edit file link is openable when hostHome() is set');
  editBtn.click();
  assert.equal(opened.at(-1).path, '/home/tester/notes/todo.md');

  // 4. When app.home is empty, ~/ stays unopenable and never concatenates onto cwd.
  f.context.app.home = '';
  const noHomeMedia = f.chat.userBubbleMedia({ id: 'u1:0', offset: 100, cwd: '/repo', text: '', images: [{ path: '~/shots/user-bug.png' }] });
  assert.equal(noHomeMedia.entries.length, 0);
  const noHomeTurn = f.chat.collectTurnImages([
    { type: 'tool', id: 'c1', offset: 200, cwd: '/repo', imagePath: '~/shots/tool-fallback.png', done: true, failed: false },
    { type: 'tool', id: 'c2', offset: 300, cwd: '/repo', images: [{ path: '~/shots/tool-native.webp', offset: 350 }] },
  ]);
  assert.equal(noHomeTurn.length, 0);
  const noHomeEditNode = f.context.chatToolNode(
    tools.toolPresentation({ id: 'e2', call: 'e2', offset: 400, type: 'tool', name: 'Edit', cwd: '/repo', text: JSON.stringify({ file_path: '~/notes/todo.md', patch: '-a\n+b\n' }) }, { text: 'ok' }),
    f.chat.p,
    null,
    f.chat.toolImageOpts(),
  );
  assert.equal(noHomeEditNode.querySelector('button.chat-file'), null, '~/ edit link stays unresolved without home');
  assert.ok(noHomeEditNode.querySelector('.chat-file-unresolved'));
});

test('chat-history-send-race-and-pagination-drop: scrolling back to bottom while detached triggers immediate 0ms catch-up poll', async (t) => {
  const f = chatFixture(t, { managed: true });
  f.setPage([{ id: 'u1', offset: 0, type: 'message', role: 'user', text: 'hello' }], { start: 0, end: 100 });
  await f.chat.load('latest');
  await flush();

  const pollDelays = [];
  f.chat.schedulePoll = (...args) => pollDelays.push(args.length ? args[0] : null);
  f.chat.stuck = false;
  f.chat.tailEnd = 250;
  f.chat.loading = false;
  f.chat.mode = 'latest';

  // Mock scroller near bottom (scrollHeight - clientHeight - scrollTop <= 48).
  Object.defineProperty(f.chat.scroller, 'scrollHeight', { value: 1000, configurable: true });
  Object.defineProperty(f.chat.scroller, 'clientHeight', { value: 400, configurable: true });
  f.chat.scroller.scrollTop = 580;

  // Scroll event transitions stuck false -> true with pending tailEnd -> immediate schedulePoll(0).
  f.dispatch(f.chat.scroller, 'scroll');
  assert.equal(f.chat.stuck, true);
  assert.equal(f.chat.jump.hidden, true);
  assert.deepEqual(pollDelays, [0]);

  // Further scroll events while already stuck do NOT re-trigger schedulePoll(0).
  f.dispatch(f.chat.scroller, 'scroll');
  assert.deepEqual(pollDelays, [0]);

  // Calling bottom() when detached with tailEnd also triggers schedulePoll(0).
  f.chat.stuck = false;
  f.chat.bottom();
  assert.deepEqual(pollDelays, [0, 0]);

  // No immediate catch-up when loading is in flight or in history mode or tailEnd is undefined.
  f.chat.stuck = false; f.chat.loading = true; f.chat.bottom();
  f.chat.stuck = false; f.chat.loading = false; f.chat.mode = 'history'; f.chat.bottom();
  f.chat.stuck = false; f.chat.mode = 'latest'; f.chat.tailEnd = undefined; f.chat.bottom();
  assert.deepEqual(pollDelays, [0, 0]);
});

test('item-9 & item-6: ChatRail skips turnsFromChat when remoteLoaded, bounds scroll rect reads to O(1)/O(log U), skips redundant hover preview rebuilds, and queue fold button sets aria-expanded', async (t) => {
  const f = chatFixture(t, { managed: true });
  const total = 100;
  const turns = Array.from({ length: total }, (_, i) => ({
    id: `u${i}:0`, nativeId: `u${i}`, offset: i * 100, text: `Question ${i}`, answer: `Answer ${i}`,
  }));
  f.setUserTurns({ notModified: false, etag: '"ut-perf"', data: { userTurns: turns } });
  const pageItems = turns.map((u) => ({ id: u.id, offset: u.offset, type: 'message', role: 'user', text: u.text }));
  f.setPage(pageItems);
  await f.chat.load('latest');
  await flush();

  const rail = f.chat.rail;
  assert.equal(rail.remoteLoaded, true);
  assert.equal(rail.turns.length, total);

  // 1. onItemsChanged() skips turnsFromChat() when remoteLoaded === true.
  let fromChatCalls = 0;
  const origFromChat = rail.turnsFromChat.bind(rail);
  rail.turnsFromChat = () => { fromChatCalls++; return origFromChat(); };
  rail.onItemsChanged('tail');
  assert.equal(fromChatCalls, 0, 'onItemsChanged skips turnsFromChat when remoteLoaded is true');

  // 2. updateCurrentFromScroll() bounds getBoundingClientRect() calls to O(1) at tail and O(log U) mid-list.
  const userEls = [...f.chat.list.children].filter((el) => el.dataset?.role === 'user');
  assert.equal(userEls.length, total);
  let rectReads = 0;
  let scrollOffset = 0;
  f.chat.scroller.getBoundingClientRect = () => ({ top: 0, bottom: 400, height: 400 });
  userEls.forEach((el, idx) => {
    el.getBoundingClientRect = () => { rectReads++; return { top: idx * 100 - scrollOffset, height: 80 }; };
  });

  // Tail-first fast path: scrolled to bottom -> all tops <= 48 -> only 1 getBoundingClientRect call!
  scrollOffset = (total - 1) * 100;
  rectReads = 0;
  rail.updateCurrentFromScroll();
  assert.equal(rail.currentIndex, total - 1);
  assert.equal(rectReads, 1, 'tail-first fast path reads only 1 node rect at bottom');

  // Mid-list binary search: scrolled to turn 42 -> O(log2(100)) <= 10 rect reads (instead of 44 linear reads).
  scrollOffset = 42 * 100;
  rectReads = 0;
  rail.updateCurrentFromScroll();
  assert.equal(rail.currentIndex, 42);
  assert.ok(rectReads <= 10, `binary search read ${rectReads} rects (expected <= 10 for 100 turns)`);

  // Scrolled above first turn: 2 rect reads (last + first) -> selects turn 0.
  scrollOffset = -200;
  rectReads = 0;
  rail.updateCurrentFromScroll();
  assert.equal(rail.currentIndex, 0);
  assert.equal(rectReads, 2, 'above-top fast path reads only last and first node rects');

  // 3. Repeated same-tick pointermove/hover skips preview DOM rebuilds.
  let previewRebuilds = 0;
  const origReplace = rail.preview.replaceChildren.bind(rail.preview);
  rail.preview.replaceChildren = (...args) => { previewRebuilds++; return origReplace(...args); };
  rail.track.getBoundingClientRect = () => ({ top: 0, bottom: 900, left: 10, right: 46, width: 36, height: 900 });
  const tickEls = [...rail.track.children];
  for (const el of tickEls) Object.defineProperty(el, 'offsetHeight', { value: 9, configurable: true });
  f.dispatch(tickEls[10], 'pointerdown', { button: 0, pointerId: 7, clientY: 92 });
  assert.equal(rail.activeIndex, 10);
  assert.equal(previewRebuilds, 1);
  // Moving within the same 9px tick (clientY 93, 95, 97) does NOT rebuild preview DOM!
  f.dispatch(rail.track, 'pointermove', { pointerId: 7, clientY: 93 });
  f.dispatch(rail.track, 'pointermove', { pointerId: 7, clientY: 95 });
  f.dispatch(rail.track, 'pointermove', { pointerId: 7, clientY: 97 });
  assert.equal(previewRebuilds, 1, 'same-tick pointermove skips preview DOM rebuilds');
  // Moving onto tick 11 rebuilds preview once.
  f.dispatch(rail.track, 'pointermove', { pointerId: 7, clientY: 103 });
  assert.equal(rail.activeIndex, 11);
  assert.equal(previewRebuilds, 2);
  f.dispatch(rail.track, 'pointercancel', { pointerId: 7 });

  // 4. Queue fold button exposes aria-expanded matching fold state (Item 6).
  f.chat.applyQueueView({
    run: 'run-1',
    state: 'working',
    items: Array.from({ length: 5 }, (_, i) => ({ id: `q-${i}`, text: `queued ${i}`, source: 'chat' })),
    later: [],
    sent: [],
  });
  const moreBtn = f.chat.queuePanel.querySelector('.chat-queue-more');
  assert.ok(moreBtn);
  assert.equal(moreBtn.getAttribute('aria-expanded'), 'false');
  moreBtn.click();
  assert.equal(f.chat.queuePanel.querySelector('.chat-queue-more').getAttribute('aria-expanded'), 'true');
});

test('r32: unwrapPastedContent, stripNativeImagePlaceholders, Codex <image> dedup, ChatRail cleanTurnText, pending/queue image UI & delivery.js/api.js images contract', async (t) => {
  // 1. unwrapPastedContent: paired tags, exact-attribute closing, fenced/inline code preservation, empty wrappers.
  assert.equal(unwrapPastedContent(' '), ' ', 'fast path preserves non-tag whitespace');
  assert.equal(unwrapPastedContent('<pasted_content id="ec50">\n  panic: nil pointer\n</pasted_content id="ec50">\nplease fix'), '  panic: nil pointer\nplease fix');
  assert.equal(unwrapPastedContent('\n\n<pasted_content id="a1">\nhello\n</pasted_content id="a1">\n\n'), 'hello');
  assert.equal(unwrapPastedContent('<pasted_content>part1</pasted_content> and <pasted_content id="2">part2</pasted_content id="2">'), 'part1 and part2');
  assert.equal(unwrapPastedContent('<pasted_content_extra>keep</pasted_content_extra>'), '<pasted_content_extra>keep</pasted_content_extra>');
  assert.equal(unwrapPastedContent('<pasted_content id="1">   \n  </pasted_content id="1">'), '');
  assert.equal(unwrapPastedContent('<pasted_content id="a1"><system-reminder>user pasted log</system-reminder></pasted_content id="a1">'), '<system-reminder>user pasted log</system-reminder>');
  const fencedPasted = '说明：\n```xml\n<pasted_content id="x">demo</pasted_content id="x">\n```\n内联 `<pasted_content id="y">inline</pasted_content id="y">` 保留';
  assert.equal(unwrapPastedContent(fencedPasted), fencedPasted);
  const outerWithFencedInner = '<pasted_content id="outer">\n```xml\n<pasted_content id="outer">inside fence</pasted_content id="outer">\n```\n</pasted_content id="outer">';
  assert.equal(unwrapPastedContent(outerWithFencedInner), '```xml\n<pasted_content id="outer">inside fence</pasted_content id="outer">\n```');
  const fenceImmediatelyAfterOpen = '<pasted_content id="f0">```js\nconsole.log(1)\n```\n</pasted_content id="f0">';
  assert.equal(unwrapPastedContent(fenceImmediatelyAfterOpen), '```js\nconsole.log(1)\n```', 'fence starting immediately after open tag unwraps cleanly in Go parity');
  const multilineInlineCode = '说明 `<pasted_content id="m1">\nfoo\n</pasted_content id="m1">` 原样保留';
  assert.equal(unwrapPastedContent(multilineInlineCode), multilineInlineCode, 'multiline inline code span stays untouched');
  assert.equal(unwrapPastedContent('<pasted_content >space attrs</pasted_content>'), 'space attrs');
  assert.equal(unwrapPastedContent('<pasted_content id="1">no bare close</pasted_content>'), '<pasted_content id="1">no bare close</pasted_content>');
  // normalizeEchoText strips <image>/<pasted_content> without touching hyphenated custom tags.
  assert.equal(receipts.normalizeEchoText('<image-preview>keep</image-preview><pasted_content-foo>bar</pasted_content-foo>'), '<image-preview>keep</image-preview><pasted_content-foo>bar</pasted_content-foo>');

  // 2. stripNativeImagePlaceholders: Codex <image ...>/<\/image> & standalone [Image #N] lines/prefixes vs inline prose.
  assert.equal(stripNativeImagePlaceholders('<image name=[Image #1] path="/tmp/a.png">\n</image>\n请看这张图'), '请看这张图');
  assert.equal(stripNativeImagePlaceholders('<image name=[Image #1] path="/tmp/a.png">\n</image>'), '');
  assert.equal(stripNativeImagePlaceholders('[Image #1]'), '');
  assert.equal(stripNativeImagePlaceholders('[Image #1] [Image #2]'), '');
  assert.equal(stripNativeImagePlaceholders('[Image #1]\n\n帮我看下'), '帮我看下');
  assert.equal(stripNativeImagePlaceholders('[Image #1] 帮我看下'), '帮我看下');
  assert.equal(stripNativeImagePlaceholders('对比 [Image #1] 和 [Image #2]'), '对比 [Image #1] 和 [Image #2]');
  assert.equal(stripNativeImagePlaceholders('[Image #1] 和 [Image #2] 哪个更好'), '[Image #1] 和 [Image #2] 哪个更好');
  assert.equal(stripNativeImagePlaceholders('<image name=[Image #1] path="/tmp/a.png">\n</image>\n对比 [Image #1] 和 [Image #2]'), '对比 [Image #1] 和 [Image #2]');
  const fencedImg = '```xml\n<image name=[Image #1] path="/tmp/a.png">\n</image>\n[Image #1]\n```';
  assert.equal(stripNativeImagePlaceholders(fencedImg), fencedImg);

  // 3. userBubbleMedia & itemNode: Codex dedup (no duplicate Mode B), Claude standalone [Image #N] image-only hides bubble, <pasted_content> unwrapped for display & copy.
  const f = chatFixture(t, { managed: true, engine: 'claude' });
  const items = [
    {
      id: 'codex-u1', offset: 100, type: 'message', role: 'user', cwd: '/repo',
      text: '<image name=[Image #1] path="/tmp/codex-shot.png">\n</image>\n帮我分析报错',
      images: [{ index: 0, type: 'image/png', width: 200, height: 100 }],
    },
    {
      id: 'claude-img-only', offset: 200, type: 'message', role: 'user', cwd: '/repo',
      text: '[Image #1]',
      images: [{ index: 0, type: 'image/png', width: 200, height: 100 }],
    },
    {
      id: 'claude-inline-ref', offset: 300, type: 'message', role: 'user', cwd: '/repo',
      text: '<pasted_content id="p9">\n[Image #1]\n[Image #2]\n对比 [Image #1] 和 [Image #2]\n</pasted_content id="p9">',
      images: [{ index: 0, type: 'image/png' }, { index: 1, type: 'image/png' }],
    },
    {
      id: 'claude-pasted-text', offset: 400, type: 'message', role: 'user', cwd: '/repo',
      text: '<pasted_content id="ec50">\nhello pasted world\n</pasted_content id="ec50">',
    },
  ];
  f.setPage(items);
  await f.chat.load('latest');
  const userNodes = f.chat.list.querySelectorAll('.chat-message[data-role="user"]');
  assert.equal(userNodes.length, 4);
  // Codex: only 1 Mode A thumbnail (no duplicate Mode B path=/tmp/codex-shot.png), clean text & copy.
  assert.equal(userNodes[0].querySelectorAll('.chat-message-images img').length, 1);
  assert.match(userNodes[0].querySelector('.chat-message-images img').getAttribute('src'), /item=codex-u1&index=0/);
  assert.equal(userNodes[0].querySelector('.chat-message-content').textContent.trim(), '帮我分析报错');
  assert.equal(userNodes[0]._msgText, '帮我分析报错');
  // Claude image-only [Image #1] hides empty .chat-message-content.
  assert.equal(userNodes[1].querySelectorAll('.chat-message-images img').length, 1);
  assert.equal(userNodes[1].querySelector('.chat-message-content').hidden, true);
  // Inline [Image #1] prose reference preserved after stripping <pasted_content> and standalone lines.
  assert.equal(userNodes[2].querySelector('.chat-message-content').textContent.trim(), '对比 [Image #1] 和 [Image #2]');
  // Plain pasted text unwraps cleanly for both display and _msgText copy.
  assert.equal(userNodes[3].querySelector('.chat-message-content').textContent.trim(), 'hello pasted world');
  assert.equal(userNodes[3]._msgText, 'hello pasted world');

  // Persona dual delivery (native base64 + <attached_images> fallback path) renders ONLY 1 image tile and strips <attached_images>!
  const personaMedia = f.chat.userBubbleMedia({
    id: 'persona-dual-img', offset: 600, type: 'message', role: 'user', cwd: '/repo',
    text: '[Image #15]\n\n<pasted_content id="ae9f">\n请看图片\n<attached_images>\npath:/home/tester/.persona/uploads/2026-12-24/shot.jpg\n</attached_images>\n</pasted_content id="ae9f">\n',
    images: [{ index: 0, type: 'image/jpeg', width: 320, height: 180 }],
  });
  assert.equal(personaMedia.entries.length, 1);
  assert.match(personaMedia.entries[0].url, /item=persona-dual-img&index=0/);
  assert.equal(personaMedia.displayText, '请看图片');

  // 4. ChatRail cleanTurnText unwraps <pasted_content>, strips Codex <image>, and maps image-only [Image #N] to [图片].
  assert.deepEqual({ ...f.context.cleanTurnText('<pasted_content id="1">\n第一行\n第二行\n</pasted_content id="1">') }, { title: '第一行', rest: '第二行' });
  assert.deepEqual({ ...f.context.cleanTurnText('<image name=[Image #1] path="/tmp/a.png">\n</image>') }, { title: '[图片]', rest: '' });
  assert.deepEqual({ ...f.context.cleanTurnText('[Image #1]\n[Image #2]') }, { title: '[图片]', rest: '' });
  assert.deepEqual({ ...f.context.cleanTurnText('<image name=[Image #1] path="/tmp/a.png">\n</image>\n对比 [Image #1] 和 [Image #2]') }, { title: '对比 [Image #1] 和 [Image #2]', rest: '' });
  // ChatRail copyTurn & draftTurn unwrap <pasted_content> wrappers while leaving composer clean of removed dead state.
  assert.equal(f.chat.slashForced, undefined);
  assert.equal(f.chat.workingEnterMode, undefined);
  f.copied.length = 0;
  f.chat.rail.copyTurn('<pasted_content id="r1">\nrail copied text\n</pasted_content id="r1">');
  assert.equal(f.copied.at(-1)?.text, 'rail copied text');
  f.chat.input.value = '';
  f.chat.rail.draftTurn('<pasted_content id="r2">\nrail draft text\n</pasted_content id="r2">');
  assert.equal(f.chat.input.value, 'rail draft text');
  f.chat.input.value = '';

  // 5. renderPending & renderQueue show [图片]/[N 张图片] fallback and 附图 N 张 badge (and cache key tracks image count).
  f.chat.pending = [
    { id: 'p-img-1', text: '', images: ['/tmp/a.png'], kind: 'sending', status: '正在发送…', context: { identity: f.chat.identity, source: 'src-1', hostID: SELF_HOST, ws: 'workspace', terminal: 'term-1', run: 'run-1' } },
    { id: 'p-img-2', text: '', images: ['/tmp/a.png', '/tmp/b.png'], kind: 'sending', status: '正在发送…', context: { identity: f.chat.identity, source: 'src-1', hostID: SELF_HOST, ws: 'workspace', terminal: 'term-1', run: 'run-1' } },
  ];
  f.chat.renderPending();
  const pendingSummaries = [...f.chat.receiptList.querySelectorAll('.chat-receipt-message summary')].map((el) => el.textContent);
  assert.deepEqual(pendingSummaries, ['[图片]', '[2 张图片]']);
  const pendingBadges = [...f.chat.receiptList.querySelectorAll('.chat-queue-badge')].map((el) => el.textContent);
  assert.deepEqual(pendingBadges, ['附图 1 张', '附图 2 张']);

  f.chat.applyQueueView({
    run: 'run-1', state: 'working',
    items: [
      { id: 'qi-1', text: '', images: ['/tmp/a.png'], source: 'chat' },
      { id: 'qi-2', text: '带文字的图', images: ['/tmp/a.png', '/tmp/b.png'], source: 'chat' },
    ],
    later: [{ id: 'ql-1', text: '', images: ['/tmp/c.png', '/tmp/d.png', '/tmp/e.png'], not_before: '2026-12-09T12:00:00Z', source: 'chat' }],
    sent: [],
  });
  const qTexts = [...f.chat.queuePanel.querySelectorAll('.chat-queue-text')].map((el) => el.textContent);
  assert.deepEqual(qTexts, ['[图片]', '带文字的图', '[3 张图片]']);
  const qBadges = [...f.chat.queuePanel.querySelectorAll('.chat-queue-badge')].map((el) => el.textContent);
  assert.ok(qBadges.includes('附图 1 张') && qBadges.includes('附图 2 张') && qBadges.includes('附图 3 张'));

  // Updating images count alone invalidates renderQueue cache key!
  f.chat.applyQueueView({
    run: 'run-1', state: 'working',
    items: [
      { id: 'qi-1', text: '', images: ['/tmp/a.png', '/tmp/z.png'], source: 'chat' },
    ],
    later: [], sent: [],
  });
  assert.equal(f.chat.queuePanel.querySelector('.chat-queue-text').textContent, '[2 张图片]');
  assert.equal(f.chat.queuePanel.querySelector('.chat-queue-badge').textContent, '附图 2 张');

  // Editing a queued image+text item to empty text updates pending receipt text to "" so image-only echo reconciles cleanly!
  f.chat.pending = [
    {
      id: 'p-edit-img', queueItemId: 'qi-edit', text: 'old caption', images: ['/tmp/a.png'],
      draft: 'old caption', kind: 'queued', queueDelivered: false, boundaryOffset: 400,
      status: '已排队 · 等待 Agent 接收',
      context: { identity: f.chat.identity, source: 'src-1', hostID: SELF_HOST, ws: 'workspace', terminal: 'term-1', run: 'run-1' },
    },
  ];
  f.chat.applyQueueView({
    run: 'run-1', state: 'working',
    items: [{ id: 'qi-edit', text: '', images: ['/tmp/a.png'], source: 'chat' }],
    later: [], sent: [],
  });
  assert.equal(f.chat.pending[0].text, '', 'queued edit to empty text syncs onto pending receipt');
  f.chat.applyQueueView({
    run: 'run-1', state: 'done',
    items: [], later: [], sent: ['qi-edit'], sentOffsets: { 'qi-edit': 450 },
  });
  f.setPage([
    ...items,
    { id: 'echo-img-only', offset: 500, type: 'message', role: 'user', cwd: '/repo', text: '', images: [{ index: 0, type: 'image/png' }] },
  ]);
  await f.chat.load('latest');
  assert.equal(f.chat.pending.length, 0, 'edited image-only queued receipt reconciles against image-only echo');

  // 6. delivery.js & api.js: omit "images" when empty, pass images on managed enqueue & unmanaged terminalQuick, data:"" for image-only unmanaged, openQueue renders badges/fallback & allows empty-text edit with images.
  const apiSrc = read('api.js');
  const delSrc = read('delivery.js');
  const reqCalls = [];
  const quickCalls = [];
  const writeCalls = [];
  const enqueueCalls = [];
  const editCalls = [];
  const fakeApiCtx = vm.createContext({
    enc: encodeURIComponent,
    req: async (method, url, body, opts) => { reqCalls.push({ method, url, body, opts }); return { ok: true }; },
    ApiError: class ApiError extends Error {},
  });
  const tqStart = apiSrc.indexOf('terminalQuick: async');
  const tqEnd = apiSrc.indexOf('compactTerminal:', tqStart);
  vm.runInContext(`globalThis.apiPart = { ${apiSrc.slice(tqStart, tqEnd)} };`, fakeApiCtx);
  await fakeApiCtx.apiPart.terminalQuick('t1', 'hello', true, { target: { run: '' } });
  assert.equal('images' in reqCalls[0].body, false, 'terminalQuick omits "images" key when empty');
  await fakeApiCtx.apiPart.terminalQuick('t1', '', true, { images: ['/tmp/x.png'], target: { engine: 'claude' } });
  assert.deepEqual(reqCalls[1].body.images, ['/tmp/x.png']);
  assert.equal(reqCalls[1].body.data, '');

  const delDom = createDOM();
  let currentQueueView = {
    run: 'run-m', ws: 'ws-1', state: 'working', identity: { run: 'run-m', engine: 'claude', session: 's1' },
    items: [{ id: 'it-1', text: '', images: ['/tmp/1.png', '/tmp/2.png'], submit: true, source: 'chat', created: 't1', updated: 't1', target: { run: 'run-m', engine: 'claude', session: 's1' } }],
    later: [{ id: 'lat-1', text: '', images: ['/tmp/3.png'], not_before: '2026-12-09T12:00:00Z', source: 'chat', created: 't1', updated: 't1', target: { run: 'run-m', engine: 'claude', session: 's1' } }],
    nativeSources: [],
  };
  let modalBody = null;
  let closeModal = null;
  const delCtx = vm.createContext({
    ...delDom, M: delivery, console, AbortController, Set, Map, Date, JSON, Promise,
    app: {
      wsId: 'ws-1',
      ui: { ctx: 'ctx-1' },
      terms: new Map([
        ['tm', { id: 'tm', agent: { run: 'run-m' }, cwd: '/repo' }],
        ['tu', { id: 'tu', unmanaged: { engine: 'claude' }, cwd: '/repo' }],
        ['ts', { id: 'ts', cwd: '/repo' }],
      ]),
      agents: new Map([['run-m', { run: 'run-m', terminal: 'tm', queued: 0 }]]),
    },
    activeHostID: () => 'h1',
    paneOf: (id) => id === 'tu' ? { id, isAgentPane: true, info: { title: 'manual', cwd: '/repo' } } : { id, isAgentPane: false, info: { title: id, cwd: '/repo' } },
    targetTerminal: () => null,
    agentName: () => 'Agent',
    confirmHanded: async () => true,
    focusTerminal() {},
    setQueued() {},
    render() {},
    toast() {},
    toastError() {},
    errorLine: (e) => e.message,
    errorView: (e) => e.message,
    deferRender: () => false,
    copyLater: async () => {},
    confirmDialog: async () => true,
    quickSend: async (id, data, submit, opts) => { quickCalls.push({ id, data, submit, opts }); return { ok: true }; },
    writeTo: async (id, data) => { writeCalls.push({ id, data }); return true; },
    apiFor: () => ({
      enqueue: async (run, body, opts) => { enqueueCalls.push({ run, body, opts }); return { delivered: true }; },
      queue: async () => currentQueueView,
      queueItem: async (_run, id) => ({
        run: 'run-m', ws: 'ws-1', identity: currentQueueView.identity, later: false,
        item: currentQueueView.items.find((x) => x.id === id),
      }),
      editQueued: async (run, id, body) => { editCalls.push({ run, id, body }); return { queue: currentQueueView }; },
    }),
    modal: ({ body, init }) => new Promise((resolve) => {
      closeModal = resolve;
      modalBody = body;
      init?.({ close: () => resolve(null), box: { querySelectorAll: () => [] } });
    }),
  });
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter();globalThis.icon = () => h('span');`, delCtx);
  const deliverBody = section(delSrc, 'export async function deliver(', '// Where a target Agent');
  const openQueueBody = section(delSrc, 'let dialog = null;', '// ---------- composer ----------');
  vm.runInContext(`${deliverBody.replace('export ', '')}\n${openQueueBody.replace('export ', '')}\nglobalThis.deliver = deliver; globalThis.openQueue = openQueue;`, delCtx);

  // Managed text-only omits "images"; managed image-only sends text:"" + images:[...]
  await delCtx.deliver({ terminal: 'tm', text: 'plain text', submit: true });
  assert.equal('images' in enqueueCalls[0].body, false);
  await delCtx.deliver({ terminal: 'tm', text: '', images: ['/tmp/a.png'], submit: true });
  assert.equal(enqueueCalls[1].body.text, '');
  assert.deepEqual([...enqueueCalls[1].body.images], ['/tmp/a.png']);

  // Unmanaged manual CLI: text-only omits "images"; image-only sends data:"" (never empty bracketed paste!) + images:[...]
  await delCtx.deliver({ terminal: 'tu', text: 'hi', submit: true });
  assert.equal('images' in quickCalls[0].opts, false);
  await delCtx.deliver({ terminal: 'tu', text: '', images: ['/tmp/b.png'], submit: true });
  assert.equal(quickCalls[1].data, '');
  assert.deepEqual([...quickCalls[1].opts.images], ['/tmp/b.png']);

  // Plain non-agent shell fallback prepends image paths before text
  await delCtx.deliver({ terminal: 'ts', text: 'run', images: ['/tmp/c.png'], submit: false });
  assert.equal(writeCalls[0].data, '/tmp/c.png run');

  // openQueue renders 附图 N 张 badges (.dq-img-count, never colliding with composer .dq-images) & [N 张图片]/[图片] fallbacks, expands image paths in <pre>, and edit() allows saving empty text when full.images?.length > 0
  const openDone = delCtx.openQueue('run-m', { hostID: 'h1' });
  await flush();
  assert.match(modalBody.textContent, /\[2 张图片\]/);
  assert.match(modalBody.textContent, /附图 2 张/);
  assert.match(modalBody.textContent, /\[图片\]/);
  assert.match(modalBody.textContent, /附图 1 张/);
  assert.equal(modalBody.querySelectorAll('.dq-images').length, 0, 'queue metadata badge must not reuse composer .dq-images container class');
  assert.equal(modalBody.querySelectorAll('.dq-img-count').length, 2);
  const firstDetails = modalBody.querySelector('details');
  firstDetails.open = true;
  delDom.dispatch(firstDetails, 'toggle');
  await flush();
  assert.equal(firstDetails.querySelector('pre.dq-text').textContent, '/tmp/1.png\n/tmp/2.png', 'expanding image-only queue details shows attached image paths');
  const editBtn = [...modalBody.querySelectorAll('button')].find((b) => b.textContent === '编辑');
  assert.ok(editBtn);
  editBtn.click();
  await flush();
  const ta = modalBody.querySelector('textarea.dq-edit');
  assert.ok(ta);
  ta.value = '';
  const saveBtn = [...modalBody.querySelectorAll('button')].find((b) => b.textContent === '保存');
  saveBtn.click();
  await flush();
  assert.equal(editCalls.length, 1);
  assert.equal(editCalls[0].body.text, '');
  closeModal?.(null);
  await openDone;
});

test('send boundary rejects the same native identity from a replacement source', async (t) => {
  const f = chatFixture(t, { managed: true });
  f.setPage([]);
  await f.chat.load('latest');
  const identity = f.chat.identity, queries = [];
  f.api.terminalChat = async (_id, q = {}) => {
    queries.push(q);
    if (q.identity) return { identity, source: 'src-2', end: 0 };
    return { identity, source: 'src-1', items: [], start: 0, end: 0, newer: false };
  };
  f.chat.input.value = 'source A only';
  f.chat.updateComposer();
  f.setDeliverResult({ ok: true, delivered: true });
  await f.chat.send();
  await flush();
  assert.equal(f.delivered.length, 0, 'replacement source must not receive the original text');
  assert.equal(f.chat.pending[0]?.text, 'source A only');
  assert.equal(f.chat.pending[0]?.draft, 'source A only');
  assert.equal(f.chat.pending[0]?.context.source, 'src-1');
  assert.equal(f.chat.pending[0]?.notSent, true);
  assert.equal(f.chat.pending[0]?.failed, '当前会话已切换，消息未发送');
  assert.deepEqual({ ...queries[0] }, { identity: 1 });
  assert.equal(queries.filter(q => q.identity).length, 1);
  assert.equal(queries.some(q => 'after' in q), false);
});

test('send identity boundary preserves same, unknown and cleared sources with one read', async (t) => {
  for (const tc of [
    { name: 'same source', source: 'src-1' },
    { name: 'latest source omitted' },
    { name: 'latest source empty', source: '' },
    { name: 'cleared codex session', engine: 'codex', source: 'src-1', cleared: true },
  ]) await t.test(tc.name, async (t) => {
    const f = chatFixture(t, { managed: true, engine: tc.engine || 'claude' });
    f.setPage([]);
    await f.chat.load('latest');
    const identity = f.chat.identity, queries = [];
    f.api.terminalChat = async (_id, q = {}) => {
      queries.push(q);
      return { identity, end: 100, ...(tc.source !== undefined ? { source: tc.source } : {}), ...(tc.cleared ? { cleared: true } : {}) };
    };
    f.chat.input.value = tc.name;
    f.chat.updateComposer();
    f.chat.poll = () => {};
    f.setDeliverResult({ ok: true, delivered: true });
    await f.chat.send();
    await flush();
    assert.equal(f.delivered.length, 1);
    assert.equal(f.chat.pending[0]?.kind, 'delivered');
    assert.deepEqual(queries.map(q => ({ ...q })), [{ identity: 1 }]);
    if (tc.cleared) {
      assert.equal(f.chat.pending[0]?.clearedFromSession, 'sess-1');
      assert.equal(f.chat.pending[0]?.boundaryOffset, 0);
    }
  });
});
