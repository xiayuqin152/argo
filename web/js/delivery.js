import { setChatDelivery } from './agent-chat.js';
import { questionAnswered } from './agent-seen.js';
import { apiFor } from './api.js';
// The one path for writing messages into Agent terminals (docs/api.md v1.22
// #6). Every 「发给 Agent」 — editor references (v1.5), review notes (v1.12),
// dropped files (v1.17), fork instructions (v1.20), the composer below —
// calls deliver(). For an Agent terminal loomd decides: written at once
// unless the Agent is working (or messages already wait), otherwise queued
// in /api/agents/{run}/queue and delivered by loomd when the Agent is done,
// even with no page open. Plain terminals are written directly.
//
// Also here: the 「排队 N 条」 badge (pane header, sidebar row, team drawer),
// the queue dialog (edit / withdraw / send now / reorder) and the optional
// multi-line composer at the bottom of an Agent pane (@ completes files,
// pasted images go through /api/paste-image).
import { copyLater } from './clipboard.js';
import { maskField } from './termmask.js';
import { slashTable } from './slash-commands.js';
import { h, icon, bus, isMac, cliLabel, cliLogo, debounce, soon, asset, ensureStylesheet, setTime } from './util.js';
import { whenText } from './time-text.js';
import { api, writesPaused } from './api.js';
import { LINK_WAIT_MS, newAttemptID } from './link.js';
import { app, hostIdentity } from './state.js';
import { CAP, hasCap } from './caps.js';
import { activeHostID, hostDirectory, HostScopedMap, resourceKey } from './host-client.js';
import { modal, toast, toastError, contextMenu, promptDialog, confirmDialog } from './ui.js';
import { quotaResetAt, coldSend } from './usage.js';
import { register, shortcutOf } from './commands.js';
import { addAgentRowExtra, render as renderSidebar } from './sidebar.js';
import { drawerExtras } from './agents.js';
import { allPanes, paneOf, visiblePane, focusedPane, focusTerminal, writeTo, quickTo, quickSend, targetTerminal, setAgentPaste, setAgentDeliver, resumeRun, paneChips, addPaneMenuItem } from './terminals.js';
import { inNativeShell, shellHas, SHELL_CAP, shellUpgradeToast, screenCapture } from './bridge.js';
import * as M from './delivery-model.js';
import { htmlToMarkdown, richSummary, RICH_MAX } from './rich-paste-model.js';
import { wakeupPlaceholder } from './agentstate.js';
import { deliverEach, sendSummary, sendTargets, retargetDrops, codeRefFor } from './multisend-model.js';
import { keyTerminal } from './manual-agents.js';
import { displayName } from './agent-name.js';
import { codeContextFor, prepareCodeContext, finishCodeContext, renderCodeContexts, setCodeContextComposer, pastedCodeContext, codeContextLabel, pinnedCodeContexts, preparePins, finishPins, addQuote, foreignReference } from './code-context.js';
import { withCodeContext, joinCodeContexts, needsCodeText } from './code-context-model.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { hasFiles, isVscodeDrag, vscodePaths, safeForTerminal, dropText, checkFiles } from './drop-format.js';
import { deferRender } from './press.js';
import { count } from './perf.js';
import { pastedImages, tooManyImagesText, clipboardImageFile, unsupportedImagesText } from './clip-model.js';
import { confirmHanded } from './handed.js';
import { showError, errorView } from './error-detail.js';
import { errorLine } from './error-model.js';
import { resumePasteBar } from './resume-paste.js';
import { viewImage } from './images.js';
import { inlineURL } from './images-model.js';

// E-04: source/target context pairs the user already confirmed this page.
const foreignConfirmed = new Set();

if (!document.querySelector('link[data-loom="delivery"]')) document.head.append(h('link', { rel: 'stylesheet', href: asset('/css/delivery.css'), dataset: { loom: 'delivery' } }));

// 「复制即引用」 in an agent terminal (v1.5) is one of the delivery paths.
setAgentPaste(async (terminal, text, selection) => {
  const pending = pastedCodeContext(terminal, selection);
  const result = await deliver({ terminal, text, source: 'reference' });
  finishCodeContext(pending, result.ok);
  return result;
});
setCodeContextComposer(id => toggleComposer(id, true, { focus: false, compact: true }));
// A pasted or phone-frame image path (terminals.js pasteImage).
setAgentDeliver(deliver);
setChatDelivery(deliver, { openQueue, setQueued, resumeRun });

const agentName = displayName;
const queuedOf = (run) => app.agents.get(run)?.queued || 0;
const historyOf = (run) => app.agents.get(run)?.nativeHistory || 0;
const unknownOf = (run) => app.agents.get(run)?.nativeUnknown || 0;
const historyErrorOf = (run) => app.agents.get(run)?.nativeSourcesError || '';

// deliver({terminal? | run? | ctx?, text, submit?, source?, when?, focus?})
//   terminal/run/ctx: the target; with none, the current context's most
//     recently focused Agent terminal (v1.1 rule).
//   text: a string, or (target {terminal, run, cwd}) → string, for text that
//     depends on the target's cwd (references).
//   submit: press Enter after the paste (a complete instruction: fork, composer).
//   when: "auto" (default) | "queue" (queue even when idle) | "now" |
//     "steer" (Claude only: into its own input queue while it works).
//   notBefore: a time (ms) to send at instead (「稍后发送」, FT23-02).
//   notify: toast when queued (default; the composer shows it in place).
// A CLI started by hand in a terminal (no run, no queue) gets the quick-command
// write: loomd reads its screen and writes nothing into a dialog (D69).
// → Promise<{ok, delivered, queued, unknown?, notSent?, terminal, run, name, item?, error?}>.
// ok consumes the attempt, including unknown; only notSent permits retry.
// attempt/waitLink/signal (FT37-01): a whole message's id for loomd's
// duplicate check, how long it may wait for an unknown link, and a cancel.
export async function deliver({ terminal, run, ctx, text, images = [], submit = false, source = '', when = 'auto', notBefore = null, readonly = false, focus = true, notify = true, attempt = '', waitLink = 0, signal = null, onDispatch = null, valid = () => true, hostID = activeHostID(), target = null } = {}) {
  const hostApi = apiFor(hostID);
  const termsForHost = typeof app.terms?.bound === 'function' ? app.terms.bound(hostID) : app.terms;
  const agentsForHost = typeof app.agents?.bound === 'function' ? app.agents.bound(hostID) : app.agents;
  const pane = !target && terminal ? paneOf(terminal, hostID) : null;
  if (!target && !pane?.floating && (!valid() || activeHostID() !== hostID)) {
    return { ok: false, notSent: true, cancelled: true, error: '已取消' };
  }
  const t = target ? { terminal, run: target.run || null }
    : pane?.floating ? { terminal, run: run || pane.agent?.run || null }
    : M.resolveTarget({ terminal, run, ctx: ctx ?? app.ui.ctx }, { terms: termsForHost, agents: agentsForHost, pick: hostID === activeHostID() ? targetTerminal : () => null });
  if (t.error) { toast(t.error, 'warn'); return { ok: false, notSent: true, error: t.error }; }
  const p = paneOf(t.terminal, hostID);
  const termInfo = termsForHost?.get(t.terminal);
  const cwd = p?.info.cwdNow || p?.info.cwd || termInfo?.cwdNow || termInfo?.cwd || '';
  const imageList = Array.isArray(images) ? images.filter((img) => typeof img === 'string' && img.length > 0) : [];
  const body = M.cleanText(typeof text === 'function' ? text({ terminal: t.terminal, run: t.run, cwd }) : text);
  if (!body.trim() && !imageList.length) return { ok: false, notSent: true, error: '消息内容为空' };
  const dispatch = () => {
    if (!valid() || activeHostID() !== hostID) throw Object.assign(new Error('已取消，没有发送'), { notSent: true });
    onDispatch?.();
  };
  if (!t.run) {
    const manual = !!target || !!(p?.isAgentPane || termInfo?.unmanaged?.engine);
    const name = p?.info?.title || '终端';
    const unsupportedMode = notBefore ? '稍后发送' : when === 'queue' ? '排队发送' : when === 'interrupt' ? '打断并发送' : when === 'steer' ? '插话' : '';
    if (unsupportedMode) {
      const error = manual
        ? `手动启动的 CLI 不支持「${unsupportedMode}」，消息未发送`
        : `普通终端不支持「${unsupportedMode}」，消息未发送`;
      if (notify) toast(error, 'warn');
      return { ok: false, notSent: true, error, terminal: t.terminal, run: null, name };
    }
    const discussPrefix = M.DISCUSS_PREFIX || '只读调查，不修改文件。只回答，不执行修改或会改变外部状态的命令。';
    const textBody = body.trim() ? (readonly ? discussPrefix + body : body) : (readonly ? discussPrefix : '');
    // A manual or plain terminal write can wait behind earlier terminal input.
    // Check the caller now and again in the queued callback immediately before its HTTP write.
    if (!valid() || activeHostID() !== hostID) return { ok: false, notSent: true, error: '已取消', terminal: t.terminal, run: null, name };
    const payload = textBody ? M.directPayload(textBody, { agent: true }) : '';
    const sent = manual ? await quickSend(t.terminal, payload, submit, { hostID, target, ...(source ? { source } : {}), ...(imageList.length ? { images: imageList } : {}), attempt, waitLink, onDispatch: dispatch, valid: () => valid() && activeHostID() === hostID }) : null;
    const sentMsg = sent?.message ? M.normalizeDeliveryError(sent.message, source) : '';
    const plainText = imageList.length ? (textBody ? `${imageList.join(' ')} ${textBody}` : imageList.join(' ')) : textBody;
    let plainCancelled = false;
    const plainValid = () => {
      if (valid() && activeHostID() === hostID) return true;
      plainCancelled = true;
      return false;
    };
    const ok = manual ? sent.ok : await writeTo(t.terminal, M.directPayload(plainText, { bracketedMode: !!p?.bracketedMode, submit }), hostID, plainValid);
    const cancelled = manual ? !!sent?.cancelled : plainCancelled;
    const unknown = manual ? M.isDeliveryUnknown(sent) : (!ok && !plainCancelled);
    if (unknown && notify) toast(M.UNKNOWN_DELIVERY_MESSAGE, 'warn');
    else if (!ok && sentMsg && notify) toast(sentMsg, 'warn');
    if (ok && focus && valid() && activeHostID() === hostID) focusTerminal(t.terminal);
    return { ok: ok || unknown, delivered: ok, queued: false, unknown, notSent: manual ? !!sent?.notSent : plainCancelled, status: sent?.status, code: sent?.code, attempt, hostID, target, error: unknown ? '' : cancelled ? '已取消' : sentMsg, note: sentMsg, ...(cancelled ? { cancelled: true } : {}), terminal: t.terminal, run: null, name };
  }
  // FT34-04: an Agent handed to a fork asks once before taking a message.
  const name = agentName(t.run);
  if (target && hostID !== activeHostID()) return { ok: false, notSent: true, error: '请切到消息所属主机再发送' };
  if (!valid() || activeHostID() !== hostID) return { ok: false, notSent: true, cancelled: true, scopeChanged: true, error: '已取消', terminal: t.terminal, run: t.run };
  const confirmedHanded = await confirmHanded(t.run, { valid });
  if (!valid() || activeHostID() !== hostID) return { ok: false, notSent: true, cancelled: true, scopeChanged: true, error: '已取消', terminal: t.terminal, run: t.run };
  if (!confirmedHanded) return { ok: false, notSent: true, cancelled: true, error: '已取消', terminal: t.terminal, run: t.run };
  try {
    const bodyText = body.trim() ? body : '';
    const res = await hostApi.enqueue(t.run, { text: bodyText, ...(imageList.length ? { images: imageList } : {}), submit, source, when, ...(target ? { target } : {}), ...(readonly ? { readonly: true } : {}), ...(notBefore ? { notBefore: new Date(notBefore).toISOString() } : {}) }, { attempt, waitLink, signal, onDispatch: dispatch });
    if (!res) throw Object.assign(new Error('未收到有效投递回执'), { mayHaveBeenDelivered: true });
    if (res.delivered) { if (focus && valid() && activeHostID() === hostID) focusTerminal(t.terminal); }
    else if (res.pasted) toast(res.note, 'warn'); // BG103-04: in the CLI's input box, no Enter
    else if (notify) toast(M.queuedMessage(res, name));
    if (res.queue && valid()) setQueued(t.run, M.queueCounts(res.queue).pending, M.queueCounts(res.queue).history, res.queue?.nativeSourcesError || '', hostID);
    const unknown = M.isDeliveryUnknown(res);
    return { ok: true, delivered: !!res.delivered, queued: !res.delivered && !res.pasted && !res.item?.native && !unknown, unknown, native: res.item?.native || null, pasted: !!res.pasted, steered: !!res.steered, attempt, hostID, target, status: res.status, code: res.code, note: res.note || '', terminal: t.terminal, run: t.run, name, item: res.item, queue: res.queue, position: M.queuedPosition(res) };
  } catch (e) {
    if (!e.notSent) {
      if (notify) toast(M.UNKNOWN_DELIVERY_MESSAGE, 'warn');
      return { ok: true, unknown: true, delivered: false, queued: false, attempt, hostID, target, status: e.status, code: e.code, note: errorLine(e), terminal: t.terminal, run: t.run, name };
    }
    toastError('发给 Agent 失败：', e);
    return { ok: false, notSent: true, error: errorLine(e), status: e.status, code: e.code, terminal: t.terminal, run: t.run, name };
  }
}

// Where a target Agent reads paths from: its terminal's current directory (a
// hand-started CLI's own directory first). key: a run or a manual-agents
// targetKey.
export function targetCwd(key) {
  const a = app.agents.get(key);
  const term = a?.terminal || keyTerminal(key);
  const t = term && (paneOf(term)?.info || app.terms.get(term));
  return (!a && t?.unmanaged?.cwd) || t?.cwdNow || t?.cwd || a?.cwd || '';
}
// The CLI engine behind a target key.
const targetEngine = (key) => app.agents.get(key)?.engine || app.terms.get(keyTerminal(key))?.unmanaged?.engine || '';

// The card count changes on the server; show the new one before the refetch.
function setQueued(run, n, history, error, hostID = activeHostID()) {
  const a = (typeof app.agents?.bound === 'function' ? app.agents.bound(hostID) : hostID === activeHostID() ? app.agents : null)?.get(run);
  if (!a) return;
  const nextHistory = history ?? (a.nativeHistory || 0);
  const nextError = error ?? (a.nativeSourcesError || '');
  if (a.queued !== n || (a.nativeHistory || 0) !== nextHistory || (a.nativeSourcesError || '') !== nextError) {
    a.queued = n; a.nativeHistory = nextHistory; a.nativeSourcesError = nextError;
    if (hostID === activeHostID()) { render(); renderSidebar(); bus.emit('delivery-queue', run); }
  }
}

// ---------- badges ----------
function badge(run, { tabbable = true, hostID } = {}) {
  const n = queuedOf(run), history = historyOf(run), unknown = typeof unknownOf === 'function' ? unknownOf(run) : 0, error = historyErrorOf(run);
  const quiet = !n && !error && !unknown;
  return h('button.dq-badge', { type: 'button', dataset: { run, ...(quiet ? { quiet: '1' } : {}) }, tabIndex: tabbable ? 0 : -1, title: '查看排队消息和只读的原生交接记录',
    'aria-label': `${agentName(run)}：${M.queueLabel(n, history, error)}，打开消息状态`,
    onclick: (e) => { e.stopPropagation(); if (hostID) openQueue(run, { hostID }); else openQueue(run); }, onmousedown: (e) => e.stopPropagation() }, icon('send'), M.queueLabel(n, history, error));
}
addAgentRowExtra((a) => (a?.run && (a.queued > 0 || a.nativeHistory > 0 || a.nativeSourcesError) ? { node: badge(a.run, { tabbable: false, hostID: a.hostID }), label: M.queueLabel(a.queued, a.nativeHistory, a.nativeSourcesError) } : null));
drawerExtras.push((a) => (a.queued > 0 || a.nativeHistory > 0 || a.nativeSourcesError ? badge(a.run, { hostID: a.hostID }) : null));

