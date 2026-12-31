import { reportControl } from './team-report-search.js';
import { scheduledChip } from './agent-wakes.js';
// Agents: summaries per workspace (pushed by the "agents" feed of the window
// socket, one subscription for every workspace (OR-014); 200 ms batches then
// refetch, v1.7), the v1.10 state model (agentstate.js:
// attention order, unread; local notifications are produced by the Mac shell,
// this page reports the visible runs and the two switches), 「重置状态」, and the
// on-demand session information (member results, session records,
// questions with option buttons, "跟随" → open preview).
import { SWITCH_CLI_LABEL } from './fork-model.js';
import { slashTable } from './slash-commands.js';
import { h, icon, bus, basename, cliLogo, cliLabel, soon, timeTag, morph, patchChildren } from './util.js';
import { whenText } from './time-text.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { usageMetrics, usagePercent, usageText, busyText, stuckText, isStuck, errorIdentity, memberResumeCard, fallbackText, cacheExpiryNote, nextCacheChange, nextColdSend, recacheNote, nextPatrolChange, stuckLabel, resumeRefusal, loopRecent, loopNudge, quotaNote, quotaResetAt as usageResetAt } from './usage.js';
import { api, apiFor, LiveSocket, writesPaused } from './api.js';
import { activeClient, activeHostID, clientFor, HostScopedMap, HostScopedSet, resourceKey, workspaceKey, HOST_UNKNOWN } from './host-client.js';
import { app, saveUiNow, saveSettings, hostFocused, stampHost } from './state.js';
import { focusedPane, focusTerminal, openTerminal, statusText, statusEl, paneOf, shortPath, visiblePane, targetTerminal, setAgentRename } from './terminals.js';
import { uiStatus, stateLabel, isUnread, nextExpiry, nextFreshExpiry, visibleRuns, autoResumeNote, modelChoices, modelIdOK, failLine, setAskingCounts, wakeupOf, wakeupText } from './agentstate.js';
import { agentDisplayStatus, agentDisplayText } from './sidebar-model.js';
import { laterChoices, laterText, isDeliveryUnknown, nativeLabel, UNKNOWN_DELIVERY_MESSAGE } from './delivery-model.js';
import { LINK_WAIT_MS, newAttemptID } from './link.js';
import { agentEventsFeed } from './agents-feed.js';
import { prepareAgentMembers } from './agent-members-model.js';
import { memberBreadcrumb } from './team-model.js';
import { confirmAgents } from './boot-snapshot.js';
import { catalogOf } from './hosts.js';
import { displayName } from './agent-name.js';
import { setBadge, publishVisibleAgents, publishNotifySettings, queryNotifySettings, agentNotice } from './bridge.js';
import { modal, toast, promptDialog, contextMenu, toastError, ctxMeter, paintCtxMeter } from './ui.js';
import { copyText } from './clipboard.js';
import { splitChanges, openAction, actionTag, ownerNote, commitTitle, shortSHA, reviewRefs, savedNote } from './changes-model.js';
import { envDiffLines } from './env-diff-model.js';
import { refPath } from './linkage.js';
import { attentionCounts } from './overview-model.js';
import { healCard } from './heal.js';
import { agentContext, agentCwd } from './contexts.js';
import { planChip } from './agentplan.js';
import { FOCUSABLE, captureFocusTarget, findFocusTarget } from './focus.js';
import { sameFileSection } from './overlap.js';
import { continueChip, continueBlock } from './agentcontinue.js';
import { register } from './commands.js';
import { planOf, currentStep } from './agentplan-model.js';
import { askChoices, askLabels } from './ask-model.js';
import { askRiskClass, effectRow } from './effects-model.js';
import { openPlan } from './agent-answer.js';
import { deferRender } from './press.js';
import { count } from './perf.js';
import { createNotifySettingsSync, createVisibleReporter } from './notify-bridge-model.js';
import { errorLine } from './error-model.js';
import { claimResume } from './resume-claim.js';
import { searchNote } from './websearch-model.js';
import { keepUnread } from './seen-all.js';
import { sendQuestionReply } from './agent-reply.js';
import { markAgentSeen, questionAnswered } from './agent-seen.js';
import { openWorkSummary } from './worksummary.js';
import { renderMarkdown } from './session-markdown.js';
import { plainMarkdownExcerpt } from './markdown-model.js';
import { openSessionExport } from './session-export.js';
import { saidParts, memberDuration, foldResult, TASK_LINES } from './agent-insight-model.js';
import { beginNavigation, navigationIntent } from './navigation.js';

let feed = null;              // agentEventsFeed: one subscription for every workspace
let feedHost = null;          // host that owns feed
let feedGeneration = 0;       // closes invalidate callbacks from older feeds
// D54: Agent notifications are produced by the Mac shell from its per-host
// snapshots. This page only reports which runs it is actually showing (a
// focused window with that run's terminal on screen) and the two switches.
// B-01: browser.js tells whether a tab is on screen in this window and opens
// the tab a browser ask-user waits in (main.js wires them).
let tabShown = () => false;
let showTab = async () => false;
export function setBrowserHooks({ shown, open }) { tabShown = shown; showTab = open; }
function visibleLists() {
  if (document.visibilityState !== 'visible' || !document.hasFocus()) return { runs: [], terminals: [] };
  const terminals = [];
  for (const t of app.terms.values()) if (t.id && visiblePane('terminal:' + t.id)) terminals.push(t.id);
  const cards = [...app.agents.values()];
  const ft = app.ui?.floatingTerminal;
  if (ft?.id && !ft.collapsed && (!ft.hostID || ft.hostID === activeHostID()) && visiblePane('terminal:' + ft.id)) {
    if (!terminals.includes(ft.id)) terminals.push(ft.id);
    if (ft.ws && ft.ws !== app.wsId) {
      const fPane = paneOf(ft.id, activeHostID());
      for (const c of app.agentsByWs.get(ft.ws) || []) {
        if ((c.terminal === ft.id || (fPane?.agent?.run && c.run === fPane.agent.run)) && !cards.some((x) => x.run === c.run)) {
          cards.push(c);
        }
      }
    }
  }
  return {
    runs: visibleRuns(cards, (terminal) => visiblePane('terminal:' + terminal), (tab) => tabShown(tab)),
    terminals: terminals.sort(),
  };
}
// `force` is used when the shell needs a fresh answer (restored window) or
// when focus/visibility changed; it reports at once (BH-NEXT-02).
const publishVisible = createVisibleReporter({ lists: visibleLists, send: publishVisibleAgents });
window.__loomPublishVisible = () => publishVisible(true);
// R2-4: the shell owns the persisted switches (notify-bridge-model.js).
const notifySettings = createNotifySettingsSync({
  query: queryNotifySettings,
  publish: publishNotifySettings,
  apply: (needsYou, done, asking, reply, needsYouSound, needsYouVolume, doneSound, doneVolume) => {
    app.settings.notifyNeedsYou = needsYou;
    app.settings.notifyDone = done;
    app.settings.notifyAsking = asking;
    app.settings.notifyReply = reply;
    // An older shell answers only the switches; it must not reset new choices.
    if (needsYouSound !== undefined) {
      app.settings.notifyNeedsYouSound = needsYouSound;
      app.settings.notifyNeedsYouVolume = needsYouVolume;
      app.settings.notifyDoneSound = doneSound;
      app.settings.notifyDoneVolume = doneVolume;
    }
    saveSettings();
  },
});
for (const event of ['focus', 'blur']) window.addEventListener(event, () => publishVisible(true));
// Session information is an on-demand dialog. It never becomes a leaf in
// the terminal layout, and it cannot outlive the workspace it describes.
let inspector = null;
function closeForeignInspector() {
  if (inspector && (!hostFocused(inspector.hostID) || inspector.ws !== app.wsId)) inspector.close(false);
}
document.addEventListener('visibilitychange', () => {
  if (document.hidden) {
    if (expiryTimer !== null) { clearTimeout(expiryTimer); expiryTimer = null; expiryPaused = true; }
  } else if (expiryPaused) {
    expiryPaused = false;
    scheduleExpiry();
    bus.emit('agents');
  }
  if (!document.hidden) inspector?.ensureOpen();
  startClock();
  publishVisible(true);
});
for (const event of ['agents', 'agents-changed', 'terminal-focus', 'terminal-will-focus', 'choose-focus',
                     'context', 'workspace', 'workspace-updated', 'terminals-changed',
                     'browser-shown', 'pane-zoom', 'floating-terminal']) {
  bus.on(event, (detail) => {
    if (event === 'agents' && detail?.wsID && detail.wsID !== app.wsId && detail.wsID !== app.ui?.floatingTerminal?.ws) return;
    if (event === 'agents' && !detail) updateBadge();
    if (event === 'workspace') closeForeignInspector();
    publishVisible();
  });
}
bus.on('host', () => { closeForeignInspector(); publishVisible(true); });
bus.on('host', () => updateBadge());
bus.on('agent-seen', ({ hostID, run } = {}) => {
  const targetHost = hostID || activeHostID();
  const cache = app.agentsByWs.bound(targetHost);
  for (const [wsId, list] of cache) {
    if (!run || list.some((a) => a.run === run)) invalidateAgentListing(targetHost, wsId);
  }
  if (hostFocused(targetHost)) updateBadge();
});
bus.on('seen-marked', ({ items } = {}) => {
  if (!Array.isArray(items) || !items.length) return;
  const touchedHosts = new Set();
  for (const { run, hostID, at } of items) {
    if (!run) continue;
    const targetHost = hostID || activeHostID();
    const cache = app.agentsByWs.bound(targetHost);
    for (const [wsId, list] of cache) {
      let hit = false;
      for (const c of list || []) {
        if (c?.run === run) {
          hit = true;
          if (c.state === 'done' && c.stateStartedAt === at) {
            c.unread = false;
            if (c.attention === 2) c.attention = 0;
          }
        }
      }
      if (hit) invalidateAgentListing(targetHost, wsId);
    }
    const agentMap = typeof app.agents?.bound === 'function'
      ? app.agents.bound(targetHost)
      : (hostFocused(targetHost) ? app.agents : null);
    const liveCard = agentMap?.get?.(run);
    if (liveCard && liveCard.state === 'done' && liveCard.stateStartedAt === at) {
      liveCard.unread = false;
      if (liveCard.attention === 2) liveCard.attention = 0;
    }
    touchedHosts.add(targetHost);
  }
  for (const targetHost of touchedHosts) {
    if (hostFocused(targetHost)) {
      updateBadge();
      scheduleExpiry();
    } else {
      bus.emit('agents-host', { hostID: targetHost });
    }
  }
});
bus.on('seen-undone', ({ hostIDs } = {}) => {
  const targets = Array.isArray(hostIDs) && hostIDs.length ? hostIDs : [activeHostID()];
  for (const h of targets) {
    const targetHost = h || activeHostID();
    const cache = app.agentsByWs.bound(targetHost);
    for (const [wsId, list] of cache) {
      keepUnread(list, targetHost);
      invalidateAgentListing(targetHost, wsId);
    }
    const agentMap = typeof app.agents?.bound === 'function'
      ? app.agents.bound(targetHost)
      : (hostFocused(targetHost) ? app.agents : null);
    if (agentMap) keepUnread([...agentMap.values()], targetHost);
    if (hostFocused(targetHost)) {
      updateBadge();
      scheduleExpiry();
    } else {
      bus.emit('agents-host', { hostID: targetHost });
    }
  }
});
// FT79-01: whether a turn ending with a question counts as 「等你回答」 here
// (sidebar order, overview, badge) follows the same sub-switch.
const applyAsking = (s) => {
  if ((s.notifyAsking !== false) === askingOn) return;
  askingOn = s.notifyAsking !== false;
  setAskingCounts(askingOn);
  updateBadge();
  bus.emit('agents');
};
let askingOn = true;
bus.on('settings', (s) => { notifySettings.changed(s); applyAsking(s); });
window.addEventListener('loom:native', (e) => {
  const d = e.detail;
  if (d?.type === 'notifySettings') notifySettings.reply(d.needsYou, d.done, d.asking, d.reply, d.needsYouSound, d.needsYouVolume, d.doneSound, d.doneVolume);
});
notifySettings.start(app.settings);
applyAsking(app.settings);
publishVisible(true);
let expiryTimer = null, expiryPaused = false;
const followSeen = new HostScopedMap(); // run -> Map(path -> stamp)
const followSynced = new HostScopedSet(); // runs whose follow state loomd already knows
const followLoading = new HostScopedSet(); // followed agents whose detail is in flight (event-driven, not polling)
let clock = null;             // ticks elapsed times only while a session pane is visible
const modelDrafts = new HostScopedMap(); // run -> model name typed on the 「模型不可用」 card
const autoLimitNotified = new HostScopedMap(); // run -> error whose automatic-resume stop was noticed

// One Agent event stream for every workspace keeps the sidebar's "needs you"
// live (agents-feed.js). Called whenever the workspace list changed.
function snapshotMatchesCard(hostID, m) {
  if (!m?.run || m.removed) return false;
  const list = app.agentsByWs.bound(hostID).get(m.ws);
  if (!Array.isArray(list)) return false;
  const card = list.find((c) => c?.run === m.run);
  if (!card) return false;
  const askID = (kind) => (card.ask?.kind === kind ? (card.ask.questionID || '') : '');
  return (m.state || '') === (card.state || '')
    && (m.title || '') === (card.title || '')
    && Boolean(m.unread) === Boolean(card.unread)
    && (m.attention || 0) === (card.attention || 0)
    && Boolean(m.stuck) === Boolean(card.stuck?.suspected)
    && Boolean(m.compacting) === Boolean(card.compacting)
    && (m.compactingAt || '') === (card.compactingAt || '')
    && (m.planTotal || 0) === (card.plan?.total || 0)
    && (m.planDone || 0) === (card.plan?.done || 0)
    && (m.browserAsk || '') === askID('browser')
    && (m.phoneWait || '') === askID('phone');
}

