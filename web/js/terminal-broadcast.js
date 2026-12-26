// Broadcast input controller (docs/api.md v1.37), extracted from terminals.js.
// Off after any page reload and never saved: a broadcast that silently came
// back would send the next keystroke to terminals the user forgot about. The
// switch is keyed by the stable tab id, not the tab object: a workspace switch
// or terminal-list reload rebuilds the tab objects but keeps the same layout
// ids, so the user's switch survives within this page session.
import { bus } from './util.js';
import { HostScopedMap, HostScopedSet } from './host-client.js';
import { app } from './state.js';
import { confirmDialog, toast } from './ui.js';
import {
  broadcastGroup, shouldAutoStop, needsEnterConfirm, guardEnter,
  plainShell, missingBroadcastIds, broadcastTally, busyState, busyEnterNote,
} from './broadcast.js';

const BUSY_NOTE_MS = 5000;

export function createBroadcastController({ activeTab, tabPanes, panes, tabOf, dedupeHeads, renderTabs, isFloating = () => false }) {
  const broadcasts = new HostScopedSet();        // tab.id
  const broadcastMeta = new HostScopedMap();     // tab.id -> {enterConfirmed, enterPending}
  const broadcastWs = new HostScopedMap();       // tab.id -> workspace id that owned it at start
  // Pane exclusions belong to the same host as the tab.
  const broadcastOut = new HostScopedMap();

  // A plain description keeps the pure selection rules (broadcast.js) usable.
  const paneBroadcastInfo = (p, tab = null) => ({
    key: p.key, kind: p.kind, alive: p.info?.alive !== false,
    agent: !!p.agent, agentCli: !!p.info?.unmanaged?.engine,
    floating: !!isFloating(p),
    bracketedMode: p.bracketedMode,
    excluded: !!tab && !!broadcastOut.get(tab.id)?.has(p.key),
  });
  const allTabInfos = (tab) => tabPanes(tab).map((p) => paneBroadcastInfo(p, tab));
  const broadcastPanesOf = (tab) => broadcastGroup(allTabInfos(tab)).map((d) => panes.get(d.key)).filter(Boolean);
  const broadcasting = (tab = activeTab()) => !!tab && broadcasts.has(tab.id);

  // Participating terminals of the tab (source included): what 「广播 N 个终端」 means.
  function broadcastCount(tab = activeTab()) { return broadcasting(tab) ? broadcastPanesOf(tab).length : 0; }

  // {count, total, note, tab}: 「广播 count/total 个终端」 and FT160-02's short note.
  function broadcastSummary() {
    const tab = activeTab();
    if (!broadcasting(tab)) return null;
    const note = broadcastMeta.get(tab.id)?.note || '';
    return { ...broadcastTally(allTabInfos(tab)), note, tab };
  }

  function applyBroadcast(tab) {
    if (!tab) return;
    const on = broadcasts.has(tab.id);
    for (const p of tabPanes(tab)) {
      const info = paneBroadcastInfo(p, tab);
      const eligible = on && plainShell(info);
      p.el?.classList.toggle('bcast', eligible && !info.excluded);
      p.setBroadcastHint?.(on && !!p.isAgentPane);
      p.setBroadcastMember?.(eligible ? !info.excluded : null);
    }
    dedupeHeads(tab);
  }

  // FT160-01: take one plain shell out of (or back into) the tab's broadcast.
  // Down to one member, the broadcast stops as it does when panes close.
  function setBroadcastMember(p, member) {
    const tab = p && tabOf(p.ctx, p.key);
    if (!tab || !broadcasts.has(tab.id) || !plainShell(paneBroadcastInfo(p))) return false;
    const out = broadcastOut.get(tab.id) || new Set();
    if (member) out.delete(p.key); else out.add(p.key);
    broadcastOut.set(tab.id, out);
    if (reconcileBroadcast(tab)) return true;
    applyBroadcast(tab);
    renderTabs();
    bus.emit('broadcast-changed');
    bus.emit('terminals-changed');
    return true;
  }

  const broadcastMember = (p) => {
    const tab = p && tabOf(p.ctx, p.key);
    return !!tab && broadcasts.has(tab.id) && plainShell(paneBroadcastInfo(p))
      ? !broadcastOut.get(tab.id)?.has(p.key)
      : null;
  };

  // FT160-02: an Enter that reached a target still running its previous command
  // is said for a few seconds in the status bar; nothing is held back.
  function noteBusyEnter(tab, targets) {
    const meta = broadcastMeta.get(tab.id);
    if (!meta) return;
    const order = tabPanes(tab).map((p) => p.key);
    const text = busyEnterNote(targets.map((t) => ({ n: order.indexOf(t.key) + 1, busy: busyState(t.blocks?.recs) })));
    if (!text) return;
    meta.note = text;
    clearTimeout(meta.noteTimer);
    meta.noteTimer = setTimeout(() => { if (meta.note === text) { meta.note = ''; bus.emit('broadcast-changed'); } }, BUSY_NOTE_MS);
    bus.emit('broadcast-changed');
  }

  function reconcileBroadcast(tab) {
    if (!tab || !broadcasts.has(tab.id)) return false;
    const group = broadcastPanesOf(tab);
    if (!shouldAutoStop(group.length, group.length - 1)) return false;
    return stopBroadcast(tab, { message: '没有可接收广播的其它终端，已停止广播' });
  }

  // A switch whose tab no longer exists cannot be shown or stopped from its own
  // tab menu. Callers of this path are silent layout reconciliations (a terminal
  // list no longer contains the tab), so tell the user once.
  function pruneMissingBroadcasts() {
    if (!broadcasts.size || !app.wsId) return;
    const live = [];
    for (const c of Object.values(app.ui.contexts || {})) for (const tab of c.tabs || []) if (tab?.id) live.push(tab.id);
    const missing = missingBroadcastIds([...broadcasts].map((id) => ({ id, ws: broadcastWs.get(id) })), app.wsId, live);
    for (const id of missing) {
      broadcasts.delete(id);
      clearTimeout(broadcastMeta.get(id)?.noteTimer);
      broadcastMeta.delete(id);
      broadcastWs.delete(id);
      broadcastOut.delete(id);
    }
    if (!missing.length) return;
    renderTabs();
    bus.emit('broadcast-changed');
    bus.emit('terminals-changed');
    toast('广播已停止：原来的标签已不存在');
  }

  function startBroadcast(tab = activeTab()) {
    if (!tab?.tree) return false;
    if (broadcasts.has(tab.id)) return true;
    const group = broadcastPanesOf(tab);
    if (group.length < 2) { toast('本标签没有其它可接收广播的终端', 'warn'); return false; }
    broadcasts.add(tab.id);
    broadcastWs.set(tab.id, app.wsId);
    broadcastMeta.set(tab.id, { enterConfirmed: false, enterPending: false });
    applyBroadcast(tab);
    renderTabs();
    bus.emit('broadcast-changed');
    bus.emit('terminals-changed');
    toast(`广播已开启：本标签 ${group.length} 个终端都会收到输入`);
    return true;
  }

  function stopBroadcast(tab = activeTab(), { message = '已停止广播' } = {}) {
    if (!tab || !broadcasts.has(tab.id)) return false;
    broadcasts.delete(tab.id);
    clearTimeout(broadcastMeta.get(tab.id)?.noteTimer);
    broadcastMeta.delete(tab.id);
    broadcastWs.delete(tab.id);
    broadcastOut.delete(tab.id);
    applyBroadcast(tab);
    renderTabs();
    bus.emit('broadcast-changed');
    bus.emit('terminals-changed');
    if (message) toast(message);
    return true;
  }

  function toggleBroadcast(tab = activeTab()) {
    return broadcasting(tab) ? stopBroadcast(tab) : startBroadcast(tab);
  }

  // Enter to more than eight receivers is confirmed once per broadcast session;
  // a paste that runs lines in `count` targets counts as one (FT59-01).
  // `true` means the input is held back for the answer (or was already held).
  // The answer sends to the receivers asked about that still take part then
  // (BG238-02, BG270-02).
  function guardBroadcastEnter(tab, src, sends, count, deliver) {
    return guardEnter(broadcastMeta.get(tab.id), sends.map(([t]) => t), {
      ask: () => confirmDialog('广播回车到很多终端？', `这次回车会同时发送到另外 ${count} 个终端。`, { ok: '继续广播', danger: true }),
      live: () => broadcasts.has(tab.id) && panes.has(src.key),
      now: () => src.broadcastTargets().targets,
      cancel: () => stopBroadcast(tab, { message: '已取消，广播已停止' }),
      send: (now) => deliver(sends, now),
    }, count);
  }

  // A paste confirmed in its source pane that named more than eight receivers
  // is that session's Enter confirmation too.
  function noteBroadcastConfirmed(tab, count) {
    const meta = tab && broadcasts.has(tab.id) && broadcastMeta.get(tab.id);
    if (meta && needsEnterConfirm(count)) meta.enterConfirmed = true;
  }

  return {
    broadcasts, broadcastMeta, broadcastWs, broadcastOut,
    paneBroadcastInfo, allTabInfos, broadcastPanesOf,
    broadcasting, broadcastCount, broadcastSummary,
    applyBroadcast, setBroadcastMember, broadcastMember,
    noteBusyEnter, reconcileBroadcast, pruneMissingBroadcasts,
    startBroadcast, stopBroadcast, toggleBroadcast,
    guardBroadcastEnter, noteBroadcastConfirmed,
  };
}
