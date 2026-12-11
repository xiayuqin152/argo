// Chat UI, Session History, and Agent Answer Markdown link actions:
// 1. Plain Markdown links, bare URLs, and backtick-wrapped pure http(s) URLs
//    all route through the shared handleTerminalLink menu (copy / Argo browser
//    / system browser + ⌘/Ctrl+click direct open).
// 2. Template/placeholder/control-char backtick code stays copyable; middle-click
//    and declined clicks never bypass handleTerminalLink; keyboard Enter works
//    even with unrelated text selected and anchors menu at the link rect.
// 3. Full runtime behavioral tests for AgentChat, AgentAnswer, SessionView,
//    remote loopback confirmation/tunneling, and ui.js contextMenu header clicks.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { parseMarkdown, safeCodeHttpUrl } from '../../js/markdown-model.js';
import { chatSourceFile } from '../../js/chat-source-links-model.js';
import { isHttpUrl, linkDestinations, terminalLinkHint, displayUrl, requestedLinkAction, isLoopbackUrl, remoteLinkHint, remoteLoopbackLabels } from '../../js/link-routing.js';
import { forwardTarget, loopbackOpenPlan, LOOPBACK_UNREACHABLE } from '../../js/host-egress-model.js';
import * as deliveryModel from '../../js/delivery-model.js';
import * as ime from '../../js/ime.js';
import * as quote from '../../js/agent-chat-quote.js';
import * as quoteModel from '../../js/quote-model.js';
import * as drop from '../../js/drop-format.js';
import * as clip from '../../js/clip-model.js';
import * as xfer from '../../js/xfer-format.js';
import * as chatModelModel from '../../js/chat-model-model.js';
import * as chatModelReceipts from '../../js/agent-chat-model.js';
import { projectChat } from '../../js/agent-chat-tools-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { resolveTermPath } from '../../js/linkage.js';
import { isImage, extractChatImagePaths, unwrapPastedContent, stripNativeImagePlaceholders } from '../../js/images-model.js';

const read = (rel) => fs.readFileSync(new URL(`../../${rel}`, import.meta.url), 'utf8');
const unmodule = (src) => src
  .replace(/^import .*;\n/gm, '')
  .replace(/^export \{[^}]*\} from .*;\n/gm, '')
  .replace(/^export \{[^}]*\};\n/gm, '')
  .replace(/^export /gm, '');
const slice = (text, from, to) => {
  const a = text.indexOf(from), b = text.indexOf(to, a);
  assert.ok(a >= 0 && b > a, from);
  return text.slice(a, b);
};

function makeMarkdownEnv({ withHelper = true } = {}) {
  const dom = createDOM();
  const util = read('js/util.js');
  const helpers = unmodule(slice(util, 'export function h(', '// put(el,'))
    + slice(util, 'function listen(', '\nconst OPAQUE');
  const copied = [], openedFiles = [], openedExternal = [];
  let selectionState = null;
  dom.document.getSelection = () => selectionState;

  const ctxObj = {
    ...dom,
    parseMarkdown,
    ...(withHelper ? { safeCodeHttpUrl } : {}),
    chatSourceFile,
    openExternal: (href) => openedExternal.push(href),
    toast() {},
    copyText: (text, done) => { copied.push({ text, done }); return true; },
  };
  const ctx = vm.createContext(ctxObj);
  vm.runInContext(`${helpers}\nglobalThis.icon = (name) => h('span', { dataset: { icon: name } });`, ctx);
  const { renderMarkdown } = vm.runInContext(`${unmodule(read('js/session-markdown.js'))}\n({ renderMarkdown });`, ctx);
  return {
    dom, renderMarkdown, copied, openedFiles, openedExternal,
    setSelection: (s) => { selectionState = s; },
  };
}