export function syncWorkspaces() {
  const hostID = activeHostID();
  const hostChanged = !!feed && feedHost !== hostID;
  if (hostChanged) {
    feedGeneration++;
    feed.close();
    feed = null;
    feedHost = null;
  }
  const ids = new Set(app.workspaces.map((w) => w.id));
  let removed = false;
  for (const [id] of app.agentsByWs) if (!ids.has(id)) {
    app.agentsByWs.delete(id);
    const key = workspaceKey(activeHostID(), id);
    pendingRuns.delete(key);
    invalidateAgentListing(activeHostID(), id);
    removed = true;
  }
  if (removed) { updateBadge(); scheduleExpiry(); bus.emit('agents'); }
  else if (hostChanged || !ids.size) updateBadge();
  if (!feed) {
    const generation = ++feedGeneration;
    const openReads = new Map();
    let openSeq = 0;
    feed = agentEventsFeed({ client: clientFor(hostID),
      workspaces: () => app.workspaces.map((w) => w.id),
      // Each read also re-reads the workspace's pending launches (FT72-02).
      read: (id) => {
        if (generation !== feedGeneration || hostID !== activeHostID()) return;
        openReads.set(id, Promise.resolve(refreshWs(id, undefined, hostID)).catch(() => false));
        bus.emit('launches-changed', { ws: id });
      },
      // Initial/reconnect multi-workspace reads use one unscoped GET /api/agents?members=summary.
      readAll: typeof refreshAllWorkspaces === 'function' ? (wsIds) => {
        if (generation !== feedGeneration || hostID !== activeHostID()) return;
        const p = Promise.resolve(refreshAllWorkspaces(wsIds, hostID)).catch(() => false);
        for (const id of wsIds) { openReads.set(id, p); bus.emit('launches-changed', { ws: id }); }
      } : undefined,
      // A (re)subscription may follow a loomd restart, which forgot 「跟随」:
      // send it again for every followed agent.
      onOpen: () => {
        if (generation !== feedGeneration || hostID !== activeHostID()) return;
        openSeq++;
        openReads.clear();
        followSynced.bound(hostID).clear();
      },
      // The Agent terminal rail needs the same revision signal without a second
      // subscription; re-emit it for the pane that owns that run. A rename of a
      // hand-started CLI has no run and is applied to its tab/sidebar.
      onEvent: (m) => {
        if (generation !== feedGeneration || !hostFocused(hostID)) return;
        if (m?.snapshot) {
          const seq = openSeq;
          const pendingRead = openReads.get(m.ws);
          const reconcile = (ok) => {
            if (generation !== feedGeneration || seq !== openSeq || !hostFocused(hostID)) return;
            if (!ok || !snapshotMatchesCard(hostID, m)) onEvent(m.ws, m, hostID);
          };
          if (pendingRead) pendingRead.then(reconcile);
          else reconcile(true);
        } else {
          onEvent(m.ws, m, hostID);
        }
        bus.emit('agent-event', m);
      },
      onRename: (m) => { if (generation === feedGeneration && hostFocused(hostID)) bus.emit('terminal-renamed', { ...m, hostID }); },
      onTerminalState: (m) => { if (generation === feedGeneration && hostFocused(hostID)) { bus.emit('terminal-state', { ...(m || {}), hostID }); bus.emit('terminals-changed'); } },
      onWakes: () => { if (generation === feedGeneration && hostFocused(hostID)) bus.emit('terminals-changed'); },
      onLaunch: (m) => { if (generation === feedGeneration && hostID === activeHostID()) bus.emit('launches-changed', { ws: m.ws }); }, // FT72-02 pending launches moved
    });
    feedHost = hostID;
  }
  feed.sync();
}
const pendingRuns = new Map(); // host + ws -> {hostID, wsID, runs}
const workspaceReads = new Map(); // host + ws -> one read loop and its pending runs
const summaryReads = new Set(); // in-flight host summaries and the workspaces they cover
// One validator per host/workspace listing. A 304 proves loomd's encoded
// listing is byte-identical to the cards the page already published, so the
// 200 ms event-burst rereads cost one small request and no list reprocessing.
// The validator lives and dies with the cache representation it validates:
// any path that drops the listing cache (workspace removal, host retirement,
// a background keep-awake prune) must drop the validator too, or the next
// read could send If-None-Match for a body the page no longer holds.
const agentsEtags = new Map(); // host + ws -> etag
const hostAgentsEtags = new Map(); // host -> unscoped summary etag
export function invalidateAgentListing(hostID, wsId) {
  agentsEtags.delete(workspaceKey(hostID, wsId));
  hostAgentsEtags.delete(hostID);
}
export function clearHostAgentListings(hostID) {
  // workspaceKey joins host and ws with the NUL separator, so the host's own
  // key prefix is workspaceKey(hostID, '') rather than a guessed string.
  const prefix = workspaceKey(hostID, '');
  for (const key of [...agentsEtags.keys()]) if (key.startsWith(prefix)) agentsEtags.delete(key);
  hostAgentsEtags.delete(hostID);
}
// The page left a host: close its Agent event sockets. Coming back re-reads the
// lists and opens them again (`syncWorkspaces`), so a visited host does not keep a
// socket per workspace while the user works somewhere else (M3).
export function retireHost(hostID) {
  clearHostAgentListings(hostID);
  if (feedHost !== hostID) return;
  feedGeneration++;
  feed?.close();
  feed = null;
  feedHost = null;
}
const closedAgentHosts = new Set();
export function closeHost(hostID) {
  closedAgentHosts.add(hostID);
  retireHost(hostID);
  const prefix = workspaceKey(hostID, '');
  for (const key of [...pendingRuns.keys()]) if (key.startsWith(prefix)) pendingRuns.delete(key);
  for (const [key, read] of workspaceReads) {
    if (!key.startsWith(prefix)) continue;
    workspaceReads.delete(key);
    read.controller.abort();
  }
  for (const read of summaryReads) {
    if (read.hostID !== hostID) continue;
    summaryReads.delete(read);
    read.controller.abort();
  }
  for (const m of [workspaceReads._seqs, workspaceReads._applied]) {
    if (!m) continue;
    for (const key of [...m.keys()]) if (key.startsWith(prefix)) m.delete(key);
  }
  app.agentsByWs?.bound?.(hostID)?.clear();
  app.agents?.bound?.(hostID)?.clear();
  for (const m of [followSeen, followSynced, followLoading, modelDrafts, autoLimitNotified]) m?.bound?.(hostID)?.clear();
}
if (typeof bus?.on === 'function') {
  bus.on('hosts', (views) => {
    if (!Array.isArray(views)) return;
    for (const v of views) if (v?.id) closedAgentHosts.delete(v.id);
  });
}
const flush = soon(() => {
  for (const [key, { hostID, wsID, runs }] of [...pendingRuns]) { pendingRuns.delete(key); refreshWs(wsID, runs, hostID); }
}, 200);
function onEvent(wsId, m, hostID = activeHostID()) {
  if (closedAgentHosts.has(hostID)) return;
  const key = workspaceKey(hostID, wsId);
  if (!pendingRuns.has(key)) pendingRuns.set(key, { hostID, wsID: wsId, runs: new Set() });
  pendingRuns.get(key).runs.add(m.run);
  flush();
}
// A background host's feed uses the same batched read path, but never the
// focused host's identity. keep-awake depends on this cache staying current.
export function queueAgentEvent(hostID, wsId, m) { onEvent(wsId, m, hostID); }
// `hostID` is the host the request goes to and the only cache it may write.
// A host that is no longer focused gets its own cache refreshed, nothing else:
// no focus-host maps, badges or notifications.
export async function refreshWs(wsId, runs, hostID = activeHostID()) {
  const key = workspaceKey(hostID, wsId);
  const seqs = workspaceReads._seqs ||= new Map();
  seqs.set(key, (seqs.get(key) || 0) + 1);
  const current = workspaceReads.get(key);
  if (current) {
    current.pending = true;
    if (!runs) current.runs = undefined;
    else if (current.runs) for (const run of runs) current.runs.add(run);
    return current.promise;
  }
  const read = { controller: new AbortController(), pending: false, runs: runs ? new Set(runs) : undefined };
  workspaceReads.set(key, read);
  read.promise = (async () => {
    try {
      let ok;
      do {
        const changed = read.runs;
        const seq = seqs.get(key) || 0;
        read.runs = new Set();
        read.pending = false;
        ok = await readWorkspaceAgents(wsId, changed, hostID, seq, read);
        // An event received during this GET needs a read started after it.
        // Reusing the HTTP layer's in-flight promise would publish its old
        // snapshot twice and lose the final state until another event.
      } while (read.pending && !read.controller.signal.aborted && hasAgentWorkspace(hostID, wsId));
      return ok;
    } finally { if (workspaceReads.get(key) === read) workspaceReads.delete(key); }
  })();
  return read.promise;
}
function hasAgentWorkspace(hostID, wsId) {
  if (typeof closedAgentHosts !== 'undefined' && closedAgentHosts.has(hostID)) return false;
  const workspaces = hostFocused(hostID) ? app.workspaces : catalogOf(hostID)?.workspaces;
  return !workspaces || workspaces.some((w) => w.id === wsId);
}
async function readWorkspaceAgents(wsId, runs, hostID, seq = 0, read = null) {
  const key = workspaceKey(hostID, wsId);
  const cache = app.agentsByWs.bound(hostID);
  const appliedMap = typeof workspaceReads !== 'undefined' ? (workspaceReads._applied ||= new Map()) : null;
  // Only validate against a representation the page actually holds. With no
  // local cache there is nothing to preserve, so send no If-None-Match and
  // force a full 200 (an empty listing is itself a valid cached representation).
  const etag = cache.has(wsId) ? agentsEtags.get(key) || '' : '';
  let res;
  try { res = await apiFor(hostID).agents(wsId, { conditional: { etag }, signal: read?.controller.signal }); } catch { return false; }
  // Workspace deletion wins over both the reply and a queued reread.
  if (read?.controller.signal.aborted || !hasAgentWorkspace(hostID, wsId)) return false;
  if (appliedMap && seq && (appliedMap.get(key) || 0) > seq) return cache.has(wsId);
  if (res?.notModified) {
    // Defense in depth: a 304 with no local representation cannot preserve
    // anything. Drop the validator so the next pass re-reads a full 200.
    if (!cache.has(wsId)) { agentsEtags.delete(key); return false; }
    if ((etag && agentsEtags.get(key) !== etag) || (etag && res.etag === '')) {
      agentsEtags.delete(key);
      if (read) {
        read.pending = true;
        if (!runs) read.runs = undefined;
        else if (read.runs) for (const r of runs) read.runs.add(r);
      }
      return false;
    }
    if (appliedMap && seq) appliedMap.set(key, Math.max(appliedMap.get(key) || 0, seq));
    if (hostFocused(hostID)) {
      if (wsId === app.wsId) {
        // The summary listing is unchanged, but members=summary carries no detail
        // revision/process/result, so a worker's full record can keep growing
        // while its summary stays equal. Drive the detail consumers from the
        // cached cards, but skip list reprocessing and the agents broadcast.
        confirmAgents(wsId);
        inspector?.onAgents(runs, { summaryChanged: false });
        for (const a of cache.get(wsId)) {
          if (app.ui.follow?.[a.run] && (!runs || runs.has(a.run))) loadFollowDetail(a.run);
        }
      }
      updateBadge();
    }
    return true;
  }
  if (appliedMap && seq) appliedMap.set(key, Math.max(appliedMap.get(key) || 0, seq));
  applyWorkspaceAgents(wsId, res.data, res.etag || '', runs, hostID);
  return true;
}
function applyWorkspaceAgents(wsId, rawList, etag, runs, hostID, { batch = false } = {}) {
  const key = workspaceKey(hostID, wsId);
  const cache = app.agentsByWs.bound(hostID);
  const list = stampHost(keepUnread(Array.isArray(rawList) ? rawList : [], hostID), hostID);
  if (etag) agentsEtags.set(key, etag); else agentsEtags.delete(key);
  if (!batch && typeof hostAgentsEtags !== 'undefined') hostAgentsEtags.delete(hostID);
  const before = cache.get(wsId) || [];
  prepareAgentMembers(list, before);
  if (!hostFocused(hostID)) {
    // A background feed writes only its own host cache.
    cache.set(wsId, list);
    if (!batch) bus.emit('agents-host', { hostID, wsID: wsId });
    return;
  }
  cache.set(wsId, list);
  if (before.length) {
    const notified = autoLimitNotified.bound(hostID);
    if (notified.size) {
      const nextRuns = new Set(list.map((x) => x.run));
      for (const a of before) if (!nextRuns.has(a.run)) notified.delete(a.run);
    }
  }
  for (const a of list) noteAutoResume(a);
  if (wsId === app.wsId) {
    app.agents = new HostScopedMap(undefined, list.map((a) => [a.run, a]));
    confirmAgents(wsId);
    // Open session panes consume every model update; hidden headers/content
    // wait for visibility, and each pane owns its own run/view data.
    inspector?.onAgents(runs);
    // “跟随” still needs details without an open pane; only followed agents,
    // and only when an event or reconnect asks for them.
    for (const a of list) if (app.ui.follow?.[a.run] && (!runs || runs.has(a.run))) loadFollowDetail(a.run);
  }
  if (!batch) {
    updateBadge();
    scheduleExpiry();
    bus.emit('agents', { wsID: wsId, hostID });
  }
}
async function refreshAllWorkspaces(wsIds, hostID, runsByWs = null) {
  const list = [...new Set((wsIds || []).filter(Boolean))];
  if (!list.length) return false;
  const hostApi = apiFor(hostID);
  if (typeof hostApi?.agents !== 'function') {
    for (const id of list) if (typeof refreshWs === 'function') refreshWs(id, runsByWs?.get(id), hostID);
    return false;
  }
  const cache = app.agentsByWs.bound(hostID);
  const prevEtag = list.every(id => cache.has(id)) ? (hostAgentsEtags.get(hostID) || '') : '';
  const seqs = workspaceReads._seqs ||= new Map();
  // A repeated catalog notification can join only a read which started
  // after the last event for every requested workspace. Reusing its body
  // with a newer sequence would overwrite a more recent scoped reply.
  for (const read of summaryReads) {
    if (read.hostID === hostID && read.etag === prevEtag && read.runsByWs === runsByWs
      && list.every(id => read.started.has(id) && read.started.get(id) === seqs.get(workspaceKey(hostID, id)))) {
      return read.promise;
    }
  }
  const started = new Map();
  for (const wsId of list) {
    const key = workspaceKey(hostID, wsId);
    const n = (seqs.get(key) || 0) + 1;
    seqs.set(key, n);
    started.set(wsId, n);
  }
  const read = { hostID, etag: prevEtag, runsByWs, started, controller: new AbortController() };
  summaryReads.add(read);
  read.promise = readHostAgents(read, hostApi, cache, seqs);
  return read.promise;
}
async function readHostAgents(read, hostApi, cache, seqs) {
  const { hostID, etag: prevEtag, runsByWs, started, controller } = read;
  const appliedMap = workspaceReads._applied ||= new Map();
  let res;
  try {
    res = await hostApi.agents(undefined, { conditional: { etag: prevEtag }, signal: controller.signal });
  } catch { return false; }
  finally { summaryReads.delete(read); }
  if (controller.signal.aborted) return false;
  // A superseded response cannot clear the new ETag or trigger a recovery
  // read, even if the old validator is no longer present.
  const remaining = [...started.keys()].filter(id => hasAgentWorkspace(hostID, id)
    && seqs.get(workspaceKey(hostID, id)) === started.get(id));
  if (!remaining.length) return false;
  if (res?.notModified) {
    if (!prevEtag || !remaining.every((wsId) => cache.has(wsId)) || hostAgentsEtags.get(hostID) !== prevEtag || res.etag === '') {
      hostAgentsEtags.delete(hostID);
      return prevEtag ? refreshAllWorkspaces(remaining, hostID, runsByWs) : false;
    }
    let confirmedActive = false;
    for (const wsId of remaining) {
      const key = workspaceKey(hostID, wsId);
      appliedMap.set(key, started.get(wsId));
      if (wsId === app.wsId) confirmedActive = true;
    }
    if (hostFocused(hostID)) {
      if (confirmedActive) {
        confirmAgents(app.wsId);
        if (!runsByWs || runsByWs.has(app.wsId)) {
          const activeRuns = runsByWs ? runsByWs.get(app.wsId) : undefined;
          inspector?.onAgents(activeRuns, { summaryChanged: false });
          const currentCards = cache.get(app.wsId) || [];
          for (const a of currentCards) if (app.ui.follow?.[a.run] && (!activeRuns || activeRuns.has(a.run))) loadFollowDetail(a.run);
        }
      }
      updateBadge();
      scheduleExpiry();
    }
    return true;
  }
  const nextEtag = res && typeof res === 'object' && typeof res.etag === 'string' ? res.etag : '';
  const raw = res && typeof res === 'object' && ('notModified' in res || 'data' in res) ? res.data : res;
  if (!Array.isArray(raw)) return false;
  const byWs = new Map();
  for (const card of raw) {
    const ws = card?.ws;
    if (typeof ws !== 'string' || !ws) continue;
    let bucket = byWs.get(ws);
    if (!bucket) { bucket = []; byWs.set(ws, bucket); }
    bucket.push(card);
  }
  for (const wsId of remaining) {
    appliedMap.set(workspaceKey(hostID, wsId), started.get(wsId));
    applyWorkspaceAgents(wsId, byWs.get(wsId) || [], '', runsByWs?.get(wsId), hostID, { batch: true });
  }
  const coversAll = remaining.length === started.size
    && [...byWs.keys()].every(ws => started.has(ws))
    && [...cache.keys()].every(ws => started.has(ws));
  if (coversAll && nextEtag) hostAgentsEtags.set(hostID, nextEtag);
  else hostAgentsEtags.delete(hostID);
  if (hostFocused(hostID)) {
    updateBadge();
    scheduleExpiry();
    bus.emit('agents', { hostID });
  } else {
    bus.emit('agents-host', { hostID });
  }
  return true;
}
async function loadFollowDetail(run) {
  if (followLoading.has(run)) return;
  const hostID = activeHostID();
  const loading = followLoading.bound(hostID);
  loading.add(run);
  try { const d = await apiFor(hostID).agent(run); if (hostFocused(hostID)) follow(run, d); }
  catch { /* gone */ }
  finally { loading.delete(run); }
}
export function syncBackgroundHostAgents(hostID) {
  if (!hostID || hostFocused(hostID) || closedAgentHosts.has(hostID)) return false;
  const cat = catalogOf(hostID);
  if (!cat?.workspaces?.length) return false;
  const wsIds = cat.workspaces.map((w) => w.id).filter(Boolean);
  if (!wsIds.length) return false;
  return refreshAllWorkspaces(wsIds, hostID);
}
// attention changes by time alone (done-unseen after 30 min, fresh contexts
// after 60 s), and so do the pane-head cache hint (each minute, FT7-01), the
// composer's idle-hour cold line (FT44-03) and the 巡视 time (each minute,
// FT173-01): one timer for the next such moment, no polling
function scheduleExpiry() {
  clearTimeout(expiryTimer);
  expiryTimer = null;
  if (document.hidden) { expiryPaused = true; return; }
  expiryPaused = false;
  const now = Date.now();
  const cards = [...app.agentsByWs.values()].flat();
  const ts = [nextExpiry(cards, now), nextFreshExpiry(now), nextCacheChange(cards, now), nextColdSend(cards, now), nextPatrolChange(cards, now)].filter((t) => t !== null);
  if (ts.length) expiryTimer = setTimeout(() => { scheduleExpiry(); bus.emit('agents'); }, Math.min(...ts) - now + 50);
}
export const rescheduleAttention = scheduleExpiry;
async function resetState(arg) {
  const { run, hostID = activeHostID(), wsID = app.wsId } = typeof arg === 'string'
    ? { run: arg, hostID: activeHostID(), wsID: app.wsId }
    : (arg || {});
  if (!run) return;
  try {
    await apiFor(hostID).agentReset(run);
    toast('已重置 Agent 状态');
    if (wsID) await refreshWs(wsID, new Set([run]), hostID);
    if (!hostFocused(hostID)) return;
    if (inspector?.run === run) inspector.load();
  } catch (e) { toastError('重置状态失败：', e); }
}
function updateBadge() {
  // The card state (not the raw status) decides, same as the overview.
  let waiting = 0, error = 0;
  for (const list of app.agentsByWs.values()) {
    const c = attentionCounts(list);
    waiting += c.waiting;
    error += c.error;
  }
  setBadge(waiting, error);
}
export function syncWorkspaceAgents(wsId = app.wsId) {
  const list = wsId ? app.agentsByWs.get(wsId) || [] : [];
  app.agents = new HostScopedMap(undefined, list.map((a) => [a.run, a]));
}
export function showWorkspace() {
  syncWorkspaceAgents(app.wsId);
  if (app.wsId) refreshWs(app.wsId);
}
// The cwd an agent's paths and operations follow: its CwdChanged value while
// it is inside this workspace, else the terminal's own cwd.
export const effectiveCwd = (a) => {
  const p = paneOf(a?.terminal);
  return agentCwd(app.ws, a?.cwd, p?.info?.cwdNow || p?.info?.cwd || null);
};
export const contextOfRun = (run) => {
  const a = app.agents.get(run);
  return a ? agentContext(app.ws, a?.cwd, paneOf(a.terminal)?.ctx || null) : null;
};
// context key -> [agent summary] for the current workspace
export function agentsByContext() {
  const m = new Map();
  for (const a of app.agents.values()) {
    const ctx = contextOfRun(a.run);
    if (!ctx) continue;
    if (!m.has(ctx)) m.set(ctx, []);
    m.get(ctx).push(a);
  }
  return m;
}
export function summary() {
  const list = [...app.agents.values()];
  return { running: list.filter((a) => a.state === 'working').length, waiting: list.filter((a) => a.state === 'waiting').length, error: list.filter((a) => a.state === 'error').length, total: list.length };
}
export const waitingByWs = (wsId) => (app.agentsByWs.get(wsId) || []).filter((a) => a.state === 'waiting').length;

