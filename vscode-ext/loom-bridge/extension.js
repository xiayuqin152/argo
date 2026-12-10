// loom-bridge: links this VS Code window with Loom.
//
// It talks to loomd over the unix socket in LOOM_BRIDGE_SOCKET using one
// JSON object per line. Requests carry an `id`; the answer is
// {id, result} or {id, error} and has no `type`.
//   extension -> loomd: hello, send, selection, command, and the index
//                       requests symbols / definition / outline
//   loomd -> extension: open, diff, reveal
// Review (review.js; loomd side internal/vscode/review.go):
//   extension -> loomd: {id, type:"review", method, path, body?} forwarded to
//                       /api/review/*; pickAgent and agentText for the page
//   loomd -> extension: {id, type:"review", …} (the page opens the view),
//                       {type:"pickedAgent", requestId, target|null, error?}
//                       {type:"agentTextResult", requestId, ok, error?}
//   refresh (WF-06):    extension -> loomd {type:"reviewWatch", repos}
//                       loomd -> extension {type:"reviewChanged", repo}
//   threads (RV-05):    loomd -> extension {type:"reviewNotes", repo, id, change}
//                       overflow: {type:"reviewNotes", change:"resync"}
// Pure JavaScript, no dependencies, no build step.
'use strict';

const vscode = require('vscode');
const fs = require('fs');
const net = require('net');
const path = require('path');
const review = require('./review');
const images = require('./images');
const imageDiff = require('./image-diff');
let openImage;
let extensionUri = null;
const diagnosticsFeature = require('./diagnostics');
const markdown = require('./markdown-plugin');
const markdownPDF = require('./markdown-pdf');
const bridgeHash = require('./content-hash');
const codeContext = require('./code-context');
const reportVersion = require('./report-version');

const MAX_SELECTION = 64 * 1024; // bytes
const MAX_DOCUMENT = 5 * 1024 * 1024; // characters sent for definition/outline
const SELECTION_DEBOUNCE = 150;
const REQUEST_TIMEOUT = 10000;
const DIFF_SCHEME = 'loom-diff';
const MAX_DIFF_DOCS = 512;

// Proposed contents for Claude Code's openDiff (v1.22): a virtual scheme
// keeps the file on disk untouched and lets the diff be a preview tab.
const diffContent = new Map();
const pendingDiffPaths = new Set();
let diffSeq = 1;

const DIAGNOSTIC_SEVERITY = ['Error', 'Warning', 'Info', 'Hint'];

const LANGUAGES = [
  'go', 'c', 'cpp', 'python', 'javascript', 'javascriptreact', 'typescript', 'typescriptreact',
  'java', 'kotlin', 'rust', 'thrift', 'proto', 'proto3', 'shellscript', 'markdown',
];
const SELECTOR = LANGUAGES.map((language) => ({ language }))
  .concat([{ pattern: '**/*.{thrift,proto}' }]);

// Loom global shortcuts forwarded to the page as {type: "command", id}.
const COMMANDS = {
  'loom.switchContext': 'switchContext',
  'loom.newTerminal': 'newTerminal',
  'loom.toggleCode': 'toggleCode',
  'loom.focusTerminal': 'focusTerminal',
  'loom.nextAttention': 'nextAttention',
  'loom.previousContext': 'previousContext',
  'loom.reviewAgent': 'reviewAgent',
};

const SYMBOL_KINDS = {
  function: 'Function', method: 'Method', class: 'Class', struct: 'Struct',
  interface: 'Interface', enum: 'Enum', union: 'Struct', namespace: 'Namespace',
  type: 'TypeParameter', typedef: 'TypeParameter', constant: 'Constant',
  variable: 'Variable', field: 'Field', macro: 'Constant', module: 'Module',
  heading: 'String', declaration: 'Function', message: 'Struct', service: 'Interface',
  property: 'Property', trait: 'Interface', exception: 'Class', enum_member: 'EnumMember',
};

let socket = null;
let connecting = null;
let bufferParts = [];
let nextId = 1;
const pending = new Map();
let retryDelay = 500;
let retryTimer = null;
let stopped = false;
const appearanceWaits = new Map(); // editor_status id -> cancel, owned by this socket
function themeAppearance() {
  const kind = vscode.window.activeColorTheme.kind;
  const K = vscode.ColorThemeKind;
  if (kind === K.Dark || kind === K.HighContrast) return 'dark';
  if (kind === K.Light || kind === K.HighContrastLight) return 'light';
  throw new Error('VS Code 主题类型无效');
}
function cancelAppearanceWaits() {
  for (const cancel of [...appearanceWaits.values()]) cancel();
}
function waitForAppearance(mode, id) {
  if (mode !== 'dark' && mode !== 'light') return Promise.reject(new Error('配色必须是 dark/light'));
  if (themeAppearance() === mode) return Promise.resolve();
  return new Promise((resolve, reject) => {
    let subscription;
    const finish = (error) => {
      subscription?.dispose();
      appearanceWaits.delete(id);
      if (error) reject(error); else resolve();
    };
    appearanceWaits.set(id, () => finish(new Error('配色等待已取消')));
    subscription = vscode.window.onDidChangeActiveColorTheme(() => {
      if (themeAppearance() === mode) finish();
    });
    if (themeAppearance() === mode) finish();
  });
}
let selectionTimer = null;
let lastSelection = '';
let lastSelectionPath = '';
let output = null;
let reviewView = null;
const REVIEW_TIMEOUT = 70000; // loomd allows 60 s per review request

function log(msg) {
  if (output) output.appendLine(`[${new Date().toISOString()}] ${msg}`);
}

function connected() {
  return socket !== null;
}

function write(msg) {
  if (!socket) return false;
  try {
    socket.write(JSON.stringify(msg) + '\n');
    return true;
  } catch (err) {
    log(`write failed: ${err}`);
    return false;
  }
}

// One id per extension host: loomd lists it with the window, so a page that
// reconnects after a loomd restart finds its own iframe's host again among
// connections of the same workspace file (E-01).
const hostId = require('crypto').randomBytes(12).toString('hex');
function hello() {
  const wf = vscode.workspace.workspaceFile;
  return {
    type: 'hello',
    host: hostId,
    bridgeHash,
    workspaceFile: wf && wf.scheme !== 'untitled' ? wf.fsPath : '',
    folders: (vscode.workspace.workspaceFolders || []).map((f) => f.uri.fsPath),
  };
}

function connect() {
  const socketPath = process.env.LOOM_BRIDGE_SOCKET;
  if (stopped || !socketPath) return;
  const s = net.createConnection(socketPath);
  connecting = s;
  s.setEncoding('utf8');
  s.on('connect', () => {
    if (connecting === s) connecting = null;
    if (stopped) {
      s.destroy();
      return;
    }
    socket = s;
    bufferParts = [];
    retryDelay = 500;
    log(`connected to ${socketPath}`);
    write(hello());
    // BG61-02: a new connection is a new window to the page; say again which
    // files are still in conflict.
    for (const fsPath of conflicts.values()) write({ type: 'conflict', path: fsPath, on: true });
    lastSelection = '';
    lastSelectionPath = '';
    sendContext(vscode.window.activeTextEditor, true);
    reportSelection(vscode.window.activeTextEditor);
    if (reviewView) reviewView.onConnected();
  });
  s.on('data', (chunk) => {
    if (socket !== s) return;
    const str = typeof chunk === 'string' ? chunk : String(chunk);
    let start = 0;
    let i;
    while ((i = str.indexOf('\n', start)) >= 0) {
      const piece = str.slice(start, i);
      let line;
      if (bufferParts.length) {
        bufferParts.push(piece);
        line = bufferParts.join('');
        bufferParts = [];
      } else {
        line = piece;
      }
      start = i + 1;
      if (line.trim()) {
        onLine(line);
        if (socket !== s) return;
      }
    }
    if (start < str.length) bufferParts.push(start === 0 ? str : str.slice(start));
  });
  s.on('error', (err) => log(`socket error: ${err.message}`));
  s.on('close', () => {
    if (connecting === s) connecting = null;
    if (socket === s) {
      cancelAppearanceWaits();
      socket = null;
      bufferParts = [];
      log('disconnected');
    }
    for (const [, p] of pending) {
      clearTimeout(p.timer);
      p.cancelSub?.dispose?.();
      p.resolve(undefined, 'Argo：与 Argo 的连接已断开');
    }
    pending.clear();
    scheduleReconnect();
  });
}

function scheduleReconnect() {
  if (stopped || retryTimer) return;
  retryTimer = setTimeout(() => {
    retryTimer = null;
    connect();
  }, retryDelay);
  retryDelay = Math.min(retryDelay * 2, 10000);
}

