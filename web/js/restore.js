// 「上次有 N 个终端/Agent」提示条 (docs/api.md v1.22 #8): after a ptyd died
// with terminals open (kill -9, OOM, a reboot), the next loomd offers them on
// GET /api/restore. This module shows one bar above the status bar; 「恢复」
// reopens every offered terminal of the current workspace at once (loomd
// spaces the launches 100 ms apart, resumes agents, dedupes sessions), 「忽略」
// dismisses them. A failed terminal stays on the list and the bar comes back.
//
// FT166-01: 「选择…」 opens a checklist of the offered terminals (all checked,
// 「只选 Agent」 one click away); 「恢复所选」/「忽略所选」 send only those ids
// and the rest stay offered. FT166-02: with no restore list (a ptyd restart or
// upgrade left none) the bar offers the Agents it ended (GET
// /api/restore/ended, UD-02) with 「全部续接」/「忽略」; with both, one bar
// names both and 「恢复」 reopens the list, then continues the rest. Ignoring is
// the same dismissal either way (D69: not offered again). FT167-01: the three
// recovery actions are commands in the palette too. FT63-04: the other
// workspaces' offers show as 「待恢复 N」 on their sidebar rows (one read
// without ws at start and when terminals end; app.restorePending).
//
// The message/data contract lives in restore-model.js; the bar follows the
// toast/menu style of ui.js and the tokens in app.css.
import { h, icon, bus, store, debounce, morph } from './util.js';
import { apiFor } from './api.js';
import { activeHostID, hostDirectory, workspaceKey } from './host-client.js';
import { storageSlot } from './host-storage.js';
import { app, loadUi, persistUi, saveUiNow, focusRef, stillFocused } from './state.js';
import { toast, toastError, modal } from './ui.js';
import * as M from './restore-model.js';
import { resumeCost, resumeCostTotal, resumeAllText } from './end-reason-model.js';
import { focusTerminal } from './terminals.js';
import { register } from './commands.js';
import { editHealRulesDialog } from './heal.js';

let bar = null;
let barWs = null;
let picking = false; // FT166-01's checklist is open; it survives rereads
let busy = false;
// The last read of the current workspace's offers: {ws, view, ended}.
let offer = null;
// The saved tab/split layout as it was when the workspace was opened, before
// the dead terminals' leaves were dropped (restore-model.js restoredLayout).
// Kept in localStorage while the offer is pending, so a reload before the
// click still knows where each terminal was.
let opened = { hostID: null, ws: null, contexts: {} };
const snapKey = (ws, hostID = activeHostID()) => storageSlot('loom.restore', hostID, ws);
// Workspaces with a pending snapshot already track edits before the click.
// Navigation retains it; completion and authoritative removal retire it.
const recovering = new Map();
const recoveryAt = (hostID, ws) => recovering.get(workspaceKey(hostID, ws));
const ownerExists = (hostID, ws) => hostDirectory().has(hostID) &&
  !(hostID === activeHostID() && ws === app.wsId && !app.workspaces.some((w) => w.id === ws));
const currentRecovery = (r) => recoveryAt(r.hostID, r.ws) === r && ownerExists(r.hostID, r.ws);
function writeSnapshot(hostID, ws, contexts) {
  if (!ownerExists(hostID, ws)) return false;
  return contexts === null ? store.remove(snapKey(ws, hostID)) : store.set(snapKey(ws, hostID), contexts);
}
function retireRecovery(r) {
  if (recoveryAt(r.hostID, r.ws) === r) recovering.delete(workspaceKey(r.hostID, r.ws));
}
function finishRecovery(r) {
  if (r.pending.size || r.inFlight || r.closing.size || r.endedUnknown || !currentRecovery(r)) return;
  writeSnapshot(r.hostID, r.ws, null);
  retireRecovery(r);
}
function observe(r, contexts) {
  if (!r || !currentRecovery(r)) return;
  if (M.observeRecovery(r, contexts)) writeSnapshot(r.hostID, r.ws, r.snapshot);
}
// Ended results retain from:"run:<id>" for counts and diagnostics. Only the
// explicit terminalFrom binding belongs in the saved terminal layout.
const endedTerminalIDs = (view) => (Array.isArray(view?.agents) ? view.agents : [])
  .map((a) => a?.terminalFrom).filter((id) => typeof id === 'string' && id);
