// Real TerminalPane / LiveSocket / TermFlow with controlled DOM and transport.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { pathToFileURL } from 'node:url';

const root = path.resolve(new URL('../../../..', import.meta.url).pathname);
const mod = file => import(pathToFileURL(path.join(root, 'web/js', file)));
const { TermFlow } = await mod('termflow.js');
const { TermBatch } = await mod('termbatch.js');
const { createResizeGate } = await mod('ptyresize.js');
const { TerminalSwitchTimings } = await mod('terminal-switch-timing.js');
const { orderedInput, splitInput, INPUT_CHUNK, INPUT_MAX, INPUT_HTTP_TIMEOUT_MS } = await mod('inputbatch.js');
const { ReconnectCycle, MAX_RECONNECT_FAILURES, STABLE_CONNECTION_MS } = await mod('reconnect-policy.js');
const paneSource = fs.readFileSync(path.join(root, 'web/js/terminals.js'), 'utf8');
const apiSource = fs.readFileSync(path.join(root, 'web/js/api.js'), 'utf8');
const inputSource = fs.readFileSync(path.join(root, 'web/js/inputbatch.js'), 'utf8');
function part(source, start, end) {
  const a = source.indexOf(start), b = source.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, `production section ${start}`);
  return source.slice(a, b);
}
const socketClass = part(apiSource, 'export class LiveSocket {', '\n\n\n// Passive').replace('export ', '');
const noop = () => {};