// ---------- follow ----------
// loomd needs the switch too: it decides whether an openDiff preview opens
// (v1.22). Restored localStorage state is re-sent once per run.
function syncFollow(run, hostID = activeHostID()) {
  const synced = followSynced.bound(hostID);
  if (!app.ui.follow?.[run] || synced.has(run)) return;
  synced.add(run);
  apiFor(hostID).setFollow(run, true).catch(() => synced.delete(run));
}
function follow(run, d, hostID = activeHostID()) {
  const seenMap = followSeen.bound(hostID);
  const seen = seenMap.get(run) || new Map();
  const first = !seenMap.has(run);
  seenMap.set(run, seen);
  syncFollow(run, hostID);
  const fresh = [];
  for (const c of d.changes || []) {
    const at = c.at || `${c.added}/${c.removed}`;
    if (seen.get(c.path) !== at) { if (!first) fresh.push(c); seen.set(c.path, at); }
  }
  if (hostFocused(hostID) && app.ui.follow?.[run] && fresh.length) bus.emit('code-open', { ctx: contextOfRun(run), path: fresh[0].path, preview: true });
}
function setFollow(run, on, detail, hostID = activeHostID()) {
  app.ui.follow = { ...(app.ui.follow || {}), [run]: on };
  saveUiNow();
  const synced = followSynced.bound(hostID);
  if (on) synced.add(run); else synced.delete(run);
  apiFor(hostID).setFollow(run, on).catch(() => {});
  renderSessionPanes(run);
  if (on && hostFocused(hostID)) { const c = detail?.changes?.[0]; if (c) bus.emit('code-open', { ctx: contextOfRun(run), path: c.path, preview: true }); }
}

// ---------- v1.22 续跑 ----------
// A failed run may be continued with one prompt (the resume sentence). The
// client never writes the PTY itself; it claims through loomd
// (resume-claim.js), which is the single decider/writer and dedups by run +
// error identity across clients; the automatic claim is loomd's own (FT154-01).
async function resume(a, focus = true) {
  const r = await claimResume(a);
  if ((r.sent || r.reason === 'duplicate') && focus) {
    if (typeof inspector !== 'undefined' && inspector?.run === a.run) inspector.close(false);
    focusTerminal(a.terminal);
  }
  if (r.sent) return true;
  toast(resumeRefusal(r), r.reason === 'failed' ? 'err' : 'warn');
  return false;
}
// 续跑 needs the agent's process: an exited run has nobody to read 「继续」.
const terminalAlive = (termId) => paneOf(termId)?.info?.alive !== false;
// FT21-02: 「换 CLI 接着做…」 opens fork.js's dialog on the handoff summary.
// main.js registers the same scoped navigation as native notifications.
let switchCli = null;
export const setSwitchCli = (fn) => { switchCli = fn; };
const switchAction = (a) => {
  if (!switchCli) return undefined;
  // A toast (including its recent-prompts copy) can outlive this workspace
  // and this card. Keep its source identity as values, not a current run lookup.
  const target = { hostID: a.hostID || activeHostID(), ws: a.ws, run: a.run, terminal: a.terminal, action: 'fork' };
  return { label: SWITCH_CLI_LABEL, run: () => switchCli(target) };
};
// noteAutoResume: loomd's own 「出错后自动续跑」 stopped at the consecutive
// limit (FT154-01). The shell posts its notification under its fixed id,
// visible rule and 「需要你时通知」 switch (D57/N-6), once per error.
function noteAutoResume(a) {
  const n = autoResumeNote(a);
  if (!n?.stopped || autoLimitNotified.get(a.run) === n.key) return;
  autoLimitNotified.set(a.run, n.key);
  toast(n.text, 'warn', { action: switchAction(a) }); // FT21-02
  agentNotice('autoResumeStopped', a.run, n.key, a.hostID || activeHostID());
}

// ---------- live elapsed time ----------
function startClock() {
  if (!inspector?.detailVisible()) {
    clearInterval(clock);
    clock = null;
  } else if (clock === null) {
    clock = setInterval(() => {
      if (!inspector?.detailVisible()) { startClock(); return; }
      const now = Date.now();
      for (const el of inspector.body.querySelectorAll('[data-since]')) el._tick?.(now);
    }, 1000);
  }
}
// FT97-01 (D78): what a working agent said last this turn, one gray line
// under its activity; the age ticks with the pane's clock. The compact text
// is itself a button: any reply can overflow a narrow pane. Opening it reuses
// foldText's selectable full text and explicit collapse/copy interaction.
export function saidNode(said, working, p, owner = 'team') {
  const replies = p.saidOpen ||= new Map();
  const parts = saidParts(said, working);
  if (!parts) { replies.delete(owner); return null; }
  const key = JSON.stringify([activeHostID(), app.wsId, p.run, said.at || '', parts.text]);
  const open = replies.get(owner) === key;
  if (!open) replies.delete(owner);
  const ago = liveStatus(h('span.dr-said-ago', parts.ago), said.at, (t) => saidParts(said, true, t).ago);
  const toggleAttrs = {
    type: 'button', 'aria-expanded': String(open), 'aria-label': open ? '收起回复' : '展开回复全文', 'data-key': `said:${owner}:toggle`,
    onclick: () => { if (open) replies.delete(owner); else replies.set(owner, key); p.render(); },
  };
  const hasPrefix = parts.text.startsWith('说：');
  const rawText = hasPrefix ? parts.text.slice(2) : parts.text;
  let text;
  if (open) {
    const mdNodes = typeof renderMarkdown === 'function' ? renderMarkdown(rawText) : null;
    if (Array.isArray(mdNodes) && mdNodes.length) {
      if (hasPrefix) {
        const prefix = h('span.dr-said-prefix', '说：');
        if (mdNodes[0]?.tagName === 'P') {
          if (typeof mdNodes[0].prepend === 'function') mdNodes[0].prepend(prefix);
          else if (typeof mdNodes[0].insertBefore === 'function') mdNodes[0].insertBefore(prefix, mdNodes[0].firstChild || mdNodes[0].childNodes?.[0] || null);
        } else {
          mdNodes.unshift(prefix);
        }
      }
      text = h('div.dr-said-text.is-open.sv-text', { tabindex: '0', 'aria-label': 'Agent 回复全文', 'data-key': `said:${owner}:full` }, ...mdNodes);
    } else {
      text = h('span.dr-said-text.is-open', { tabindex: '0', 'aria-label': 'Agent 回复全文', 'data-key': `said:${owner}:full` }, parts.text);
    }
  } else {
    const excerpt = typeof plainMarkdownExcerpt === 'function' ? plainMarkdownExcerpt(rawText, 200) : '';
    const collapsedLabel = excerpt ? (hasPrefix ? `说：${excerpt}` : excerpt) : parts.text;
    text = h('button.dr-said-text.dr-said-toggle', toggleAttrs, collapsedLabel);
  }
  const toggle = open ? h('button.btn.sm.dr-said-toggle', toggleAttrs, '收起') : null;
  const copy = open ? h('button.btn.sm.dr-said-copy', { type: 'button', 'aria-label': '复制回复全文', 'data-key': `said:${owner}:copy`, onclick: () => copyText(parts.text, '已复制') }, icon('copy'), '复制') : null;
  return h('div.dr-said', { title: open ? null : parts.text }, text, toggle, copy, ago);
}
// FT70-01: how long a member runs (ticking) or ran; over three times its
// completed siblings' median, the warning color.
function durationNode(m, siblings) {
  const d = memberDuration(m, siblings);
  if (!d) return null;
  const node = h('span.sub.member-dur' + (d.warn ? '.warn' : ''), { title: d.warn ? '比同一主 Agent 下已完成成员的中位用时长 3 倍以上' : '' }, d.text);
  return d.since ? liveStatus(node, d.since, (t) => memberDuration(m, null, t)?.text || d.text) : node;
}
// foldText: a long plain text (a task's description) folded to TASK_LINES,
// with 「展开全部」 and 「复制」; the open state stays with the pane (FT70-02).
export function foldText(p, key, text, { label = '', limit = TASK_LINES } = {}) {
  p.foldOpen ||= new Set();
  const open = p.foldOpen.has(key);
  const fold = foldResult(text, open, limit);
  const more = foldResult(text, false, limit).hidden;
  const copy = () => copyText(text, '已复制');
  const mdNodes = typeof renderMarkdown === 'function' ? renderMarkdown(fold.text) : null;
  const contentNode = Array.isArray(mdNodes)
    ? h('div.dr-result-text.sv-text', { tabindex: '0', 'aria-label': label }, ...mdNodes)
    : h('pre.dr-result-text', { tabindex: '0', 'aria-label': label }, fold.text);
  return h('div.dr-fold', contentNode,
    h('div.dr-fold-acts',
      more ? h('button.btn.sm', { type: 'button', 'aria-expanded': String(open), onclick: () => { if (open) p.foldOpen.delete(key); else p.foldOpen.add(key); p.render(); } }, open ? '收起' : `展开全部（另 ${more} 行）`) : null,
      h('button.btn.sm', { type: 'button', onclick: copy }, icon('copy'), '复制')));
}
// liveStatus makes a status line update its elapsed text every second.
function liveStatus(node, since, textAt) {
  if (!since) return node;
  node.dataset.since = since;
  node._tick = function (now) { const text = textAt(now); if (this.textContent !== text) this.textContent = text; };
  return node;
}

// Session actions and member summaries share the same scoped detail read.
export const drawerExtras = [];
export const endedExtras = []; // (pane) → node: the session pane of a run no longer in the list
export const drawerSections = [];
// (card) → runs: other runs a pane section shows (fork source and forks). An
// event of one of them rebuilds the pane; any other run's event does not (FT61-02).
export const drawerRelated = [];
const relatedRuns = (a) => new Set(a ? drawerRelated.flatMap((fn) => [...(fn(a) || [])]).filter(Boolean) : []);
export const memberExtras = [];
// Notices under the session's state line, (a, d) → node: the run's own
// status hook failing (FT68-01).
export const sessionNotices = [];
// A member's handed-back result, (rec, a, pane) → node (FT70-03, D77).
export const memberResults = [];
// Team header extras (v1.33): feature modules add compact pills next to the
// 「团队」 title, e.g. the requirement ledger's 待办 N. No permanent panel.
export const teamHeaderExtras = [];
// Member grouping (v1.36): memberOrder fns (records, pane) reorder the team's
// member records (keeping the leader first), and may fold records away — a
// record they return with history:true is an expanded older round and is not
// counted as a member; memberGroups fns return {key, label, header} for
// a member that belongs to a group, so consecutive members of one group render
// under one header (e.g. the members of a same-task race).
export const memberOrder = [];
export const memberGroups = [];

const isLeader = (a, d) => a?.leader === true || d?.leader === true;
const sessionName = (p) => p.agent ? displayName(p.run) : p.detail?.title || p.run;

function renderSessionPanes(run) {
  if (inspector?.run !== run) return;
  inspector.agent = app.agents.get(run) || null;
  inspector.updateHeader();
  inspector.render();
}

export function patchSessionDetail(run, patch, hostID = null) {
  if (inspector?.run !== run || !inspector.detail || (hostID && inspector.hostID && inspector.hostID !== hostID)) return;
  inspector.detailConditional = null;
  inspector.detailPatchSeq++;
  Object.assign(inspector.detail, patch);
  inspector.render();
}