const recoveryIDs = (view, ended) => new Set([...M.shownItems(view, null).ids, ...endedTerminalIDs(ended)]);
function prepareRecovery(ws, focus, waiting = false) {
  let r = recoveryAt(focus.hostID, ws);
  if (!r) {
    const stored = store.get(snapKey(ws, focus.hostID), null);
    const snapshot = stored || opened.contexts;
    const currentOffer = !waiting && offer?.ws === ws ? offer : null;
    r = { ...M.recovery(snapshot, app.ui.contexts, currentOffer ? recoveryIDs(currentOffer.view, currentOffer.ended) : undefined), hostID: focus.hostID, ws, closing: new Set(), endedUnknown: !currentOffer || currentOffer.ended === null };
    recovering.set(workspaceKey(focus.hostID, ws), r);
    if (stored === null) writeSnapshot(r.hostID, r.ws, r.snapshot);
  }
  return r;
}
function startRecovery(ws, focus, request) {
  const r = prepareRecovery(ws, focus);
  observe(r, app.ui.contexts);
  r.inFlight = request;
  return r;
}
function applyResult(r, focus, restored, skipped = []) {
  if (!currentRecovery(r)) return false;
  // A completed launch still owns its source layout after navigation.
  const ui = stillFocused(focus) ? app.ui : loadUi(r.ws, r.hostID);
  if (M.applyRecovery(r, ui.contexts, restored)) {
    if (stillFocused(focus)) saveUiNow();
    else persistUi(r.hostID, r.ws, ui);
  }
  for (const item of skipped || []) r.pending.delete(item.from);
  r.inFlight = false;
  writeSnapshot(r.hostID, r.ws, r.snapshot);
  finishRecovery(r);
  return true;
}
// Stamps the reads that feed app.restorePending (restore-model mergePending).
let pendingSeq = 0;
let refreshSeq = 0;
// Workspace-scoped reads are deferrable behind the first-screen terminal list
// and cancelled as soon as the user switches away.
const T0_DEFER_MS = 150;
function createAbort() {
  if (typeof AbortController === 'function') return new AbortController();
  const listeners = new Set();
  const signal = {
    aborted: false,
    addEventListener(type, fn) { if (type === 'abort') listeners.add(fn); },
    removeEventListener(type, fn) { if (type === 'abort') listeners.delete(fn); },
  };
  return { signal, abort() { if (signal.aborted) return; signal.aborted = true; for (const fn of [...listeners]) fn(); } };
}
const restoreReads = new Map(); // AbortController -> hostID\0ws scope
const pendingControllers = new Map(); // AbortController -> hostID
const abortPendingReads = () => {
  for (const [ctl, hostID] of pendingControllers) {
    ctl.abort?.();
    const n = (pendingInFlight.get(hostID) || 1) - 1;
    if (n <= 0) pendingInFlight.delete(hostID);
    else pendingInFlight.set(hostID, n);
  }
  pendingControllers.clear();
};
const abortRestoreReads = () => {
  for (const ctl of restoreReads.keys()) ctl.abort?.();
  restoreReads.clear();
};
const waitForTerminalsT0 = async (ctl) => {
  const t0 = app.terminalsLoadingPromise;
  if (!t0 || typeof t0.then !== 'function') return false;
  const timeout = typeof setTimeout === 'function'
    ? new Promise((resolve) => setTimeout(resolve, T0_DEFER_MS)) : Promise.resolve();
  const aborted = ctl ? new Promise((resolve) => {
    if (ctl.signal.aborted) resolve();
    else ctl.signal.addEventListener?.('abort', resolve, { once: true });
  }) : Promise.resolve();
  await Promise.race([t0.catch(() => {}), timeout, aborted]);
  return !!ctl?.signal?.aborted;
};
function notePending(hostID, at, view, only) {
  if (!hostDirectory().has(hostID)) return;
  const pending = app.restorePending.bound(hostID);
  for (const [ws, value] of M.mergePending(new Map(pending), at, M.pendingCounts(view), only)) pending.set(ws, value);
  bus.emit('restore-pending');
}

