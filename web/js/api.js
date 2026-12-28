// HTTP + WebSocket client for loomd (docs/api.md). Auth is the HttpOnly
// `loom_<port>` session cookie (a random id, never the token) set by
// GET /?t=<token>; it rides along on same-origin fetch and WebSocket upgrades.
// No periodic polling (v1.7): the connection state comes from request results
// and the long-lived sockets.
import { terminalFocus } from './terminal-focus.js';
import { keyHeaders, keyURL } from './page-key.js';
import { bus, paintTimes } from './util.js';
import { linkState, linkUnknown, waitLinkLive } from './link.js';
import { MAX_RECONNECT_FAILURES, STABLE_CONNECTION_MS, ReconnectCycle, connectionSummary } from './reconnect-policy.js';
import { ApiError, HostError, activeHostID, clientFor, hostDirectory, pageHostID } from './host-client.js';
import { clearAuthFailed, reportUnauthorized } from './host-auth.js';
import { isDiskCode } from './disk-banner-model.js';
import { pageZone } from './tz.js';
import { readRepoStream } from './repo-import-model.js';
import { waitingSeenRead } from './waiting-seen-reads.js';
export { ApiError, HostError };
import { setUserZone, userZone } from './time-text.js';
// FT73-03: callers put e.message into their own sentence ("读取任务改动失败：…"),
// so the toast cannot see the error. It asks which requests failed with that
// message in the last FAILURE_MS and puts their method and path into 复制.
const FAILURE_MS = 15000;
const failures = [];
function noted(e) {
  failures.push({ message: e.message, detail: e.request, at: Date.now() });
  if (failures.length > 20) failures.shift();
  return e;
}
export function failureDetails(text, now = Date.now()) {
  const out = [];
  for (const f of failures) if (now - f.at < FAILURE_MS && f.message && text.includes(f.message) && !out.includes(f.detail)) out.push(f.detail);
  return out;
}

// ---------- connection state ----------
let fetchDown = false;
// BG102-01: whether loomd has proved reachable from this page yet.
let answered = false; // a GET got a response (boot's first requests are GETs)
let opened = false;   // a LiveSocket opened
function noteAnswer() { if (!answered) { answered = true; updateConn(); } }
const sockets = new Set(); // every LiveSocket currently alive; only `core` ones drive the loomd connection state
// Feeds of the window socket that are core too (the Agent events, OR-014):
// {state, message, nextDelay, cycle} like a LiveSocket. A feed loomd ended
// ('gone', 'unavailable') counts as stopped: its data no longer arrives.
const coreFeeds = new Set();
let connState = 'connecting'; // until loomd has answered (BG102-01)
let connDetail = { state: 'connecting', failures: 0, max: MAX_RECONNECT_FAILURES, delay: 0, message: '' };
export const connection = () => connState;
export const connectionDetail = () => connDetail;

function refreshConnection() {
  // Feature sockets (watch, automation …) report in their own feature.
  const core = [...sockets, ...coreFeeds].filter((s) => s.core && (!s.client || s.client.hostID === activeHostID())).map((s) => ({
    state: s.state, recovering: !!s.recovering, failures: s.cycle?.failures || 0, maxFailures: s.cycle?.maxFailures || 0, message: s.message, nextDelay: s.nextDelay,
  }));
  const next = connectionSummary(core, { fetchDown, answered, opened });
  const { state } = next;
  if (JSON.stringify(next) === JSON.stringify(connDetail)) return;
  connDetail = next;
  connState = state;
  bus.emit('conn', state);
}
function updateConn() { refreshConnection(); }

// The focused host changed: its sockets are the ones that count, and a failed
// request reported against the host just left is not this host's state.
bus.on('host', () => { fetchDown = false; updateConn(); });
// events.js: a core feed joins (on) or leaves the connection state; call
// again after its state changed.
export function coreFeedState(feed, on = true) {
  if (on) coreFeeds.add(feed); else coreFeeds.delete(feed);
  refreshConnection();
}

// Run fn only when a link that was actually lost comes back, not on the
// ordinary ok → connecting → ok transition a workspace switch causes (new
// sockets still connecting have no delay and no failure message). Feature
// reads that only need to be refreshed after an outage use this instead of
// listening to every 'conn' event.
export function onLinkRecovery(fn) {
  let lost = false;
  bus.on('conn', (state) => {
    const detail = connectionDetail();
    if (state === 'down' || state === 'stopped' || state === 'waiting' ||
        (state === 'retry' && (detail.delay > 0 || detail.message))) {
      lost = true;
      return;
    }
    if (state === 'ok' && lost) { lost = false; fn(); }
  });
}

// Reset every live socket's failure budget and start one new attempt. In the
// Mac shell the caller also asks the native tunnel to reconnect; sockets stay
// in waiting-host until the shell reports a live link. Rapid repeated clicks
// find the socket already connecting/open and do not open a second one.
export function closeAllSockets() {
  for (const s of [...sockets]) s.close();
}

// A host left the page's host list: close everything it has open. Nothing can
// reach it again until the shell lists it; a stale socket would only retry.
export function closeHostSockets(hostID) {
  for (const s of [...sockets]) if (s.client?.hostID === hostID) s.close();
}

export function retryAllSockets() {
  fetchDown = false;
  let started = false;
  for (const s of sockets) if (s.retry()) started = true;
  updateConn();
  return started;
}

// A controlled native outage pauses page sockets without spending their
// budget. When the Mac reports the link live again it is a recovery boundary:
// a waiting socket makes its next attempt, and a socket whose own three
// attempts ran out starts a fresh round. Both measured the same outage, so a
// recovered tunnel must not leave the page stopped until a manual click.
// RTT-only link events are not transitions and change nothing here.
bus.on('link', () => {
  for (const s of sockets) {
    // Each socket compares with its own host's state at the previous link
    // event: only that host's unknown→live transition resumes it.
    const paused = s._hostPaused();
    const resumed = s.hostWasDown && !paused;
    s.hostWasDown = paused;
    if (paused) s._hostLost();
    else if (resumed) s._hostResumed();
  }
});

if (typeof window !== 'undefined') {
  window.addEventListener('pagehide', () => { for (const s of [...sockets]) s.close(); });
}

// W6: a request on a half-dead link used to wait forever. A page can only judge
// reads and writes differently.
//  - A GET is idempotent. It must get response headers within 15 s (a slow
//    server still answers with headers first; a lost request never does) and
//    is retried once on a fresh request. After the headers the body is not cut
//    by total time: a transcript, file or download legitimately takes minutes.
//    Only 30 s without one new byte counts as a stall.
//  - Every other method is never aborted by the page and never repeated. It
//    may already be applied and may run long (dependency install, creating a
//    worktree, fork, a big upload), so reporting 「failed」 while the server
//    goes on would mislead. A dead transport ends fetch by itself through the
//    tunnel keepalive.
// The GETs the Mac proxy exempts from its own 15 s header deadline because they
// wait on business work (docs/api.md D41: multi-repo Git, scans, the file
// system; internal/desktop/timeout.go slowResponse) use the longer window, so
// the page shows the server's answer (git status: 20 s per root, then a 200
// with timedOut) instead of cutting the work off and repeating it. Of the
// namespaces D41 exempts wholesale only the endpoints that really wait are
// listed here: the terminal, agent, task, checkpoint, workspace and editor
// URL reads answer from memory, a state file, ptyd (at most 5 s to say hello
// and 5 s to start) or 2.5 s of git per root, so they keep the 15 s window.
export const REQUEST_TIMEOUT_MS = 15000;
export const READ_IDLE_MS = 30000;
export const SLOW_READ_TIMEOUT_MS = 120000;
const SLOW_READ = { timeoutMs: SLOW_READ_TIMEOUT_MS };

// AbortSignal.any() is not available in every WKWebView the Mac shell embeds;
// the fallback keeps the caller's abort and ours as one signal.
function anySignal(signals) {
  if (typeof AbortSignal.any === 'function') return { signal: AbortSignal.any(signals), cleanup: null };
  const ctl = new AbortController();
  const pairs = [];
  for (const s of signals) {
    if (s.aborted) { ctl.abort(s.reason); break; }
    const onAbort = () => ctl.abort(s.reason);
    s.addEventListener('abort', onAbort, { once: true });
    pairs.push([s, onAbort]);
  }
  return {
    signal: ctl.signal,
    cleanup: () => { for (const [s, fn] of pairs) s.removeEventListener('abort', fn); pairs.length = 0; },
  };
}

// The page gave up on one GET attempt: no headers in time, or the body went
// quiet. Never leaves this module; req() retries it once or turns it into an
// ApiError.
class ReadStall extends Error {
  constructor(phase) { super(phase); this.phase = phase; }
}

// In-flight dedupe for idempotent reads: a burst (an Agent event and a
// sidebar/tab reaction in the same frame) asks for the same URL once. A
// caller-supplied signal opts out, because its abort must not cancel another
// caller's read.
const inflightReads = new Map();
function dedupeRead(key, run) {
  const pending = inflightReads.get(key);
  if (pending) return pending;
  const p = run();
  inflightReads.set(key, p);
  const done = () => { if (inflightReads.get(key) === p) inflightReads.delete(key); };
  p.then(done, done);
  return p;
}

// One GET attempt on one host: headers within timeoutMs, then a body that keeps moving.
async function readOnce(hostClient, path, init, signal, timeoutMs, idleMs) {
  const ctl = new AbortController();
  const merged = signal ? anySignal([signal, ctl.signal]) : null;
  const call = merged ? merged.signal : ctl.signal;
  let phase = '', timer;
  const arm = (ms, why) => {
    clearTimeout(timer);
    timer = setTimeout(() => { phase = why; ctl.abort(); }, ms);
  };
  arm(timeoutMs, 'headers');
  try {
    let res;
    try {
      res = await hostClient.fetch(path, { ...init, signal: call });
    } catch (e) {
      if (phase) throw new ReadStall(phase);
      throw e;
    }
    if (hostClient.hostID === activeHostID()) noteAnswer();
    arm(idleMs, 'idle');
    try {
      if (!res.body?.getReader) return { res, text: await res.text() };
      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      let text = '';
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        text += decoder.decode(value, { stream: true });
        arm(idleMs, 'idle');
      }
      return { res, text: text + decoder.decode() };
    } catch (e) {
      if (phase) throw new ReadStall(phase);
      throw e;
    }
  } finally { clearTimeout(timer); merged?.cleanup?.(); }
}

// A host's transport went away or came back. A background host's failure is
// not the status of the host on screen.
function transportDown(hostClient) { if (hostClient.hostID === activeHostID()) { fetchDown = true; updateConn(); } }
function transportUp(hostClient) { if (fetchDown && hostClient.hostID === activeHostID()) { fetchDown = false; updateConn(); } }

// N11 / MAC-04: while the Mac shell reports the dev-machine link as not live,
// the page stays readable but sends no writes. A write queued behind a dead
// tunnel used to fail late or land after the reconnect; it now fails at once
// with a sentence the caller shows (terminal input, Agent messages, actions).
export const LINK_WRITE_REFUSED = '与远程的连接正在恢复，这次操作没有发送；恢复后请重试';
export const LINK_WAIT_EXPIRED = '与远程的连接 20 秒内没有恢复，这次没有发送；原文已保留，可以重试';
export const writesPaused = (hostID = activeHostID()) => linkState(hostID) !== null && linkUnknown(hostID);

