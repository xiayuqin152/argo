// Unit & VM tests for the 7 R31 web frontend polish items:
// 1. Model picker friendly label display
// 2. Chat UI bottom live context usage footer rail & /compact trigger
// 3. Chat UI alignment & bottom vertical gap CSS
// 4. Click-to-copy on ordinary inline code pills (selection guard & zero timers)
// 5. File-link open fixes (home/cwd fallback, relPath multi-root probe, no null neg-cache, 403 copy toast)
// 6. High-contrast Markdown emphasis tokens & dark/light WCAG AA contrast
// 7. <attached_images> emission, multi-image coalescing, receipt & legacy read compatibility
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { parseMarkdown } from '../../js/markdown-model.js';
import { chatSourceFile } from '../../js/chat-source-links-model.js';
import { contextExists, contextRoots } from '../../js/contexts.js';
import { resolveTermPath } from '../../js/linkage.js';
import { isImage, previewKind, previewsPath, extractChatImagePaths } from '../../js/images-model.js';
import * as chatModelModel from '../../js/chat-model-model.js';
import * as chatModelReceipts from '../../js/agent-chat-model.js';
import * as deliveryModel from '../../js/delivery-model.js';
import * as ime from '../../js/ime.js';
import * as quote from '../../js/agent-chat-quote.js';
import * as quoteModel from '../../js/quote-model.js';
import * as drop from '../../js/drop-format.js';
import * as clip from '../../js/clip-model.js';
import * as xfer from '../../js/xfer-format.js';
import * as usage from '../../js/usage.js';
import { projectChat } from '../../js/agent-chat-tools-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';

const read = (rel) => fs.readFileSync(new URL(`../../${rel}`, import.meta.url), 'utf8');
const unmodule = (src) => src.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const slice = (text, from, to) => {
  const a = text.indexOf(from), b = text.indexOf(to, a);
  assert.ok(a >= 0 && b > a, from);
  return text.slice(a, b);
};
const flush = async (n = 6) => { for (let i = 0; i < n; i++) await new Promise((r) => setImmediate(r)); };

// ---------------------------------------------------------------------------
// 1. Model picker friendly label display
// ---------------------------------------------------------------------------
test('Item 1: model picker displays distinct friendly c.label alongside c.id and always submits c.id', async () => {
  // Pure mergeChatModelCandidates preserves distinct trimmed label and omits absent/empty/identical labels.
  const merged = chatModelModel.mergeChatModelCandidates({
    catalog: {
      candidates: [
        { id: 'claude-opus-4-6', label: '  Opus 4.6  ', sources: ['settings'] },
        { id: 'claude-sonnet-4-6', label: 'claude-sonnet-4-6', sources: ['profile'] },
        { id: 'claude-haiku-4-5', label: '   ', sources: ['recent_local'] },
        { id: 'plain-model', sources: ['tier'] },
      ],
    },
    allowCatalog: true,
  });
  assert.equal(merged.find((c) => c.id === 'claude-opus-4-6').label, 'Opus 4.6');
  assert.equal(merged.find((c) => c.id === 'claude-sonnet-4-6').label, undefined);
  assert.equal(merged.find((c) => c.id === 'claude-haiku-4-5').label, undefined);
  assert.equal(merged.find((c) => c.id === 'plain-model').label, undefined);

  // Full switchChatModel modal test
  const modelSrc = read('js/chat-model.js').replace(/^import .*;\n/gm, '').replace('export async function', 'async function');
  const walk = (n) => (n && typeof n === 'object' ? [n, ...(n.children || []).flatMap(walk)] : []);
  const h = (selector, attrs, ...children) => {
    if (!attrs || typeof attrs !== 'object' || attrs.selector) { children.unshift(attrs); attrs = {}; }
    return { selector, value: attrs.value || '', attrs, children: children.flat().filter((x) => x != null), focus() {} };
  };
  let switched = null;
  let capturedBody = null;
  const chat = {
    p: { hostID: 'h1', ws: 'w1', id: 't1', agent: { run: 'r1', engine: 'claude' }, info: {} },
    identity: { run: 'r1', engine: 'claude', session: 's1' },
    pending: [], attachments: [], input: { value: '', selectionStart: 0 }, notice: {}, modelBtn: { disabled: false },
    sameSession: () => true, saveDraft() {}, modelDraftOwner: (o) => o, handoffModelDraft: () => ({ session: 's1' }), poll() {},
    api: {
      agent: async () => ({ run: 'r1', terminal: 't1', id: 's1', engine: 'claude', profile: 'Claude', state: 'done' }),
      terminalChatModels: async () => ({
        engine: 'claude', managed: true, profile: 'Claude',
        current: { observed: 'claude-sonnet-4-6', selection: '' },
        canSwitchInPlace: true, canRestartFresh: false,
        candidates: [
          { id: 'claude-opus-4-6', label: 'Opus 4.6 (Recommended)', sources: ['settings'] },
          { id: 'claude-sonnet-4-6', label: 'claude-sonnet-4-6', sources: ['observed'] },
          { id: 'claude-haiku-4-5', sources: ['recent_local'] },
        ],
        profiles: [],
      }),
      switchModel: async (run, model, opts) => { switched = { run, model, opts }; return { switched: true, model }; },
    },
  };
  const scope = {
    h, bus: { emit() {} }, activeHostID: () => 'h1',
    app: { wsId: 'w1', agents: { bound: () => new Map([['r1', { state: 'done' }]]) } },
    allPanes: () => [], adoptTerminal() {}, swapTerminal: () => true, defaultSize: () => ({ cols: 80, rows: 24 }),
    ...chatModelModel,
    modal: async (options) => {
      capturedBody = options.body;
      const select = walk(options.body).find((n) => n.selector === 'select.text');
      const optEls = select.children.filter((n) => n.selector === 'option');
      assert.equal(optEls[1].value, 'claude-opus-4-6');
      assert.equal(optEls[1].children[0], 'Opus 4.6 (Recommended) (claude-opus-4-6)');
      assert.equal(optEls[2].value, 'claude-sonnet-4-6');
      assert.equal(optEls[2].children[0], 'claude-sonnet-4-6', 'identical label is omitted');
      assert.equal(optEls[3].value, 'claude-haiku-4-5');
      assert.equal(optEls[3].children[0], 'claude-haiku-4-5', 'absent label is omitted');

      const chips = walk(options.body).filter((n) => n.selector === 'button.btn.sm.chat-model-chip');
      assert.equal(chips.length, 3);
      assert.equal(chips[0].children.find((c) => c.selector === 'span.chat-model-chip-label')?.children[0], 'Opus 4.6 (Recommended)');
      assert.equal(chips[0].children.find((c) => c.selector === 'span.chat-model-chip-id')?.children[0], 'claude-opus-4-6');
      assert.equal(chips[1].children.find((c) => c.selector === 'span.chat-model-chip-label'), undefined);
      assert.equal(chips[2].children.find((c) => c.selector === 'span.chat-model-chip-label'), undefined);

      // Clicking chip fills input with c.id (never c.label) and submits c.id.
      chips[0].attrs.onclick();
      const input = walk(options.body).find((n) => n.selector === 'input.text');
      assert.equal(input.value, 'claude-opus-4-6');
      return options.buttons.find((b) => b.primary).onClick();
    },
  };
  vm.runInNewContext(`${modelSrc}\nglobalThis.switchChatModel = switchChatModel;`, scope);
  await scope.switchChatModel(chat, { hostID: 'h1', ws: 'w1', run: 'r1', identity: chat.identity });
  assert.ok(capturedBody);
  assert.equal(switched?.model, 'claude-opus-4-6');
});