function keepSnapshot(ws, pending) {
  const hostID = activeHostID();
  if (!ownerExists(hostID, ws)) return;
  const r = recoveryAt(hostID, ws);
  // An empty offer may arrive after the launches but before their mapping.
  if (r && (r.inFlight || r.closing.size)) { writeSnapshot(hostID, ws, r.snapshot); return; }
  if (!pending) { if (r) retireRecovery(r); writeSnapshot(hostID, ws, null); return; }
  const saved = store.get(snapKey(ws), null);
  const merged = saved && typeof saved === 'object' ? saved : {};
  const keys = (n) => !n ? [] : n.k ? [`${n.k}:${n.id}`] : [...keys(n.a), ...keys(n.b)];
  if (opened.ws === ws && opened.hostID === activeHostID()) {
    for (const [ctx, c] of Object.entries(opened.contexts)) {
      if (!c || !Array.isArray(c.tabs)) continue;
      const into = merged[ctx] && Array.isArray(merged[ctx].tabs) ? merged[ctx] : (merged[ctx] = { tabs: [], active: c.active });
      // While every saved leaf is still present, this intact layout owns the
      // latest order/focus. Once pruning removed a leaf, retain its saved tree.
      const present = new Set(c.tabs.flatMap((tab) => keys(tab?.tree)));
      if (into.tabs.every((tab) => keys(tab?.tree).every((key) => present.has(key)))) { merged[ctx] = c; continue; }
      const retained = new Set(into.tabs.flatMap((tab) => keys(tab?.tree)));
      const unseen = (n) => {
        if (!n) return null;
        if (n.k) return retained.has(`${n.k}:${n.id}`) ? null : n;
        const a = unseen(n.a), b = unseen(n.b);
        return !a ? b : !b ? a : { ...n, a, b };
      };
      for (const tab of c.tabs) if (tab && !into.tabs.some((t) => t?.id === tab.id)) {
        const tree = unseen(tab.tree);
        if (tree) into.tabs.push({ ...tab, tree, focus: keys(tree).includes(tab.focus) ? tab.focus : keys(tree)[0] });
      }
      const order = new Map(c.tabs.map((tab, index) => [tab.id, index]));
      const live = [], pendingAfter = new Map();
      let anchor = null;
      for (const tab of into.tabs) {
        if (order.has(tab.id)) { live.push(tab); anchor = tab.id; continue; }
        if (!pendingAfter.has(anchor)) pendingAfter.set(anchor, []);
        pendingAfter.get(anchor).push(tab);
      }
      live.sort((a, b) => order.get(a.id) - order.get(b.id));
      const projected = [];
      const appendPending = (id) => projected.push(...(pendingAfter.get(id) || []));
      appendPending(null);
      for (const tab of live) { projected.push(tab); appendPending(tab.id); }
      const active = live.some((tab) => tab.id === c.active) ? c.active : into.active;
      merged[ctx] = { ...into, ...c, tabs: projected, active };
    }
  }
  if (r) r.snapshot = merged;
  writeSnapshot(hostID, ws, r ? r.snapshot : merged);
}

const host = () => document.getElementById('overlays') || document.body;

function hide() {
  if (bar) bar.remove();
  bar = null;
  barWs = null;
  picking = false;
}

// One bar per page, updated in place on every read (morph): a pressed button
// keeps its click and the open checklist keeps the user's ticks.
function render(ws, view, ended) {
  const st = M.barState(view, ended);
  if (!st || (barWs && barWs !== ws)) hide();
  if (!st) return;
  barWs = ws;
  if (st.mode === 'ended') picking = false;
  if (!bar) { bar = h('div.restore-bar', { 'data-native-overlay': true, role: 'status', 'aria-live': 'polite' }); host().append(bar); }
  bar.dataset.mode = st.mode;
  const text = h('div.txt', { key: 'txt' },
    h('div.nm', st.label),
    h('div.det', { title: st.names }, [st.detail, st.names].filter(Boolean).join(' · ')));
  const kids = [icon('refresh', 'lead'), text];
  if (st.mode !== 'ended') kids.push(h('button.btn.sm.restore-choose', { key: 'choose', type: 'button', 'aria-expanded': String(picking), onclick: togglePick }, '选择…'));
  kids.push(h('button.btn.sm', { key: 'dismiss', type: 'button', onclick: () => dismiss(ws, st.mode, M.shownItems(view, ended)) }, '忽略'));
  kids.push(h('button.btn.primary.sm', { key: 'primary', type: 'button', onclick: () => (st.mode === 'ended' ? resumeEnded(ws) : restore(ws, { andEnded: st.mode === 'both' })) }, icon('refresh'), st.primary));
  if (picking) kids.push(pickList(ws, view));
  morph(bar, kids, { freeze: 'all' }); // anchored at the bottom, centred
}

