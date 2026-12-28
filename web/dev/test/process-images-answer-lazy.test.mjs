// The answer layer reads compact process metadata first and requests the full
// turn only when its folded process is expanded, with stale replies ignored.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const settle = async () => { for (let i = 0; i < 30; i++) await Promise.resolve(); };
const deferred = () => { let resolve, reject; const promise = new Promise((a, b) => { resolve = a; reject = b; }); return { promise, resolve, reject }; };

class El {
  constructor(tag = 'div') {
    this.tagName = String(tag).toUpperCase();
    this.attrs = {}; this.dataset = {}; this.children = []; this.parentNode = null;
    this.events = {}; this.style = {}; this.className = ''; this.hidden = false;
    this.isConnected = true; this.open = false; this.scrollTop = 0;
    this.classList = {
      add: (...names) => { const set = new Set(this.className.split(/\s+/).filter(Boolean)); for (const n of names) set.add(n); this.className = [...set].join(' '); },
      remove: (...names) => { const set = new Set(this.className.split(/\s+/).filter(Boolean)); for (const n of names) set.delete(n); this.className = [...set].join(' '); },
      contains: (name) => this.className.split(/\s+/).includes(name),
    };
  }
  get childNodes() { return this.children; }
  append(...nodes) { for (const n of nodes.flat(Infinity)) { if (n == null || n === false) continue; if (typeof n === 'string') { this.children.push({ nodeType: 3, textContent: n, parentNode: this }); continue; } n.parentNode = this; this.children.push(n); } }
  prepend(...nodes) { const list = []; for (const n of nodes.flat(Infinity)) { if (n == null || n === false) continue; list.push(typeof n === 'string' ? { nodeType: 3, textContent: n, parentNode: this } : n); } this.children.unshift(...list); }
  replaceChildren(...nodes) { for (const c of this.children) if (c && typeof c === 'object') c.parentNode = null; this.children = []; this.append(...nodes); }
  addEventListener(type, fn) { (this.events[type] ||= []).push(fn); }
  removeEventListener(type, fn) { this.events[type] = (this.events[type] || []).filter((f) => f !== fn); }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  hasAttribute(k) { return Object.hasOwn(this.attrs, k); }
  replaceWith(node) {
    const parent = this.parentNode;
    const i = parent?.children.indexOf(this);
    if (i >= 0) {
      parent.children[i] = node;
      node.parentNode = parent;
      this.parentNode = null;
    }
  }
  removeAttribute(k) { delete this.attrs[k]; }
  focus() {}
  blur() {}
  scrollIntoView() {}
  scrollTo() {}
  getBoundingClientRect() { return { top: 0, left: 0, bottom: 0, right: 0, width: 0, height: 0 }; }
  contains(node) { for (let cur = node; cur; cur = cur.parentNode) if (cur === this) return true; return false; }
  matches(sel) {
    const parts = String(sel).trim().split(/\s+/);
    const last = parts.at(-1);
    if (last.startsWith('.')) return this.classList.contains(last.slice(1));
    if (last.startsWith('[')) { const m = last.match(/^\[([^=\]]+)(?:="?([^"\]]*)"?)?\]$/); return m ? (m[2] === undefined ? Object.hasOwn(this.attrs, m[1]) : this.attrs[m[1]] === m[2]) : false; }
    return this.tagName === last.toUpperCase();
  }
  closest(sel) { for (let cur = this; cur; cur = cur.parentNode) if (cur.matches?.(sel)) return cur; return null; }
  querySelectorAll(sel) {
    const out = [];
    const walk = (node) => {
      for (const child of node.children || []) {
        if (!child || child.nodeType === 3) continue;
        if (child.matches(sel)) out.push(child);
        walk(child);
      }
    };
    walk(this);
    return out;
  }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
  get textContent() { return this.children.map((c) => c.textContent ?? '').join(''); }
  set textContent(v) { this.replaceChildren(String(v)); }
}

