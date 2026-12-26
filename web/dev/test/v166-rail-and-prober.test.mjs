// v166: ChatRail coalesces same-state streaming activity heartbeats while
// keeping the 400ms fast path for state transitions, and SourceLinkProber
// aborts in-flight /api/stats requests on reset/dispose without polluting cache.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import * as railModel from '../../js/agentrail-model.js';
import * as chatModel from '../../js/agent-chat-model.js';
import * as imagesModel from '../../js/images-model.js';
import * as markdownModel from '../../js/markdown-model.js';
import { contextExists, contextRoots } from '../../js/contexts.js';
import { resolveTermPath } from '../../js/linkage.js';
import { isImage, previewKind, previewsPath } from '../../js/images-model.js';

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

const flush = async () => {
  for (let i = 0; i < 8; i++) await new Promise(setImmediate);
};

function patchNode(dom) {
  const { Node } = dom;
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
  return dom;
}

function railFixture() {
  const dom = patchNode(createDOM());
  const { document } = dom;
  document.hidden = false;
  const timers = new Map();
  const delays = new Map();
  let clockID = 0;
  let nowMs = 1_700_000_000_000;
  const apiCalls = [];
  let reply = () => ({
    notModified: false,
    etag: '"ut-1"',
    data: { userTurns: [{ id: 'u1:0', nativeId: 'u1', offset: 100, text: 'first prompt' }] },
  });

  const context = vm.createContext({
    ...dom,
    previewText: railModel.previewText,
    autoLabel: railModel.autoLabel,
    normalizeUserTurns: railModel.normalizeUserTurns,
    nearChatBottom: chatModel.nearChatBottom,
    unwrapPastedContent: imagesModel.unwrapPastedContent,
    stripNativeImagePlaceholders: imagesModel.stripNativeImagePlaceholders,
    astPlainMarkdownExcerpt: markdownModel.plainMarkdownExcerpt,
    console, AbortController, FormData, TextEncoder, Map, Set, URL,
    Date: { now: () => nowMs },
    setTimeout: (fn, ms = 0) => { const id = ++clockID; timers.set(id, fn); delays.set(id, ms); return id; },
    clearTimeout: (id) => { timers.delete(id); delays.delete(id); },
    requestAnimationFrame: (fn) => { const id = ++clockID; timers.set(id, fn); delays.set(id, 0); return id; },
    cancelAnimationFrame: (id) => { timers.delete(id); delays.delete(id); },
  });
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter();globalThis.icon = () => h('span');`, context);
  vm.runInContext(`${unmodule(read('agent-chat-rail.js'))}\nglobalThis.ChatRail = ChatRail;`, context);

  const chat = {
    active: true,
    visible: true,
    waiting: false,
    identity: { run: 'run-1', session: 'sess-1' },
    p: { id: 'term-1' },
    mode: 'latest',
    items: new Map(),
    el: context.h('div'),
    scroller: context.h('div'),
    projection: () => ({ groups: [] }),
    api: {
      terminalUserTurns: async (id, query, opts) => {
        apiCalls.push({ id, query, opts });
        return reply();
      },
    },
  };
  const rail = new context.ChatRail(chat);
  return {
    rail, chat, apiCalls, timers, delays,
    setNow: (ms) => { nowMs = ms; },
    setReply: (fn) => { reply = fn; },
    runTimers: () => {
      for (const [id, fn] of [...timers.entries()]) {
        timers.delete(id);
        delays.delete(id);
        fn();
      }
    },
  };
}

test('ChatRail keeps 400ms fast path for state transitions and throttles same-state working heartbeats', async (t) => {
  const f = railFixture();
  const { rail, timers, delays, apiCalls } = f;
  t.after(() => rail.dispose());

  // Initial load is immediate (!remoteLoaded) and anchors lastLoadAt.
  f.setNow(1_700_000_000_000);
  rail.syncVisibility();
  await flush();
  assert.equal(apiCalls.length, 1);
  assert.equal(rail.remoteLoaded, true);
  assert.equal(rail.lastLoadAt, 1_700_000_000_000);

  // 1. idle -> working transition schedules the 400ms fast path.
  rail.onAgentActivity({ revision: 'rev-1', state: 'working' });
  assert.equal(timers.size, 1);
  assert.equal([...delays.values()][0], 400);
  const firstTimer = [...timers.keys()][0];

  // 2. Same-state working heartbeat while a timer is already queued must not
  //    reset/kill that timer (coalesced without reset=true).
  f.setNow(1_700_000_000_100);
  rail.onAgentActivity({ revision: 'rev-2', state: 'working' });
  assert.equal(timers.size, 1);
  assert.equal(timers.has(firstTimer), true, 'queued transition timer is preserved');
  assert.equal(delays.get(firstTimer), 400);

  f.setNow(1_700_000_000_400);
  f.runTimers();
  await flush();
  assert.equal(apiCalls.length, 2);
  assert.equal(rail.lastLoadAt, 1_700_000_000_400);

  // 3. Same-state working heartbeat 100ms after a successful load is stretched
  //    so consecutive intermediate streaming polls stay at least 1200ms apart.
  f.setNow(1_700_000_000_500);
  rail.onAgentActivity({ revision: 'rev-3', state: 'working' });
  assert.equal(timers.size, 1);
  assert.equal([...delays.values()][0], 1100);

  f.setNow(1_700_000_000_600);
  rail.onAgentActivity({ revision: 'rev-4', state: 'working' });
  assert.equal(timers.size, 1);
  assert.equal([...delays.values()][0], 1100, 'throttled heartbeat does not postpone the queued poll');

  f.setNow(1_700_000_001_600);
  f.runTimers();
  await flush();
  assert.equal(apiCalls.length, 3);
  assert.equal(rail.lastLoadAt, 1_700_000_001_600);

  // 4. Immediate same-state heartbeat is throttled to the full 1200ms spacing.
  rail.onAgentActivity({ revision: 'rev-5', state: 'working' });
  assert.equal(timers.size, 1);
  assert.equal([...delays.values()][0], 1200);

  // 5. Turn end (working -> done) resets any queued streaming poll to 400ms.
  f.setNow(1_700_000_001_650);
  rail.onAgentActivity({ revision: 'rev-6', state: 'done' });
  assert.equal(timers.size, 1);
  assert.equal([...delays.values()][0], 400, 'turn completion uses the 400ms fast path');

  f.setNow(1_700_000_002_050);
  f.runTimers();
  await flush();
  assert.equal(apiCalls.length, 4);
  assert.equal(rail.lastLoadAt, 1_700_000_002_050);
  assert.equal(rail.lastEventRev, 'rev-6');

  // 6. Start a new working turn, let the 400ms transition poll settle, then
  //    enqueue a 1200ms streaming poll.
  rail.onAgentActivity({ revision: 'rev-7', state: 'working' });
  assert.equal([...delays.values()][0], 400);
  f.setNow(1_700_000_002_500);
  f.runTimers();
  await flush();
  assert.equal(apiCalls.length, 5);
  assert.equal(rail.lastLoadAt, 1_700_000_002_500);

  rail.onAgentActivity({ revision: 'rev-8', state: 'working' });
  assert.equal(timers.size, 1);
  assert.equal([...delays.values()][0], 1200);
  const streamingTimer = [...timers.keys()][0];

  // No user-message change keeps the long streaming timer untouched.
  f.setNow(1_700_000_002_550);
  rail.onItemsChanged('latest');
  assert.equal(timers.has(streamingTimer), true);
  assert.equal(delays.get(streamingTimer), 1200, 'non-user item updates do not reset streaming throttle');

  // 7. A real new user message (interjection / queued turn promoted) resets the
  //    1200ms streaming timer to the 400ms fast path immediately.
  f.chat.items.set('u2', { id: 'u2:0', offset: 400, type: 'message', role: 'user', text: 'new interjection' });
  rail.onItemsChanged('latest');
  assert.equal(timers.size, 1);
  assert.equal(timers.has(streamingTimer), false, 'old 1200ms timer was cleared');
  assert.equal([...delays.values()][0], 400, 'new user turn uses the 400ms fast path');

  f.setNow(1_700_000_002_950);
  f.runTimers();
  await flush();
  assert.equal(apiCalls.length, 6);
  assert.equal(rail.lastLoadAt, 1_700_000_002_950);
});

function proberFixture() {
  const dom = createDOM();
  const timers = new Map();
  let clockID = 0;
  const calls = [];
  let probeImpl = (files, opts) => {
    const signal = opts?.signal;
    calls.push({ files, signal });
    return new Promise((resolve, reject) => {
      const onAbort = () => reject(Object.assign(new Error('Aborted'), { name: 'AbortError' }));
      if (signal?.aborted) { onAbort(); return; }
      signal?.addEventListener('abort', onAbort, { once: true });
    });
  };
  const context = vm.createContext({
    ...dom,
    ...railModel,
    console, AbortController, FormData, TextEncoder, Map, Set, WeakMap, URL,
    Date: { now: () => 1_700_000_000_000 },
    setTimeout: (fn, ms = 0) => { const id = ++clockID; timers.set(id, fn); return id; },
    clearTimeout: (id) => { timers.delete(id); },
    activeHostID: () => 'host-1',
    apiFor: () => ({ stats: async () => ({ items: [] }) }),
    probeLocalPaths: (files, opts) => probeImpl(files, opts),
  });
  vm.runInContext(`${unmodule(read('source-link-prober.js'))}\nglobalThis.createSourceLinkProber = createSourceLinkProber;globalThis.sourceLinkCacheKey = sourceLinkCacheKey;`, context);
  return {
    context,
    calls,
    timers,
    setProbeImpl: (fn) => { probeImpl = fn; },
    runTimers: () => {
      for (const [id, fn] of [...timers.entries()]) {
        timers.delete(id);
        fn();
      }
    },
  };
}

test('SourceLinkProber aborts in-flight /api/stats on clearPending and dispose without polluting cache', async (t) => {
  const f = proberFixture();
  const makeEl = () => {
    const containerEl = { contains: (el) => el?.parentNode === containerEl };
    return containerEl;
  };
  const containerEl = makeEl();
  const ctx = f.context;
  const p = ctx.createSourceLinkProber({
    hostID: () => 'host-1',
    container: () => containerEl,
    root: () => null,
  });
  t.after(() => p.dispose());
  const opts = p.opts();
  const file = { hostID: 'host-1', ws: 'ws-1', ctx: 'root:/repo', terminal: 'term-1', path: '/repo/a.js' };

  // 1. Enqueue and flush -> one in-flight probe with a live AbortSignal.
  const promoted = [];
  const codeEl = { parentNode: containerEl };
  opts.onCodeSourceCandidate(file, codeEl, { promoteToLink: (f2) => promoted.push(f2) });
  assert.equal(f.calls.length, 0);
  f.runTimers();
  await flush();
  assert.equal(f.calls.length, 1);
  const firstSignal = f.calls[0].signal;
  assert.ok(firstSignal, 'probeLocalPaths receives an AbortSignal');
  assert.equal(firstSignal.aborted, false);

  // 2. Session reset (clearPending) aborts immediately and must not cache a miss.
  p.clearPending();
  assert.equal(firstSignal.aborted, true, 'clearPending aborts the in-flight request synchronously');
  await flush();
  assert.equal(p.cache.has(ctx.sourceLinkCacheKey(file)), false, 'aborted probe never writes a cache entry');
  assert.equal(promoted.length, 0);

  // 3. Re-activating the session re-probes the path and promotes it on success.
  f.setProbeImpl(async (files, o) => {
    f.calls.push({ files, signal: o?.signal });
    return files.map((fp) => ({ matchedPath: fp.path }));
  });
  const promoted2 = [];
  const codeEl2 = { parentNode: containerEl };
  opts.onCodeSourceCandidate(file, codeEl2, { promoteToLink: (f2) => promoted2.push(f2) });
  f.runTimers();
  await flush();
  assert.equal(f.calls.length, 2);
  assert.equal(promoted2.length, 1);
  assert.equal(promoted2[0].path, '/repo/a.js');
  assert.equal(p.cache.get(ctx.sourceLinkCacheKey(file))?.verdict, true);

  // 4. dispose() also aborts a new in-flight request and clears the cache.
  const other = { ...file, path: '/repo/b.js' };
  f.setProbeImpl((files, o) => {
    f.calls.push({ files, signal: o?.signal });
    return new Promise((resolve, reject) => {
      o.signal?.addEventListener('abort', () => reject(Object.assign(new Error('Aborted'), { name: 'AbortError' })), { once: true });
    });
  });
  opts.onCodeSourceCandidate(other, { parentNode: containerEl }, { promoteToLink() {} });
  f.runTimers();
  await flush();
  const inflightSignal = f.calls.at(-1).signal;
  assert.equal(inflightSignal.aborted, false);
  p.dispose();
  assert.equal(inflightSignal.aborted, true, 'dispose aborts the in-flight request synchronously');
  await flush();
  assert.equal(p.cache.has(ctx.sourceLinkCacheKey(other)), false);
  assert.equal(p.cache.size, 0);
});

test('file-links probeLocalPaths forwards AbortSignal through api.stats and returns null on abort', async () => {
  const code = read('file-links.js')
    .replace(/^import .*;\n/gm, '')
    .replaceAll('export ', '')
    .replace("import('./file-view.js')", 'loadFileView()');

  const statsCalls = [];
  let statsImpl = () => new Promise(() => {});
  const app = {
    wsId: 'ws-1',
    ws: { roots: [{ path: '/workspace/repo' }] },
    ui: { ctx: 'root:/workspace/repo' },
  };
  const fl = vm.runInNewContext(`${code}\n({ openLocalPath, probeLocalPaths })`, {
    app,
    activeHostID: () => 'host-1',
    apiFor: () => ({
      stats: async (ws, paths, terminal, opts) => {
        statsCalls.push({ ws, paths, terminal, opts });
        return statsImpl(ws, paths, terminal, opts);
      },
    }),
    navigationIntent: () => () => true,
    contextExists,
    contextRoots,
    resolveTermPath,
    previewKind,
    previewsPath,
    isImage,
    inNativeShell: () => false,
    bus: { emit() {} },
    loadFileView: async () => ({ openFileView() {} }),
    copyText: async () => false,
    toast() {},
    toastError() {},
  });
  const file = { hostID: 'host-1', ws: 'ws-1', ctx: 'root:/workspace/repo', path: '/workspace/repo/README.md' };

  // Pre-aborted signal returns null without calling api.stats.
  const pre = new AbortController();
  pre.abort();
  assert.equal(await fl.probeLocalPaths([file], { signal: pre.signal }), null);
  assert.equal(statsCalls.length, 0);

  // In-flight request forwards signal as the 4th api.stats argument; abort
  // rejects with AbortError and resolves the probe as null (no demote/unknown).
  const ctl = new AbortController();
  statsImpl = (_ws, _paths, _terminal, opts) => new Promise((resolve, reject) => {
    const onAbort = () => reject(Object.assign(new Error('Aborted'), { name: 'AbortError' }));
    if (opts?.signal?.aborted) { onAbort(); return; }
    opts?.signal?.addEventListener('abort', onAbort, { once: true });
  });
  const pending = fl.probeLocalPaths([file], { signal: ctl.signal });
  await flush();
  assert.equal(statsCalls.length, 1);
  assert.equal(statsCalls[0].ws, 'ws-1');
  assert.deepEqual(Array.from(statsCalls[0].paths), ['/workspace/repo/README.md']);
  assert.equal(statsCalls[0].terminal, undefined);
  assert.equal(statsCalls[0].opts?.signal, ctl.signal);
  ctl.abort();
  assert.equal(await pending, null, 'aborted probe returns null instead of a demote verdict');

  // An API that resolves after abort is also discarded via signal.aborted.
  const ctl2 = new AbortController();
  statsImpl = () => new Promise((resolve) => {
    ctl2.signal.addEventListener('abort', () => resolve({ items: [{ dir: false }] }), { once: true });
  });
  const pending2 = fl.probeLocalPaths([file], { signal: ctl2.signal });
  await flush();
  ctl2.abort();
  assert.equal(await pending2, null, 'late response after abort is ignored');

  // Successful signal-backed probe still resolves matched paths.
  statsImpl = async () => ({ items: [{ dir: false }] });
  const ok = await fl.probeLocalPaths([file], { signal: new AbortController().signal });
  assert.equal(ok[0]?.matchedPath, '/workspace/repo/README.md');
  assert.ok(statsCalls.at(-1).opts?.signal, 'signal forwarded on success path too');
  assert.equal(statsCalls.at(-1).opts.signal.aborted, false);
});