// waitLink (ms): a whole message waits that long for the link instead of
// failing at once (FT37-01). attempt: the message's id for loomd's
// duplicate check; callers may reuse it only after a proven notSent result.
async function request(hostClient, method, path, body, { quiet = false, signal = null, timeoutMs = REQUEST_TIMEOUT_MS, idleMs = READ_IDLE_MS, retryRead = true, waitLink = 0, attempt = '', headers = null, conditional = null, onDispatch = null } = {}) {
  const idempotent = method === 'GET';
  if (!idempotent && signal?.aborted) throw Object.assign(new ApiError(0, '已取消，没有发送', null), { notSent: true });
  if (!idempotent && writesPaused(hostClient.hostID)) {
    if (!waitLink) throw Object.assign(new ApiError(0, LINK_WRITE_REFUSED, null), { notSent: true });
    if (!(await waitLinkLive(waitLink, signal, hostClient.hostID))) throw Object.assign(new ApiError(0, signal?.aborted ? '已取消，没有发送' : LINK_WAIT_EXPIRED, null), { notSent: true });
  }
  const run = async () => {
    const multipart = typeof FormData !== 'undefined' && body instanceof FormData;
    const raw = multipart || typeof Blob !== 'undefined' && body instanceof Blob;
    let init;
    try { init = {
      method,
      credentials: 'same-origin',
      headers: keyHeaders(body !== undefined && !multipart || attempt || headers || conditional?.etag
        ? { ...(body !== undefined && !multipart ? { 'Content-Type': raw ? body.type || 'application/octet-stream' : 'application/json' } : {}), ...(attempt ? { 'X-Loom-Attempt': attempt } : {}), ...(headers || {}), ...(conditional?.etag ? { 'If-None-Match': conditional.etag } : {}) }
        : undefined), // a multipart body keeps the boundary the browser sets
      body: body !== undefined ? (raw ? body : JSON.stringify(body)) : undefined,
    }; } catch (e) { if (!idempotent) e.notSent = true; throw e; }
    let res, text, dispatched = false;
    try {
      if (idempotent) {
        const started = performance.now();
        let attempts = 0;
        for (let attempt = 0; ; attempt++) {
          attempts++;
          try {
            ({ res, text } = await readOnce(hostClient, path, init, signal, timeoutMs, idleMs));
            break;
          } catch (e) {
            if (!(e instanceof ReadStall)) throw e;
            if (attempt === 0 && retryRead) continue; // one retry on a fresh request unless the caller requires manual retry
            transportDown(hostClient);
            const retried = attempts > 1 ? '，已重试一次' : '';
            const failure = new ApiError(0, e.phase === 'headers'
              ? `请求超时（${Math.round(timeoutMs / 1000)} 秒内没有收到响应${retried}）`
              : `响应中断（${Math.round(idleMs / 1000)} 秒没有收到新数据${retried}）`, null, `${method} ${path}`);
            failure.phase = e.phase;
            failure.attempts = attempts;
            failure.elapsedMs = Math.max(0, Math.round(performance.now() - started));
            throw noted(failure);
          }
        }
      } else {
        if (signal?.aborted) throw Object.assign(new ApiError(0, '已取消，没有发送', null), { notSent: true });
        onDispatch?.();
        dispatched = true;
        res = await hostClient.fetch(path, { ...init, signal });
        text = await res.text();
      }
    } catch (e) {
      if (!idempotent && !dispatched) e.notSent = true;
      if (!idempotent && dispatched && !e.notSent) e.mayHaveBeenDelivered = true;
      if (dispatched && res?.status && !e.status) e.status = res.status;
      if (e.notSent) throw e;
      if (e instanceof ApiError) throw e;
      // A caller-cancelled request is not a loomd outage, and an unknown or
      // offline host is a routing fact (host_unknown / host_offline), not a drop.
      if (e instanceof HostError) throw e;
      if (e?.name === 'AbortError') {
        if (dispatched) e.mayHaveBeenDelivered = true;
        throw e;
      }
      transportDown(hostClient);
      throw noted(Object.assign(new ApiError(res?.status || 0, '无法连接 Argo', null, `${method} ${path}`), dispatched ? { mayHaveBeenDelivered: true } : {}));
    }
    transportUp(hostClient);
    // Opt-in conditional reads expose response metadata; every existing
    // caller still gets its JSON value and treats an unexpected 304 as an error.
    const etag = res.headers?.get?.('ETag') || '';
    if (conditional && res.status === 304) {
      clearAuthFailed(hostClient.hostID);
      return { notModified: true, etag, data: null };
    }
    let data = null;
    try { data = text ? JSON.parse(text) : null; } catch { data = null; }
    if (!res.ok) {
      const e = refusal(res.status, data, `${method} ${path}`, hostClient.hostID);
      const msg = e.message;
      // Only the page's own daemon asks for its access token. A dev machine's
      // refusal is a pairing problem for that host, shown on its row (M1).
      if (res.status === 401) reportUnauthorized(hostClient.hostID, pageHostID(), { remoteHeader: res.headers?.get?.('X-Loom-Remote-Host') || null });
      else clearAuthFailed(hostClient.hostID);
      if (!quiet) console.debug('api', method, path, res.status, msg);
      e.remoteHost = res.headers?.get?.('X-Loom-Remote-Host') || null;
      if (!idempotent) {
        if (data?.notSent === true) e.notSent = true;
        else e.mayHaveBeenDelivered = true;
      }
      throw e;
    }
    clearAuthFailed(hostClient.hostID);
    return conditional ? { notModified: false, etag, data } : data;
  };
  // The same URL on two hosts is two reads.
  const readKey = `${hostClient.hostID} ${method} ${path}${conditional ? ` conditional:${conditional.etag || ''}` : ''}`;
  return idempotent && !signal ? dedupeRead(readKey, run) : run();
}
// loomd's error answer (status, apierr body) as the ApiError a caller gets;
// also the create socket's error frame (N8), so both say the same.
function refusal(status, data, request, hostID) {
  // FT47-02: a write the disk refused raises one banner per mount
  // (disk-banner.js); the caller still gets the error.
  if (isDiskCode(data?.code)) bus.emit('disk-refused', data, hostID);
  return noted(new ApiError(status, data?.error || `请求失败（HTTP ${status}）`, data, request));
}

export const qs = (o) => {
  const query = new URLSearchParams();
  for (const [key, value] of Object.entries(o)) {
    if (value === undefined || value === null) continue;
    for (const item of Array.isArray(value) ? value : [value]) query.append(key, item);
  }
  return query.toString();
};
const enc = encodeURIComponent;

// Every answer about the user's zone (US-07) is the zone page times cut days
// in (FT44-02); a change repaints the times already on screen.
function noteZone(info) {
  if (info?.timezone && info.timezone !== userZone()) {
    setUserZone(info.timezone);
    paintTimes();
  }
  return info;
}

async function repositoryStream(hostClient, method, path, body, { signal, onEvent } = {}) {
  if (method !== 'GET' && writesPaused(hostClient.hostID)) throw new ApiError(0, LINK_WRITE_REFUSED, null);
  const res = await hostClient.fetch(path, { method, credentials: 'same-origin', signal,
    headers: keyHeaders({ Accept: 'application/x-ndjson', ...(body ? { 'Content-Type': 'application/json' } : {}) }),
    ...(body ? { body: JSON.stringify(body) } : {}) });
  if (!res.ok) { const data = await res.json(); throw refusal(res.status, data, `${method} ${path}`, hostClient.hostID); }
  return readRepoStream(res.body.getReader(), onEvent);
}
// A CLI can ask HC for colors before its first viewer opens. Subscribe to
// the page palette without importing the settings store back into the client.
let terminalPalette;
bus.on('term-scheme', ({ foreground: fg, background: bg, cursor }) => { terminalPalette = { fg, bg, cursor }; });