// ---------------------------------------------------------------------------
// Helper fixture for AgentChat tests (Items 2, 5, 7)
// ---------------------------------------------------------------------------
function makeChatFixture(t, { managed = true, engine = 'claude', withUsage = true, cwd = '/repo/demo-app' } = {}) {
  const dom = createDOM();
  const { document, window, Node } = dom;
  Node.prototype.insertBefore = function (node, before) {
    if (node === before) return node;
    node.remove();
    const at = before == null ? this.childNodes.length : this.childNodes.indexOf(before);
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node);
    node.parentNode = this;
    return node;
  };
  Node.prototype.replaceWith = function (node) { this.parentNode.insertBefore(node, this); this.remove(); };
  Node.prototype.after = function (node) { this.parentNode.insertBefore(node, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null); };
  Object.defineProperty(Node.prototype, 'ownerDocument', { get: () => document });
  Object.defineProperty(Node.prototype, 'childElementCount', { get() { return this.children.length; } });
  document.head = document.createElement('head'); document.prepend(document.head);
  document.getSelection = () => null;
  window.localStorage = dom.storage;

  const utilSrc = read('js/util.js');
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'))
    + slice(utilSrc, 'function listen(', '\nconst OPAQUE')
    + unmodule(slice(utilSrc, 'export class Emitter', '\nexport const bus'));

  const delivered = [], openedFiles = [], copied = [];
  const cards = new Map();
  if (managed) {
    cards.set('run-1', {
      run: 'run-1', terminal: 'pane-1', id: 's-1', engine, profile: 'Claude',
      state: 'done', cwd,
      usage: { model: 'claude-sonnet-4-6', context: 76000, window: 200000, percent: 38, level: 0 },
    });
  }
  let pageData = {
    identity: { engine, session: 's-1', ...(managed ? { run: 'run-1' } : { pid: 10, start: '1', started: '2026-01-01T00:00:00Z' }) },
    source: 'src-1', items: [], start: 0, end: 0, newer: false,
  };
  const api = {
    terminalChat: async (_id, q = {}) => (q.identity ? { identity: pageData.identity, end: pageData.end ?? 0 } : structuredClone(pageData)),
    agentApprovals: async () => ({ items: [] }),
    queue: async () => ({ run: 'run-1', items: [], later: [], sent: [] }),
  };
  class Observer { observe() {} disconnect() {} }

  const ctxObj = {
    ...dom, ...deliveryModel, ...ime, ...quote, ...quoteModel, ...drop, ...clip, ...xfer, ...chatModelModel,
    ...chatModelReceipts,
    ...(withUsage ? usage : {}),
    projectChat, ChatWindow, askChoices, askLabels, MAX_CODE_CONTEXTS,
    parseMarkdown, chatSourceFile, resolveTermPath, isImage, extractChatImagePaths,
    fileURL: () => '', chatImageURL: () => '', chatElapsed: () => '5 秒',
    resolveToolFile: (_it, p) => ({ path: p, open: true }),
    chatToolNode: (it) => context.h('div.chat-tool', it.text || ''),
    viewImage() {}, openLocalPath: (f) => openedFiles.push(f), openExternal() {}, questionAnswered() {},
    copyText: (text, msg) => { copied.push({ text, msg }); return true; },
    toast() {},
    newAttemptID: () => `att-${Math.random().toString(36).slice(2, 8)}`,
    LINK_WAIT_MS: 0,
    apiFor: () => api, approvalSnapshotVersion: () => 0, agentApprovalCard: () => context.h('div'),
    activeHostID: () => 'host-1', visiblePane: () => true, isMac: true, asset: (v) => v,
    app: { wsId: 'ws-1', home: '/home/dev', agents: { bound: () => cards } },
    IntersectionObserver: Observer, ResizeObserver: Observer,
    AbortController, FormData, URL, console, setTimeout, clearTimeout,
    requestAnimationFrame: (fn) => setTimeout(fn, 0), cancelAnimationFrame: (id) => clearTimeout(id),
    ChatNavigation: class { constructor() { this.el = context.h('div.nav'); this.panel = { hidden: true }; this.ime = ime.createImeGuard(); } reset() {} updateReady() {} pause() {} resume() {} dispose() {} open() {} },
    ChatRail: null,
    ChatSelectionBar: null,
  };
  const context = vm.createContext(ctxObj);
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter(); globalThis.icon = (n, cls = '') => h('span', { class: cls ? 'i ' + cls : 'i', dataset: { icon: n } });`, context);
  vm.runInContext(unmodule(read('js/session-markdown.js')), context);
  const chatSrc = read('js/agent-chat.js')
    .replace(/^import .*;\n/gm, '')
    .replace('export class AgentChat', 'class AgentChat')
    .replace(/export function /g, 'function ')
    .replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
  vm.runInContext(`${chatSrc}\nglobalThis.AgentChat = AgentChat; globalThis.setChatDelivery = setChatDelivery;`, context);
  context.setChatDelivery(async (req) => { delivered.push(req); return { ok: true, delivered: true }; });

  const pane = {
    hostID: 'host-1', ws: 'ws-1', id: 'pane-1', key: 'terminal:pane-1', ctx: 'root:/repo',
    agent: managed ? { run: 'run-1', engine } : null,
    info: {
      id: 'pane-1', cwd,
      unmanaged: managed ? null : {
        engine, state: 'done', cwd,
        usage: { model: 'claude-sonnet-4-6', context: 50000, window: 200000, percent: 25, level: 0 },
        session: { engine, id: 's-1', source: 'src-1', identity: pageData.identity },
      },
    },
    el: context.h('section.pane-term'), head: context.h('header', context.h('div.acts')), host: context.h('div'),
    markSeen() {}, flushOutbox() {}, ensureOpen() {}, refit() {}, focus() {},
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);
  const chat = new context.AgentChat(pane);
  chat.visible = true;
  chat.setActive(true, false);
  chat.schedulePoll = () => {};
  chat.resizeInput = () => {};
  t.after(() => { if (!chat.disposed) chat.dispose(); });
  return { dom, context, pane, chat, cards, delivered, openedFiles, copied, setPage: (p) => { pageData = p; } };
}

// ---------------------------------------------------------------------------
// 2. Chat UI bottom live context usage bar
// ---------------------------------------------------------------------------
test('Item 2: footer rail replaces boilerplate hint, keeps composer buttons intact, updates managed & unmanaged usage, opens usage card & triggers /compact', async (t) => {
  const f = makeChatFixture(t, { managed: true, cwd: '/workspace/projects/argo' });
  await f.chat.load('latest');

  // Composer buttons remain untouched and paste/drop hint stays on attachBtn title.
  assert.equal(f.chat.dock.querySelector('.chat-attachment-hint'), null);
  assert.match(f.chat.attachBtn.getAttribute('title') || f.chat.attachBtn.title || '', /粘贴图片.*拖入文件/);
  const actionKids = [...f.chat.composer.querySelector('.chat-compose-actions').children];
  assert.deepEqual(actionKids, [
    f.chat.attachBtn, f.chat.slashBtn, f.chat.modelBtn, f.chat.enterModeBtn,
    f.chat.keyboardHint, f.chat.interruptSendBtn, f.chat.interjectBtn, f.chat.sendBtn,
  ]);

  // Left shows short workspace directory name with full path in title; right shows live usage + 38% bar.
  assert.equal(f.chat.footerCwd.textContent, 'argo');
  assert.equal(f.chat.footerCwd.title, '/workspace/projects/argo');
  assert.equal(f.chat.footerUsage.hidden, false);
  assert.equal(f.chat.contextText.textContent, '上下文 38% · 7.6万 / 20万');
  assert.equal(f.chat.contextBar.hidden, false);
  assert.equal(f.chat.contextBarFill.style.width, '38%');
  assert.equal(f.chat.footerUsage.dataset.level, undefined);
  assert.equal(f.chat.compactBtn.hidden, true, 'compact button hidden in normal zone');

  // Clicking context readout opens existing showUsageCard.
  f.chat.contextBtn.click();
  assert.ok(f.chat.inlineCardHost.querySelector('.chat-inline-card[data-card="usage"]'));

  // Warn zone (level 1 / >80%) sets data-level="warn" and reveals compact button.
  f.cards.get('run-1').usage = { model: 'claude-sonnet-4-6', context: 168000, window: 200000, percent: 84, level: 1 };
  f.chat.renderModel(f.cards.get('run-1'));
  assert.equal(f.chat.footerUsage.dataset.level, 'warn');
  assert.equal(f.chat.contextBarFill.style.width, '84%');
  assert.equal(f.chat.compactBtn.hidden, false);
  assert.equal(f.chat.compactBtn.disabled, false);

  // Clicking 压缩 with empty composer triggers /compact directly.
  f.chat.compactBtn.click();
  await flush();
  assert.equal(f.delivered.at(-1).text, '/compact');
  assert.equal(f.delivered.at(-1).when, 'auto');

  // High/critical zone (level 2 / >=95%) sets data-level="bad"; clicking 压缩 preserves active composer draft!
  f.cards.get('run-1').usage = { model: 'claude-sonnet-4-6', context: 192000, window: 200000, percent: 96, level: 2 };
  f.chat.renderRun(f.cards.get('run-1'));
  assert.equal(f.chat.footerUsage.dataset.level, 'bad');
  f.chat.input.value = 'unsent prompt that must survive compact';
  f.chat.updateComposer();
  f.chat.compactBtn.click();
  await flush();
  assert.equal(f.delivered.at(-1).text, '/compact');
  assert.equal(f.chat.input.value, 'unsent prompt that must survive compact', 'draft preserved when compact clicked');

  // Window unknown shows token count and hides progress bar.
  f.cards.get('run-1').usage = { context: 42000 };
  f.chat.renderFooter(f.cards.get('run-1'));
  assert.equal(f.chat.footerUsage.hidden, false);
  assert.equal(f.chat.contextText.textContent, '上下文 4.2万');
  assert.equal(f.chat.contextBar.hidden, true);
  assert.equal(f.chat.compactBtn.hidden, true);

  // Zero or absent usage hides right usage readout; absent cwd falls back to subtle paste/drop hint.
  f.cards.get('run-1').usage = { context: 0, window: 200000, percent: 0 };
  f.cards.get('run-1').cwd = '';
  f.pane.info.cwd = '';
  f.chat.update();
  assert.equal(f.chat.footerUsage.hidden, true);
  assert.equal(f.chat.footerCwd.textContent, '支持粘贴图片或拖入文件');

  // Unmanaged session live updates via update() and poll().
  const u = makeChatFixture(t, { managed: false, cwd: '/repo/manual-dir' });
  await u.chat.load('latest');
  assert.equal(u.chat.footerCwd.textContent, 'manual-dir');
  assert.equal(u.chat.footerUsage.hidden, false);
  assert.equal(u.chat.contextText.textContent, '上下文 25% · 5万 / 20万');
  u.pane.info.unmanaged.usage = { model: 'claude-sonnet-4-6', context: 170000, window: 200000, percent: 85, level: 1 };
  await u.chat.poll();
  assert.equal(u.chat.contextText.textContent, '上下文 85% · 17万 / 20万');
  assert.equal(u.chat.footerUsage.dataset.level, 'warn');
  assert.equal(u.chat.compactBtn.hidden, false);

  // VM sandbox without usageMetrics degrades cleanly without throwing.
  const noUsage = makeChatFixture(t, { managed: true, withUsage: false });
  await noUsage.chat.load('latest');
  assert.equal(noUsage.chat.footerUsage.hidden, true);
});

// ---------------------------------------------------------------------------
// 3. Chat UI alignment & bottom vertical gap CSS
// ---------------------------------------------------------------------------
test('Item 3: agent-chat.css enforces stable scrollbar gutters, flush alignment, and tightened bottom spacing', () => {
  const css = read('css/agent-chat.css');
  assert.match(css, /\.chat-scroll \{[^}]*scrollbar-gutter:\s*stable;[^}]*padding:\s*24px max\(var\(--chat-gutter\), calc\(\(100% - var\(--chat-width\)\) \/ 2\)\) 12px/);
  assert.match(css, /\.chat-dock \{[^}]*scrollbar-gutter:\s*stable;/);
  assert.match(css, /\.chat-attention \{[^}]*scrollbar-gutter:\s*stable;/);
  assert.match(css, /\.chat-navigation \{[^}]*overflow-y:\s*auto;[^}]*scrollbar-gutter:\s*stable;/);
  assert.match(css, /@container \(max-width: 560px\) \{[\s\S]*?\.chat-scroll \{ padding: 18px 12px 12px var\(--chat-rail-gutter\); \}/);
  assert.match(css, /\.chat-activity > summary \{[^}]*margin-left:\s*0;/);
  assert.doesNotMatch(css, /\.chat-activity > summary \{[^}]*margin-left:\s*-8px/);
  assert.match(css, /\.chat-run \{[^}]*padding:\s*4px 0 6px;/);
  assert.match(css, /\.chat-turn:last-child \.chat-activity:last-child \{\s*margin-bottom:\s*0;\s*\}/);
});

// ---------------------------------------------------------------------------
// 4. Click-to-copy on ordinary inline code pills
// ---------------------------------------------------------------------------
test('Item 4: ordinary inline code pills click-to-copy with selection guard and zero timers, while file links stay links', async () => {
  const dom = createDOM();
  const util = read('js/util.js');
  const helpers = unmodule(slice(util, 'export function h(', '// put(el,'))
    + slice(util, 'function listen(', '\nconst OPAQUE');
  const copied = [], opened = [];
  let timersCreated = 0;
  let selectionState = null;
  dom.document.getSelection = () => selectionState;

  const ctx = vm.createContext({
    ...dom,
    parseMarkdown,
    chatSourceFile,
    openExternal() {},
    toast() {},
    copyText: (text, done) => { copied.push({ text, done }); return true; },
    setTimeout: () => { timersCreated++; throw new Error('inline code copy must use zero setTimeout timers'); },
  });
  vm.runInContext(`${helpers}\nglobalThis.icon = (name) => h('span', { dataset: { icon: name } });`, ctx);
  const { renderMarkdown } = vm.runInContext(`${unmodule(read('js/session-markdown.js'))}\n({ renderMarkdown });`, ctx);

  const source = { hostID: 'h1', ws: 'w1', ctx: 'root:/repo', terminal: 't1', cwd: '/repo', home: '/home/dev' };
  const [p] = renderMarkdown('Run `npm test` and check `src/app.js:12` or `CONST_VAL`', {
    source,
    openFile: (f) => opened.push(f),
  });
  const codes = p.querySelectorAll('code');
  assert.equal(codes.length, 3);

  // Ordinary inline code pills get data-copy-code and title="点击复制".
  assert.equal(codes[0].matches('[data-copy-code]'), true);
  assert.equal(codes[0].getAttribute('title'), '点击复制');
  assert.equal(codes[2].matches('[data-copy-code]'), true);
  assert.equal(codes[2].matches('[data-chip]'), true);

  // Source-file link inline code is NOT marked data-copy-code; clicking opens file without copying.
  assert.equal(codes[1].matches('[data-copy-code]'), false);
  const link = codes[1].querySelector('a.chat-source-link');
  assert.ok(link);
  link.click();
  assert.equal(opened.length, 1);
  assert.equal(opened[0].path, '/repo/src/app.js');
  assert.equal(copied.length, 0);

  // Non-collapsed non-empty selection blocks copy completely (protects text selection & inline comments).
  selectionState = { isCollapsed: false, toString: () => 'npm' };
  codes[0].click();
  await Promise.resolve();
  assert.equal(copied.length, 0);
  assert.equal(codes[0].dataset.copied, undefined);

  // Collapsed or whitespace-only selection copies cleanly and flashes with zero timers + animationend cleanup.
  selectionState = { isCollapsed: true, toString: () => 'npm' };
  codes[0].click();
  await Promise.resolve();
  await Promise.resolve();
  assert.deepEqual(copied, [{ text: 'npm test', done: '已复制' }]);
  assert.equal(codes[0].dataset.copied, 'true');
  assert.equal(timersCreated, 0);
  assert.equal((codes[0].listeners.get('animationend') || []).length, 1);

  // Unrelated animation does not clear; chat-copy-hold clears and removes listener.
  dom.dispatch(codes[0], 'animationend', { animationName: 'other' });
  assert.equal(codes[0].dataset.copied, 'true');
  dom.dispatch(codes[0], 'animationend', { animationName: 'chat-copy-hold' });
  assert.equal(codes[0].dataset.copied, undefined);
  assert.equal((codes[0].listeners.get('animationend') || []).length, 0);

  // Verify CSS styling rules.
  const css = read('css/agent-chat.css');
  assert.match(css, /\.chat-message \.sv-text :not\(pre\) > code\[data-copy-code\] \{[^}]*cursor:\s*pointer;/);
  assert.match(css, /\.agent-chat \.chat-message \.sv-text :not\(pre\) > code\[data-copy-code\]\[data-copied="true"\] \{[^}]*animation:\s*chat-copy-hold/);
});

// ---------------------------------------------------------------------------
// 5. Fix Chat UI file-link open failures
// ---------------------------------------------------------------------------
test('Item 5: agent-chat populates source.home & cwd fallback, file-links skips null neg-cache, probes multi-root relPath, and copies 403/outside paths', async (t) => {
  // 5a. agent-chat.js itemNode & assistantMarkdownOpts populate source.home and fall back to pane.info.cwdNow / cwd.
  const f = makeChatFixture(t, { managed: true, cwd: '/repo/main' });
  f.pane.info.cwdNow = '/repo/sub';
  f.setPage({
    identity: { run: 'run-1', engine: 'claude', session: 's-1' },
    source: 'src-1',
    items: [
      { id: 'u1', offset: 10, type: 'message', role: 'user', text: 'check `~/notes.md` and `lib/util.js:7`' },
      { id: 'a1', offset: 20, type: 'message', role: 'assistant', text: 'see `~/config.json` and `pkg/core.go:9`' },
    ],
    start: 10, end: 30, newer: false,
  });
  await f.chat.load('latest');
  const links = f.chat.list.querySelectorAll('a.chat-source-link');
  assert.equal(links.length, 4);
  for (const a of links) a.click();
  assert.deepEqual(
    f.openedFiles.map((x) => [x.path, x.relPath || '', x.line]),
    [
      ['/home/dev/notes.md', '', 0],
      ['/repo/sub/lib/util.js', 'lib/util.js', 7],
      ['/home/dev/config.json', '', 0],
      ['/repo/sub/pkg/core.go', 'pkg/core.go', 9],
    ],
  );

  // 5b. file-links.js runtime behavior: no null negative cache, multi-root relPath probe (ctx root first), 403 vs 404.
  const code = read('js/file-links.js')
    .replace(/^import .*;\n/gm, '')
    .replaceAll('export ', '')
    .replace("import('./file-view.js')", 'loadFileView()');
  const existingFiles = new Set(['/repo-b/src/target.go']);
  const statCalls = [], statsCalls = [], opened = [], reveals = [], copied = [], toasts = [], errors = [];
  const app = {
    wsId: 'ws-1',
    ws: { roots: [{ path: '/repo-a' }, { path: '/repo-b' }, { path: '/repo-c' }] },
    ui: { ctx: 'root:/repo-a' },
  };
  const api = {
    async stat(ws, p) {
      statCalls.push({ ws, path: p });
      if (p.startsWith('/etc/') || p.startsWith('/home/dev/')) {
        throw Object.assign(new Error('forbidden'), { status: 403 });
      }
      if (existingFiles.has(p)) return { dir: false };
      throw Object.assign(new Error('not found'), { status: 404 });
    },
    async stats(ws, paths) {
      statsCalls.push({ ws, paths: [...paths] });
      return { items: paths.map((p) => (existingFiles.has(p) ? { dir: false } : null)) };
    },
  };
  const fl = vm.runInNewContext(`${code}\n({ pathRoute, pathRoutes, openLocalPath })`, {
    app,
    activeHostID: () => 'host-1',
    navigationIntent: () => () => true,
    contextExists,
    contextRoots,
    resolveTermPath,
    previewKind,
    previewsPath,
    isImage,
    inNativeShell: () => false,
    apiFor: () => api,
    bus: { emit: (name, target) => reveals.push({ name, target }) },
    loadFileView: async () => ({ openFileView: (target) => opened.push(target) }),
    copyText: async (text, done) => { copied.push({ text, done }); return true; },
    toast: (msg, kind) => toasts.push({ msg, kind }),
    toastError: (prefix, err) => errors.push(prefix + err.message),
  });

  // No negative caching for null: file missing first, then created -> opens immediately without waiting 15s!
  const createdLater = { hostID: 'host-1', ws: 'ws-1', ctx: 'root:/repo-a', terminal: 't1', path: '/repo-a/new-file.go', line: 1 };
  assert.equal(await fl.pathRoute(createdLater), null);
  existingFiles.add('/repo-a/new-file.go');
  assert.equal(await fl.pathRoute(createdLater), 'code');

  // Relative path with empty path probes ctx root first (/repo-a) then remaining workspace roots in ONE batched stats call -> finds /repo-b/src/target.go!
  statsCalls.length = 0;
  opened.length = 0;
  await fl.openLocalPath({ hostID: 'host-1', ws: 'ws-1', ctx: 'root:/repo-a', terminal: 't1', path: '', relPath: 'src/target.go', line: 15 });
  assert.equal(statsCalls.length, 1, 'single batched /api/stats call');
  assert.deepEqual(statsCalls[0].paths, ['/repo-a/src/target.go', '/repo-b/src/target.go', '/repo-c/src/target.go']);
  assert.equal(opened.length, 1);
  assert.equal(opened[0].path, '/repo-b/src/target.go');
  assert.equal(opened[0].line, 15);
  assert.equal(errors.length, 0);

  // Relative path with wrong cwd (/repo-a/src/second.go) falls back to remaining workspace roots without re-probing /repo-a!
  existingFiles.add('/repo-b/src/second.go');
  statsCalls.length = 0;
  opened.length = 0;
  await fl.openLocalPath({ hostID: 'host-1', ws: 'ws-1', ctx: 'root:/repo-a', terminal: 't1', path: '/repo-a/src/second.go', relPath: 'src/second.go', line: 22 });
  assert.equal(statsCalls.length, 1);
  assert.deepEqual(statsCalls[0].paths, ['/repo-b/src/second.go', '/repo-c/src/second.go']);
  assert.equal(opened[0].path, '/repo-b/src/second.go');

  // HTTP 403 / path outside workspace roots copies file.path with clear toast instead of generic failure.
  copied.length = 0;
  errors.length = 0;
  await fl.openLocalPath({ hostID: 'host-1', ws: 'ws-1', ctx: 'root:/repo-a', terminal: 't1', path: '/home/dev/.zshrc', line: 1 });
  assert.deepEqual(copied, [{ text: '/home/dev/.zshrc', done: '该路径不在当前工作区目录内，已复制路径' }]);
  assert.equal(errors.length, 0);

  // HTTP 404 inside workspace roots still reports generic missing-file error without copying.
  copied.length = 0;
  errors.length = 0;
  await fl.openLocalPath({ hostID: 'host-1', ws: 'ws-1', ctx: 'root:/repo-a', terminal: 't1', path: '/repo-a/does-not-exist.go', line: 1 });
  assert.equal(copied.length, 0);
  assert.deepEqual(errors, ['打开文件失败：文件不存在或无权读取']);
});

// ---------------------------------------------------------------------------
// 6. High-contrast Markdown emphasis tokens
// ---------------------------------------------------------------------------
test('Item 6: app.css, theme-light.css, and agent-chat.css wire all 5 paired Markdown emphasis tokens', () => {
  const appCss = read('css/app.css');
  const lightCss = read('css/theme-light.css');
  const chatCss = read('css/agent-chat.css');
  for (const tok of ['--chat-strong', '--chat-code-fg', '--chat-quote-border', '--chat-quote-fg', '--chat-link']) {
    assert.match(appCss, new RegExp(`${tok}:\\s*#[0-9a-f]{6}`, 'i'), `dark ${tok}`);
    assert.match(lightCss, new RegExp(`${tok}:\\s*#[0-9a-f]{6}`, 'i'), `light ${tok}`);
  }
  assert.match(chatCss, /\.chat-message \.sv-text strong \{[^}]*color:\s*var\(--chat-strong\)/);
  assert.match(chatCss, /\.chat-message \.sv-text :not\(pre\) > code \{[^}]*color:\s*var\(--chat-code-fg\)/);
  assert.match(chatCss, /\.chat-message \.sv-text blockquote \{[^}]*border-left:\s*3px solid var\(--chat-quote-border\);[^}]*background:\s*color-mix\(in srgb, var\(--chat-quote-border\) 6%, var\(--card\)\);[^}]*color:\s*var\(--chat-quote-fg\)/);
  assert.match(chatCss, /\.chat-message \.sv-text a \{[^}]*color:\s*var\(--chat-link\);[^}]*text-decoration-color:\s*color-mix\(in srgb, var\(--chat-link\) 45%, transparent\)/);
});