function onLine(line) {
  let msg;
  try {
    msg = JSON.parse(line);
  } catch (err) {
    log(`bad message: ${line.slice(0, 200)}`);
    return;
  }
  if (!msg || typeof msg !== 'object') return;
  if (msg.type === 'editor_status' && msg.cancel === true) {
    appearanceWaits.get(msg.id)?.();
    return;
  }
  if (msg.type === undefined && msg.id !== undefined) {
    const p = pending.get(msg.id);
    if (p) {
      pending.delete(msg.id);
      clearTimeout(p.timer);
      p.cancelSub?.dispose?.();
      if (msg.error) {
        log(`request failed: ${msg.error}`);
        p.resolve(undefined, msg.error);
      } else {
        p.resolve(msg.result);
      }
    }
    return;
  }
  if (msg.type === 'pickedAgent') {
    if (reviewView) reviewView.onPicked(msg);
    return;
  }
  if (msg.type === 'agentTextResult') {
    if (reviewView) reviewView.onAgentTextResult(msg);
    return;
  }
  if (msg.type === 'review') {
    openReview(msg);
    return;
  }
  if (msg.type === 'reviewChanged') {
    if (reviewView && typeof msg.repo === 'string') reviewView.onRepoChanged(msg.repo);
    return;
  }
  if (msg.type === 'reviewNotes') {
    if (reviewView) reviewView.onNotesChanged(msg.repo, msg.change);
    return;
  }
  handle(msg);
}

// request sends an index request and resolves to its result, or to
// undefined when loomd is unreachable, fails, times out or is cancelled.
function request(msg, token, strict = false) {
  return new Promise((resolve, reject) => {
    const answer = (result, error) => error && strict ? reject(new Error(error)) : resolve(result);
    if (!connected()) {
      answer(undefined, 'Argo 没有回应或连接已断开');
      return;
    }
    const id = nextId++;
    let cancelSub = null;
    const cleanup = () => {
      clearTimeout(timer);
      if (cancelSub) { cancelSub.dispose?.(); cancelSub = null; }
    };
    const timer = setTimeout(() => {
      pending.delete(id);
      cleanup();
      answer(undefined, 'Argo 没有回应或连接已断开');
    }, REQUEST_TIMEOUT);
    const entry = { resolve: answer, timer, cancelSub: null };
    pending.set(id, entry);
    if (token) {
      cancelSub = token.onCancellationRequested(() => {
        if (pending.delete(id)) {
          cleanup();
          answer(undefined, 'Argo 没有回应或连接已断开');
        }
      });
      entry.cancelSub = cancelSub;
    }
    if (!write(Object.assign({ id }, msg))) {
      pending.delete(id);
      cleanup();
      answer(undefined, 'Argo 没有回应或连接已断开');
    }
  });
}

// reviewCall sends one /api/review/* request through loomd; it rejects
// with loomd's error text so callers can show it as is (api.md v1.11).
function reviewCall(method, p, body) {
  return new Promise((resolve, reject) => {
    if (!connected()) {
      reject(new Error('未连接到 Argo'));
      return;
    }
    const id = nextId++;
    const timer = setTimeout(() => {
      pending.delete(id);
      reject(new Error('Argo 没有响应'));
    }, REVIEW_TIMEOUT);
    pending.set(id, {
      timer,
      resolve: (result, error) => (error === undefined ? resolve(result === undefined ? null : result) : reject(new Error(error))),
    });
    const msg = { id, type: 'review', method, path: p };
    if (body !== undefined) msg.body = body;
    if (!write(msg)) {
      pending.delete(id);
      clearTimeout(timer);
      reject(new Error('未连接到 Argo'));
    }
  });
}

// uriFor turns a dev-machine path into a URI of this window's file system
// (vscode-remote in openvscode-server, file otherwise).
function uriFor(p) {
  const base = (vscode.workspace.workspaceFolders || [])[0];
  const template = base ? base.uri : vscode.workspace.workspaceFile;
  if (template && template.scheme !== 'file' && template.scheme !== 'untitled') {
    return template.with({ path: p, query: '', fragment: '' });
  }
  return vscode.Uri.file(p);
}

// FT85-01 / FT133-01: what a previewed document's path links need besides
// the file system, per document path: the run that wrote it (loomd's
// GET /api/files/writer) and, when the document names its base commit, how
// each linked file compares with its copy there (report-version.js). The
// markdown-it render is synchronous, so it reads these caches. Loom's own
// preview opens wait for both (openFile); a render that had to go without
// them refreshes the preview once they land. Answers are asked again after a
// while (an Agent may write the file later, a checkout's HEAD moves).
const writers = new Map(); // document path → {w: {run, cwd} | null, at}
const writerLookups = new Map();
const drifts = new Map(); // document path → {named, files: Map(abs → checkFiles entry), at}
const driftChecks = new Map();
const driftPending = new Set();
const answered = new Map(); // document path → stamp of its latest changed answer
const rendered = new Map(); // document path → the stamp its last render used
const wantRefresh = new Set(); // documents rendered before an answer was there
const MAX_DOC_CACHE = 512;
let stamps = 0;
const PREVIEW_WAIT = 300; // ms an opening preview waits for the answers
const WRITER_TTL = { found: 5 * 60000, none: 30000 };
const DRIFT_TTL = 30000;

function lruSet(map, key, value, max = MAX_DOC_CACHE) {
  if (map.has(key)) map.delete(key);
  map.set(key, value);
  while (map.size > max) map.delete(map.keys().next().value);
}

function lruTouch(map, key) {
  if (!map.has(key)) return undefined;
  const v = map.get(key);
  map.delete(key);
  map.set(key, v);
  return v;
}

function addWantRefresh(docPath) {
  if (wantRefresh.has(docPath)) wantRefresh.delete(docPath);
  wantRefresh.add(docPath);
  while (wantRefresh.size > MAX_DOC_CACHE) wantRefresh.delete(wantRefresh.values().next().value);
}

function evictDocCaches(docPath) {
  if (!docPath) return;
  const rt = symbolRetryTimers.get(docPath);
  if (rt) { clearTimeout(rt); symbolRetryTimers.delete(docPath); }
  writers.delete(docPath);
  drifts.delete(docPath);
  symbolSets.delete(docPath);
  answered.delete(docPath);
  rendered.delete(docPath);
  wantRefresh.delete(docPath);
}

function landed(docPath, changed) {
  if (!changed) return;
  lruSet(answered, docPath, ++stamps);
  if (wantRefresh.delete(docPath)) refreshPreview(docPath, 3);
}

function ensureWriter(docPath) {
  const hit = lruTouch(writers, docPath);
  if (hit && Date.now() - hit.at <= WRITER_TTL[hit.w ? 'found' : 'none']) return Promise.resolve(hit.w);
  return lookupWriter(docPath);
}

function lookupWriter(docPath) {
  if (writerLookups.has(docPath)) return writerLookups.get(docPath);
  const lookup = reviewCall('GET', '/api/files/writer?path=' + encodeURIComponent(docPath)).then(
    (v) => (v && typeof v.cwd === 'string' && v.cwd.startsWith('/') ? { run: String(v.run || ''), cwd: v.cwd } : null),
    (err) => (/没有 Agent 写过这个文件/.test(err.message) ? null : undefined)) // undefined: unknown, not cached
    .then((w) => {
      writerLookups.delete(docPath);
      const old = writers.get(docPath);
      if (w === undefined) return w;
      lruSet(writers, docPath, { w, at: Date.now() });
      landed(docPath, JSON.stringify(w) !== JSON.stringify(old ? old.w : null));
      return w;
    });
  writerLookups.set(docPath, lookup);
  return lookup;
}

async function documentText(docPath) {
  const open = vscode.workspace.textDocuments.find((d) => isFileLike(d.uri) && d.uri.fsPath === docPath);
  return open ? open.getText() : fs.promises.readFile(docPath, 'utf8');
}