export function harness({ terminalFactory, source = paneSource, globals = {} } = {}) {
  const paneClass = part(source, 'class TerminalPane {', '\nregisterPaneType(');
  const flowInit = part(source, '    this.flow = new TermFlow({', '\n    this.released = false;');
  const resizeInit = part(source, '    this.term.onResize(', '    this.term.registerLinkProvider(');
  let now = 0, seq = 0, dragging = false;
  const timers = new Map(), frames = new Map(), parsers = [];
  const warnings = [];
  const wire = [], liveSockets = new Set(), made = [], server = new Map();
  const doc = { visibilityState: 'visible', hidden: false, hasFocus: () => true };
  const setTimer = (fn, ms = 0) => { const id = ++seq; timers.set(id, { fn, at: now + ms }); return id; };
  const clearTimer = id => timers.delete(id);
  const requestFrame = fn => { const id = ++seq; frames.set(id, fn); return id; };
  const switchTimings = new TerminalSwitchTimings({ now: () => now, frame: requestFrame, cancel: id => frames.delete(id) });
  const bound = (host, id) => `${host}/${id}`;
  class FakeSocket {
    static OPEN = 1; static CONNECTING = 0; static CLOSED = 3;
    constructor(host, url) {
      this.host = host; this.url = url; this.readyState = 0;
      this.id = decodeURIComponent(url.match(/terminals\/([^/]+)\/io/)[1]);
      this.closes = 0; this.connection = made.length + 1; made.push(this);
    }
    open() { this.readyState = 1; this.onopen?.(); }
    message(data) { this.onmessage?.({ data: typeof data === 'string' || data instanceof ArrayBuffer ? data : JSON.stringify(data) }); }
    fail() { this.readyState = 3; this.onclose?.({ code: 1006 }); }
    close() { this.closes++; this.readyState = 3; }
    send(data) {
      assert.equal(this.readyState, 1);
      const key = bound(this.host, this.id);
      if (typeof data === 'string') {
        const m = JSON.parse(data);
        wire.push({ connection: this.connection, kind: m.type, host: this.host, id: this.id, ...m });
        if (m.type === 'input-origin') this.user = m.user;
        if (m.type === 'resize') server.set(key, [m.cols, m.rows]);
      } else wire.push({ connection: this.connection, kind: 'ws-input', user: this.user !== false, host: this.host, id: this.id, text: new TextDecoder().decode(data), grid: [...server.get(key)] });
      if (typeof data !== 'string') this.user = true;
    }
  }
  const gate = createResizeGate({ isDragging: () => dragging, setTimer, clearTimer });
  const batch = new TermBatch({ schedule: requestFrame, cancel: id => frames.delete(id),
    scheduleHidden: setTimer, cancelHidden: clearTimer, now: () => now, isHidden: () => doc.hidden });
  const sandbox = {
    ReconnectCycle, MAX_RECONNECT_FAILURES, STABLE_CONNECTION_MS, WS_CONNECT_TIMEOUT_MS: 10000,
    WebSocket: FakeSocket, sockets: liveSockets, early: new Map(), keyURL: x => x, opened: false,
    linkState: () => null, linkUnknown: () => false, updateConn: noop, transportUp: noop,
    setTimeout: setTimer, clearTimeout: clearTimer, queueMicrotask,
    requestAnimationFrame: requestFrame, cancelAnimationFrame: id => frames.delete(id),
    document: doc, nativeWindowKey: false, terminalFocus: null, windowFocus: 0, resizeGate: gate, termBatch: batch,
    switchTimings, activeHostID: () => 'host-A', app: { wsId: 'ws' },
    TermFlow, orderedInput, splitInput, INPUT_CHUNK, INPUT_MAX, INPUT_HTTP_TIMEOUT_MS,
    AbortController, TextEncoder, TextDecoder, Uint8Array, enc: new TextEncoder(),
    clientFor: hostID => ({ hostID, openSocket: url => new FakeSocket(hostID, url) }),
    terminalIoPath: (id, since = null) => `/api/terminals/${encodeURIComponent(id)}/io?flow=1${since === null ? '' : '&since=' + since}`,
    termStat: () => ({ msgs: 0, bytes: 0, writes: 0, writeBytes: 0 }),
    bgPump: noop, bgNoteInput: noop, bgNoteOutput: noop, floating: null,
    firstTerminalPaint: { open: noop }, count: noop, bus: { emit: noop },
    unmanagedSignature: () => '', renderTabs: noop, reconcileBroadcast: noop, tabOf: () => null,
    termCtx: { bound: () => new Map() },
    isFloating: () => false, visiblePane: key => [...panes].some(p => p.key === key && p.host.offsetWidth > 0),
    pool: { touch: noop, delete: noop }, poolKey: String, lostInputToastAt: 0, toast: text => warnings.push(text), fmtBytes: String,
    fontGesture: null, leaveImage: noop, leavePath: noop, closeTerminalSearch: noop, closeTermHints: noop, forgetTerm: noop,
    panes: { bound: () => new Map() },
    apiFor: host => ({ terminalInput: async (id, text, user, { signal }) => {
      if (h.httpHook) await h.httpHook({ id, text, user, signal });
      if (signal.aborted) throw Error('aborted');
      wire.push({ kind: 'http-input', host, id, text, user, grid: [...server.get(bound(host, id))] });
    } }),
    ...globals,
  };
  const panes = new Set();
  // Evaluate the unchanged queue with the same fake clock as LiveSocket.
  Object.assign(sandbox, vm.runInNewContext(inputSource.replace(/^export /gm, '') + '\n({orderedInput, splitInput})', sandbox));
  const { TerminalPane, initFlow, initResize } = vm.runInNewContext(`${socketClass}\n${paneClass}\n({TerminalPane, initFlow: function() { const term = this.term, scrolledUp = () => false; ${flowInit} }, initResize: function() { ${resizeInit} }})`, sandbox);
  const h = {
    focus() { sandbox.windowFocus++; },
    wire, made, liveSockets, server, gate, batch, parsers, warnings, doc, timers, frames, switchTimings,
    inputs: () => wire.filter(x => x.kind.endsWith('-input')),
    setDragging: value => { dragging = value; },
    frame() { const pending = [...frames.values()]; frames.clear(); for (const fn of pending) fn(); },
    parseOne() { assert.ok(parsers.length, 'one parser callback is queued'); parsers.shift()(); },
    parse() { let n = 0; while (parsers.length) { assert.ok(++n < 1000, 'parser queue must settle'); h.parseOne(); } },
    advance(ms) {
      const end = now + ms;
      for (;;) {
        const entry = [...timers].sort((a,b) => a[1].at - b[1].at)[0];
        if (!entry || entry[1].at > end) break;
        timers.delete(entry[0]); now = entry[1].at; entry[1].fn();
      }
      now = end;
    },
    close() { for (const s of liveSockets) s.close(); timers.clear(); frames.clear(); },
    pane(id = 'pane-A', hostID = 'host-A') {
      server.set(bound(hostID, id), [80, 24]);
      const p = Object.create(TerminalPane.prototype);
      const term = { cols: 80, rows: 24, parsed: [], reset: noop, scrollToTop: noop, dispose: noop,
        resize(cols, rows) { this.cols = cols; this.rows = rows; },
        write(bytes, cb) { parsers.push(() => { if (bytes.length) this.parsed.push({ text: new TextDecoder().decode(bytes), grid: [this.cols, this.rows] }); cb?.(); }); },
      };
      Object.assign(p, {
        id, key: `terminal:${id}`, hostID, info: { id, ws: 'ws', alive: true },
        host: { offsetWidth: 800, offsetHeight: 240, isConnected: true, append: noop }, el: { offsetParent: null, remove: noop },
        term, opened: true, released: false, syncing: true, wheelFrame: { pending: false },
        mask: { restart: noop, scroll: noop, dispose: noop },
        update: noop, showBanner: noop, refreshLinkNotice: noop, updateSshDrop: noop,
        alignComposerToGrid: noop, reattachWebgl: noop, syncFont: noop, setNewOutput: noop, setTopNote: noop,
        fanOut: noop, cwdSoon: noop, observeStartup: noop, showResync: noop,
        inputHold: { drop: noop }, cancelCwdObservation: noop, endPointerDrag: noop, dropWebgl: noop,
      });
      p.blocks = { feed: (b, cb) => p.write(b, cb), reset: noop, onSnapshot: noop };
      // makeTerm's DOM construction is a seam; keep its geometry reset and the
      // actual production TermFlow callbacks for release/revive tests.
      const initialTerm = term;
      p.makeTerm = () => {
        const fresh = p.term === initialTerm ? initialTerm : { ...initialTerm, parsed: [] };
        p.term = fresh; p.geometry = null; p.fontMeasurementPending = false;
        p.fit = { proposeDimensions: () => ({ cols: p.host.offsetWidth / 10, rows: p.host.offsetHeight / 10 }),
          fit: () => p.term.resize(p.host.offsetWidth / 10, p.host.offsetHeight / 10) };
        if (terminalFactory) Object.assign(p, terminalFactory(p));
        if (p.term.onResize) initResize.call(p);
        initFlow.call(p);
        p.released = false;
      };
      p.makeTerm();
      panes.add(p);
      p.connect();
      return p;
    },
    ready(p, { cols = 80, rows = 24, resume = false, offset = 0, end = 0, sizes = [], outputEndSupported = true } = {}) {
      const ws = p.sock.ws;
      if (ws.readyState === 0) ws.open();
      ws.message({ type: 'snapshot', cols, rows, offset, end, prefix: 0, resume, sizes, outputEndSupported });
      h.parse(); h.frame(); h.parse();
      return ws;
    },
  };
  return h;
}