export function openDrawer(run, { member = null, intent = beginNavigation(), valid = () => true } = {}) {
  if (!run || !intent() || !valid()) return false;
  const card = app.agents.get(run);
  if (card && (isUnread(card) || (card.unread === true && card.state !== 'working'))) {
    markAgentSeen(card, card.hostID || activeHostID());
  }
  closeForeignInspector();
  if (inspector?.run === run) {
    if (member != null) inspector.openMember(member);
    else if (inspector.selected !== null) inspector.back();
    return true;
  }
  inspector?.close(false);
  const p = inspector = new SessionInfo(run, card, member);
  modal({
    title: sessionName(p), body: p.body, center: true, navigationIntent: intent,
    init: ctl => {
      ctl.box.classList.add('session-info');
      p.dialog = ctl;
      p.load();
    },
    onDispose: () => {
      if (inspector === p) inspector = null;
      p.dispose();
    },
  });
  return true;
}

bus.on('agent-session-view', ({ run, hostID, ws, ctx, view, member, intent } = {}) => {
  if (!run) return;
  const openHere = (navIntent) => {
    if (!openDrawer(run, { member, ...(navIntent ? { intent: navIntent } : {}) })) return;
    const selector = { error: '.dr-fail, .heal', ask: '.ask' }[view];
    if (selector) inspector.reveal(selector);
  };
  if ((hostID && hostID !== activeHostID()) || (ws && ws !== app.wsId)) {
    if (!ws) return;
    bus.emit('open-in-workspace', {
      hostID: hostID || activeHostID(), ws, ctx: ctx || null,
      then: () => { if ((!hostID || hostID === activeHostID()) && ws === app.wsId) openHere(); },
    });
    return;
  }
  openHere(intent);
});

export function closeDrawer(restoreFocus = true) {
  if (!inspector) return false;
  inspector.close(restoreFocus);
  return true;
}

// A clicked artifact can open a file tab or a native preview. Only leave
// session info for the actual workspace navigation.
bus.on('file-selected', () => closeDrawer(false));
bus.on('code-diff', () => closeDrawer(false));

export function toggleDrawer() {
  if (closeDrawer()) return true;
  const fp = focusedPane();
  if (fp?.agent?.run && ((fp.hostID && fp.hostID !== activeHostID()) || (fp.ws && fp.ws !== app.wsId))) {
    bus.emit('agent-session-view', { run: fp.agent.run, hostID: fp.hostID, ws: fp.ws, ctx: fp.ctx });
    return true;
  }
  const ctx = app.ui.ctx;
  const list = [...app.agents.values()];
  const run = fp?.agent?.run || list.find(a => contextOfRun(a.run) === ctx && a.state === 'waiting')?.run
    || list.find(a => contextOfRun(a.run) === ctx)?.run || list.find(a => a.state === 'waiting')?.run || list[0]?.run;
  if (!run) { toast('当前工作区还没有 Agent', 'warn'); return true; }
  return openDrawer(run);
}

// GET /api/agents/{run} (internal/server/agent_view.go teamView): the lead
// fields are top-level and `members` contains only its actual sub-agents.
function leadRecord(d, a) {
  if (!d || d.id === undefined || d.id === null) return null;
  return {
    id: d.id,
    name: d.title || (isLeader(a, d) ? '主 Agent' : (a?.title || (a?.profile ? cliLabel(a.profile) : 'Agent'))),
    depth: 0, status: d.status, now: d.now,
    cli: d.cli || a?.profile, usage: d.usage, changes: d.changes, ask: d.ask, plan: d.plan,
  };
}
function memberRecords(d, a) {
  const lead = leadRecord(d, a);
  const list = lead ? [lead] : [];
  const seen = new Set(list.map((m) => String(m.id)));
  for (const m of d?.members || []) {
    const id = String(m.id);
    if (seen.has(id)) continue;
    seen.add(id);
    list.push(m);
  }
  return list;
}
const changeCount = (m) => Array.isArray(m?.changes) ? m.changes.length : (typeof m?.changes === 'number' ? m.changes : 0);

const agentRenames = new Map(); // host + workspace + run -> latest in-flight PUT
function agentRenameTarget(a) {
  return { hostID: a.hostID || activeHostID(), wsID: a.ws || app.wsId, run: a.run, before: a.title };
}
async function renameAgentTitle(target, title, { native = false, pane } = {}) {
  const { hostID, wsID, run, before } = target;
  const key = `${workspaceKey(hostID, wsID)}\0${run}`;
  const request = apiFor(hostID).renameAgent(run, title, native);
  agentRenames.set(key, request);
  try {
    const r = await request;
    if (agentRenames.get(key) !== request) return;
    // refreshWs can replace the card during the dialog or PUT. Only merge into
    // the original host/workspace's current card; removed runs stay removed.
    const current = (app.agentsByWs.bound(hostID).get(wsID) || []).find((x) => x.run === run);
    if (!current) return;
    const next = r?.title ?? title;
    const foreground = hostFocused(hostID) && app.wsId === wsID;
    const repaint = foreground && pane && !pane.disposed && pane.run === run;
    if (current.title !== before && current.title !== next) {
      // Another surface or the shared feed published a newer manual title.
      if (repaint) { pane.agent = current; pane.updateHeader(); }
      return;
    }
    current.title = next;
    if (repaint) { pane.agent = current; pane.updateHeader(); }
    if (foreground) bus.emit('agents-changed');
    else bus.emit('agents-host', { hostID, wsID });
    return r;
  } finally {
    if (agentRenames.get(key) === request) agentRenames.delete(key);
  }
}