// Pane headers: the badge, and the composer toggle on Agent panes.
function render() {
  if (deferRender(render)) return;
  count('render.delivery');
  for (const p of allPanes()) {
    if (p.kind !== 'terminal') continue;
    const head = p.el.querySelector('.pane-head');
    if (!head) continue;
    const run = p.agent?.run;
    const n = run ? queuedOf(run) : 0;
    const history = run ? historyOf(run) : 0;
    const unknown = run && typeof unknownOf === 'function' ? unknownOf(run) : 0;
    const error = run ? historyErrorOf(run) : '';
    let b = head.querySelector('.dq-badge');
    if (!n && !history && !error) b?.remove();
    else if (!b || b.dataset.run !== run || b.dataset.n !== `${n}:${history}:${unknown}:${error}`) {
      b?.remove();
      b = badge(run, { hostID: p.hostID });
      b.dataset.n = `${n}:${history}:${unknown}:${error}`;
      if (n && !history && !unknown && !error) b.dataset.queueOnly = '1';
      head.insertBefore(b, head.querySelector('.acts'));
    }
    const acts = head.querySelector('.acts');
    let tg = acts?.querySelector('.dq-toggle');
    const ownComposers = p.hostID && typeof composers.bound === 'function' ? composers.bound(p.hostID) : composers;
    if (!run) {
      tg?.remove();
      if (ownComposers.has(p.id)) closeComposer(p.id, { refocus: false, hostID: p.hostID });
      const tag = discussTags.get(p);
      if (tag) tag.hidden = true;
      continue;
    }
    if (acts && !tg) {
      tg = h('button.icon-btn.dq-toggle', { type: 'button', title: `消息输入框 (${shortcutOf('agentComposer')})：Enter 发送，Shift+Enter 换行`, 'aria-label': '打开消息输入框',
        onmousedown: (e) => e.preventDefault?.(),
        onclick: () => toggleComposer(p.id, undefined, { hostID: p.hostID }) }, icon('edit'));
      acts.prepend(tg);
      markDraft(p.id);
    }
    const previous = ownComposers.get(p.id);
    if (previous && previous.run !== run) closeComposer(p.id, { refocus: false, hostID: p.hostID });
    else if (previous && !document.contains(previous.el)) toggleComposer(p.id, true, { focus: false, compact: previous.compact, hostID: p.hostID });
    else previous?.sync(); // its placeholder too (FT99-02 wake-up hint, FT75-01 steer)
  }
  for (const [id, c] of [...composers]) {
    const p = paneOf(id);
    if (p && p.agent?.run !== c.run) {
      const tag = discussTags.get(p);
      if (tag) tag.hidden = true;
      closeComposer(id, { refocus: false });
    }
  }
}
const renderSoon = soon(() => render());
bus.on('agents', (d) => { if (!d?.wsID || d.wsID === app.wsId) renderSoon(); });
bus.on('agents', (d) => { if (d?.wsID && d.wsID !== app.wsId) return; for (const c of composers.values()) c.checkSteer?.(); });
bus.on('terminals-changed', renderSoon);

// ---------- queue dialog ----------
// FT126-04: where an automation message came from, and its switch.
function openOrigin(j) {
  if (j.kind === 'term') {
    if (!app.terms.has(j.id)) { toast('那个终端已经关闭了', 'warn'); return; }
    dialog?.close?.();
    focusTerminal(j.id);
  } else if (j.kind === 'mr') {
    dialog?.close?.();
    bus.emit('open-mr', { repo: j.repo, number: j.number }); // the MR feature opens it, when on
  }
}
async function stopAuto(patch, name) {
  const hostApi = apiFor(activeHostID());
  try {
    await hostApi.updateAutomationSettings(patch);
    toast(`已关掉「${name}」，之后不再自动发这类消息；已排着的照旧，可在设置 · 自动化里重新打开`);
  } catch (e) { toastError('没有关掉：', e); }
}
let dialog = null; // {run, list, refresh}
export async function openQueue(run, { source = null, hostID = activeHostID() } = {}) {
  if (hostID && typeof activeHostID === 'function' && hostID !== activeHostID()) {
    toast('请切到该 Agent 所属主机再查看排队消息', 'warn');
    return;
  }
  const ws = app.wsId;
  const hostApi = apiFor(hostID);
  if (dialog) { dialog.close?.(); }
  const list = h('ol.dq-list', { 'aria-label': '排队消息和原生交接记录' });
  const hold = h('p.dq-hold', { role: 'status' });
  const me = { run, list };
  dialog = me;
  // Serialize reads without dropping the full-item generation and identity
  // guards. A successful write invalidates every read that started before it.
  let revision = 0, request = 0, detached = false;
  let reading = null, dirty = false, receipt = 0;
  let writeRevision = 0, writing = 0;
  me._renderedKey = null; me._editingLi = null; me._deferredView = null; me._sendButtons = [];
  const hasActiveEdit = () => !!(me._editingLi && me._editingLi._queueEditing && list.contains(me._editingLi));
  // A dialog owns its reads: its replacement must not join an older snapshot
  // through the API's global dedupe, even when transport cancellation is late.
  const reads = new AbortController();
  const detach = () => { detached = true; reads.abort(); };
  const current = () => !detached && dialog === me && activeHostID() === hostID && app.wsId === ws;
  const act = async (fn, okMsg) => {
    if (!current()) return;
    request++; revision++; writeRevision++; writing++;
    try {
      const v = await fn();
      if (!current()) return;
      receipt++;
      if (reading) dirty = true;
      if (okMsg) toast(v.item?.native ? M.nativeLabel(v.item) : M.isDeliveryUnknown(v) ? M.UNKNOWN_DELIVERY_MESSAGE : v.delivered === false && v.queue?.nativeHistory ? '交接状态已更新，请查看记录' : okMsg);
      show(v.queue || v, { force: true });
    } catch (e) { if (current()) { if (M.isDeliveryUnknown(e)) toast(`${M.UNKNOWN_DELIVERY_MESSAGE}：${errorLine(e)}`, 'warn'); else toastError('', e); if (!hasActiveEdit()) me._renderedKey = null; refresh(); } }
    finally { writing--; }
  };
  function refresh() {
    // Queued-message events refetch this list; keep a pressed action row until
    // its click is delivered, then re-read the latest queue.
    if (!current() || deferRender(refresh)) return;
    dirty = true;
    if (reading) return reading;
    reading = (async () => {
      try {
        while (dirty && current()) {
          dirty = false;
          const before = receipt, mine = ++request;
          // A read supersedes rows only when it is shown. Keep them actionable
          // while it is in flight; request/receipt still reject stale replies.
          try {
            const v = await hostApi.queue(run, { signal: reads.signal });
            if (!current()) return;
            if (before !== receipt || mine !== request) dirty = true;
            else if (!dirty) show(v);
          } catch (e) {
            if (!current()) return;
            if (before !== receipt || mine !== request) dirty = true;
            else if (!dirty && !hasActiveEdit()) { me._renderedKey = null; me._sendButtons = []; list.replaceChildren(h('li.dq-empty', errorView(e, '读取失败：'))); }
          }
        }
      } finally { reading = null; }
    })();
    return reading;
  }
  // AG-03: loomd refuses 「立即发送」 while the Agent waits on a question (a
  // paste plus Enter would pick the permission menu's default); both buttons
  // say so and the hold line offers the way to answer.
  let blocked = '';
  function show(v) {
    if (!current()) return;
    const { force = false } = arguments[1] || {};
    if (source) {
      v = M.nativeSourceView(v, source, ws);
      if (!v) { me._renderedKey = null; me._sendButtons = []; list.replaceChildren(h('li.dq-empty', { role: 'alert' }, '原交接记录的来源已变化，请从当前会话重新打开')); return; }
    }
    const counts = M.queueCounts(v, !!source);
    const waitingBlocked = M.sendNowBlocked(v.state);
    const unknownItems = !source ? (v.items || []).filter(it => it.deliveryUnknown || it.native && it.native.state !== 'accepted') : [];
    const unknownBlocked = unknownItems.length ? '有接收结果未知的记录，请查看原会话；不会再次发送' : '';
    blocked = waitingBlocked || unknownBlocked;
    if (!source) {
      const card = app.agents.get(run);
      if (card && (card.nativeUnknown || 0) !== unknownItems.length) {
        card.nativeUnknown = unknownItems.length;
        if (typeof render === 'function') render();
      }
      setQueued(run, counts.pending, counts.history, v.nativeSourcesError || '');
    }
    const pending = !source && v.items.some(it => M.queuedActions(it).send);
    if (me.flush) { me.flush.disabled = !!blocked || !pending; me.flush.title = blocked || '按顺序立即发送全部排队消息'; }
    const acceptedIds = !source ? (v.items || []).filter(it => it.native?.state === 'accepted').map(it => it.id) : [];
    if (me.clearNative) { me.clearNative.hidden = !acceptedIds.length; me.clearNative.disabled = !acceptedIds.length; me.clearNative.title = '隐藏所有 Codex 已接收的只读记录；不会撤回已发送给 Codex 的消息'; }
    for (const sb of me._sendButtons || []) {
      sb.btn.disabled = !!blocked;
      sb.btn.title = blocked || sb.sendTitle;
    }
    const term = app.agents.get(run)?.terminal;
    // FT16-02: a closed or exited Agent delivers nothing; resuming its
    // session moves the messages to the new run.
    const out = M.pastedOutNote(v.pastedOut, Date.now());
    const reason = v.hold || v.notice || (pending ? '马上送达' : '交接记录只供查看；移除记录不会撤回已输入或可能已输入的消息');
    // Keep the current wait reason first, with a distinct delivery notice after it.
    hold.replaceChildren(out ? h('span.dq-out', out) : '', out && v.items.length ? ' · ' : '', v.items.length ? reason : (v.notice || ''),
      v.items.length && v.notice && v.notice !== reason ? ` · ${v.notice}` : '',
      waitingBlocked && pending && term ? h('button.dq-last-act.dq-answer', { type: 'button', onclick: () => { me.close?.(); focusTerminal(term); } }, '去回答') : '',
      !waitingBlocked && unknownItems.length && term ? h('button.dq-last-act.dq-inspect-term', { type: 'button', onclick: () => { me.close?.(); focusTerminal(term); } }, '查看终端') : '',
      unknownItems.length && pending ? h('button.dq-last-act.dq-clear-unknown', { type: 'button', onclick: async () => {
        if (typeof writing === 'number' && writing) return;
        if (me._deferredView || !me.view) { toast('排队列表正在编辑或有未应用更新，请先完成或取消编辑后再操作', 'warn'); return; }
        const snapView = me.view;
        const snapWrite = typeof writeRevision === 'number' ? writeRevision : 0;
        const targets = (snapView.items || []).filter(it => it.deliveryUnknown || it.native && it.native.state !== 'accepted');
        if (!targets.length) return;
        const body = `仅移除这 ${targets.length} 条接收结果未知的 Argo 记录；不会撤回已输入或可能已输入的消息，也不会重新发送它们。移除后其余排队消息可继续发送。`;
        if (!await confirmDialog('移除未知记录并继续？', body, { ok: '移除未知记录' })) return;
        if (!current() || (typeof writing === 'number' && writing) || (typeof writeRevision === 'number' && writeRevision !== snapWrite) || me.view !== snapView || me._deferredView) {
          toast('消息状态已变化，未移除记录；请确认后重试', 'warn');
          return;
        }
        await act(async () => {
          let latest = snapView;
          for (const u of targets) {
            latest = u.native ? await hostApi.hideNativeQueued(run, u.id) : await hostApi.withdrawQueued(run, u.id);
          }
          return latest;
        }, '已移除未知记录；不会撤回已发消息，其余排队消息可继续发送');
      } }, '已核对，移除未知记录并继续') : '',
      v.ended && pending ? h('button.dq-last-act.dq-resume', { type: 'button', title: '续接这个 Agent 的会话，排队消息随它移过去', onclick: () => { me.close?.(); resumeRun(run); } }, '续接并送达') : '');
    const key = typeof M.queueListKey === 'function' ? M.queueListKey(v) : null;
    if (!force && typeof hasActiveEdit === 'function' && hasActiveEdit()) {
      me._deferredView = key !== null && key === me._renderedKey ? null : v;
      return;
    }
    if (!force && key !== null && key === me._renderedKey) return;
    request++; revision++;
    me.view = v;
    me._renderedKey = key;
    me._deferredView = null;
    me._editingLi = null;
    me._sendButtons = [];
    const later = (v.later || []).map(laterItem);
    const earlier = (v.nativeSources || []).map(ref => h('li.dq-item.dq-native-source',
      h('div.dq-meta', `续接前交接 ${ref.nativeHistory} 条 · ${ref.sourceRun}`),
      h('button.btn.sm', { type: 'button', title: '只读查看原运行的正文与接收状态，不能再次发送',
        onclick: () => openQueue(ref.sourceRun, { source: ref, hostID }) }, '查看原交接记录')));
    if (v.nativeSourcesError) earlier.unshift(h('li.dq-empty', { role: 'alert' }, v.nativeSourcesError));
    if (v.laterError) later.unshift(h('li.dq-empty', { role: 'alert' }, v.laterError));
    if (!v.items.length && !later.length && !earlier.length) { list.replaceChildren(h('li.dq-empty', source ? '原交接记录已移除' : v.moved?.count ? `${v.moved.count} 条已移到续接后的 Agent` : '没有排队的消息')); return; }
    const order = v.items.map((x) => x.id);
    list.replaceChildren(...v.items.map((it, i) => M.queuedActions(it).readonly || source ? nativeItem(it) : item(it, i, order)), ...later, ...earlier);
  }
  // FT23-02: a scheduled message waits in loomd until its time, then joins
  // the end of the queue above.
  function rowCurrent(row, rev) {
    return current() && revision === rev && list.contains(row);
  }
  function actionRowCurrent(row, it, write) {
    // Starting a refresh invalidates full reads, not an unchanged visible
    // action row. Writes also invalidate confirmations, including rows a read
    // recreated while a write was pending.
    return current() && !writing && writeRevision === write && list.contains(row) && me.view?.items.includes(it);
  }
  async function readFull(it, row, rev, later = false) {
    const valid = () => rowCurrent(row, rev) && !row._queueEditing;
    if (!valid()) throw new Error('消息状态已变化，请重新打开');
    const full = await hostApi.queueItem(run, it.id, { signal: reads.signal });
    if (!valid() || !M.queueFullMatches(me.view, it, full, run, ws, later)) {
      throw new Error('消息或会话已变化，请刷新后查看');
    }
    return full.item;
  }
  function fullText(it, row, rev, later = false, loaded = () => {}) {
    const imgFallback = (x) => (x?.images?.length > 1 ? `[${x.images.length} 张图片]` : x?.images?.length === 1 ? '[图片]' : '');
    const pre = h('pre.dq-text');
    let complete = false;
    const details = h('details', { ontoggle: async () => {
      if (!details.open || complete) return;
      pre.textContent = '读取中…';
      try {
        const full = await readFull(it, row(), rev, later);
        if (!details.open || !rowCurrent(row(), rev) || row()._queueEditing) return;
        pre.textContent = full.text || (full.images?.length ? full.images.join('\n') : imgFallback(full));
        loaded(full);
        complete = true;
      } catch (e) { if (rowCurrent(row(), rev)) pre.textContent = e.message; }
    } }, h('summary.dq-text', M.preview(it.text, 240) || imgFallback(it), it.truncatedFields?.length ? '（预览，展开查看全文）' : ''), pre);
    const copy = h('button.btn.sm.dq-copy', { type: 'button', onclick: async () => {
      try {
        await copyLater(readFull(it, row(), rev, later), full => {
          if (!rowCurrent(row(), rev) || row()._queueEditing) throw new Error('消息状态已变化，请重新复制');
          return full.text || (full.images?.length ? full.images.join('\n') : '');
        });
        if (rowCurrent(row(), rev)) toast('已复制全文');
      } catch (e) { if (rowCurrent(row(), rev)) toastError('复制失败：', e); }
    } }, '复制全文');
    return h('div', details, copy);
  }
  function laterItem(it) {
    const rev = revision;
    let li;
    li = h('li.dq-item.dq-later', fullText(it, () => li, rev, true),
      h('div.dq-meta', h('span.dq-at', M.laterText(it.not_before)), it.images?.length ? h('span.dq-src.dq-img-count', `附图 ${it.images.length} 张`) : null, it.source ? h('span.dq-src', M.sourceLabel(it.source)) : null),
      h('div.dq-acts', h('button.btn.sm.danger', { type: 'button', 'aria-label': `取消 ${M.laterText(it.not_before)} 的定时消息`, onclick: () => act(() => hostApi.withdrawQueued(run, it.id), '已取消定时发送') }, '取消')));
    return li;
  }
  function nativeItem(it) {
    const native = !!it.native, label = native ? M.nativeLabel(it) : '终端接收结果未知', rev = revision, write = writeRevision;
    const status = full => (native ? full.native?.note : full.deliveryUnknown) || '请查看原会话';
    const note = h('p.dq-hold', status(it));
    const unknown = !native || it.native.state !== 'accepted';
    const removal = (native ? '仅隐藏这条 Argo 记录；不会撤回已经或可能交给 Codex 的消息。'
      : '仅移除这条 Argo 记录；不会撤回已输入或可能已输入原终端的消息，也不会再次发送。')
      + (unknown ? '移除后其余排队消息可继续发送。' : '');
    let li;
    li = h('li.dq-item.dq-native',
      h('div.dq-meta', h('strong', label), it.images?.length ? h('span.dq-src.dq-img-count', `附图 ${it.images.length} 张`) : null, it.source ? h('span.dq-src', M.sourceLabel(it.source)) : null),
      fullText(it, () => li, rev, false, full => { note.textContent = status(full); }),
      note,
      it.target?.session ? h('div.dq-meta', `原会话：${it.target.session}`) : null,
      h('button.btn.sm', { type: 'button', title: removal, onclick: async () => {
        if (!await confirmDialog('移除交接记录？', removal, { ok: '移除记录' })) return;
        if (!actionRowCurrent(li, it, write)) {
          toast(writing ? '消息状态正在更新，未重复移除记录' : '消息或会话已变化，未移除记录；请重新打开后操作', 'warn');
          if (!writing) refresh();
          return;
        }
        await act(() => native ? hostApi.hideNativeQueued(run, it.id) : hostApi.withdrawQueued(run, it.id),
          native ? '已移除 Argo 记录；Codex 消息未撤回' : '已移除 Argo 记录；没有再次发送');
      } }, '移除 Argo 记录'));
    return li;
  }
  function item(it, i, order) {
    const rev = revision, write = writeRevision;
    const actionable = () => actionRowCurrent(li, it, write) && !M.queuedActions(it).readonly;
    let li;
    const text = fullText(it, () => li, rev);
    const a = M.queuedActions(it);
    const auto = M.automationOrigin(it);
    const src = auto
      ? h(auto.jump ? 'button.dq-src.dq-origin' : 'span.dq-src.dq-origin', { type: auto.jump ? 'button' : undefined, title: auto.title, onclick: auto.jump ? () => openOrigin(auto.jump) : undefined }, auto.text)
      : it.source ? h('span.dq-src', M.sourceLabel(it.source)) : null;
    const meta = h('div.dq-meta', it.parked && !a.detached ? h('span.dq-parked', { title: '这条在打断前排队，会话随后被清空（/clear）：不会自动送进新会话，要送就点「立即发送」，不要就撤回' }, '会话已清空，不会自动送出') : null, a.mark ? h('span.dq-pasted', a.mark) : null, it.images?.length ? h('span.dq-src.dq-img-count', `附图 ${it.images.length} 张`) : null, src, a.detached ? null : it.submit ? h('span.dq-enter', { title: '送达后按回车提交' }, '发送后回车') : h('span', '只粘贴，不回车'));
    const sendBtn = a.send ? h('button.btn.sm.dq-send-now', { type: 'button', disabled: !!blocked, title: blocked || a.sendTitle, onclick: () => { if (actionable() && !blocked) return act(() => hostApi.sendQueued(run, it.id), '已发送'); } }, a.send) : null;
    if (sendBtn) me._sendButtons.push({ btn: sendBtn, sendTitle: a.sendTitle });
    li = h('li.dq-item', text, meta,
      h('div.dq-acts',
        sendBtn,
        a.editable ? h('button.btn.sm', { type: 'button', onclick: () => edit() }, '编辑') : null,
        i > 0 && !me.view.items.some(x => x.deliveryUnknown || x.native && x.native.state !== 'accepted') && !M.queuedActions(me.view.items[i - 1]).readonly ? h('button.btn.sm', { type: 'button', 'aria-label': '上移', title: '上移', onclick: () => { if (!actionable() || blocked) return; const o = [...order]; [o[i - 1], o[i]] = [o[i], o[i - 1]]; act(() => hostApi.reorderQueue(run, o)); } }, '↑') : null,
        i < order.length - 1 && !me.view.items.some(x => x.deliveryUnknown || x.native && x.native.state !== 'accepted') && !M.queuedActions(me.view.items[i + 1]).readonly ? h('button.btn.sm', { type: 'button', 'aria-label': '下移', title: '下移', onclick: () => { if (!actionable() || blocked) return; const o = [...order]; [o[i + 1], o[i]] = [o[i], o[i + 1]]; act(() => hostApi.reorderQueue(run, o)); } }, '↓') : null,
        h('button.btn.sm.danger', { type: 'button', onclick: () => { if (actionable()) return act(() => hostApi.withdrawQueued(run, it.id), a.withdrawn); } }, '撤回'),
        auto?.off ? h('button.btn.sm', { type: 'button', title: '关掉发这条消息的自动化开关；已经排着的照旧，可在设置里重新打开', onclick: () => stopAuto(auto.off, auto.offName) }, '这类以后别自动发') : null));
    async function edit() {
      if (!actionable()) return;
      let full;
      try { full = await readFull(it, li, rev); }
      catch (e) { if (rowCurrent(li, rev)) toastError('读取全文失败：', e); return; }
      if (!rowCurrent(li, rev) || li._queueEditing || !M.queuedActions(full).editable || full.deliveryUnknown) return;
      li._queueEditing = true;
      me._editingLi = li;
      const fullBody = typeof full.text === 'string' ? full.text : '';
      const hasImages = Array.isArray(full.images) && full.images.length > 0;
      const ta = h('textarea.text.dq-edit', { 'aria-label': '编辑排队消息', rows: Math.min(12, Math.max(3, fullBody.split('\n').length)), ...(hasImages ? { placeholder: '附带图片（正文可留空）' } : {}) });
      ta.value = fullBody;
      const enter = h('input', { type: 'checkbox', checked: full.submit });
      li.replaceChildren(ta, ...(hasImages ? [h('div.dq-meta', h('span.dq-src.dq-img-count', `附图 ${full.images.length} 张`))] : []), h('label.dq-check', enter, '送达后按回车'),
        h('div.dq-acts',
          h('button.btn.sm.primary', { type: 'button', onclick: () => {
            if (!current() || writing || !list.contains(li) || !li._queueEditing) return;
            if (!ta.value.trim() && !hasImages) { toast('消息内容为空', 'warn'); return; }
            act(() => hostApi.editQueued(run, it.id, { text: ta.value, submit: enter.checked }));
          } }, '保存'),
          h('button.btn.sm', { type: 'button', onclick: () => {
            li._queueEditing = false;
            if (me._editingLi === li) me._editingLi = null;
            const next = me._deferredView || me.view;
            me._deferredView = null;
            if (next) show(next, { force: true });
            else refresh();
          } }, '取消')));
      ta.focus();
    }
    return li;
  }
  const onAgents = (d) => {
    if (d?.hostID && d.hostID !== hostID) return;
    if (d?.wsID && d.wsID !== ws) return;
    if (dialog === me) refresh();
  };
  const offAgents = bus.on('agents', onAgents);
  const leave = () => { detach(); me.close?.(); };
  const offHost = bus.on('host', leave), offWorkspace = bus.on('workspace', leave);
  const done = modal({
    title: source ? `原交接记录 · ${source.sourceRun}` : `消息状态 · ${agentName(run)}`,
    body: h('div.dq-dialog', hold, list),
    onDispose: detach,
    init: (ctl) => {
      me.close = () => ctl.close(null);
      const footerBtns = [...ctl.box.querySelectorAll('footer .btn')];
      me.flush = footerBtns.find((b) => b.textContent === '全部立即发送') || null;
      me.clearNative = footerBtns.find((b) => b.textContent === '清除已接收记录') || null;
      if (me.clearNative) { me.clearNative.hidden = true; me.clearNative.disabled = true; }
      refresh();
    },
    buttons: [
      // AG-16: asks first; only the messages it named are withdrawn.
      ...(source ? [] : [{ label: '清空', danger: true, onClick: async () => {
        const v = me.view;
        if (me._deferredView) { toast('排队列表正在编辑或有未应用更新，请先完成或取消编辑后再清空', 'warn'); return false; }
        const ids = [...(v?.items || []).filter(it => !M.queuedActions(it).readonly), ...(v?.later || [])].map((x) => x.id);
        if (!ids.length) return false;
        if (await confirmDialog('清空排队消息？', M.clearQuestion(v), { ok: '清空', danger: true })) {
          if (!current() || writing) return false;
          if (me._deferredView || me.view !== v) { toast('排队消息已变化，未清空；请确认后再试', 'warn'); return false; }
          await act(() => hostApi.clearQueue(run, ids), '已清空');
        }
        return false;
      } },
      { label: '清除已接收记录', onClick: async () => {
        if (writing) return false;
        const v = me.view;
        if (me._deferredView || !v) { toast('排队列表正在编辑或有未应用更新，请先完成或取消编辑后再清除', 'warn'); return false; }
        const ids = (v.items || []).filter(it => it.native?.state === 'accepted').map(it => it.id);
        if (!ids.length) return false;
        const snapWrite = writeRevision;
        if (await confirmDialog('清除已接收记录？', `隐藏这 ${ids.length} 条 Codex 已接收的 Argo 记录？不会撤回已发送给 Codex 的消息。`, { ok: '清除记录' })) {
          if (!current() || writing || writeRevision !== snapWrite || me.view !== v || me._deferredView) {
            toast('消息状态已变化，未清除记录；请确认后重试', 'warn');
            return false;
          }
          await act(() => hostApi.hideNativeAccepted(run, ids), '已清除已接收的 Argo 记录；Codex 消息未撤回');
        }
        return false;
      } },
      { label: '全部立即发送', onClick: async () => { if (writing || blocked || !me.view?.items.some(it => M.queuedActions(it).send)) return false; await act(() => hostApi.flushQueue(run), '已发送'); return false; } }]),
      { label: '关闭', primary: true, value: null },
    ],
  });
  await done;
  detach();
  offAgents(); offHost(); offWorkspace();
  if (dialog === me) dialog = null;
}

