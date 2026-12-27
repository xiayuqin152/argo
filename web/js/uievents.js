import { previewKind } from './images-model.js';
import { previewArtifact } from './images.js';
// `loomd ui …` page events (docs/api.md v1.10, internal/uibus/EVENTS.md):
// the "ui" feed of the window's event socket (events.js, /api/events; follows
// the workspace) pushes {type:"ui", id, op, ws, run, terminal, …}; the page does
// it and answers POST /api/ui/ack {id, ok, result?|error} within 10 s.
//   open, diff, editor.diff and changed use native file and review views.
//   notify {title, body?, key?} → native bridge notify / Notification API
//   terminal.new {cwd, title?, focus} → POST /api/terminals in the context
import { LiveSocket, apiFor, api } from './api.js';
import { activeClient, activeHostID, HostScopedSet } from './host-client.js';
import { app, hostFocused, stillFocused } from './state.js';
import { contextOf, contextRoots, contextLabel } from './contexts.js';
import { notify, inNativeShell } from './bridge.js';
import { within, h, bus } from './util.js';
import { subscribeFeed, unsubscribeFeed, sendFeed } from './events.js';
import { modal, toast } from './ui.js';
import { eventWorkspace, switchesWorkspace } from './uievents-model.js';
import { openRequestedLink } from './link-actions.js';
//     owning cwd, without switching tabs or taking focus unless `focus`
//     owning cwd, without switching workspaces, tabs or taking focus unless
//     `focus`; one made in another workspace says so with 「查看」 (BG481-01)
//   url {url} → like ⌘/Ctrl+click on a link in the caller's terminal
//     (FT64-02; plain Web offers it in a toast), acked with {opened}
//   review.replied {run, note, repo, path, line} → one-way (WF-08), no ack:
//     bus 'review-replied' marks that Agent's pane head once
// A call from outside any workspace whose path lies in several carries
// `candidates` instead of `ws`; when none is current the page asks the user
// which one to use and acknowledges {asked: ids} right away.
// The feed also carries {type:"health", seq, warnings} (FT16-01): the snapshot
// right after hello and every change, applied by health-warnings.js.
import { shouldReportPresent, PRESENT_EVERY } from './presence-model.js';
import { applyHealthPush, healthSocketOpened } from './health-warnings.js';
import { effectiveAppearance } from './appearance.js';
import { currentScheme } from './term-scheme.js';
import { savedScrollback, terminalDiagnostics } from './terminal-diagnostics.js';

let subscribed = false; // the ui feed follows the current workspace
let hooks = {};
const done = new HostScopedSet();  // event ids already handled (a reconnect may deliver again), per host
export const uiStats = { events: 0, acks: 0, errors: 0, last: null };

// Presence (v1.39): visible + focused + recent input, at most once per 30 s.
// Reported on the same authenticated socket; loomd treats the user as away
// after two minutes without a report. Unrelated to "watching" an Agent.
let lastActivity = 0;
let lastSent = 0;
// FT23-01 「我先走了」: {type:"leave"} on the same ui subscription of the
// window socket (so an earlier present cannot overtake it) and no presence
// until the user is back. A subscription that (re)opens meanwhile says it
// again: a restarted loomd forgot.
let leaving = false;
export function reportLeave() {
  leaving = true;
  sendFeed('ui', { type: 'leave' });
}
export function reportBack() {
  leaving = false;
  lastSent = 0;
  markActivity();
}
export function syncLeaveState(on) {
  leaving = !!on;
  if (leaving) sendFeed('ui', { type: 'leave' });
}
function markActivity() {
  lastActivity = Date.now();
  maybePresent();
}
let lastThemeReport = '';
function currentThemeMessage() {
  const appearance = effectiveAppearance(), scheme = currentScheme();
  if ((appearance !== 'dark' && appearance !== 'light') || !scheme?.id || !scheme?.name) return { type: 'theme', known: false };
  // This is the already resolved Argo/xterm scheme, not a saved preference or
  // a CLI's private SGR/theme cache.
  return { type: 'theme', known: true, appearance, id: scheme.id, name: scheme.name };
}
export function reportTheme() {
  if (!subscribed) return;
  const message = currentThemeMessage(), signature = JSON.stringify(message);
  if (signature === lastThemeReport) return;
  if (sendFeed('ui', message)) lastThemeReport = signature;
}
bus.on('appearance', reportTheme);
bus.on('settings', reportTheme);
function maybePresent() {
  if (!subscribed || leaving) return;
  if (document.visibilityState !== 'visible') return;
  const now = Date.now();
  if (lastSent && now - lastSent < PRESENT_EVERY) return;
  const focused = typeof document.hasFocus === 'function' ? document.hasFocus() : true;
  if (!shouldReportPresent({ visible: true, focused, lastActivity, lastSent, now })) return;
  if (sendFeed('ui', { type: 'present' })) {
    lastSent = now;
    bus.emit('present'); // FT148-02: the review hint re-checks on a new day
  }
}
if (typeof window !== 'undefined') {
  for (const ev of ['keydown', 'pointerdown', 'wheel', 'scroll', 'touchstart']) {
    window.addEventListener(ev, markActivity, { passive: true, capture: true });
  }
  window.addEventListener('focus', maybePresent);
  document.addEventListener('visibilitychange', maybePresent);
  const timer = setInterval(maybePresent, Math.min(5000, PRESENT_EVERY));
  if (typeof timer?.unref === 'function') timer.unref();
}