// FT166-01: the checklist above the bar. Not a panel: it closes with the bar.
// Rows are keyed by terminal id; a reread adds the new ones checked and keeps
// the user's ticks on the rest. The handlers read the live boxes, without the
// rows a reread dropped while the press held them (inert shells).
function pickList(ws, view) {
  const rows = M.choiceRows(view?.terminals);
  const boxes = () => [...bar.querySelectorAll('.restore-pick input[type=checkbox]')].filter((b) => !b.closest('[inert]'));
  const chosen = () => boxes().filter((b) => b.checked).map((b) => b.value);
  const set = (ids) => { for (const b of boxes()) b.checked = ids.includes(b.value); };
  return h('div.restore-pick', { 'data-native-overlay': true, key: 'pick', role: 'group', 'aria-label': '选择要恢复的终端和 Agent' },
    h('div.restore-pick-head',
      h('button.btn.sm', { type: 'button', onclick: () => set(rows.map((r) => r.id)) }, '全选'),
      h('button.btn.sm', { type: 'button', onclick: () => set(M.agentChoices(rows)) }, '只选 Agent'),
      h('button.btn.sm', { type: 'button', onclick: () => set([]) }, '全不选')),
    h('div.restore-pick-list', ...rows.map((r) => h('label.restore-pick-row', { key: r.id },
      h('input', { type: 'checkbox', checked: true, value: r.id, 'aria-label': `${r.name}（${r.kind === 'agent' ? 'Agent' : '终端'}）` }),
      h('span.restore-pick-kind', r.kind === 'agent' ? 'Agent' : '终端'),
      h('span.restore-pick-name', r.name),
      r.where && r.where !== r.name ? h('small', r.where) : null,
      r.note ? h('small', r.note) : null))),
    h('div.restore-pick-foot',
      h('small', '没选的留在列表里；忽略的 Agent 之后也不会出现在「全部续接」里'),
      h('button.btn.sm', { type: 'button', onclick: () => { const ids = chosen(); if (ids.length) dismiss(ws, 'restore', { ids }); } }, '忽略所选'),
      h('button.btn.primary.sm', { type: 'button', onclick: () => { const ids = chosen(); if (ids.length) restore(ws, { ids }); } }, '恢复所选')));
}

// Draws from the last read, which is what the bar shows. Inside the click the
// press still holds the bar's structure, so the list goes in or out directly;
// the render after it is what the hold's release replays.
function togglePick() {
  if (!bar || !offer) return;
  picking = !picking;
  if (picking) bar.append(pickList(offer.ws, offer.view));
  else bar.querySelector('.restore-pick')?.remove();
  render(offer.ws, offer.view, offer.ended);
  (picking ? bar.querySelector('.restore-pick input') : bar.querySelector('.restore-choose'))?.focus();
}