// One method table per host client. The body below keeps its original
// indentation so the table itself reads as before.
export function createApi(hostClient) {
  const req = (method, path, body, options) => request(hostClient, method, path, body, options);
  // Shallow-clone conditional response envelopes so dedupeRead callers do not
  // share mutable `{ notModified, etag, data }` wrappers when seen receipts apply.
  const cloneEnvelope = (value) => (value && typeof value === 'object' && 'notModified' in value ? { ...value } : value);
  // Seen writes may still fail. Whenever a pending seen receipt overlaps a
  // conditional listing read, drop the server's pre-seen ETag and clone `data`
  // before mutating so a later recovery GET never validates a stale 304.
  const conditionalSeenData = (value) => {
    if (!value || typeof value !== 'object' || !('notModified' in value)) return value;
    value.etag = '';
    if (value.notModified) return [];
    value.data = structuredClone(value.data || []);
    return value.data;
  };
  const withDisplay = body => {
    // The local daemon serves the page. A separately updated remote daemon
    // may still reject unknown fields in its launch requests.
    if (!terminalPalette || body.display || (hostClient.hostID !== pageHostID()
      && !hostDirectory().get(hostClient.hostID)?.capabilities.includes('terminal.display'))) return body;
    return { ...body, display: terminalPalette };
  };
  const pasteImage = (blob, options) => req('POST', '/api/paste-image', blob, options);
  const launchRequest = async (path, body, options) => {
    const images = options?.openingImages;
    if (body?.awaitViewer || images?.length) {
      const { capabilities } = await req('GET', '/api/health', undefined, { quiet: true });
      if (body?.awaitViewer && !capabilities?.includes('agents.await-viewer')) throw new ApiError(409, '此服务不支持等待终端页面就绪，未发起启动或结束旧CLI；请升级配套Argo后重试。', null);
      if (images?.length) {
        if (!capabilities?.includes('agents.opening-images')) throw new ApiError(409, '当前主机不支持首条消息带图。请更新主机端 Argo，或移除图片后启动。', null);
        for (const image of images) {
          if (image.path) continue;
          const uploaded = await pasteImage(image.file, options);
          if (!uploaded?.path) throw Error('上传没有返回图片路径');
          image.path = uploaded.path;
        }
        body = { ...body, images: images.map(img => img.path) };
      }
    }
    return req('POST', path, body, options);
  };
  // These methods are explicit page actions that may create a managed CLI.
  // The server resolves the trusted target engine; only Codex waits. A
  // dismissal, an existing terminal attach and queue resume never opt in.
  const pageLaunch = (path, body) => launchRequest(path, body?.dismiss ? body : { ...body, awaitViewer: true });
  return {
  artifacts: (ws, run, { signal } = {}) => req('GET', `/api/artifacts?${qs({ ws, run })}`, undefined, { ...SLOW_READ, signal }),
  // FT71-01: {ref, source, label} a branch comparison uses without a base
  reviewDefaultBase: (ws, repo) => req('GET', `/api/review/default-base?${qs({ ws, repo })}`, undefined, { quiet: true }),
  reviewSent: (ws, run) => req('GET', `/api/review/sent?${qs({ ws, run })}`, undefined, { quiet: true }),
  reviewAgentRepos: (ws, run, signal) => req('GET', `/api/review/agent-repos?${qs({ ws, run })}`, undefined, { signal, quiet: true }),
  reviewFiles: (params, signal) => req('GET', `/api/review/files?${qs(params)}`, undefined, { signal, quiet: true }),
  reviewViewed: (scope, signal) => req('GET', `/api/review/viewed?${qs(scope)}`, undefined, { signal, quiet: true }),
  setReviewViewed: data => req('POST', '/api/review/viewed', data),
  reviewNotes: (scope, signal) => req('GET', `/api/review/notes?${qs(scope)}`, undefined, { signal, quiet: true }),
  reviewNote: (ws, id, signal) => req('GET', `/api/review/notes/${enc(id)}?${qs({ ws })}`, undefined, { signal, quiet: true }),
  addReviewNote: data => req('POST', '/api/review/notes', data),
  updateReviewNote: (id, data) => req('PUT', `/api/review/notes/${enc(id)}`, data),
  deleteReviewNote: (ws, id) => req('DELETE', `/api/review/notes/${enc(id)}?${qs({ ws })}`),
  replyReviewNote: (id, data) => req('POST', `/api/review/notes/${enc(id)}/reply`, data),
  sendReviewNotes: data => req('POST', '/api/review/notes/send', data),
  confirmReviewSend: data => req('POST', '/api/review/notes/send/confirm', data),
  reviewMrOpen: (data, signal) => req('POST', '/api/review/mr/open', data, { signal, quiet: true }),
  reviewPatch: (params, signal) => req('GET', `/api/review/patch?${qs(params)}`, undefined, { signal, quiet: true }),
  reviewLoose: (ws, run) => req('GET', `/api/review/agent-loose?${qs({ ws, run })}`, undefined, { quiet: true }),
  reviewLooseDelete: (ws, run, name) => req('POST', '/api/review/agent-loose/delete', { ws, run, name }),
  channels: () => req('GET', '/api/channels', undefined, { quiet: true }),
  openChannel: (params) => req('POST', '/api/channels/open', params, SLOW_READ),
  updateChannel: (name, params) => req('PUT', `/api/channels/${enc(name)}`, params, SLOW_READ),
  openDeviceBridge: (name, tcp = null) => req('POST', '/api/channels/bridge/open', { name, ...(tcp === null ? { autoTCP: true } : { tcp }) }, SLOW_READ),
  closeChannel: (name) => req('POST', '/api/channels/close', { name }),
  health: (options = {}) => req('GET', '/api/health', undefined, options),
  healthRetry: (component, key) => req('POST', '/api/health/retry', { component, key }),
  retryDependency: (name) => req('POST', `/api/dependencies/${enc(name)}/retry`),
  hostResources: () => req('GET', '/api/host/resources', undefined, { quiet: true, ...SLOW_READ }),
  // U164 machine monitor: the current reading plus the minute points after `since` (ms).
  // U166 resources tab: this host's Loom processes by workspace.
  hostProcesses: () => req('GET', '/api/host/processes', undefined, { quiet: true }),
  // FT25-01: `step` (seconds) asks for buckets, e.g. 300 for 6 / 24 hours.
  hostMetrics: (since, step) => req('GET', `/api/host/metrics${since || step ? `?${qs({ since, step })}` : ''}`, undefined, { quiet: true }),
  // R9: managed device-bridge tools (adb / built-in iOS usbmux) status + self-update.
  deviceTools: () => req('GET', '/api/device-tools', undefined, { quiet: true, ...SLOW_READ }),
  updateDeviceTools: (id) => req('POST', '/api/device-tools/update', id ? { id } : undefined),
  configureDeviceTool: (body) => req('PUT', '/api/device-tools/config', body),
  debateSettings: () => req('GET', '/api/review-debates/settings'),
  setDebateSettings: (body) => req('PUT', '/api/review-debates/settings', body),
  reviewDebates: (ws) => req('GET', `/api/workspaces/${enc(ws)}/review-debates`),
  startReviewDebate: (ws, body) => req('POST', `/api/workspaces/${enc(ws)}/review-debates`, body),
  setDebateBrief: (ws, id, brief) => req('PUT', `/api/workspaces/${enc(ws)}/review-debates/${enc(id)}/brief`, { brief }),
  debateAction: (ws, id, action, body = {}) => req('POST', `/api/workspaces/${enc(ws)}/review-debates/${enc(id)}/${enc(action)}`, body),
  automationSettings: () => req('GET', '/api/automation/settings'),
  updateAutomationSettings: (body) => req('PUT', '/api/automation/settings', body),
  // D80: one block (seq) or a whole terminal (no seq) handed to failure feedback → {terminal, all, blocks}
  automationHandoff: (terminal) => req('GET', `/api/automation/handoff?${qs({ terminal })}`),
  setAutomationHandoff: (terminal, seq, on) => req('PUT', '/api/automation/handoff', { terminal, seq: seq || 0, on }),
  handOffAutomationNotice: (id) => req('POST', `/api/automation/notices/${encodeURIComponent(id)}/handoff`),
  scheduledTasks: () => req('GET', '/api/scheduled/tasks'),
  createScheduledTask: (body) => req('POST', '/api/scheduled/tasks', body),
  updateScheduledTask: (id, body) => req('PUT', `/api/scheduled/tasks/${enc(id)}`, body),
  deleteScheduledTask: (id) => req('DELETE', `/api/scheduled/tasks/${enc(id)}`),
  restoreScheduledTask: (id) => req('POST', `/api/scheduled/tasks/${enc(id)}/restore`),
  runScheduledTask: (id) => req('POST', `/api/scheduled/tasks/${enc(id)}/run`),
  precheckScheduledTask: (id) => req('POST', `/api/scheduled/tasks/${enc(id)}/precheck`),
  precheckSchedule: (body) => req('POST', '/api/scheduled/precheck', body),
  scheduledRuns: (id, limit) => req('GET', `/api/scheduled/tasks/${enc(id)}/runs?${qs({ limit })}`),
  scheduledRun: (id) => req('GET', `/api/scheduled/runs/${enc(id)}`),
  previewSchedule: (cron) => req('POST', '/api/scheduled/preview', { cron }),
  // v1.39 off-machine notifications
  notifyTargets: ({ signal } = {}) => req('GET', '/api/notify/targets', undefined, { signal }),
  updateNotifyTargets: (body) => req('PUT', '/api/notify/targets', body),
  testNotifyTarget: (id) => req('POST', `/api/notify/targets/${enc(id)}/test`),
  restoreNotifyTarget: (id) => req('POST', `/api/notify/targets/${enc(id)}/restore`),
  notifyStatus: ({ signal } = {}) => req('GET', '/api/notify/status', undefined, { signal }),
  notifyPreview: (body, { signal } = {}) => req('POST', '/api/notify/preview', body, { signal }),
  // feat/notify-outbox: 逐条投递记录与手动重试（重试会再次向外部 webhook 发消息）。
  notifyHistory: (query = {}, { signal } = {}) => req('GET', `/api/notify/history?${qs(query)}`, undefined, { signal }),
  retryNotifyDelivery: (id) => req('POST', `/api/notify/history/${enc(id)}/retry`),
  // v1.46 daily review
  // tz reports the page's zone; loomd follows it unless Settings pins one (US-07).
  digest: (from, to, ws) => req('GET', `/api/digest?${qs({ from, to, ws, tz: pageZone() || undefined })}`, undefined, SLOW_READ),
  // feat/activity-timeline: 按需读取的跨 Agent 活动时间线（read 级）。
  activity: (query = {}, { signal } = {}) => req('GET', `/api/activity?${qs(query)}`, undefined, { signal }),
  timezone: () => req('GET', `/api/timezone?${qs({ tz: pageZone() || undefined })}`).then(noteZone),
  setTimezone: (manual) => req('PUT', '/api/timezone', { manual }).then(noteZone),
  digestSettings: () => req('GET', '/api/digest/settings'),
  updateDigestSettings: (body) => req('PUT', '/api/digest/settings', body),
  sendDigest: (body) => req('POST', '/api/digest/send', body || {}),
  setDigestBranch: (repo, branch) => req('PUT', '/api/digest/branch', { repo, branch }),
  perfDiag: (report) => req('POST', '/api/diag/perf', report), // 性能诊断 (perfdiag.js)
  projects: (options = {}) => req('GET', '/api/projects', undefined, options),
  projectLayout: () => req('GET', '/api/project-layout'),
  setProjectPinned: (id, pinned, beforeId = '') => req('PUT', `/api/projects/${enc(id)}/pin`, { pinned, beforeId }),
  setWorkspacePinned: (id, pinned, beforeId = '') => req('PUT', `/api/workspaces/${enc(id)}/pin`, { pinned, beforeId }),
  createProject: (body) => req('POST', '/api/projects', body),
  importRepositories: (body) => req('POST', '/api/projects/import', body),
  cloneRepository: (body, options) => repositoryStream(hostClient, 'POST', '/api/repositories/clone', body, options),
  scanRepositories: (query, options) => repositoryStream(hostClient, 'GET', `/api/repositories/scan?${qs(query)}`, null, options),
  updateProject: (id, body) => req('PUT', `/api/projects/${enc(id)}`, body),
  deleteProject: (id) => req('DELETE', `/api/projects/${enc(id)}`),
  // v1.44 worktree management: list every Project or one Project, then remove
  // safe/forced worktrees and prune stale records.
  worktrees: (project, opts = {}) => req('GET', `/api/worktrees?${qs({ project })}`, undefined, { ...SLOW_READ, ...opts }),
  // featscan4 #5: read-only merge prediction and same-file warnings.
  worktreePrecheck: (project, base = '', options) => req('GET', `/api/worktrees/precheck?${qs({ project, base })}`, undefined, { ...SLOW_READ, ...options }),
  removeWorktree: (project, body) => req('POST', `/api/projects/${enc(project)}/worktrees/remove`, body),
  removeSafeWorktrees: (project, body) => req('POST', `/api/projects/${enc(project)}/worktrees/remove-safe`, body || {}),
  pruneWorktrees: (project, body) => req('POST', `/api/projects/${enc(project)}/worktrees/prune`, body || {}),
  // External worktrees (2026-11-10): explicit scan roots and one-worktree
  // visibility choices (hidden/shown/adopted).
  addWorktreeScanRoot: (project, path) => req('POST', `/api/projects/${enc(project)}/worktrees/scan-roots`, { path }),
  removeWorktreeScanRoot: (project, path) => req('POST', `/api/projects/${enc(project)}/worktrees/scan-roots/remove`, { path }),
  setExternalWorktree: (project, body) => req('POST', `/api/projects/${enc(project)}/worktrees/external`, body),
  workspaces: (options = {}) => req('GET', '/api/workspaces', undefined, options),
  createWorkspace: (body) => req('POST', '/api/workspaces', body),
  // POST-only selectedRoot is the canonical Project member identity.
  addProjectRoot: (id, path) => req('POST', `/api/projects/${enc(id)}/roots`, { path }),
  // One write for the whole batch; selectedRoots follows the order of paths.
  addProjectRoots: (id, paths) => req('POST', `/api/projects/${enc(id)}/roots`, { paths }),
  projectRootRemovalPlan: (id, path) => req('GET', `/api/projects/${enc(id)}/roots/remove-plan?${qs({ path })}`),
  removeProjectRoot: (id, path, plan) => req('POST', `/api/projects/${enc(id)}/roots/remove`, { path, plan }),
  updateWorkspace: (id, body) => req('PUT', `/api/workspaces/${enc(id)}`, body),
  setWorkspaceParent: (id, parentId) => req('PUT', `/api/workspaces/${enc(id)}/parent`, { parentId }),
  setWorkspaceNotify: (id, level) => req('PUT', `/api/workspaces/${enc(id)}/notify`, { level }),
  setWorkspaceStatus: (id, status) => req('PUT', `/api/workspaces/${enc(id)}/status`, { status }),
  // WN: 工作区详情——备注与链接（读取全文只在弹层打开时；列表只带 details 摘要）。
  workspaceNote: (id) => req('GET', `/api/workspaces/${enc(id)}/notes`, undefined, { quiet: true }),
  setWorkspaceNote: (id, text, revision) => req('PUT', `/api/workspaces/${enc(id)}/notes`, { text }, { headers: { 'If-Match': revision } }),
  workspaceLinks: (id) => req('GET', `/api/workspaces/${enc(id)}/links`, undefined, { quiet: true }),
  addWorkspaceLink: (id, body, revision) => req('POST', `/api/workspaces/${enc(id)}/links`, body, { headers: { 'If-Match': revision } }),
  removeWorkspaceLink: (id, linkId, revision) => req('DELETE', `/api/workspaces/${enc(id)}/links/${enc(linkId)}`, undefined, { headers: { 'If-Match': revision } }),
  consults: (id) => req('GET', `/api/workspaces/${enc(id)}/consults`, undefined, { quiet: true }),
  createConsult: (id, body) => req('POST', `/api/workspaces/${enc(id)}/consults`, body),
  addConsultReply: (id, consult, run, question) => req('POST', `/api/workspaces/${enc(id)}/consults/${enc(consult)}/targets/${enc(run)}/replies`, { question }),
  updateConsultReply: (id, consult, run, reply, body) => req('PATCH', `/api/workspaces/${enc(id)}/consults/${enc(consult)}/targets/${enc(run)}/replies/${enc(reply)}`, body),
  // FT15-01: plan is the delete-plan token the user confirmed; close ends
  // the terminals still running in the workspace.
  deletePlan: (id) => req('GET', `/api/workspaces/${enc(id)}/delete-plan`),
  deleteWorkspace: (id, { plan, close = false }) => req('DELETE', `/api/workspaces/${enc(id)}?${qs({ plan, close: close ? 1 : undefined })}`),
  deletedWorkspaces: () => req('GET', '/api/workspaces/deleted'),
  restoreWorkspace: (name) => req('POST', `/api/workspaces/deleted/${enc(name)}/restore`),
  // unowned: also the listeners of no terminal (FT57-03; the open popover).
  workspacePorts: (id, unowned = false, options = {}) => req('GET', `/api/workspaces/${enc(id)}/ports${unowned ? '?unowned=1' : ''}`, undefined, { quiet: true, ...options }),
  // FT28-03: every device's latest synced layout of a workspace.
  workspaceLayouts: (id) => req('GET', `/api/workspaces/${enc(id)}/layouts`, undefined, { quiet: true }),
  saveWorkspaceLayout: (id, device, body) => req('PUT', `/api/workspaces/${enc(id)}/layouts/${enc(device)}`, body, { quiet: true }),
  // v1.43 worktree initialisation and port segments
  worktreeSetup: (repo) => req('GET', `/api/worktree-setup?${qs({ repo })}`),
  saveWorktreeSetup: (body) => req('PUT', '/api/worktree-setup', body),
  worktreeSetupStatus: (path) => req('GET', `/api/worktree-setup/status?${qs({ path })}`, undefined, { quiet: true }),
  runWorktreeSetup: (path) => req('POST', '/api/worktree-setup/run', { path }),
  worktreeSetupHint: (path) => req('GET', `/api/worktree-setup/hint?${qs({ path })}`, undefined, { quiet: true }),
  worktreeSetupHintOff: (path) => req('POST', '/api/worktree-setup/hint/off', { path }),
  // v1.31 workspace checkpoints
  checkpoints: (ws) => req('GET', `/api/checkpoints?${qs({ ws })}`),
  createCheckpoint: (ws, body) => req('POST', `/api/checkpoints?${qs({ ws })}`, body || {}),
  updateCheckpointNote: (ws, id, note) => req('PUT', `/api/checkpoints/${enc(id)}/note?${qs({ ws })}`, { note }),
  checkpointPlan: (ws, id, body) => req('POST', `/api/checkpoints/${enc(id)}/plan?${qs({ ws })}`, body || {}),
  restoreCheckpoint: (ws, id, body) => req('POST', `/api/checkpoints/${enc(id)}/restore?${qs({ ws })}`, body || {}),
  compareCheckpoint: (ws, id, body) => req('POST', `/api/checkpoints/${enc(id)}/compare?${qs({ ws })}`, body || {}),
  checkpointDiff: (ws, id, body) => req('POST', `/api/checkpoints/${enc(id)}/diff?${qs({ ws })}`, body),
  pinCheckpoint: (ws, id, pinned) => req('PUT', `/api/checkpoints/${enc(id)}/pin?${qs({ ws })}`, { pinned }),
  removeCheckpointPath: (body) => req('POST', '/api/checkpoints/remove-path', body),
  gcRepo: (body) => req('POST', '/api/checkpoints/gc', body),
  checkpointUsage: (ws) => req('GET', `/api/checkpoints/usage?${qs({ ws })}`, undefined, { quiet: true }),
  pruneCheckpoints: (ws, body) => req('POST', `/api/checkpoints/prune?${qs({ ws })}`, body),
  // FT14-02 Settings › 数据与隐私: what is stored on this host (stat only)
  storage: () => req('GET', '/api/storage', undefined, { quiet: true, ...SLOW_READ }),
  cleanStorage: (id) => req('POST', `/api/storage/${enc(id)}/clean`),
  herdrCoreRuntime: () => req('GET', '/api/runtime/herdr-core', undefined, { quiet: true }),
  updateHerdrCoreRuntime: (body = {}) => req('POST', '/api/runtime/herdr-core/update', body),
  replySuggestionSettings: () => req('GET', '/api/settings/reply-suggestion', undefined, { quiet: true }),
  updateReplySuggestionSettings: (body = {}) => req('PUT', '/api/settings/reply-suggestion', body),
  importReplySuggestionLocal: () => req('POST', '/api/settings/reply-suggestion/import-local', {}),
  listReplySuggestionModels: (body = {}) => req('POST', '/api/settings/reply-suggestion/models', body),
  testReplySuggestionSettings: (body = {}) => req('POST', '/api/settings/reply-suggestion/test', body),
  argoRuntime: ({ check = false, quiet = true } = {}) => req('GET', `/api/runtime/argo${check ? '?check=1' : ''}`, undefined, check ? { ...SLOW_READ, quiet } : { quiet }),
  updateArgoRuntime: () => req('POST', '/api/runtime/argo/update', {}),
  checkpointSettings: (ws) => req('GET', `/api/checkpoints/settings${ws ? '?' + qs({ ws }) : ''}`),
  updateCheckpointSettings: (body) => req('PUT', '/api/checkpoints/settings', body),
  // repos: also the repositories one or two levels down (multi-select picker, D65).
  browse: (path, { repos = false, files = false } = {}) => req('GET', `/api/browse?${qs({ path, ...(repos ? { repos: '1' } : {}), ...(files ? { files: '1' } : {}) })}`, undefined, SLOW_READ),
  quickCommands: (projectId) => req('GET', `/api/quick-commands${projectId ? `?${qs({ projectId })}` : ''}`),
  createQuickCommand: (body) => req('POST', '/api/quick-commands', body),
  updateQuickCommand: (id, body) => req('PUT', `/api/quick-commands/${enc(id)}`, body),
  deleteQuickCommand: (id) => req('DELETE', `/api/quick-commands/${enc(id)}`),
  restoreQuickCommand: (body) => req('POST', '/api/quick-commands/restore', body),
  reorderQuickCommands: (body) => req('PUT', '/api/quick-commands/order', body),
  // FT131-03: what a directory zip would hold → {name, files, bytes, skipped, confirm}
  dirPlan: ({ ws, path, terminal }) => req('GET', `/api/download/dir/plan?${qs({ ws, path, terminal })}`, undefined, SLOW_READ),
  stat: (ws, path, signal) => req('GET', `/api/stat?${qs({ ws, path })}`, undefined, { signal, quiet: true, ...SLOW_READ }),
  sourceContent: (ws, path, signal, { conditional } = {}) => req('GET', `/api/files/text?${qs({ ws, path })}`, undefined, { signal, quiet: true, conditional }),
  saveSourceContent: (ws, path, text, revision) => req('PUT', `/api/files/text?${qs({ ws, path })}`, { text }, { headers: { 'If-Match': revision } }),
  indexSymbols: (ws, roots, q, signal) => req('GET', `/api/index/symbols?${qs({ ws, roots, q })}`, undefined, { signal, quiet: true }),
  indexDocument: (action, file, roots, text, signal) => {
    const { ws, path, line, column } = file;
    return req('POST', `/api/index/${action}?${qs({ ws, roots, path, line, column })}`, { text }, { signal, quiet: true });
  },
  codeSelection: (selection) => req('POST', '/api/ui/selection', selection, { quiet: true }),
  markdownContent: (ws, path, signal, { conditional } = {}) => req('GET', `/api/files/content?${qs({ ws, path })}`, undefined, { signal, quiet: true, ...(conditional ? { conditional } : {}) }),
  saveMarkdownContent: (ws, path, text, revision) => req('PUT', `/api/files/content?${qs({ ws, path })}`, { text }, { headers: { 'If-Match': revision } }),
  fileTree: (ws, path, signal) => req('GET', `/api/files/tree?${qs({ ws, path })}`, undefined, { signal }),
  fileSearch: (ws, path, q, mode, signal) => req('GET', `/api/files/search?${qs({ ws, path, q, mode })}`, undefined, { signal }),
  // Refresh bypasses the directory cache. An unchanged listing still costs no response body.
  fileQuickList: (ws, path, { refresh = false, signal, conditional } = {}) =>
    req('GET', `/api/files/search?${qs({ ws, path, mode: 'quick', refresh: refresh ? 1 : undefined })}`, undefined, { signal, conditional, ...SLOW_READ }),
  // TM-14: several paths in one request → {items: [{path, dir, size, mtime} | null]} in order
  // FT124-03: which parts of terminal lines internal/redact masks (UTF-16 ranges per line).
  redactSpans: (lines) => req('POST', '/api/redact/spans', { lines }, { quiet: true }),
  stats: (ws, paths, terminal, { signal = null } = {}) => req('GET', `/api/stats?${qs({ ws, ...(terminal ? { terminal } : {}), path: paths })}`, undefined, { quiet: true, signal, ...SLOW_READ }),
  gitStatus: (ws, roots, { signal = null } = {}) => req('GET', `/api/git/status?${qs({ ws, roots })}`, undefined, { quiet: true, signal, ...SLOW_READ }),
  abortPlan: (ws, root, kind) => req('GET', `/api/git/abort?${qs({ ws, root, kind })}`),
  abortGit: (ws, root, kind, backup) => req('POST', '/api/git/abort', { ws, root, kind, backup }),
  restoreAbortBackup: (ws, root, ref) => req('POST', '/api/git/abort/restore', { ws, root, ref }),
  gitObjects: (body) => req('POST', '/api/git/objects', body, { quiet: true, ...SLOW_READ }), // FT80-01
  indexStatus: (ws, roots) => req('GET', `/api/index/status?${qs({ ws, roots })}`, undefined, { quiet: true }),
  manualCodeContext: (run, ws, context, path) => req('POST', `/api/agents/${enc(run)}/ide/manual-context`, { ws, context, path }),
  terminals: (ws, context, opts) => waitingSeenRead(hostClient.hostID, async () => {
    const query = qs({ ws, context });
    return cloneEnvelope(await req('GET', `/api/terminals${query ? '?' + query : ''}`, undefined, opts));
  }, conditionalSeenData),
  allTerminals: (opts) => waitingSeenRead(hostClient.hostID, async () => cloneEnvelope(await req('GET', '/api/terminals', undefined, opts)), conditionalSeenData),
  terminalChat: (id, q = {}, signal = null) => req('GET', `/api/terminals/${enc(id)}/chat?${qs(q)}`, undefined, { quiet: true, signal }),
  terminalChatNavigation: (id, q = {}, signal = null) => req('GET', `/api/terminals/${enc(id)}/chat/navigation?${qs(q)}`, undefined, { quiet: true, signal }),
  terminalChatModels: (id, signal = null) => req('GET', `/api/terminals/${enc(id)}/chat/models`, undefined, { quiet: true, signal }),
  terminalModel: (id, body) => req('POST', `/api/terminals/${enc(id)}/model`, body),
  terminalDialog: (id, signal = null) => req('GET', `/api/terminals/${enc(id)}/dialog`, undefined, { quiet: true, signal }),
  terminalSuggestion: (id, signal = null, opts = null) => req('GET', `/api/terminals/${enc(id)}/suggestion${opts?.surface ? `?${qs({ surface: opts.surface })}` : ''}`, undefined, { quiet: true, signal }),
  answerTerminalDialog: (id, body, opts = {}) => req('POST', `/api/terminals/${enc(id)}/dialog`, body, opts),
  cancelTerminalDialog: (id, target = null) => req('POST', `/api/terminals/${enc(id)}/cancel-dialog`, target ? { target } : {}),
  terminalUserTurns: async (id, q = {}, { signal = null, conditional = null } = {}) => {
    const query = qs(q);
    const reply = cloneEnvelope(await req('GET', `/api/terminals/${enc(id)}/user-turns${query ? '?' + query : ''}`, undefined, { quiet: true, signal, conditional }));
    if (conditional && reply?.notModified && conditional.data !== undefined) reply.data = conditional.data;
    return reply;
  },
  agentApprovals: () => req('GET', '/api/agent-approvals', undefined, { quiet: true }),
  agentApproval: (id) => req('GET', `/api/agent-approvals/${enc(id)}`, undefined, { quiet: true }),
  terminal: (id, options = {}) => waitingSeenRead(hostClient.hostID, () => req('GET', `/api/terminals/${enc(id)}`, undefined, { quiet: true, ...options })),
  searchTerminals: (ws, q, { regex = false, caseSensitive = false, limit, scope, id, signal } = {}) =>
    req('GET', `/api/terminals/search?${qs({ ws, q, regex: regex ? '1' : '0', caseSensitive: caseSensitive ? '1' : '0', limit, scope, id })}`, undefined, { signal }),
  createTerminal: (body) => req('POST', '/api/terminals', withDisplay(body)),
  createTerminalIO: (body) => createTerminalIO(hostClient, withDisplay(body)), // N8: create + first io socket; {info, socket}
  deleteTerminal: (id, expected = null) => req('DELETE', `/api/terminals/${enc(id)}${expected ? '?' + qs({ kind: expected.kindKey || expected.kind, pid: expected.pid, start: expected.start, run: expected.run || undefined, orphan: expected.orphan ? 1 : undefined }) : ''}`),
  takeOverTerminal: (id, body) => pageLaunch(`/api/terminals/${enc(id)}/adopt`, body), // FT81-01
  renameTerminal: (id, title) => req('PUT', `/api/terminals/${enc(id)}`, { title }),
  terminalInput: (id, data, user = true, { signal = null } = {}) => req('POST', `/api/terminals/${enc(id)}/input`, { data, user }, { signal }),
  // A quick command: loomd refuses it while an Agent CLI's dialog could take
  // it (BG20-03); submit = Enter after the CLI's wait (ED-1). opts: {attempt,
  // waitLink} for a whole command (FT37-01, req).
  // Text the page writes on its own (writeTo). loomd refuses it for an Agent
  // terminal: messages to an Agent go through deliver (BG196-03).
  terminalWrite: (id, data, { signal = null, ...opts } = {}) => req('POST', `/api/terminals/${enc(id)}/input`, { data, program: true }, { ...opts, signal }),
  terminalQuick: async (id, data, submit, { target, images, source, ...opts } = {}) => {
    const receipt = await req('POST', `/api/terminals/${enc(id)}/input`, { data, ...(images?.length ? { images } : {}), submit, guard: true, ...(target ? { target } : {}), ...(source ? { source } : {}) }, opts);
    if (receipt?.ok !== true) throw Object.assign(new ApiError(200, '未收到有效投递回执', null), { mayHaveBeenDelivered: true });
    return receipt;
  }, // opts: {attempt, waitLink, signal, target, images, source}
  // 「现在压缩」 of a hand-started Claude Code / Codex: loomd re-checks idle, context, input box and dialog (409 + reason).
  compactTerminal: (id) => req('POST', `/api/terminals/${enc(id)}/compact`, {}),
  profiles: ({ rescan = false } = {}) => req('GET', rescan ? '/api/agents/profiles?rescan=1' : '/api/agents/profiles'),
  editProfile: (body) => req('POST', '/api/agents/profiles', body),
  agents: (ws, opts) => waitingSeenRead(hostClient.hostID, async () => cloneEnvelope(await req('GET', `/api/agents?${qs({ ws: ws || undefined, members: 'summary' })}`, undefined, opts)), conditionalSeenData),
  // FT33-01/FT21-01: who works in each checkout, and per CLI load and model; read once per ＋ menu.
  launchHints: (ws) => req('GET', `/api/agents/launch-hints?ws=${enc(ws)}`, undefined, { quiet: true }),
  createAgent: (body, options) => launchRequest('/api/agents', withDisplay(body), options),
  // FT72-02 pending launches (an Agent waiting for its worktree's initialisation).
  launches: (ws, { signal = null } = {}) => req('GET', `/api/launches?${qs({ ws })}`, undefined, { quiet: true, signal }),
  cancelLaunch: (id) => req('POST', `/api/launches/${enc(id)}/cancel`),
  skipLaunch: (id) => req('POST', `/api/launches/${enc(id)}/skip`),
  retryLaunch: (id) => req('POST', `/api/launches/${enc(id)}/retry`),
  attachBackground: (body) => req('POST', '/api/agents/background/attach', body),
  backgroundAction: (action, body) => req('POST', `/api/agents/background/${action}`, body),
  // Lightweight model/state projection for the Chat model picker and idle wait.
  agentModelState: (run, signal = null) => req('GET', `/api/agents/${enc(run)}/model-state`, undefined, { quiet: true, signal }),
  // kit: also what the Agent carries (tools, permission, rule files; FT68-02/FT77-01).
  // images: pass true only when a view actually displays process images; the
  // default compact read omits embedded base64 data while keeping image entries.
  agent: (run, { kit = false, signal = null, conditional = null, images = false } = {}) => waitingSeenRead(hostClient.hostID, async () => {
    const query = [kit ? 'kit=1' : '', images ? '' : 'images=0'].filter(Boolean).join('&');
    const reply = cloneEnvelope(await req('GET', `/api/agents/${enc(run)}${query ? '?' + query : ''}`, undefined, { signal, conditional }));
    if (conditional && reply.notModified) reply.data = conditional.data;
    return reply;
  }, (reply) => {
    if (!conditional) return reply;
    // Seen writes may still fail. Do not validate an optimistic projection
    // or mutate a cached body captured by another read still in flight.
    reply.etag = '';
    reply.data = structuredClone(reply.data);
    return reply.data;
  }),
  // BG140-01: read-only text of one rule file the run read (outside the workspace).
  // FT77-02 主 Agent 提示词 (lead.md): save/reset name the revision they were shown (409 when changed).
  leadPrompt: () => req('GET', '/api/agents/lead-prompt'),
  // FT77-03: CLAUDE.md files a Codex started in workspace root dir would not read.
  codexRules: (ws, dir) => req('GET', `/api/agents/codex-rules?${qs({ ws, dir })}`, undefined, { quiet: true }),
  saveLeadPrompt: (text, revision) => req('PUT', '/api/agents/lead-prompt', { text, revision }),
  resetLeadPrompt: (revision) => req('DELETE', `/api/agents/lead-prompt?revision=${encodeURIComponent(revision)}`),
  agentRuleFile: (run, path) => req('GET', `/api/agents/${enc(run)}/rules/file?path=${encodeURIComponent(path)}`),
  forkAgent: (run, body) => pageLaunch(`/api/agents/${enc(run)}/fork`, body),
  // FT34-03 preview of the handoff text (query: omit=&from=); FT34-04 mark.
  agentHandoff: (run, q = '', signal = null) => req('GET', `/api/agents/${enc(run)}/handoff${q ? '?' + q : ''}`, undefined, { signal }),
  sessionHandoff: (id, { ws, engine, source }, q = '', signal = null) => req('GET', `/api/sessions/${enc(id)}/handoff?${qs({ ws, engine, source })}${q ? '&' + q : ''}`, undefined, { signal }),
  markHanded: (run, to) => req('PUT', `/api/agents/${enc(run)}/handed`, { run: to }),
  clearHanded: (run) => req('DELETE', `/api/agents/${enc(run)}/handed`),
  member: (run, id, { signal = null, conditional = null, images = false } = {}) => req('GET', `/api/agents/${enc(run)}/members/${enc(id)}${images ? '' : '?images=0'}`, undefined, { signal, conditional }),
  taskReportComparison: (run, execution, { ws, signal = null } = {}) => req('GET', `/api/agents/${enc(run)}/task-reports/${enc(execution)}/previous?${qs({ ws })}`, undefined, { signal, retryRead: false }),
  teamReportSearch: (run, ws, q, { history = false, offset = 0, signal } = {}) => req('GET',
    `/api/agents/${enc(run)}/report-search?${qs({ ws, q, history: history ? '1' : undefined, offset: offset || undefined })}`, undefined, { signal }),
  // pick: {turn} (1-based position among the user turns) or {prompt} (its native id); none is the latest.
  // images: pass true when the process is expanded and its images are shown.
  agentAnswer: (run, { turn, prompt, session, images = false } = {}) => {
    const q = qs({ turn: turn || undefined, prompt: prompt || undefined, session: session || undefined, images: images ? undefined : 0 });
    return req('GET', `/api/agents/${enc(run)}/answer${q ? '?' + q : ''}`);
  },
  agentPlan: (run, id, opts) => req('GET', `/api/agents/${enc(run)}/plan?id=${enc(id)}`, undefined, opts),
  // FT93-01 「记为结论」, kept in the run's Argo state.
  addConclusion: (run, body) => req('POST', `/api/agents/${enc(run)}/conclusions`, body),
  removeConclusion: (run, id) => req('DELETE', `/api/agents/${enc(run)}/conclusions/${enc(id)}`),
  agentCommands: (run) => req('GET', `/api/agents/${enc(run)}/commands`),
  agentBackground: (run) => req('GET', `/api/agents/${enc(run)}/background`),
  agentBackgroundOutput: (run, id) => req('GET', `/api/agents/${enc(run)}/background/${enc(id)}/output`),
  jobCommands: (ws, job) => req('GET', `/api/agents/job-commands?ws=${enc(ws)}&job=${enc(job)}`),
  // v1.22 #6 message queue (delivery.js)
  terminalWakes: (id) => req('GET', `/api/terminals/${enc(id)}/wakes`),
  cancelTerminalWake: (id, wake) => req('DELETE', `/api/terminals/${enc(id)}/wakes/${enc(wake)}`),
  continueTerminalNow: (id, wake) => req('POST', `/api/terminals/${enc(id)}/wakes/${enc(wake)}/continue`, {}),
  queue: (run, opts = {}) => req('GET', `/api/agents/${enc(run)}/queue?bounded=1`, undefined, { quiet: true, ...opts }),
  queueItem: (run, id, opts = {}) => req('GET', `/api/agents/${enc(run)}/queue/${enc(id)}`, undefined, { quiet: true, ...opts }),
  enqueue: async (run, body, opts = {}) => {
    try {
      const receipt = await req('POST', `/api/agents/${enc(run)}/queue?bounded=1`, body, opts);
      if (!receipt || !(receipt.delivered === true || receipt.pasted === true || typeof receipt.item?.id === 'string' && receipt.item.id)) throw new ApiError(200, '未收到有效投递回执', null);
      return receipt;
    } catch (e) {
      if (e.notSent) throw e;
      // A missing receipt is a consumed, unresolved send. Never turn it into
      // another POST, even with the same attempt (the server record expires).
      return { unknown: true, delivered: false, attempt: opts.attempt || '', hostID: hostClient.hostID, run, target: body?.target,
        item: e.body?.item, queue: e.body?.queue, status: e.status || 0, code: typeof e.code === 'string' ? e.code : '', note: e.message || '未收到有效投递回执' };
    }
  },
  // Answers one exact waiting question with the CLI's own keys (WF-09).
  replyAgent: (run, body, opts = {}) => req('POST', `/api/agents/${enc(run)}/reply`, body, opts),
  reorderQueue: (run, order) => req('PUT', `/api/agents/${enc(run)}/queue?bounded=1`, { order }),
  clearQueue: (run, ids) => req('DELETE', `/api/agents/${enc(run)}/queue?bounded=1`, ids ? { ids } : undefined),
  editQueued: (run, id, body) => req('PUT', `/api/agents/${enc(run)}/queue/${enc(id)}?bounded=1`, body),
  withdrawQueued: (run, id) => req('DELETE', `/api/agents/${enc(run)}/queue/${enc(id)}?bounded=1`),
  sendQueued: (run, id) => req('POST', `/api/agents/${enc(run)}/queue/${enc(id)}/send?bounded=1`),
  hideNativeQueued: (run, id) => req('DELETE', `/api/agents/${enc(run)}/queue/${enc(id)}/native?bounded=1`),
  hideNativeAccepted: (run, ids) => req('DELETE', `/api/agents/${enc(run)}/queue/native?bounded=1`, { ids }),
  flushQueue: (run) => req('POST', `/api/agents/${enc(run)}/queue/flush?bounded=1`),
  complete: (ws, cwd, q) => req('GET', `/api/complete?${qs({ ws, cwd, q })}`, undefined, { quiet: true }),
  completeSessions: (ws, q, run) => req('GET', `/api/complete/sessions?${qs({ ws, q, run })}`, undefined, { quiet: true }),
  sessionRef: (ws, engine, id, source) => req('GET', `/api/complete/session-ref?${qs({ ws, engine, id, source })}`, undefined, { quiet: true }),
  slashCommands: () => req('GET', '/api/slash-commands', undefined, { quiet: true }),
  // v1.10
  agentReset: (run) => req('POST', `/api/agents/${enc(run)}/reset?images=0`),
  interruptAgent: (run) => req('POST', `/api/agents/${enc(run)}/interrupt`), // FT13-01
  interruptTerminal: (id, target) => req('POST', `/api/terminals/${enc(id)}/interrupt`, { target }),
  restartAgent: (run, body) => pageLaunch(`/api/agents/${enc(run)}/restart`, body), // FT13-02
  toolDrift: () => req('GET', '/api/agents/tool-drift'), // FT52-02
  profileSwitch: (to) => req('GET', `/api/agents/profile-switch?to=${enc(to)}`), // which Agents a restart on `to` can continue
  agentSeen: (run, waitingIDs = [], opts = {}) => req('POST', `/api/agents/${enc(run)}/seen?images=0`, {
    waitingIDs, ...(opts?.stateStartedAt ? { stateStartedAt: opts.stateStartedAt } : {}),
  }, { quiet: true }),
  terminalSeen: (id, waitingIDs = [], opts = {}) => req('POST', `/api/terminals/${enc(id)}/seen`, {
    waitingIDs, ...(opts?.stateStartedAt ? { stateStartedAt: opts.stateStartedAt } : {}),
  }, { quiet: true }),
  trustNotice: (run) => req('GET', `/api/agents/${enc(run)}/trust-notice`),
  trustNoticeSeen: (run) => req('POST', `/api/agents/${enc(run)}/trust-notice/seen`, undefined, { quiet: true }),
  pasteImage,
  upload: (form, { signal = null } = {}) => req('POST', '/api/upload', form, { signal }),
  redact: (text) => req('POST', '/api/redact', { text }),
  createTask: (ws, body) => req('POST', `/api/workspaces/${enc(ws)}/tasks`, body),
  addTaskRepo: (ws, name, body) => req('POST', `/api/workspaces/${enc(ws)}/tasks/${enc(name)}/repos`, body),
  restoreTask: (ws, name) => req('POST', `/api/workspaces/${enc(ws)}/tasks/${enc(name)}/restore`),
  setTaskRequirement: (ws, name, body) => req('PUT', `/api/workspaces/${enc(ws)}/tasks/${enc(name)}/requirement`, body),
  setTaskOf: (ws, body) => req('PUT', `/api/workspaces/${enc(ws)}/task-of`, body),
  checkoutRescued: (project, body) => req('POST', `/api/projects/${enc(project)}/worktrees/rescued/checkout`, body),
  deleteRescued: (project, body) => req('POST', `/api/projects/${enc(project)}/worktrees/rescued/delete`, body),
  taskBase: (ws, body) => req('POST', `/api/workspaces/${enc(ws)}/task-base`, body),
  reviewFetch: (ws, body) => req('POST', `/api/workspaces/${enc(ws)}/review-fetch`, body),
  taskChanges: (ws, name) => req('GET', `/api/workspaces/${enc(ws)}/tasks/${enc(name)}/changes`),
  deleteTask: (ws, name) => req('DELETE', `/api/workspaces/${enc(ws)}/tasks/${enc(name)}`),
  // v1.25: upstream-error self-heal rules (user-clicked only)
  healRules: () => req('GET', '/api/heal/rules'),
  saveHealRules: (rules) => req('PUT', '/api/heal/rules', { rules }),
  healRun: (rule, run) => req('POST', '/api/heal/run', { rule, run }),
  healLatest: (run) => req('GET', `/api/heal/latest?${qs({ run })}`),
  uiAck: (body) => req('POST', '/api/ui/ack', body, { quiet: true }),
  // team orchestration (v1.23)
  roles: () => req('GET', '/api/roles', undefined, SLOW_READ),
  modelTiers: () => req('GET', '/api/model-tiers', undefined, SLOW_READ),
  saveModelTiers: (tiers) => req('PUT', '/api/model-tiers', { tiers }),
  defaultModelTiers: () => req('GET', '/api/model-tiers?default=1', undefined, SLOW_READ),
  resetModelTiers: () => req('DELETE', '/api/model-tiers'),
  saveRoles: (roles) => req('PUT', '/api/roles', { roles }),
  resetRoles: () => req('DELETE', '/api/roles'),
  defaultRoles: () => req('GET', '/api/roles?default=1', undefined, SLOW_READ),
  pingCli: (cli) => req('POST', '/api/agents/ping', { cli }),
  // Passing {etag} opts into {data, etag, notModified}; no option keeps the
  // original JSON result. The caller owns the matching local representation.
  taskHistory: (ws, filters, signal) => req('GET', `/api/tasks?${qs({ ws, history: 1, ...filters })}`, undefined, { signal, quiet: true }),
  tasks: (ws, conditional = null) => req('GET', `/api/tasks?${qs({ ws })}`, undefined, { quiet: true, conditional, signal: conditional?.signal || null }), // UT-01, read-only
  stopTask: (id, expected) => req('POST', `/api/tasks/${enc(id)}/stop`, { pid: expected.pid, start: expected.start }),
  taskStopPreview: (id) => req('GET', `/api/tasks/${enc(id)}/stop-preview`),
  stopTaskTree: (id, cascade = false) => req('POST', `/api/tasks/${enc(id)}/stop-tree`, { cascade }),
  taskCapacity: () => req('GET', '/api/tasks/capacity'), // FT89-01
  taskCheckFix: (id) => req('GET', `/api/tasks/${enc(id)}/check-fix`), // FT115-02
  sendTask: (id, text, roundName) => req('POST', `/api/tasks/${enc(id)}/send`, { text, ...(roundName ? { roundName } : {}) }),
  setTaskCapacity: (body) => req('PUT', '/api/tasks/capacity', body),
  setTaskLimits: (base, next) => req('PUT', '/api/tasks/limits', { base, next }), // FT176-01
  continueTask: (id, body) => pageLaunch(`/api/tasks/${enc(id)}/continue`, body), // FT55-03
  taskTranscript: (id, since, generation, { signal = null } = {}) => req('GET', `/api/tasks/${enc(id)}/transcript?${qs({ since, generation })}`, undefined, { quiet: true, signal }),
  // v1.33 requirement ledger: the team card's待办 list
  ledger: (run) => req('GET', `/api/agents/${enc(run)}/ledger`, undefined, { quiet: true }),
  setLedgerItem: (run, item, body) => req('PATCH', `/api/agents/${enc(run)}/ledger/${enc(item)}`, body),
  runLeadPrompt: (run) => req('GET', `/api/agents/${enc(run)}/lead-prompt`), // FT150-02 (the run's Leader; leadPrompt is the settings one)
  splitLedgerItem: (run, item, texts) => req('POST', `/api/agents/${enc(run)}/ledger/${enc(item)}/split`, { texts }), // FT159-02
  dispatchLedgerTask: (ws, run, body, attempt) => req('POST', `/api/workspaces/${enc(ws)}/agents/${enc(run)}/dispatch`, body, { attempt }),
  linkLedgerTask: (ws, run, execution, items) => req('POST', `/api/workspaces/${enc(ws)}/agents/${enc(run)}/dispatch/${enc(execution)}/link`, { items }),
  // v1.36 same-task race: start several CLIs on one task, compare, pick one
  startRace: (body) => req('POST', '/api/tasks/race', body),
  race: (id) => req('GET', `/api/tasks/race/${enc(id)}`, undefined, { quiet: true }),
  pickRace: (id, body) => req('POST', `/api/tasks/race/${enc(id)}/pick`, body),
  // UT-07 review board: one row per task family of a team
  taskBoard: (run) => req('GET', `/api/tasks/board?${qs({ run })}`, undefined, { quiet: true }),
  handoffTask: (id, cli) => req('POST', `/api/tasks/${enc(id)}/handoff`, { cli }),
  mergeTask: (id, into) => req('POST', '/api/tasks/merge', { id, into }),
  // FT30-02 merge preflight of a team's ended worktree tasks (git merge-tree)
  taskPreflight: (run, into) => req('GET', `/api/tasks/preflight?${qs({ run, into })}`, undefined, { quiet: true }),
  shareRace: (id, body) => req('POST', `/api/tasks/race/${enc(id)}/share`, body), // FT56-05
  // D76: run, as the user, a default check the task's autonomy left unconfirmed
  confirmTaskCheck: (id, command) => req('POST', `/api/tasks/${enc(id)}/check`, { command }),
  cancelTaskCheck: (id) => req('POST', `/api/tasks/${enc(id)}/check/cancel`),
  // FT29-05: what the confirmation shows, then the run it confirms.
  taskMutation: (id) => req('GET', `/api/tasks/${enc(id)}/mutation`),
  startTaskMutation: (id, command, commit) => req('POST', `/api/tasks/${enc(id)}/mutation`, { command, commit }),
  // v1.22 #8: terminals a dead ptyd left open.
  restoreList: (ws, signal = null) => req('GET', `/api/restore?${qs({ ws })}`, undefined, { quiet: true, ...SLOW_READ, signal }),
  restoreRun: (body) => pageLaunch('/api/restore', body),
  restoreDismiss: (body) => req('POST', '/api/restore', body),
  // UD-02: Agents ended by a ptyd restart or upgrade, reopened in their own run.
  restoreEnded: (ws, signal = null) => req('GET', `/api/restore/ended?${qs({ ws })}`, undefined, { quiet: true, ...SLOW_READ, signal }),
  restoreEndedRun: (body) => pageLaunch('/api/restore/ended', body),
  setFollow: (run, on) => req('PUT', `/api/agents/${enc(run)}/follow`, { on }),
  usageSummary: (days = 7, refresh = false) => req('GET', `/api/usage/summary?${qs({ days, refresh: refresh ? 1 : undefined, tz: pageZone() || undefined })}`, undefined, { quiet: true }),
  // The user's price table: reading is quiet; saving edits config.json's
  // usage.currency/usage.pricing and leaves every other key alone.
  usagePricing: () => req('GET', '/api/usage/pricing', undefined, { quiet: true }),
  saveUsagePricing: (body) => req('PUT', '/api/usage/pricing', body),
  upstreamStatus: (days = 7, refresh = false) => req('GET', `/api/usage/upstream?${qs({ days, refresh: refresh ? 1 : undefined, tz: pageZone() || undefined })}`, undefined, { quiet: true }),
  browserSettings: () => req('GET', '/api/browser/settings'),
  createBrowserGroup: (ws) => req('POST', `/api/browser/groups?${qs({ ws })}`, {}),
  renameBrowserGroup: (ws, id, name) => req('PATCH', `/api/browser/groups/${enc(id)}?${qs({ ws })}`, { name }),
  closeBrowserGroup: (ws, id) => req('DELETE', `/api/browser/groups/${enc(id)}?${qs({ ws })}`),
  grantBrowserPage: (ws, tab, run) => req('POST', `/api/browser/grant?${qs({ ws })}`, { tab, run }),
  // The user takes a page back from one Agent run (every run when run is omitted).
  revokeBrowserPage: (ws, tab, run) => req('DELETE', `/api/browser/grant?${qs({ ws, tab, run })}`),
  browserEvidence: (ws, tab) => req('POST', `/api/browser/evidence?${qs({ ws })}`, { tab }),
  // 设置 › Agent: Claude Code settings env values written with $ or ~ (internal/clienv).
  cliEnv: () => req('GET', '/api/doctor/cli-env'),
  cliEnvPreview: (file) => req('POST', '/api/doctor/cli-env/preview', { file }),
  cliEnvFix: (file, revision) => req('POST', '/api/doctor/cli-env/fix', { file, revision }),
  // UD-03: running components and their builds; 「空闲时重启」.
  components: () => req('GET', '/api/components'),
  restartComponent: (name) => req('POST', `/api/components/${enc(name)}/restart`),
  cancelComponentRestart: (name) => req('DELETE', `/api/components/${enc(name)}/restart`),
  phoneSettings: () => req('GET', '/api/phone/settings'),
  simulator: (ws, op, body = undefined, options = {}) => {
    const base = `/api/workspaces/${encodeURIComponent(ws)}/simulator/${op}`;
    if (['devices', 'status', 'screenshot'].includes(op)) return req('GET', base + (body?.session ? '?session=' + encodeURIComponent(body.session) : ''), undefined, { ...SLOW_READ, quiet: true, ...options });
    return req('POST', base, body || {}, { quiet: true, ...options });
  },
  uiSettings: () => req('GET', '/api/ui/settings'), // FT169-01 界面工具开关
  phoneAction: (body, options = {}) => req('POST', '/api/phone/action', body, options),
  phoneDevices: () => req('POST', '/api/phone/devices', {}, { quiet: true }),
  phoneTakeover: (serial, action) => req('POST', '/api/phone/takeover', { serial, action }, { quiet: true }),
  phoneDisable: () => req('POST', '/api/phone/disable', {}),
  networkProxy: () => req('GET', '/api/network/proxy'),
  tpsSettings: () => req('GET', '/api/tps/settings'),
  // The live usage section: one minute per bucket over the last hour. Reading
  // it samples the native transcripts on demand; nothing runs in between.
  tpsHistory: ({ models = false } = {}) => req('GET', '/api/tps/history?range=1h&step=60s' + (models ? '&models=1' : ''), undefined, { quiet: true }),
  updateTpsSettings: (body) => req('PUT', '/api/tps/settings', body),
  setNetworkProxy: (body) => req('PUT', '/api/network/proxy', body),
  testNetworkProxy: (body) => req('POST', '/api/network/proxy/test', body),
  gatewayRefusals: () => req('GET', '/api/gateway/refusals'),
  gatewayDisconnects: () => req('GET', '/api/gateway/disconnects'),
  unbanGateway: (address) => req('POST', '/api/gateway/unban', { address }),
  setBrowserSettings: (body) => req('PUT', '/api/browser/settings', body),
  // FT127-02: the workspace's demo library.
  listDemos: (ws) => req('GET', `/api/browser/demos?${qs({ ws })}`),
  saveDemo: (ws, body) => req('POST', `/api/browser/demos?${qs({ ws })}`, body),
  deleteDemo: (ws, id) => req('DELETE', `/api/browser/demos/${enc(id)}?${qs({ ws })}`),
  setPhoneSettings: (body) => req('PUT', '/api/phone/settings', body),
  setUiSettings: (body) => req('PUT', '/api/ui/settings', body),
  renameAgent: (run, title, native = false) => req('PUT', `/api/agents/${enc(run)}`, { title, ...(native ? { native: true } : {}) }),
  setAgentNotify: (run, level) => req('PUT', `/api/agents/${enc(run)}/notify`, { level }),
  // Budget guard: the three thresholds; 0/absent turns one off, all 0 clears.
  setAgentBudget: (run, budget) => req('PUT', `/api/agents/${enc(run)}/budget`, budget),
  skills: (query, signal) => req('GET', `/api/skills?${query}`, undefined, { quiet: true, signal }),
  skillShow: (query, signal) => req('GET', `/api/skills/show?${query}`, undefined, { quiet: true, signal }),
  skillArgoMissing: (signal) => req('GET', '/api/skills/argo-cli/missing', undefined, { quiet: true, signal }),
  skillArgoPreview: (signal) => req('POST', '/api/skills/argo-cli/preview', {}, { quiet: true, signal, ...SLOW_READ }),
  skillArgoInstall: (reviews) => req('POST', '/api/skills/install', { reviews }, { quiet: true }),
  skillPreview: (body, signal) => req('POST', '/api/skills/preview', body, { quiet: true, signal, ...SLOW_READ }),
  skillRollback: (body, signal) => req('POST', '/api/skills/rollback', body, { quiet: true, signal }),
  skillInstall: (review) => req('POST', '/api/skills/install', { review }, { quiet: true }),
  skillUninstall: (body) => req('POST', '/api/skills/uninstall', body, { quiet: true }),
  setSessionFavorite: (id, engine, source, favorite) => req('PUT', `/api/sessions/${enc(id)}/favorite?${qs({ engine })}`, { source, favorite }, { quiet: true }),
  sessionVault: (params, signal) => req('GET', `/api/sessions/vault?${qs(params)}`, undefined, { quiet: true, signal, ...SLOW_READ }),
  createSessionCleanupPlan: (params, signal) => req('POST', `/api/sessions/cleanup-plans?${qs(params)}`, {}, { quiet: true, signal, ...SLOW_READ }),
  executeSessionCleanupPlan: (plan, body) => req('POST', `/api/sessions/cleanup-plans/${enc(plan)}/execute`, body),
  sessionTrash: (params, signal) => req('GET', `/api/sessions/trash?${qs(params)}`, undefined, { quiet: true, signal, ...SLOW_READ }),
  sessionLocation: (id, engine, kind, source) => req('GET', `/api/sessions/${encodeURIComponent(id)}/location?${qs({ engine, kind, source })}`),
  sessionDetails: (id, engine, profile, signal, source) => req('GET', `/api/sessions/${encodeURIComponent(id)}/details?${qs({ engine, profile, source })}`, undefined, { quiet: true, signal, ...SLOW_READ }),
  deleteSession: (id, engine, source) => req('DELETE', `/api/sessions/${encodeURIComponent(id)}`, { engine, source, confirm: true }),
  restoreSession: (token) => req('POST', `/api/sessions/trash/${enc(token)}/restore`, {}),
  approveAgentRequest: (id) => req('POST', `/api/agent-approvals/${enc(id)}/approve`, {}),
  rejectAgentRequest: (id) => req('POST', `/api/agent-approvals/${enc(id)}/reject`, {}),
  sessions: (ws, q, { all = false } = {}) => req('GET', `/api/sessions?${qs({ ws, q, ...(all ? { all: '1' } : {}) })}`, undefined, { quiet: true, ...SLOW_READ }),
  // sessions_ux S3: ws limits the body search to that workspace's transcripts.
  // FT10-02: running reads only the sessions live Agent terminals run.
  searchSessionBodies: (q, { ws, limit, engine, regex = false, caseSensitive = false, running = false, signal } = {}) =>
    req('GET', `/api/sessions/search?${qs({ q, ws, limit, engine, regex: regex ? 1 : undefined, case: caseSensitive ? 1 : undefined, running: running ? 1 : undefined })}`, undefined, { quiet: true, signal }),
  // FT32-02: where the history library looked and what it found there.
  sessionSources: (ws) => req('GET', `/api/sessions/sources?${qs({ ws })}`, undefined, { quiet: true, ...SLOW_READ }),
  // sessions_ux S1: one page of a native session, read-only. q: {ws, engine, before|after|around}.
  sessionResumeCommand: (id, q) => req('GET', `/api/sessions/${enc(id)}/resume-command?${qs(q)}`),
  sendSession: (id, q, body) => req('POST', `/api/sessions/${enc(id)}/send?${qs(q)}`, body),
  sessionWakes: (id, q) => req('GET', `/api/sessions/${enc(id)}/wakes?${qs(q)}`),
  cancelSessionWake: (id, wake, q) => req('DELETE', `/api/sessions/${enc(id)}/wakes/${enc(wake)}?${qs(q)}`),
  sessionAnswer: (id, q = {}) => req('GET', `/api/sessions/${enc(id)}/answer?${qs({ ...q, images: q?.images ? undefined : 0 })}`),
  sessionTranscript: (id, q) => req('GET', `/api/sessions/${enc(id)}/transcript?${qs(q)}`, undefined, { quiet: true, ...SLOW_READ }),
  // FT17-02 导出会话: the session's turns, masked by loomd; the file 「下载到 Mac」 fetches.
  sessionExport: (id, q) => req('GET', `/api/sessions/${enc(id)}/export?${qs(q)}`, undefined, { ...SLOW_READ }),
  agentExport: (run) => req('GET', `/api/agents/${enc(run)}/export`, undefined, { ...SLOW_READ }),
  writeExport: (body) => req('POST', '/api/exports', body),
  deleteExport: (ws, path) => req('DELETE', `/api/exports?${qs({ ws, path })}`, undefined, { quiet: true }),
  resumeSession: (id, body) => pageLaunch(`/api/sessions/${enc(id)}/resume`, body),
  resumeCheck: (id, { ws, run, engine, source, profile, autoProfile, context, newTab }) => req('GET', `/api/sessions/${enc(id)}/resume-check?${qs({ ws, run, engine, source, profile, autoProfile, context, newTab: newTab ? '1' : undefined })}`, undefined, { quiet: true }),
  forkSession: (id, body) => pageLaunch(`/api/sessions/${enc(id)}/fork`, body),
  resume: (run, body) => req('POST', `/api/agents/${enc(run)}/resume`, body),
  // FT100-05: `/model <id>`, then 续跑 once Claude Code has set it (or resume: false for in-place chat switch)
  switchModel: (run, model, opts = {}) => req('POST', `/api/agents/${enc(run)}/model`, {
    model,
    ...(opts && opts.resume !== undefined ? { resume: opts.resume } : {}),
    ...(opts && opts.target ? { target: opts.target } : {}),
  }),
  // v1.45 automatic continuation: global switch, per-run state and override.
  continueSettings: () => req('GET', '/api/agents/continue/settings'),
  setContinueSettings: (body) => req('PUT', '/api/agents/continue/settings', body),
  // In-place auto-management of hand-typed Claude/Codex CLIs in plain terminals.
  autoManageSettings: () => req('GET', '/api/agents/auto-manage/settings'),
  setAutoManageSettings: (body) => req('PUT', '/api/agents/auto-manage/settings', body),
  // WF-FF: the optional safe fast-forward of a local default branch when a
  // task worktree is created.
  gitSettings: () => req('GET', '/api/git/settings'),
  setGitSettings: (body) => req('PUT', '/api/git/settings', body),
  agentContinue: (run) => req('GET', `/api/agents/${enc(run)}/continue`, undefined, { quiet: true }),
  setAgentContinue: (run, body) => req('PUT', `/api/agents/${enc(run)}/continue`, body),
  cancelAgentContinue: (run) => req('POST', `/api/agents/${enc(run)}/continue/cancel`),
  // FT28-01 导出配置 / 导入配置
  configExport: () => req('GET', '/api/config/export'),
  configPreview: (machine) => req('POST', '/api/config/import/preview', { machine }),
  configImport: (body) => req('POST', '/api/config/import', body),
  };
}