// ---------- composer ----------
const composers = new HostScopedMap(); // terminal id -> {el, ta}
// AG-02 / FT83-01: the draft belongs to the Agent run, not to the open
// composer: closing it (×, Esc) keeps the text, the caret and the cut
// references; localStorage (per host, like the sent history) brings them
// back after a reload, reconnect or upgrade; only a successful send or an
// emptied box clears it.
const sessionStore = (() => { try { return window.sessionStorage; } catch { return null; } })();
const localStore = (() => { try { return window.localStorage; } catch { return null; } })();
let draftBox = { key: undefined, map: new Map() };
function draftsNow(key = M.draftKey(hostIdentity())) {
  if (key !== draftBox.key) draftBox = { key, map: M.loadDrafts(localStore, key) };
  return draftBox;
}
window.addEventListener('storage', (e) => { if (e.key && e.key === draftBox.key) draftBox = { key: e.key, map: M.loadDrafts(localStore, e.key) }; });
const runOfTerm = (id) => paneOf(id)?.agent?.run || '';
const draftOf = (id) => draftsNow().map.get(runOfTerm(id)) || null;
// Automatic debate messages wait while a live window has user input staged.
// Only terminal IDs leave this page; the draft stays in its existing store.
export const composerDraftTerminals = () => [...app.terms.keys()].filter((id) => {
  const composer = composers.get(id);
  const chat = paneOf(id)?.chat;
  return !!(composer ? composer.ta.value : draftOf(id)?.text)?.trim() || !!chat?.input.value.trim() || !!chat?.attachments.length || !!chat?.uploading;
});
// The references already cut (pins, quotes): label and text, so a restored
// draft sends what the user saw.
function cutReferences(id) {
  const p = paneOf(id);
  const cwd = p?.info.cwdNow || p?.info.cwd || '';
  return pinnedCodeContexts(id).filter((pin) => pin.text).map((pin) => ({ label: pin.quote?.label || codeContextLabel(pin, cwd), title: pin.quote?.title || '', text: pin.text }));
}
function saveDraft(id, text, caret = text.length, owner = null, consumedPins = null) {
  const hostID = owner?.hostID ?? activeHostID(), p = paneOf(id, hostID);
  const run = owner?.run ?? p?.agent?.run;
  if (run) {
    const key = owner ? owner.key : M.draftKey(hostIdentity());
    const ws = owner?.ws ?? p?.ws ?? app.wsId ?? '';
    const map = draftBox.key === key ? draftBox.map : M.loadDrafts(localStore, key);
    const was = map.get(run);
    const focused = activeHostID() === hostID && app.wsId === ws && p?.agent?.run === run && p.ws === ws;
    const refs = focused ? cutReferences(id) : dropConsumedRefs(was?.refs, consumedPins);
    if ((was?.text || '') !== text || (was?.caret ?? 0) !== caret || JSON.stringify(was?.refs || []) !== JSON.stringify(refs)) {
      M.setDraft(map, localStore, key, run, { text, caret, refs, ws });
      if (focused) markDraft(id);
    }
  }
  // Presence follows the live field, even when a quick send cleared it before
  // persistence ran, or a hand-started CLI has no managed run draft store.
  bus.emit('composer-draft');
}
function dropConsumedRefs(saved, pins) {
  const list = Array.isArray(saved) ? saved : [];
  if (!list.length || !Array.isArray(pins) || !pins.length) return list;
  const counts = new Map();
  for (const pin of pins) {
    if (typeof pin?.text === 'string' && pin.text) counts.set(pin.text, (counts.get(pin.text) || 0) + 1);
  }
  if (!counts.size) return list;
  const kept = [];
  for (const ref of list) {
    const n = typeof ref?.text === 'string' ? (counts.get(ref.text) || 0) : 0;
    if (n > 0) {
      counts.set(ref.text, n - 1);
      continue;
    }
    kept.push(ref);
  }
  return kept;
}
// Receipts can outlive a field, pane or focused host. Settle the latest field
// of the original owner, or its stored draft after close; never the old textarea.
function settleOwnedDraft(owner, sent, restore = false, consumedPins = null) {
  const { terminal, hostID, run, ws, key } = owner;
  const have = composers.bound(hostID).get(terminal);
  const c = have?.run === run && have.ws === ws && have.draftOwner.key === key ? have : null;
  const stored = (draftBox.key === key ? draftBox.map : M.loadDrafts(localStore, key)).get(run);
  const value = c ? c.ta.value : stored?.text || '';
  const next = restore ? (value.trim() ? sent + '\n' + value : sent) : value === sent ? '' : value;
  const caret = restore ? sent.length : next !== value ? 0 : c ? c.ta.selectionStart : stored?.caret ?? next.length;
  if (c) {
    c.keepDraft.cancel();
    if (next !== value) { c.ta.value = next; c.ta.setSelectionRange(caret, caret); c.grow(); }
  }
  saveDraft(terminal, next, caret, owner, consumedPins);
  return c;
}
// An upload belongs to a run's draft, even after its composer closes. Read
// the current owner at completion so a reopened/edited draft is never replaced
// with the textarea captured before the upload.
function stageDropText(owner, text) {
  const { terminal, hostID, run, ws, key } = owner;
  const p = paneOf(terminal, hostID);
  const have = composers.bound(hostID).get(terminal);
  const c = p?.agent?.run === run && p.ws === ws && have?.run === run && have.ws === ws ? have : null;
  const map = key && draftBox.key === key ? draftBox.map : M.loadDrafts(localStore, key);
  const was = map.get(run);
  const focused = activeHostID() === hostID && app.wsId === ws;
  let draft;
  if (c) {
    // A later selection belongs to the user's newer edit, not to this upload.
    c.ta.setSelectionRange(c.ta.selectionStart, c.ta.selectionStart);
    c.insertText(text);
    c.keepDraft.cancel();
    draft = { text: c.ta.value, caret: c.ta.selectionStart, refs: focused ? cutReferences(terminal) : was?.refs || [], ws };
  } else {
    const value = was?.text || '', at = Math.min(was?.caret ?? value.length, value.length);
    const pre = at > 0 && !/\s$/.test(value.slice(0, at)) ? ' ' : '';
    draft = { text: value.slice(0, at) + pre + text + value.slice(at), caret: at + pre.length + text.length, refs: was?.refs || [], ws };
  }
  M.setDraft(map, localStore, key, run, draft);
  if (focused && p?.agent?.run === run) markDraft(terminal);
  bus.emit('composer-draft');
  return c;
}
window.addEventListener('pagehide', () => {
  for (const hostID of composers.hosts()) {
    for (const [id, c] of composers.bound(hostID)) saveDraft(id, c.ta.value, c.ta.selectionStart, c.draftOwner);
  }
});
// Drafts of runs that ended go a week after this page first saw them gone.
const sweepDraftsSoon = debounce(() => { const { key, map } = draftsNow(); if (app.wsId) M.sweepDrafts(map, localStore, key, app.wsId, new Set(app.agents.keys())); }, 2000);
bus.on('agents', (d) => { if (!d?.wsID || d.wsID === app.wsId) sweepDraftsSoon(); });
const restoredThisPage = new Set(); // runs whose stored draft this page already showed
// FT44-03: run -> the idle stint whose 「会重读上下文」 line a send or
// 「精简重开…」 already used; the line shows once per stint.
const coldUsed = new Map();
function markDraft(id) {
  const tg = paneOf(id)?.el.querySelector('.pane-head .dq-toggle');
  if (!tg) return;
  const has = !!draftOf(id) || imagesOf(id).length > 0;
  tg.classList.toggle('has-draft', has);
  tg.title = has ? '消息输入框：有未发送的草稿' : '消息输入框（Enter 发送，Shift+Enter 换行）';
}
// ---------- 「只讨论」 (FT172-01) ----------
let discussStore = { key: undefined, set: new Set() };
function discussNow(hostID) {
  const key = M.discussKey(hostIdentity(hostID));
  if (key !== discussStore.key) discussStore = { key, set: M.loadDiscuss(localStore, key) };
  return discussStore;
}
const discussOn = (run, hostID) => !!run && discussNow(hostID).set.has(run);
const discussTags = new WeakMap(); // pane -> its 「讨论中」 tag
const discussPanes = new Map();    // "${hostID}\0${id}" -> live TerminalPane (removed on terminal-disposed)
function syncDiscussTargets(visit) {
  const seen = new Set();
  for (const p of [...allPanes(), ...discussPanes.values()]) {
    if (!p || seen.has(p)) continue;
    seen.add(p);
    visit(p);
  }
}
function setDiscussOn(run, on, hostID = activeHostID()) {
  const { key, set } = discussNow(hostID);
  M.setDiscuss(set, localStore, key, run, on);
  syncDiscussTargets((p) => {
    if (p.agent?.run !== run || (p.hostID && p.hostID !== hostID)) return;
    const tag = discussTags.get(p);
    if (tag) tag.hidden = !on;
    const box = p.el?.querySelector?.('.dq-discuss input');
    if (box) box.checked = on;
  });
}
function paintDiscussTag(pane) {
  const tag = discussTags.get(pane);
  if (!tag) return;
  tag.hidden = !pane.agent || !discussOn(pane.agent.run, pane.hostID);
}
paneChips.push((pane) => {
  if (!pane.agent) return null;
  const tag = h('span.dq-discuss-tag', { hidden: !discussOn(pane.agent.run, pane.hostID), title: '「只讨论」开着：每条消息都请 Agent 只回答、先别动手；在输入框里关掉' }, '讨论中');
  discussTags.set(pane, tag);
  if (pane.id) discussPanes.set(`${pane.hostID || activeHostID()}\0${pane.id}`, pane);
  pane.onHeadUpdate?.(() => paintDiscussTag(pane));
  return tag;
});
window.addEventListener('storage', (e) => {
  if (!e.key || !e.key.startsWith('loom.discuss')) return;
  if (e.key === discussStore.key) discussStore = { key: e.key, set: M.loadDiscuss(localStore, e.key) };
  syncDiscussTargets((p) => paintDiscussTag(p));
});
// ---------- image chips (FT22-01) ----------
// Pasted and dropped images wait as chips (thumbnail, name, size, ×) on the
// reference chips' line, kept per terminal like the draft; a send appends
// their paths after the text.
// Bare-id records have no host provenance. They stay separate until the user
// explicitly reuploads a preview/original, or discards that one record.
const imageStorage = {
  getItem: key => sessionStore?.getItem(key + '.owned'),
  setItem: (key, value) => sessionStore?.setItem(key + '.owned', value),
};
const imageStore = M.loadImages(imageStorage);
const imageOwners = new HostScopedMap();
const imageWaitText = '图片还在上传或生成预览；完成后再按发送，文字和附件已保留';
function imageOwner(id, hostID) {
  const own = imageOwners.bound(hostID);
  let owner = own.get(id);
  if (!owner) { owner = { id, hostID, generation: 0, pending: 0 }; own.set(id, owner); }
  return owner;
}
const currentImageOwner = (owner, generation = owner.generation) =>
  imageOwners.bound(owner.hostID).get(owner.id) === owner && owner.generation === generation;