// ---------------------------------------------------------------------------
// 7. <attached_images> emission, multi-image coalescing, & legacy compatibility
// ---------------------------------------------------------------------------
test('Item 7: image attachments emit <attached_images>, coalesce consecutive images, reconcile receipts, and preserve legacy parsing', async (t) => {
  // 7a. Outgoing emission & consecutive multi-image coalescing across Claude and Codex.
  for (const engine of ['claude', 'codex']) {
    const f = makeChatFixture(t, { managed: true, engine });
    await f.chat.load('latest');
    f.chat.attachPath('/tmp/first shot.png', 'first shot.png', true);
    f.chat.attachPath('/tmp/second.webp', 'second.webp', true);
    f.chat.attachPath('/repo/notes.txt', 'notes.txt', false);
    f.chat.attachPath('/tmp/third.jpg', 'third.jpg', true);
    assert.equal(f.chat.attachments[0].image, true);
    assert.equal(f.chat.attachments[0].text, '<attached_images>\npath:/tmp/first shot.png\n</attached_images>');
    assert.equal(f.chat.attachments[2].image, undefined);
    assert.match(f.chat.attachments[2].text, /^文件引用：/);

    f.chat.input.value = '帮我看这些图';
    f.chat.updateComposer();
    await f.chat.send();
    await flush();
    const expected = [
      '帮我看这些图',
      '<attached_images>\npath:/tmp/first shot.png\npath:/tmp/second.webp\n</attached_images>',
      f.chat.attachments.length ? '' : (engine === 'claude' ? '文件引用：@/repo/notes.txt' : '文件引用："/repo/notes.txt"'),
      '<attached_images>\npath:/tmp/third.jpg\n</attached_images>',
    ].join('\n');
    assert.equal(f.delivered.at(-1).text, expected, `${engine} coalesces consecutive images only`);
  }

  // 7b. isImageAttachment & reconcileChatReceipts handle <attached_images> AND legacy receipts (both native image rows & echoed <attached_images> text rows).
  const id = { run: 'r1', engine: 'claude', session: 's1' };
  assert.equal(chatModelReceipts.isImageAttachment({ label: 'blob', title: '/tmp/blob', image: true, text: '<attached_images>\npath:/tmp/blob\n</attached_images>' }), true);
  assert.equal(chatModelReceipts.isImageAttachment({ label: 'blob', title: '/tmp/blob', text: '<attached_images>\npath:/tmp/blob\n</attached_images>' }), true);
  assert.equal(chatModelReceipts.isImageAttachment({ label: 'legacy', title: '/tmp/blob', text: '请用 Read查看图片：@/tmp/blob' }), true);
  assert.equal(chatModelReceipts.isImageAttachment({ label: 'legacy2', title: '/tmp/blob', text: '请用图片查看工具查看图片："/tmp/blob"' }), true);
  assert.equal(chatModelReceipts.isImageAttachment({ label: 'doc', title: '/tmp/a.txt', text: '文件引用：@/tmp/a.txt' }), false);

  const attachedReceipt = {
    id: 'att-img-1',
    text: '<attached_images>\npath:/tmp/a.png\npath:/tmp/b.png\n</attached_images>',
    draft: '',
    attachments: [
      { label: 'a.png', title: '/tmp/a.png', image: true, text: '<attached_images>\npath:/tmp/a.png\n</attached_images>' },
      { label: 'b.png', title: '/tmp/b.png', image: true, text: '<attached_images>\npath:/tmp/b.png\n</attached_images>' },
    ],
    kind: 'delivered',
    status: '已投递 · 等待原生确认',
    boundaryOffset: 100,
    deliveredAt: 1000,
    context: { identity: id, source: 'src1' },
  };
  // Reconciles against native image-only user record:
  const recNative = chatModelReceipts.reconcileChatReceipts(
    [attachedReceipt],
    [{ id: 'u1:0', offset: 120, type: 'message', role: 'user', text: '', images: [{ index: 0, type: 'image/png' }] }],
    { identity: id, source: 'src1', claimed: new Map(), now: 2000 },
  );
  assert.equal(recNative.changed, true);
  assert.equal(recNative.remaining.length, 0);

  // Also reconciles immediately when CLI echoes <attached_images> text row without inline base64 row.images:
  const recEcho = chatModelReceipts.reconcileChatReceipts(
    [attachedReceipt],
    [{ id: 'u2:0', offset: 140, type: 'message', role: 'user', text: '<attached_images>\npath:/tmp/a.png\npath:/tmp/b.png\n</attached_images>' }],
    { identity: id, source: 'src1', claimed: new Map(), now: 2000 },
  );
  assert.equal(recEcho.changed, true);
  assert.equal(recEcho.remaining.length, 0);

  // 7c. extractChatImagePaths handles spaces, double/single quotes, tilde paths, strips block cleanly, and preserves fenced code blocks.
  const quotedAndSpaced = [
    '对比这几张截图',
    '<attached_images>',
    'path:/tmp/my folder/shot (1).png',
    'path:"/tmp/quoted dir/pic 2.jpg"',
    "path:'/tmp/single quoted/pic 3.webp'",
    'path:~/my pics/shot 4.gif',
    '</attached_images>',
  ].join('\n');
  assert.deepEqual(extractChatImagePaths(quotedAndSpaced, '/repo', '/home/dev'), {
    paths: [
      '/tmp/my folder/shot (1).png',
      '/tmp/quoted dir/pic 2.jpg',
      '/tmp/single quoted/pic 3.webp',
      '/home/dev/my pics/shot 4.gif',
    ],
    displayText: '对比这几张截图',
  });

  // Fenced code blocks containing <attached_images> examples must NOT be stripped or scraped.
  const fencedExample = '格式说明：\n```xml\n<attached_images>\npath:/tmp/example.png\n</attached_images>\n```';
  assert.deepEqual(extractChatImagePaths(fencedExample, '/repo', '/home/dev'), {
    paths: [],
    displayText: fencedExample,
  });
});