const bound = new WeakMap(); // host client -> its method table
// The method table of one host. Work that started under a host keeps using it
// after the page moves to another one.
export function apiFor(hostRef) {
  const hostClient = clientFor(hostRef);
  let table = bound.get(hostClient);
  if (!table) { table = createApi(hostClient); bound.set(hostClient, table); }
  return table;
}

// The page's `api` is the focused host: each method resolves it when it is
// called, so a request always goes to the host the user was on at that moment.
// A continuation that writes page state after an await must still check that
// the focus did not move (state.js: focusRef / stillFocused).
export const api = Object.fromEntries(Object.keys(createApi(null)).map((name) => [name, (...args) => apiFor(activeHostID())[name](...args)]));

// ---------- early sockets (N2, N5, N8) ----------
// The one definition of a page WebSocket URL and of a terminal's io path;
// every other module imports these (BG391-01: a second top-level copy
// merges silently and stops the module from loading).
export const terminalIoPath = (id, since = null, epoch = null) => `/api/terminals/${enc(id)}/io?${qs({ flow: 1, since, epoch: since !== null ? epoch : null, focusGroup: terminalFocus?.group })}`;

// A WebSocket opened before the LiveSocket that will use it exists: the
// boot's visible terminals (N2), a hover prefetch (N5), the create-and-attach
// upgrade (N8). It keeps what arrives, in order, until a LiveSocket takes it
// in place of its own first dial and replays that backlog one microtask later
// (the caller holds the LiveSocket by then; no socket event can run in
// between). Two ways to be taken:
//   - openEarly(path) registers it under its path; the first LiveSocket that
//     dials exactly that path takes it;
//   - new EarlySocket(ws) is not registered; it is passed as LiveSocket's
//     `adopt` option and used for that socket's first connection.
// One that already ended is not handed over: the LiveSocket dials fresh
// instead of spending a retry on a failure it never saw. One nobody takes is
// closed by whoever opened it (close()).
const early = new Map(); // path -> EarlySocket (openEarly only)
const earlyCounts = { adopted: 0, dropped: 0 };
export class EarlySocket {
  constructor(ws, path = null) {
    this.ws = ws;
    this.path = path;
    ws.binaryType = 'arraybuffer';
    // Wrapped after it opened (N8's create socket): that open is part of the backlog.
    this.events = ws.readyState === WebSocket.OPEN ? [['open', {}]] : [];
    ws.onopen = (e) => this.events.push(['open', e]);
    ws.onmessage = (e) => this.events.push(['message', e]);
    ws.onclose = (e) => {
      if (this.path !== null) {
        this.ws = null;
        this.events = [];
        this._forget();
        earlyCounts.dropped++;
        ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null;
        return;
      }
      this.events.push(['close', e]);
    };
    ws.onerror = () => { /* onclose follows */ };
  }
  _forget() { if (this.path !== null && early.get(this.path) === this) early.delete(this.path); }
  // → {ws, events} once; null when taken or closed already, or when the
  // socket has ended (it is closed then).
  take() {
    const ws = this.ws;
    if (!ws) return null;
    this.ws = null;
    const events = this.events;
    this.events = [];
    this._forget();
    ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null;
    if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) { earlyCounts.adopted++; return { ws, events }; }
    earlyCounts.dropped++;
    try { ws.close(); } catch { /* already gone */ }
    return null;
  }
  // Nobody wants it: close it. A no-op once taken.
  close() {
    const ws = this.ws;
    if (!ws) return;
    this.ws = null;
    this.events = [];
    this._forget();
    earlyCounts.dropped++;
    ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null;
    try { ws.close(); } catch { /* already gone */ }
  }
}
// Open `path` now for the LiveSocket that will dial it; null when one is
// already open for that path (that one will be taken) or the dial throws.
export function openEarly(path, hostClient = clientFor(activeHostID())) {
  const key = `${hostClient.hostID}|${path}`;
  if (early.has(key)) return null;
  let ws;
  try { ws = hostClient.openSocket(keyURL(path)); } catch { return null; }
  const s = new EarlySocket(ws, key);
  early.set(key, s);
  return s;
}
// e2e / perf: registered sockets not taken yet; taken and dropped so far (all kinds).
export const earlySocketStats = () => ({ pending: early.size, ...earlyCounts });