class SessionInfo {
  constructor(run, agent, member) {
    this.run = run;
    this.agent = agent;
    this.hostID = activeHostID();
    this.ws = app.wsId;
    this.ctx = contextOfRun(run);
    this.selected = member;
    this.detailPatchSeq = 0;
    this.seq = this.memberSeq = 0;
    this.body = h('div.agent-session-body', { tabindex: '-1', role: 'region', 'aria-label': '会话信息', dataset: { run } });
  }
  close(restoreFocus = true) {
    this.dialog?.close(null, { restoreFocus });
  }
  reveal(selector) {
    const target = this.body.querySelector(selector);
    this.revealAfterLoad = !target && this.loading ? selector : null;
    target?.scrollIntoView({ block: 'nearest' });
  }
  toTerminal(a) {
    this.close(false);
    return openTerminal(a.terminal, { hostID: a.hostID, ws: a.ws });
  }
  detailVisible() { return !this.disposed && !document.hidden && this.body.isConnected; }
  ensureOpen() {
    if (!this.detailVisible()) return;
    this.updateHeader();
    if (this.needsRefresh || this.needsRender) this.ledgerView?.update();
    if (this.needsRefresh || !this.detail && !this.loading) this.load();
    else if (this.needsRender) this.render();
  }
  onAgents(runs, { summaryChanged = true } = {}) {
    if (this.disposed) return;
    const nextAgent = app.agents.get(this.run) || null;
    const changed = summaryChanged || this.agent !== nextAgent;
    const relevant = !runs || runs.has(this.run);
    if (!changed && !relevant) return;
    const visible = this.detailVisible();
    let related = false;
    if (changed) {
      this.agent = nextAgent;
      this.updateHeader();
      let currentRelated = null;
      related = !relevant && [...runs].some((r) => this.related?.has(r) || (currentRelated ||= relatedRuns(this.agent)).has(r));
      if (relevant && !document.hidden) this.ledgerView?.update();
    }
    if (relevant && isLeader(this.agent, this.detail) && this.member?.loading) this.memberNeedsRefresh = true;
    if (visible) {
      // FT61-02: another run's event changes nothing in this body; the header
      // above is all it can touch. A rebuild here dropped the keyboard and
      // re-announced the question every few seconds.
      if (relevant) {
        if (changed && isLeader(this.agent, this.detail)) this.renderSummary();
        if (this.loading) {
          this.needsRefresh = true; // re-read Lead once its current request ends
          if (isLeader(this.agent, this.detail) && this.selected !== null && !this.member?.loading) this.scheduleReload();
        } else this.scheduleReload();
      } else if (related) this.renderSummary();
    } else if (changed && !this.agent && !this.detail) {
      this.render();
    } else if (relevant) {
      this.needsRefresh = true;
    } else if (related) {
      this.needsRender = true;
    }
  }
  scheduleReload() {
    clearTimeout(this.reloadTimer);
    if (!this.detailVisible()) { this.needsRefresh = true; return; }
    this.reloadTimer = setTimeout(() => {
      this.reloadTimer = null;
      if (this.disposed) return;
      if (this.detailVisible()) {
        const scope = `${workspaceKey(activeHostID(), app.wsId)}\0${this.run}`;
        // A slow Lead must not hold up an already loaded member. Scope
        // changes still go through load() to reset the whole pane together.
        if (this.loading && isLeader(this.agent, this.detail) && this.selected !== null && this.detailScope === scope) this.loadMember(this.selected);
        else this.load();
      } else this.needsRefresh = true;
    }, 500);
  }
  dispose() {
    if (this.disposed) return;
    this.disposed = true;
    startClock();
    this.memberReportComparison?.dispose();
    this.ledgerView?.close();
    this.teamReportSearch?.close();
    this.detailAbort?.abort();
    this.memberAbort?.abort();
    this.artifactsAbort?.abort();
    clearAskReply(this);
    clearTimeout(this.reloadTimer);
  }
  updateHeader() {
    const title = this.dialog.box.querySelector('header > h2');
    const name = sessionName(this);
    if (title.textContent !== name) title.textContent = name;
  }
  async load() {
    if (this.disposed) return;
    clearTimeout(this.reloadTimer);
    this.reloadTimer = null;
    this.needsRefresh = false; // this read consumes prior events; later events queue one catch-up
    const seq = ++this.seq;
    this.detailAbort?.abort();
    const controller = this.detailAbort = new AbortController();
    const hostID = activeHostID(), wsID = app.wsId, run = this.run;
    const needsIdentity = !this.agent;
    const scope = `${workspaceKey(hostID, wsID)}\0${run}`;
    if (this.detailScope && this.detailScope !== scope) {
      this.artifactsAbort?.abort();
      this.artifactsAbort = null;
      this.detail = null;
      this.detailConditional = null;
      this.teamReportSearch?.close();
      this.memberReportComparison?.dispose();
    }
    this.detailScope = scope;
    this.loading = true;
    const hadError = !!this.detailError;
    this.detailError = '';
    const selection = this.selected;
    // Team members own their requests across Lead refreshes. Retain both
    // their current data and any read already in flight.
    if (!isLeader(this.agent, this.detail) && this.member?.loading) this.member = { ...this.member, loading: false };
    if (hadError || !this.detail && !this.member?.data) this.renderSummary();
    const independentMember = isLeader(this.agent, this.detail) ? this.selected : null;
    if (independentMember !== null) this.loadMember(independentMember, seq);
    let d = null, err = null;
    // The detail and its artifacts are two requests: both belong to the host
    // and workspace this pane was opened on (M6/L7). A page that moved on must
    // not read the second one from the new host.
    const hostApi = apiFor(hostID);
    const kit = !isLeader(this.agent, this.detail) || this.selected === null;
    const key = `${scope}\0${kit ? 'kit' : 'plain'}`;
    const cached = this.detailConditional?.key === key && this.detailConditional.data ? this.detailConditional : null;
    const patchSeq = this.detailPatchSeq;
    let nextETag = '', unchanged = false;
    try {
      const reply = await hostApi.agent(run, { kit, signal: controller.signal, conditional: { etag: cached?.etag || '', data: cached?.data } });
      nextETag = reply.etag;
      d = reply.data;
      unchanged = reply.notModified && !!cached && d === cached.data;
    } catch (e) { err = e; }
    if (this.disposed || seq !== this.seq) return;
    this.detailAbort = null;
    this.loading = false;
    if (this.run !== run || !hostFocused(hostID) || app.wsId !== wsID) return;
    const pending = this.needsRefresh;
    this.needsRefresh = false;
    // Without a current summary, only the requested run in this workspace
    // can establish the pane's identity. A stale entry must not open another
    // workspace's team on the current context.
    if (d && needsIdentity && (d.run !== run || d.ws !== wsID)) {
      d = null;
      err = new Error('这个 Agent 的工作区已改变，请从侧栏重新打开');
    }
    const artifactsHadError = !!this.detail?.artifactsError;
    if (d) {
      // Keep conclusions returned by a local write after this GET started;
      // all other fields, including reply/usage/seen, belong to this response.
      const patched = patchSeq !== this.detailPatchSeq;
      if (patched) unchanged = false;
      if (patched) d = { ...d, conclusions: this.detail.conclusions, conclusionsNotice: this.detail.conclusionsNotice };
      this.detailConditional = patched ? null : { key, data: d, etag: nextETag };
      this.detail = { ...d, artifacts: this.detail?.artifacts || [], artifactsError: this.detail?.artifactsError || '' };
      this.detailError = '';
      follow(run, d);
      // Summaries may prune historical executions. The selected member's
      // detail response owns existence; its 404 returns to the team default.
    } else {
      this.detailConditional = null;
      this.detailError = err?.status === 404 && err?.code !== HOST_UNKNOWN ? '这个 Agent 的会话信息已经不存在了' : (err?.message || '读取会话信息失败');
      if (!isLeader(this.agent, this.detail)) {
        this.detail = null;
        this.memberSeq++;
        this.member = this.selected === null ? null : { id: this.selected, scope, data: null, error: this.detailError, loading: false };
      }
    }
    // Publish the team before any secondary read, also during event bursts.
    if (!unchanged || hadError || artifactsHadError || selection !== this.selected
      || this.needsRender || this.memberNavigation || !this.detailVisible()) this.renderSummary();
    if (!this.detailVisible()) { this.needsRefresh = true; return; }
    // The preview catalog changes independently of the Lead's ETag.
    if (d && !pending) this.loadArtifacts(hostApi, { hostID, wsID, run, seq });
    // Events arriving while this snapshot was in flight win over the old one.
    if (pending && this.detailVisible()) {
      this.load();
      return;
    }
    if (pending) this.needsRefresh = true;
    // An explicit member selection may have started its own read during this request.
    if (d && this.selected !== null && !pending && String(independentMember) !== String(this.selected)
      && !(this.member?.loading && String(this.member.id) === String(this.selected))) this.loadMember(this.selected, seq);
  }
  async loadArtifacts(hostApi, { hostID, wsID, run, seq }) {
    // load() aborts on scope changes; same-scope Lead reads share this request.
    if (this.disposed || seq !== this.seq || this.artifactsAbort) return;
    const controller = this.artifactsAbort = new AbortController();
    let artifacts = [], artifactsError = '';
    try {
      const raw = await hostApi.artifacts(wsID, run, { signal: controller.signal });
      artifacts = Array.isArray(raw) ? raw : [];
    } catch (e) { artifactsError = e.message || String(e); }
    if (this.artifactsAbort !== controller) return;
    this.artifactsAbort = null;
    if (controller.signal.aborted) return;
    if (this.disposed || !this.detail || this.run !== run || !hostFocused(hostID) || app.wsId !== wsID) return;
    this.detail = { ...this.detail, artifacts, artifactsError };
    // Selected team members read their own artifacts. Keep this reply for
    // Lead, repainting when that view is currently shown.
    if (!isLeader(this.agent, this.detail) || this.selected === null) this.renderSummary();
  }
  async loadMember(id, parentSeq = this.seq) {
    if (this.disposed) return;
    const hostID = activeHostID(), wsID = app.wsId, run = this.run;
    const scope = `${workspaceKey(hostID, wsID)}\0${run}`;
    const independent = isLeader(this.agent, this.detail);
    if ((independent || parentSeq === this.seq) && this.member?.loading && this.member.scope === scope && String(this.member.id) === String(id)) return;
    const memberSeq = ++this.memberSeq;
    this.memberAbort?.abort();
    const controller = this.memberAbort = new AbortController();
    const cached = this.member?.scope === scope && String(this.member.id) === String(id) ? this.member : null;
    const previous = cached?.data || null;
    const etag = previous ? cached.etag || '' : '';
    const hadError = !!this.member?.error;
    this.member = { id, scope, data: previous, etag, error: '', loading: true };
    if (hadError || !previous) this.render({ retainMember: true });
    let data = null, nextETag = '', err = null, unchanged = false;
    try {
      const reply = await apiFor(hostID).member(run, id, { signal: controller.signal, conditional: { etag } });
      // This pane's existing host/workspace/run/member scope owns both the
      // validator and object. Keeping that object also retains the member DOM.
      data = reply.notModified ? previous : reply.data;
      unchanged = reply.notModified && !!previous;
      nextETag = reply.etag;
    } catch (e) { err = e; }
    if (memberSeq !== this.memberSeq) return;
    // Release this settled generation even after leaving its scope, so a
    // later retry can start. Older generations cannot release a newer read.
    this.memberAbort = null;
    this.member.loading = false;
    if (this.disposed || (!independent && parentSeq !== this.seq) || this.run !== run || !hostFocused(hostID) || app.wsId !== wsID || this.selected === null || String(this.selected) !== String(id)) return;
    const lead = this.detailScope === scope ? leadRecord(this.detail, this.agent) : null;
    if (!data && !err && lead && String(lead.id) === String(id)) {
      data = { ...lead, changes: Array.isArray(this.detail?.changes) ? this.detail.changes : [], cwd: this.detail?.cwd };
    }
    if (!data && err?.status === 404 && !this.memberNeedsRefresh) {
      this.selectMember(null);
      this.render();
      return;
    }
    this.member = { id, scope, data: data || previous, etag: data ? nextETag : '', error: data ? '' : (err?.message || '读取成员信息失败'), loading: false };
    // A deferred summary may already have committed this response. Reuse it
    // on replay; a changed data reference still commits the new member body.
    const committed = this.body.querySelector('[data-key="member-content"]')?._member;
    // A 304 can skip only a body already committed in this scope. Deferred
    // renders, navigation and error recovery still need their normal commit.
    if (!unchanged || hadError || committed?.data !== data || committed.scope !== scope
      || String(committed.id) !== String(id) || committed.workspace !== independent || this.needsRender
      || this.memberNavigation || !this.detailVisible()) this.render({ retainMember: true });
    if (independent && this.memberNeedsRefresh) {
      this.memberNeedsRefresh = false;
      if (this.detailVisible()) this.loadMember(id);
      else this.needsRefresh = true;
    }
  }
  selectMember(id, { focus = false } = {}) {
    this.memberReportComparison?.dispose();
    if (this.selected === null && id !== null) this.memberReturn = { id, scrollTop: this.body.scrollTop };
    const origin = this.memberReturn;
    this.memberNavigation = {
      // Automatic removal returns to the list entrance, including a 404
      // whose parent snapshot still contains the old row.
      key: id === null ? (focus ? 'member:' + (origin?.id ?? this.selected) : 'member-list') : 'member-back',
      scrollTop: id === null ? (origin?.scrollTop ?? 0) : 0,
      active: document.activeElement,
      focus: focus || this.body.contains(document.activeElement),
    };
    if (id === null) this.memberReturn = null;
    this.selected = id;
    this.member = null;
    this.memberSeq++;
    this.memberAbort?.abort();
    this.memberAbort = null;
    this.memberNeedsRefresh = false;
  }
  openMember(id) {
    this.selectMember(id, { focus: true });
    this.loadMember(id);
  }
  back() {
    this.selectMember(null, { focus: true });
    this.render();
    if (isLeader(this.agent, this.detail) && !this.detail?.kit) this.load();
  }
  renderSummary() {
    if (this.selected !== null && this.member?.data) { this.updateHeader(); return; }
    this.render({ retainMember: true });
  }
  render({ retainMember = false } = {}) {
    if (this.disposed) return;
    if (deferRender(() => this.render({ retainMember }))) return;
    if (!this.detailVisible()) { this.needsRender = true; return; }
    this.needsRender = false;
    this.related = relatedRuns(this.agent); // what this rendering shows of other runs
    const navigation = this.memberNavigation;
    this.memberNavigation = null;
    const keep = navigation?.scrollTop ?? this.body.scrollTop;
    if (this.askReply && (this.agent?.state !== 'waiting' || askReplyScope(this.agent) !== this.askReply.scope)) clearAskReply(this);
    const reply = this.askReply;
    this.rendering = true;
    // An Agent event rebuilds the body under the keyboard: name the focused
    // control by its plan chip key, its keyed holder, or else its position.
    const active = document.activeElement;
    const had = this.body.contains(active) && active !== this.body;
    const planKey = had ? active.closest('[data-plan-key]')?.dataset.planKey : null;
    const target = had && !planKey ? captureFocusTarget(active) : null;
    const index = had && !planKey && !target ? [...this.body.querySelectorAll(FOCUSABLE)].indexOf(active) : -1;
    const oldContent = this.body.querySelector('[data-key="member-content"]');
    const committed = oldContent?._member;
    const sameMember = !navigation && this.member?.data && committed
      && committed.scope === this.member.scope
      && String(committed.id) === String(this.selected) && committed.workspace === isLeader(this.agent, this.detail);
    const keepMember = retainMember && sameMember && committed.data === this.member.data;
    // A valid 200 still replaces the body. Carry native disclosure state only
    // across the same scoped member, keyed by the execution it describes.
    const disclosures = sameMember && !keepMember ? new Map([...oldContent.querySelectorAll('details')]
      .filter((el) => el.dataset.key).map((el) => [el.dataset.key, el.open])) : null;
    const nextBody = h('div');
    if (!this.agent && !this.detail) {
      nextBody.append(h('div.asp-empty', { role: 'status' },
        h('p', this.loading ? '正在读取会话信息…' : (this.detailError || '会话信息尚未读取')),
        !this.loading && this.detailError ? h('button.btn.sm', { type: 'button', onclick: () => this.load() }, icon('refresh'), '重试') : null,
        ...endedExtras.map((fn) => fn(this)).filter(Boolean)));
    } else {
      renderSessionView(this, nextBody, { retainMember: !!keepMember });
    }
    {
      const children = [...nextBody.childNodes];
      if (isLeader(this.agent, this.detail)) {
        this.reportControl ||= reportControl(this);
        const after = children.findIndex(node => node.classList?.contains('asp-actions') || node.classList?.contains('asp-back-row'));
        children.splice(after + 1, 0, this.reportControl.el);
      }
      const nextContent = nextBody.querySelector('[data-key="member-content"]');
      if (nextContent) {
        nextContent._member = { ...this.member, workspace: isLeader(this.agent, this.detail) };
        // Both layouts keep this slot as a direct child. Passing the live node
        // to patchChildren/morph preserves selection, expansion and async card work.
        if (keepMember) children[children.indexOf(nextContent)] = oldContent;
        else if (disclosures) for (const el of nextContent.querySelectorAll('details')) {
          if (disclosures.has(el.dataset.key)) el.open = disclosures.get(el.dataset.key);
        }
      }
      const oldAsk = reply && reply === this.askReply ? reply.input.closest('.ask') : null;
      const nextAsk = nextBody.querySelector('.ask-free')?.closest('.ask');
      if (oldAsk && nextAsk) {
        // The question alone owns its morph hold/replay. The rest of the body
        // is rebuilt separately, so a later hold release cannot replay it.
        oldAsk.className = nextAsk.className;
        oldAsk.setAttribute('aria-label', nextAsk.getAttribute('aria-label'));
        morph(oldAsk, [...nextAsk.childNodes]);
        children[children.indexOf(nextAsk)] = oldAsk;
      }
      {
        const oldMembers = this.body.querySelector('[data-key="member-list"]');
        const nextMembers = nextBody.querySelector('[data-key="member-list"]');
        if (oldMembers && nextMembers) {
          // Only keyed member rows/groups and their display/clock children obey
          // morph's handler contract. Plan chips and member extensions own their
          // captured nodes; replace those before matching the new list children.
          for (const node of oldMembers._x) node.remove();
          oldMembers._x = nextMembers._x;
          oldMembers.setAttribute('aria-label', nextMembers.getAttribute('aria-label'));
          morph(oldMembers, [...nextMembers.childNodes]);
          children[children.indexOf(nextMembers)] = oldMembers;
        }
      }
      // Dynamic cards keep their own DOM/async lifetime. Summary refreshes keep
      // committed member content; explicit content actions render it afresh.
      patchChildren(this.body, children);
    }
    if (this.askReply && !this.body.contains(this.askReply.input)) {
      // A member view temporarily unmounts this question; its draft and
      // in-flight answer still belong to the same pane/question scope.
      if (this.selected === null) clearAskReply(this);
      else this.askDraft.focused = false;
    }
    this.rendering = false;
    if (this.body.scrollTop !== keep) this.body.scrollTop = keep;
    const canFocus = this.body.isConnected
      && (document.activeElement === active || document.activeElement === document.body);
    if (canFocus && navigation?.focus && navigation.active === active) {
      // Explicit navigation owns one focus move. If the user moved to
      // another control while rendering was deferred, it expires here.
      const next = findFocusTarget({ attr: 'data-key', value: navigation.key, inner: -1 }, this.body)
        || this.body.querySelector('[data-key="member-list"]') || this.body;
      next.focus({ preventScroll: true });
    } else if (canFocus && !navigation && had && !this.body.contains(document.activeElement)) {
      const next = (planKey && this.body.querySelector(`[data-plan-key="${CSS.escape(planKey)}"]`))
        || findFocusTarget(target, this.body) || (!target && !planKey && index >= 0 ? this.body.querySelectorAll(FOCUSABLE)[index] : null)
        || this.body.querySelector('[data-key="member-list"]') || this.body;
      next.focus({ preventScroll: true });
    }
    if (this.revealAfterLoad && !this.loading) this.reveal(this.revealAfterLoad);
    startClock();
  }
}
setAgentRename((p, title) => renameAgentTitle(agentRenameTarget({ ...p.card(), hostID: p.hostID, ws: p.ws }), title));
function recordMeta(status, name, cli, cwd) {
  return h('div.dr-meta', statusEl(status, { sm: true, label: statusText(status) }), h('b', { class: 'asp-name' }, name),
    h('span', statusText(status)), cli ? [h('span', '·'), h('span', cliLabel(cli))] : null,
    cwd ? [h('span', '·'), h('span', { title: cwd }, shortPath(cwd))] : null);
}
function renderSessionView(p, body, { retainMember = false } = {}) {
  const a = p.agent, d = p.detail;
  const leader = isLeader(a, d);
  if (p.selected !== null) { renderMemberView(p, body, { retainMember }); return; }
  if (a) {
    const cwd = agentCwd(app.ws, d?.cwd, effectiveCwd(a));
    const st = typeof agentDisplayStatus === 'function' ? agentDisplayStatus(a) : uiStatus(a);
    const label = typeof agentDisplayText === 'function' ? agentDisplayText(a) : stateLabel(a);
    body.append(h('div.dr-meta', statusEl(st, { label }), h('span', { class: st === 'error' ? 'err-text' : undefined }, label),
      h('span', '·'), h('span', cliLabel(a.profile)),
      cwd ? [h('span', '·'), h('span', { title: cwd }, shortPath(cwd))] : null,
      planChip(d?.plan || a.plan, 'lead:' + a.run, () => (p.detail?.plan || p.agent?.plan), { tabStop: true }),
      continueChip((d?.continue) || a.continue, { full: true }), scheduledChip(a)));
    const sessionOptions = (e) => {
      const anchor = e.currentTarget, r = anchor.getBoundingClientRect();
      contextMenu(r.left, r.bottom + 2, [
        { label: '复制工作摘要', onClick: () => openWorkSummary(p) },
        { label: '导出会话…', onClick: () => openSessionExport({ ws: app.wsId, run: a.run, title: displayName(a.run) }) },
        { label: '重置状态', title: '把会话标为已完成，忽略之前的问题和卡住的运行状态', onClick: () => resetState(a.run) },
      ], { anchor, label: '会话操作' });
    };
    body.append(h('div.asp-actions',
      a.terminal ? h('button.btn.sm', { type: 'button', title: '切到这个 Agent 的终端', onclick: () => p.toTerminal(a) }, '切到终端') : null,
      h('button.btn.sm', { type: 'button', title: '重命名这个 Agent', onclick: () => renameAgentFromPane(p) }, '重命名'),
      ...(leader ? teamHeaderExtras.map(fn => fn(p, d)).filter(Boolean) : []),
      h('button.btn.sm', { type: 'button', 'aria-label': '更多会话操作', 'aria-haspopup': 'menu', onclick: sessionOptions }, '更多')));
    const cont = continueBlock(a, d);
    if (cont) body.append(cont);
    if (a.activity && a.state !== 'waiting') body.append(h('div.dr-now', a.activity));
    const said = saidNode(d ? d.said : a.said, a.state === 'working', p);
    if (said) body.append(said);
    const unsearched = searchNote(d?.webSearch);
    if (unsearched) body.append(h('div.dr-now.warn-text', { role: 'note' }, unsearched));
    // The plan's current step supplements the activity line, never replaces it:
    // the activity is the tool call being made now, the step is the stage.
    const step = currentStep(planOf(d || a));
    if (step) body.append(h('div.dr-step', { title: '当前计划步骤' }, h('span.dr-step-mark', { 'aria-hidden': 'true' }, '▸'), step.text));
    if (failLine(a)) body.append(h('div.dr-fail', { role: 'note' }, failLine(a)));
    const models = terminalAlive(a.terminal) ? modelBlock(a) : null;
    if (models) body.append(models);
    if (a.state === 'error') {
      const card = healCard(a, d?.error || a.error || '');
      if (card) body.append(card);
    }
    for (const fn of sessionNotices) { const n = fn(a, d); if (n) body.append(n); }
    // The live snapshot is fresher than the summary card; fall back while it loads.
    const liveAgent = d ? { ...a, usage: d.usage || a.usage, busy: d.busy || a.busy, stuck: d.stuck || a.stuck } : a;
    body.append(usageBlock(liveAgent.usage));
    if (fallbackText(d?.fallback)) body.append(h('div.dr-fallback', { role: 'status' }, icon('warn'), h('span', fallbackText(d.fallback))));
    const live = stuckBlock(liveAgent);
    if (live) body.append(live);
    // FT99-02: it agreed to continue by itself; the countdown ticks live.
    if (wakeupOf(a) && !a.wakeup.overdue) {
      body.append(h('div.dr-busy.dr-wake', { role: 'status' }, icon('clock'),
        liveStatus(h('span', wakeupText(a)), a.wakeup.at, (t) => wakeupText(a, t))));
    }
    const resumeBtn = resumeRow(a);
    if (resumeBtn) body.append(resumeBtn);
    if (a.state === 'waiting' && a.ask?.kind === 'browser' && a.ask.tab) {
      // B-01: answered on the page (log in, then 「完成」), never by typing here.
      body.append(h('div.ask', { role: 'alert' },
        h('b', icon('question'), '等你在浏览器里操作'), h('div.q', a.ask.text || '等你在浏览器里操作'),
        h('div.opts', h('button.btn.sm', { type: 'button', onclick: async () => { if (await showTab(a.ask.tab, a.run)) p.close(false); else toast('这个浏览器标签已经关闭', 'warn'); } }, '打开标签'))));
    } else if (a.state === 'waiting' && a.ask) {
      const choices = askChoices(a.ask), labels = askLabels(a.ask);
      const risk = askRiskClass(a.ask);
      const freeReply = a.terminal && a.ask.questionID && !choices.note && !choices.plan ? askReply(p, a, choices.optionsOnly) : null;
      // A group, not an alert: the status bar's live region speaks the question
      // once (announce-model.js); a re-render must not read it again (FT61-02).
      body.append(h('div.ask' + (risk ? '.' + risk : ''), { role: 'group', 'aria-label': labels.title },
        h('b', icon('question'), labels.title, choices.step ? h('span.ask-step', choices.step) : null, timeTag(a.ask.at, { cls: '.ask-when', kind: 'wait' })), h('div.q', a.ask.text || '问题内容见终端'),
        choices.note ? h('div.ask-note', choices.note) : a.ask.followUp ? h('div.ask-note', '本轮已结束，回复将作为新消息发送。') : null,
        p.askReply?.status ? h('div.ask-note', { role: 'status' }, p.askReply.status) : null,
        // FT44-01: what Agents changed since the question, from their own
        // records; the answer is not held back.
        a.ask.changedSince > 0 ? h('div.ask-changed', `提问之后这个工作区有 ${a.ask.changedSince} 个文件被改过`) : null,
        // FT76-02: with notes the options stack as 「标题 / 灰字说明」 buttons;
        // BG124-02: each keeps its label as its morph key.
        h('div.opts' + (choices.options.some((o) => o.note || o.preview) ? '.with-notes' : ''),
          ...(a.terminal ? choices.options.map((o) => {
            const btn = h('button.btn.sm.ask-opt', { type: 'button', title: o.note || o.label, dataset: { key: 'ask:' + o.label }, onclick: async () => { if (await answerAsk(a, o.label, p) && p.selected === null && !(a.ask?.count > 1)) { p.close(false); focusTerminal(a.terminal); } } },
              h('span.ask-opt-label', o.label),
              o.note ? h('span.ask-opt-note', o.note) : null);
            btn.disabled = !!(p.askReply?.pending || p.askReply?.status);
            return typeof o.preview === 'string' && o.preview
              ? h('div.ask-opt-row', { dataset: { key: 'ask-row:' + o.label } }, btn, h('pre.ask-opt-preview', null, o.preview))
              : btn;
          }) : []),
          choices.plan ? h('button.btn.sm', { type: 'button', title: '只读查看 Agent 写好的计划；批准仍在终端里', onclick: () => openPlan({ run: a.run, hostID: a.hostID || p.hostID || activeHostID(), ws: a.ws || p.ws, terminal: a.terminal, ctx: a.context, plan: choices.plan, toTerminal: () => p.toTerminal(a) }) }, icon('eye'), '查看计划') : null,
          a.terminal ? h('button.btn.sm', { type: 'button', dataset: { key: 'ask-terminal' }, onclick: () => p.toTerminal(a) }, labels.go) : null),
        freeReply));
    }
    const following = !!app.ui.follow?.[a.run];
    body.append(h('div.asp-follow',
      h('div.switch', { role: 'switch', tabindex: '0', 'aria-checked': following ? 'true' : 'false', 'aria-label': '跟随：Agent 改动的文件自动在后台标签中打开',
        title: '开启后，这个 Agent 改动的文件会自动在后台文件标签中打开',
        onclick: () => setFollow(a.run, !following, p.detail), onkeydown: (e) => { if (e.key === ' ' || e.key === 'Enter') { e.preventDefault(); setFollow(a.run, !following, p.detail); } } },
      h('span.knob'), '跟随'), ...drawerExtras.map((fn) => fn(a))));
  }
  if (!d) {
    body.append(h('div.dr-now', p.loading ? '正在读取会话信息…' : (p.detailError || '会话信息不可用')));
    if (!p.loading && p.detailError) body.append(h('button.btn.sm', { type: 'button', onclick: () => p.load() }, icon('refresh'), '重试'));
    return;
  }
  if (p.detailError) body.append(h('div.sub', { role: 'status' }, '会话详情读取失败：' + p.detailError,
    h('button.btn.sm', { type: 'button', onclick: () => p.load() }, '重试')));
  if (d.artifactsError) body.append(h('div.sub', { role: 'status' }, '产物列表读取失败：' + d.artifactsError));
  // FT64-03: this launch did not get the login shell's environment.
  if (d.envNote) body.append(h('div.sub', { role: 'status' }, '环境：' + d.envNote));
  // FT64-04: how this launch's environment differs from the user's login shell now.
  if (d.env?.summary) {
    const lines = envDiffLines(d.env);
    body.append(h('details.dr-env', h('summary.sub', '环境与登录 shell 不同：' + d.env.summary),
      h('ul.sub', ...lines.map((l) => h('li', l))),
      h('button.btn.sm', { type: 'button', onclick: () => copyText(lines.join('\n'), '已复制环境差异') }, icon('copy'), '复制')));
  }
  const records = memberRecords(d, a);
  const childCount = Math.max(0, records.length - 1);
  if (childCount > 0) {
    const title = '子代理记录';
    const ordered = memberOrder.reduce((rs, fn) => fn(rs, p), records);
    let hiddenNonHistory = 0;
    for (let i = 1; i < ordered.length; i++) {
      if (ordered[i].collapsed && ordered[i].subtree?.total > 0) hiddenNonHistory += ordered[i].subtree.total;
    }
    const shown = ordered.filter((m) => !m.history).length + hiddenNonHistory;
    const treeCost = d.treeUsage?.costKnown && typeof d.treeUsage.cost === 'number'
      ? ((!d.treeUsage.currency || d.treeUsage.currency === 'USD') ? `$${d.treeUsage.cost.toFixed(2)}` : `${d.treeUsage.currency} ${d.treeUsage.cost.toFixed(2)}`) : '';
    const treeSummary = d.treeUsage?.tokensKnown
      ? h('span.sub.tree-usage', { title: `整棵团队树累计 Token：${(d.treeUsage.tokensTotal || 0).toLocaleString()}${treeCost ? ' · 估算开销 ' + treeCost : ''}` },
        `全树 ${Math.round((d.treeUsage.tokensTotal || 0) / 1000)}k tok${treeCost ? ' · ' + treeCost : ''}`)
      : null;
    body.append(h('div.sec', title, h('span.count-pill', String(Math.max(0, shown - 1))), treeSummary));
    const list = h('div.agent-list', { key: 'member-list', role: 'list', 'aria-label': title, tabindex: '-1', dataset: { key: 'member-list' } });
    list._x = []; // fresh plan chips/member extensions, excluded from reuse
    let box = list, boxKey = null;
    let cachedDurationSiblings = null;
    const durationSiblings = () => {
      if (cachedDurationSiblings) return cachedDurationSiblings;
      const done = [];
      for (let i = 1; i < ordered.length; i++) {
        const x = ordered[i];
        if (x.status !== 'complete') continue;
        const start = Date.parse(x.started || '');
        const end = Date.parse(x.ended || '');
        if (start > 0 && end > 0) done.push({ m: x, ms: end - start });
      }
      if (!done.length) return (cachedDurationSiblings = []);
      done.sort((a, b) => a.ms - b.ms);
      const mid = done.length >> 1;
      return (cachedDurationSiblings = done.length % 2 ? [done[mid].m] : [done[mid - 1].m, done[mid].m]);
    };
    ordered.forEach((m, idx) => {
      const group = idx > 0 ? memberGroups.map((fn) => fn(m, ordered, a, p)).find(Boolean) : null;
      if (!group) { box = list; boxKey = null; }
      else if (group.key !== boxKey) {
        box = h('div.team-group', { key: 'group:' + group.key, role: 'group', 'aria-label': group.label }, group.header);
        list.append(box);
        boxKey = group.key;
      }
      const pct = usagePercent(m.usage);
      const mm = usageMetrics(m.usage);
      const name = idx === 0 ? (leader ? '主 Agent' : sessionName(p)) : (m.name || m.id);
      const depthUnknown = idx > 0 && m.depth == null;
      const displayDepth = Number.isFinite(m.treeDepth) ? m.treeDepth : (Number.isFinite(m.depth) ? m.depth : 0);
      const hasRecordedLevel = idx > 0 && !m.history && Number.isInteger(m.depth) && m.depth >= 1 && m.depth <= 3;
      const guides = idx > 0 && Number.isFinite(m.treeDepth) && m.treeDepth > 1 && Array.isArray(m.ancestorLast)
        ? h('span.tree-guides', { 'aria-hidden': 'true' },
          ...m.ancestorLast.slice(1).map((ancLast, gi) => h('span.tree-guide' + (ancLast ? '.empty' : '.rail'), { style: { left: `${15 + (gi + 1) * 14}px` } })),
          h('span.tree-guide.elbow' + (m.isLastChild ? '.last' : ''), { style: { left: `${15 + (m.treeDepth - 1) * 14}px` } }))
        : null;
      const toggleBtn = idx > 0 && m.hasChildren && !m.history && m.key
        ? h('button.tree-toggle', {
          key: 'toggle:' + m.id, type: 'button', dataset: { key: 'toggle:' + m.id },
          'aria-expanded': String(!m.collapsed),
          'aria-label': `${m.collapsed ? '展开' : '折叠'} ${name} 的下级子树`,
          title: m.collapsed ? '展开下级子树' : '折叠下级子树',
          onclick: (e) => {
            e.stopPropagation();
            const set = (p.treeCollapsed ||= new Set());
            if (set.has(m.key)) set.delete(m.key); else set.add(m.key);
            p.render();
          },
        }, icon(m.collapsed ? 'chevron' : 'chevronDown'))
        : null;
      const plan = planChip(m.plan, `member:${a?.run}:${m.id}`, () => memberRecords(p.detail, p.agent).find((x) => String(x.id) === String(m.id))?.plan, { tabStop: true });
      if (plan) list._x.push(plan);
      box.append(h('div.list-row' + (guides ? '.tree-row' : ''), {
        key: 'member:' + m.id, role: 'listitem', tabindex: '0', dataset: { key: 'member:' + m.id }, style: { paddingLeft: `${8 + displayDepth * 14}px` }, title: '查看成员状态与改动',
        'aria-label': `查看 ${name} 的状态与改动${depthUnknown ? '，层级未记录' : ''}`,
        onclick: () => p.openMember(m.id), onkeydown: (e) => { if (e.target === e.currentTarget && (e.key === 'Enter' || e.key === ' ')) { e.preventDefault(); p.openMember(m.id); } },
      }, guides, toggleBtn, statusEl(m.status, { sm: true, label: statusText(m.status) }), cliLogo(m.cli || a?.profile),
        hasRecordedLevel ? h('span.level-badge.level-' + m.depth, { title: `记录层级 L${m.depth}` }, `L${m.depth}`) : null,
        h('span.nm', name),
        m.subtree?.text ? h('span.subtree-pill.' + (m.subtree.tone || 'idle'), { title: m.subtree.title || m.subtree.text }, m.subtree.text) : null,
        depthUnknown ? h('span.sub', '层级未记录') : null, h('span.sub', m.now || ''),
        idx > 0 ? durationNode(m, m.status === 'active' ? durationSiblings() : null) : null,
        pct === null ? null : h('span.sub.usage' + (mm.contextWarn ? '.warn' : ''), { style: { flex: 'none' }, title: usageText(m.usage) }, `上下文 ${pct}%`),
        isStuck(m) ? h('span.stuck', { title: m.stuck?.suspected ? stuckText(m.stuck, Date.now(), m.busy) : m.busy ? busyText(m.busy) : '' }, stuckLabel(m)) : null,
        changeCount(m) ? h('span.sub', { style: { flex: 'none' } }, `${changeCount(m)} 改动`) : null,
        plan));
      if (a) for (const fn of memberExtras) {
        const x = fn(m, a, { detail: false, open: (id) => p.openMember(id), refresh: () => p.render(), pane: p });
        if (x) { list._x.push(x); box.append(x); }
      }
    });
    body.append(list);
  } else if (a && d.changes?.length) {
    // AG-19: without members show the Agent's changes once, even if its id is absent.
    body.append(changesList(a, d.changes, agentCwd(app.ws, d.cwd, effectiveCwd(a))));
  }
  const commits = a ? commitsList(a, d) : null;
  if (commits) body.append(commits);
  const same = sameFileSection(d, { ctx: contextOfRun(p.run), leave: () => p.close(false), openMember: (id) => p.openMember(id) });
  if (same) body.append(same);
  const fx = effectsSection(p, d, a);
  if (fx) body.append(fx);
  if (a) for (const fn of drawerSections) { const n = fn(a, d); if (n) body.append(n); }
  if (d.tasks?.length) {
    body.append(h('div.sec', '任务', h('span.count-pill', String(d.tasks.length))));
    // FT70-02: a task opens to what the lead told it; 「查看成员」 goes to
    // the member its delegation started.
    p.taskOpen ||= new Set();
    for (const t of d.tasks) {
      const key = String(t.id);
      const has = !!t.description?.trim();
      const open = has && p.taskOpen.has(key);
      const toggle = () => { if (open) p.taskOpen.delete(key); else p.taskOpen.add(key); p.render(); };
      body.append(h('div.list-row.task-row', has ? {
        role: 'button', tabindex: '0', 'aria-expanded': String(open), title: open ? '收起任务说明' : '展开任务说明',
        onclick: (e) => { if (!e.target.closest('button')) toggle(); },
        onkeydown: (e) => { if ((e.key === 'Enter' || e.key === ' ') && e.target === e.currentTarget) { e.preventDefault(); toggle(); } },
      } : { style: { cursor: 'default' } }, statusEl(t.status, { sm: true, label: statusText(t.status) }), h('span.sub', t.title || t.id),
      t.member ? h('button.btn.sm.task-member', { type: 'button', title: '打开执行这个任务的成员', onclick: () => p.openMember(t.member) }, '查看成员') : null));
      if (open) body.append(foldText(p, 'task:' + key, t.description, { label: `任务「${t.title || t.id}」的说明` }));
    }
  }
}
// FT4-03: the run's commands that act outside the machine or cannot be
// undone, newest first. A row opens the member that ran it, or the lead's
// terminal, where the command and its output are.
const EFFECTS_SHOWN = 5;
function effectsSection(p, d, a) {
  const all = Array.isArray(d?.effects) ? d.effects : [];
  if (!all.length) return null;
  const list = p.effectsAll ? all : all.slice(0, EFFECTS_SHOWN);
  const box = h('div.effects-sec');
  box.append(h('div.sec', '对外操作', h('span.count-pill', String(all.length))));
  const rows = h('div.agent-list', { role: 'list', 'aria-label': '对外操作' });
  for (const e of list) {
    const r = effectRow(e);
    const open = () => { if (e.agent) p.openMember(e.agent); else if (a?.terminal) return p.toTerminal(a); else toast('这个 Agent 没有可打开的终端', 'warn'); };
    rows.append(h('div.list-row.effect-row', {
      role: 'listitem', tabindex: '0', dataset: { kind: r.kind }, title: [r.text, r.failed ? '执行失败' : '', e.agent ? '查看这个成员' : '切到终端查看'].filter(Boolean).join('\n'),
      'aria-label': [r.time, r.who, r.what, r.failed ? '失败' : '', r.text].filter(Boolean).join('，'),
      onclick: open, onkeydown: (ev) => { if (ev.key === 'Enter' || ev.key === ' ') { ev.preventDefault(); open(); } },
    }, h('span.effect-time', r.time), h('span.effect-what', r.what), r.who ? h('span.sub', r.who) : null, h('span.sub.effect-text', r.text),
      r.failed ? h('span.effect-failed', '失败') : null));
  }
  box.append(rows);
  if (all.length > EFFECTS_SHOWN) {
    box.append(h('button.btn.sm.effects-more', { type: 'button', onclick: () => { p.effectsAll = !p.effectsAll; p.render(); } },
      p.effectsAll ? '收起' : `全部 ${all.length} 条`));
  }
  return box;
}
// The rename dialog of an Agent card `a`, from its session pane or its
// sidebar row (FT130-01). True when the current scope should refresh.
export async function renameAgentDialog(a, pane) {
  const target = agentRenameTarget(a);
  const foreground = () => hostFocused(target.hostID) && app.wsId === target.wsID && (!pane || (!pane.disposed && pane.run === target.run));
  // FT67-03: a reused session's newest instruction, offered and never applied.
  const latest = a.latestTitle || '';
  // FT130-03: a CLI with /rename may keep the name too (its resume list).
  const native = (await slashTable(a.engine)).some((c) => c.name === 'rename');
  const got = await promptDialog('重命名 Agent', { value: a.title || '', label: '标题（留空恢复自动：类型 | 主题）', placeholder: '例如：修复 | 登录失败',
    suggest: latest && latest !== a.title ? { label: '用最近一条指令', value: latest } : null,
    check: native ? { label: '同时让 CLI 记住这个名字', title: `向 ${cliLabel(a.profile)} 发 /rename，它的 --resume 列表里也显示这个名字；Agent 在忙时排队，空闲后发` } : undefined });
  if (got == null) return false;
  const title = native ? got.value : got;
  try {
    const r = await renameAgentTitle(target, title, { pane, native: native && got.checked && !!title });
    if (!r || !foreground()) return false;
    toast(r?.native ? `已重命名；${r.native}` : '已重命名', r?.native?.startsWith('没有') ? 'warn' : undefined);
    return true;
  } catch (e) { if (foreground()) toastError('重命名失败：', e); return false; }
}
async function renameAgentFromPane(p) {
  if (p.agent) return renameAgentDialog(p.agent, p);
}
function renderMemberView(p, body, { retainMember = false } = {}) {
  const backRow = h('div.asp-back-row', h('button.btn.sm', { type: 'button', dataset: { key: 'member-back' }, onclick: () => p.back() }, icon('back'), '返回'));
  body.append(backRow);
  const m = p.member;
  if (!m || (m.loading && !m.data)) { body.append(h('div.dr-now', '正在读取成员信息…')); return; }
  if (!m.data) {
    body.append(h('div.asp-empty', { role: 'alert' }, h('p', m.error || '读取成员信息失败。'),
      h('button.btn.sm', { type: 'button', onclick: () => { if (p.selected !== null) return p.loadMember(p.selected); } }, icon('refresh'), '重试')));
    return;
  }
  if (m.error) {
    const fresh = p.agent?.members?.find(row => row.id === m.id);
    if (fresh?.task?.progress && fresh.task.progress !== m.data.task?.progress) body.append(h('div.dr-now', '最新进展：' + fresh.task.progress));
    body.append(h('div.sub', { role: 'status' }, '成员信息刷新失败：' + m.error));
  }
  const a = p.agent || {};
  const rec = m.data;
  if (typeof memberBreadcrumb === 'function') {
    const baseMembers = p.detail?.members || p.agent?.members || [];
    const roster = baseMembers.some((x) => String(x.id) === String(rec.id)) ? baseMembers : [...baseMembers, rec];
    const crumbs = memberBreadcrumb(roster, rec.id, {
      leadId: p.detail?.id ?? p.agent?.id ?? null,
      leadName: isLeader(p.agent, p.detail) ? '主 Agent' : sessionName(p),
    }) || [];
    if (crumbs.length > 1) {
      const nav = h('nav.member-breadcrumb', { 'aria-label': '层级路径' });
      crumbs.forEach((c, idx) => {
        if (idx > 0) nav.append(h('span.crumb-sep', { 'aria-hidden': 'true' }, '›'));
        if (c.unknown) {
          nav.append(h('span.crumb-unknown', c.name));
          return;
        }
        const badge = c.levelText ? h('span.level-badge' + (c.level ? '.level-' + c.level : ''), c.levelText) : null;
        if (c.isCurrent) {
          nav.append(h('span.crumb-cur', { 'aria-current': 'page' }, badge, c.name));
        } else {
          nav.append(h('button.crumb-link', {
            type: 'button',
            onclick: () => (c.isLead ? p.back() : p.openMember(c.id)),
          }, badge, c.name));
        }
      });
      backRow.append(nav);
    }
  }
  const cwd = agentCwd(app.ws, rec.cwd, effectiveCwd(a));
  body.append(recordMeta(rec.status, rec.name || rec.id, rec.cli || a.profile, cwd));
  {
    const content = h('div.asp-member-content', { dataset: { key: 'member-content' } });
    body.append(content);
    if (retainMember) return;
    body = content;
  }
  for (const fn of memberExtras) { const x = fn(rec, a, { detail: true, workspace: isLeader(p.agent, p.detail), open: (id) => p.openMember(id), pane: p }); if (x) body.append(x); }
  if (isLeader(p.agent, p.detail) && rec.assigned) {
    const key = 'goal:' + rec.id;
    body.append(h('details.team-member-goal', { dataset: { key } },
      h('summary', { dataset: { key: key + ':summary' } }, '任务说明'), h('p', rec.assigned)));
  }
  body.append(usageBlock(rec.usage));
  const live = stuckBlock(rec);
  if (live) body.append(live);
  const resumeCard = memberResumeCard(rec, a);
  const resumeBtn = resumeCard ? resumeRow(resumeCard) : null;
  if (resumeBtn) body.append(resumeBtn);
  // Only structured state, file changes and one native reply: an ended
  // member's last message, what it handed back (D77, FT70-03; never while it
  // runs, never its intermediate messages). Other replies, skill injections
  // and tool logs stay in the terminal; this pane must not copy them or offer
  // a second transcript.
  for (const fn of memberResults) { const x = fn(rec, a, p); if (x) body.append(x); }
  if (Array.isArray(rec.changes) && rec.changes.length) {
    body.append(changesList(a, rec.changes, cwd, agentContext(app.ws, rec.cwd, contextOfRun(p.run))));
  }
}

