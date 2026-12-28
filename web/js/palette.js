// Context switcher (Cmd+K outside VS Code / Ctrl+Cmd+K, command id
// `switchContext`, docs/api.md v1.3): fuzzy over project / workspace / repo /
// task names and branches, recently used first. Typing ">" turns it into
// the command palette (Cmd+Shift+P): every command plus every setting (IA-01),
// matched on titles and keywords (command-meta.js). A command that cannot run
// right now is listed dimmed; choosing it keeps the palette open and says
// why in one line.
import { h, icon, highlight, store, bus } from './util.js';
import { app } from './state.js';
import { switcherContexts, searchContexts, rankSwitcher, switcherKey, CTX_MRU_KEY, contextLabel, contextRoots } from './contexts.js';
import { all as allCommands, run as runCommand, displayKeyOf } from './commands.js';
import { KEYWORDS, whyText, matchEntry } from './command-meta.js';
import { settingCommands } from './settings.js';
import { newDot } from './whats-new.js';
import { commandPrefix, initialSelection, orderCommandRows, pushRecent, workspaceMatches } from './palette-model.js';
import { currentTree, agentTerminals } from './sidebar.js';
import { statusEl, floatingTerminalState, recentTerminals, currentTerminalId } from './terminals.js';
import { recentTerminalRows } from './switcher-agents.js';
import { activeHostID } from './host-client.js';
import * as hostClient from './host-client.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { deferRender } from './press.js';
import { activeSlot } from './host-storage.js';
import { shortcutList } from './shortcuts-model.js';
import { captureFocusTarget, restoreFocus } from './focus.js';
import { registerDialog } from './ui.js';

export function switcherPreview(pv) {
  if (!pv || (!pv.hint && !pv.text && !pv.meta)) return null;
  const title = pv.full || pv.text || pv.hintFull || pv.hint || pv.meta || '';
  return h('span.p-preview', { title: title || undefined, dataset: { kind: pv.kind || '' } },
    pv.hint ? h('span.p-preview-hint', { title: pv.hintFull || pv.hint }, pv.hint) : null,
    pv.text ? h('span.p-preview-text', { title: pv.full || pv.text }, pv.text) : null,
    pv.meta ? h('span.p-preview-meta', { dataset: { unread: pv.unreadReplies > 0 ? '1' : '0' } }, pv.meta) : null);
}

let open = null;
let pick = () => {};
export const setPicker = (fn) => { pick = fn; };
// Same switch as picking a context here, for other entries (FT9-03 PSM links).
export const pickContext = (wsId, ctx) => pick(wsId, ctx);

// WebKit can replay mousemove after replacing the row under a resting mouse.
// Track pointer coordinates as primitives (zero allocations on mousemove).
let pointerX = NaN;
let pointerY = NaN;
let pointerSeq = 0;
document.addEventListener('mousemove', (e) => {
  if (pointerX !== e.clientX || pointerY !== e.clientY) {
    pointerX = e.clientX;
    pointerY = e.clientY;
    pointerSeq++;
  }
}, true);

// Extra candidate providers (docs/api.md v1.22): modules such as the service lookup
// catalog append their own entries to the context switcher. A provider is
// called with {q, workspaces, wsId, checkTarget, workspaceLabel} and returns palette items
// ({aria, render, run, id?, group?, why?, check?}) or a promise of them; async results are dropped when
// the query changed or the palette closed. Providers filter by q themselves;
// workspaceLabel(ws) reuses workspace-search labels for duplicate workspace names.
const contextProviders = [];
export function addContextProvider(fn) {
  if (typeof fn === 'function' && !contextProviders.includes(fn)) contextProviders.push(fn);
}

// The borrowed pane stays reachable from ⌘K after its source workspace is
// left; choosing it reveals the floating view without switching workspaces.
addContextProvider(({ q }) => {
  const state = floatingTerminalState();
  const label = '浮动终端 · ' + (state?.ctx?.replace(/^root:/, '') || '');
  if (!state || !matchEntry(q, label, 'floating terminal 浮层 悬浮', 'floatingTerminal')) return [];
  return [{ aria: label, render: () => [icon('terminal'), h('span.base', label)], run: () => runCommand('showFloatingTerminal') }];
});