// refresh re-reads the offers for a workspace; a failed check never disturbs
// the page (the next workspace switch tries again). Both offers are read in
// parallel: the bar names both when both exist (FT166-02), and a failed read
// of the ended Agents leaves them out without clearing their saved layout.
// Resolves to the read, null when it did not finish.
export async function refresh(ws = app.wsId) {
  if (ws && ws !== app.wsId) return null;
  const seq = ++refreshSeq;
  if (!ws) { abortRestoreReads(); hide(); offer = null; return null; }
  if (barWs && barWs !== ws) hide();
  const focus = focusRef();
  const scope = `${focus.hostID}\u0000${ws}`;
  for (const [ctl, owner] of [...restoreReads]) {
    if (owner !== scope) { ctl.abort?.(); restoreReads.delete(ctl); }
  }
  const ctl = createAbort();
  restoreReads.set(ctl, scope);
  const current = () => !ctl?.signal?.aborted && seq === refreshSeq && stillFocused(focus) && ownerExists(focus.hostID, ws);
  try {
    const t0 = app.terminalsLoadingPromise;
    if (t0 && typeof t0.then === 'function') {
      if (await waitForTerminalsT0(ctl)) return null;
      if (!current()) return null;
    }
    const endedRead = apiFor(focus.hostID).restoreEnded(ws, ctl?.signal || null).catch(() => null);
    const at = ++pendingSeq;
    let view;
    try { view = await apiFor(focus.hostID).restoreList(ws, ctl?.signal || null); } catch { return null; }
    // This workspace's row count follows every read of its own list, so a
    // restore or dismissal here leaves no stale 「待恢复」 behind.
    if (!current()) return null;
    notePending(focus.hostID, at, view, ws);
    const ended = await endedRead;
    if (!current()) return null; // superseded, including a switch away and back
    const r = recoveryAt(focus.hostID, ws);
    const ids = recoveryIDs(view, ended);
    if (r) {
      r.endedUnknown = ended === null;
      if (!r.inFlight && ended !== null) r.pending = ids;
      else for (const id of ids) r.pending.add(id);
    }
    keepSnapshot(ws, ended === null || M.summary(view).count > 0 || ids.size > 0);
    offer = { ws, view, ended };
    if (store.get(snapKey(ws, focus.hostID), null)) prepareRecovery(ws, focus);
    render(ws, view, ended);
    return offer;
  } finally {
    if (ctl && restoreReads.get(ctl) === scope) restoreReads.delete(ctl);
  }
}

// FT63-04: every workspace's offers in one read (the server lists them all
// without ws). A failed read keeps the last counts; the next trigger retries.
const pendingLoaded = new Set();
const pendingInFlight = new Map();
export async function refreshPending(hostID = activeHostID()) {
  if (!hostID) return null;
  const hostApi = apiFor(hostID);
  const at = ++pendingSeq;
  const ctl = createAbort();
  if (ctl) pendingControllers.set(ctl, hostID);
  pendingInFlight.set(hostID, (pendingInFlight.get(hostID) || 0) + 1);
  let view;
  try {
    const t0 = app.terminalsLoadingPromise;
    if (t0 && typeof t0.then === 'function') {
      const timeout = typeof setTimeout === 'function'
        ? new Promise((resolve) => setTimeout(resolve, T0_DEFER_MS)) : Promise.resolve();
      const aborted = ctl ? new Promise((resolve) => {
        if (ctl.signal.aborted) resolve();
        else ctl.signal.addEventListener?.('abort', resolve, { once: true });
      }) : Promise.resolve();
      await Promise.race([t0.catch(() => {}), timeout, aborted]);
      if (ctl?.signal.aborted) return null;
    }
    view = await hostApi.restoreList(undefined, ctl?.signal || null);
    if (ctl?.signal?.aborted) return null;
  } catch {
    return null;
  } finally {
    if (ctl && pendingControllers.has(ctl)) {
      pendingControllers.delete(ctl);
      const n = (pendingInFlight.get(hostID) || 1) - 1;
      if (n <= 0) pendingInFlight.delete(hostID);
      else pendingInFlight.set(hostID, n);
    }
  }
  if (!hostDirectory().has(hostID)) return null;
  pendingLoaded.add(hostID);
  notePending(hostID, at, view, null);
  return app.restorePending.bound(hostID);
}
function ensurePendingLoaded(hostID = activeHostID()) {
  if (!hostID || pendingLoaded.has(hostID) || pendingInFlight.get(hostID)) return;
  const entry = hostDirectory().get(hostID);
  if (!entry || entry.state === 'offline') return;
  void refreshPending(hostID);
}

function pending(on) {
  const buttons = bar ? [...bar.querySelectorAll('button')] : [];
  const label = bar?.querySelector('.nm');
  const before = label?.textContent || '';
  for (const b of buttons) b.disabled = on;
  if (label && on) label.textContent = on;
  return () => { for (const b of buttons) b.disabled = false; if (label) label.textContent = before; };
}