// AG-07: the drawer answers through the same /reply claim as the Mac
// (NotifyReply, AttentionCenter): loomd re-reads the native record, checks
// that this exact question still waits and records the claim before it
// writes, so a question already answered elsewhere — on the Mac, in another
// page or in the terminal — is refused (409) instead of typing the answer
// into whatever prompt comes next. Which keys an answer becomes is /reply's
// business (WF-09): an option is its number key, never the label typed into
// whichever row the dialog has highlighted.
async function answerAsk(a, text, p) {
  const reply = p.askReply;
  const hostID = activeHostID(), wsID = app.wsId;
  const { run, terminal, ask } = a;
  const { questionID } = ask;
  const scope = askReplyScope(a);
  const owns = id => !p.disposed && hostFocused(hostID) && app.wsId === wsID
    && p.agent?.state === 'waiting' && p.agent.ask?.questionID === id && askReplyScope(p.agent, questionID) === scope;
  const current = () => p.askReply === reply && reply.scope === scope && owns(questionID);
  if (!reply || !current() || reply.pending || reply.status || p.answeredAskScopes?.includes(scope)) return false;
  const busy = value => {
    reply.pending = value;
    reply.button.disabled = value || !!reply.status;
    if (p.askReply === reply) {
      for (const option of p.body.querySelectorAll('.ask-opt')) option.disabled = reply.button.disabled;
    }
  };
  busy(true);
  try {
    if (writesPaused(hostID)) toast(`等连接恢复后发送（最多 ${LINK_WAIT_MS / 1000} 秒）`);
    const receipt = await sendQuestionReply(apiFor(hostID), { run, terminal, ask, text }, {
      attempt: newAttemptID(), waitLink: LINK_WAIT_MS,
      currentAsk: () => current() && p.selected === null ? p.agent.ask : null,
    });
    // The review can arrive before or after its receipt, even while a
    // render is deferred. Keep the two exact scopes outside the draft.
    if (!current() && !(receipt.submittedID && owns(receipt.submittedID))) return false;
    if (ask.count > 1 || receipt.submittedID) {
      p.answeredAskScopes = [scope];
      if (receipt.submittedID) p.answeredAskScopes.push(askReplyScope(p.agent, receipt.submittedID));
      if (p.selected === null) p.render();
    }
    questionAnswered(run, receipt, hostID);
    return current();
  } catch (e) {
    if (!current()) return false;
    if (!e.notSent && e.mayHaveBeenDelivered) {
      reply.status = UNKNOWN_DELIVERY_MESSAGE;
      toast(UNKNOWN_DELIVERY_MESSAGE, 'warn');
      if (p.selected === null) p.render();
    } else if (e.status === 409) {
      toast('这个问题已在别处回答或已经变了，没有发送', 'warn');
    } else toastError('回答未发送：', e);
    if (e.status === 409 || reply.status) refreshWs(wsID, new Set([run]), hostID);
    return false;
  } finally { busy(false); }
}
// The free-form answer of a question. Not offered where /reply takes no
// remote answer (askChoices note: permission prompts, D69; multiSelect, WF-4);
// /reply goes into the dialog's own free-form row (WF-09). It sits inside the
// question block only while it waits.
// One current question per pane, with no history cache. The form is opaque to
// morph: returning an empty keyed placeholder never detaches the live input
// while a fresh question block is being built off-screen.
function askReplyScope(a, id = a?.ask?.questionID) {
  return JSON.stringify([activeHostID(), app.wsId, a?.run, a?.terminal, a?.ask?.agent || '', id]);
}
function clearAskReply(p) {
  const reply = p.askReply;
  if (reply) {
    reply.unbindIme(); reply.ime.reset();
    reply.pending = false; reply.button.disabled = false;
  }
  p.askReply = null; p.askDraft = null;
}
function askReply(p, a, optionsOnly = false) {
  const questionID = a.ask.questionID;
  const scope = askReplyScope(a);
  const attrs = { key: scope, 'data-opaque': true, hidden: optionsOnly };
  const status = p.answeredAskScopes?.includes(scope) ? '已回答 · 等待 Agent 更新' : '';
  if (p.askReply?.scope === scope) {
    if (status) p.askReply.status = status;
    // The opaque wrapper keeps the live IME. Update its visibility
    // directly if preview metadata arrives after the first snapshot.
    p.askReply.optionsOnly = optionsOnly;
    p.askReply.input.parentNode.hidden = optionsOnly;
    p.askReply.button.disabled = p.askReply.pending || !!p.askReply.status;
    return h('div.ask-free', attrs);
  }
  clearAskReply(p);
  p.askDraft = { id: questionID, value: '', focused: false, start: 0, end: 0 };
  const ime = createImeGuard();
  const reply = p.askReply = { scope, ime, pending: false, status, optionsOnly };
  const isCurrent = () => !p.disposed && p.askReply === reply && p.agent?.state === 'waiting' && askReplyScope(p.agent) === scope;
  const keep = () => {
    if (!isCurrent()) return;
    const draft = p.askDraft;
    draft.value = input.value; draft.start = input.selectionStart; draft.end = input.selectionEnd;
  };
  const input = h('input.text.ask-reply', { type: 'text', placeholder: '回复…（Enter 发送）', 'aria-label': '回复这个问题', spellcheck: 'false',
    oninput: keep, onselect: keep, onkeyup: keep, onclick: keep, onfocus: () => { if (isCurrent()) p.askDraft.focused = true; }, onblur: () => { if (isCurrent() && !p.rendering) p.askDraft.focused = false; },
    onkeydown: (e) => { e.stopPropagation(); if (ime.ownsKeyDown(e)) return; if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); go(); } } });
  const btn = h('button.btn.sm', { type: 'button', onclick: () => go() }, '回复');
  btn.disabled = !!status;
  Object.assign(reply, { input, button: btn, unbindIme: bindImeGuard(input, ime) });
  async function go() {
    const text = input.value;
    if (!isCurrent() || reply.optionsOnly || !text.trim()) return;
    const draft = p.askDraft;
    const ok = await answerAsk(p.agent, text, p);
    // A member view can unmount the same input while this answer is pending.
    // Apply the receipt to its own draft and focus only the mounted reply.
    if (ok && isCurrent() && p.body.isConnected && p.askDraft === draft && draft.id === questionID && draft.value === text && input.value === text) {
      draft.value = ''; draft.focused = false; input.value = '';
      if (input.isConnected && p.selected === null && !(a.ask?.count > 1)) {
        p.close(false);
        focusTerminal(a.terminal);
      }
    }
  }
  return h('div.ask-free', attrs, input, btn);
}