// checkDrift compares every file the document's code spans link to with a
// line number (resolved as the render resolves them) with the version the
// report read it at: the one it names, else inferred from its mtime.
function checkDrift(docPath, shared) {
  if (driftChecks.has(docPath)) return driftChecks.get(docPath);
  const check = (async () => {
    const getText = shared && shared.getText ? shared.getText : () => documentText(docPath);
    const linkCache = (shared && shared.linkCache) || {};
    const [text, stat] = await Promise.all([getText(), fs.promises.stat(docPath)]);
    const versions = reportVersion.reportVersions(text);
    const env = { currentDocument: { fsPath: docPath } };
    const files = new Set();
    const seenSpans = new Set();
    for (const m of text.matchAll(/`+([^`\n]+?)`+/g)) {
      const span = m[1].trim();
      if (!span || seenSpans.has(span)) continue;
      seenSpans.add(span);
      if (!/:\d/.test(span)) continue;
      const link = markdown.fileLink(span, env, markdownLinks, linkCache);
      if (link && link.line) files.add(link.path);
    }
    const checked = files.size ? await reportVersion.checkFiles({ versions, before: stat.mtimeMs }, [...files]) : new Map();
    return { named: versions.length > 0, files: checked, at: Date.now() };
  })().then((d) => {
    const key = (x) => x && JSON.stringify([x.named, [...x.files]]);
    const old = drifts.get(docPath);
    lruSet(drifts, docPath, d);
    landed(docPath, key(d) !== key(old));
    return d;
  }, (err) => { log(`report version ${docPath}: ${err.message || err}`); return undefined; })
    .finally(() => driftChecks.delete(docPath));
  driftChecks.set(docPath, check);
  return check;
}

// checkSymbols looks up, once per document, the code spans that name a
// symbol (FT161-02) in the window's index: the bare name's fuzzy answer,
// narrowed to exact definitions (markdown.symbolMatches). Spans that are
// files stay path links and are not asked. A lookup that fails is left out
// (plain text) and the document is checked once more a little later.
const symbolChecks = new Map();
const symbolPending = new Set();
const symbolSets = new Map(); // document path → {hits: Map(span → matches), at}
const symbolRetryTimers = new Map();
const SYMBOL_TTL = 60000;
const MAX_DOC_SYMBOLS = 200; // distinct spans asked per document
const SYMBOL_ASKS = 4; // concurrent index requests
const SYMBOL_RETRY = 5000;
function checkSymbols(docPath, retry = true, shared) {
  if (symbolChecks.has(docPath)) return symbolChecks.get(docPath);
  const prevRetry = symbolRetryTimers.get(docPath);
  if (prevRetry) { clearTimeout(prevRetry); symbolRetryTimers.delete(docPath); }
  const check = (async () => {
    if (!connected()) throw new Error('未连接到 Argo');
    const getText = shared && shared.getText ? shared.getText : () => documentText(docPath);
    const linkCache = (shared && shared.linkCache) || {};
    const env = { currentDocument: { fsPath: docPath } };
    const spans = new Map();
    for (const m of (await getText()).matchAll(/`+([^`\n]+?)`+/g)) {
      const sym = markdown.codeSymbol(m[1].trim());
      if (sym && !spans.has(sym.key) && spans.size < MAX_DOC_SYMBOLS && !markdown.fileLink(sym.key, env, markdownLinks, linkCache)) spans.set(sym.key, sym);
    }
    const hits = new Map();
    const list = [...spans.values()];
    if (!list.length) return { hits, at: Date.now() };
    let failed = 0, error = '';
    const uniqueNames = [...new Set(list.map((s) => s.name))];
    let usedBatch = false;
    try {
      const batch = await request({ type: 'symbolsBatch', names: uniqueNames }, undefined, true);
      if (batch && typeof batch === 'object' && !Array.isArray(batch)) {
        usedBatch = true;
        for (const sym of list) {
          const res = batch[sym.name];
          hits.set(sym.key, markdown.symbolMatches(sym, Array.isArray(res) ? res : []));
        }
      }
    } catch {
      // Older loomd without symbolsBatch: fall back to per-symbol requests.
    }
    if (!usedBatch) {
      const queue = [...list];
      await Promise.all(Array.from({ length: Math.min(SYMBOL_ASKS, queue.length) }, async () => {
        for (let sym; (sym = queue.shift());) {
          try {
            const res = await request({ type: 'symbols', q: sym.name }, undefined, true);
            hits.set(sym.key, markdown.symbolMatches(sym, Array.isArray(res) ? res : []));
          } catch (err) { failed++; error = err.message || String(err); }
        }
      }));
    }
    if (failed) {
      log(`symbols ${docPath}: ${failed} of ${spans.size} lookups failed: ${error}`);
      if (retry && !stopped) {
        const t = setTimeout(() => {
          symbolRetryTimers.delete(docPath);
          if (!stopped) { addWantRefresh(docPath); checkSymbols(docPath, false); }
        }, SYMBOL_RETRY);
        symbolRetryTimers.set(docPath, t);
      }
    }
    return { hits, at: Date.now() };
  })().then((d) => {
    const key = (x) => x && JSON.stringify([...x.hits].map(([k, v]) => [k, v.map((m) => `${m.path}:${m.line}`)]));
    const old = symbolSets.get(docPath);
    lruSet(symbolSets, docPath, d);
    landed(docPath, key(d) !== key(old));
    return d;
  }, (err) => { log(`symbols ${docPath}: ${err.message || err}`); return undefined; })
    .finally(() => symbolChecks.delete(docPath));
  symbolChecks.set(docPath, check);
  return check;
}

// prepareLinks is everything a document's first render needs, bounded.
function prepareLinks(docPath) {
  const fresh = (hit, ttl) => hit && Date.now() - hit.at <= ttl;
  const w = writers.get(docPath);
  const wFresh = fresh(w, WRITER_TTL[w && w.w ? 'found' : 'none']);
  const dFresh = fresh(drifts.get(docPath), DRIFT_TTL);
  const sFresh = fresh(symbolSets.get(docPath), SYMBOL_TTL);
  if (wFresh && dFresh && sFresh) return Promise.resolve();
  let textPromise = null;
  const shared = {
    getText: () => (textPromise || (textPromise = documentText(docPath))),
    linkCache: {},
  };
  const needDrift = !dFresh && !driftChecks.has(docPath) && !driftPending.has(docPath);
  const needSymbols = !sFresh && !symbolChecks.has(docPath) && !symbolPending.has(docPath);
  if (needDrift) driftPending.add(docPath);
  if (needSymbols) symbolPending.add(docPath);
  const ready = ensureWriter(docPath).then(() => {
    if (needDrift) driftPending.delete(docPath);
    if (needSymbols) symbolPending.delete(docPath);
    return Promise.all([
      dFresh ? undefined : checkDrift(docPath, shared),
      sFresh ? undefined : checkSymbols(docPath, true, shared),
    ]);
  }).finally(() => {
    if (needDrift) driftPending.delete(docPath);
    if (needSymbols) symbolPending.delete(docPath);
  });
  return Promise.race([ready, new Promise((r) => setTimeout(r, PREVIEW_WAIT))]);
}

// refreshPreview re-renders until a render used the latest answers (one
// that lands meanwhile included): the preview drops a forced refresh while
// one of its own throttled updates is pending, and that update skips an
// unchanged document.
function refreshPreview(docPath, tries) {
  vscode.commands.executeCommand('markdown.preview.refresh');
  if (tries > 1) setTimeout(() => { if (rendered.get(docPath) !== answered.get(docPath)) refreshPreview(docPath, tries - 1); }, 500);
}

const markdownLinks = {
  roots: () => (vscode.workspace.workspaceFolders || []).filter((f) => isFileLike(f.uri)).map((f) => f.uri.fsPath),
  writer(docPath) {
    const hit = lruTouch(writers, docPath);
    if (!hit || Date.now() - hit.at > WRITER_TTL[hit.w ? 'found' : 'none']) {
      addWantRefresh(docPath);
      lookupWriter(docPath);
    }
    lruSet(rendered, docPath, answered.get(docPath));
    return hit ? hit.w : undefined;
  },
  // drift: {named, d} for a linked file: named, the document names its
  // line-number version; d, the checkFiles entry (undefined outside any
  // checkout). undefined while not known yet.
  drift(docPath, abs) {
    const hit = lruTouch(drifts, docPath);
    if (!hit || Date.now() - hit.at > DRIFT_TTL) {
      addWantRefresh(docPath);
      if (!driftChecks.has(docPath) && !driftPending.has(docPath)) {
        driftPending.add(docPath);
        ensureWriter(docPath).then(() => { driftPending.delete(docPath); return checkDrift(docPath); })
          .finally(() => driftPending.delete(docPath));
      }
    }
    lruSet(rendered, docPath, answered.get(docPath));
    return hit ? { named: hit.named, d: hit.files.get(abs) } : undefined;
  },
  // symbols: the definitions a symbol span links to; undefined while not
  // known yet (FT161-02).
  symbols(docPath, sym) {
    const hit = lruTouch(symbolSets, docPath);
    if (!hit || Date.now() - hit.at > SYMBOL_TTL) {
      addWantRefresh(docPath);
      if (!symbolChecks.has(docPath) && !symbolPending.has(docPath)) {
        symbolPending.add(docPath);
        ensureWriter(docPath).then(() => { symbolPending.delete(docPath); return checkSymbols(docPath); })
          .finally(() => symbolPending.delete(docPath));
      }
    }
    lruSet(rendered, docPath, answered.get(docPath));
    return hit ? hit.hits.get(sym.key) : undefined;
  },
};