// N8: create a terminal and open its first io socket in one upgrade
// (GET /api/terminals/new/io, POST's fields as the query) instead of a POST
// and then the upgrade. Resolves with {info, socket}: info is what the POST
// answers; socket is an EarlySocket holding the open socket and the frames
// after `created`, for the pane's LiveSocket ({adopt}) or close(). The
// `created` ack makes the terminal the page's: a socket that ends before it
// (the page went away, the timeout) leaves no terminal behind. A refusal
// rejects the way the POST does (ApiError with its status and text).
function createTerminalIO(hostClient, body) {
  if (writesPaused(hostClient.hostID)) return Promise.reject(new ApiError(0, LINK_WRITE_REFUSED, null));
  const detail = 'GET /api/terminals/new/io';
  return new Promise((resolve, reject) => {
    let ws;
    try { ws = hostClient.openSocket(keyURL(`/api/terminals/new/io?${qs({ ...body, display: JSON.stringify(body.display), flow: 1, focusGroup: terminalFocus?.group })}`)); }
    catch { reject(noted(new ApiError(0, '无法连接 Argo', null, detail))); return; }
    ws.binaryType = 'arraybuffer';
    let refused = null, settled = false;
    const fail = (e) => { if (settled) return; settled = true; clearTimeout(timer); reject(e); };
    const timer = setTimeout(() => {
      fail(noted(new ApiError(0, `连接超时（${Math.round(WS_CONNECT_TIMEOUT_MS / 1000)} 秒）`, null, detail)));
      try { ws.close(); } catch { /* already gone */ }
    }, WS_CONNECT_TIMEOUT_MS);
    ws.onmessage = (e) => {
      if (typeof e.data !== 'string' || settled) return;
      let m; try { m = JSON.parse(e.data); } catch { return; }
      if (m.type === 'error') { refused = m; return; }
      if (m.type !== 'created') return;
      settled = true;
      clearTimeout(timer);
      ws.send('{"type":"created"}');
      resolve({ info: m.terminal, socket: new EarlySocket(ws) }); // its handlers take over from here
    };
    ws.onclose = () => {
      if (settled) return;
      if (!refused) { fail(noted(new ApiError(0, '无法连接 Argo', null, detail))); return; }
      const { type, status, ...data } = refused;
      fail(refusal(status, data, detail, hostClient.hostID));
    };
    ws.onerror = () => { /* onclose follows */ };
  });
}