const MRU_KEY = () => activeSlot(CTX_MRU_KEY);
// The recently used contexts, newest first (`<wsId>|<ctx>`); FT58-02 reads it.
export const recentContexts = () => store.get(MRU_KEY(), []);
export function touchMru(wsId, ctx) {
  if (!wsId || !ctx) return;
  const k = `${wsId}|${ctx}`;
  store.set(MRU_KEY(), [k, ...store.get(MRU_KEY(), []).filter((x) => x !== k)].slice(0, 50));
}
// WOW-05: the commands last run from this palette, newest first.
export const CMD_RECENT_KEY = 'loom.cmdRecent';
const KIND_ICON = { main: 'repo', repo: 'repo', task: 'task', worktree: 'worktree' };
const LIMIT = 80;

export function openPalette(mode = 'contexts', initial = '') {
  const prefix = mode === 'commands' || mode === 'shortcuts' ? '>' : '';
  if (open) { open.setShortcuts(mode === 'shortcuts'); open.input.value = prefix + initial; open.update(); open.input.focus(); return true; }
  // FT8-01: 「键盘快捷键」 is the command list narrowed to commands with a key.
  let shortcutsOnly = mode === 'shortcuts';
  const listId = 'pal-list';
  const input = h('input', { type: 'text', role: 'combobox', 'aria-expanded': 'true', 'aria-controls': listId, 'aria-autocomplete': 'list', spellcheck: 'false', 'aria-label': '切换上下文' });
  const ime = createImeGuard();
  bindImeGuard(input, ime);
  const ul = h('ul', { id: listId, role: 'listbox', 'aria-label': '结果' });
  const why = h('div.p-why', { id: 'pal-why', role: 'status', 'aria-live': 'polite', hidden: true });
  const moreEl = h('span.p-more', { role: 'status' });
  const foot = h('div.p-foot', h('span', h('kbd', '↑↓'), ' 选择'), h('span', h('kbd', '↵'), ' 打开'), h('span', h('kbd', '>'), ' 命令'), h('span', h('kbd', 'Esc'), ' 关闭'), moreEl);
  const prev = document.activeElement;
  const prevTarget = captureFocusTarget(prev);
  let items = [];
  let baseItems = [];
  let extraItems = [];
  let sel = 0;
  let optionEls = [];
  let markedSel = -1;
  let selectionReason = '';
  let selectionToRestore = null;
  let keyboardPointer = pointerSeq;
  let hidden = 0; // context matches beyond LIMIT
  let updateSeq = 0; // drops async provider results from an older query
  let emptyContextState = null; // cached base context rows for empty-query recent-terminal refreshes
  let recentTimer = null;
  let recentGen = 0;
  const unwatch = [];
  function cancelRecentRefresh() {
    recentGen++;
    if (recentTimer?.kind === 'raf' && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(recentTimer.id);
    recentTimer = null;
  }
  // The switcher rows of each workspace, built once per palette and reused
  // while the user types (U154: 400 checkouts). A changed workspace is a new
  // object in app.workspaces, so it is rebuilt.
  const rowsOf = new Map();
  const back = h('div.backdrop', { 'data-native-overlay': true, onmousedown: (e) => { if (e.target === back) close(); } },
    h('div.palette', { role: 'dialog', 'aria-modal': 'true', 'aria-label': '切换上下文' }, h('div.pinput', icon('search'), input), ul, why, foot));
  function close(restore = true) {
    if (open?.input !== input) return;
    updateSeq++;
    for (const off of unwatch) off();
    dialog.remove();
    back.remove();
    open = null;
    document.removeEventListener('keydown', onKey, true);
    if (restore) restoreFocus(prev, prevTarget);
  }
  function paint() {
    if (!open) return;
    // An async context provider can repaint the result list while the user is
    // pressing a result; rebuild after that click rather than under it.
    if (deferRender(paint)) return;
    ul.textContent = '';
    moreEl.textContent = hidden ? `还有 ${hidden} 个结果，继续输入缩小范围` : '';
    if (!items.length) {
      optionEls = [];
      markedSel = -1;
      ul.append(h('li.none', { role: 'presentation' }, commandPrefix(input.value).command ? '没有匹配的命令' : '没有匹配的项目、工作区、仓库、任务或分支'));
      input.removeAttribute('aria-activedescendant');
      why.hidden = !selectionReason;
      why.textContent = selectionReason;
      return;
    }
    // Provider rows may carry a `group` (UX-C02: the workspace of an Agent):
    // a non-selectable heading starts each group.
    const frag = typeof document.createDocumentFragment === 'function' ? document.createDocumentFragment() : null;
    const nodes = frag ? null : [];
    const pushNode = (node) => { if (frag) frag.append(node); else nodes.push(node); };
    const nextOptions = [];
    let group = null;
    items.forEach((it, i) => {
      if (it.group && it.group !== group) pushNode(h('li.p-group', { role: 'presentation' }, it.group));
      group = it.group || null;
      const li = h('li', { role: 'option', id: 'pal-' + i, 'aria-selected': i === sel ? 'true' : 'false', 'aria-label': it.aria,
        'aria-disabled': it.why ? 'true' : undefined, 'aria-describedby': it.why ? 'pal-why' : undefined,
        onmousemove: () => {
          if (keyboardPointer === pointerSeq) return;
          keyboardPointer = -1;
          if (sel !== i) { selectionToRestore = null; selectionReason = ''; sel = i; mark(); }
        }, onclick: () => choose(it) }, it.render(it));
      nextOptions.push(li);
      pushNode(li);
    });
    if (frag) ul.append(frag);
    else ul.append(...nodes);
    optionEls = nextOptions;
    markedSel = sel >= 0 && sel < optionEls.length ? sel : -1;
    mark();
  }
  function mark(scroll = false) {
    if (markedSel !== sel) {
      optionEls[markedSel]?.setAttribute('aria-selected', 'false');
      optionEls[sel]?.setAttribute('aria-selected', 'true');
      markedSel = sel >= 0 && sel < optionEls.length ? sel : -1;
    }
    if (items[sel]) input.setAttribute('aria-activedescendant', 'pal-' + sel);
    else input.removeAttribute('aria-activedescendant');
    if (scroll) optionEls[sel]?.scrollIntoView({ block: 'nearest' });
    const reason = items[sel]?.why || selectionReason;
    why.hidden = !reason;
    why.textContent = reason;
  }
  function choose(target) {
    if (open?.input !== input) return;
    // A click owns the item it rendered; a deferred repaint must not make the
    // same click run a different row that arrived while the button was down.
    const it = typeof target === 'number' ? items[target] : target;
    if (!it) return;
    selectionToRestore = null;
    if (it.check) it.why = it.check();
    if (it.why) {
      // Not runnable now: stay, select it and say why (re-announced).
      sel = items.indexOf(it);
      if (sel < 0) { selectionToRestore = it.id || null; selectionReason = it.why; }
      why.textContent = '';
      paint();
      return;
    }
    // Restore the opener before running the action so a successor dialog,
    // including one opened after an await, captures its return target.
    // An action that navigates then gives focus to its own destination.
    close();
    it.run();
  }
  function refreshItems() {
    items = [...baseItems, ...extraItems];
    // A provider can arrive after the base rows. Until the same target is
    // present, Enter must not act on whichever row now occupies its index.
    if (selectionToRestore) {
      sel = items.findIndex(it => it.id === selectionToRestore);
      if (sel >= 0) { selectionToRestore = null; selectionReason = ''; }
    } else sel = Math.min(Math.max(-1, sel), Math.max(0, items.length - 1));
    paint();
  }
  function normalizeExtra(it) {
    if (!it) return null;
    const check = typeof it.check === 'function' ? it.check : null;
    return {
      id: typeof it.id === 'string' ? it.id : '',
      aria: typeof it.aria === 'string' ? it.aria : '',
      group: typeof it.group === 'string' ? it.group : '',
      // A row that cannot run says why and keeps the palette open (FT78-01).
      why: check ? check() : typeof it.why === 'string' ? it.why : '',
      check,
      render: typeof it.render === 'function' ? it.render : () => it.text || '',
      run: typeof it.run === 'function' ? it.run : () => {},
    };
  }
  function addExtras(list) {
    if (!Array.isArray(list) || !list.length) return;
    const added = list.map(normalizeExtra).filter(Boolean);
    if (!added.length) return;
    extraItems = [...extraItems, ...added];
    refreshItems();
  }
  function workspaceWhy(hostID, id, ctx, roots, terminal, run, summaryOnly) {
    if (hostID !== activeHostID()) return '主机已切换，请重新打开搜索';
    const host = hostClient.hostDirectory().get(hostID);
    if (!host) return '主机已不可用，请先连接';
    if (host.state === 'offline') return '主机离线，连接后再试';
    const onHost = (row) => !row.hostID || row.hostID === hostID;
    const ws = app.workspaces.find((w) => w.id === id && onHost(w));
    if (!ws || !app.projects.some((p) => p.id === ws.projectId && onHost(p))) return '工作区已删除或不再可用，请重新搜索';
    if (ctx) {
      const current = contextRoots(ws, ctx);
      if (!current.length || current.length !== roots.length || roots.some(path => !current.includes(path))) return '仓库或任务目录已变化，请重新搜索';
    }
    if (terminal) {
      const terminals = agentTerminals();
      const [live] = recentTerminalRows({ recent: [{ hostID, id: terminal, ws: id }], hostID,
        workspaces: app.workspaces, agentsByWs: app.agentsByWs, terminals });
      // Agent summaries can precede the terminal list. Only a row created
      // without that record may still use its same owning run as evidence.
      const current = live || (summaryOnly && !terminals.some(t => t.id === terminal)
        ? (app.agentsByWs.get(id) || []).find(a => a.run === run && a.terminal === terminal && onHost(a) && (!a.ws || a.ws === id)) : null);
      if (!current || (current.context || null) !== ctx || (run && current.run !== run)) return '终端已关闭或位置已变化，请重新搜索';
    }
    return '';
  }
  function buildRecentRows(ctxState) {
    const { hostID, checkTarget, onHostWsById, initialWorkspaceWhy, getHostWhy } = ctxState;
    const recent = recentTerminalRows({
      recent: recentTerminals(hostID), hostID, workspaces: app.workspaces,
      agentsByWs: app.agentsByWs, terminals: agentTerminals(), current: currentTerminalId(),
    });
    if (!recent.length) return [];
    return recent.map((r) => {
      const ctx = r.context || null;
      const ws = onHostWsById.get(r.ws) || null;
      const roots = contextRoots(ws, ctx);
      const check = checkTarget(r.ws, ctx, roots, r.terminal, r.run);
      const ctxName = r.context && ws ? contextLabel(ws, r.context)?.name : '';
      const pv = r.preview || null;
      const extra = [pv?.hintFull ? `最近任务 ${pv.hintFull}` : '', pv?.full || pv?.text || '', pv?.meta || ''].filter(Boolean);
      return {
        id: `recent:${r.terminal}`, group: '最近终端与 Agent',
        why: ws ? initialWorkspaceWhy(ws, ctx, roots) : (getHostWhy() || '工作区已删除或不再可用，请重新搜索'),
        check,
        aria: [`${r.title}，${r.kind === 'agent' ? 'Agent' : '终端'}，${r.group}${r.stateText ? '，' + r.stateText : ''}`, ...extra].filter(Boolean).join('，'),
        render: () => {
          const sub = switcherPreview(pv);
          return [icon(r.kind === 'agent' ? 'agents' : 'terminal'),
            h('span.p-main',
              h('span.p-head',
                h('span.base', r.title),
                h('span.dir', { title: r.cwd || undefined }, [r.group, ctxName, r.stateText].filter(Boolean).join(' · ')),
                r.status ? statusEl(r.status, { sm: true }) : null),
              sub)];
        },
        run: () => pick(r.ws, ctx, { hostID: r.hostID, terminal: r.terminal, requireAlive: true }),
      };
    });
  }
  function updateContexts(q, keep = null) {
    cancelRecentRefresh();
    emptyContextState = null;
    const seq = ++updateSeq;
    selectionToRestore = keep;
    selectionReason = !keep ? '' : keep.startsWith('recent:') ? '终端列表已更新，请重新选择'
      : keep.startsWith('workspace:') ? '工作区名称或列表已更新，请重新选择' : '搜索结果已更新，请重新选择';
    const hostID = activeHostID();
    const mru = store.get(MRU_KEY(), []);
    let cachedTerminals = null;
    const checkTarget = (id, ctx, roots, terminal, run) => {
      const summaryOnly = run && !(cachedTerminals || (cachedTerminals = agentTerminals())).some(t => t.id === terminal);
      return () => seq === updateSeq
        ? workspaceWhy(hostID, id, ctx, roots, terminal, run, summaryOnly) : '搜索结果已更新，请重新选择';
    };
    let all = [];
    for (const ws of app.workspaces) {
      if (ws.hostID && ws.hostID !== hostID) continue;
      // 「更早」 (D65) only when the user types: browsing shows active work.
      const key = ws.id + (q ? '|q' : '');
      let hit = rowsOf.get(key);
      if (!hit || hit.ws !== ws) rowsOf.set(key, hit = { ws, list: switcherContexts(currentTree(ws, { includeRetired: true }), { earlier: !!q }) });
      const list = hit.list;
      if (!q) {
        for (let i = 0; i < list.length; i++) all.push({ it: list[i], score: 0, pos: [], ws });
      } else {
        for (const r of searchContexts(list, q, { sort: false })) all.push({ ...r, ws });
      }
    }
    all = rankSwitcher(all, { q, mru, wsId: app.wsId });
    hidden = Math.max(0, all.length - LIMIT);
    const multi = app.workspaces.length > 1;
    const onHost = (row) => !row.hostID || row.hostID === hostID;
    const onHostWsById = new Map();
    const workspaceNames = new Map();
    for (const ws of app.workspaces) {
      workspaceNames.set(ws.name, (workspaceNames.get(ws.name) || 0) + 1);
      if (onHost(ws) && !onHostWsById.has(ws.id)) onHostWsById.set(ws.id, ws);
    }
    const projectNames = new Map();
    const projectNameCounts = new Map();
    for (const p of app.projects) {
      if (!onHost(p)) continue;
      projectNames.set(p.id, p.name);
      projectNameCounts.set(p.name, (projectNameCounts.get(p.name) || 0) + 1);
    }
    const workspaceLabelCache = new Map();
    const workspaceLabel = (ws) => {
      if (workspaceLabelCache.has(ws)) return workspaceLabelCache.get(ws);
      let label;
      if (workspaceNames.get(ws.name) <= 1) {
        label = ws.name;
      } else {
        const projectName = projectNames.get(ws.projectId);
        if (onHost(ws) && ws.name?.trim() && projectNames.has(ws.projectId)) {
          const projectLabel = projectNameCounts.get(projectName) > 1 ? `${projectName} (${ws.projectId})` : projectName;
          label = `${ws.name} · ${projectLabel}`;
        } else {
          label = `${ws.name} · ${projectName || ws.projectId}`;
        }
      }
      workspaceLabelCache.set(ws, label);
      return label;
    };
    let hostWhy;
    const getHostWhy = () => {
      if (hostWhy !== undefined) return hostWhy;
      const host = hostClient.hostDirectory().get(hostID);
      hostWhy = !host ? '主机已不可用，请先连接' : host.state === 'offline' ? '主机离线，连接后再试' : '';
      return hostWhy;
    };
    const initialWorkspaceWhy = (ws, ctx = null, roots = null) => {
      const hw = getHostWhy();
      if (hw) return hw;
      const found = onHostWsById.get(ws.id);
      if (!found || !projectNames.has(found.projectId)) return '工作区已删除或不再可用，请重新搜索';
      if (ctx) {
        if (found === ws) {
          if (!roots?.length) return '仓库或任务目录已变化，请重新搜索';
        } else {
          const current = contextRoots(found, ctx);
          if (!current.length || current.length !== roots.length || roots.some((path) => !current.includes(path))) return '仓库或任务目录已变化，请重新搜索';
        }
      }
      return '';
    };
    baseItems = all.slice(0, LIMIT).map(({ it, ws, pos, label }) => {
      const ctx = switcherKey(it, ws.id, mru);
      const roots = contextRoots(ws, ctx);
      const check = checkTarget(ws.id, ctx, roots);
      const text = label || (it.kind === 'worktree' && it.sub ? `${it.name} · ${it.sub}` : it.name);
      const cur = ws.id === app.wsId && (it.keys || [it.key]).includes(app.ui.ctx);
      const workspaceName = workspaceLabel(ws);
      const meta = [it.kind === 'task' ? it.sub : '', it.branch, multi ? workspaceName : ''].filter(Boolean).join(' · ');
      return {
        id: `context:${ws.id}:${it.key}`,
        group: q ? '仓库、任务与分支' : '',
        cur,
        why: initialWorkspaceWhy(ws, ctx, roots), check,
        aria: `${text}${meta ? '，' + meta : ''}${cur ? '，当前' : ''}${it.need ? '，等你回答' : ''}`,
        render: () => [icon(KIND_ICON[it.kind] || 'repo'), h('span.base', highlight(text, pos || [])), h('span.dir', meta + (cur ? ' · 当前' : '')),
          it.need ? h('span.needs-you', '等你回答') : it.status ? statusEl(it.status, { sm: true }) : null],
        run: () => pick(ws.id, ctx),
      };
    });
    if (q) {
      const matches = workspaceMatches(q, app.workspaces, app.projects, hostID);
      const workspaces = matches.slice(0, LIMIT).map(({ ws, label, pos }) => {
        const check = () => workspaceWhy(hostID, ws.id);
        return {
          id: `workspace:${hostID}:${ws.id}`, group: '工作区',
          aria: `工作区，${label}${ws.id === app.wsId ? '，当前工作区' : ''}`,
          why: initialWorkspaceWhy(ws), check,
          render: () => [icon('folder'), h('span.base', highlight(label, pos)), h('span.dir', ws.id === app.wsId ? '当前工作区' : '恢复上次标签')],
          run: () => pick(ws.id, null),
        };
      });
      hidden = Math.max(0, all.length + matches.length - LIMIT);
      baseItems = [...workspaces, ...baseItems].slice(0, LIMIT);
    }
    extraItems = [];
    sel = initialSelection(baseItems, q);
    if (!q) {
      const ctxItems = baseItems;
      const ctxState = { seq, hostID, contextItems: ctxItems, checkTarget, onHostWsById, initialWorkspaceWhy, getHostWhy };
      emptyContextState = ctxState;
      const rows = buildRecentRows(ctxState);
      if (rows.length) {
        // Keep the current / previous contexts and their default selection in
        // their original slots; the recent terminals stay visible just below.
        const contexts = ctxItems.map((it) => ({ ...it, group: '仓库、任务与分支' }));
        baseItems = [...contexts.slice(0, 2), ...rows, ...contexts.slice(2)];
      }
    }
    for (const provider of contextProviders) {
      if (seq !== updateSeq) return;
      let result;
      try {
        result = provider({ q, workspaces: app.workspaces, wsId: app.wsId, checkTarget, workspaceLabel });
      } catch (e) {
        console.warn('context provider', e);
        continue;
      }
      if (result && typeof result.then === 'function') {
        result.then((list) => { if (seq === updateSeq) addExtras(list); }).catch((e) => console.warn('context provider', e));
      } else if (seq === updateSeq && Array.isArray(result) && result.length) {
        for (const it of result) {
          const item = normalizeExtra(it);
          if (item) extraItems.push(item);
        }
      }
      if (seq !== updateSeq) return;
    }
    if (seq === updateSeq) refreshItems();
  }
  let commandQuery = null;
  function updateCommands(q) {
    emptyContextState = null;
    updateSeq++; // invalidate a pending provider result from the context list
    selectionToRestore = null;
    selectionReason = '';
    hidden = 0;
    // The same query again is a re-list (settings rows landing late), not
    // typing: the selected option stays selected where it moved (BG141-01).
    const keep = q === commandQuery ? items[sel]?.id : null;
    commandQuery = q;
    const rows = [];
    const list = shortcutsOnly
      ? shortcutList(allCommands()) // every key, also of a command that cannot run right now
      : allCommands().filter((c) => c.title && !(typeof c.hidden === 'function' ? c.hidden() : c.hidden) && (app.ws || !c.enabled || c.enabled())); // no workspace: only commands that can run
    for (const c of list) {
      const m = matchEntry(q, c.title, c.keywords ?? KEYWORDS[c.id], c.id);
      if (!m) continue;
      const check = () => c.enabled && !c.enabled() ? whyText(c.id, c) : '';
      const why = check();
      // FT78-01: a command that cannot run says why on its own row.
      // Under its own category heading (WOW-05) the row does not repeat it.
      rows.push({
        id: c.id, score: m.score, aria: c.title + (why ? '，现在不可用：' + why : ''), why, check, category: c.category,
        render: (it) => [icon(c.icon || 'chevron'), h('span.base', highlight(c.title, m.pos)), newDot('cmd:' + c.id),
          h('span.dir', why || [it?.group === c.category ? '' : c.category, m.via].filter(Boolean).join(' · ')), c.keys[0] ? h('span.key', h('kbd', displayKeyOf(c))) : null],
        run: () => { if (runCommand(c.id) && c.id !== 'commandPalette') store.set(CMD_RECENT_KEY, pushRecent(store.get(CMD_RECENT_KEY, []), c.id)); },
      });
    }
    // Settings only answer a query: a bare 「>」 lists the commands. The
    // page is the index (FT52-01); IA-01 adds words and the reason a
    // setting is not shown.
    if (q && !shortcutsOnly) {
      for (const c of settingCommands()) {
        const m = matchEntry(q, c.title, c.keywords);
        if (!m) continue;
        const why = c.why || '';
        rows.push({
          id: c.id, score: m.score, aria: c.title + (why ? '，现在不可用：' + why : ''), why,
          render: () => [icon('settings'), h('span.base', highlight(c.title, m.pos)), h('span.dir', why || [c.category, m.via].filter(Boolean).join(' · '))],
          run: c.run,
        });
      }
    }
    // 「键盘快捷键」 keeps shortcutList's category order until a query ranks
    // it; a bare 「>」 in the command palette gets WOW-05 recent/common groups.
    baseItems = shortcutsOnly && !q
      ? rows
      : orderCommandRows(rows, q, shortcutsOnly ? undefined : { recent: store.get(CMD_RECENT_KEY, []), noProject: !app.projects.length });
    extraItems = [];
    sel = keep ? Math.max(0, baseItems.findIndex((it) => it.id === keep)) : 0;
    refreshItems();
  }
  function update() {
    cancelRecentRefresh();
    keyboardPointer = pointerSeq;
    const p = commandPrefix(input.value);
    // FT53-01: 「》」「＞」 from a Chinese IME become 「>」 in place, caret at the end.
    if (p.fixed !== null && !ime.composing) { input.value = p.fixed; input.setSelectionRange(p.fixed.length, p.fixed.length); }
    if (p.command) { input.setAttribute('aria-label', shortcutsOnly ? '键盘快捷键' : '命令'); updateCommands(p.query); }
    else { input.setAttribute('aria-label', '切换上下文：项目、工作区、仓库、任务或分支'); updateContexts(p.query); }
  }
  function onKey(e) {
    if (!dialog.isTop()) return;
    // A CJK candidate Enter/Escape belongs to the IME, not to choose/close.
    if (ime.ownsKeyDown(e)) return;
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); close(); }
    else if (e.key === 'ArrowDown') { e.preventDefault(); keyboardPointer = pointerSeq; if (!items.length) return; selectionToRestore = null; selectionReason = ''; sel = Math.min(sel + 1, items.length - 1); mark(true); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); keyboardPointer = pointerSeq; if (!items.length) return; selectionToRestore = null; selectionReason = ''; sel = Math.max(sel - 1, 0); mark(true); }
    else if (e.key === 'Enter') { e.preventDefault(); e.stopPropagation(); choose(sel); }
    else if (e.key === 'Tab') e.preventDefault();
  }
  // FT53-02 ③: no search per pinyin letter while an IME composes; once at
  // compositionend (bindImeGuard's listener has already cleared `composing`).
  input.addEventListener('input', (e) => { if (!e.isComposing && !ime.composing) update(); });
  input.addEventListener('compositionend', () => update());
  const dialog = registerDialog({ close: () => close(), onShortcut: (id, event) => {
    if (id === 'closeTab') close();
    // Window capture already consumed a registered shortcut. Let the same
    // local handler navigate/select when that binding overlaps a palette key.
    else if (event) onKey(event);
  } });
  document.addEventListener('keydown', onKey, true);
  // Refresh only this empty-query group; typing keeps the existing search
  // order. Coalesce bursts onto one frame/microtask and update only the
  // recent-terminal slice without re-running contextProviders or re-ranking.
  const flushRecentRefresh = () => {
    if (!open || ime.composing || input.value.trim()) return;
    const selected = items[sel];
    if (selected?.check) {
      selected.why = selected.check();
      if (selected.why) { paint(); return; }
    }
    const ctxState = emptyContextState;
    if (!ctxState || ctxState.seq !== updateSeq || ctxState.hostID !== activeHostID()) {
      updateContexts('', selected?.id || selectionToRestore);
      return;
    }
    const keep = selected?.id || selectionToRestore;
    selectionToRestore = keep;
    selectionReason = !keep ? '' : keep.startsWith('recent:') ? '终端列表已更新，请重新选择'
      : keep.startsWith('workspace:') ? '工作区名称或列表已更新，请重新选择' : '搜索结果已更新，请重新选择';
    const rows = buildRecentRows(ctxState);
    const ctxItems = ctxState.contextItems;
    if (rows.length) {
      const contexts = ctxItems.map((it) => ({ ...it, group: '仓库、任务与分支' }));
      baseItems = [...contexts.slice(0, 2), ...rows, ...contexts.slice(2)];
    } else {
      baseItems = ctxItems;
    }
    refreshItems();
  };
  const refreshRecent = () => {
    if (!open || ime.composing || input.value.trim() || recentTimer) return;
    const gen = ++recentGen;
    const seq = updateSeq;
    if (typeof requestAnimationFrame === 'function') {
      const id = requestAnimationFrame(() => {
        if (recentTimer?.id === id) recentTimer = null;
        if (gen === recentGen && seq === updateSeq && open) flushRecentRefresh();
      });
      recentTimer = { kind: 'raf', id };
    } else {
      recentTimer = { kind: 'micro', gen };
      Promise.resolve().then(() => {
        if (recentTimer?.gen === gen) recentTimer = null;
        if (gen === recentGen && seq === updateSeq && open) flushRecentRefresh();
      });
    }
  };
  unwatch.push(() => { cancelRecentRefresh(); emptyContextState = null; });
  for (const event of ['agents', 'agents-changed', 'agent-terminals', 'terminal-title', 'terminals-changed']) unwatch.push(bus.on(event, refreshRecent));
  const refreshWorkspaceMatch = () => {
    emptyContextState = null;
    const p = commandPrefix(input.value);
    if (ime.composing || p.command || !p.query) return;
    const selected = items[sel];
    // Other shortcut rows keep their existing order. A selected workspace
    // retains its identity when a catalog is reordered; a removed/offline
    // choice stays disabled with its reason until the user searches again.
    if (selected?.check) {
      selected.why = selected.check();
      if (selected.why) { paint(); return; }
    } else if (items.length && !selectionToRestore) return;
    updateContexts(p.query, selected?.id || selectionToRestore);
  };
  for (const event of ['workspace-lists', 'hosts', 'link']) unwatch.push(bus.on(event, refreshWorkspaceMatch));
  unwatch.push(bus.on('workspace-updated', () => { emptyContextState = null; }));
  unwatch.push(bus.on('host', () => close(false)));
  unwatch.push(bus.on('workspace', () => close(false)));
  document.getElementById('overlays').append(back);
  input.value = prefix + initial;
  input.placeholder = '搜索项目、工作区、仓库、任务或分支；输入 > 执行命令';
  const setShortcuts = (on) => {
    shortcutsOnly = on;
    input.placeholder = on ? '键盘快捷键：输入命令名筛选' : '搜索项目、工作区、仓库、任务或分支；输入 > 执行命令';
  };
  setShortcuts(shortcutsOnly);
  open = { input, update, close, setShortcuts };
  input.focus();
  update();
  return true;
}
export const paletteOpen = () => !!open;
export const closePalette = () => { open?.close(); };