// FT133-01: 「按报告的版本只读打开」 shows git show <commit>:<path> as a
// read-only document (REV_SCHEME, like the diff snapshots) at the link's line.
const REV_SCHEME = 'loom-rev';
async function openReportVersion(ctx) {
  try {
    const abs = ctx && ctx.loomPath;
    const versions = (Array.isArray(ctx && ctx.loomVersions) ? ctx.loomVersions : []).filter((v) => v && /^[0-9a-f]{40}$/.test(v.commit));
    const repo = typeof abs === 'string' && versions.length ? reportVersion.repoOf(abs) : null;
    if (!repo) throw new Error('这个文件不在 Git 检出里');
    // Several named versions (a report on two branches): the user picks.
    const v = versions.length === 1 ? versions[0] : (await vscode.window.showQuickPick(versions.map((x) => ({ label: `${x.commit.slice(0, 8)} ${x.label}`, v: x })), { placeHolder: '报告里有几个版本，选一个' }) || {}).v;
    if (!v) return;
    const commit = (await reportVersion.git(repo.root, ['rev-parse', '--verify', '--quiet', v.commit + '^{commit}']).catch(() => '')).trim();
    if (!commit) throw new Error(`这个仓库里没有提交 ${v.commit.slice(0, 8)}`);
    const uri = vscode.Uri.from({ scheme: REV_SCHEME, path: `/${commit.slice(0, 8)}/${repo.rel}`, query: JSON.stringify({ root: repo.root, commit, rel: repo.rel }) });
    const doc = await vscode.workspace.openTextDocument(uri);
    const line = Math.max(1, Number(ctx.loomLine) || 1);
    const pos = position(line, 1);
    await vscode.window.showTextDocument(doc, { preview: true, selection: new vscode.Range(pos, pos) });
  } catch (err) {
    vscode.window.showErrorMessage(`按报告的版本打开失败：${err.message || err}`);
  }
}

const revContent = {
  provideTextDocumentContent(uri) {
    const { root, commit, rel } = JSON.parse(uri.query);
    return reportVersion.git(root, ['show', `${commit}:${rel}`]);
  },
};

function isFileLike(uri) {
  return uri && (uri.scheme === 'file' || uri.scheme === 'vscode-remote');
}
// E-09: a file changed on disk (an Agent, a command) while its editor has
// unsaved changes. VS Code's own answer is a save error with 「覆盖」, and
// one click there throws the other change away; say what happened, offer
// the comparison, and tell loomd so the Argo editor bar shows it.
const conflicts = new Map(); // uri string -> fsPath, files in conflict
// BG61-01: what this window itself wrote, by content hash (the last two per
// file). A disk copy with one of these hashes is our own save, however soon
// after it the change is reported; anything else is someone else's write.
// BG95-01: hashes are of the bytes the editor writes (its encoding, BOM and
// all), and a change reported while a save runs waits for the save to end
// (format on save edits the text after onWillSave; the user may type on).
// BG115-01: when the buffer moved on during the save, what went to disk is
// one of the texts the buffer held while it ran; those are ours, never
// whatever the disk holds by then (an Agent may have written since).
const ownWrites = new Map(); // uri -> hashes of the last two saves
const saving = new Map(); // uri -> { gate, open, texts } while a save runs
const SAVE_TEXTS = 16; // buffer states kept per save
const SAVE_WAIT = 3000; // a failed save never reports onDidSave
const hashOf = (bytes) => require('crypto').createHash('sha1').update(bytes).digest('hex');
const bytesOf = async (doc, text = doc.getText()) => Buffer.from(await vscode.workspace.encode(text, { uri: doc.uri, encoding: doc.encoding }));
function saveStarted(doc) {
  const key = doc.uri.toString();
  saving.get(key)?.open();
  let release;
  const s = { gate: new Promise((r) => { release = r; }), texts: [doc.getText()] };
  s.open = () => { clearTimeout(timer); if (saving.get(key) === s) saving.delete(key); release(); };
  const timer = setTimeout(s.open, SAVE_WAIT);
  saving.set(key, s);
  return s;
}
async function saveDone(doc) {
  const key = doc.uri.toString();
  const s = saving.get(key) || saveStarted(doc);
  try {
    const texts = [...new Set(doc.isDirty ? s.texts : [doc.getText()])];
    const hashes = [...new Set(await Promise.all(texts.map(async (t) => hashOf(await bytesOf(doc, t)))))];
    ownWrites.set(key, [hashes, (ownWrites.get(key) || [])[0] || []]);
  } catch (e) { log(`saved bytes of ${doc.uri.fsPath}: ${e.message}`); }
  s.open();
}
const diskChecking = new Map(); // uri string -> boolean (rerun requested while in flight)
function findDirtyDoc(uri) {
  if (!isFileLike(uri)) return null;
  const docs = vscode.workspace.textDocuments;
  if (!docs || !docs.length) return null;
  const scheme = uri.scheme, fsPath = uri.fsPath;
  let key = null;
  for (let i = 0; i < docs.length; i++) {
    const d = docs[i];
    if (!d.isDirty || d.uri.scheme !== scheme || d.uri.fsPath !== fsPath) continue;
    if (key === null) key = uri.toString();
    if (d.uri.toString() === key) return { doc: d, key };
  }
  return null;
}
function diskChanged(uri) {
  const hit = findDirtyDoc(uri);
  if (!hit) return;
  const { doc, key } = hit;
  if (conflicts.has(key)) return;
  if (diskChecking.has(key)) {
    diskChecking.set(key, true);
    return;
  }
  diskChecking.set(key, false);
  checkDiskConflict(uri, doc, key);
}
async function checkDiskConflict(uri, doc, key) {
  let showConflictDoc = null;
  try {
    while (true) {
      diskChecking.set(key, false);
      if (!doc.isDirty || conflicts.has(key)) break;
      while (saving.has(key)) await saving.get(key).gate;
      if (!doc.isDirty || conflicts.has(key)) break;
      let disk, mine;
      let ok = true;
      try { disk = hashOf(Buffer.from(await vscode.workspace.fs.readFile(doc.uri))); } catch { ok = false; }
      if (ok) {
        try { mine = hashOf(await bytesOf(doc)); } catch (e) { log(`conflict check of ${doc.uri.fsPath}: ${e.message}`); ok = false; }
      }
      if (ok && disk !== mine && doc.isDirty && !conflicts.has(key) && !(ownWrites.get(key) || []).flat().includes(disk)) {
        conflicts.set(key, doc.uri.fsPath);
        write({ type: 'conflict', path: doc.uri.fsPath, on: true });
        showConflictDoc = doc;
        break;
      }
      if (!diskChecking.get(key)) break;
      const next = findDirtyDoc(uri);
      if (!next) break;
      doc = next.doc;
    }
  } finally {
    diskChecking.delete(key);
  }
  if (showConflictDoc) {
    const name = path.basename(showConflictDoc.uri.fsPath);
    const pick = await vscode.window.showWarningMessage(
      `${name} 在磁盘上被 Agent 或其它程序改过，而你这里有未保存的改动。保存时选「覆盖」会丢掉磁盘上的那份改动；先对比再决定。`, '对比');
    if (pick === '对比') compareWithDisk(showConflictDoc.uri);
  }
}
function conflictResolved(doc) {
  if (!conflicts.size) return;
  const key = doc.uri.toString();
  if (!conflicts.delete(key)) return;
  write({ type: 'conflict', path: doc.uri.fsPath, on: false });
}
async function compareWithDisk(uri) {
  await vscode.window.showTextDocument(uri, { preview: false });
  await vscode.commands.executeCommand('workbench.files.action.compareWithSaved', uri);
  return { ok: true };
}

// File editors that are still dirty: what an Agent would read stale.
function unsavedFiles() {
  return (vscode.workspace.textDocuments || []).filter((d) => d.isDirty && isFileLike(d.uri)).length;
}

// O(1) UTF-16 lower bound: every UTF-16 code unit encodes to at least 1 byte
// in UTF-8, so a span above MAX_SELECTION code units always exceeds MAX_SELECTION
// bytes without allocating doc.getText(sel).
function selectionTooLarge(doc, sel) {
  return typeof doc.offsetAt === 'function' && doc.offsetAt(sel.end) - doc.offsetAt(sel.start) > MAX_SELECTION;
}

// reference describes a selection: 1-based lines; a selection that ends at
// column 0 of a later line does not include that line.
function reference(editor, sel) {
  const doc = editor.document;
  let endLine = sel.end.line;
  if (sel.end.character === 0 && endLine > sel.start.line) endLine--;
  return {
    path: doc.uri.fsPath,
    startLine: sel.start.line + 1,
    endLine: endLine + 1,
    startCharacter: sel.start.character,
    endCharacter: sel.end.character,
    selectionEndLine: sel.end.line + 1, // raw end for the IDE protocol
    text: doc.getText(sel),
    language: doc.languageId,
    version: doc.version,
    dirty: !!doc.isDirty,
    hasSelection: !sel.isEmpty,
  };
}