test('session-markdown: plain links, bare URLs, and backticked pure http(s) URLs render cleanly as <a.chat-code-link><code> and reject templates/control chars', () => {
  const env = makeMarkdownEnv();
  const calls = [];
  let hintMode = 'argo';
  const source = { hostID: 'h1', ws: 'w1', ctx: 'root:/repo', terminal: 't1', cwd: '/repo', home: '/home/dev' };
  const [p] = env.renderMarkdown(
    '看 [文档](https://docs.example.com/a) 或 https://docs.example.com/b 或 `https://docs.example.com/c` 或 `http://[::1]:3000/api` 以及 `npm test` 和 `curl https://docs.example.com/d` 和 `https://...` 和 `https://{host}/api` 和 `https://api.example.com/users/{id}` 和 `https://api.example.com/users/<id>` 和 `https://*.example.com` 和 `javascript:alert(1)` 和 `file:///etc/passwd` 和 `https://` 和 `src/app.js:12`',
    {
      source,
      openFile: (f) => env.openedFiles.push(f),
      openLink: (url, ev) => { calls.push({ url, ev }); return true; },
      linkHint: () => (hintMode === 'argo' ? '点击选择打开方式；⌘+点击 Argo 浏览器' : '点击选择打开方式；⌘+点击系统浏览器'),
    },
  );

  // Control characters inside backticked URL are rejected too.
  assert.equal(safeCodeHttpUrl('https://example.com/\x00foo'), '');
  assert.equal(safeCodeHttpUrl('https://example.com/\x1b[31m'), '');
  assert.equal(safeCodeHttpUrl('https://example.com/\x7f'), '');
  assert.equal(safeCodeHttpUrl('https://example.com/users/{id}'), '');
  assert.equal(safeCodeHttpUrl('https://...'), '');
  assert.equal(safeCodeHttpUrl('https://*.example.com'), '');
  assert.equal(safeCodeHttpUrl('http://[::1]:3000/api'), 'http://[::1]:3000/api');
  assert.equal(safeCodeHttpUrl('https://localhost.:8080/health'), 'https://localhost.:8080/health');

  // 4 external links: [文档], bare URL, backticked https URL, backticked IPv6 localhost URL.
  const extLinks = p.querySelectorAll('a:not(.chat-source-link)');
  assert.equal(extLinks.length, 4);
  assert.deepEqual(extLinks.map((a) => a.getAttribute('href')), [
    'https://docs.example.com/a',
    'https://docs.example.com/b',
    'https://docs.example.com/c',
    'http://[::1]:3000/api',
  ]);
  // Backticked URLs wrap <code> inside <a class="chat-code-link"> (eliminates padding dead zone!).
  assert.equal(extLinks[2].classList.contains('chat-code-link'), true);
  assert.equal(extLinks[2].querySelector('code')?.textContent, 'https://docs.example.com/c');
  assert.equal(extLinks[2].querySelector('code')?.matches('[data-copy-code]'), false);
  assert.equal(extLinks[3].classList.contains('chat-code-link'), true);
  assert.equal(extLinks[3].querySelector('code')?.textContent, 'http://[::1]:3000/api');
  assert.equal(extLinks[2].getAttribute('title'), '点击选择打开方式；⌘+点击 Argo 浏览器');

  // Hover refreshes tooltip live when swap changes.
  hintMode = 'system';
  env.dom.dispatch(extLinks[2], 'mouseenter');
  assert.equal(extLinks[2].title, '点击选择打开方式；⌘+点击系统浏览器');

  // Clicking each external link invokes openLink cleanly.
  for (const a of extLinks) a.click();
  assert.deepEqual(calls.map((c) => c.url), [
    'https://docs.example.com/a',
    'https://docs.example.com/b',
    'https://docs.example.com/c',
    'http://[::1]:3000/api',
  ]);
  assert.equal(env.openedExternal.length, 0);
  assert.equal(env.copied.length, 0);

  // Templates, multi-token commands, unsafe schemes, and invalid URLs stay ordinary data-copy-code pills.
  const copyPills = p.querySelectorAll('code[data-copy-code]');
  assert.deepEqual(copyPills.map((c) => c.textContent), [
    'npm test',
    'curl https://docs.example.com/d',
    'https://...',
    'https://{host}/api',
    'https://api.example.com/users/{id}',
    'https://api.example.com/users/<id>',
    'https://*.example.com',
    'javascript:alert(1)',
    'file:///etc/passwd',
    'https://',
  ]);

  // Local source file link still opens in VS Code.
  const fileLinks = p.querySelectorAll('a.chat-source-link');
  assert.equal(fileLinks.length, 1);
  fileLinks[0].click();
  assert.equal(env.openedFiles.length, 1);
  assert.equal(env.openedFiles[0].path, '/repo/src/app.js');
});

