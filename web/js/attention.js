import { attention, attentionKind } from './agentstate.js';
import { unmanagedAgents } from './manual-agents.js';
import { compareCacheExpiry } from './usage.js';

// io keeps the ordering testable without a DOM. The shell awaits this Promise,
// including page boot, workspace loading and the target agent refresh.
export async function focusAttention(target, io, intent = io.beginNavigation()) {
  if (!intent()) return false;
  // FT47-03: one notice for several failed Agents opens the overview on them.
  if (target?.view === 'errors') return io.openOverview({ only: 'error' });
  // FT74-01: several Agents that ended the same way open the overview on
  // them; a run lost on another ptyd has no terminal here and opens its
  // workspace's session library, where it can be forked.
  if (target?.view === 'exited') return io.openOverview({ only: 'exited' });
  // A later host/workspace choice wins over every awaited read or open.
  const origin = io.focusRef();
  const focus = { hostID: target?.hostID || origin.hostID, wsID: target?.ws };
  const current = () => intent() && io.stillFocused(focus);
  const atOrigin = () => intent() && io.stillFocused(origin);
  const switchToTarget = () => io.switchWorkspace(target.ws, focus.hostID, atOrigin, intent);
  if (target?.view === 'sessions') {
    if (typeof target.ws !== 'string' || !target.ws) throw new Error('Agent 定位信息不完整');
    await switchToTarget();
    if (!current()) return false;
    io.openSessions();
    return true;
  }
  // FT56-03: a race's 「都做完了」 notice opens that comparison, in the
  // workspace holding its repository when loomd named one.
  if (target && typeof target.race === 'string' && target.race) {
    if (typeof target.ws === 'string' && target.ws) {
      await switchToTarget();
      if (!current()) return false;
    }
    await io.openRace(target.race);
    return true;
  }
  // A stopped review debate with disputed items uses synthetic run "debate:<id>"
  // rather than a managed Agent run; switch to its workspace and focus its
  // terminal when present instead of querying /api/agents/debate:...
  if (target && typeof target.run === 'string' && target.run.startsWith('debate:')) {
    if (typeof target.ws !== 'string' || !target.ws || !target.run.slice('debate:'.length)) throw new Error('对抗审阅定位信息不完整');
    await switchToTarget();
    if (!current()) return false;
    if (typeof target.terminal === 'string' && target.terminal) {
      const opened = await io.focusTerminal(target.terminal, { hostID: focus.hostID, ws: target.ws, valid: current, intent, revealLatest: true });
      if (!current()) return false;
      if (!opened) throw new Error('这个 Agent 的终端已关闭');
    }
    return true;
  }
  if (!target || !['ws', 'run', 'terminal'].every((k) => typeof target[k] === 'string' && target[k])) throw new Error('Agent 定位信息不完整');
  if (target.run.startsWith('external:')) {
    const identity = JSON.parse(target.run.slice('external:'.length));
    if (!Array.isArray(identity) || identity.length !== 2 || !['claude', 'codex'].includes(identity[0]) || typeof identity[1] !== 'string' || !identity[1]) throw new Error('其他会话定位信息不完整');
    await switchToTarget();
    if (!current()) return false;
    return !!await io.openExternalSession({ engine: identity[0], id: identity[1] }) && current();
  }
  // FT149-02: a Claude background job (run 'background:["profile","id"]')
  // has no Loom run or terminal; opening it attaches it in its workspace.
  if (target.run.startsWith('background:')) {
    let profile, id;
    try { [profile, id] = JSON.parse(target.run.slice('background:'.length)); } catch { /* checked below */ }
    if (typeof profile !== 'string' || typeof id !== 'string' || !profile || !id) throw new Error('后台会话定位信息不完整');
    await switchToTarget();
    if (!current()) return false;
    const attached = await io.attachBackground({ ws: target.ws, profile, id }, { hostID: focus.hostID, valid: current, intent });
    if (!current()) return false;
    if (!attached) throw new Error('工作区已切换，请重试');
    return current();
  }
  if (target.run === 'unmanaged:' + target.terminal) {
    const t = await io.terminal(target.terminal, focus.hostID);
    if (!atOrigin()) return false;
    if (t.ws !== target.ws || !t.alive || !t.unmanaged?.engine) throw new Error('这个手动启动的 Agent 已结束');
    await switchToTarget();
    if (!current()) return false;
    const opened = await io.focusTerminal(target.terminal, { hostID: focus.hostID, ws: target.ws, valid: current, intent, revealLatest: true });
    if (!current()) return false;
    if (!opened) throw new Error('这个 Agent 的终端已关闭');
    return true;
  }
  const agent = await io.agent(target.run, focus.hostID);
  if (!atOrigin()) return false;
  const matches = (a) => a?.run === target.run && a.ws === target.ws && a.terminal === target.terminal
    && (!a.hostID || a.hostID === focus.hostID);
  if (!matches(agent)) throw new Error('Agent 的工作区或终端已改变，请在「等你回答」中重试');
  await switchToTarget();
  if (!current()) return false;
  const list = await io.refreshAgents(target.ws, focus.hostID);
  if (!current()) return false;
  // The run may have been deleted or resumed on a different terminal while
  // the workspace and its summaries loaded. Validate that fresh snapshot.
  const refreshed = list.find((a) => a.run === target.run);
  if (!refreshed) throw new Error('这个 Agent 已经不在了');
  if (!matches(refreshed)) throw new Error('Agent 的工作区或终端已改变，请在「等你回答」中重试');
  const opened = await io.focusTerminal(target.terminal, { hostID: focus.hostID, ws: target.ws, valid: current, intent, revealLatest: true });
  if (!current()) return false;
  if (!opened) throw new Error('这个 Agent 的终端已关闭');
  // B-01: a browser ask-user opens the tab the Agent waits in, beside its
  // terminal, with the focus in the page; there is no question to answer here.
  if (target.tab !== undefined) {
    if (typeof target.tab !== 'string' || !target.tab) throw new Error('浏览器标签信息不完整');
    const shown = await io.showTab(target.tab, target.run, { hostID: focus.hostID, ws: target.ws, valid: current, intent });
    if (!current()) return false;
    if (!shown) throw new Error('Agent 等你操作的浏览器标签已关闭');
    return current();
  }
  // FT62-01: a waiting Agent's question is answered in its terminal (1,
  // Enter); its session tab would cover it, so the terminal stays in front.
  if (refreshed.state !== 'waiting') io.openDrawer(target.run, { valid: current, intent });
  // FT21-02: the notification's 「换 CLI 接着做…」 action.
  if (target.action === 'fork') return io.openFork({ ...target, hostID: focus.hostID }, { valid: current, intent });
  return true;
}