async function sendToAgent(uri, uris) {
  flushContext();
  if (!connected()) {
    vscode.window.showWarningMessage('Argo：未连接到 Argo');
    return;
  }
  const editor = vscode.window.activeTextEditor;
  const fromExplorer = uri instanceof vscode.Uri &&
    (!editor || editor.document.uri.toString() !== uri.toString());
  if (fromExplorer) {
    const list = Array.isArray(uris) && uris.length ? uris : [uri];
    for (const u of list) write({ type: 'send', path: u.fsPath });
    return;
  }
  if (!editor) {
    vscode.window.showInformationMessage('Argo：没有打开的文件');
    return;
  }
  const doc = editor.document;
  if (editor.selection.isEmpty) {
    write({ type: 'send', ...codeContext.describe(editor) });
    return;
  }
  if (selectionTooLarge(doc, editor.selection)) {
    vscode.window.showWarningMessage('Argo：选区超过 64 KiB，未发送');
    return;
  }
  const ref = reference(editor, editor.selection);
  if (Buffer.byteLength(ref.text, 'utf8') > MAX_SELECTION) {
    vscode.window.showWarningMessage('Argo：选区超过 64 KiB，未发送');
    return;
  }
  write(Object.assign({ type: 'send' }, ref));
}

function reportSelection(editor) {
  if (!connected()) return;
  if (!editor || !isFileLike(editor.document.uri)) {
    if (lastSelectionPath) write({ type: 'selection_clear', path: lastSelectionPath, line: 1, column: 0 });
    lastSelection = ''; lastSelectionPath = '';
    return;
  }
  const doc = editor.document;
  const sel = editor.selection;
  if (sel.isEmpty) {
    // Claude Code keeps the last selection until it hears otherwise (v1.22).
    lastSelection = '';
    if (!lastSelectionPath) return;
    lastSelectionPath = '';
    const line = sel.active ? sel.active.line + 1 : 1;
    const column = sel.active ? sel.active.character : 0;
    write({ type: 'selection_clear', path: doc.uri.fsPath, line, column });
    return;
  }
  const docPath = doc.uri.fsPath;
  const key = `${docPath}:${doc.version}:${sel.start.line}:${sel.start.character}:${sel.end.line}:${sel.end.character}`;
  if (key === lastSelection) return;
  const clearOversized = () => {
    if (lastSelectionPath) {
      const sameFile = lastSelectionPath === docPath;
      const line = sameFile && sel.active ? sel.active.line + 1 : 1;
      const column = sameFile && sel.active ? sel.active.character : 0;
      write({ type: 'selection_clear', path: lastSelectionPath, line, column });
    }
    lastSelectionPath = '';
    lastSelection = key;
  };
  if (selectionTooLarge(doc, sel)) {
    clearOversized();
    return;
  }
  const ref = reference(editor, sel);
  if (!ref.text || Buffer.byteLength(ref.text, 'utf8') > MAX_SELECTION) {
    clearOversized();
    return;
  }
  lastSelection = key;
  lastSelectionPath = docPath;
  flushContext();
  write(Object.assign({ type: 'selection' }, ref));
}

// E-06: the editor's context goes out CONTEXT_DEBOUNCE after the last change
// (trailing), and only when it changed: typing or holding an arrow key no
// longer sends one message per event through loomd to the page.
const CONTEXT_DEBOUNCE = 150;
let contextTimer = null, contextEditor = null, lastContext = null;
function reportContext(editor) {
  contextEditor = editor;
  clearTimeout(contextTimer);
  contextTimer = setTimeout(() => { contextTimer = null; sendContext(contextEditor); }, CONTEXT_DEBOUNCE);
}
// A command, send or selection the user just triggered must not overtake
// the context it was made in: send a pending context first (same socket,
// so the page sees them in this order).
function flushContext() {
  if (!contextTimer) return;
  clearTimeout(contextTimer); contextTimer = null;
  sendContext(contextEditor);
}
function sendContext(editor, force = false) {
  if (!connected()) return;
  const ref = codeContext.describe(editor);
  const key = JSON.stringify(ref || {});
  if (!force && key === lastContext) return;
  lastContext = key;
  write({ type: 'code_context', ...(ref || {}) });
}

function position(line, column) {
  const l = Math.max(1, Number(line) || 1) - 1;
  const c = Math.max(1, Number(column) || 1) - 1;
  return new vscode.Position(l, c);
}

// Preview opens come from 「跟随」 (an Agent changed a file, docs/api.md
// v1.5): they never take the focus, and while the user typed or clicked in
// an editor within FOLLOW_QUIET_MS they do not switch editors at all
// (v1.15 OR-14: Orca's diff stole the focus every 300 ms).
const FOLLOW_QUIET_MS = 2000;
let lastUserInput = 0;

async function openFile(msg) {
  if (msg.preview && Date.now() - lastUserInput < FOLLOW_QUIET_MS) {
    return { ok: true, skipped: 'user-input', path: msg.path };
  }
  const uri = uriFor(msg.path);
  // The first preview render already knows the writer's checkout (FT85-01).
  if (msg.markdown) await prepareLinks(msg.path);
  if (await images.openArtifact(vscode, uri, msg)) return { ok: true, path: msg.path };
  const doc = await vscode.workspace.openTextDocument(uri);
  // Previews come from 「跟随」 (api.md v1.10/v1.22): they never take the
  // keyboard from the terminal the user is typing in.
  const options = { preview: !!msg.preview, preserveFocus: !!msg.preserveFocus || !!msg.preview };
  if (msg.line) {
    const pos = position(msg.line, msg.column);
    options.selection = new vscode.Range(pos, pos);
  }
  const editor = await vscode.window.showTextDocument(doc, options);
  if (msg.line) {
    editor.revealRange(options.selection, vscode.TextEditorRevealType.InCenterIfOutsideViewport);
  }
  return { ok: true, path: msg.path, line: editor.selection.active.line + 1, column: editor.selection.active.character + 1 };
}

function collectDiffTabPaths(tabs, out) {
  for (const tab of tabs || []) {
    const input = tab?.input;
    if (!input) continue;
    for (const uri of [input.uri, input.original, input.modified]) {
      if (uri?.scheme === DIFF_SCHEME && typeof uri.path === 'string') out.add(uri.path);
    }
    if (Array.isArray(input.textDiffs)) {
      for (const diff of input.textDiffs) {
        for (const uri of [diff?.original, diff?.modified]) {
          if (uri?.scheme === DIFF_SCHEME && typeof uri.path === 'string') out.add(uri.path);
        }
      }
    }
  }
}

function openDiffTabPaths() {
  const open = new Set();
  for (const group of vscode.window?.tabGroups?.all || []) {
    collectDiffTabPaths(group?.tabs, open);
  }
  return open;
}

function openDiffPaths() {
  const open = openDiffTabPaths();
  for (const doc of vscode.workspace?.textDocuments || []) {
    if (!doc.isClosed && doc.uri?.scheme === DIFF_SCHEME && typeof doc.uri.path === 'string') {
      open.add(doc.uri.path);
    }
  }
  for (const p of pendingDiffPaths) open.add(p);
  return open;
}

function pruneDiffContent(keepPaths) {
  if (diffContent.size <= MAX_DIFF_DOCS) return;
  const open = openDiffPaths();
  if (keepPaths) {
    for (const p of keepPaths) open.add(p);
  }
  for (const key of diffContent.keys()) {
    if (diffContent.size <= MAX_DIFF_DOCS) break;
    if (!open.has(key)) diffContent.delete(key);
  }
}

// showDiff renders loomd's before/after snapshots without writing anything:
// the file on disk changes as soon as Claude applies the edit, so neither
// side may read it. It is a preview tab by default and never steals focus.
async function showDiff(msg) {
  const doc = (text) => {
    const key = `/${diffSeq++}/${path.basename(msg.path)}`;
    const uri = vscode.Uri.from({ scheme: DIFF_SCHEME, path: key });
    diffContent.set(uri.path, String(text == null ? '' : text));
    return uri;
  };
  const left = doc(msg.oldContent);
  const right = doc(msg.content);
  pendingDiffPaths.add(left.path);
  pendingDiffPaths.add(right.path);
  pruneDiffContent();
  try {
    await vscode.commands.executeCommand(
      'vscode.diff', left, right, msg.title || 'Argo diff',
      { preview: msg.preview !== false, preserveFocus: msg.preserveFocus !== false });
    return { ok: true, path: msg.path };
  } catch (err) {
    pendingDiffPaths.delete(left.path);
    pendingDiffPaths.delete(right.path);
    const open = openDiffPaths();
    if (!open.has(left.path)) diffContent.delete(left.path);
    if (!open.has(right.path)) diffContent.delete(right.path);
    throw err;
  } finally {
    pendingDiffPaths.delete(left.path);
    pendingDiffPaths.delete(right.path);
  }
}