test('session-markdown: backtick URL inside a Markdown link never nests <a>, and fallback works in minimal VM without safeCodeHttpUrl', () => {
  const env = makeMarkdownEnv({ withHelper: false });
  const calls = [];
  const [p] = env.renderMarkdown('See [`https://inner.example.com`](https://outer.example.com), `https://standalone.example.com`, and `https://...`', {
    openLink: (url) => { calls.push(url); return true; },
  });
  const links = p.querySelectorAll('a');
  assert.equal(links.length, 2);
  assert.equal(links[0].getAttribute('href'), 'https://outer.example.com/');
  assert.equal(links[0].querySelector('a'), null, 'no nested <a> inside <a>');
  assert.equal(links[1].getAttribute('href'), 'https://standalone.example.com/');
  assert.equal(links[1].classList.contains('chat-code-link'), true);
  assert.equal(p.querySelectorAll('code[data-copy-code]').map((c) => c.textContent).includes('https://...'), true);
  links[0].click();
  links[1].click();
  assert.deepEqual(calls, ['https://outer.example.com/', 'https://standalone.example.com/']);
});

test('session-markdown: pointer drag selection blocks click, keyboard Enter & unrelated selection still activate, and middle-click/declined clicks cancel native navigation', () => {
  const env = makeMarkdownEnv();
  const calls = [];
  const [p] = env.renderMarkdown('Visit `https://docs.example.com/spec`', {
    openLink: (url, ev) => {
      calls.push({ url, shift: !!ev?.shiftKey, alt: !!ev?.altKey, button: ev?.button ?? 0, detail: ev?.detail ?? 0 });
      if (ev?.shiftKey || ev?.altKey || (ev?.button !== undefined && ev.button !== 0)) return false;
      return true;
    },
  });
  const link = p.querySelector('a.chat-code-link');
  assert.ok(link);

  // Pointer click with non-collapsed selection intersecting the link is blocked.
  env.setSelection({ isCollapsed: false, toString: () => 'docs.example.com', containsNode: (el) => el === link });
  const dragEv = env.dom.dispatch(link, 'click', { button: 0, detail: 1 });
  assert.equal(dragEv.defaultPrevented, true);
  assert.equal(calls.length, 0);

  // Keyboard Enter (detail === 0) still activates even while text is selected!
  const kbdEv = env.dom.dispatch(link, 'click', { button: 0, detail: 0 });
  assert.equal(calls.length, 1);
  assert.equal(calls[0].detail, 0);

  // Pointer click while unrelated text elsewhere is selected still activates!
  env.setSelection({ isCollapsed: false, toString: () => 'other text', containsNode: () => false });
  env.dom.dispatch(link, 'click', { button: 0, detail: 1 });
  assert.equal(calls.length, 2);

  // Middle-click auxclick is prevented; right-click auxclick is left alone.
  const midAux = env.dom.dispatch(link, 'auxclick', { button: 1 });
  const rightAux = env.dom.dispatch(link, 'auxclick', { button: 2 });
  assert.equal(midAux.defaultPrevented, true);
  assert.equal(rightAux.defaultPrevented, false);

  // Declined clicks (Shift, Alt, or any false return) call preventDefault without falling back to openExternal.
  env.setSelection({ isCollapsed: true, toString: () => '' });
  const shiftEv = env.dom.dispatch(link, 'click', { button: 0, shiftKey: true, detail: 1 });
  const altEv = env.dom.dispatch(link, 'click', { button: 0, altKey: true, detail: 1 });
  const midClick = env.dom.dispatch(link, 'click', { button: 1, detail: 1 });
  assert.equal(shiftEv.defaultPrevented, true);
  assert.equal(altEv.defaultPrevented, true);
  assert.equal(midClick.defaultPrevented, true);
  assert.equal(env.openedExternal.length, 0, 'declined click must never fall back to openExternal');
});