// v1.22 Agent 用量卡片: context/window, compactions, prompt-cache hits and the
// account's 5-hour window. A field the CLI did not report is a placeholder.
function usageBlock(u) {
  if (!u) return null;
  const m = usageMetrics(u);
  const row = (label, value, warn, title) => h('div.ur', h('span.k', label), h('span.v' + (warn ? '.warn' : ''), { title: title || undefined }, value));
  const meter = ctxMeter();
  paintCtxMeter(meter, m.percent, m.contextLevel);
  const context = m.percent === null
    ? (m.context ? `${m.context}${m.contextEstimate ? `（${m.contextEstimateLabel}）` : ''}` : '—')
    : `${m.context || '?'} / ${m.window || '?'} · ${m.percent}%`;
  const cache = m.cacheHit === null ? '' : `${m.cacheHit}%${m.cacheCold ? ' · 未预热' : ''}${cacheExpiryNote(u)}`;
  const cacheTitle = m.cacheHit === null ? m.missingWhy : u?.cache ? `请求 ${u.cache.requests || 0} 次，未命中 ${u.cache.misses || 0} 次${u.cache.missCause ? '，最近原因：' + u.cache.missCause : ''}${m.cacheNote ? '，' + m.cacheNote : ''}` : '';
  return h('div.dr-usage', { role: 'group', 'aria-label': usageText(u) },
    h('div.sec', '用量'),
    h('div.ug',
      m.model === null ? null : row('模型', m.model),
      m.percent === null && !m.context ? null : row('上下文', [context, meter], m.contextWarn, m.contextEstimateNote || undefined),
      m.compactions ? row('压缩', `${m.compactions} 次`) : null,
      cache ? row('缓存命中', cache, false, cacheTitle) : null,
      m.fiveHour === null ? null : row('5 小时额度', m.fiveHourText, m.fiveHourWarn, m.fiveHourTitle),
      m.sevenDay === null ? null : row('7 天额度', m.sevenDayText, m.sevenDayWarn, m.sevenDayTitle),
      recacheNote(u?.recache) ? row('恢复', recacheNote(u.recache), u.recache.expired === true, 'Claude Code 恢复会话时报告的闲置时长和重新缓存估算') : null));
}
// v1.22 卡住检测: an open tool call shows what runs and for how long (a sleep
// counts down); past stuckAt (ten minutes, or the time the call declared plus
// a minute), or after ten minutes of silence, it is 「疑似卡住」; the same action
// failing again and again is 「疑似原地打转」 (FT7-03). No notification.
function stuckBlock(a) {
  const now = Date.now();
  const who = a.stuck?.agent || a.busy?.agent;
  const prefix = who ? `${who}：` : '';
  if (isStuck(a, now)) {
    const text = (t) => prefix + (a.stuck?.suspected ? stuckText(a.stuck, t, a.busy) : busyText(a.busy, t));
    const since = a.stuck?.since || a.busy?.since;
    const block = h('div.dr-stuck', { role: 'status', title: a.busy?.tool || '' }, icon('warn'),
      liveStatus(h('span', text(now)), since, text));
    return a.stuck?.reason === 'loop' ? h('div.dr-loop', block, loopActions(a)) : block;
  }
  if (a.busy) {
    return h('div.dr-busy', { role: 'status', title: a.busy.tool || '' }, icon('bolt'),
      liveStatus(h('span', prefix + busyText(a.busy, now)), a.busy.since, (t) => prefix + busyText(a.busy, t)));
  }
  return null;
}
// FT100-05: the 「模型不可用」 card's next step, sent only on a click. Claude
// Code: 「换成 X 并续跑」 for the models other Agents of the engine run here,
// or one typed in (switchModel); Codex and 「打开 /model」 open the CLI's own
// picker through deliver(). Neither types into a dialog.
function modelBlock(a) {
  const c = modelChoices(a, [...app.agentsByWs.values()].flat());
  if (!c) return null;
  // The drawer redraws on every card change; the typed name survives it.
  const input = c.arg ? h('input.text.dr-model-id', { type: 'text', spellcheck: 'false', value: modelDrafts.get(a.run) || '', placeholder: '模型名，例如 claude-sonnet-5-5', 'aria-label': '换成的模型名',
    oninput: (e) => modelDrafts.set(a.run, e.target.value), onkeydown: (e) => { if (e.key === 'Enter' && !e.isComposing) { e.preventDefault(); typed(); } } }) : null;
  const typed = () => {
    const m = input.value.trim();
    if (!modelIdOK(m)) { toast('模型名只能是字母、数字和 . : / @ [ ] - _', 'warn'); input.focus(); return; }
    switchModel(a, m);
  };
  return h('div.dr-model', { role: 'group', 'aria-label': '换模型续接' },
    c.arg ? c.models.map((m) => h('button.btn.sm', { type: 'button', onclick: () => switchModel(a, m) }, `换成 ${m} 并续跑`)) : null,
    input, input ? h('button.btn.sm', { type: 'button', onclick: typed }, '换成并续跑') : null,
    h('button.btn.sm', { type: 'button', title: '在终端里打开 CLI 自己的模型选择，选好后点「续跑」', onclick: () => sendToAgent(a, '/model') }, '打开 /model'));
}
async function sendToAgent(a, text) {
  const hostID = a?.hostID || activeHostID();
  const wsID = a?.ws || app.wsId;
  const valid = () => hostFocused(hostID) && app.wsId === wsID;
  const { deliver } = await import('./delivery.js');
  if (!valid()) return false;
  return deliver({ run: a.run, hostID, valid, text, submit: true, source: 'model', when: 'now' });
}
// loomd types `/model X`, waits for Claude Code's own answer (it checks the
// model first; a paste before that answer is lost), then claims 续跑.
const switchingModels = new Set();
async function switchModel(a, model) {
  const hostID = a?.hostID || activeHostID();
  const wsID = a?.ws || app.wsId;
  const key = `${hostID}\0${a.run}`;
  if (switchingModels.has(key)) return;
  switchingModels.add(key);
  const intent = typeof navigationIntent === 'function' ? navigationIntent() : () => true;
  toast(`正在换成 ${model}…`);
  try {
    const r = await apiFor(hostID).switchModel(a.run, model);
    if (!r.switched) toast(r.message || `没有换成 ${model}`, 'warn');
    else if (r.resume?.sent) {
      toast(`已换成 ${model} 并发送续跑`, 'ok');
      if (intent() && hostFocused(hostID) && app.wsId === wsID) {
        if (typeof inspector !== 'undefined' && inspector?.run === a.run) inspector.close(false);
        focusTerminal(a.terminal);
      }
    } else toast(`已换成 ${model}；续跑没有发送${r.resume?.message ? '：' + r.resume.message : ''}`, 'warn');
  } catch (e) { toastError('换模型失败：', e); }
  finally { switchingModels.delete(key); }
}

