// Execute the real file explorer, FilePane and range reader with in-memory
// DOM, navigation and read transport. No browser, server or user files.
import fs from 'node:fs/promises';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { containingRoot, contextRoots, launchRoot } from '../../../js/contexts.js';
import { TextEditModel, applySourceInput } from '../../../js/text-edit-model.js';

const sourceRoot = process.env.ARGO_FILE_BROWSER_SOURCE_ROOT || fileURLToPath(new URL('../../../js/', import.meta.url));
export const flush = async () => { for (let n = 0; n < 40; n++) await Promise.resolve(); };
export const entry = (p, more = {}) => ({ path: p, name: p.split('/').pop(), ...more });
export function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}

class Element {
  constructor(tag, ownerDocument = null) {
    this.tagName = tag; this.nodeType = 1; this.childNodes = []; this.attrs = {};
    this.ownerDocument = ownerDocument;
    this.dataset = {}; this.style = {}; this.className = ''; this.handlers = {};
    this.value = ''; this.parentNode = null; this.isConnected = true; this.offsetParent = {};
  }
  append(...nodes) {
    for (const value of nodes.flat(Infinity)) {
      const node = value instanceof Element ? value : new Text(value, this.ownerDocument);
      node.parentNode = this; this.childNodes.push(node);
    }
  }
  insertBefore(node, ref) {
    node.remove();
    this.childNodes.splice(this.childNodes.indexOf(ref), 0, node);
    node.parentNode = this; node.isConnected = true;
  }
  replaceChildren(...nodes) {
    for (const old of this.childNodes) {
      if (this.ownerDocument && old.contains(this.ownerDocument.activeElement)) this.ownerDocument.activeElement = this.ownerDocument.body;
      old.parentNode = null; old.isConnected = false;
    }
    this.childNodes = []; this.append(...nodes);
  }
  setAttribute(k, v) {
    this.attrs[k] = String(v);
    if (k === 'value') this.value = String(v);
    if (k === 'class') this.className = String(v);
  }
  getAttribute(k) { return this.attrs[k] ?? null; }
  get firstChild() { return this.childNodes[0] || null; }
  get firstElementChild() { return this.childNodes.find(n => n.nodeType === 1) || null; }
  get classList() {
    const tokens = () => this.className.split(/\s+/).filter(Boolean);
    return {
      add: (...names) => { this.className = [...new Set([...tokens(), ...names.filter(Boolean)])].join(' '); },
      remove: (...names) => { const rm = new Set(names); this.className = tokens().filter(c => !rm.has(c)).join(' '); },
      contains: (name) => tokens().includes(name),
      toggle: (name, force) => {
        const cur = tokens();
        const on = force === undefined ? !cur.includes(name) : !!force;
        this.className = (on ? [...new Set([...cur, name])] : cur.filter(c => c !== name)).join(' ');
        return on;
      },
    };
  }
  get parentElement() { return this.parentNode?.nodeType === 1 ? this.parentNode : null; }
  contains(node) {
    for (; node; node = node.parentNode) if (node === this) return true;
    return false;
  }
  closest(selector) {
    for (let node = this; node; node = node.parentElement) if (node.matches(selector)) return node;
    return null;
  }
  replaceWith(...nodes) {
    const parent = this.parentNode;
    if (!parent) return;
    const at = parent.childNodes.indexOf(this);
    const inserted = nodes.flatMap(node => node.nodeType === 11 ? node.childNodes.splice(0) : [node]);
    for (const node of inserted) node.parentNode = parent;
    parent.childNodes.splice(at, 1, ...inserted);
    this.parentNode = null;
  }
  addEventListener(type, fn) { this.handlers[type] = fn; }
  fire(type, extras = {}) { return this.handlers[type]?.({ target: this, preventDefault() {}, ...extras }); }
  click() { return this.fire('click'); }
  input(value) { this.value = value; return this.fire('input'); }
  focus() { this.focused = true; if (this.ownerDocument) this.ownerDocument.activeElement = this; }
  remove() { if (this.parentNode) this.parentNode.childNodes.splice(this.parentNode.childNodes.indexOf(this), 1); this.parentNode = null; this.isConnected = false; }
  scrollIntoView(options) { this.scrolledIntoView = true; this.scrollBlock = options?.block; }
  matches(selector) {
    if (selector.includes(',')) return selector.split(',').some(s => this.matches(s.trim()));
    const plain = selector.replace(/\[[^\]]*\]/g, '');
    const tag = plain.match(/^[a-z]+/i)?.[0];
    if (tag && tag !== this.tagName) return false;
    for (const cls of plain.matchAll(/\.([\w-]+)/g)) if (!this.className.split(/\s+/).includes(cls[1])) return false;
    for (const [, key, value] of selector.matchAll(/\[([\w-]+)(?:="?([^\]"]+)"?)?\]/g)) {
      const got = key.startsWith('data-') ? this.dataset[key.slice(5)] : this.attrs[key];
      if (got === undefined || value !== undefined && got !== value) return false;
    }
    return true;
  }
  querySelectorAll(selector) {
    const out = [], selectors = selector.split(',');
    const walk = node => { for (const child of node.childNodes) {
      if (selectors.some(s => child.matches(s))) out.push(child);
      walk(child);
    } };
    walk(this); return out;
  }
  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
  get textContent() { return this.childNodes.map(n => n.textContent).join(''); }
  set textContent(value) { this.replaceChildren(String(value)); }
}
class Text extends Element {
  constructor(value, ownerDocument) { super('#text', ownerDocument); this.nodeType = 3; this.data = String(value); }
  get textContent() { return this.data; }
  set textContent(value) { this.data = String(value); }
  matches() { return false; }
}

