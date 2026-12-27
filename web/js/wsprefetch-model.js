// N5: hover prefetch of another workspace. The pointer resting on another
// workspace's row (or one of its Agent rows) for DWELL_MS reads that
// workspace's terminal list and opens the io stream of the terminals the
// switch would show first, so a click finds both already on their way. Pure
// and node-testable: main.js / sidebar.js pass in the reads and sockets.
//
//   - at most one prefetch at a time: a new one closes the previous one, and
//     waits for the previous one's list read to answer first, so a pointer
//     sweeping the sidebar keeps at most one read in flight;
//   - nothing starts before DWELL_MS on the same target, and a pointer that
//     leaves first starts nothing;
//   - an unclaimed prefetch closes its sockets after TTL_MS, and the same
//     target does not prefetch again until the pointer has left it, so a
//     pointer resting on a row costs one read, not one every TTL_MS;
//   - a switch claims it: to its workspace it hands over the list (the
//     sockets are taken by the panes that connect, release() closes the
//     rest); to any other workspace it closes everything;
//   - `blocked(target)` (page hidden, link not live, the current workspace)
//     prefetches nothing.
import { terminalLeaves } from './revisit-model.js';

export const DWELL_MS = 80;
export const TTL_MS = 10000;
export const MAX_SOCKETS = 4;

export class WsPrefetch {
  // fetchList(ws) → Promise<list>; targets(target, list) → terminal ids;
  // openSocket(id) → {close()} or null; blocked(target) → true to skip.
  constructor({ fetchList, targets, openSocket, blocked = () => false, setTimer = (fn, ms) => setTimeout(fn, ms), clearTimer = (id) => clearTimeout(id) }) {
    Object.assign(this, { fetchList, targets, openSocket, blocked, setTimer, clearTimer });
    this.pending = null; // { target, timer } waiting for the dwell
    this.current = null; // { target, list, sockets, timer, claimed }
    this.spent = null;   // key of a target whose prefetch ended unclaimed
    this.next = null;    // target whose dwell ended while a read was in flight
  }
  // target: { key, ws, terminal?, ctx? }; key tells rows apart.
  hover(target) {
    if (this.blocked(target)) { this.leave(); return; }
    if (this.pending?.target.key === target.key || this.current?.target.key === target.key) return;
    if (this.spent === target.key) return;
    this.spent = null;
    this.leave();
    const timer = this.setTimer(() => this.start(target), DWELL_MS);
    this.pending = { target, timer };
  }
  // The pointer left the row: nothing new starts; a running prefetch stays
  // until a switch or its TTL.
  leave() {
    if (this.pending) this.clearTimer(this.pending.timer);
    this.pending = null;
    this.next = null;
    this.spent = null;
  }
  start(target) {
    this.pending = null;
    if (this.blocked(target)) return;
    if (this.current && this.current.list === undefined && !this.current.claimed) { this.next = target; return; }
    this.cancel();
    const cur = { target, list: undefined, sockets: [], timer: 0, claimed: false };
    cur.timer = this.setTimer(() => { if (this.current === cur) { this.cancel(); this.spent = target.key; } }, TTL_MS);
    this.current = cur;
    let read;
    try { read = Promise.resolve(this.fetchList(target.ws)); } catch (e) { read = Promise.reject(e); }
    read.then((list) => {
      if (this.current !== cur || cur.claimed) return;
      if (this.startNext()) return;
      if (!Array.isArray(list)) { this.cancel(); this.spent = target.key; return; }
      cur.list = list;
      for (const id of this.targets(target, list).slice(0, MAX_SOCKETS)) {
        let s = null;
        try { s = this.openSocket(id); } catch { s = null; }
        if (s) cur.sockets.push(s);
      }
    }, () => {
      if (this.current !== cur) return;
      if (this.startNext()) return;
      // A failed read opens nothing and is not retried while the pointer stays.
      this.cancel(); this.spent = target.key;
    });
  }
  // A read answered while another target waited: that one goes now.
  startNext() {
    const t = this.next;
    if (!t) return false;
    this.next = null;
    this.cancel();
    this.start(t);
    return true;
  }
  // Close the running prefetch, whatever its stage.
  cancel() {
    this.next = null;
    const cur = this.current;
    this.current = null;
    if (!cur) return;
    this.clearTimer(cur.timer);
    for (const s of cur.sockets) { try { s.close(); } catch { /* already gone */ } }
  }
  // A switch to `ws` began. → { list } when the prefetch for it has its list;
  // null otherwise. Another workspace's prefetch is closed; one still reading
  // for this same workspace is detached so the switch's own read joins it
  // through api.js's in-flight dedupe without starting another GET.
  claim(ws) {
    if (this.pending) { this.clearTimer(this.pending.timer); this.pending = null; }
    this.next = null;
    const cur = this.current;
    if (!cur) return null;
    if (cur.target.ws !== ws) { this.cancel(); return null; }
    if (cur.list === undefined) {
      this.current = null;
      this.clearTimer(cur.timer);
      for (const s of cur.sockets) { try { s.close(); } catch { /* already gone */ } }
      return null;
    }
    this.clearTimer(cur.timer);
    cur.claimed = true;
    return { list: cur.list };
  }
  // The switch drew its panes; sockets no pane took are closed.
  release() { if (this.current?.claimed) this.cancel(); }
  // e2e / tests: what is open right now.
  get state() {
    const c = this.current;
    return { pending: this.pending?.target.key || null, active: c?.target.key || null, sockets: c ? c.sockets.length : 0, listed: !!c && c.list !== undefined };
  }
}

// The terminals the switch to `target` shows first, as far as the saved layout
// tells: an Agent row's terminal with the rest of its tab; a workspace row's
// active tab in the context the switch picks (`ctx`), or, with no saved tab
// there, the context's first listed terminal. Only listed terminals count.
export function visibleTerminals({ target, list, ui, ctx }) {
  const listed = new Set((Array.isArray(list) ? list : []).map((t) => t?.id).filter(Boolean));
  const contexts = ui?.contexts && typeof ui.contexts === 'object' ? Object.values(ui.contexts) : [];
  const tabs = (c) => (Array.isArray(c?.tabs) ? c.tabs : []);
  let ids = [];
  if (target.terminal) {
    if (!listed.has(target.terminal)) return [];
    const tab = contexts.flatMap(tabs).find((t) => terminalLeaves(t?.tree).includes(target.terminal));
    ids = [target.terminal, ...(tab ? terminalLeaves(tab.tree) : [])];
  } else {
    const c = ui?.contexts?.[ctx];
    const tab = tabs(c).find((t) => t?.id === c?.active);
    ids = tab ? terminalLeaves(tab.tree) : [];
    if (!ids.some((id) => listed.has(id))) ids = [list.find((t) => t?.context === ctx)?.id];
  }
  return [...new Set(ids)].filter((id) => listed.has(id));
}