function h(sel, attrs, ...kids) {
  if (attrs && (typeof attrs !== 'object' || Array.isArray(attrs) || attrs instanceof El)) { kids.unshift(attrs); attrs = null; }
  const [tag, ...classes] = String(sel).split('.');
  const el = new El(tag || 'div');
  if (classes.length) el.className = classes.join(' ');
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (v === undefined || v === null || v === false) continue;
      if (k === 'key') el._key = String(v);
      else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2).toLowerCase(), v);
      else if (k === 'class') el.className += (el.className ? ' ' : '') + v;
      else if (k === 'dataset') Object.assign(el.dataset, v);
      else if (k === 'text') el.textContent = v;
      else if (k === 'style' && typeof v === 'object') Object.assign(el.style, v);
      else el.setAttribute(k, v === true ? '' : v);
    }
  }
  el.append(...kids);
  return el;
}

function harness() {
  const calls = [], errors = [], images = [];
  let host = 'host-a';
  const app = { wsId: 'w1', home: '/home/u', agents: new Map(), terms: new Map(), ui: { ctx: 'root:/repo' } };
  const lite = () => ({
    turn: 1, turns: 1, final: true, text: '答案',
    prompt: { nativeId: 'p1', text: '看看图' },
    process: [
      { type: 'message', role: 'user', text: '', images: [{ type: 'image/png' }] },
      { type: 'message', role: 'error', label: '错误', text: 'original failure' },
    ],
  });
  const full = () => ({
    turn: 1, turns: 1, final: true, text: '答案',
    prompt: { nativeId: 'p1', text: '看看图' },
    process: [
      { type: 'message', role: 'user', text: '', images: [{ type: 'image/png', data: 'YWJj' }] },
      { type: 'message', role: 'error', label: '错误', text: 'original failure' },
    ],
  });
  let fullReply = null;
  const api = {
    agentAnswer: async (run, pick) => {
      calls.push(['agentAnswer', run, { ...pick }]);
      if (pick.images) return fullReply ? fullReply.promise : full();
      return lite();
    },
  };
  const messageImages = (_text, imgs) => {
    images.push(imgs.map((i) => ({ type: i.type, data: i.data || '' })));
    return h('div.message-images', ...(imgs.some((i) => i.data) ? [h('button.image-thumb', 'img')] : []));
  };
  let modalOptions = null, closeModal = null;
  const document = {
    hidden: false,
    addEventListener() {}, removeEventListener() {},
    getSelection: () => null,
    createElement: (tag) => new El(tag),
    createTextNode: (text) => ({ nodeType: 3, textContent: text }),
    querySelector: () => null,
    querySelectorAll: () => [],
  };
  const sandbox = {
    h, app, api, apiFor: () => api, activeHostID: () => host, document,
    modal: (options) => new Promise((resolve) => {
      modalOptions = options;
      const ctl = { box: new El('div'), close: (value) => resolve(value) };
      closeModal = () => ctl.close(null);
      options.init?.(ctl);
    }),
    toast: () => {}, toastError: (...args) => errors.push(args),
    displayName: (x) => x, icon: () => h('span'), bus: { on() {}, emit() {} },
    pathSegments: () => [], extractAnswerPathCandidates: () => [], pathRoutes: async () => [],
    probeCommits: async () => new Map(), findCommitTokens: () => [], chatSourceFile: () => null,
    parseMarkdown: () => [], isMermaidLanguage: () => false, isDiffLanguage: () => false,
    renderChatMermaidBlock: () => h('div'), tryRenderFencedMathBlock: () => null,
    renderMathBlockNode: () => h('div'), renderMathInlineNode: () => h('span'),
    tableView: () => h('table'), copyText: async () => {}, copyLater: async () => {},
    openCommitMenu: () => {}, commitHint: () => '', timeNodes: () => [],
    handleTerminalLink: () => {}, isLoopbackUrl: () => false, remoteLinkHint: () => '', terminalLinkHint: () => '',
    openLocalPath: () => {}, openExternal: () => {}, inNativeShell: () => false, isMac: false,
    autoLabel: () => '自动', answerable: () => false, answerQuote: () => ({}), chooseQuoteTarget: () => {},
    highlight: () => null, safeCodeHttpUrl: (x) => x, renderPersonaRelay: () => h('aside'),
    messageImages, processNeedsImages: (view) => (view?.process || []).some((it) => Array.isArray(it?.images) && it.images.some((img) => img && !img.data)),
    processSummary: (items) => `过程 ${items.length}`, turnCache: (read, latest) => {
      const kept = new Map();
      return (n) => { if (kept.has(n)) return kept.get(n); const p = read(n); kept.set(n, p); p.then((v) => { if (latest(v)) kept.delete(n); }, () => kept.delete(n)); return p; };
    },
    locateHit: () => null, selectedPart: () => '', requestAnimationFrame: (fn) => { fn(); return 1; }, cancelAnimationFrame() {},
    globalThis: null,
  };
  sandbox.globalThis = sandbox;
  const source = fs.readFileSync(new URL('../../js/agent-answer.js', import.meta.url), 'utf8')
    .replace(/^import [^;]*;\n/gm, '').replace(/^export (async )?/gm, '$1').replace(/^\{ answerable \};$/gm, '');
  vm.runInNewContext(source + '\nthis.openAnswer = openAnswer;', sandbox);
  return {
    calls, errors, images, sandbox, app,
    setHost: (value) => { host = value; },
    deferFull: () => { fullReply = deferred(); return fullReply; },
    open: (src = { hostID: 'host-a', ws: 'w1', run: 'run-1' }) => sandbox.openAnswer(src),
    modal: () => modalOptions,
    close: () => closeModal?.(),
  };
}