test('link-routing & link-actions: loopback hardening, keyboard menu anchor, onArgo hook, restore fallback, and remote loopback tunnel/refusal', () => {
  // Loopback detection covers [::], IPv4-mapped IPv6, trailing-dot localhost, and rejects non-http.
  for (const u of [
    'http://localhost:3000/',
    'http://localhost.:3000/',
    'http://127.0.0.1:8080/',
    'http://[::1]:3000/',
    'http://[::]:3000/',
    'http://[::ffff:127.0.0.1]:3000/',
  ]) assert.equal(isLoopbackUrl(u), true, u);
  assert.equal(isLoopbackUrl('ftp://localhost:21/'), false);
  assert.equal(isLoopbackUrl('https://example.com/'), false);

  const menus = [], openedExternal = [], busEvents = [], posts = [], refusals = [];
  let inShell = true;
  const views = {
    local: { id: 'local', kind: 'local' },
    remote: { id: 'remote', kind: 'remote', browserViaDevMachine: false },
  };
  const scope = vm.createContext({
    isMac: true,
    bus: { emit: (name, payload) => busEvents.push({ name, payload }) },
    inNativeShell: () => inShell,
    openExternal: (url) => openedExternal.push(url),
    nativePost: (msg) => posts.push(msg),
    activeHostID: () => 'local',
    pageHostID: () => 'local',
    forwardTarget,
    loopbackOpenPlan,
    LOOPBACK_UNREACHABLE,
    hostView: (id) => views[id] || null,
    contextMenu: (x, y, items, opts) => {
      const el = { x, y, items, opts, _restore: null };
      menus.push(el);
      return el;
    },
    toast() {},
    isHttpUrl, linkDestinations, terminalLinkHint, displayUrl, requestedLinkAction, isLoopbackUrl, remoteLoopbackLabels,
    navigator: { clipboard: { writeText: async () => {} } },
    window: { dispatchEvent: (e) => refusals.push(e.detail) },
    CustomEvent: class { constructor(type, init) { this.type = type; this.detail = init?.detail; } },
    WeakSet, Number, Object, Array, String, Error,
  });
  const { handleTerminalLink } = vm.runInContext(`${unmodule(read('js/link-actions.js'))}\n({ handleTerminalLink });`, scope);

  // 1) Plain mouse click pops menu with 复制链接 / Argo 浏览器 / 系统浏览器, and onArgo fires before Argo open.
  let argoHookFired = 0;
  let baseRestored = 0;
  const mouseEv = { button: 0, clientX: 240, clientY: 180, detail: 1, preventDefault() {}, stopPropagation() {} };
  assert.equal(handleTerminalLink('https://docs.example.com/page', mouseEv, {
    native: true, mac: true, swap: false, ctx: 'root:/repo', key: 'terminal:t1', hostID: 'local',
    onArgo: () => { argoHookFired++; assert.equal(busEvents.length, 0, 'onArgo must fire before open-url'); },
    focusTerminal: () => false, // declines focus hijack so baseRestore runs
  }), true);
  assert.equal(menus.length, 1);
  assert.equal(menus[0].x, 240);
  assert.equal(menus[0].y, 180);
  const labels = Array.from(menus[0].items.filter((it) => typeof it === 'object' && it.label).map((it) => it.label));
  assert.deepEqual(labels, ['复制链接', 'Argo 浏览器', '系统浏览器']);

  // Verify restore() falls back to baseRestore when focusTerminal() returns false.
  const origRestore = menus[0]._restore;
  menus[0]._restore = (reason) => { origRestore(reason); };
  const elWithBase = menus[0];
  // Re-test with an injected baseRestore on contextMenu.
  let baseCalled = 0;
  scope.contextMenu = (x, y, items, opts) => {
    const el = { x, y, items, opts, _restore: () => { baseCalled++; } };
    menus.push(el);
    return el;
  };
  const ev2 = { button: 0, clientX: 10, clientY: 20, detail: 1, preventDefault() {}, stopPropagation() {} };
  handleTerminalLink('https://docs.example.com/r', ev2, { native: true, mac: true, focusTerminal: () => false });
  menus.at(-1)._restore('escape');
  assert.equal(baseCalled, 1, 'restore() must delegate to baseRestore when focusTerminal() returns false');

  // Triggering Argo browser runs onArgo then emits open-url.
  elWithBase.items.find((it) => it?.label === 'Argo 浏览器').onClick();
  assert.equal(argoHookFired, 1);
  assert.equal(busEvents.length, 1);
  assert.equal(busEvents[0].payload.force, 'argo');

  elWithBase.items.find((it) => it?.label === '系统浏览器').onClick();
  assert.deepEqual(openedExternal, ['https://docs.example.com/page']);

  // 2) Keyboard Enter activation anchors menu at element bounding rect.
  const kbdEv = {
    button: 0, clientX: 0, clientY: 0, detail: 0,
    currentTarget: { getBoundingClientRect: () => ({ left: 120, bottom: 340 }) },
    preventDefault() {}, stopPropagation() {},
  };
  handleTerminalLink('https://docs.example.com/kbd', kbdEv, { native: true, mac: true, swap: false });
  assert.equal(menus.at(-1).x, 120);
  assert.equal(menus.at(-1).y, 344);

  // 3) Remote host loopback ⌘+Click on [::]:3000 shows FT66-04 confirmation menu instead of opening immediately.
  const beforeMenus = menus.length;
  const cmdRemote = { button: 0, metaKey: true, shiftKey: false, clientX: 40, clientY: 60, preventDefault() {}, stopPropagation() {} };
  handleTerminalLink('http://[::]:3000/app', cmdRemote, { native: true, mac: true, swap: false, remoteHost: 'prod-1', hostID: 'remote' });
  assert.equal(menus.length, beforeMenus + 1, 'remote [::] loopback must open FT66-04 confirmation menu');
  const remoteLabels = Array.from(menus.at(-1).items.filter((it) => it?.label).map((it) => it.label));
  assert.deepEqual(remoteLabels, ['复制链接', '仍在远程打开']);

  // 4) Remote explicit hostID system open tunnels via openPort in native shell and dispatches loopbackRefusal in plain Web.
  const shiftCmdRemote = { button: 0, metaKey: true, shiftKey: true, clientX: 40, clientY: 60, preventDefault() {}, stopPropagation() {} };
  handleTerminalLink('http://localhost:8080/status', shiftCmdRemote, { native: true, mac: true, swap: false, hostID: 'remote' });
  assert.equal(posts.length, 1);
  assert.equal(posts[0].type, 'openPort');
  assert.equal(posts[0].hostID, 'remote');
  assert.equal(posts[0].port, 8080);

  inShell = false;
  const webRemote = { button: 0, metaKey: true, shiftKey: false, clientX: 40, clientY: 60, preventDefault() {}, stopPropagation() {} };
  handleTerminalLink('http://localhost:8080/status', webRemote, { native: false, mac: true, swap: false, hostID: 'remote' });
  assert.equal(refusals.length, 1);
  assert.equal(refusals[0].type, 'loopbackRefusal');
});