// ids: the 「恢复所选」 subset; andEnded: the bar also offers ended Agents
// (FT166-02), continued once the list has been reopened.
async function restore(ws, { ids, andEnded = false } = {}) {
  if (busy || ws !== app.wsId || !ownerExists(activeHostID(), ws)) return;
  const request = {};
  busy = request;
  const focus = focusRef();
  const api = apiFor(focus.hostID);
  const r = startRecovery(ws, focus, request);
  const undo = pending('正在恢复…');
  try {
    const res = await api.restoreRun(M.restoreBody(ws, { ids }));
    if (!applyResult(r, focus, res?.restored, res?.skipped)) return;
    if (!stillFocused(focus)) return;
    toastError('', { message: M.resultText(res), detail: M.resultDetail(res) }, { kind: Array.isArray(res?.failed) && res.failed.length ? 'warn' : '' });
    if (M.heldTerminal(res) && (!r.edits.size || !res?.restored?.length)) focusTerminal(M.heldTerminal(res));
    hide();
    bus.emit('restore-done', res);
    busy = false;
    if (andEnded) { await resumeEnded(ws); return; }
    await refresh(ws); // failures stay on the list for another click
  } catch (e) {
    toastError('恢复失败：', e);
    undo();
  } finally {
    if (r.inFlight === request) r.inFlight = false;
    if (busy === request) busy = false;
  }
}

// FT149-03: 「全部续接」 first lists what each resume re-reads into the prompt
// cache, every Agent checked; unchecking is the user's call (nothing is
// refused or skipped here). The list is read fresh: loomd adds a run's cost
// once it has read the run. → the checked runs, [] when none is offered,
// null when cancelled. The session library uses it too.
export async function pickEndedRuns(ws, hostApi = apiFor(activeHostID()), onRead = () => {}, { isCurrent } = {}) {
  const focus = focusRef();
  const check = isCurrent || (() => stillFocused(focus));
  const view = await hostApi.restoreEnded(ws);
  if (!check()) return null;
  onRead(view);
  const agents = Array.isArray(view?.agents) ? view.agents : [];
  if (!agents.length) return [];
  const picked = new Set(agents.map((a) => a.run));
  const total = h('p.hint.resume-cost-total', { 'aria-live': 'polite' });
  const sum = () => { total.textContent = resumeCostTotal(agents, picked) || '没有选中的 Agent'; };
  const rows = agents.map((a) => {
    const name = a.title || a.profile || a.run, cost = resumeCost(a).text;
    const box = h('input', { type: 'checkbox', checked: true, value: a.run, 'aria-label': `${name}：${cost}`,
      onchange: () => { if (box.checked) picked.add(a.run); else picked.delete(a.run); sum(); } });
    return h('label.restore-pick-row.resume-cost-row', box, h('span.restore-pick-name', name), h('small', cost));
  });
  sum();
  const runs = await modal({
    title: '全部续接',
    body: h('div.resume-cost',
      h('p', `${resumeAllText(view)}。续接后各自的第一条消息要把上下文重新读进缓存：`),
      h('div.restore-pick-list', { role: 'group', 'aria-label': '要续接的 Agent' }, ...rows),
      total),
    buttons: [{ label: '取消', value: null }, { label: '续接所选', primary: true, onClick: () => (picked.size ? [...picked] : false) }],
    init: () => setTimeout(() => rows[0]?.querySelector('input')?.focus(), 0),
  });
  return Array.isArray(runs) ? runs : null;
}

// 「全部续接」 (UD-02) from the main page, as the session library does it.
async function resumeEnded(ws) {
  if (busy || ws !== app.wsId || !ownerExists(activeHostID(), ws)) return;
  const request = {};
  busy = request;
  const focus = focusRef();
  const api = apiFor(focus.hostID);
  const r = startRecovery(ws, focus, request);
  let undo = () => {};
  try {
    let runs;
    try {
      runs = await pickEndedRuns(ws, api, (ended) => {
        if (!currentRecovery(r)) return;
        r.endedUnknown = false;
        for (const id of endedTerminalIDs(ended)) { r.pending.add(id); r.known.delete(id); }
      }, { isCurrent: () => currentRecovery(r) && stillFocused(focus) });
    } catch (e) {
      if (currentRecovery(r)) r.endedUnknown = true;
      if (stillFocused(focus)) toastError('读取可续接的 Agent 失败：', e, { kind: 'warn' });
      return;
    }
    if (!currentRecovery(r) || !stillFocused(focus)) return;
    if (!runs?.length) {
      r.inFlight = false;
      finishRecovery(r);
      busy = false;
      if (runs) await refresh(ws);
      return;
    }
    undo = pending('正在续接…');
    const res = await api.restoreEndedRun(M.endedBody(ws, { runs }));
    const restored = (Array.isArray(res?.restored) ? res.restored : [])
      .filter((item) => typeof item?.terminalFrom === 'string' && item.terminalFrom)
      .map((item) => ({ ...item, from: item.terminalFrom }));
    if (!applyResult(r, focus, restored)) return;
    if (!stillFocused(focus)) return;
    toast(M.resultText(res), Array.isArray(res?.failed) && res.failed.length ? 'warn' : '');
    if (M.heldTerminal(res) && (!r.edits.size || !res?.restored?.length)) focusTerminal(M.heldTerminal(res));
    bus.emit('restore-done', res);
    busy = false;
    await refresh(ws); // a refused Agent stays offered
  } catch (e) {
    if (stillFocused(focus)) { toastError('续接失败：', e); undo(); }
  } finally {
    if (r.inFlight === request) r.inFlight = false;
    if (busy === request) busy = false;
  }
}