function diagnosticView(d) {
  const code = d.code && typeof d.code === 'object' ? d.code.value : d.code;
  return {
    message: d.message,
    severity: DIAGNOSTIC_SEVERITY[d.severity] || 'Error',
    range: {
      start: { line: d.range.start.line, character: d.range.start.character },
      end: { line: d.range.end.line, character: d.range.end.character },
    },
    source: d.source,
    code: code === undefined || code === null ? undefined : String(code),
  };
}

// diagnostics returns VS Code's diagnostics as the IDE protocol's
// [{uri, diagnostics}] array; with a path, only that file. Claude Code
// expects file:// URIs here.
function diagnostics(msg) {
  const fileUri = (p) => vscode.Uri.file(p).toString();
  if (msg.path) {
    const list = vscode.languages.getDiagnostics(uriFor(msg.path));
    return [{ uri: fileUri(msg.path), diagnostics: list.map(diagnosticView) }];
  }
  const byPath = new Map();
  for (const [uri, list] of vscode.languages.getDiagnostics()) {
    if (!isFileLike(uri) || !list.length) continue;
    const p = uri.fsPath;
    if (!byPath.has(p)) byPath.set(p, []);
    for (const d of list) byPath.get(p).push(diagnosticView(d));
  }
  return [...byPath].map(([p, diagnostics]) => ({ uri: fileUri(p), diagnostics }));
}

async function closeTab(msg) {
  const name = msg.title || '';
  let closed = 0;
  for (const group of vscode.window.tabGroups.all) {
    for (const tab of group.tabs) {
      const label = tab.label || '';
      if (name && (label === name || label.includes(name))) {
        await vscode.window.tabGroups.close(tab);
        closed++;
      }
    }
  }
  return { closed };
}

async function gitAPI() {
  const ext = vscode.extensions.getExtension('vscode.git');
  if (!ext) throw new Error('内置 git 扩展不可用');
  const exports = ext.isActive ? ext.exports : await ext.activate();
  if (!exports || !exports.enabled) throw new Error('内置 git 扩展未启用');
  return exports.getAPI(1);
}

async function openReview(msg) {
  try {
    if (!reviewView) throw new Error('审阅视图未就绪');
    const result = await reviewView.openFromPage(msg);
    if (msg.id !== undefined) write({ id: msg.id, result });
  } catch (err) {
    const error = String((err && err.message) || err);
    log(`review: ${error}`);
    if (msg.id !== undefined) write({ id: msg.id, error });
  }
}

function canonicalDir(p) {
  return typeof review.resolveCanonicalDir === 'function' ? review.resolveCanonicalDir(p) : p;
}

function relUnder(root, file) {
  const rel = path.relative(root, file);
  if (!rel || rel === '..' || rel.startsWith('..' + path.sep) || path.isAbsolute(rel)) return null;
  return rel;
}

async function diffFile(msg) {
  const uri = uriFor(msg.path);
  const git = await gitAPI();
  // GitFileSystemProvider matches git: URIs via string prefix against
  // r.rootUri.fsPath. When loomd sends a canonical realpath for a repo VS Code
  // opened through a symlink, rebase the git: URI target onto r.rootUri.fsPath.
  const canonFile = typeof review.canonicalFile === 'function' ? review.canonicalFile(msg.path) : msg.path;
  let matched = null;
  for (const r of git.repositories || []) {
    const root = r && r.rootUri && r.rootUri.fsPath;
    if (!root) continue;
    const canonRoot = canonicalDir(root);
    const rel = relUnder(canonRoot, canonFile);
    if (rel === null) continue;
    const direct = relUnder(root, msg.path) !== null;
    if (!matched || canonRoot.length > matched.canonRoot.length
      || (canonRoot.length === matched.canonRoot.length && direct && !matched.direct)) {
      matched = { root, canonRoot, rel, direct };
    }
  }
  const gitTarget = matched && !matched.direct ? uriFor(path.join(matched.root, matched.rel)) : uri;
  const head = git.toGitUri(gitTarget, 'HEAD');
  const title = `${path.basename(msg.path)} (HEAD ↔ 工作区)`;
  // An image has no text to compare: the three-mode image tab replaces the
  // native binary diff. Other binaries keep the ordinary diff.
  if (imageDiff.isImagePath(msg.path)) {
    await imageDiff.open({ left: head, right: uri, title, path: msg.path,
      missingBefore: 'HEAD 里没有这个文件', missingAfter: '工作区里没有这个文件' }, extensionUri);
    return { ok: true, path: msg.path, image: true };
  }
  await vscode.commands.executeCommand('vscode.diff', head, uri, title, { preview: !!msg.preview });
  return { ok: true, path: msg.path };
}

// v1.10 `loomd ui changed`: every uncommitted change of the repository at
// msg.path (staged, unstaged, untracked) in one vscode.changes view.
const GIT_ADDED = new Set([1, 7, 9]); // INDEX_ADDED, UNTRACKED, INTENT_TO_ADD
const GIT_DELETED = new Set([2, 6]); // INDEX_DELETED, DELETED
async function openChanges(msg) {
  const git = await gitAPI();
  const list = git.repositories || [];
  const want = canonicalDir(msg.path);
  const repo = list.find((r) => r && r.rootUri && r.rootUri.fsPath === msg.path)
    || list.find((r) => r && r.rootUri && r.rootUri.fsPath && canonicalDir(r.rootUri.fsPath) === want)
    || (await git.openRepository?.(uriFor(msg.path)));
  if (!repo) throw new Error(`不是 git 仓库：${msg.path}`);
  const seen = new Set();
  const items = [];
  const st = repo.state;
  for (const c of [...st.indexChanges, ...st.workingTreeChanges, ...(st.untrackedChanges || [])]) {
    const key = c.uri.toString();
    if (seen.has(key)) continue;
    seen.add(key);
    const original = GIT_ADDED.has(c.status) ? undefined : git.toGitUri(c.originalUri || c.uri, 'HEAD');
    const modified = GIT_DELETED.has(c.status) ? undefined : c.uri;
    items.push([c.uri, original, modified]);
  }
  if (items.length) await vscode.commands.executeCommand('vscode.changes', `${path.basename(msg.path)}：未提交的改动`, items);
  return { ok: true, path: msg.path, files: items.length };
}

async function revealFile(msg) {
  await vscode.commands.executeCommand('revealInExplorer', uriFor(msg.path));
  return { ok: true, path: msg.path };
}

async function handle(msg) {
  const owner = socket;
  const canReply = () => !msg.appearance || socket === owner && !stopped;
  let result;
  try {
    if (msg.type === 'reload') {
      // Reply before restarting: the bridge connection closes with this host.
      if (msg.id !== undefined) write({ id: msg.id, result: { ok: true } });
      await vscode.commands.executeCommand('workbench.action.restartExtensionHost');
      return;
    }
    if (msg.type === 'saveAll') { // docs/api.md v1.17: before an agent terminal gets the focus
      // A write that fails leaves its editor dirty; loomd shows how many are
      // left on the Agent panes (UD-07), so the answer is the count, not ok.
      try { await vscode.commands.executeCommand('workbench.action.files.saveAll'); } catch (e) { log('saveAll: ' + (e?.message || e)); }
      if (msg.id !== undefined) write({ id: msg.id, result: { ok: true, unsaved: unsavedFiles() } });
      return;
    }
    switch (msg.type) {
      case 'editor_status':
        if (msg.appearance) await waitForAppearance(msg.appearance, msg.id);
        result = codeContext.editorStatus(vscode);
        if (msg.appearance) result.appearance = themeAppearance();
        break;
      case 'editor_close':
        result = await codeContext.closeEditors(vscode);
        break;
      case 'context_snapshot':
        result = codeContext.snapshot(vscode, msg);
        break;
      case 'image': result = await openImage(msg.image); break;
      case 'open':
      case 'ide_open':
        if (typeof msg.path !== 'string' || !msg.path.startsWith('/')) throw new Error('缺少绝对路径');
        result = await openFile(msg);
        break;
      case 'diff':
        if (typeof msg.path !== 'string' || !msg.path.startsWith('/')) throw new Error('缺少绝对路径');
        result = await diffFile(msg);
        break;
      case 'reveal':
        if (typeof msg.path !== 'string' || !msg.path.startsWith('/')) throw new Error('缺少绝对路径');
        result = await revealFile(msg);
        break;
      case 'ide_diff':
        if (typeof msg.path !== 'string' || !msg.path.startsWith('/')) throw new Error('缺少绝对路径');
        result = await showDiff(msg);
        break;
      case 'ide_diagnostics':
        result = diagnostics(msg);
        break;
      case 'ide_close_tab':
        result = await closeTab(msg);
        break;
      case 'compareSaved':
        if (typeof msg.path !== 'string' || !msg.path.startsWith('/')) throw new Error('缺少绝对路径');
        result = await compareWithDisk(uriFor(msg.path));
        break;
      case 'reviewExit':
        result = await reviewView.backToCode();
        if (result && result.ok === false) throw new Error(result.error || '返回代码失败');
        break;
      case 'changed':
        if (typeof msg.path !== 'string' || !msg.path.startsWith('/')) throw new Error('缺少绝对路径');
        result = await openChanges(msg);
        break;
      default: throw new Error(`未知消息 ${msg.type}`);
    }
  } catch (err) {
    const error = String((err && err.message) || err);
    log(`${msg.type} ${msg.path || ''}: ${error}`);
    if (msg.id !== undefined && canReply()) write({ id: msg.id, error });
    return;
  }
  if (msg.id !== undefined && canReply()) write({ id: msg.id, result });
}