test('AgentChat runtime: user & assistant links route via pane.activateHttpLink and preserve focus in active, keyboard, and disabled/dead Chat', async (t) => {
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
  Object.defineProperty(Node.prototype, 'isConnected', {
    get() { for (let n = this; n; n = n.parentNode) if (n === document.body || n === document.head) return true; return false; },
  });
  Object.defineProperty(Node.prototype, 'childElementCount', { get() { return this.children.length; } });
  document.head = document.createElement('head'); document.prepend(document.head);
  document.getSelection = () => null;
  window.localStorage = dom.storage;

  const utilSrc = read('js/util.js');
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'))
    + slice(utilSrc, 'function listen(', '\nconst OPAQUE')
    + unmodule(slice(utilSrc, 'export class Emitter', '\nexport const bus'));

  const activated = [], fallbackLinks = [];
  let paneFocusCount = 0;
  let pageData = {
    identity: { run: 'run-1', engine: 'claude', session: 's-1' },
    source: 'src-1',
    items: [
      { id: 'u1', offset: 1, type: 'message', role: 'user', text: '看 `https://docs.example.com/user-code` 和 https://docs.example.com/user-bare' },
      { id: 'a1', offset: 2, type: 'message', role: 'assistant', text: '见 [规范](https://docs.example.com/a-md) 与 `https://docs.example.com/a-code`' },
    ],
    start: 0, end: 10, newer: false,
  };
  const api = {
    terminalChat: async () => structuredClone(pageData),
    agentApprovals: async () => ({ items: [] }),
    queue: async () => ({ run: 'run-1', items: [], later: [], sent: [] }),
  };
  class Observer { observe() {} disconnect() {} }
  const ctxObj = {
    ...dom, ...deliveryModel, ...ime, ...quote, ...quoteModel, ...drop, ...clip, ...xfer, ...chatModelModel, ...chatModelReceipts,
    projectChat, ChatWindow, askChoices, askLabels, parseMarkdown, safeCodeHttpUrl, chatSourceFile, resolveTermPath, isImage,
    extractChatImagePaths, unwrapPastedContent, stripNativeImagePlaceholders,
    fileURL: () => '', chatImageURL: () => '', chatElapsed: () => '1 秒',
    resolveToolFile: (_it, p) => ({ path: p, open: true }),
    chatToolNode: (it) => context.h('div.chat-tool', it.text || ''),
    viewImage() {}, openLocalPath() {}, openExternal() {}, questionAnswered() {}, copyText: () => true, toast() {},
    inNativeShell: () => true, isMac: true,
    handleTerminalLink: (url, ev, opts) => { fallbackLinks.push({ url, opts }); return true; },
    terminalLinkHint: () => 'hint-fallback',
    newAttemptID: () => 'att-1', LINK_WAIT_MS: 0,
    apiFor: () => api, approvalSnapshotVersion: () => 0, agentApprovalCard: () => context.h('div'),
    activeHostID: () => 'h1', visiblePane: () => true, asset: (v) => v,
    app: { wsId: 'ws-1', home: '/home/dev', settings: { browserLinkSwap: false }, agents: { bound: () => new Map([['run-1', { run: 'run-1', terminal: 'pane-1', id: 's-1', engine: 'claude', state: 'done' }]]) } },
    IntersectionObserver: Observer, ResizeObserver: Observer, AbortController, FormData, URL, console, setTimeout, clearTimeout,
    requestAnimationFrame: (fn) => setTimeout(fn, 0), cancelAnimationFrame: (id) => clearTimeout(id),
    ChatNavigation: class { constructor() { this.el = context.h('div.nav'); this.panel = { hidden: true }; this.ime = ime.createImeGuard(); } reset() {} updateReady() {} pause() {} resume() {} dispose() {} open() {} },
    ChatRail: null, ChatSelectionBar: null,
  };
  const context = vm.createContext(ctxObj);
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter(); globalThis.icon = (n) => h('span', { dataset: { icon: n } });`, context);
  vm.runInContext(unmodule(read('js/session-markdown.js')), context);
  const chatSrc = unmodule(read('js/agent-chat.js')).replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
  vm.runInContext(`${chatSrc}\nglobalThis.AgentChat = AgentChat;`, context);

  const pane = {
    hostID: 'h1', ws: 'ws-1', id: 'pane-1', key: 'terminal:pane-1', ctx: 'root:/repo',
    agent: { run: 'run-1', engine: 'claude' }, info: { id: 'pane-1', cwd: '/repo' },
    el: context.h('section.pane-term'), head: context.h('header', context.h('div.acts')), host: context.h('div'),
    urlHint: (u) => `pane-hint:${u}`,
    activateHttpLink: (url, ev, extra) => { activated.push({ url, extra }); return true; },
    markSeen() {}, flushOutbox() {}, ensureOpen() {}, refit() {}, focus() { paneFocusCount++; },
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);

  const chat = new context.AgentChat(pane);
  chat.visible = true;
  chat.setActive(true, false);
  chat.schedulePoll = () => {};
  chat.resizeInput = () => {};
  t.after(() => { if (!chat.disposed) chat.dispose(); });
  await chat.load('latest');

  const links = chat.list.querySelectorAll('a:not(.chat-source-link)');
  assert.equal(links.length, 4, '2 user links + 2 assistant links');
  assert.equal(links[0].getAttribute('title'), 'pane-hint:https://docs.example.com/user-code');

  // 1) Mouse click when composer was focused restores focus to chat.input (never steals to hidden xterm).
  chat.input.disabled = false;
  chat.input.focus();
  links[0].click();
  assert.equal(activated.length, 1);
  assert.equal(activated[0].url, 'https://docs.example.com/user-code');
  assert.equal(activated[0].extra.focusTerminal(), true);
  assert.equal(document.activeElement, chat.input);
  assert.equal(paneFocusCount, 0);

  // 2) Keyboard Tab+Enter on link declines focus hijack (returns false so menu baseRestore keeps focus on link).
  links[2].focus();
  links[2].click();
  assert.equal(activated.at(-1).url, 'https://docs.example.com/a-md');
  assert.equal(activated.at(-1).extra.focusTerminal(), false, 'transcript keyboard link focus must not be hijacked to chat.input');

  // 3) Dead/disabled Chat falls back cleanly to chat.scroller instead of dropping focus to document.body!
  chat.input.disabled = true;
  document.activeElement = document.body;
  links[3].click();
  assert.equal(activated.at(-1).extra.focusTerminal(), true);
  assert.equal(document.activeElement, chat.scroller);

  // 4) When pane.activateHttpLink is absent, AgentChat falls back directly to handleTerminalLink.
  delete pane.activateHttpLink;
  links[1].click();
  assert.equal(fallbackLinks.length, 1);
  assert.equal(fallbackLinks[0].url, 'https://docs.example.com/user-bare');
  assert.equal(fallbackLinks[0].opts.ctx, 'root:/repo');
});

test('AgentAnswer & SessionView runtime: links route through handleTerminalLink with onArgo modal close, key, and cross-workspace guard', () => {
  const dom = createDOM();
  const utilSrc = read('js/util.js');
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'))
    + slice(utilSrc, 'function listen(', '\nconst OPAQUE');
  const handled = [];
  let closedModal = 0;
  let selectionState = null;
  dom.document.getSelection = () => selectionState;

  // Test real AgentAnswer linkContext + answerExternalLink + inlineNodes + renderMarkdown.
  const ansSrc = read('js/agent-answer.js');
  const ansSlice = unmodule(slice(ansSrc, 'async function linkContext(', '\n// The menu and palette'))
    + '\n'
    + unmodule(ansSrc.slice(ansSrc.indexOf('function answerLinkHint(')));
  const ansCtx = vm.createContext({
    ...dom,
    isMac: true,
    inNativeShell: () => true,
    activeHostID: () => 'h-remote',
    app: { wsId: 'ws-active', home: '/home/dev', settings: { browserLinkSwap: false }, terms: new Map([['t1', { cwd: '/repo', remote: { host: 'prod-1' } }]]) },
    parseMarkdown, safeCodeHttpUrl, openExternal() {}, openLocalPath() {},
    probePaths: async () => new Map(), probeCommits: async () => new Map(),
    findCommitTokens: () => [],
    withPaths: (text) => [text],
    tableView: () => dom.document.createElement('table'),
    isLoopbackUrl, remoteLinkHint, terminalLinkHint,
    handleTerminalLink: (href, ev, opts) => {
      handled.push({ href, opts });
      if (ev?.shiftKey) return false;
      opts.onArgo?.();
      return true;
    },
    URL,
  });
  vm.runInContext(helpers, ansCtx);
  const ansApi = vm.runInContext(`${ansSlice}\n({ linkContext, renderMarkdown });`, ansCtx);

  // Same-workspace answer passes ctx, key, hostID, remoteHost, and modal leave hook.
  return ansApi.linkContext({ ws: 'ws-active', ctx: 'root:/repo', terminal: 't1', hostID: 'h-remote' }, [], () => { closedModal++; }).then((sameLink) => {
    assert.equal(sameLink.ctx, 'root:/repo');
    assert.equal(sameLink.key, 'terminal:t1');
    assert.equal(sameLink.remoteHost, 'prod-1');
    const [p] = ansApi.renderMarkdown('See [a](https://docs.example.com/ans) and `http://localhost:9000/ui` and `https://...`', sameLink);
    const links = p.querySelectorAll('a');
    assert.equal(links.length, 2);
    assert.match(links[1].getAttribute('title'), /prod-1/);
    links[1].click();
    assert.equal(handled.length, 1);
    assert.equal(handled[0].href, 'http://localhost:9000/ui');
    assert.equal(handled[0].opts.key, 'terminal:t1');
    assert.equal(handled[0].opts.remoteHost, 'prod-1');
    assert.equal(closedModal, 1, 'onArgo closes AgentAnswer modal before Argo browser opens');

    // Middle-click auxclick is cancelled on AgentAnswer links too.
    assert.equal(dom.dispatch(links[0], 'auxclick', { button: 1 }).defaultPrevented, true);

    // Cross-workspace answer strips foreign ctx & key so browser.js cannot allocate phantom context buckets!
    return ansApi.linkContext({ ws: 'ws-other', ctx: 'root:/foreign', terminal: 't1', hostID: 'h-remote' }, [], () => {}).then((otherLink) => {
      assert.equal(otherLink.ctx, undefined);
      assert.equal(otherLink.key, undefined);
    });
  });
});