// 「下一个等你处理的 Agent」 (OR-026, D81): every workspace's Agents that
// wait for an answer, failed, look stuck or finished unseen, in that order
// (the sidebar's attention rank); within one kind the longest-waiting first.
// A card whose start time is unknown goes last in its kind; ties keep the
// workspace list's order, then the server's. Cards without a terminal have
// nothing to focus. The Mac shell orders its cross-host queue the same way
// (LoomKit AttentionQueue; shared fixture attention-queue.json).
export function attentionQueue(byWs, workspaces = [], now = Date.now(), terminals = []) {
  const combined = new Map(byWs || []);
  const manual = unmanagedAgents(terminals, [...combined.values()].flat());
  if (manual.length) {
    const manualTerms = new Set(manual.map((a) => a.terminal));
    for (const [ws, list] of combined) {
      if (Array.isArray(list) && list.some((a) => manualTerms.has(a?.terminal))) {
        combined.set(ws, list.filter((a) => !manualTerms.has(a?.terminal)));
      }
    }
    for (const a of manual) {
      combined.set(a.ws, [...(combined.get(a.ws) || []), { ...a, run: 'unmanaged:' + a.terminal, stateStartedAt: a.stateAt }]);
    }
  }
  const order = new Map((workspaces || []).map((w, i) => [w.id, i]));
  const rows = [];
  for (const [ws, list] of combined) {
    for (const a of list || []) {
      const rank = attention(a, now);
      if (rank < 2 || !a.terminal) continue;
      const at = Date.parse(a.stateStartedAt || '');
      rows.push({ a: a.ws ? a : { ...a, ws }, rank, at: at > 0 ? at : Infinity, wsAt: order.get(a.ws || ws) ?? Infinity, i: rows.length });
    }
  }
  rows.sort((x, y) => (y.rank - x.rank) || compareCacheExpiry(x.a.cacheExpiresAt || x.a.usage?.cache?.expiresAt, y.a.cacheExpiresAt || y.a.usage?.cache?.expiresAt, now) || (x.at - y.at) || (x.wsAt - y.wsAt) || (x.i - y.i));
  return rows.map((r) => r.a);
}

// 「下一个做完未看的 Agent」: the done-and-unseen part of the same queue
// (attention rank 2, overview's `u` and ⌃⌘J share the rule), longest waiting
// first. A finished turn stays in the queue only while its existing unread
// state holds; reading it never needs a second notion of "seen".
export function unreadQueue(queue, now = Date.now()) {
  return (queue || []).filter((a) => attentionKind(a, now) === 'unread');
}

// The entry after the one the user is on: the terminal they are looking at if
// it is in the queue, else the last jump target. Neither in the queue (first
// press, or both were answered) starts again at the longest-waiting Agent.
export function nextInQueue(queue, { current = null, last = null } = {}) {
  if (!queue?.length) return null;
  let i = current ? queue.findIndex((a) => a.run === current) : -1;
  if (i < 0 && last) i = queue.findIndex((a) => a.run === last);
  return queue[i < 0 ? 0 : (i + 1) % queue.length];
}

// FT62-04 「回到刚才」: where the user was before a chain of jumps. A jump made
// while still on the previous jump's terminal keeps the first place, so
// walking several questions returns to where the walk began.
export function jumpOrigin(origin, here, lastJump) {
  const onLastJump = !!origin && !!lastJump && here.ws === lastJump.ws && here.terminal === lastJump.terminal;
  if (onLastJump) return origin;
  return here.ws ? here : null;
}

// What to say once the jumped-to question is answered, and whether to offer
// the way back. The user who already moved on gets nothing (null).
export function handledNotice({ target, here, origin, remaining = 0, app = '', nextKey = '' }) {
  if (!target || here.ws !== target.ws || here.terminal !== target.terminal) return null;
  const text = remaining > 0 ? `已处理 · ${nextKey} 下一个（还剩 ${remaining}）`
    : app ? `已处理 · 都处理完了，⌃⌥Space 回到「${app}」` : '已处理 · 没有其他等你处理的 Agent';
  const back = origin && (origin.ws !== target.ws || origin.terminal !== target.terminal) ? origin : null;
  return { text, back };
}