// FT129-01: 「疑似原地打转」 shows what the failures said and puts a sentence
// to stop and think in the Agent's composer (never sent by itself; when it
// runs, sending goes through the usual 插话/排队 delivery).
function loopActions(a) {
  const recent = loopRecent(a.stuck);
  const clock = (t) => (t === null ? '' : whenText(t, new Date(), { seconds: true }));
  const list = h('ul.dr-loop-recent', { hidden: true, 'aria-label': '最近几次失败' },
    recent.map((r) => h('li', r.at === null ? null : h('span.dr-loop-at', clock(r.at)), h('code', r.error))));
  const show = h('button.btn.sm', { type: 'button', 'aria-expanded': 'false', disabled: !recent.length || undefined,
    onclick: (e) => { list.hidden = !list.hidden; e.currentTarget.setAttribute('aria-expanded', String(!list.hidden)); } }, '看这几次失败');
  const nudge = h('button.btn.sm', { type: 'button', title: '把一句纠偏的话放进它的输入框，你改好再发',
    onclick: () => {
      // delivery.js owns the composer (and imports this module): ask it by event.
      const hostID = a.hostID || activeHostID();
      if (a.terminal && typeof inspector !== 'undefined' && inspector?.run === a.run && typeof paneOf === 'function' && paneOf(a.terminal, hostID)) {
        inspector.close(false);
        if (typeof focusTerminal === 'function') focusTerminal(a.terminal);
      }
      let placed = false;
      if (a.terminal) bus.emit('draft-insert', { terminal: a.terminal, hostID, text: loopNudge(a.stuck), done: (ok) => { placed = ok; } });
      if (!placed) toast('这个 Agent 的终端不在当前页面', 'warn');
    } }, '让它停下来想想…');
  return h('div.dr-loop-acts', h('div.dr-loop-btns', show, nudge), list);
}
// The error card's 「续跑」: loomd types its sentence for the error once
// (resumeText: when and why, FT100-04), by user click. With the quota
// exhausted and its reset known, 「重置后续跑」 schedules that sentence for
// just after the reset (AG-10, FT23-02). FT21-02: and 「换 CLI 接着做…」,
// which also works once the CLI has exited.
function resumeRow(a) {
  if (a.state !== 'error' && a.status !== 'error') return null;
  const alive = terminalAlive(a.terminal);
  const sw = switchAction(a);
  if (!alive && !sw) return null;
  const auto = autoResumeNote(a);
  // With 「出错后自动续跑」 on, loomd continues it once after the reset
  // itself (FT154-01): no second one scheduled on top.
  const at = alive && a.quota && !app.settings.autoResume ? laterChoices(Date.now(), usageResetAt(a.usage))[2].at : null;
  return h('div.dr-resume',
    alive ? h('button.btn.sm', { type: 'button', title: a.resumeText || '向这个 Agent 发送续跑', onclick: () => resume(a) }, icon('refresh'), '续跑') : null,
    at ? h('button.btn.sm.dr-resume-later', { type: 'button', title: `额度重置后（${laterText(at)}）自动发送续跑；可在排队消息里取消`, onclick: () => resumeAfterReset(a, at) }, '重置后续跑') : null,
    sw ? h('button.btn.sm', { type: 'button', title: '用另一个 CLI 接着做：原会话记录按需读取', onclick: sw.run }, icon('branch'), sw.label) : null,
    alive ? h('span.hint', auto?.text || (a.quota ? quotaNote(a.usage) : '写明何时、因何中断')) : null);
}
async function resumeAfterReset(a, at) {
  const hostID = a?.hostID || (typeof activeHostID === 'function' ? activeHostID() : 'self');
  const wsID = a?.ws || (typeof app !== 'undefined' ? app.wsId : undefined);
  const busy = resumeAfterReset._busy ||= new Set();
  const key = `${hostID}\0${a.run}`;
  if (busy.has(key)) return;
  busy.add(key);
  try {
    const hostApi = typeof apiFor === 'function' ? apiFor(hostID) : api;
    const receipt = await hostApi.enqueue(a.run, { text: a.resumeText || '继续', submit: true, source: 'composer', notBefore: new Date(at).toISOString() });
    toast(receipt.item?.native ? nativeLabel(receipt.item) : isDeliveryUnknown(receipt) ? UNKNOWN_DELIVERY_MESSAGE : `已定时：${laterText(at)}续跑`);
    if (typeof hostFocused !== 'function' || (hostFocused(hostID) && (typeof app === 'undefined' || app.wsId === wsID))) bus.emit('agents-changed');
  } catch (e) { toastError('定时续跑失败：', e); }
  finally { busy.delete(key); }
}
// FT84-01: files in the run's checkout first, the rest under 检出外. A file
// HEAD has opens as a diff (照旧); a new file or one outside any repository
// opens as itself, Markdown as the editor's preview.
function changesList(a, changes, cwd, ctx = contextOfRun(a.run)) {
  const box = h('div', h('div.sec', '改动', h('span.count-pill', String(changes.length))));
  const { inside, outside } = splitChanges(changes.slice(0, 50));
  for (const ch of inside) box.append(changeRow(a, ch, ctx, refPath(ch.path, cwd)));
  if (outside.length) {
    box.append(h('div.ch-group', { role: 'heading', 'aria-level': '4' }, '检出外', h('span.count-pill', String(outside.length))));
    for (const ch of outside) box.append(changeRow(a, ch, ctx, shortPath(ch.path)));
  }
  return box;
}
export function openChange(ch, ctx, terminal) {
  const action = openAction(ch);
  if (action === 'diff') bus.emit('code-diff', { ctx, path: ch.path });
  // A document opens in Argo's own preview tab; VS Code stays an explicit
  // menu choice on the path, never the default for a conversation's file.
  else if (action === 'markdown') {
    const intent = navigationIntent();
    closeDrawer(false);
    const file = { hostID: activeHostID(), ws: app.wsId, ctx: agentContext(app.ws, ch.path, ctx), path: ch.path, terminal };
    import('./file-links.js').then((m) => m.openLocalPath(file, { intent }), (e) => toastError('打开文件失败：', e));
  }
  else { closeDrawer(false); bus.emit('open-path', { ctx, path: ch.path, terminal }); }
}
function changeRow(a, ch, ctx, rel) {
  const action = openAction(ch);
  const saved = savedNote(ch); // FT50-02
  const what = action === 'diff' ? '点击查看 diff' : action === 'markdown' ? '点击打开 Markdown 预览' : '点击打开文件';
  const go = () => openChange(ch, ctx, a.terminal);
  const row = h('div.list-row', {
    draggable: true, 'data-loom-path': ch.path, 'data-loom-terminal': a.terminal, 'data-open': action, 'data-key': 'file:' + ch.path,
    tabindex: '0', role: 'button', title: `${ch.path}\n${what}；拖到另一台主机窗口发送文件`, 'aria-label': `${action === 'diff' ? '查看' : '打开'} ${rel} ${action === 'diff' ? '的 diff' : ''}`.trim(),
    onclick: go, onkeydown: (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); go(); } },
  }, icon(action === 'diff' ? 'diff' : 'files'), h('span.nm', basename(ch.path)), h('span.sub', rel.includes('/') ? rel.slice(0, rel.lastIndexOf('/')) : ''),
    ch.added ? h('span.plus', '+' + ch.added) : null, ch.removed ? h('span.minus', '−' + ch.removed) : null,
    saved ? h('span.ch-saved', { title: saved.title }, saved.tag) : null);
  if (ch.head !== true) return row;
  return h('div.ch-line', row, h('button.btn.sm.ch-diff', { type: 'button', title: `对比 HEAD：${ch.path}`, onclick: () => bus.emit('code-diff', { ctx, path: ch.path }) }, '对比 HEAD'));
}

// FT87-01: the run's commits from its checkout's HEAD reflog. A click offers
// copying the full id and a refs-mode review of that one commit.
// FT175-01: a lead at a workspace root has its commits per repository it
// worked in (c.groups), each under a header with the repository's name.
function commitsList(a, d) {
  const c = d?.commits;
  const groups = c?.groups?.length ? c.groups : c ? [c] : [];
  const total = groups.reduce((n, g) => n + (g.items?.length || 0), 0);
  if (!groups.some((g) => g.items?.length || g.error || g.earlier)) return null;
  const box = h('div', { role: 'group', 'aria-label': '本趟提交' }, h('div.sec', '提交', h('span.count-pill', String(total))));
  for (const g of groups) commitRows(box, a, g, c.groups?.length ? g.name || g.repo : '');
  return box;
}
function commitRows(box, a, c, header) {
  if (header) box.append(h('div.sub.cm-group', { title: c.repo }, header));
  if (c.error) box.append(h('div.sub', { role: 'status' }, '提交记录读取失败：' + c.error));
  // A workspace-root Agent's directory may be no context: review where the user is (as 审阅改动).
  const ctx = contextOfRun(a.run) || app.ui.ctx;
  for (const cm of c.items || []) {
    const tag = actionTag(cm), note = ownerNote(cm);
    const open = (e) => commitMenu(cm, c.repo, ctx, e.currentTarget);
    box.append(h('div.list-row.cm-row', {
      tabindex: '0', role: 'button', 'aria-haspopup': 'menu', title: commitTitle(cm), 'aria-label': `提交 ${shortSHA(cm.sha)} ${cm.subject || ''}${tag ? '，' + tag : ''}${note ? '，' + note : ''}`,
      onclick: open, onkeydown: (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); open(e); } },
    }, h('span.cm-sha', shortSHA(cm.sha)), h('span.sub', cm.subject || ''),
      tag ? h('span.cm-tag', tag) : null, note ? h('span.cm-tag.warn', note) : null,
      timeTag(cm.at, { cls: '.cm-at' })));
  }
  // BG135-02: the oldest commits come last; say where the read stopped.
  if (c.earlier) box.append(h('div.sub.cm-earlier', { role: 'note' }, '更早的提交未计入：只读了最近 200 条 reflog'));
}
function commitMenu(cm, repo, ctx, anchor) {
  const r = anchor.getBoundingClientRect();
  const refs = reviewRefs(cm);
  contextMenu(r.left, r.bottom + 2, [
    { label: '复制完整提交号', icon: 'copy', onClick: () => copyText(cm.sha, '已复制提交号') },
    { label: '审阅这个提交', icon: 'diff', disabled: !refs, title: refs ? `${refs.base} → ${refs.head}` : '首个提交没有父提交可对比',
      onClick: () => bus.emit('commit-review', { ctx, repo, ...refs }) },
  ].filter(Boolean), { anchor, label: `提交 ${shortSHA(cm.sha)}` });
}
bus.on('agents-changed', () => app.wsId && refreshWs(app.wsId));
bus.on('agent-reset', (run) => resetState(run));


// ---------- v1.45 取消自动续跑 ----------
// The command targets the Agent the user is on: the context's most recently
// focused Agent terminal, the same rule as the composer (delivery.js
// focusedAgentPane). It used to take the first visible Agent pane, so with
// two Agents side by side it stopped the wrong one (AG-08). It stops the
// plan continuation for that run only and says which run.
function focusedAgentTarget() {
  const fp = focusedPane();
  if (fp?.kind === 'terminal' && fp.agent?.run && fp.info?.alive !== false) {
    const hostID = fp.hostID || activeHostID();
    const wsID = fp.ws || app.wsId;
    const card = (wsID && app.agentsByWs.bound(hostID).get(wsID)?.find((a) => a.run === fp.agent.run)) || fp.card?.() || fp.agent;
    return card ? { card, run: fp.agent.run, hostID, wsID } : null;
  }
  const t = targetTerminal(app.ui.ctx);
  const run = t && paneOf(t.id)?.agent?.run;
  const card = (run && app.agents.get(run)) || null;
  return card ? { card, run, hostID: activeHostID(), wsID: app.wsId } : null;
}
function focusedAgentCard() {
  return focusedAgentTarget()?.card || null;
}
register('cancelAutoContinue', {
  title: '取消自动续跑', icon: 'x', category: 'Agent',
  enabled: () => !!focusedAgentTarget(),
  run: async () => {
    const target = focusedAgentTarget();
    if (!target) return false;
    const { card: a, run, hostID, wsID } = target;
    try {
      const v = await apiFor(hostID).cancelAgentContinue(run);
      const live = (wsID && app.agentsByWs.bound(hostID).get(wsID)?.find((x) => x.run === run))
        || (hostFocused(hostID) ? app.agents.get(run) : null) || a;
      if (live) live.continue = v;
      if (hostFocused(hostID)) bus.emit('agents', { wsID, hostID });
      else bus.emit('agents-host', { hostID, wsID });
      toast(`已取消「${live?.title || a.title || cliLabel(live?.profile || a.profile)}」的自动续跑`);
    } catch (e) { toastError('取消失败：', e); }
    return true;
  },
});