test('ui.js contextMenu: clicking URL header keeps focus inside menu so Escape, arrows, and Tab trap keep working', () => {
  const dom = createDOM();
  const utilSrc = read('js/util.js');
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'))
    + slice(utilSrc, 'function listen(', '\nconst OPAQUE');
  const overlays = dom.document.createElement('div');
  overlays.id = 'overlays';
  dom.document.body.append(overlays);
  dom.document.getElementById = (id) => (id === 'overlays' ? overlays : null);
  dom.document.activeElement = dom.document.body;
  Object.defineProperty(dom.Node.prototype, 'isConnected', {
    get() { for (let n = this; n; n = n.parentNode) if (n === dom.document.body || n === dom.document.head) return true; return false; },
  });
  Object.defineProperty(dom.Node.prototype, 'nextElementSibling', {
    get() {
      const kids = this.parentNode?.children || [];
      const idx = kids.indexOf(this);
      return idx >= 0 ? (kids[idx + 1] || null) : null;
    },
  });

  const uiSrc = read('js/ui.js');
  const menuSlice = unmodule(slice(uiSrc, '// ---------- context menu ----------', '// ---------- toasts ----------'));
  const ctx = vm.createContext({
    ...dom,
    $$: (sel, root = dom.document) => [...root.querySelectorAll(sel)],
    innerWidth: 1200, innerHeight: 800,
    icon: (n) => dom.document.createElement('span'),
    cliLogo: () => dom.document.createElement('span'),
    captureFocusTarget: () => null,
    restoreFocus() {},
    setTimeout, clearTimeout,
  });
  vm.runInContext(helpers, ctx);
  const { contextMenu, menuOpen } = vm.runInContext(`${menuSlice}\n({ contextMenu, menuOpen });`, ctx);

  const el = contextMenu(100, 100, [
    { header: 'https://docs.example.com/long-url', url: true },
    { label: '复制链接', onClick() {} },
    '-',
    { label: 'Argo 浏览器', onClick() {} },
  ], { label: '链接操作' });
  assert.equal(menuOpen(), true);
  assert.equal(el.tabIndex, -1);

  // Clicking non-interactive .mh.url header prevents default blur!
  const header = el.querySelector('.mh.url');
  const mdEv = dom.dispatch(header, 'mousedown', { button: 0 });
  assert.equal(mdEv.defaultPrevented, true, 'mousedown on URL header must prevent blur');

  // If another overlay opens above the menu or focus moves to another control (e.g. Command Palette input),
  // the menu capture listener yields instead of hijacking ArrowDown/Tab/Escape!
  const otherInput = dom.document.createElement('input');
  dom.document.body.append(otherInput);
  dom.document.activeElement = otherInput;
  const hijackAttempt = dom.dispatch(dom.document, 'keydown', { key: 'ArrowDown' });
  assert.equal(hijackAttempt.defaultPrevented, false, 'menu must not hijack keys when focus belongs to another control');

  const cover = dom.document.createElement('div');
  cover.className = 'backdrop';
  overlays.append(cover);
  dom.document.activeElement = dom.document.body;
  const coveredAttempt = dom.dispatch(dom.document, 'keydown', { key: 'Escape' });
  assert.equal(coveredAttempt.defaultPrevented, false, 'menu must yield when covered by a newer overlay');
  cover.remove();

  // Back to uncovered body fallback: Tab/ArrowUp/Escape still work cleanly.
  dom.document.activeElement = dom.document.body;
  const tabEv = dom.dispatch(dom.document, 'keydown', { key: 'Tab' });
  assert.equal(tabEv.defaultPrevented, true, 'Tab stays trapped while menu is open');
  const upEv = dom.dispatch(dom.document, 'keydown', { key: 'ArrowUp' });
  assert.equal(upEv.defaultPrevented, true);
  assert.equal(dom.document.activeElement.textContent, 'Argo 浏览器', 'ArrowUp from outside lands on last item');

  const escEv = dom.dispatch(dom.document, 'keydown', { key: 'Escape' });
  assert.equal(escEv.defaultPrevented, true);
  assert.equal(menuOpen(), false, 'Escape closes menu cleanly');
});