const imagesOf = (id, hostID = activeHostID()) => imageStore.get(resourceKey(hostID, 'terminal', id)) || [];
function saveImages(id, list, hostID) {
  M.setImages(imageStore, imageStorage, resourceKey(hostID, 'terminal', id), list);
  if (activeHostID() === hostID) markDraft(id);
  renderImages(id, hostID);
}
// Parking/rebinding preserves the owner; removing a host destroys its scope.
bus.on('hosts-removed', (ids = []) => {
  let prunedImages = false;
  for (const hostID of ids) {
    if (!hostID) continue;
    imageOwners.bound(hostID).clear();
    const own = composers.bound(hostID);
    for (const c of own.values()) {
      c.keepDraft?.cancel?.();
      c.unmask?.();
      c.el?.remove?.();
    }
    own.clear();
    const panePrefix = `${hostID}\0`;
    for (const k of [...discussPanes.keys()]) {
      if (k.startsWith(panePrefix)) discussPanes.delete(k);
    }
    const ident = hostIdentity(hostID);
    if (ident) {
      if (draftBox.key === M.draftKey(ident)) draftBox = { key: undefined, map: new Map() };
      if (discussStore.key === M.discussKey(ident)) discussStore = { key: undefined, set: new Set() };
    }
    const imgPrefix = resourceKey(hostID, 'terminal', '');
    for (const k of [...imageStore.keys()]) {
      if (k.startsWith(imgPrefix)) {
        M.setImages(imageStore, imageStorage, k, []);
        prunedImages = true;
      }
    }
  }
  if (prunedImages) bus.emit('composer-draft');
});
let imageSeq = 0;
async function imageChip(file, text, name) {
  const url = URL.createObjectURL(file);
  try {
    const img = new Image();
    img.src = url;
    await img.decode();
    const w = img.naturalWidth, hh = img.naturalHeight;
    const scale = Math.min(1, 240 / Math.max(w, hh, 1));
    const c = document.createElement('canvas');
    c.width = Math.max(1, Math.round(w * scale));
    c.height = Math.max(1, Math.round(hh * scale));
    c.getContext('2d').drawImage(img, 0, 0, c.width, c.height);
    return { id: `img-${Date.now().toString(36)}-${++imageSeq}`, text, name, w, h: hh, thumb: c.toDataURL('image/jpeg', 0.8) };
  } catch {
    // Not decodable here (an unusual format): still a chip, without preview.
    return { id: `img-${Date.now().toString(36)}-${++imageSeq}`, text, name, w: 0, h: 0, thumb: '' };
  } finally { URL.revokeObjectURL(url); }
}
async function uploadImages(owner, files, pasteWarning = '', generation = owner.generation) {
  owner.pending++;
  try {
    let failure = null;
    const notice = () => composers.bound(owner.hostID).get(owner.id)?.notice;
    for (const file of files) {
      if (!currentImageOwner(owner, generation)) return;
      const pending = notice();
      if (pending) { pending.textContent = '正在上传图片…'; pending.dataset.kind = ''; }
      try {
        const r = await apiFor(owner.hostID).pasteImage(file);
        if (!currentImageOwner(owner, generation)) return;
        const chip = await imageChip(file, r.path, r.path.split('/').pop());
        if (!currentImageOwner(owner, generation)) return;
        // Decode first, then read/commit the latest owner list without an await.
        saveImages(owner.id, [...imagesOf(owner.id, owner.hostID), chip], owner.hostID);
      } catch (err) { failure = err; }
    }
    if (!currentImageOwner(owner, generation)) return;
    const done = notice();
    if (done) {
      if (failure) { showError(done, failure, '图片上传失败：'); if (pasteWarning) done.append(`；${pasteWarning}`); done.dataset.kind = 'err'; }
      else { done.textContent = pasteWarning; done.dataset.kind = pasteWarning ? 'warn' : ''; }
    } else if (failure) toastError('图片上传失败：', failure);
  } finally { owner.pending--; }
}
function renderImages(id, hostID = activeHostID()) {
  const c = composers.bound(hostID).get(id);
  const box = c?.el.querySelector('.dq-box-main');
  if (!box) return;
  const list = imagesOf(id, hostID);
  let group = box.querySelector(':scope > .dq-images');
  if (!list.length) { if (group) { group.remove(); paneOf(id, hostID)?.refit?.(); } c?.syncGhost?.(); return; }
  if (!group) {
    group = h('div.dq-images', { role: 'group', 'aria-label': '附图' });
    box.insertBefore(group, box.querySelector(':scope > .ac-chip:not(.ac-pin)') || c.ta);
  }
  group.replaceChildren(...list.map((img) => {
    const size = img.w ? `${img.w}×${img.h}` : '';
    return h('div.ac-chip.dq-image', { role: 'group', 'aria-label': `附图 ${img.name}${size ? '，' + size : ''}`, dataset: { image: img.id }, onmousedown: (e) => e.stopPropagation() },
      img.thumb ? h('img.dq-thumb', { src: img.thumb, alt: '' }) : icon('file'),
      h('span.ac-name', { title: img.text }, h('span.ac-path', img.name), size ? h('span.ac-range', ' ' + size) : null),
      img.thumb ? h('span.dq-zoom', { 'aria-hidden': 'true' }, h('img', { src: img.thumb, alt: '' })) : null,
      h('button.icon-btn.ac-clear', { type: 'button', title: '去掉这张图，保留问题草稿', 'aria-label': `去掉附图 ${img.name}`, onclick: () => { saveImages(id, imagesOf(id, hostID).filter((x) => x.id !== img.id), hostID); c.ta.focus(); } }, icon('x')));
  }));
  c?.syncGhost?.();
  paneOf(id, hostID)?.refit?.();
}
const legacyImageCount = () => [...M.loadImages(sessionStore).values()].reduce((n, list) => n + list.length, 0);
function refreshLegacyHints() {
  const count = legacyImageCount();
  for (const hostID of composers.hosts()) for (const c of composers.bound(hostID).values()) c.refreshLegacy?.(count);
}
function removeLegacyImage(terminal, image) {
  // Read the current raw object so unrelated/unknown fields and records survive.
  const raw = JSON.parse(sessionStore.getItem(M.IMAGES_KEY) || '{}');
  const list = raw[terminal];
  const at = Array.isArray(list) ? list.findIndex(i => i?.id === image.id && i.text === image.text) : -1;
  if (at < 0) return;
  list.splice(at, 1);
  if (!list.length) delete raw[terminal];
  sessionStore.setItem(M.IMAGES_KEY, JSON.stringify(raw));
  refreshLegacyHints();
}
async function recoverLegacyImages(owner, target) {
  ensureStylesheet('images', asset('/css/images.css'));
  const records = M.loadImages(sessionStore);
  const body = h('div', h('p', `旧附图未记录所属主机，不会自动发送。重新添加到：${target}（主机 ${owner.hostID}）。`));
  let open = true;
  for (const [terminal, list] of records) for (const image of list) {
    const data = typeof image.thumb === 'string' && image.thumb.match(/^data:image\/jpeg;base64,([A-Za-z0-9+/]+={0,2})$/)?.[1];
    const preview = data ? { type: 'image/jpeg', data } : null;
    const src = inlineURL(preview);
    const status = h('p', { role: 'status', 'aria-live': 'polite' });
    const row = h('section', { dataset: { legacyImage: image.id } }, h('h3', image.name),
      h('p', `旧终端 ${terminal}`), h('code', image.text),
      src ? h('button.image-thumb', { type: 'button', title: '查看保存的预览图', onclick: () => viewImage({ hostID: owner.hostID, image: preview }).catch(e => showError(status, e, '预览失败：')) },
        h('img', { src, alt: image.name + '的保存预览', style: { maxWidth: '240px', maxHeight: '240px' } })) : h('p', '没有可用预览，请选择原图重新添加。'),
      src ? h('p', `保存的是最长边不超过 240 像素的预览${image.w && image.h ? `，原图 ${image.w}×${image.h}` : ''}；需要原图请重新选择文件。`) : null);
    let busy = false;
    const original = h('input', { type: 'file', accept: 'image/png,image/jpeg,image/gif,image/webp', 'aria-label': `重新选择 ${image.name} 的原图`, onchange: () => {
      const file = original.files?.[0];
      if (file) void restore(file);
    } });
    const add = src ? h('button.btn.sm', { type: 'button', onclick: () => {
      try {
        const bytes = Uint8Array.from(atob(data), c => c.charCodeAt(0));
        void restore(new File([bytes], 'recovered-preview.jpg', { type: 'image/jpeg' }));
      } catch (e) { showError(status, e, '预览图无法重新添加：'); }
    } }, '添加保存的预览图') : null;
    const discard = h('button.btn.sm', { type: 'button', onclick: async () => {
      if (busy || !await confirmDialog('丢弃这张旧附图？', image.name + ' 的旧记录会移除。', { ok: '丢弃', danger: true })) return;
      if (!open) return;
      try { removeLegacyImage(terminal, image); removed(); }
      catch (e) { showError(status, e, '未能移除，旧附图仍保留：'); }
    } }, '丢弃这张旧附图');
    function removed() {
      row.remove();
      if (!legacyImageCount()) body.append(h('p', { role: 'status' }, '旧附图已处理完。'));
    }
    async function restore(file) {
      if (busy) return;
      if (!M.isImageType(file.type)) { status.textContent = '请选择 PNG、JPEG、GIF 或 WebP 图片。'; return; }
      if (!currentImageOwner(owner)) { status.textContent = '目标已关闭，请重新打开消息输入框后恢复。'; return; }
      busy = true; original.disabled = discard.disabled = true; if (add) add.disabled = true;
      const generation = owner.generation;
      let attached = false;
      const valid = () => open && currentImageOwner(owner, generation);
      owner.pending++;
      try {
        status.textContent = '正在重新上传图片…';
        const result = await apiFor(owner.hostID).pasteImage(file);
        if (!valid()) return;
        const chip = await imageChip(file, result.path, result.path.split('/').pop());
        if (!valid()) return;
        const remains = M.loadImages(sessionStore).get(terminal)?.some(i => i.id === image.id && i.text === image.text);
        if (!remains) { removed(); return; }
        saveImages(owner.id, [...imagesOf(owner.id, owner.hostID), chip], owner.hostID);
        attached = true;
        // The existing setter tolerates quota errors. Recovery may remove its
        // only old copy only after the new owned attachment is durable.
        const saved = M.loadImages(imageStorage).get(resourceKey(owner.hostID, 'terminal', owner.id));
        if (!saved?.some(i => i.id === chip.id && i.text === chip.text)) throw new Error('附图已加入输入框，本地保存失败；旧附图仍保留。');
        removeLegacyImage(terminal, image);
        removed();
      } catch (e) { showError(status, e, '重新添加未完成，旧附图仍保留：'); }
      finally {
        owner.pending--;
        const notice = currentImageOwner(owner) && composers.bound(owner.hostID).get(owner.id)?.notice;
        if (!owner.pending && notice?.textContent === imageWaitText) { notice.textContent = ''; notice.dataset.kind = ''; }
        busy = false; discard.disabled = false;
        original.disabled = attached; if (add) add.disabled = attached;
        if (!attached) original.value = '';
        if (!valid()) status.textContent = '未完成重新添加，旧附图仍保留。';
      }
    }
    row.append(h('div', h('label', '选择原图重新添加 ', original), add, discard, status));
    body.append(row);
  }
  try { await modal({ title: '恢复旧附图', body, buttons: [{ label: '关闭', value: null }] }); }
  finally { open = false; }
}
// Composer add-ons (multisend.js: more targets, sent history, ; snippets).
// make(ctl) runs once per composer and returns null or {keydown(e) → true
// when it took the key, targets() → [run] (the composer's own run included
// when it is picked; called as a send starts), sent(attempt, results)}.
// ctl.send(when) sends the draft as the send button does; ctl.refs() lists
// the draft's dropped paths and ⌘L reference ({drops, code}).
export const composerAddons = [];
// The default is one compact, growable line under the Agent's native terminal
// input. It only appears when the user asks for it or an editor selection
// stages a reference; it never sends by itself.
// The keyboard is in an Agent composer: its keys (⌘⇧↩ 插话, ⌘↩ 排队, ...) are
// the composer's, so a global shortcut on the same keys stands aside.
export const composerHasFocus = () => document.activeElement?.matches?.('textarea.dq-input, textarea.chat-input') === true;
export function toggleComposer(termId, open, { focus = true, compact = true, hostID } = {}) {
  const p = hostID ? paneOf(termId, hostID) : paneOf(termId);
  if (!p?.agent) { toast('消息输入框只用于 Agent 终端', 'warn'); return false; }
  const own = hostID && typeof composers.bound === 'function' ? composers.bound(hostID) : composers;
  const have = own.get(termId);
  if (have && document.contains(have.el) && open !== true) { closeComposer(termId, hostID ? { hostID } : undefined); return true; }
  if (have && document.contains(have.el)) {
    if (focus) {
      if (typeof document === 'undefined' || !document.hidden) p.restoreTerminalFocusReport?.();
      have.ta.focus();
    }
    return true;
  }
  if (hostID && typeof activeHostID === 'function' && hostID !== activeHostID()) {
    toast('请切到该终端所属主机再打开消息输入框', 'warn');
    return false;
  }
  const hadFocus = !!have && document.activeElement === have.ta;
  have?.unmask?.();
  const c = composer(p, compact);
  const stored = have ? null : draftOf(termId);
  if (have) {
    have.keepDraft.cancel();
    c.ta.value = have.ta.value;
    c.ta.setSelectionRange(have.ta.selectionStart, have.ta.selectionEnd);
  } else if (stored) {
    c.ta.value = stored.text;
    const at = Math.min(stored.caret, c.ta.value.length);
    c.ta.setSelectionRange(at, at);
  }
  // FT89-02: a kept or restored draft may be a pasted resume command.
  if (have || stored) c.resume.typed();
  own.set(termId, c);
  p.el.append(c.el);
  // FT83-01: the cut references come back as quotes when none are staged
  // (a reload lost them; within the page they never left memory).
  if (stored?.refs.length && !pinnedCodeContexts(termId).length) {
    for (const r of stored.refs) addQuote(termId, { kind: 'restored', label: r.label, title: r.title || r.label, text: r.text });
  }
  if (stored && !restoredThisPage.has(p.agent.run)) {
    restoredThisPage.add(p.agent.run);
    c.restored(stored.at);
  }
  renderImages(termId);
  renderCodeContexts();
  if (typeof document === 'undefined' || !document.hidden) p.restoreTerminalFocusReport?.();
  c.sync();
  p.refit?.();
  c.grow();
  // A pane re-render while the user is typing must keep the caret in place.
  if (focus || hadFocus) c.ta.focus();
  return true;
}
// A reference made elsewhere (an element picked in the browser) goes into the
// Agent's draft at the caret; the user writes the question and sends.
// FT129-01: modules that delivery.js imports itself ask through the bus.
bus.on('draft-insert', ({ terminal, text, hostID, done } = {}) => done?.(draftInsert(terminal, text, hostID)));
export function draftInsert(termId, text, hostID) {
  const fp = typeof focusedPane === 'function' ? focusedPane() : null;
  const resolvedHost = hostID || (fp?.id === termId ? fp.hostID : undefined);
  const p = resolvedHost ? paneOf(termId, resolvedHost) : paneOf(termId);
  if (p?.chat?.active && typeof p.chat.insertDraft === 'function') {
    return !!p.chat.insertDraft(text);
  }
  if (!toggleComposer(termId, true, { focus: true, ...(resolvedHost ? { hostID: resolvedHost } : {}) })) return false;
  const own = resolvedHost && typeof composers.bound === 'function' ? composers.bound(resolvedHost) : composers;
  own.get(termId)?.insertText(text);
  return true;
}
function closeComposer(termId, { refocus = true, hostID } = {}) {
  const own = hostID && typeof composers.bound === 'function' ? composers.bound(hostID) : composers;
  const c = own.get(termId);
  if (!c) return;
  c.keepDraft.cancel();
  c.unmask?.();
  saveDraft(termId, c.ta.value, c.ta.selectionStart, c.draftOwner);
  own.delete(termId);
  c.el.remove();
  renderCodeContexts();
  const p = hostID ? paneOf(termId, hostID) : paneOf(termId);
  p?.refit?.();
  if (refocus && (p?.floating || !hostID || typeof activeHostID !== 'function' || activeHostID() === hostID)) p?.focus();
}
// TerminalPane.dispose keeps a temporary unload's composer for same-id rebind.
// A permanent close preserves its draft before dropping the last owner.
bus.on('terminal-disposed', ({ hostID, id, closed = false, dropDraft = false } = {}) => {
  if (!hostID) return;
  if (typeof discussPanes !== 'undefined') discussPanes.delete(`${hostID}\0${id}`);
  let prunedImages = false;
  if (closed) {
    imageOwners.bound(hostID).delete(id);
    if (typeof resourceKey === 'function' && typeof imageStore !== 'undefined' && typeof imageStorage !== 'undefined' && typeof M !== 'undefined' && typeof M.setImages === 'function') {
      const imgKey = resourceKey(hostID, 'terminal', id);
      if (imageStore.has(imgKey)) {
        M.setImages(imageStore, imageStorage, imgKey, []);
        prunedImages = true;
      }
    }
  }
  const own = composers.bound(hostID), c = own.get(id);
  if (!c) {
    if (prunedImages) bus.emit('composer-draft');
    return;
  }
  if (closed) {
    c.keepDraft.cancel();
    if (!dropDraft) {
      try { c.saveClosedDraft(); }
      catch (e) {
        c.unmask?.();
        toastError('终端已关闭，草稿未保存；请勿刷新页面：', e);
        return; // Keep the only remaining text if persistence failed.
      }
    }
  }
  c.unmask?.();
  if (closed) {
    own.delete(id);
    c.el.remove();
    bus.emit('composer-draft');
  }
});
function composer(p, compact) {
  const hostID = p.hostID;
  const hostApi = apiFor(hostID);
  const id = p.id;
  const owner = imageOwner(id, hostID);
  const run = p.agent.run;
  const engine = p.agent.engine;
  const ws = p.ws;
  const draftKey = M.draftKey(hostIdentity(hostID));
  const draftOwner = { terminal: id, hostID, run, ws, key: draftKey };
  // Closing/rebinding replaces the view, not an in-flight message. Keep its
  // lock, exact payload and receipt on the existing owner until permanent close.
  let state = owner.composer;
  if (!state || state.run !== run || state.ws !== ws || state.key !== draftKey) {
    owner.composer = state = { run, ws, key: draftKey, sending: false, attempt: null, lastView: null, lastWhen: 'auto', view: null };
  }
  const currentSendOwner = () => currentImageOwner(owner) && owner.composer === state;
  const cli = cliLabel(p.agent.profile);
  const agentActive = () => p.agent?.run === run && paneOf(id, hostID)?.agent?.run === run;
  const title = p.label();
  const target = title && title !== cli ? `${title} · ${cli}` : cli;
  const lb = h('ul.dq-complete', { role: 'listbox', id: `dq-lb-${id}`, hidden: true, 'aria-label': '文件补全' });
  // One bordered box: the reference chip sits on the first line, the close
  // button in its top-right corner, and the textarea fills the rest.
  let basePlaceholder = wakeupPlaceholder(app.agents.get(run)) || M.composerPlaceholder(app.agents.get(run)?.state, p.agent?.engine || engine, title && title !== cli ? title : cli, isMac);
  const ta = h('textarea.dq-input', {
    rows: '1', placeholder: basePlaceholder,
    title: `发给 ${target}`,
    'aria-label': `给 ${target} 的消息`, 'aria-autocomplete': 'list', 'aria-controls': lb.id, 'aria-expanded': 'false', spellcheck: 'false',
  });
  const ghostTextEl = h('span.dq-ghost-text');
  const ghostBadgeEl = h('kbd.dq-ghost-badge', {
    onmousedown: (e) => { e.preventDefault?.(); e.stopPropagation?.(); },
    onclick: (e) => { e.preventDefault?.(); e.stopPropagation?.(); acceptGhost(); },
  }, 'Tab');
  const ghostOverlay = h('div.dq-ghost-overlay', { hidden: true, 'aria-hidden': 'true' }, ghostTextEl, ghostBadgeEl);
  // The last sent message stays visible until the next send (or a manual
  // collapse): time, its first lines, whether it carried a reference, and the
  // real delivery state.
  const status = h('span.dq-status', { role: 'status', 'aria-live': 'polite' });
  const lastTime = h('time.dq-last-time');
  const lastText = h('span.dq-last-text');
  const lastRef = h('span.dq-last-ref', { hidden: true });
  const lastQueue = h('button.dq-last-act.dq-queue-open', { type: 'button', hidden: true, title: '查看排队的消息', 'aria-label': `查看 ${target} 的排队消息`, onclick: () => { const targetRun = state.lastView?.queueRun ?? run; if (targetRun) openQueue(targetRun, { hostID }); } }, '查看队列');
  const lastRetry = h('button.dq-last-act.dq-retry', { type: 'button', hidden: true, title: '重试发送这条消息', 'aria-label': '重试发送这条消息', onclick: () => retry() }, '重试');
  const lastWithdraw = h('button.dq-last-act.dq-withdraw', { type: 'button', hidden: true, title: '撤回这条排队消息，原文回到输入框', 'aria-label': '撤回这条排队消息', onclick: () => withdraw() }, '撤回');
  const lastCancel = h('button.dq-last-act.dq-cancel', { type: 'button', hidden: true, title: '不等连接恢复，取消这次发送（原文保留）', 'aria-label': '取消发送', onclick: () => state.attempt?.wait?.abort() }, '取消');
  const lastHide = h('button.icon-btn.dq-last-hide', { type: 'button', title: '收起上次发送摘要', 'aria-label': '收起上次发送摘要', onclick: () => { last.hidden = true; } }, icon('x'));
  const last = h('div.dq-last', { hidden: true }, lastTime, status, lastText, lastRef, lastQueue, lastWithdraw, lastRetry, lastCancel, lastHide);
  // Non-send notices (drop/upload/completion hints) share the button row and
  // never overwrite the persistent delivery state above.
  const notice = h('span.dq-notice', { 'aria-live': 'polite' });
  // FT59-02: the size of a big draft, and the way out when it is over the
  // per-message limit. FT59-04: the undo of a rich paste.
  const size = h('span.dq-size', { hidden: true });
  const asFile = h('button.btn.sm.dq-as-file', { type: 'button', hidden: true, title: '正文存成文件上传，消息里只发 @文件路径和一行说明', 'aria-label': `把正文存为附件发送给 ${target}`, onclick: () => sendAsFile() }, '存为附件发送');
  const richText = h('span');
  const richUndo = h('button.dq-last-act', { type: 'button', title: '把刚粘贴的 Markdown 换回剪贴板里的纯文本', 'aria-label': '粘贴改为纯文本', onclick: () => undoRich() }, '改为纯文本');
  const rich = h('span.dq-rich', { hidden: true, 'aria-live': 'polite' }, richText, richUndo);
  const queueBtn = h('button.btn.sm.dq-queue', { type: 'button', title: `排队发送给 ${target}（${isMac ? '⌘' : 'Ctrl+'}Enter）`, 'aria-label': `排队发送给 ${target}`, onclick: () => send('queue') }, '排队');
  // FT23-02: 「稍后」 hands the message to loomd with a time; it is queued then.
  // FT75-01: the same menu offers 「插话」.
  const laterBtn = h('button.btn.sm.dq-later-btn', { type: 'button', title: `更多发送方式：插话，或稍后发送给 ${target}（30 分钟后、2 小时后、指定时间、额度重置后）`, 'aria-label': `更多发送方式：插话、稍后发送给 ${target}`, 'aria-haspopup': 'menu', onclick: () => laterMenu() }, '稍后', icon('chevronDown'));
  const sendBtn = h('button.btn.sm.primary.dq-send', { type: 'button', title: `发送给 ${target}（Enter）`, 'aria-label': `发送给 ${target}`, onclick: () => send('auto') }, icon('send'), h('span', '发送'));
  // AG-06: while the Agent works, 「插话」 writes at once (when:now; for
  // Claude when:steer, FT75-01) and
  // 「打断并发送」 stops the turn with the CLI's key first (when:interrupt).
  // Both stay hidden when there is nothing to interject into.
  const nowBtn = h('button.btn.sm.dq-now', { type: 'button', hidden: true, onclick: () => interject() }, '插话');
  const interruptBtn = h('button.btn.sm.dq-interrupt', { type: 'button', hidden: true, onclick: () => send('interrupt') }, '打断并发送');
  const closeBtn = h('button.icon-btn.dq-close', { type: 'button', title: '收起输入框，草稿保留 (Esc)', 'aria-label': '收起消息输入框，草稿保留', onclick: () => closeComposer(id, { hostID }) }, icon('x'));
  // FT172-01: 「只讨论」 asks the Agent to answer only, per Agent until off.
  const discussBox = h('input.sr-only', { type: 'checkbox', role: 'switch', id: `dq-discuss-${id}`, 'aria-label': '只讨论，先别动手', checked: discussOn(run, hostID),
    onchange: () => setDiscussOn(run, discussBox.checked, hostID) });
  discussBox.addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); e.stopPropagation(); discussBox.click(); } });
  const discuss = h('label.switch.dq-discuss', { for: `dq-discuss-${id}`, title: '每条消息前加一句「只读调查，不修改文件。只回答，不执行修改或会改变外部状态的命令。」\n只是文字约束，不切换 CLI 的权限档' }, discussBox, h('span.knob'), '只讨论');
  // FT44-03: a cold cache over a long context, said beside the send button;
  // it never blocks the send. 「精简重开…」 is FT36-02's summary-only fork.
  const coldText = h('span.dq-cold-text');
  const coldSlim = h('button.dq-last-act.dq-cold-slim', { type: 'button', title: '用同一个 CLI 开新会话，原会话记录按需读取', 'aria-label': '精简重开：用同一个 CLI 开新会话，原会话记录按需读取',
    onclick: () => { coldUsed.set(run, cold.dataset.stint); sync(); bus.emit('fork-open', { run, mode: 'handoff', source: { hostID, ws, terminal: id } }); } }, '精简重开…');
  const cold = h('span.dq-cold', { hidden: true, role: 'note' }, coldText, h('span', { 'aria-hidden': 'true' }, ' · '), coldSlim);
  const row = h('div.dq-row', queueBtn, laterBtn, nowBtn, interruptBtn, notice, rich, size, asFile, discuss, cold, sendBtn);
  // FT76-03: says where Enter goes while the Agent waits on a question.
  const answerTo = h('div.dq-answer-to', { hidden: true, role: 'status' });
  // FT89-02: a pasted `claude --resume <id>` / `codex resume <id>` in a
  // fresh Agent offers to continue that session instead.
  const resume = resumePasteBar({ pane: p, ta, sendAsIs: () => send('auto'), draftInsert });
  const boxMain = h('div.dq-box-main', ta, ghostOverlay);
  const el = h('div.dq-composer' + (compact ? '.dq-compact' : ''), { onmousedown: (e) => e.stopPropagation() }, lb, last, answerTo, resume.el,
    h('div.dq-box', boxMain, row, closeBtn));
  let legacyHint = null;
  function refreshLegacy(count = legacyImageCount()) {
    if (!count) { legacyHint?.remove(); legacyHint = null; return; }
    if (!legacyHint) {
      legacyHint = h('button.btn.sm.dq-legacy-images', { type: 'button', onclick: () => recoverLegacyImages(owner, target) });
      el.prepend(legacyHint);
    }
    legacyHint.textContent = `${count} 张旧附图待恢复…`;
  }
  refreshLegacy();
  const unmask = [maskField(ta, undefined, hostID), maskField(lastText, undefined, hostID)]; // FT124-03: dots while presenting when it holds a credential
  let items = [], optionEls = [], sel = -1, at = null, seq = 0, cut = '';
  // FT177-01: the @ list's 会话 group, its worker rows folded until opened.
  let sessionList = [], workersOpen = false;
  // Dropped dev-machine paths as written into the draft ({abs, word}), so a
  // multi-send can write them for each target (FT136-01).
  const drops = [];
  let lastHeight = 0, minHeight = 0, lastLen = 0, lastLines = 0, lastSizeLabel = '', lastSizeOver = false, hadDraftText = false;
  let growFrame = 0, pendingGrowEvent = undefined;
  const countNewlines = (s) => {
    let n = 0;
    for (let i = s.indexOf('\n'); i >= 0; i = s.indexOf('\n', i + 1)) n++;
    return n;
  };
  const syncDraftPresence = (val) => {
    const has = !!val.trim();
    if (has !== hadDraftText) {
      hadDraftText = has;
      bus.emit('composer-draft');
    }
  };
  const showSizeSoon = debounce(() => showSize(), 120);
  const PURE_GROW = new Set(['insertText', 'insertLineBreak', 'insertCompositionText']);
  const applyGrow = (e = null) => {
    const val = ta.value;
    const newlines = countNewlines(val);
    const prevLen = lastLen, prevLines = lastLines;
    lastLen = val.length;
    lastLines = newlines;
    if (!val) {
      if (lastHeight !== 0 || ta.style.height !== '') { ta.style.height = ''; lastHeight = 0; }
      if (!minHeight) { const h = ta.clientHeight; if (Number.isFinite(h) && h > 0) minHeight = h; }
      return;
    }
    const pureGrow = !!e && PURE_GROW.has(e.inputType) && val.length > prevLen && newlines >= prevLines && lastHeight > 0;
    if (pureGrow) {
      if (lastHeight >= 200) return;
      const next = Math.min(ta.scrollHeight, 200);
      if (Number.isFinite(next) && next > 0 && next !== lastHeight) {
        ta.style.height = next + 'px';
        lastHeight = next;
      }
      return;
    }
    // A single-line textarea already at its minimum height cannot shrink further;
    // skip the sync `height = 'auto'` reflow on backspace/delete.
    if (lastHeight > 0 && minHeight > 0 && lastHeight <= minHeight && newlines === 0 && ta.scrollHeight <= lastHeight) return;
    ta.style.height = 'auto';
    const next = Math.min(ta.scrollHeight, 200);
    if (Number.isFinite(next) && next > 0) {
      ta.style.height = next + 'px';
      lastHeight = next;
    } else {
      lastHeight = 0;
    }
  };
  const grow = (e = null) => {
    const val = ta.value;
    syncDraftPresence(val);
    if (!e || !val || typeof requestAnimationFrame !== 'function' || typeof cancelAnimationFrame !== 'function') {
      if (growFrame && typeof cancelAnimationFrame === 'function') { cancelAnimationFrame(growFrame); growFrame = 0; }
      pendingGrowEvent = undefined;
      showSizeSoon.cancel?.();
      showSize(val);
      applyGrow(e);
      return;
    }
    showSizeSoon();
    // If multiple inputs land in one frame and any may shrink, keep `null` so shrink runs.
    if (pendingGrowEvent === undefined) pendingGrowEvent = e;
    else if (pendingGrowEvent && !PURE_GROW.has(e.inputType)) pendingGrowEvent = null;
    if (growFrame) return;
    growFrame = requestAnimationFrame(() => {
      const ev = pendingGrowEvent;
      growFrame = 0;
      pendingGrowEvent = undefined;
      if (ta.isConnected !== false) applyGrow(ev || null);
    });
  };
  function showSize(val = ta.value, newlines = countNewlines(val)) {
    let label = '', over = false;
    if (val.length > 2730 || newlines >= 20) {
      const s = M.textSize(val);
      over = s.bytes > M.TEXT_MAX;
      label = M.sizeLabel(s);
    }
    if (label !== lastSizeLabel) {
      lastSizeLabel = label;
      size.textContent = label;
      size.hidden = !label;
    }
    if (over !== lastSizeOver) {
      lastSizeOver = over;
      size.dataset.kind = over ? 'warn' : '';
      size.title = over ? '超过单条消息 256 KiB 的上限：可以「存为附件发送」' : '';
      asFile.hidden = !over;
    }
  }
  const steerKey = isMac ? '⌘⇧Enter' : 'Ctrl+Shift+Enter';
  let ghostSuggestion = '', ghostStintKey = '', ghostProbeDoneKey = '', ghostConsumedKey = '', ghostProbe = null, ghostTimer = 0, ghostUnsupported = false;
  function cancelGhostProbe(clear = false) {
    ghostProbe?.abort();
    ghostProbe = null;
    if (ghostTimer) { clearTimeout(ghostTimer); ghostTimer = 0; }
    if (clear) {
      ghostSuggestion = ''; ghostStintKey = ''; ghostProbeDoneKey = ''; ghostConsumedKey = '';
    } else if (ghostStintKey && !ghostSuggestion && ghostConsumedKey !== ghostStintKey && ghostProbeDoneKey !== ghostStintKey) {
      ghostStintKey = '';
    }
  }
  function isGhostVisible(card = app.agents.get(run)) {
    return !!(
      el.isConnected !== false && agentActive() && ghostSuggestion && ghostStintKey && ghostConsumedKey !== ghostStintKey
      && !state.sending && !ime?.composing && lb.hidden
      && !ta.value.length && !imagesOf(id, hostID).length && !boxMain.querySelector('.ac-chip, .dq-images')
      && card?.state !== 'working' && card?.state !== 'waiting' && card?.state !== 'error' && !card?.compacting && !card?.ask
    );
  }
  function syncGhost(card = app.agents.get(run)) {
    const show = isGhostVisible(card);
    const text = show ? ghostSuggestion : '';
    if (ghostTextEl.textContent !== text) ghostTextEl.textContent = text;
    ghostBadgeEl.title = show ? `点击或按 Tab / → 填入：${text}` : '';
    if (ghostOverlay.hidden !== !show) ghostOverlay.hidden = !show;
    const wantPh = show ? '' : basePlaceholder;
    if (ta.placeholder !== wantPh) ta.placeholder = wantPh;
  }
  const currentGhostStintKey = (card = app.agents.get(run)) => `${id}|${run}|${card?.stateStartedAt || card?.stateAt || ''}|${String(card?.lastReply || card?.reply || '').slice(-48)}`;
  function consumeGhostForCurrentStint() {
    const card = app.agents.get(run);
    const curStint = ghostStintKey || currentGhostStintKey(card);
    if (curStint) ghostConsumedKey = curStint;
    ghostSuggestion = '';
    cancelGhostProbe(false);
    syncGhost(card);
  }
  const isPaneVisible = () => el.isConnected !== false && (typeof visiblePane !== 'function' || visiblePane(p.key, hostID));
  function syncGhostProbe(card = app.agents.get(run)) {
    const curEngine = p.agent?.engine || engine;
    const hasHistory = !!(card?.state === 'done' || card?.state === 'seen' || card?.state === 'unread-done' || card?.lastReply || card?.reply);
    const hasSuggestionCap = typeof hasCap !== 'function'
      || (!p?.hostID || p.hostID === activeHostID()
        ? hasCap(CAP.terminalSuggestion)
        : !!hostDirectory?.()?.get?.(p.hostID)?.capabilities?.includes(CAP.terminalSuggestion));
    const eligible = isPaneVisible() && agentActive() && !ghostUnsupported && !state.sending
      && hasSuggestionCap
      && (typeof document === 'undefined' || !document.hidden)
      && typeof hostApi?.terminalSuggestion === 'function'
      && (curEngine === 'claude' || curEngine === 'codex')
      && hasHistory && card?.state !== 'working' && card?.state !== 'waiting' && card?.state !== 'error' && !card?.compacting && !card?.ask;
    if (!eligible) {
      cancelGhostProbe(card?.state === 'working' || card?.state === 'waiting' || !agentActive());
      return;
    }
    const stintKey = currentGhostStintKey(card);
    if (stintKey === ghostStintKey) return;
    cancelGhostProbe(false);
    ghostStintKey = stintKey;
    if (ghostConsumedKey === stintKey || ghostProbeDoneKey === stintKey) return;
    ghostSuggestion = '';
    const delays = [180, 1100, 2500, 4600];
    let attempt = 0;
    const probe = () => {
      ghostTimer = 0;
      if (!isPaneVisible() || !agentActive() || ghostUnsupported || state.sending || ghostStintKey !== stintKey || ghostConsumedKey === stintKey || ghostSuggestion
        || (typeof document !== 'undefined' && document.hidden)) {
        if (!ghostSuggestion && ghostConsumedKey !== stintKey && ghostProbeDoneKey !== stintKey) ghostStintKey = '';
        return;
      }
      const ctl = ghostProbe = typeof AbortController === 'function' ? new AbortController() : { signal: null, abort() {} };
      Promise.resolve(hostApi.terminalSuggestion(id, ctl.signal)).then((res) => {
        if (ghostProbe !== ctl) return;
        ghostProbe = null;
        if (!el.isConnected || !agentActive() || ghostStintKey !== stintKey) return;
        const text = typeof res?.suggestion === 'string' ? res.suggestion.replace(/\s+/g, ' ').trim() : '';
        if (text) { ghostSuggestion = text; ghostProbeDoneKey = stintKey; syncGhost(); return; }
        if (attempt < delays.length) ghostTimer = setTimeout(probe, delays[attempt++]);
        else ghostProbeDoneKey = stintKey;
      }, (err) => {
        if (ghostProbe === ctl) ghostProbe = null;
        if (err?.status === 404) { ghostUnsupported = true; return; }
        if (!ghostSuggestion && ghostStintKey === stintKey) ghostStintKey = '';
      });
    };
    ghostTimer = setTimeout(probe, delays[attempt++]);
  }
  function dismissGhost() {
    if (!isGhostVisible()) return false;
    ghostConsumedKey = ghostStintKey;
    ghostSuggestion = '';
    cancelGhostProbe(false);
    syncGhost();
    return true;
  }
  function acceptGhost() {
    if (!isGhostVisible()) return false;
    const text = ghostSuggestion;
    ghostConsumedKey = ghostStintKey;
    cancelGhostProbe(false);
    ta.value = text;
    ta.setSelectionRange?.(text.length, text.length);
    afterEdit();
    resumeTyped();
    syncGhost();
    ta.focus();
    return true;
  }
  function sync() {
    const card = app.agents.get(run);
    const ans = M.answerTarget(card);
    const key = ans ? ans.mode + ans.text : '';
    if (answerTo.dataset.key !== key) {
      answerTo.dataset.key = key;
      answerTo.dataset.mode = ans?.mode || '';
      answerTo.replaceChildren(ans?.text || '', ans?.mode === 'terminal' && card?.terminal
        ? h('button.dq-last-act.dq-to-terminal', { type: 'button', onclick: () => focusTerminal(card.terminal) }, '去终端') : '');
      if (answerTo.hidden !== !ans) { answerTo.hidden = !ans; p.refit?.(); }
    }
    // FT99-02: a wake-up the Agent waits for is said first (it never blocks a message).
    const ph = wakeupPlaceholder(card) || M.composerPlaceholder(card?.state, p.agent?.engine || engine, title && title !== cli ? title : cli, isMac);
    basePlaceholder = ph;
    syncGhostProbe(card);
    syncGhost(card);
    const c = coldSend(card);
    const showCold = !!c && coldUsed.get(run) !== c.key;
    if (cold.hidden !== !showCold) cold.hidden = !showCold;
    if (showCold && (cold.dataset.stint !== c.key || coldText.textContent !== c.text)) {
      cold.dataset.stint = c.key;
      coldText.textContent = c.text;
      cold.title = c.title;
    }
    const v = M.interjectActions(card?.state, p.agent?.engine || engine);
    for (const [b, a] of [[nowBtn, v.now], [interruptBtn, v.interrupt]]) {
      if (b.hidden !== !v.show) b.hidden = !v.show;
      b.disabled = state.sending || a.disabled;
      b.title = a.title + (a.when === 'steer' && !a.disabled ? `（${steerKey}）` : '');
    }
  }
  // 「插话」: steer for Claude, now for other CLIs; offered only while it works.
  function interject() {
    if (!agentActive()) { closeComposer(id, { refocus: false, hostID }); return; }
    const v = M.interjectActions(app.agents.get(run)?.state, p.agent?.engine || engine).now;
    if (v.disabled) { notice.textContent = v.title; notice.dataset.kind = 'warn'; return; }
    send(v.when);
  }
  // FT75-01: after a steer, the queue view says once the model got it.
  let steerCheck = 0;
  async function checkSteer() {
    const a = state.attempt;
    if (!a?.steerId || state.lastView?.kind !== 'steered') return;
    const mine = ++steerCheck;
    let v;
    try { v = await hostApi.queue(run); } catch { return; }
    if (mine !== steerCheck || state.attempt !== a || state.lastView?.kind !== 'steered') return;
    if (v.steers?.find((x) => x.id === a.steerId)?.seen) showLast({ kind: 'delivered', state: '它已看到' });
  }
  const setBusy = (busy) => { state.sending = busy; state.view?.busy(busy); };
  function laterMenu() {
    if (!agentActive()) { closeComposer(id, { refocus: false, hostID }); return; }
    const now = Date.now();
    const pick = (at) => { if (at) send('queue', at); };
    const items = M.laterChoices(now, quotaResetAt(app.agents.get(run)?.usage, now)).map((c) => ({ label: c.label, sub: c.sub, title: c.title, disabled: !c.at, onClick: () => pick(c.at) }));
    const v = M.interjectActions(app.agents.get(run)?.state, p.agent?.engine || engine).now;
    items.unshift({ label: '插话', key: steerKey, disabled: v.disabled || v.when !== 'steer', title: v.when !== 'steer' ? '「插话」只用于 Claude Code' : v.title, onClick: () => interject() }, '-', { header: '稍后发送' });
    items.splice(5, 0, { label: '指定时间…', onClick: async () => {
      const v = await promptDialog('稍后发送', { label: '发送时间（HH:MM，已过的时间算明天）', placeholder: '07:00', validate: (x) => (M.parseLaterTime(x, Date.now()) ? '' : '请输入 00:00–23:59 之间的时间') });
      pick(v && M.parseLaterTime(v, Date.now())?.getTime());
    } });
    const r = laterBtn.getBoundingClientRect();
    contextMenu(r.left, r.bottom, items, { anchor: laterBtn, label: '稍后发送' });
  }
  // lastView is what the summary shows; send()/retry() replace it, delivery
  // results patch its state. It is never cleared by typing.
  function showLast(patch) {
    state.lastView = { ...(state.lastView || {}), ...patch };
    state.view?.last();
  }
  function renderLast() {
    const lastView = state.lastView;
    last.hidden = false;
    setTime(lastTime, lastView.at);
    status.textContent = lastView.state || '';
    status.title = lastView.title || '';
    status.dataset.kind = lastView.kind === 'failed' ? 'err' : ['queued', 'unknown', 'waiting', 'pasted'].includes(lastView.kind) ? 'warn' : '';
    lastText.textContent = lastView.text ? M.sentPreview(lastView.text) : '';
    lastText.title = lastView.text || '';
    const attached = [lastView.ref ? '引用 ' + lastView.ref : '', M.imagesSummary(lastView.images)].filter(Boolean).join(' · ');
    lastRef.hidden = !attached;
    lastRef.textContent = attached;
    lastRef.title = attached;
    // A multi-send lists its queues per target (multisend.js), and its
    // retry says who it goes to (FT102-02).
    lastQueue.hidden = !['queued', 'native', 'unknown'].includes(lastView.kind) || !!lastView.multi || lastView.queueRun === null;
    lastWithdraw.hidden = lastView.kind !== 'queued' || !state.attempt?.item;
    // A question can be answered elsewhere while the reply is in flight.
    // Its draft must never be replayed as a new prompt or a different answer.
    lastRetry.hidden = lastView.kind !== 'failed' || !!lastView.questionID;
    lastRetry.textContent = lastView.retry || '重试';
    lastRetry.setAttribute('aria-label', lastView.retry || '重试发送这条消息');
    lastCancel.hidden = lastView.kind !== 'waiting';
  }
  function failed(message) {
    showLast({ kind: 'failed', state: '发送失败：' + (message || '未知原因') });
  }
  function waitForImages() {
    if (!owner.pending) return false;
    notice.textContent = imageWaitText;
    notice.dataset.kind = 'warn';
    ta.focus();
    return true;
  }
  async function send(when, notBefore = null, submit = true) {
    if (!agentActive()) { closeComposer(id, { refocus: false, hostID }); return; }
    if (!currentSendOwner() || waitForImages()) return;
    const text = ta.value;
    // FT76-03: Enter answers the question the Agent waits on (⌘Enter still
    // queues the message for after it).
    const card = app.agents.get(run);
    if (when === 'auto' && !notBefore && submit && M.answerTarget(card)?.mode === 'reply' && !addons.some((x) => x.targets && x.targets().some((r) => r !== run))) return answer(card);
    const entry = codeContextFor(id);
    const pins = pinnedCodeContexts(id); // AG-05: earlier references go first
    const images = imagesOf(id, hostID);
    if ((!text.trim() && !entry && !pins.length && !images.length) || state.sending) return; // one explicit send at a time
    // AG-17: attachments without a question would open a turn without one.
    if (submit && M.needsQuestion(text, pins.length + (entry ? 1 : 0) + images.length)) {
      notice.replaceChildren('写个问题再发送；只想贴进 Agent 的输入框，点 ',
        h('button.dq-last-act.dq-paste-only', { type: 'button', title: '把引用/图片贴进 Agent 的输入框，不按回车', onclick: () => { notice.textContent = ''; send('auto', null, false); } }, '只粘贴'));
      notice.dataset.kind = 'warn';
      ta.focus();
      return;
    }
    // E-04: the editor may show another context than this Agent's. The
    // first send of such a reference only says so; sending again confirms
    // it, and that pair of contexts is not asked again in this page.
    const foreign = entry && foreignReference(entry, p);
    const pair = foreign && JSON.stringify([entry.source?.context, p.ctx]);
    if (foreign && !foreignConfirmed.has(pair)) {
      foreignConfirmed.add(pair);
      notice.textContent = `引用的文件来自「${foreign.from}」，不在「${foreign.to}」的目录里；再按一次发送`;
      notice.dataset.kind = 'warn';
      return;
    }
    if (foreign) { notice.textContent = ''; notice.dataset.kind = ''; }
    const cwd = p.info.cwdNow || p.info.cwd;
    const ref = [...pins, entry].filter(Boolean).map((e) => codeContextLabel(e, cwd)).join('、');
    if (M.textSize(text).bytes > M.TEXT_MAX) {
      // loomd would refuse it; say so before anything is sent.
      notice.textContent = '超过单条消息 256 KiB 的上限，没有发送；可以「存为附件发送」';
      notice.dataset.kind = 'warn';
      asFile.focus();
      return;
    }
    const startedAt = Date.now();
    const runs = addons.find((x) => x.targets)?.targets() || [run];
    if (!runs.length) { notice.textContent = '先选发送对象'; notice.dataset.kind = 'warn'; return; }
    if (runs.length === 1 && runs[0] === run) {
      setBusy(true);
      const go = await resume.gate(text).finally(() => { setBusy(false); });
      if (!agentActive()) { closeComposer(id, { refocus: false, hostID }); return; }
      if (!go || !currentSendOwner()) return;
    }
    // A paste may have started while the resume confirmation was open.
    if (waitForImages()) return;
    // The composer's own Agent by terminal (as before), a hand-started CLI by
    // its terminal, others by run.
    const targets = sendTargets(runs, { run, terminal: id });
    // All earlier uploads are settled. Pastes started from here on belong
    // to the next draft and survive this attempt's success or failure.
    owner.generation++;
    if (!cold.hidden) coldUsed.set(run, cold.dataset.stint); // said once; this send goes as it is
    consumeGhostForCurrentStint();
    state.lastWhen = when;
    state.attempt = null;
    state.lastView = { at: startedAt, text, ref, images: images.length };
    showLast({ kind: 'sending', state: when === 'interrupt' ? '正在打断…' : '正在发送…' });
    setBusy(true);
    let prepared;
    try {
      const pinTexts = await preparePins(pins);
      prepared = await prepareCodeContext(id, entry);
      if (!agentActive()) { finishCodeContext(prepared, false); closeComposer(id, { refocus: false, hostID }); return; }
      const body = withCodeContext(M.withImages(text, images), joinCodeContexts([...pinTexts, prepared?.text]));
      const picker = !!M.slashOf(await slashTable(p.agent?.engine || engine), text)?.picker;
      if (!agentActive()) { finishCodeContext(prepared, false); closeComposer(id, { refocus: false, hostID }); return; }
      // FT136-01: another target reads the dropped files and the ⌘L
      // reference from its own directory (multisend-model mapPath), with the
      // code text when its CLI cannot open the file itself.
      const roots = app.ws?.roots || [];
      const dropsNow = drops.filter((d) => text.includes(d.word));
      const textFor = (t) => {
        if (t.terminal === id) return body;
        const tc = targetCwd(t.key);
        const code = needsCodeText(targetEngine(t.key)) ? prepared?.snapshot?.text || '' : '';
        const ref = prepared?.snapshot ? codeRefFor(prepared.snapshot, tc, roots, prepared.snapshotPath, code) : prepared?.text;
        return withCodeContext(M.withImages(retargetDrops(text, dropsNow, tc, roots), images), joinCodeContexts([...pinTexts, ref]));
      };
      state.attempt = { picker, readonly: discussOn(run, hostID), id: newAttemptID(), draft: text, text: body, textFor, when, notBefore, submit, prepared, pins, images: images.map((i) => i.id), imageList: images, at: startedAt, ref, targets, done: new Map() };
      await perform(state.attempt);
    } catch (e) {
      finishCodeContext(prepared, false);
      failed(errorLine(e));
    } finally { setBusy(false); }
  }
  async function perform(a) {
    showLast({ at: a.at, text: a.draft, ref: a.ref, images: a.images.length, kind: 'sending', state: a.when === 'interrupt' ? '正在打断…' : '正在发送…' });
    // FT37-01: wait for the link with a cancel before dispatch. Only proven
    // notSent targets can retry; a missing receipt remains consumed unknown.
    a.wait = null;
    if (writesPaused()) {
      a.wait = new AbortController();
      showLast({ kind: 'waiting', state: `等连接恢复后发送（最多 ${LINK_WAIT_MS / 1000} 秒）` });
    }
    try {
      // Every target gets its own delivery (its own queue and hold rules); a
      // retry re-sends only to targets proven notSent, with the original
      // attempt id. Cached unknown results never make another POST.
      const valid = () => currentSendOwner() && app.wsId === ws && paneOf(id, hostID)?.agent?.run === run && paneOf(id, hostID)?.ws === ws;
      const all = await deliverEach(a.done, a.targets, (t) => deliver({ terminal: t.terminal, run: t.run, text: a.textFor(t), submit: a.submit, source: 'composer', when: a.when, notBefore: a.notBefore, readonly: a.readonly, focus: false, notify: false, attempt: a.id, waitLink: LINK_WAIT_MS, signal: a.wait?.signal, hostID, valid, onDispatch: () => { if (valid()) showLast({ kind: 'sending', state: '正在发送…' }); } }));
      if (!currentSendOwner()) return;
      const ok = all.some((x) => x.r.ok);
      finishCodeContext(a.prepared, ok);
      finishPins(a.pins, ok);
      for (const x of addons) x.sent?.(a, all);
      // Clear only what was sent: the user may have typed on meanwhile.
      if (ok) {
        if (typeof consumeGhostForCurrentStint === 'function') consumeGhostForCurrentStint();
        const consumedPins = a.pinsSettled ? null : a.pins;
        a.pinsSettled = true;
        const current = settleOwnedDraft(draftOwner, a.draft, false, consumedPins);
        if (current?.ta === ta && !ta.value) { drops.length = 0; hideList(); hideRich(); }
        if (a.images.length) saveImages(id, imagesOf(id, hostID).filter((i) => !a.images.includes(i.id)), hostID);
      }
      if (all.length > 1) { a.item = null; showLast(sendSummary(all, agentName)); return; }
      const r = all[0].r;
      if (!r.ok) { failed(r.error); return; }
      // delivered means both the paste and its Enter reached the PTY.
      a.item = r.queued ? r.item : null;
      const queueRun = r.run || null;
      if (r.native) showLast({ kind: 'native', state: M.nativeLabel(r.item), title: r.native.note || '', queueRun });
      else if (r.unknown) showLast({ kind: 'unknown', state: M.UNKNOWN_DELIVERY_MESSAGE, title: r.item?.deliveryUnknown || r.note || '', queueRun });
      else if (a.notBefore) showLast({ kind: 'queued', state: `已定时 · ${M.laterText(a.notBefore)}`, queueRun });
      else if (r.pasted) showLast({ kind: 'pasted', state: r.note, queueRun });
      else if (r.steered) { a.steerId = r.item?.id || null; showLast({ kind: 'steered', state: '已插话，等它下一步看到', queueRun }); }
      else if (r.delivered && a.picker) { if (activeHostID() === hostID) focusTerminal(id); showLast({ kind: 'delivered', state: '已发送，在终端里选', queueRun }); } // FT118-01
      else if (r.delivered) showLast({ kind: 'delivered', state: '已送达', queueRun });
      else if (r.queued) showLast({ kind: 'queued', state: (r.note || `已排队${r.position ? `（第 ${r.position} 条）` : ''}`) + (a.picker ? '；送达后在终端里选' : ''), queueRun });
      else showLast({ kind: 'delivered', state: '已发送', queueRun });
    } catch (e) {
      finishCodeContext(a.prepared, false);
      if ([...a.done.values()].some(M.isDeliveryUnknown)) showLast({ kind: 'unknown', state: M.UNKNOWN_DELIVERY_MESSAGE, title: errorLine(e) });
      else failed(errorLine(e));
    }
  }
  // FT59-02: the draft goes up as a text file (the drop path's hostApi.upload)
  // and the message becomes @path plus one line. A failed upload leaves the
  // draft as it was; a failed send leaves the short note, whose retry does not
  // upload again. The draft is read-only while it uploads.
  let uploadCtl = null;
  async function sendAsFile() {
    if (!agentActive()) { closeComposer(id, { refocus: false, hostID }); return; }
    if (state.sending) return;
    const text = ta.value, s = M.textSize(text);
    if (s.bytes <= M.TEXT_MAX) { showSize(); return; }
    setBusy(true); asFile.disabled = true; ta.readOnly = true;
    notice.textContent = '正在把正文存为附件…'; notice.dataset.kind = '';
    const ctl = typeof AbortController === 'function' ? new AbortController() : null;
    uploadCtl = ctl;
    let path;
    try {
      const name = `message-${new Date().toISOString().replace(/\D/g, '').slice(0, 14)}.txt`;
      const form = new FormData();
      form.append('file', new File([text], name, { type: 'text/plain' }), name);
      path = (await hostApi.upload(form, ctl ? { signal: ctl.signal } : undefined))?.[0]?.path;
      if (!path) throw new Error('Argo 没有返回文件路径');
    } catch (e) {
      if (ctl?.signal?.aborted || !composerAlive()) return;
      notice.textContent = '存为附件失败：' + e.message + '；正文没动，可以再试';
      notice.dataset.kind = 'err';
      return;
    } finally {
      if (uploadCtl === ctl) uploadCtl = null;
      setBusy(false); asFile.disabled = false; ta.readOnly = false;
    }
    if (ctl?.signal?.aborted || composers.bound(hostID).get(id)?.el !== el) return;
    if (!agentActive()) {
      if (activeHostID() === hostID && app.wsId === ws) closeComposer(id, { refocus: false, hostID });
      return;
    }
    if (!composerAlive()) return;
    if (ta.value !== text) {
      // Changed while uploading (another add-on wrote the draft): keep it.
      notice.textContent = `已存为附件，但正文在上传时改了，没有发送：${path}`;
      notice.dataset.kind = 'warn';
      return;
    }
    ta.value = M.attachmentNote(path, s);
    grow();
    notice.textContent = '';
    await send('auto');
  }
  // AG-15: a queued (or scheduled) message comes back into the composer; a
  // message loomd already delivered cannot be withdrawn.
  async function withdraw() {
    const a = state.attempt;
    if (!currentSendOwner() || !a?.item || state.sending) return;
    try { await hostApi.withdrawQueued(run, a.item.id); }
    catch (e) {
      const f = M.withdrawFailure(e);
      if (f.delivered) { a.item = null; showLast({ kind: 'delivered', state: f.text }); }
      else toast(f.text, 'err');
      return;
    }
    a.item = null;
    const current = settleOwnedDraft(draftOwner, a.draft, true);
    if (currentImageOwner(owner) && a.imageList.length) saveImages(id, [...a.imageList, ...imagesOf(id, hostID).filter((i) => !a.images.includes(i.id))], hostID);
    showLast({ kind: 'withdrawn', state: '已撤回，原文回到输入框' });
    notice.textContent = a.ref ? `引用 ${a.ref} 没有放回，需要的话重新添加` : '';
    notice.dataset.kind = a.ref ? 'warn' : '';
    if (activeHostID() === hostID && app.wsId === ws) {
      setQueued(run, Math.max(0, queuedOf(run) - 1));
      current?.ta.focus();
    }
  }
  async function answer(card) {
    const text = ta.value;
    if (!text.trim() || state.sending) return;
    if (pinnedCodeContexts(id).length || codeContextFor(id) || imagesOf(id, hostID).length) {
      notice.textContent = '回答只发文字：带引用或图片的消息请用 ⌘Enter 排队到回答之后';
      notice.dataset.kind = 'warn';
      return;
    }
    const ask = card.ask;
    state.lastWhen = 'auto';
    state.attempt = null;
    const attempt = newAttemptID();
    state.lastView = { at: Date.now(), text, attempt, hostID, ws, run, terminal: card.terminal, questionID: ask.questionID };
    showLast({ kind: 'sending', state: '正在回答…' });
    setBusy(true);
    let dispatched = false;
    try {
      const receipt = await hostApi.replyAgent(run, { terminal: card.terminal, agent: ask.agent || '', questionID: ask.questionID, text: M.replyText(text, ask.options), ...(ask.followUp ? { followUp: true } : {}) }, { attempt, waitLink: LINK_WAIT_MS, onDispatch: () => {
        if (!currentSendOwner() || app.wsId !== ws || paneOf(id, hostID)?.agent?.run !== run || paneOf(id, hostID)?.ws !== ws) throw Object.assign(new Error('已取消，没有发送'), { notSent: true });
        dispatched = true;
      } });
      if (receipt?.status !== 'sent' || receipt.id !== ask.questionID) throw new Error('回复状态未知，请到终端查看');
      questionAnswered(run, ask.questionID, p.hostID);
      const current = settleOwnedDraft(draftOwner, text);
      if (current?.ta === ta && !ta.value) hideList();
      showLast({ kind: 'delivered', state: '已回答' });
    } catch (e) {
      if (e.notSent || !dispatched) showLast({ kind: 'failed', state: '回答未发送，文字留在输入框', title: e.message });
      else {
        const current = settleOwnedDraft(draftOwner, text);
        if (current?.ta === ta && !ta.value) hideList();
        showLast({ kind: 'unknown', state: M.UNKNOWN_DELIVERY_MESSAGE, title: e.message, status: e.status, code: e.code });
      }
    } finally { setBusy(false); }
  }
  function retry() {
    if (!currentSendOwner() || p.agent?.run !== run || state.sending || state.lastView?.kind !== 'failed' || state.lastView.questionID) return;
    // A failed prepare left no composed payload: re-run the normal send with
    // the draft and reference the user can still see.
    if (state.attempt) { setBusy(true); perform(state.attempt).finally(() => { setBusy(false); }); }
    else send(state.lastWhen);
  }
  function insertText(ins) {
    const s = ta.selectionStart, end = ta.selectionEnd;
    const pre = s > 0 && !/\s$/.test(ta.value.slice(0, s)) ? ' ' : '';
    ta.value = ta.value.slice(0, s) + pre + ins + ta.value.slice(end);
    const caret = s + pre.length + ins.length;
    ta.setSelectionRange(caret, caret);
    afterEdit();
  }
  // Files dropped on the composer become @path references in the draft. They
  // are never sent here: the user still writes the question and presses send.
  const dropWanted = (dt) => !!dt && (hasFiles(dt.types) || isVscodeDrag(dt.types));
  el.addEventListener('dragover', (e) => { if (!dropWanted(e.dataTransfer)) return; e.preventDefault(); e.stopPropagation(); e.dataTransfer.dropEffect = 'copy'; el.classList.add('drop-target'); }, true);
  el.addEventListener('dragleave', (e) => { if (!el.contains(e.relatedTarget)) el.classList.remove('drop-target'); }, true);
  el.addEventListener('drop', async (e) => {
    if (!dropWanted(e.dataTransfer)) return;
    e.preventDefault(); e.stopPropagation(); el.classList.remove('drop-target');
    const dt = e.dataTransfer;
    const dropOwner = { terminal: id, hostID, run, ws: p.ws, key: typeof draftOwner !== 'undefined' ? draftOwner.key : M.draftKey(hostIdentity()) };
    const generation = owner.generation;
    const cwd = p.info.cwdNow || p.info.cwd;
    let current = composers.bound(hostID).get(id);
    let pendingImages = false;
    try {
      if (hasFiles(dt.types) && dt.files.length) {
        const files = [...dt.files];
        const bad = checkFiles(files);
        if (bad) { notice.textContent = '没有上传：' + bad; notice.dataset.kind = 'err'; return; }
        pendingImages = files.some(file => M.isImageType(file.type));
        if (pendingImages) owner.pending++;
        notice.textContent = '正在上传文件…'; notice.dataset.kind = '';
        const form = new FormData();
        for (const f of files) form.append('file', f, f.name);
        const uploaded = await hostApi.upload(form);
        // Images become chips (FT22-01); other files stay @mentions in the text.
        const opts = { cwd, agent: true, uploaded: true };
        const chips = [], rest = [];
        for (const [i, x] of uploaded.entries()) {
          if (M.isImageType(files[i]?.type)) chips.push(await imageChip(files[i], dropText([x.path], opts).trim(), files[i].name));
          else rest.push(x.path);
        }
        current = composers.bound(hostID).get(id);
        const ownerAlive = imageOwners.bound(hostID).get(id) === owner;
        const clearStaleNotice = () => {
          if (current && current.notice.textContent === '正在上传文件…') current.notice.textContent = '';
        };
        // Image drops hold `owner.pending` and require the original generation.
        // Non-image drops do not block sending an earlier draft, so check owner
        // liveness rather than generation and stage @path into the next draft.
        if (chips.length) {
          if (!currentImageOwner(owner, generation)) { clearStaleNotice(); return; }
          saveImages(id, [...imagesOf(id, hostID), ...chips], hostID);
        }
        if (rest.length) {
          if (!ownerAlive) { clearStaleNotice(); return; }
          current = stageDropText(dropOwner, dropText(rest, opts));
        } else if (!chips.length && !ownerAlive) {
          clearStaleNotice();
          return;
        }
      } else {
        const paths = vscodePaths((k) => dt.getData(k), dt.types).filter(safeForTerminal);
        if (!paths.length) { notice.textContent = '拖入的内容里没有文件路径'; notice.dataset.kind = 'warn'; return; }
        const dcwd = cwd;
        insertText(dropText(paths, { cwd: dcwd, agent: true }));
        for (const path of paths) drops.push({ abs: path, word: dropText([path], { cwd: dcwd, agent: true }).trim() });
      }
      if (current && activeHostID() === hostID && document.contains(current.el)) {
        current.notice.textContent = '已加入；写好消息再发送（不会自动发送）';
        current.notice.dataset.kind = '';
        current.ta.focus();
      } else toast('文件引用已保留在原 Agent 的草稿，重新打开输入框后可继续编辑');
    } catch (err) {
      current = composers.bound(hostID).get(id);
      if (current && activeHostID() === hostID && document.contains(current.el)) {
        showError(current.notice, err, '添加引用失败：');
        current.notice.dataset.kind = 'err';
      } else toastError('添加引用失败：', err);
    } finally { if (pendingImages) owner.pending--; }
  }, true);
  function hideList() { seq++; lookup?.cancel?.(); clearList(); }
  function clearList() { items = []; optionEls = []; sel = -1; at = null; lb.hidden = true; ta.setAttribute('aria-expanded', 'false'); ta.removeAttribute('aria-activedescendant'); }
  const composerAlive = () => activeHostID() === hostID && app.wsId === ws && agentActive() && el.isConnected && composers.bound(hostID).get(id)?.el === el;
  function updateSelection(prevSel, nextSel) {
    sel = nextSel;
    optionEls[prevSel]?.setAttribute('aria-selected', 'false');
    const nextEl = optionEls[nextSel];
    if (nextEl) {
      nextEl.setAttribute('aria-selected', 'true');
      ta.setAttribute('aria-activedescendant', nextEl.id);
      nextEl.scrollIntoView?.({ block: 'nearest' });
    } else {
      ta.removeAttribute('aria-activedescendant');
    }
  }
  function showList() {
    if (!items.length) { clearList(); return; }
    lb.setAttribute('aria-label', items[0].slash ? '命令补全' : '文件和会话补全');
    const first = items.findIndex((c) => c.session || c.fold);
    optionEls = [];
    const nodes = [];
    items.forEach((c, i) => {
      if (i === first) nodes.push(h('li.dq-group', { role: 'presentation', onmousedown: (e) => e.preventDefault() }, '会话 · 插入只读引用'));
      const li = h('li', { role: 'option', id: `${lb.id}-${i}`, 'aria-selected': i === sel ? 'true' : 'false', 'aria-expanded': c.fold ? String(c.open) : undefined,
        onmousedown: (e) => { e.preventDefault(); pick(i); } }, ...(c.slash
        ? [h('span.dq-slash', '/' + c.slash.name), h('span.dq-slash-desc', c.slash.via ? `/${c.slash.via} · ${c.slash.desc}` : c.slash.desc)]
        : c.session ? [cliLogo(c.session.cli, c.session.engine), h('span.dq-sess', c.session.title), h('span.dq-slash-desc', `${c.session.cli} · ${whenText(c.session.updated)}`)]
        : c.fold ? [icon(c.open ? 'chevronDown' : 'chevron'), h('span.dq-sess', `worker 会话 ${c.fold} 个`)]
        : [icon(c.dir ? 'folder' : 'file'), c.path + (c.dir ? '/' : '')]));
      optionEls.push(li);
      nodes.push(li);
    });
    if (cut) nodes.push(h('li.dq-cut', { role: 'option', 'aria-disabled': 'true', onmousedown: (e) => e.preventDefault() }, cut));
    lb.replaceChildren(...nodes);
    lb.hidden = false;
    ta.setAttribute('aria-expanded', 'true');
    if (sel >= 0) ta.setAttribute('aria-activedescendant', `${lb.id}-${sel}`);
    optionEls[sel]?.scrollIntoView?.({ block: 'nearest' }); // the list scrolls past its 180 px
  }
  function pick(i) {
    const c = items[i];
    if (!c || !at) return;
    if (c.fold) { workersOpen = !workersOpen; setItems(fileItems); sel = i; showList(); return; }
    if (c.session) { pickSession(c.session); return; }
    const r = c.slash ? M.applySlash(ta.value, ta.selectionStart, c.slash) : M.applyCompletion(ta.value, at.start, ta.selectionStart, c);
    ta.value = r.value;
    ta.setSelectionRange(r.caret, r.caret);
    hideList();
    if (c.dir) lookup();
    afterEdit();
  }
  let fileItems = [];
  function setItems(files) { fileItems = files; items = [...files, ...M.sessionItems(sessionList, workersOpen)]; }
  // A picked session: its reference block (loomd builds it) goes in as a
  // chip, the @word leaves the draft.
  async function pickSession(sess) {
    const word = at;
    hideList();
    try {
      const ref = await hostApi.sessionRef(ws, sess.engine, sess.id, sess.source);
      if (!composerAlive()) return;
      if (!addQuote(id, M.sessionQuote(ref))) return;
      if (ta.value.slice(word.start, word.start + 1 + word.q.length) === '@' + word.q) {
        const r = M.dropAtWord(ta.value, word.start, word.start + 1 + word.q.length);
        ta.value = r.value; ta.setSelectionRange(r.caret, r.caret);
        afterEdit();
      } else {
        keepDraft();
      }
    } catch (e) {
      if (!composerAlive()) return;
      notice.textContent = '会话引用失败：' + e.message; notice.dataset.kind = 'err';
    }
  }
  const lookup = debounce(async () => {
    if (!agentActive()) { closeComposer(id, { refocus: false, hostID }); return; }
    if (!composerAlive()) { hideList(); return; }
    // FT118-01: "/" first completes the CLI's own commands.
    const sq = M.slashQuery(ta.value, ta.selectionStart);
    if (sq) {
      const mine = ++seq;
      const table = await slashTable(p.agent?.engine || engine);
      if (mine !== seq || !composerAlive()) return;
      const curSq = M.slashQuery(ta.value, ta.selectionStart);
      if (!curSq) { clearList(); return; }
      cut = '';
      items = M.slashMatches(table, curSq.q).map((c) => ({ slash: c }));
      at = items.length ? curSq : null;
      sel = items.length ? 0 : -1; showList();
      return;
    }
    const query = M.atQuery(ta.value, ta.selectionStart);
    if (!query) { hideList(); return; }
    const mine = ++seq;
    const cwd = p.info.cwdNow || p.info.cwd;
    try {
      const sessions = M.sessionQuery(query.q) ? hostApi.completeSessions(ws, query.q, run).catch((e) => e) : [];
      const list = await hostApi.complete(ws, cwd, query.q);
      const got = await sessions;
      if (mine !== seq || !composerAlive()) return;
      const curAt = M.atQuery(ta.value, ta.selectionStart);
      if (!curAt || curAt.start !== query.start) { clearList(); return; }
      sessionList = got instanceof Error ? [] : got;
      if (got instanceof Error) { notice.textContent = '会话列表读取失败：' + errorLine(got); notice.dataset.kind = 'warn'; }
      // FT121-01: a list loomd cut ends with a note entry, never silently.
      let files;
      ({ items: files, cut } = M.completionList(list)); setItems(files);
      at = items.length ? curAt : null;
      sel = items.length ? 0 : -1; showList();
      if (!files.length && cut) { notice.textContent = cut; notice.dataset.kind = 'warn'; }
    } catch (e) { if (mine === seq && composerAlive()) { clearList(); showError(notice, e, '补全失败：'); } }
  }, 120);
  const resumeTyped = debounce(() => resume.typed(), 120);
  const ime = createImeGuard();
  bindImeGuard(ta, ime);
  const keepDraft = debounce(() => saveDraft(id, ta.value, ta.selectionStart, draftOwner), 1000); // FT83-01: after 1 s without typing
  function saveClosedDraft() {
    if (!draftKey) throw new Error('草稿所属主机尚未就绪');
    // A background host's disposal must not replace the focused host's
    // in-memory drafts or read its references through paneOf(id).
    const map = draftBox.key === draftKey ? draftBox.map : M.loadDrafts(localStore, draftKey);
    const refs = activeHostID() === hostID && app.wsId === ws ? cutReferences(id) : map.get(run)?.refs || [];
    let failure;
    // setDraft owns the existing 50-run / 20-KiB serialization contract.
    // It normally swallows storage errors; this last-owner path must surface
    // them and retain the composer instead of silently losing its text.
    M.setDraft(map, { setItem(key, value) {
      try {
        if ((ta.value || refs.length) && !Object.hasOwn(JSON.parse(value), run)) throw new Error('草稿超过本地保存上限（20 KiB）');
        if (!localStore) throw new Error('本地草稿存储不可用');
        localStore.setItem(key, value);
      } catch (e) { failure = e; }
    } }, draftKey, run, { text: ta.value, caret: ta.selectionStart, refs, ws });
    if (failure) throw failure;
  }
  // FT118-01: a message that is one of the CLI's commands says where it goes.
  let slashNote = '', slashSeq = 0, blurTimer = 0;
  async function noteSlash() {
    if (!agentActive()) { closeComposer(id, { refocus: false, hostID }); return; }
    const mine = ++slashSeq;
    const val = ta.value;
    if (!val.trimStart().startsWith('/')) {
      if (slashNote && notice.textContent === slashNote) { notice.textContent = ''; notice.dataset.kind = ''; }
      slashNote = '';
      return;
    }
    const c = M.slashOf(await slashTable(p.agent?.engine || engine), val);
    if (mine !== slashSeq || !el.isConnected || !agentActive()) return;
    const text = c ? `作为命令发给 ${cli}，会在终端里执行${c.picker ? '；发出后在终端里选' : ''}` : '';
    if (notice.textContent === slashNote) { notice.textContent = text; notice.dataset.kind = ''; }
    slashNote = text;
  }
  function afterEdit() { grow(); keepDraft(); noteSlash(); if (!richStill()) hideRich(); syncGhost(); }
  ta.addEventListener('compositionstart', () => syncGhost());
  ta.addEventListener('compositionend', () => syncGhost());
  ta.addEventListener('input', (e) => { grow(e); if (notice.textContent) notice.textContent = ''; if (notice.dataset.kind) notice.dataset.kind = ''; slashNote = ''; lookup(); keepDraft(); noteSlash(); if (!richStill()) hideRich(); resumeTyped(); syncGhost(); });
  ta.addEventListener('focus', () => {
    if (blurTimer) { clearTimeout(blurTimer); blurTimer = 0; }
    if (typeof document === 'undefined' || !document.hidden) p.restoreTerminalFocusReport?.();
    syncGhost();
  });
  ta.addEventListener('blur', () => { if (blurTimer) clearTimeout(blurTimer); blurTimer = setTimeout(() => { blurTimer = 0; hideList(); }, 100); });
  ta.addEventListener('keydown', (e) => {
    // The IME owns its candidate keys: no completion pick, send, close or
    // Escape while composing, including WebKit's final unmarked Enter.
    if (ime.ownsKeyDown(e)) return;
    // The paste event that follows this key is the plain one (FT59-04).
    if (M.plainPasteKey(e, { isMac })) { plainNext = true; setTimeout(() => { plainNext = false; }, 0); }
    if (!lb.hidden && items.length) {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') { e.preventDefault(); updateSelection(sel, (sel + (e.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length); return; }
      if ((e.key === 'Enter' && !e.shiftKey) || e.key === 'Tab') { e.preventDefault(); pick(sel < 0 ? 0 : sel); return; }
      if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); hideList(); return; }
    }
    if (addons.some((x) => x.keydown?.(e))) { e.stopPropagation(); return; }
    if ((e.key === 'Tab' || e.key === 'ArrowRight') && !e.defaultPrevented && !e.shiftKey && !e.metaKey && !e.ctrlKey && !e.altKey && acceptGhost()) {
      e.preventDefault();
      e.stopPropagation();
      return;
    }
    const k = M.composerKey(e, { isMac });
    if (k === 'close') { e.preventDefault(); e.stopPropagation(); if (!dismissGhost()) closeComposer(id, { hostID }); }
    else if (k === 'send' || k === 'queue') { e.preventDefault(); e.stopPropagation(); send(k === 'queue' ? 'queue' : 'auto'); }
    else if (k === 'steer') { e.preventDefault(); e.stopPropagation(); interject(); }
    else if (k === 'newline') e.stopPropagation();
    else e.stopPropagation(); // keep typing out of the page's shortcuts while composing
  });
  // Pasted images (FT22-02: loomd's types, at most 20) and a screenshot taken
  // for this Agent (FT22-03) become image chips (FT22-01), uploaded one after
  // the other in that order.
  const addImages = (files, pasteWarning = '') => uploadImages(owner, files, pasteWarning);
  ta.addEventListener('paste', (e) => {
    const all = [...(e.clipboardData?.files || [])];
    // AG-18: an image the paste path cannot take says so, in place.
    const hint = M.pasteImageHint(all.map((f) => f.type), !!e.clipboardData?.getData('text/plain'));
    if (hint) { e.preventDefault(); notice.textContent = hint; notice.dataset.kind = 'warn'; return; }
    const pick = pastedImages(all);
    if (!pick.images.length) { if (!richPaste(e)) cleanPaste(e); resumeTyped(); return; }
    e.preventDefault();
    if (pick.dropped) toast(tooManyImagesText(pick.dropped), 'warn');
    // FT59-03: rich clipboards can contain both text and image files.
    const text = e.clipboardData?.getData('text/plain');
    if (text) {
      ta.setRangeText(M.cleanText(text), ta.selectionStart, ta.selectionEnd, 'end');
      afterEdit();
      resumeTyped();
    }
    addImages(pick.images, unsupportedImagesText(pick.unsupported));
  });
  // FT59-04: rich clipboard HTML with links, tables, lists, headings or code
  // blocks goes in as Markdown (still through cleanText); anything else, a
  // Mod+Shift+V, or a clipboard over RICH_MAX is the browser's plain paste.
  let plainNext = false, richAt = null;
  function richPaste(e) {
    const plain = plainNext;
    plainNext = false;
    const html = e.clipboardData?.getData('text/html');
    if (plain || !html || html.length > RICH_MAX) return false;
    let r;
    try { r = htmlToMarkdown(new DOMParser().parseFromString(html, 'text/html').body); } catch { return false; }
    if (!r.text) return false;
    e.preventDefault();
    const text = M.cleanText(r.text), start = ta.selectionStart;
    ta.setRangeText(text, start, ta.selectionEnd, 'end');
    richAt = { start, text, plain: M.cleanText(e.clipboardData.getData('text/plain')) };
    richText.textContent = richSummary(r.counts) + ' · ';
    rich.hidden = false;
    afterEdit();
    return true;
  }
  // FT59-05: a textarea turns every lone \r into a line of its own as the
  // paste lands, so a copied terminal log is cleaned here, with the rules
  // send uses: colour codes go whole, a progress bar keeps its last state.
  function cleanPaste(e) {
    const raw = e.clipboardData?.getData('text/plain');
    if (!raw || !/[\x1b\x90-\x9f]|\r(?!\n)/.test(raw)) return;
    e.preventDefault();
    const start = ta.selectionStart;
    ta.setRangeText(M.cleanText(raw), start, ta.selectionEnd, 'end');
    notice.textContent = '已去掉终端控制码，进度条只留最后状态';
    notice.dataset.kind = '';
    afterEdit();
  }
  // The undo applies only while the converted text is still where it went.
  const richStill = () => !!richAt && ta.value.slice(richAt.start, richAt.start + richAt.text.length) === richAt.text;
  function hideRich() { richAt = null; rich.hidden = true; }
  function undoRich() {
    if (!richStill()) { hideRich(); notice.textContent = '粘贴的内容已改动，没有改为纯文本'; notice.dataset.kind = 'warn'; return; }
    ta.setRangeText(richAt.plain, richAt.start, richAt.start + richAt.text.length, 'end');
    hideRich();
    afterEdit();
    ta.focus();
  }
  // Optional actions go before the send-time warning so additional add-ons
  // cannot separate the cold-cache cost from the action it describes.
  const addons = composerAddons.map((make) => make({ pane: p, run, ta, notice, insertText, grow, send, refs: () => ({ drops: drops.filter((d) => ta.value.includes(d.word)), code: codeContextFor(id)?.ref || null }), place: (node) => row.insertBefore(node, cold) })).filter(Boolean);
  // FT83-01: a draft this page had not shown yet came back from storage.
  function restored(at) {
    notice.textContent = `恢复了 ${whenText(at)} 没发的草稿`;
    notice.dataset.kind = '';
  }
  const offGhostContext = bus.on('context', () => { queueMicrotask(() => syncGhost()); });
  const offCodeContext = bus.on('code-context-rendered', ({ hostID: hId, id: tId } = {}) => {
    if ((!hId || hId === hostID) && (!tId || tId === id)) syncGhost();
  });
  const offGhostFocus = bus.on('terminal-focus', () => { if (isPaneVisible() && agentActive()) syncGhostProbe(); });
  const onGhostVis = () => {
    if (typeof document !== 'undefined' && document.hidden) cancelGhostProbe(false);
    else if (isPaneVisible()) {
      if (agentActive()) p.restoreTerminalFocusReport?.();
      sync();
    }
  };
  if (typeof document !== 'undefined' && typeof document.addEventListener === 'function') document.addEventListener('visibilitychange', onGhostVis);
  const view = { busy(busy) { el.setAttribute('aria-busy', String(busy)); sendBtn.disabled = busy; queueBtn.disabled = busy; laterBtn.disabled = busy; sync(); }, last: renderLast };
  state.view = view;
  view.busy(state.sending);
  if (state.lastView) renderLast();
  return { el, ta, run, ws: p.ws, draftOwner, notice, refreshLegacy, syncGhost, unmask: () => { uploadCtl?.abort(); uploadCtl = null; offGhostContext?.(); offCodeContext?.(); offGhostFocus?.(); if (typeof document !== 'undefined' && typeof document.removeEventListener === 'function') document.removeEventListener('visibilitychange', onGhostVis); cancelGhostProbe(true); hideList(); resumeTyped.cancel?.(); showSizeSoon.cancel?.(); if (growFrame && typeof cancelAnimationFrame === 'function') { cancelAnimationFrame(growFrame); growFrame = 0; } pendingGrowEvent = undefined; if (blurTimer) { clearTimeout(blurTimer); blurTimer = 0; } slashSeq++; for (const stop of unmask) stop(); if (state.view === view) state.view = null; }, keepDraft, saveClosedDraft, compact, grow, insertText, sync, checkSteer, restored, addImages, resume };
}