function symbolKind(kind) {
  return vscode.SymbolKind[SYMBOL_KINDS[kind] || 'Variable'];
}

function location(m) {
  return new vscode.Location(uriFor(m.path), position(m.line, m.column));
}

const workspaceSymbols = {
  async provideWorkspaceSymbols(query, token) {
    if (!query) return [];
    const res = await request({ type: 'symbols', q: query }, token);
    if (!Array.isArray(res)) return [];
    return res.map((m) => new vscode.SymbolInformation(m.name, symbolKind(m.kind), m.container || '', location(m)));
  },
};

// The document's length in UTF-16 units, without copying its text.
function docLength(doc) {
  return doc.lineCount ? doc.offsetAt(doc.lineAt(doc.lineCount - 1).range.end) : 0;
}

// E-05: an unchanged file is read by loomd from disk (it checks the length
// and answers {stale:true} when its copy differs); only an edited buffer,
// or a stale answer, sends the text. Same 5 M character cap as before.
async function documentRequest(doc, msg, token) {
  if (token?.isCancellationRequested || docLength(doc) > MAX_DOCUMENT) return undefined;
  if (!doc.isDirty) {
    const res = await request({ ...msg, path: doc.uri.fsPath, disk: true, length: docLength(doc) }, token);
    if (!(res && res.stale === true)) return res;
    if (token?.isCancellationRequested || doc.isClosed) return undefined;
  }
  return request({ ...msg, path: doc.uri.fsPath, content: doc.getText() }, token);
}

const definitions = {
  async provideDefinition(doc, pos, token) {
    if (!isFileLike(doc.uri)) return undefined;
    const res = await documentRequest(doc, { type: 'definition', line: pos.line + 1, column: pos.character + 1 }, token);
    if (!Array.isArray(res) || !res.length) return undefined;
    return res.map(location);
  },
};

// E-05: breadcrumbs, the outline and sticky scroll ask again and again for
// the same version; answer those from the last result and coalesce concurrent
// same-version requests into one RPC.
const outlines = new Map(); // uri -> {version, symbols}
const outlineRequests = new Map(); // uri -> {version, waiters, cancel, promise}
const MAX_OUTLINES = 512;

function makeCancelToken() {
  let cancelled = false;
  const listeners = new Set();
  const token = {
    get isCancellationRequested() { return cancelled; },
    onCancellationRequested(fn) {
      if (cancelled) { fn(); return { dispose() {} }; }
      listeners.add(fn);
      return { dispose() { listeners.delete(fn); } };
    },
  };
  const cancel = () => {
    if (cancelled) return;
    cancelled = true;
    const fns = [...listeners];
    listeners.clear();
    for (const fn of fns) fn();
  };
  return { token, cancel };
}

function mapOutline(doc, res) {
  return res.map((s) => new vscode.SymbolInformation(
    s.name, symbolKind(s.kind), s.container || '',
    new vscode.Location(doc.uri, position(s.line, s.column))));
}

const documentSymbols = {
  async provideDocumentSymbols(doc, token) {
    if (!isFileLike(doc.uri) || token?.isCancellationRequested) return undefined;
    const key = doc.uri.toString(), version = doc.version;
    const hit = outlines.get(key);
    if (hit && hit.version === version) {
      lruTouch(outlines, key);
      return mapOutline(doc, hit.symbols);
    }
    let flight = outlineRequests.get(key);
    if (!flight || flight.version !== version) {
      const src = makeCancelToken();
      const created = { version, waiters: 0, cancel: src.cancel, promise: null };
      created.promise = (async () => {
        try {
          const res = await documentRequest(doc, { type: 'outline' }, src.token);
          if (Array.isArray(res) && !src.token.isCancellationRequested && doc.version === version && !doc.isClosed) {
            lruSet(outlines, key, { version, symbols: res }, MAX_OUTLINES);
          }
          return res;
        } finally {
          if (outlineRequests.get(key) === created) outlineRequests.delete(key);
        }
      })();
      created.promise.catch(() => {});
      outlineRequests.set(key, created);
      flight = created;
    }
    flight.waiters++;
    const res = await new Promise((resolve, reject) => {
      let done = false;
      let cancelSub = null;
      const finish = (fn, val) => {
        if (done) return;
        done = true;
        if (cancelSub) { cancelSub.dispose?.(); cancelSub = null; }
        fn(val);
      };
      if (token && typeof token.onCancellationRequested === 'function') {
        cancelSub = token.onCancellationRequested(() => {
          if (done) return;
          flight.waiters--;
          if (flight.waiters <= 0) {
            if (outlineRequests.get(key) === flight) outlineRequests.delete(key);
            flight.cancel();
          }
          finish(resolve, undefined);
        });
        if (done && cancelSub) { cancelSub.dispose?.(); cancelSub = null; }
      }
      flight.promise.then(
        (val) => {
          if (!done) flight.waiters--;
          finish(resolve, token?.isCancellationRequested ? undefined : val);
        },
        (err) => {
          if (!done) flight.waiters--;
          finish(reject, err);
        },
      );
    });
    if (!Array.isArray(res) || token?.isCancellationRequested) return undefined;
    return mapOutline(doc, res);
  },
};