// ---------------------------------------------------------------------------
// Adversarial regression tests (R31 review fixes)
// ---------------------------------------------------------------------------
test('Regression: inline code inside Markdown file/external links never copies, and modifier clicks are ignored', async () => {
  const dom = createDOM();
  const util = read('js/util.js');
  const helpers = unmodule(slice(util, 'export function h(', '// put(el,'))
    + slice(util, 'function listen(', '\nconst OPAQUE');
  const copied = [], openedFiles = [], openedExternal = [];
  let timersCreated = 0;
  dom.document.getSelection = () => null;

  const ctx = vm.createContext({
    ...dom,
    parseMarkdown,
    chatSourceFile,
    openExternal: (href) => openedExternal.push(href),
    toast() {},
    copyText: (text, done) => { copied.push({ text, done }); return true; },
    setTimeout: () => { timersCreated++; throw new Error('must use zero timers'); },
  });
  vm.runInContext(`${helpers}\nglobalThis.icon = (name) => h('span', { dataset: { icon: name } });`, ctx);
  const { renderMarkdown } = vm.runInContext(`${unmodule(read('js/session-markdown.js'))}\n({ renderMarkdown });`, ctx);

  const source = { hostID: 'h1', ws: 'w1', ctx: 'root:/repo', terminal: 't1', cwd: '/repo', home: '/home/dev' };
  const [p] = renderMarkdown(
    'See [`src/app.js`](src/app.js), [**`pkg/core.go`**](pkg/core.go:9), [`docs`](https://example.com), and `plain_cmd`',
    { source, openFile: (f) => openedFiles.push(f) },
  );
  const codes = p.querySelectorAll('code');
  assert.equal(codes.length, 4);

  // Code inside relative file link, nested strong inside file link, and external link must NOT get data-copy-code or title="点击复制".
  for (let i = 0; i < 3; i++) {
    assert.equal(codes[i].matches('[data-copy-code]'), false, `code[${i}] inside link must not have data-copy-code`);
    assert.equal(codes[i].getAttribute('title'), null, `code[${i}] inside link must not override link title`);
  }
  // Clicking code inside links bubbles cleanly to open targets without copying anything.
  const links = p.querySelectorAll('a');
  assert.equal(links.length, 3);
  codes[0].click();
  codes[1].click();
  codes[2].click();
  await Promise.resolve();
  assert.equal(copied.length, 0, 'clicking code inside links must never copy');
  assert.deepEqual(openedFiles.map((f) => [f.path, f.line]), [['/repo/src/app.js', 0], ['/repo/pkg/core.go', 9]]);
  assert.deepEqual(openedExternal, ['https://example.com/']);

  // Ordinary inline code ignores Shift/Ctrl/Meta/Alt clicks (preserves Shift+Click selection extension).
  assert.equal(codes[3].matches('[data-copy-code]'), true);
  for (const mod of [{ shiftKey: true }, { ctrlKey: true }, { metaKey: true }, { altKey: true }]) {
    dom.dispatch(codes[3], 'click', mod);
  }
  await Promise.resolve();
  assert.equal(copied.length, 0);

  // Plain click copies cleanly with zero timers.
  codes[3].click();
  await Promise.resolve();
  await Promise.resolve();
  assert.deepEqual(copied, [{ text: 'plain_cmd', done: '已复制' }]);
  assert.equal(timersCreated, 0);
});