export async function fixture({ realPanes = false, honorSearchAbort = false, modal, confirmDialog } = {}) {
  let hostID = 'host-a', now = 0, timerID = 0;
  const timers = new Map(), intervals = new Map(), reads = [], opened = [], toasts = [], panes = [], types = new Map();
  const urls = [], revoked = [], recent = [], events = [], menus = [];
  const workspaces = [{ id: 'ws-a', roots: [{ path: '/fixture/repo-a' }] }, { id: 'ws-b', roots: [{ path: '/fixture/repo-b' }] }];
  const app = { wsId: 'ws-a', ui: { ctx: 'root:/fixture/repo-a', contexts: {} }, settings: { rightPanel: 'files' }, workspaces };
  Object.defineProperty(app, 'ws', { get: () => app.workspaces.find(w => w.id === app.wsId) });
  const request = (kind, args) => {
    const d = deferred(), read = { kind, hostID, ...args, ...d };
    reads.push(read);
    if (honorSearchAbort && kind === 'search' && args.signal) {
      args.signal.addEventListener('abort', () => d.reject(new DOMException('Cancelled', 'AbortError')), { once: true });
    }
    return d.promise;
  };
  const apiFor = id => ({
    fileTree: (ws, p, signal) => request('tree', { hostID: id, ws, path: p, signal }),
    fileSearch: (ws, p, q, mode, signal) => request('search', { hostID: id, ws, path: p, q, mode, signal }),
    stat: (ws, p, signal) => request('stat', { hostID: id, ws, path: p, signal }),
    // Simulate a pre-text endpoint so the real bounded download path runs.
    sourceContent() { throw Object.assign(new Error('text route unavailable'), { status: 404 }); },
    markdownContent: (ws, p, signal) => request('markdown', { hostID: id, ws, path: p, signal }),
    saveMarkdownContent: (ws, p, text, revision) => request('save', { hostID: id, ws, path: p, text, revision }),
  });
  const clientFor = id => ({
    fetch: (url, init) => { const d = deferred(); reads.push({ kind: 'download', hostID: id, url, init, ...d }); return d.promise; },
  });
  const textWalker = root => {
    const nodes = [];
    const visit = node => { if (node.nodeType === 3) nodes.push(node); for (const child of node.childNodes || []) visit(child); };
    for (const child of root.childNodes || []) visit(child);
    let at = 0;
    return { currentNode: root, nextNode() { this.currentNode = nodes[at++] || null; return this.currentNode; } };
  };
  const document = {
    hidden: false, createElement: tag => new Element(tag, document), createElementNS: (_ns, tag) => new Element(tag, document),
    createTextNode: s => new Text(s, document),
    createDocumentFragment: () => { const node = new Element('#fragment', document); node.nodeType = 11; return node; },
    createTreeWalker: root => textWalker(root),
  };
  document.body = new Element('body', document); document.activeElement = document.body;
  const windowListeners = new Map();
  const context = vm.createContext({
    console, AbortController, AbortSignal, DOMException, URLSearchParams, TextDecoder, Uint8Array, Blob,
    Node: Element, NodeFilter: { SHOW_TEXT: 4 }, CSS: { escape: String }, document, navigator: { platform: 'Linux' },
    window: { addEventListener(t, fn) { if (!windowListeners.has(t)) windowListeners.set(t, []); windowListeners.get(t).push(fn); } },
    setTimeout: (fn, ms) => { const id = ++timerID; timers.set(id, { fn, at: now + ms }); return id; },
    clearTimeout: id => timers.delete(id),
    setInterval: fn => { const id = ++timerID; intervals.set(id, fn); return id; }, clearInterval: id => intervals.delete(id),
    requestAnimationFrame(fn) { fn(); },
    getComputedStyle: () => ({ lineHeight: '16' }),
    URL: { createObjectURL: blob => { const url = 'blob:file-test-' + urls.length; urls.push({ url, blob }); return url; }, revokeObjectURL: url => revoked.push(url) },
    loadTextEditModel: async () => ({ TextEditModel, applySourceInput }),
  });
  const noop = () => {};
  const terminal = {
    registerPaneType: (kind, def) => types.set(kind, def),
    addPane: (leaf, opts) => {
      const openedFile = file => { opened.push({ hostID, ...file, ws: leaf.ws, ctx: opts.ctx }); return file; };
      const p = realPanes ? types.get(leaf.k).create(leaf, opts.ctx) : { key: `file:${leaf.id}`, open: openedFile };
      if (realPanes) {
        const create = p.create;
        p.create = (file, parent) => create(openedFile(file), parent);
      }
      panes.push(p); return p;
    },
    allPanes: () => panes, savePaneLeaf: noop, revealPane: noop, notePaneFocus: noop, closePane: noop,
  };
  const stubs = {
    'state.js': { app, ctxUi: key => app.ui.contexts[key] ||= {}, saveSettings: noop, saveUi: noop },
    'host-client.js': { activeHostID: () => hostID, clientFor },
    'api.js': { apiFor }, 'terminals.js': terminal,
    'path-menu.js': { openPathMenu: (...args) => menus.push(args), downloadFile: noop }, 'caps.js': { hasCap: () => false, CAP: { source: 'files.source' } },
    'file-api-error.js': { fileApiErrorMessage: e => e.message },
    'pane-close.js': { createPaneCloseButton: () => new Element('button') },
    'images-model.js': { isImage: p => /\.(png|jpe?g|gif|webp|svg)$/i.test(p), fileURL: f => `${f.hostID}|${f.ws}|${f.path}` },
    'page-key.js': { mediaURL: (u) => u, retryImageWithMediaKey: () => {} },
    'html-preview.js': { prepareHTMLPreview: (text, file, roots, options) => request('html-preview', { text, file, roots, ...options }) },
    'file-markdown.js': { renderFileMarkdown: () => [], extractMarkdownHeadings: () => [], renderFileInlineNodes: () => [] }, 'file-markdown-model.js': { resolveDocPath: () => null },
    'quick-open-model.js': { noteRecentFile: value => recent.push(value) }, 'file-links.js': { openLocalPath: noop },
    'bridge.js': { openExternal: noop }, 'link-actions.js': { openSystem: noop }, 'clipboard.js': { copyText: noop },
    'ui.js': { toast: (...a) => toasts.push(a), modal: modal || noop, confirmDialog: confirmDialog || noop },
    'fuzzy.js': { fuzzy: noop }, 'git-op-model.js': { opText: noop },
    'clis.js': { cliIcon: noop }, 'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: noop }, 'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    'time-text.js': { whenText: noop, relText: noop, waitText: noop, fullText: noop, overnight: noop },
    'agentstate.js': { uiStatus: noop, maxAttention: noop, topAgent: noop, freshSince: noop, isUnread: noop, isNeedsYou: noop },
    'skills-model.js': { skillHex: noop },
  };
  Object.assign(context, ...Object.values(stubs), { containingRoot, contextRoots, launchRoot });
  const strip = source => source.replace(/^import .*;\n/gm, '').replace(/^export \{[^}]+\} from .*;\n/gm, '').replace(/^export /gm, '');
  const evaluate = async (name, exports) => {
    const source = (await fs.readFile(path.join(sourceRoot, name), 'utf8')).replace("import('./text-edit-model.js')", 'loadTextEditModel()');
    return vm.runInContext(`(() => { ${strip(source)}; return { ${exports} }; })()`, context, { filename: name });
  };
  // Run the complete real util module: declaration extraction breaks when a
  // helper grows beyond one line or gains dependencies outside the excerpt.
  Object.assign(context, await evaluate('util.js', 'h, bus, debounce, basename, fileRootLabels, icon, asset, ensureStylesheet, morph, memoChildren'));
  Object.assign(context, await evaluate('ime.js', 'createImeGuard, bindImeGuard'));
  Object.assign(context, await evaluate('file-read.js', 'readRange, lines'));
  Object.assign(context, await evaluate('file-group.js', 'FileGroup'));
  const view = await evaluate('file-view.js', 'openFileView, fileDrafts');
  Object.assign(context, view);
  const explorer = await evaluate('file-explorer.js', 'initFileExplorer, renderFiles, setRightPanel');
  const bus = context.bus;
  for (const e of ['workspace', 'context', 'host', 'file-selected']) bus.on(e, () => events.push(e));
  const root = new Element('div', document); document.body.append(root); explorer.initFileExplorer(root);
  return {
    app, reads, opened, toasts, panes, types, urls, revoked, recent, events, menus, root, timers, intervals,
    explorer, view,
    bus, document, hostID: () => hostID,
    beforeUnload() {
      let prevented = false;
      const ev = { preventDefault() { prevented = true; }, returnValue: undefined };
      for (const fn of windowListeners.get('beforeunload') || []) fn(ev);
      return prevented;
    },
    search: root.querySelector('.files-search'), list: root.querySelector('.files-list'), hint: root.querySelector('.files-hint'),
    tick(ms) {
      now += ms;
      for (const [id, t] of [...timers]) if (t.at <= now) { timers.delete(id); t.fn(); }
    },
    navigate({ host = hostID, ws = app.wsId, ctx, roots } = {}) {
      const changedHost = host !== hostID;
      if (changedHost || ws !== app.wsId) { for (const p of panes) p.dispose?.(); panes.length = 0; }
      hostID = host;
      if (changedHost) bus.emit('host', host);
      app.wsId = ws;
      if (roots) app.ws.roots = roots.map(p => ({ path: p }));
      app.ui.ctx = ctx || (app.ws ? 'root:' + app.ws.roots[0].path : null);
      bus.emit('workspace');
    },
  };
}

export async function initialTree(f, items = [entry('/fixture/repo-a/old.md')]) {
  f.explorer.renderFiles(); f.reads.find(r => r.kind === 'tree').resolve({ items }); await flush();
}