// If the WebSocket upgrade has not completed within this window the transport
// is treated as failed: close it and let the existing retry cycle run. It
// counts toward the same three automatic attempts (U049), so a server that
// accepts TCP but never completes the handshake cannot leave a pane spinning
// in 「connecting」 forever.
export const WS_CONNECT_TIMEOUT_MS = 10000;

// A WebSocket with a bounded automatic-recovery cycle. Failure 1 gets a 1 s
// retry, failure 2 a 2 s retry, and failure 3 stops automatic attempts. A
// socket must stay open for STABLE_CONNECTION_MS before the cycle resets, so a
// short open + immediate error cannot reset the budget forever. While the Mac
// shell reports the host as unknown, page sockets wait without spending their
// own budget and try once when the shell reports a live link.
export class LiveSocket {
  static _detachSocket(ws) {
    if (!ws) return;
    ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null;
  }
  static _scheduleEarlyReplay(events, isCurrent, install, onopen, onmessage, onclose) {
    queueMicrotask(() => {
      try {
        if (!isCurrent()) return;
        install();
        for (const [kind, e] of events) (kind === 'open' ? onopen : kind === 'message' ? onmessage : onclose)(e);
      } finally {
        events.length = 0;
      }
    });
  }
  // `client` binds the socket to one host for its whole life, reconnects included.
  constructor(path, { onOpen, onText, onBinary, onState, onReconnect, core = false, client, adopt = null } = {}) {
    if (!client) throw new HostError('host_missing', 'LiveSocket 需要明确的宿主客户端', '', 400);
    this.client = client;
    this.path = path;
    this.h = { onOpen, onText, onBinary, onState, onReconnect };
    this.core = core;
    this.closed = false;
    this.cycle = new ReconnectCycle(MAX_RECONNECT_FAILURES);
    this.state = 'idle';
    this.message = '';
    this.ws = null;
    this.connecting = false;
    this.generation = 0;
    this.timer = null;
    this.stableTimer = null;
    this.connectTimer = null;
    this.nextDelay = 0;
    // Reconnect hook: a socket that was open, lost transport, and opened
    // again. `wake()` resets the backoff, so the failure count cannot carry
    // this signal; keep it separate. A new socket (workspace switch) is not
    // a reconnect.
    this.everOpened = false;
    this.lostAfterOpen = false;
    // The host link as the last link event left it (see the bus listener).
    this.hostWasDown = this._hostPaused();
    // Set once an attempt failed or the host link was lost. From then on this
    // socket's `connecting` reads as 「正在重连」; a first attempt does not (FS-1).
    this.recovering = false;
    sockets.add(this);
    this._connect(adopt);
  }
  _path() { return typeof this.path === 'function' ? this.path() : this.path; } // a function: computed per (re)connect
  _hostPaused() { const id = this.client.hostID; return linkState(id) !== null && linkUnknown(id); }
  _notify(state, extra = {}) {
    this.state = state;
    if (extra.message !== undefined) this.message = extra.message;
    // The status bar shows the next scheduled delay. 0 means "connecting now".
    if (extra.delay !== undefined) this.nextDelay = extra.delay || 0;
    else if (state === 'open' || state === 'connecting' || state === 'connecting-host') this.nextDelay = 0;
    updateConn();
    this.h.onState?.(state, { state, failures: this.cycle.failures, max: this.cycle.maxFailures, ...extra });
  }
  _clearTimers() {
    clearTimeout(this.timer); this.timer = null;
    clearTimeout(this.stableTimer); this.stableTimer = null;
    clearTimeout(this.connectTimer); this.connectTimer = null;
  }
  _connect(adopt = null) {
    if (this.closed || this.cycle.exhausted || this.connecting || this.ws) { adopt?.close(); return; }
    if (this._hostPaused()) { adopt?.close(); this._waitHost(); return; }
    const g = ++this.generation;
    this.connecting = true;
    let thisOpened = false;
    const path = this._path();
    let taken = adopt?.take() || early.get(`${this.client.hostID}|${path}`)?.take() || null;
    let ws = taken?.ws;
    let earlyEvents = taken ? taken.events : null;
    taken = null;
    if (!ws) {
      try { ws = this.client.openSocket(keyURL(path)); } catch (e) { this.connecting = false; this._failed(e); return; }
      ws.binaryType = 'arraybuffer';
    }
    this.ws = ws;
    this._notify('connecting', { attempt: this.cycle.failures + 1, max: this.cycle.maxFailures });
    const current = () => !this.closed && this.ws === ws && g === this.generation;
    // W6: a socket stuck in connecting (TCP/TLS/upgrade half-dead) never fires
    // onopen or onclose. Give up after the window and take the ordinary
    // failure path, including its budget and backoff.
    this.connectTimer = setTimeout(() => {
      if (!current() || ws.readyState === WebSocket.OPEN) return;
      this.connecting = false;
      this.ws = null;
      this.generation += 1; // ignore the stale onclose of the socket we close
      LiveSocket._detachSocket(ws);
      try { ws.close(); } catch { /* already gone */ }
      this._failed(new Error(`连接超时（${Math.round(WS_CONNECT_TIMEOUT_MS / 1000)} 秒）`));
    }, WS_CONNECT_TIMEOUT_MS);
    const onopen = () => {
      if (!current()) { LiveSocket._detachSocket(ws); try { ws.close(); } catch { /* stale */ } return; }
      clearTimeout(this.connectTimer); this.connectTimer = null;
      this.connecting = false;
      const wasReconnect = this.lostAfterOpen;
      this.everOpened = true;
      this.lostAfterOpen = false;
      thisOpened = true;
      opened = true;
      // The current generation passed current() above; only a focused core
      // socket can clear that host's earlier HTTP transport failure.
      if (this.core) transportUp(this.client);
      this._notify('open');
      this.h.onOpen?.();
      if (wasReconnect) this.h.onReconnect?.();
      // Do not reset on open: only a stable connection starts a new cycle.
      clearTimeout(this.stableTimer);
      this.stableTimer = setTimeout(() => {
        if (!current() || ws.readyState !== WebSocket.OPEN) return;
        this._fastHandoffUsed = false;
        this.cycle.reset();
        this._notify('open', { stable: true });
      }, STABLE_CONNECTION_MS);
    };
    const onmessage = (e) => {
      if (!current()) return;
      if (typeof e.data === 'string') {
        let msg; try { msg = JSON.parse(e.data); } catch { return; }
        this.h.onText?.(msg);
      } else this.h.onBinary?.(new Uint8Array(e.data));
    };
    const onclose = (e) => {
      if (this.ws !== ws || g !== this.generation) return;
      this.ws = null;
      this.connecting = false;
      LiveSocket._detachSocket(ws);
      clearTimeout(this.stableTimer); this.stableTimer = null;
      if (this.closed) return;
      if (e.code === 4005) { // the daemon cannot provide this feature (e.g. inotify exhausted): definitive, not a transport failure
        // Out of the connection state first: a socket that ended is not a
        // lost link (only a core feed that ended counts as stopped).
        this.closed = true;
        this._clearTimers();
        sockets.delete(this);
        this._notify('unavailable', { message: e.reason || '功能不可用' });
        this.h = {};
        return;
      }
      if (e.code === 4004 || e.code === 4003) { // resource gone / not allowed
        this.closed = true;
        this._clearTimers();
        sockets.delete(this);
        this._notify('gone');
        this.h = {};
        return;
      }
      if (thisOpened && !this._fastHandoffUsed && e.code === 1001 && e.reason === 'terminal closed') {
        this._fastHandoffUsed = true;
        this.lostAfterOpen = true;
        this.recovering = true;
        this._clearTimers();
        if (this._hostPaused()) { this._waitHost('状态未知：等待远程连接恢复…'); return; }
        this._notify('retry', { attempt: this.cycle.failures, max: this.cycle.maxFailures, delay: 150, message: '终端守护进程正在热切换，即将自动重连…' });
        this.timer = setTimeout(() => { this.timer = null; this._connect(); }, 150);
        return;
      }
      this._failed(e);
    };
    const install = () => {
      ws.onopen = onopen; ws.onmessage = onmessage; ws.onclose = onclose;
      ws.onerror = () => { /* onclose follows */ };
    };
    if (!earlyEvents) { install(); return; }
    // An early socket: replay what it buffered, in order, one microtask later
    // (the caller has not stored this LiveSocket yet). No socket event can
    // run in between, so nothing is lost or reordered.
    const pendingEvents = earlyEvents;
    earlyEvents = null;
    LiveSocket._scheduleEarlyReplay(pendingEvents, current, install, onopen, onmessage, onclose);
  }
  _failed(error) {
    if (this.closed) return;
    if (this.everOpened) this.lostAfterOpen = true;
    this.recovering = true;
    this._clearTimers();
    if (this._hostPaused()) { this._waitHost('状态未知：等待远程连接恢复…'); return; }
    const result = this.cycle.recordFailure();
    const why = error?.message || '连接中断';
    if (result.exhausted) {
      this._notify('exhausted', { attempt: result.failures, max: result.max, message: `自动重连已停止（${result.failures}/${result.max}）：${why}` });
      return;
    }
    const secs = Math.ceil(result.delay / 1000);
    this._notify('retry', { attempt: result.failures, max: result.max, delay: result.delay, message: `已断开，${secs} 秒后重连（${result.failures}/${result.max}）：${why}` });
    this.timer = setTimeout(() => { this.timer = null; this._connect(); }, result.delay);
  }
  _waitHost(message = '状态未知：等待远程连接恢复…') {
    clearTimeout(this.timer); this.timer = null;
    this._notify('waiting-host', { message });
  }
  _hostLost() {
    if (this.closed || this.cycle.exhausted || this.state === 'gone') return;
    if (this.everOpened) this.lostAfterOpen = true;
    this.recovering = true;
    if (this.state === 'retry') this.cycle.refundFailure();
    this._clearTimers();
    const ws = this.ws;
    if (ws) {
      this.generation += 1;
      this.ws = null;
      this.connecting = false;
      LiveSocket._detachSocket(ws);
      try { ws.close(); } catch { /* already gone */ }
    }
    this._waitHost();
  }
  _hostResumed() {
    if (this.closed || this.state === 'gone') return;
    if (this.state !== 'waiting-host' && !this.cycle.exhausted) return;
    this._clearTimers();
    // The Mac's control stream is back: the page's failures measured the same
    // outage, so refill the page budget and try once. Only a real
    // unknown→live transition reaches here; RTT updates do not.
    this.cycle.reset();
    this._connect();
  }
  // online / tab-visible / window-focus: skip the current wait while the
  // automatic cycle is still running. It does not refill the 3-attempt budget,
  // and an exhausted cycle ignores these passive triggers; only retry() does.
  wake() {
    if (this.closed || this.cycle.exhausted || this.connecting || this.ws || this.state === 'gone') return false;
    this._clearTimers();
    this.nextDelay = 0;
    this._connect();
    return true;
  }
  retry() {
    if (this.closed || this.connecting || this.open) return false;
    this._clearTimers();
    const ws = this.ws;
    if (ws) {
      this.generation += 1;
      this.ws = null;
      if (this.everOpened) this.lostAfterOpen = true;
      this.recovering = true;
      LiveSocket._detachSocket(ws);
      try { ws.close(); } catch { /* already gone */ }
    }
    this.cycle.reset();
    this._notify('connecting', { message: '手动重连中…' });
    this._connect();
    return true;
  }
  get open() { return this.ws?.readyState === WebSocket.OPEN; }
  send(data) {
    if (!this.open) return false;
    try {
      this.ws.send(typeof data === 'string' || data instanceof Uint8Array ? data : JSON.stringify(data));
      return true;
    } catch { return false; }
  }
  sendInput(data, user = true) {
    if (!this.open) return false;
    // Only terminal-generated replies need an explicit marker; ordinary
    // user/model bytes default to user=true in the daemon.
    try {
      if (!user) this.ws.send(JSON.stringify({ type: 'input-origin', user: false }));
      this.ws.send(data);
      return true;
    } catch { return false; }
  }
  sendJSON(o) { return this.send(JSON.stringify(o)); }
  close() {
    if (this.closed) return;
    this.closed = true;
    this.generation += 1;
    this._clearTimers();
    const ws = this.ws;
    this.ws = null;
    this.connecting = false;
    this.h = {};
    LiveSocket._detachSocket(ws);
    try { ws?.close(); } catch { /* already gone */ }
    sockets.delete(this);
    this.state = 'closed';
    updateConn();
  }
}


// Passive network/tab/window events may skip the current wait while an
// automatic cycle is still running. They never restart an exhausted one.
if (typeof window !== 'undefined') {
  const wakeAll = () => { for (const s of [...sockets]) s.wake?.(); };
  window.addEventListener('online', wakeAll);
  window.addEventListener('focus', wakeAll);
  document.addEventListener('visibilitychange', () => { if (document.visibilityState === 'visible') wakeAll(); });
}