// mode: what the bar offered; ids/runs: what it showed (BG231-01: anything
// filed after the bar was drawn stays offered), ids the 「忽略所选」 subset.
// The server skips what has left the offer since (BG263-02); either way the
// bar is reread, so a failure does not leave it showing a stale list.
async function dismiss(ws, mode, { ids, runs }) {
  const focus = focusRef(), hostApi = apiFor(focus.hostID);
  if (busy) return;
  busy = true;
  try {
    if (mode !== 'ended') {
      await hostApi.restoreDismiss(M.dismissBody(ws, ids));
      const r = recoveryAt(focus.hostID, ws);
      if (r && currentRecovery(r)) { for (const id of ids) r.pending.delete(id); finishRecovery(r); }
    }
    if (mode !== 'restore') await hostApi.restoreEndedRun(M.endedBody(ws, { runs, dismiss: true }));
  } catch (e) {
    toastError('忽略失败：', e);
  } finally {
    busy = false;
    picking = false; // acted on: the reread draws the bar without the list
  }
  if (stillFocused(focus)) await refresh(ws); // the unchosen ones stay offered
}

// FT167-01: the palette's way in. Each reads the offers fresh: the bar may
// have been dismissed or covered by a toast.
async function restoreCommand() {
  const focus = focusRef();
  const ws = focus.wsID;
  const now = await refresh(ws);
  if (!stillFocused(focus)) return;
  if (!now) { toast('读取待恢复列表失败', 'warn'); return; }
  if (M.summary(now.view).count) { if (!bar?.querySelector('.restore-pick')) togglePick(); return; }
  if (M.barState(now.view, now.ended)) { await resumeEnded(ws); return; }
  toast('没有需要恢复的终端');
}
async function resumeCommand() {
  const focus = focusRef();
  const hostApi = apiFor(focus.hostID);
  const ws = focus.wsID;
  let ended;
  try { ended = await hostApi.restoreEnded(ws); } catch (e) { if (stillFocused(focus)) toastError('读取可续接的 Agent 失败：', e, { kind: 'warn' }); return; }
  if (!stillFocused(focus)) return;
  if (!M.barState(null, ended)) { toast('没有被 ptyd 重启打断、可以续接的 Agent'); return; }
  await resumeEnded(ws);
}
const needWs = () => !!app.wsId;
register('restoreTerminals', { title: '恢复上次的终端/Agent…', run: () => restoreCommand(), icon: 'refresh', category: '终端', enabled: needWs });
register('resumeEndedAgents', { title: '全部续接被 ptyd 重启打断的 Agent', run: () => resumeCommand(), icon: 'refresh', category: 'Agent', enabled: needWs });
register('editHealRules', { title: '编辑自愈规则…', run: () => editHealRulesDialog(), icon: 'warn', category: 'Agent' });