test('expanding the folded process loads the full turn once and keeps image-only messages', async () => {
  const f = harness();
  const opening = f.open();
  await settle();
  assert.deepEqual(JSON.parse(JSON.stringify(f.calls)), [['agentAnswer', 'run-1', {}]], 'initial read is compact');
  const body = f.modal().body;
  const details = body.querySelector('.answer-process');
  assert.ok(details, 'folded process rendered');
  assert.equal(body.querySelectorAll('.answer-image-pending').length, 1, 'compact image-only message keeps a placeholder');
  const msgs = body.querySelectorAll('.answer-msg');
  assert.equal(msgs.length, 2, 'process item order preserved');
  assert.equal(msgs[1].dataset.item, '1');
  assert.ok(msgs[1].textContent.includes('错误'), 'error message item preserved');
  details.open = true;
  for (const fn of details.events.toggle || []) fn({ target: details });
  await settle();
  assert.deepEqual(JSON.parse(JSON.stringify(f.calls.at(-1))), ['agentAnswer', 'run-1', { prompt: 'p1', images: true }]);
  assert.equal(details.open, true, 'process stays expanded after the full reply');
  assert.ok(details.querySelector('.message-images'), 'full reply renders the shared image strip');
  assert.equal(details.querySelectorAll('.answer-image-pending').length, 0);
  assert.deepEqual(f.images.at(-1), [{ type: 'image/png', data: 'YWJj' }]);
  assert.equal(details.children.some((c) => c.tagName === 'SUMMARY'), true, 'summary preserved');
  f.close();
  await opening;
});

test('a late full reply after closing the layer or leaving its scope does not replace content', async () => {
  const f = harness();
  const opening = f.open();
  await settle();
  const details = f.modal().body.querySelector('.answer-process');
  const pending = f.deferFull();
  details.open = true;
  for (const fn of details.events.toggle || []) fn({ target: details });
  await settle();
  const before = details.children.length;
  f.close();
  await opening;
  pending.resolve({ turn: 1, turns: 1, final: true, text: '答案', prompt: { nativeId: 'p1', text: '看看图' },
    process: [{ type: 'message', role: 'user', text: '', images: [{ type: 'image/png', data: 'YWJj' }] }] });
  await settle();
  assert.equal(details.children.length, before, 'closed layer ignores the late reply');
  assert.equal(f.errors.length, 0);

  const g = harness();
  const opening2 = g.open();
  await settle();
  const details2 = g.modal().body.querySelector('.answer-process');
  const pending2 = g.deferFull();
  details2.open = true;
  for (const fn of details2.events.toggle || []) fn({ target: details2 });
  await settle();
  g.setHost('host-b');
  pending2.resolve({ turn: 1, turns: 1, final: true, text: '答案', prompt: { nativeId: 'p1', text: '看看图' },
    process: [{ type: 'message', role: 'user', text: '', images: [{ type: 'image/png', data: 'YWJj' }] }] });
  await settle();
  assert.equal(details2.querySelector('.image-thumb'), null, 'switched host reply is rejected');
  assert.equal(details2.querySelectorAll('.answer-image-pending').length, 1, 'placeholder stays until a valid reply');
  assert.ok(g.errors.length > 0, 'scope change reports a read error');
  g.close();
  await opening2;
});