test('Regression: file-link multi-root probe handles empty/unmounted ws and trailing-slash roots without throwing', async () => {
  // contexts.js handles empty/malformed workspace shapes gracefully.
  assert.deepEqual(contextRoots(null, 'root:/repo'), []);
  assert.deepEqual(contextRoots(undefined, 'root:/repo'), []);
  assert.deepEqual(contextRoots({}, 'root:/repo'), []);
  assert.deepEqual(contextRoots({ roots: null }, 'root:/repo'), []);
  assert.deepEqual(contextRoots({ roots: [], tasks: [{ name: 't1' }] }, 'task:t1'), []);
  assert.equal(contextExists({}, 'root:/repo'), false);

  const code = read('js/file-links.js')
    .replace(/^import .*;\n/gm, '')
    .replaceAll('export ', '')
    .replace("import('./file-view.js')", 'loadFileView()');

  for (const badWs of [null, undefined, {}, { roots: null }, { roots: [] }]) {
    const errors = [], statCalls = [];
    const fl = vm.runInNewContext(`${code}\n({ openLocalPath })`, {
      app: { wsId: 'ws-1', ws: badWs, ui: { ctx: 'root:/repo-a' } },
      activeHostID: () => 'host-1',
      navigationIntent: () => () => true,
      contextExists,
      contextRoots,
      resolveTermPath,
      previewKind,
      previewsPath,
      isImage,
      inNativeShell: () => false,
      apiFor: () => ({ stat: async () => { statCalls.push(1); return null; }, stats: async () => ({ items: [] }) }),
      bus: { emit() {} },
      loadFileView: async () => ({ openFileView() {} }),
      copyText: async () => true,
      toast() {},
      toastError: (prefix, err) => errors.push(prefix + err.message),
    });
    await fl.openLocalPath({ hostID: 'host-1', ws: 'ws-1', ctx: 'root:/repo-a', terminal: 't1', path: '', relPath: 'src/a.go', line: 1 });
    assert.equal(statCalls.length, 0);
    assert.deepEqual(errors, ['打开文件失败：来源工作区或上下文已关闭，请重新打开这条回复']);
  }

  // Trailing slash in ws.roots does not falsely treat a missing file inside root as outside workspace.
  const copied = [], errors = [];
  const flTrail = vm.runInNewContext(`${code}\n({ openLocalPath })`, {
    app: { wsId: 'ws-1', ws: { roots: [{ path: '/repo-a/' }] }, ui: { ctx: 'root:/repo-a/' } },
    activeHostID: () => 'host-1',
    navigationIntent: () => () => true,
    contextExists,
    contextRoots,
    resolveTermPath,
    previewKind,
    previewsPath,
    isImage,
    inNativeShell: () => false,
    apiFor: () => ({
      stat: async () => { throw Object.assign(new Error('not found'), { status: 404 }); },
      stats: async () => ({ items: [] }),
    }),
    bus: { emit() {} },
    loadFileView: async () => ({ openFileView() {} }),
    copyText: async (text, done) => { copied.push({ text, done }); return true; },
    toast() {},
    toastError: (prefix, err) => errors.push(prefix + err.message),
  });
  await flTrail.openLocalPath({ hostID: 'host-1', ws: 'ws-1', ctx: 'root:/repo-a/', terminal: 't1', path: '/repo-a/missing.go', line: 1 });
  assert.equal(copied.length, 0);
  assert.deepEqual(errors, ['打开文件失败：文件不存在或无权读取']);
});