// A workspace switch is when the offer is for another set of terminals.
// Runs synchronously when main.js has loaded the saved layout and before it
// fetches the terminal list, so the copy still has the dead terminals.
bus.on('host', () => { abortRestoreReads(); refreshSeq++; hide(); offer = null; });
bus.on('link', ({ hostID } = {}) => { if (hostID && hostID === activeHostID()) ensurePendingLoaded(hostID); });
bus.on('layout-saving', ({ hostID, wsID, contexts }) => observe(recoveryAt(hostID, wsID), contexts));
bus.on('terminal-layout-reconcile', ({ phase, hostID, wsID }) => {
  let r = recoveryAt(hostID, wsID);
  if (!r && phase === 'after' && stillFocused({ hostID, wsID }) && ownerExists(hostID, wsID) && store.get(snapKey(wsID, hostID), null)) {
    r = prepareRecovery(wsID, { hostID, wsID }, true);
  }
  if (!r || !currentRecovery(r)) return;
  if (phase === 'before') observe(r, app.ui.contexts);
  else M.syncRecoveryBaseline(r, app.ui.contexts);
});
bus.on('terminal-close-start', ({ hostID, wsID, id }) => {
  const r = recoveryAt(hostID, wsID);
  if (r && currentRecovery(r)) r.closing.add(id);
});
bus.on('terminal-close-failed', ({ hostID, wsID, id }) => {
  const r = recoveryAt(hostID, wsID);
  if (r && currentRecovery(r)) { r.closing.delete(id); finishRecovery(r); }
});
bus.on('terminal-closed', ({ hostID, wsID, id }) => {
  const r = recoveryAt(hostID, wsID);
  if (!r || !currentRecovery(r)) return;
  const focused = stillFocused({ hostID, wsID });
  const ui = focused ? app.ui : loadUi(wsID, hostID);
  observe(r, ui.contexts);
  r.closed.add(id);
  // This explicit close can finish after navigation. Its source layout and
  // recovery target are updated together, never the selected destination.
  // On screen, dropClosedPane still owns the actual tree, broadcasts and
  // redraw; this listener must not remove its leaf ahead of that function.
  if (!focused) {
    M.closeLayoutTerminal(ui.contexts, id);
    observe(r, ui.contexts);
    persistUi(hostID, wsID, ui);
  } else if (M.advanceSnapshot(r.snapshot, [], r.closed)) {
    writeSnapshot(hostID, wsID, r.snapshot);
  }
  r.closing.delete(id);
  finishRecovery(r);
});
function forgetRecovery(hostID, wsID) {
  for (const r of recovering.values()) if (r.hostID === hostID && (!wsID || r.ws === wsID)) retireRecovery(r);
  if (opened.hostID === hostID && (!wsID || opened.ws === wsID)) opened = { hostID: null, ws: null, contexts: {} };
  if (hostID === activeHostID() && (!wsID || wsID === app.wsId)) { refreshSeq++; hide(); offer = null; }
}
bus.on('hosts-removed', (ids) => {
  for (const id of ids) {
    pendingLoaded.delete(id);
    app.restorePending.bound(id).clear();
    forgetRecovery(id);
  }
});
bus.on('workspace-deleted', ({ hostID, wsID }) => forgetRecovery(hostID, wsID));
function workspacesRead(hostID, workspaces) {
  const present = new Set(workspaces.map((w) => w.id));
  for (const r of recovering.values()) if (r.hostID === hostID && !present.has(r.ws)) forgetRecovery(hostID, r.ws);
  if (opened.hostID === hostID && opened.ws && !present.has(opened.ws)) forgetRecovery(hostID, opened.ws);
}
bus.on('workspace-lists', () => { ensurePendingLoaded(activeHostID()); workspacesRead(activeHostID(), app.workspaces); });
bus.on('workspace-list-read', ({ hostID, workspaces }) => workspacesRead(hostID, workspaces));
// An authoritative terminal list can arrive before the offer read, or after
// edits made since opening. Capture before the first leaf is removed, rather
// than waiting for either response or relying on the opening's older layout.
bus.on('terminal-layout-prune', () => {
  opened = { hostID: activeHostID(), ws: app.wsId, contexts: M.snapshotContexts(app.ui.contexts) };
  if (app.wsId) keepSnapshot(app.wsId, true);
});
bus.on('workspace', () => {
  abortRestoreReads();
  ensurePendingLoaded(activeHostID());
  opened = { hostID: activeHostID(), ws: app.wsId, contexts: M.snapshotContexts(app.ui.contexts) };
  refresh(app.wsId);
});

// A ptyd that died under open terminals is noticed here first (the streams end
// or the new ptyd does not know them); the new ptyd has by then filed them in
// the restore list, which only a read finds. Without this the bar would wait
// for the next workspace switch or reload.
bus.on('terminal-ended', debounce(() => { refresh(app.wsId); refreshPending(); }, 800));