// hooks: {switchWorkspace(id) → Promise, code(msg, done(ok)), addTerminal(info, ctx, {focus}), showTerminal(ws, ctx, termId, hostID), paneCtx(termId) → ctx|null, size() → {cols, rows}}
export function connectUiEvents(wsId, h) {
  hooks = h;
  const hostID = activeHostID();
  subscribed = false;
  lastThemeReport = '';
  if (!wsId) { unsubscribeFeed('ui'); return; }
  subscribed = true;
  subscribeFeed('ui', wsId, {}, { client: activeClient(),
    // Every (re)subscription is a fresh start for loomd: it says 「我先走了」
    // again while the user is away (a restarted loomd forgot).
    // Its health snapshot follows hello: a new seq series (FT16-01).
    onState: (state) => {
      if (state !== 'open') return;
      lastThemeReport = '';
      healthSocketOpened(hostID);
      if (leaving) sendFeed('ui', { type: 'leave' }); else maybePresent();
      reportTheme();
    },
    onData: (m) => {
      if (m?.type === 'health') { applyHealthPush(m, hostID); return; } // FT16-01, no receipt
      if (m?.type !== 'ui' || typeof m.id !== 'string' || typeof m.op !== 'string') return;
      // WF-08: a one-way notice (no receipt, no workspace switch): an Agent
      // answered a review note; review.js marks that Agent's pane head.
      if (m.op === 'review.replied') { if (str(m.run) && str(m.note)) bus.emit('review-replied', { hostID, ws: m.ws || '', run: m.run, note: m.note, repo: m.repo || '', path: m.path || '', line: posInt(m.line) }); return; }
      handle(m, hostID);
    },
  });
}

// The ack goes back to the host that sent the event, however long the page took.
async function handle(ev, hostID) {
  const seen = done.bound(hostID);
  if (seen.has(ev.id)) return;
  seen.add(ev.id);
  if (seen.size > 500) seen.delete(seen.values().next().value);
  uiStats.events++;
  let out;
  try {
    const result = await perform(ev, hostID);
    out = { id: ev.id, ok: true, ...(result ? { result } : {}) };
  } catch (e) {
    uiStats.errors++;
    out = { id: ev.id, ok: false, error: e?.message || '操作失败' };
  }
  uiStats.last = { op: ev.op, ...out };
  try { await apiFor(hostID).uiAck(out); uiStats.acks++; } catch { /* too late or gone: loomd already answered the agent */ }
}

// The context for a path in workspace ws: the caller terminal's context when
// it contains the path, else the deepest root containing it.
function previewCtx(ev, path, ws = app.ws) {
  const own = ev.context || (ev.terminal ? hooks.paneCtx?.(ev.terminal) : null);
  if (own && contextRoots(ws, own).some((r) => within(path, r))) return own;
  return contextOf(ws, path) || own || app.ui?.ctx || null;
}

function ctxFor(ev, path, ws = app.ws) {
  const own = ev.context || (ev.terminal ? hooks.paneCtx?.(ev.terminal) : null);
  if (own && contextRoots(ws, own).some((r) => within(path, r))) return own;
  const c = contextOf(ws, path);
  if (!c) throw new Error((ws === app.ws ? '路径不在当前工作区的根目录里：' : `路径不在工作区「${ws.name}」的根目录里：`) + path);
  return c;
}
const str = (v) => typeof v === 'string' && v !== '';
const posInt = (v) => (Number.isInteger(v) && v > 0 ? v : undefined);
const wsLabel = (w) => {
  const p = (app.projects || []).find((x) => x.id === w.projectId);
  return p && p.name !== w.name ? `${p.name} · ${w.name}` : w.name;
};