test('Regression: footer rail guards narrow-pane overflow and triggerCompact honors input.disabled / in-flight state', async (t) => {
  const css = read('css/agent-chat.css');
  assert.match(css, /\.chat-footer-rail \{[^}]*max-width:\s*100%;[^}]*overflow:\s*hidden;/);
  assert.match(css, /\.chat-footer-usage \{[^}]*flex:\s*0 1 auto;[^}]*min-width:\s*0;[^}]*max-width:\s*100%;/);
  assert.match(css, /\.chat-context-text \{[^}]*min-width:\s*0;[^}]*overflow:\s*hidden;[^}]*text-overflow:\s*ellipsis;/);
  assert.match(css, /@container \(max-width: 360px\) \{[\s\S]*?\.chat-context-bar \{ display: none; \}/);

  const f = makeChatFixture(t, { managed: true, cwd: '/workspace/demo' });
  await f.chat.load('latest');
  f.cards.get('run-1').usage = { model: 'claude-sonnet-4-6', context: 180000, window: 200000, percent: 90, level: 1 };
  f.chat.renderFooter(f.cards.get('run-1'));
  assert.equal(f.chat.compactBtn.hidden, false);
  assert.equal(f.chat.compactBtn.disabled, false);

  // Disabled composer must NOT get polluted with '/compact'.
  f.chat.input.disabled = true;
  f.chat.updateComposer();
  assert.equal(f.chat.compactBtn.disabled, true);
  await f.chat.triggerCompact();
  assert.equal(f.chat.input.value, '');
  assert.equal(f.delivered.length, 0);

  // In-flight triggerCompact disables compactBtn until settled and re-enables cleanly.
  f.chat.input.disabled = false;
  f.chat.updateComposer();
  let releaseDeliver;
  f.context.setChatDelivery(() => new Promise((resolve) => {
    releaseDeliver = () => resolve({ ok: true, delivered: true });
  }));
  const pendingCompact = f.chat.triggerCompact();
  await flush(2);
  assert.equal(f.chat.compactBtn.disabled, true, 'compactBtn disabled while triggerCompact in flight');
  releaseDeliver();
  await pendingCompact;
  assert.equal(f.chat.compactBtn.disabled, false, 'compactBtn re-enabled after triggerCompact finishes');
});