async function activate(context) {
  extensionUri = context.extensionUri;
  openImage = images.createImages(vscode, context);
  output = vscode.window.createOutputChannel('Argo Bridge');
  context.subscriptions.push(output);
  context.subscriptions.push(vscode.commands.registerCommand('loom.sendToAgent', sendToAgent));
  // FT12-03: open a terminal or a new Agent in this directory (a file: its
  // directory). The page checks the directory is in its current context.
  const here = (agent) => async (uri) => {
    const target = uri instanceof vscode.Uri ? uri : vscode.window.activeTextEditor?.document.uri;
    if (!target || !isFileLike(target)) { vscode.window.showInformationMessage('Argo：请选一个目录或文件'); return; }
    let dir = target.fsPath;
    try { if (((await vscode.workspace.fs.stat(target)).type & vscode.FileType.Directory) === 0) dir = path.dirname(dir); }
    catch { dir = path.dirname(dir); }
    flushContext();
    if (!write({ type: 'openHere', path: dir, agent })) vscode.window.showWarningMessage('Argo：未连接到 Argo');
  };
  context.subscriptions.push(vscode.commands.registerCommand('loom.terminalHere', here(false)), vscode.commands.registerCommand('loom.agentHere', here(true)));
  for (const [command, id] of Object.entries(COMMANDS)) {
    context.subscriptions.push(vscode.commands.registerCommand(command, () => {
      flushContext();
      if (!write({ type: 'command', id })) vscode.window.showWarningMessage('Argo：未连接到 Argo');
    }));
  }
  context.subscriptions.push(vscode.window.onDidChangeTextEditorSelection((e) => {
    if (e.kind === vscode.TextEditorSelectionChangeKind.Keyboard || e.kind === vscode.TextEditorSelectionChangeKind.Mouse) lastUserInput = Date.now();
    clearTimeout(selectionTimer);
    selectionTimer = setTimeout(() => reportSelection(e.textEditor), SELECTION_DEBOUNCE);
    reportContext(e.textEditor);
  }));
  context.subscriptions.push(vscode.window.onDidChangeActiveTextEditor((editor) => {
    reportContext(editor);
    reportSelection(editor);
  }));
  if (vscode.workspace.onDidChangeTextDocument) context.subscriptions.push(vscode.workspace.onDidChangeTextDocument((e) => {
    if (conflicts.size && !e.document.isDirty) conflictResolved(e.document); // reverted or reloaded
    if (saving.size) {
      const s = saving.get(e.document.uri.toString());
      if (s && s.texts.length < SAVE_TEXTS) s.texts.push(e.document.getText());
    }
    const editor = vscode.window.activeTextEditor;
    if (editor?.document === e.document) {
      reportContext(editor);
      clearTimeout(selectionTimer);
      selectionTimer = setTimeout(() => reportSelection(editor), SELECTION_DEBOUNCE);
    }
  }));
  context.subscriptions.push(vscode.workspace.onDidChangeWorkspaceFolders(() => write(hello())));
  if (vscode.workspace.onWillSaveTextDocument) context.subscriptions.push(vscode.workspace.onWillSaveTextDocument((e) => { saveStarted(e.document); }));
  if (vscode.workspace.createFileSystemWatcher) {
    const watcher = vscode.workspace.createFileSystemWatcher('**/*', false, false, false);
    context.subscriptions.push(watcher, watcher.onDidChange((uri) => { diskChanged(uri); }));
    if (watcher.onDidCreate) context.subscriptions.push(watcher.onDidCreate((uri) => { if (markdown.hasCachedFileStat() && isFileLike(uri)) markdown.invalidateFileStatCache(uri.fsPath); }));
    if (watcher.onDidDelete) context.subscriptions.push(watcher.onDidDelete((uri) => { if (markdown.hasCachedFileStat() && isFileLike(uri)) markdown.invalidateFileStatCache(uri.fsPath); }));
  }
  if (vscode.workspace.onDidCreateFiles) {
    context.subscriptions.push(vscode.workspace.onDidCreateFiles((e) => {
      if (!markdown.hasCachedFileStat()) return;
      for (const uri of e.files || []) if (isFileLike(uri)) markdown.invalidateFileStatCache(uri.fsPath);
    }));
  }
  if (vscode.workspace.onDidDeleteFiles) {
    context.subscriptions.push(vscode.workspace.onDidDeleteFiles((e) => {
      if (!markdown.hasCachedFileStat()) return;
      for (const uri of e.files || []) if (isFileLike(uri)) markdown.invalidateFileStatCache(uri.fsPath);
    }));
  }
  if (vscode.workspace.onDidRenameFiles) {
    context.subscriptions.push(vscode.workspace.onDidRenameFiles((e) => {
      if (!markdown.hasCachedFileStat()) return;
      for (const f of e.files || []) {
        if (isFileLike(f.oldUri)) markdown.invalidateFileStatCache(f.oldUri.fsPath);
        if (isFileLike(f.newUri)) markdown.invalidateFileStatCache(f.newUri.fsPath);
      }
    }));
  }
  context.subscriptions.push(vscode.workspace.onDidSaveTextDocument((doc) => {
    saveDone(doc);
    conflictResolved(doc);
    if (isFileLike(doc.uri)) write({ type: 'saved', path: doc.uri.fsPath, unsaved: unsavedFiles() });
    if (vscode.window.activeTextEditor?.document === doc) reportContext(vscode.window.activeTextEditor);
  }));
  context.subscriptions.push(vscode.languages.registerWorkspaceSymbolProvider(workspaceSymbols));
  context.subscriptions.push(vscode.languages.registerDefinitionProvider(SELECTOR, definitions));
  context.subscriptions.push(vscode.languages.registerDocumentSymbolProvider(SELECTOR, documentSymbols, { label: 'Argo' }));
  // Dynamically load optional external extensions provided via ARGO_VSCODE_EXTENSIONS.
  if (process.env.ARGO_VSCODE_EXTENSIONS) {
    try {
      const extSpecs = JSON.parse(process.env.ARGO_VSCODE_EXTENSIONS);
      if (Array.isArray(extSpecs)) {
        for (const spec of extSpecs) {
          if (!spec || typeof spec.entry !== 'string' || !spec.entry) continue;
          try {
            const mod = require(spec.entry);
            if (mod && typeof mod.activate === 'function') {
              mod.activate(context, {
                request: (m) => request(m, undefined, true),
                log,
                gitAPI,
                sendToAgent: async (text, enabled) => {
                  const helper = path.join(spec.dir || path.dirname(spec.entry), 'log-view');
                  return require(helper).sendSelected(text, { pickAgent: (purpose) => reviewView.pickAgent(purpose), post: write, enabled });
                },
              });
            }
          } catch (e) {
            log(`ext ${spec.id || spec.entry}: load failed: ${e && e.message ? e.message : e}`);
          }
        }
      }
    } catch (e) {
      log(`ARGO_VSCODE_EXTENSIONS parse failed: ${e && e.message ? e.message : e}`);
    }
  }
  reviewView = review.activate(context, { call: reviewCall, post: write, uriFor, gitAPI, log,
    openImageDiff: (o) => imageDiff.open(o, extensionUri) });
  context.subscriptions.push(vscode.workspace.registerTextDocumentContentProvider(REV_SCHEME, revContent));
  context.subscriptions.push(vscode.commands.registerCommand('loom.markdown.openReportVersion', openReportVersion));
  context.subscriptions.push(vscode.workspace.registerTextDocumentContentProvider(DIFF_SCHEME, {
    provideTextDocumentContent(uri) { return diffContent.get(uri.path) || ''; },
  }));
  context.subscriptions.push(vscode.workspace.onDidCloseTextDocument((doc) => {
    if (doc.uri.scheme === DIFF_SCHEME) {
      if (!openDiffTabPaths().has(doc.uri.path) && !pendingDiffPaths.has(doc.uri.path)) {
        diffContent.delete(doc.uri.path);
      }
      pruneDiffContent();
    }
    let key = null;
    const getKey = () => (key === null ? (key = doc.uri.toString()) : key);
    if (outlines.size) outlines.delete(getKey());
    if (outlineRequests.size) {
      const flight = outlineRequests.get(getKey());
      if (flight) { outlineRequests.delete(getKey()); flight.cancel(); }
    }
    if (ownWrites.size) ownWrites.delete(getKey());
    if (saving.size) saving.get(getKey())?.open();
    if (diskChecking.size && diskChecking.has(getKey())) diskChecking.set(getKey(), false);
    conflictResolved(doc);
    if (isFileLike(doc.uri)) {
      evictDocCaches(doc.uri.fsPath);
      reportContext(vscode.window.activeTextEditor?.document === doc ? null : vscode.window.activeTextEditor);
    }
  }));
  if (vscode.window.tabGroups?.onDidChangeTabs) {
    context.subscriptions.push(vscode.window.tabGroups.onDidChangeTabs((e) => {
      if (!e?.closed?.length || !diffContent.size) return;
      const closedPaths = new Set();
      collectDiffTabPaths(e.closed, closedPaths);
      if (!closedPaths.size) return;
      const stillOpen = openDiffPaths();
      for (const p of closedPaths) {
        if (!stillOpen.has(p)) diffContent.delete(p);
      }
      pruneDiffContent();
    }));
  }
  const commandDiagnostics = diagnosticsFeature.activate(context, vscode, { uriFor, log });
  // FT12-01: hand a parsed compile/test error to an Agent, or go back to its command.
  require('./fix-with-agent').register(context, vscode, { diagnostics: commandDiagnostics, pickAgent: (purpose) => reviewView.pickAgent(purpose),
    post: write, showCommand: (terminal, seq) => { if (!write({ type: 'showCommand', terminal, seq })) vscode.window.showWarningMessage('Argo：未连接到 Argo'); } });
  markdownPDF.activate(context, vscode, { log });
  context.subscriptions.push({ dispose: deactivate });
  if (!process.env.LOOM_BRIDGE_SOCKET) {
    log('LOOM_BRIDGE_SOCKET is not set; Argo features are off');
    return { extendMarkdownIt: (md) => markdown.extendMarkdownIt(md, markdownLinks) };
  }
  connect();
  return { extendMarkdownIt: (md) => markdown.extendMarkdownIt(md, markdownLinks) };
}

function deactivate() {
  stopped = true;
  cancelAppearanceWaits();
  clearTimeout(retryTimer);
  retryTimer = null;
  clearTimeout(selectionTimer);
  clearTimeout(contextTimer); contextTimer = null;
  for (const t of symbolRetryTimers.values()) clearTimeout(t);
  symbolRetryTimers.clear();
  for (const flight of outlineRequests.values()) flight.cancel();
  outlineRequests.clear();
  pendingDiffPaths.clear();
  diffContent.clear();
  outlines.clear();
  if (connecting) {
    connecting.destroy();
    connecting = null;
  }
  if (socket) socket.destroy();
  socket = null;
  bufferParts = [];
}

module.exports = {
  activate,
  deactivate,
  _docCaches: { writers, drifts, symbolSets, answered, rendered, wantRefresh, evictDocCaches, lruSet, MAX_DOC_CACHE, MAX_OUTLINES },
  _diffCache: { DIFF_SCHEME, MAX_DIFF_DOCS, diffContent, pendingDiffPaths, openDiffPaths, openDiffTabPaths, pruneDiffContent, showDiff },
  _limits: { MAX_SELECTION, MAX_DOCUMENT },
};