// The user picks the workspace; the workspace list is read again after the
// choice, since it may have changed while the dialog was open.
async function askWorkspace(ev, ids, hostID) {
  const where = ev.path || ev.repo || ev.cwd;
  const buttons = ids.map((id) => app.workspaces.find((w) => w.id === id)).filter(Boolean)
    .map((w, i) => ({ label: wsLabel(w), value: w.id, primary: i === 0 }));
  const picked = await modal({
    title: '在哪个工作区打开？', center: true,
    body: h('p', `${where} 属于多个工作区，选择一个：`),
    buttons: [{ label: '取消', value: null }, ...buttons],
    init: ({ box }) => box.classList.add('workspace-choice-dialog'),
  });
  if (!picked) return;
  if (!app.workspaces.some((w) => w.id === picked)) { toast('这个工作区已经不在了', 'err'); return; }
  try { await perform({ ...ev, ws: picked, candidates: undefined }, hostID); }
  catch (e) { toast(e?.message || '操作失败', 'err'); }
}

async function perform(ev, hostID) {
  if (!hostFocused(hostID)) throw new Error('页面已切换到另一台主机，没有执行');
  if (ev.op === 'terminal.diagnostics') {
    if (!str(ev.targetTerminal) || !ev.ws || ev.ws !== app.wsId) throw new Error('诊断目标不在当前工作区');
    return terminalDiagnostics({ hostID, ws: ev.ws, id: ev.targetTerminal,
      pane: hooks.diagnosticPane(ev.targetTerminal, hostID), settingsScrollback: app.settings.termScrollback,
      saved: savedScrollback(), moduleVersion: hooks.diagnosticsVersion() });
  }
  const api = apiFor(hostID);
  // A link a program opens never switches the workspace or context under
  // the user (BG121-01): outside the one in view it is only offered.
  if (ev.op === 'url') return openUrl(ev, hostID);
  const where = eventWorkspace(ev, app.wsId, app.workspaces.map((w) => w.id));
  if (where.error) throw new Error(where.error);
  if (where.ask) { void askWorkspace(ev, where.ask, hostID); return { asked: where.ask }; }
  if (switchesWorkspace(ev, where.ws, app.wsId)) {
    await hooks.switchWorkspace(where.ws);
    if (!hostFocused(hostID) || where.ws !== app.wsId) throw new Error('工作区已切换，没有执行');
  }
  switch (ev.op) {
    case 'preview': {
      const pKind = previewKind(ev.path);
      if (pKind === 'markdown' || pKind === 'notebook' || pKind === 'mermaid') return hooks.file({ ws: app.wsId, path: ev.path, ctx: previewCtx(ev, ev.path), terminal: ev.terminal, hostID });
      return previewArtifact({ ws: ev.ws || app.wsId, path: ev.path, terminal: ev.terminal, ctx: ev.terminal ? hooks.paneCtx?.(ev.terminal) : contextOf(app.ws, ev.path) });
    }
    case 'review.open': {
      const ctx = ev.repo ? ctxFor(ev, ev.repo) : app.ui.ctx;
      return hooks.code({ hostID, ws: app.wsId, ctx, repo: ev.repo, title: ev.title, type: ev.op, review: ev.review });
    }
    case 'open': case 'diff': case 'editor.diff': case 'changed': {
      const path = ev.op === 'changed' ? ev.repo : ev.path;
      if (!str(path)) throw new Error(ev.op === 'changed' ? '缺少 repo' : '缺少 path');
      const source = { hostID, ws: app.wsId, ctx: ctxFor(ev, path), terminal: ev.terminal, preserveFocus: !!ev.preserveFocus };
      if (ev.op === 'open') return hooks.file({ ...source, path, line: posInt(ev.line), column: posInt(ev.column) });
      if (ev.op === 'editor.diff') {
        if (typeof ev.before !== 'string' || typeof ev.after !== 'string') throw new Error('缺少改动快照');
        return hooks.code({ ...source, type: ev.op, path, before: ev.before, after: ev.after, title: ev.title });
      }
      return hooks.code({ ...source, type: ev.op, repo: ev.repo, path: ev.path });
    }
    case 'notify': {
      if (!str(ev.title)) throw new Error('缺少标题');
      notify(ev.title, typeof ev.body === 'string' ? ev.body : '', str(ev.key) ? ev.key : undefined);
      return null;
    }
    case 'terminal.new': {
      if (!str(ev.cwd)) throw new Error('缺少 cwd');
      // Made in the event's workspace, shown or not (BG481-01). The page may
      // switch workspaces while the request runs; the terminal is created on
      // the server anyway and that workspace's next list read shows it. The
      // shown workspace keeps it, and addTab focuses a terminal already shown
      // instead of adding a second one; elsewhere a toast offers 「查看」.
      const ws = app.workspaces.find((w) => w.id === where.ws);
      const ctx = ctxFor(ev, ev.cwd, ws);
      const title = str(ev.title) ? ev.title.slice(0, 120) : '';
      const info = await apiFor(hostID).createTerminal({ ws: ws.id, cwd: ev.cwd, context: ctx, ...(title ? { title } : {}), ...hooks.size() });
      if (stillFocused({ hostID, wsID: ws.id })) hooks.addTerminal(info, ctx, { focus: ev.focus === true });
      else toast(`Agent 在「${wsLabel(ws)}」新建了终端${title ? `「${title}」` : ''}`, '', { action: { label: '查看', run: () => hooks.showTerminal(ws.id, ctx, info.id, hostID) } });
      return { terminal: info.id };
    }
    case 'terminal.split': case 'terminal.focus': case 'terminal.set-title': {
      const id = ev.targetTerminal;
      if (!str(id)) throw new Error('缺少目标终端');
      if (!stillFocused({ hostID, wsID: where.ws })) throw new Error('页面已切换，没有执行终端操作');
      if (ev.op === 'terminal.focus') {
        if (!await hooks.focusTerminal?.(id, { hostID, ws: where.ws })) throw new Error('无法聚焦目标终端');
      } else if (ev.op === 'terminal.split') {
        if (!hooks.paneCtx?.(id)) throw new Error('目标终端不在页面中');
        if (!['right', 'down'].includes(ev.direction)) throw new Error('拆分方向必须是 right 或 down');
        if (!await hooks.splitTerminal?.(id, ev.direction)) throw new Error('拆分终端失败');
      } else {
        if (!hooks.paneCtx?.(id)) throw new Error('目标终端不在页面中');
        if (typeof ev.title !== 'string') throw new Error('缺少 title');
        const terminal = await api.terminal(id);
        if (!stillFocused({ hostID, wsID: where.ws })) throw new Error('页面已切换，没有执行终端操作');
        if (terminal.agent?.run) {
          // Managed panes are named by the Agent, just like the tab's own
          // rename action. Its manifest override also names history/resume.
          const run = terminal.agent.run;
          const renamed = await api.renameAgent(run, ev.title);
          if (stillFocused({ hostID, wsID: where.ws })) {
            const agent = app.agents.get(run);
            if (agent) agent.title = renamed?.title ?? ev.title;
            bus.emit('agents-changed');
          }
        } else {
          const info = await api.renameTerminal(id, ev.title);
          if (stillFocused({ hostID, wsID: where.ws })) hooks.terminalTitle?.(id, info);
        }
      }
      return { terminal: id };
    }
  }
  throw new Error('页面不认识这个操作：' + ev.op);
}

function openUrl(ev, hostID = activeHostID()) {
  const here = !str(ev.ws) || ev.ws === app.wsId;
  const ctx = here && ev.terminal ? hooks.paneCtx?.(ev.terminal) : null;
  const key = ctx ? hooks.paneKey?.(ev.terminal) : null;
  const where = ctx ? contextLabel(app.ws, ctx).name : (app.workspaces.find((w) => w.id === ev.ws)?.name || '');
  // claim: the one-time token loomd gave an identifiable caller; it goes onto the
  // native open so that only the tab opened for this link becomes the caller's.
  // reuse: that caller's own tab, which loomd moves to the link instead (the
  // answer says `reused` and nothing is opened here).
  const done = openRequestedLink(ev.url, { native: inNativeShell(), swap: !!app.settings.browserLinkSwap, ctx: ctx || undefined, key: key || undefined, hostID,
    foreground: !!ctx && ctx === app.ui.ctx, where, claim: str(ev.claim) ? ev.claim : undefined, reuse: str(ev.reuse) ? ev.reuse : undefined });
  return { opened: done.opened, ...(done.reused ? { reused: true } : {}) };
}