test('Regression: <attached_images> coalescing preserves quotes/comments ordering, 2+ comment layout, and failed-send restoration', async (t) => {
  // Non-image quote kinds (including page with .png URL) are never misclassified as images.
  assert.equal(chatModelReceipts.isImageAttachment({
    kind: 'page', label: '此页 diagram.png', title: 'Photo\nhttps://example.com/diagram.png',
    text: '引用此页：https://example.com/diagram.png',
  }), false);
  assert.equal(chatModelReceipts.isImageAttachment({
    kind: 'path', label: 'logo.svg:1 · 3 行', title: '/repo/logo.svg',
    text: '以下引用自 /repo/logo.svg：\n```text\n<svg/>\n```',
  }), false);
  assert.equal(chatModelReceipts.isImageAttachment({
    label: 'mixed', title: '/tmp/doc.txt',
    text: '<attached_images>\npath:/tmp/a.png\n</attached_images>\nprose between\n<attached_images>\npath:/tmp/b.png\n</attached_images>',
  }), false);

  const f = makeChatFixture(t, { managed: true, engine: 'claude' });
  await f.chat.load('latest');

  // 1) 1 inline comment between images preserves exact order.
  f.chat.attachPath('/tmp/one.png', 'one.png', true);
  const c1 = quoteModel.messageComment('excerpt one', { speaker: 'Claude', comment: 'note one' }).quote;
  f.chat.attachments.push(c1);
  f.chat.attachPath('/tmp/two.png', 'two.png', true);
  f.chat.input.value = '先看这个';
  f.chat.updateComposer();
  await f.chat.send();
  await flush();
  assert.equal(f.delivered.at(-1).text, [
    '先看这个',
    '<attached_images>\npath:/tmp/one.png\n</attached_images>',
    c1.text,
    '<attached_images>\npath:/tmp/two.png\n</attached_images>',
  ].join('\n'));

  // 2) 2+ inline comments with interleaved images + failed-send restoration + retry!
  let failOnce = true;
  f.context.setChatDelivery(async (req) => {
    f.delivered.push(req);
    if (failOnce) { failOnce = false; return { ok: false, notSent: true, error: 'temporary error' }; }
    return { ok: true, delivered: true };
  });
  f.chat.attachPath('/tmp/a.png', 'a.png', true);
  const cm1 = quoteModel.messageComment('first excerpt', { speaker: 'Claude', comment: 'fix A' }).quote;
  const cm2 = quoteModel.messageComment('second excerpt', { speaker: 'Claude', comment: 'fix B' }).quote;
  f.chat.attachments.push(cm1);
  f.chat.attachPath('/tmp/b.png', 'b.png', true);
  f.chat.attachments.push(cm2);
  const origRefs = [...f.chat.attachments];
  f.chat.input.value = '综合修改意见';
  f.chat.updateComposer();

  await f.chat.send();
  await flush();
  const failedAttempt = f.delivered.at(-1);
  // First attempt coalesced [a.png, b.png] into ONE <attached_images> block ahead of the numbered 2-comment section!
  assert.equal(failedAttempt.text.split('<attached_images>').length - 1, 1);
  assert.match(failedAttempt.text, /^综合修改意见\n\n<attached_images>\npath:\/tmp\/a\.png\npath:\/tmp\/b\.png\n<\/attached_images>\n\n以下是我对前面消息的 2 条划词评论：/);
  // Failed send restores all 4 individual attachment objects (preserving exact comment object identities and image items).
  assert.equal(f.chat.input.value, '综合修改意见');
  assert.equal(f.chat.attachments.length, 4);
  assert.deepEqual([...f.chat.attachments], origRefs);
  assert.equal(f.chat.attachments[0], origRefs[0]);
  assert.equal(f.chat.attachments[1], cm1, 'comment object identity preserved for anchor WeakMap');
  assert.equal(f.chat.attachments[2], origRefs[2]);
  assert.equal(f.chat.attachments[3], cm2, 'comment object identity preserved for anchor WeakMap');
  assert.ok(f.chat.retryIntent, 'retryIntent armed');

  // Retrying produces the exact same coalesced payload and reuses the attempt ID!
  await f.chat.send();
  await flush();
  const retryAttempt = f.delivered.at(-1);
  assert.equal(retryAttempt.attempt, failedAttempt.attempt);
  assert.equal(retryAttempt.text, failedAttempt.text);
  assert.equal(f.chat.attachments.length, 0);
});