register('agentComposer', {
  title: '打开 Agent 多行输入框', category: 'Agent', icon: 'edit', key: 'Mod+Shift+M',
  enabled: () => !!focusedAgentPane(),
  run: () => { const p = focusedAgentPane(); return p ? toggleComposer(p.id, undefined, { hostID: p.hostID }) : false; },
});
register('agentQueue', {
  title: '查看排队给 Agent 的消息', category: 'Agent', icon: 'send',
  enabled: () => !!focusedAgentPane(),
  run: () => { const p = focusedAgentPane(); if (!p) return false; openQueue(p.agent.run, { hostID: p.hostID }); return true; },
});
// FT22-03 「截图发给当前 Agent…」: the shell lets the user frame a region
// (screencapture -i); the image is uploaded like a pasted one and its path
// goes into this Agent's draft. Never sent by itself. The Agent is the one
// the command was run for, whatever has focus when the user finishes.
export const SCREEN_DENIED_TEXT = '需要在「系统设置 › 隐私与安全性 › 屏幕与系统录音」里允许 Argo 录制屏幕，然后再试一次';
export async function screenshotToAgent(termId, hostID = activeHostID()) {
  if (!shellHas(SHELL_CAP.screenCapture)) { toast(shellUpgradeToast('截图发给 Agent'), 'warn'); return; }
  const owner = imageOwner(termId, hostID);
  const startRun = paneOf(termId, hostID)?.agent?.run || '';
  const r = await screenCapture();
  if (!r || r.cancelled || r.busy) return;
  if (r.denied) { toast(SCREEN_DENIED_TEXT, 'warn'); return; }
  if (r.tooLarge) { toast('截图超过 10 MiB，没有发送；请框选小一点的区域', 'warn'); return; }
  const file = clipboardImageFile(r.png, 'screenshot.png');
  if (!file) { toast('截图失败：' + (r.failed || '没有收到图片'), 'err'); return; }
  const p = paneOf(termId, hostID);
  // Sending a message while framing a screenshot bumps owner.generation; only a
  // dead/replaced Agent or dropped host owner invalidates the capture.
  if (imageOwners.bound(hostID).get(termId) !== owner || !p?.agent || !p.info.alive || (startRun && p.agent.run !== startRun)) {
    toast('截图期间这个 Agent 已经结束，截图没有放进输入框', 'warn');
    return;
  }
  if (p.chat?.active && typeof p.chat.addFiles === 'function') {
    if (activeHostID() === hostID && p.chat.visible) p.chat.focus?.();
    await p.chat.addFiles([file]);
    return;
  }
  if (activeHostID() === hostID && !toggleComposer(termId, true, { focus: true, hostID })) return;
  const generation = owner.generation;
  await uploadImages(owner, [file], '', generation);
}
register('agentScreenshot', {
  title: '截图发给当前 Agent…', category: 'Agent', icon: 'pick',
  enabled: () => inNativeShell() && !!focusedAgentPane(),
  why: () => (inNativeShell() ? '当前上下文里没有运行中的 Agent' : '需要 Mac 版 Argo'),
  run: () => { const p = focusedAgentPane(); if (!p) return false; screenshotToAgent(p.id, p.hostID); return true; },
});
addPaneMenuItem((pane) => (pane.agent && pane.info.alive && inNativeShell()
  ? { label: '截图发给这个 Agent…', icon: 'pick', onClick: () => screenshotToAgent(pane.id, pane.hostID) } : null));
function focusedAgentPane() {
  const occluded = typeof document !== 'undefined' && (
    !!document.getElementById?.('main')?.classList?.contains?.('settings-active')
    || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)
  );
  const rawFp = typeof focusedPane === 'function' ? focusedPane() : null;
  const fp = occluded
    ? (rawFp?.floating && typeof document !== 'undefined' && document.activeElement?.closest?.('.floating-terminal') ? rawFp : null)
    : rawFp;
  if (fp?.kind === 'terminal' && fp.agent && fp.info?.alive !== false) return fp;
  if (occluded) return null;
  const t = targetTerminal(app.ui.ctx);
  const p = t && paneOf(t.id);
  return p?.agent ? p : null;
}