test('Regression: inline code click-to-copy has zero conflict with ChatSelectionBar drag selection and inline comments', async (t) => {
  const f = makeChatFixture(t, { managed: true, engine: 'claude' });
  // Load real ChatSelectionBar into the fixture VM context and attach it to chat.
  const selSrc = unmodule(read('js/agent-chat-selection.js')).replace('export class ChatSelectionBar', 'class ChatSelectionBar');
  vm.runInContext(`${selSrc}\nglobalThis.ChatSelectionBar = ChatSelectionBar;`, f.context);
  const bar = new f.context.ChatSelectionBar(f.chat);
  f.chat.selectionBar = bar;
  f.chat.stage.append(bar.el);
  f.chat.stage.getBoundingClientRect = () => ({ left: 0, top: 0, right: 800, bottom: 600, width: 800, height: 600 });
  t.after(() => bar.dispose());

  f.setPage({
    identity: { run: 'run-1', engine: 'claude', session: 's-1' },
    source: 'src-1',
    items: [
      { id: 'a1', offset: 10, type: 'message', role: 'assistant', text: 'Run `npm run build` now' },
    ],
    start: 10, end: 20, newer: false,
  });
  await f.chat.load('latest');
  const codeEl = f.chat.list.querySelector('code[data-copy-code]');
  assert.ok(codeEl, 'ordinary inline code rendered with data-copy-code');
  const textNode = codeEl.childNodes[0];
  const rect = { left: 100, right: 240, top: 120, bottom: 140, width: 140, height: 20 };
  const range = {
    startContainer: textNode,
    endContainer: textNode,
    collapsed: false,
    intersectsNode: () => false,
    getBoundingClientRect: () => rect,
    getClientRects: () => [rect],
    cloneRange() { return this; },
  };
  let curSelection = {
    rangeCount: 1,
    isCollapsed: false,
    getRangeAt: () => range,
    toString: () => 'npm run build',
    removeAllRanges() { curSelection = { rangeCount: 0, isCollapsed: true, toString: () => '' }; },
  };
  f.dom.document.getSelection = () => curSelection;

  // Simulate dragging across the inline code pill -> pointerdown, pointerup, click.
  f.dom.dispatch(codeEl, 'pointerdown', { button: 0, isPrimary: true });
  f.dom.dispatch(f.dom.document, 'pointerup', { button: 0, isPrimary: true });
  codeEl.click();
  await new Promise((r) => setTimeout(r, 10));
  await flush();

  // Selection bar opened for inline commenting, and click-to-copy did NOT fire!
  assert.equal(bar.open, true, 'selection bar opens for drag selection inside inline code');
  assert.equal(f.copied.length, 0, 'click-to-copy must not fire during drag selection');
  assert.equal(codeEl.dataset.copied, undefined);

  // Submitting inline comment works cleanly.
  bar.input.value = 'use ci script instead';
  assert.equal(bar.submit(), true);
  assert.equal(f.chat.attachments.length, 1);
  assert.equal(f.chat.attachments[0].kind, 'comment');
  assert.equal(f.chat.attachments[0].excerpt, 'npm run build');

  // After selection is cleared, plain click on inline code pill copies cleanly!
  codeEl.click();
  await flush();
  assert.deepEqual(f.copied, [{ text: 'npm run build', msg: '已复制' }]);
  assert.equal(codeEl.dataset.copied, 'true');
});
