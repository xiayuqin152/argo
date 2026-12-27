import { errorLine } from './error-model.js';
// Daemon-owned switches: never persist an optimistic toggle in localStorage.
import { whenText } from './time-text.js';

export class AutomationSettings {
  constructor({ get, put, changed = () => {} }) {
    this.get = get; this.put = put; this.changed = changed;
    this.values = { crossReview: false, failureFeedback: false, reviewHandoff: false };
    this.toolMemoryLimit = ''; // FT150-03: '' = the CLI's default
    this.unavailable = {}; this.loaded = false; this.busy = false; this.error = '';
  }
  accept(status) {
    for (const key of Object.keys(this.values)) {
      if (typeof status?.[key] !== 'boolean') throw new Error('自动化设置响应缺少开关状态');
    }
    if (typeof status.toolMemoryLimit !== 'string') throw new Error('自动化设置响应缺少内存上限');
    this.values = { crossReview: status.crossReview, failureFeedback: status.failureFeedback, reviewHandoff: status.reviewHandoff };
    this.toolMemoryLimit = status.toolMemoryLimit;
    this.unavailable = status.unavailable || {};
    this.loaded = true;
  }
  async load() {
    this.busy = true; this.changed();
    try { this.accept(await this.get()); this.error = ''; }
    catch (e) { this.error = errorLine(e); }
    finally { this.busy = false; this.changed(); }
  }
  async toggle(key) {
    if (!this.loaded || this.busy || !Object.hasOwn(this.values, key)) return false;
    if (!this.values[key] && this.unavailable[key]) return false;
    this.busy = true; this.error = ''; this.changed();
    try {
      this.accept(await this.put({ [key]: !this.values[key] }));
      return true;
    } catch (e) { this.error = errorLine(e); return false; }
    finally { this.busy = false; this.changed(); }
  }
  // The daemon validates; a refused value leaves the saved one shown.
  async setToolMemoryLimit(value) {
    const limit = String(value).trim();
    if (!this.loaded || this.busy || limit === this.toolMemoryLimit) return false;
    this.busy = true; this.error = ''; this.changed();
    try {
      this.accept(await this.put({ toolMemoryLimit: limit }));
      return true;
    } catch (e) { this.error = e.message; return false; }
    finally { this.busy = false; this.changed(); }
  }
}

// FT126-03: an error needs the user (loomd writes every level; anything but
// info counts as an error); a review round needs the user while its findings
// wait for 「交给 coder」. Everything else is a record only: no toast.
export const isError = (n) => n?.level !== 'info';
export const findingCount = (n) => Object.values(n?.review?.counts || {}).reduce((a, c) => a + (Number.isInteger(c) && c > 0 ? c : 0), 0);
export const canHandOff = (n) => n?.kind === 'review' && findingCount(n) > 0 && !n.review.handedAt;
export const needsUser = (n) => isError(n) || canHandOff(n);

const recordTime = (iso) => whenText(iso) || '—';
// One row of 「最近的自动化记录」: time, type, object, result.
export function recordRow(n) {
  const r = n.kind === 'review' ? n.review : null;
  return {
    id: n.id, error: isError(n), time: recordTime(n.at),
    type: r ? '交叉审阅' : isError(n) ? '错误' : '提示',
    object: r ? [r.branch, r.member].filter(Boolean).join(' · ') : '',
    result: r?.handedAt ? n.title + '（已交给 coder）' : n.title,
    body: n.body,
  };
}

// IDs survive reconnects and page reloads within this host's origin. Bodies
// remain on the daemon; the browser stores only bounded deduplication IDs.
// list keeps the daemon's recent notices for the records view: history
// replaces it, a known id again is an update (handed, …), never a new toast.
export class AutomationNotices {
  constructor({ seen = [], notify, save = () => true, warn = () => {}, changed = () => {} }) {
    this.seen = new Set(Array.isArray(seen) ? seen.filter((s) => typeof s === 'string').slice(-200) : []);
    this.notify = notify; this.save = save; this.warn = warn; this.changed = changed;
    this.saveFailed = false;
    this.byId = new Map();
  }
  // newest first
  get list() { return [...this.byId.values()].sort((a, b) => String(b.at).localeCompare(String(a.at))); }
  receive(message) {
    const notices = message?.type === 'history' ? message.notices : message?.type === 'notice' ? [message.notice] : [];
    if (!Array.isArray(notices)) return;
    const valid = notices.filter((n) => n && typeof n.id === 'string' && n.id && typeof n.title === 'string' && typeof n.body === 'string');
    if (message.type === 'history') this.byId.clear();
    for (const n of valid) this.byId.set(n.id, n);
    if (valid.length || message.type === 'history') this.changed();
    for (const n of valid) {
      if (this.seen.has(n.id)) continue;
      if (needsUser(n)) this.notify(n);
      this.seen.add(n.id);
      while (this.seen.size > 200) this.seen.delete(this.seen.values().next().value);
      // Show one warning per page session; the in-memory set still dedupes.
      if (this.save([...this.seen]) === false && !this.saveFailed) {
        this.saveFailed = true;
        this.warn();
      }
    }
  }
}

// FT126-01 / D80: what the block menu knows of each terminal's handoff. The
// first menu of a terminal loads it; a change answers with the new state. A
// load that started before a change must not overwrite that change's answer.
export function handoffCache({ on, get, put }) {
  const states = new Map(); // terminal id -> {all, blocks}
  const changes = new Map(); // terminal id -> number of changes sent
  const remember = (id, st) => { states.set(id, { all: !!st?.all, blocks: Array.isArray(st?.blocks) ? st.blocks : [] }); return states.get(id); };
  return {
    on,
    cached: (pane) => states.get(pane.id) || null,
    async load(pane) {
      const n = changes.get(pane.id) || 0;
      const st = await get(pane.id);
      return (changes.get(pane.id) || 0) === n ? remember(pane.id, st) : states.get(pane.id);
    },
    // The menu reopened while the change is on its way already shows it; a
    // refused change puts the previous state back.
    async set(pane, seq, value) {
      changes.set(pane.id, (changes.get(pane.id) || 0) + 1);
      const prev = states.get(pane.id);
      const base = prev || { all: false, blocks: [] };
      states.set(pane.id, seq ? { all: base.all, blocks: value ? [...new Set([...base.blocks, seq])] : base.blocks.filter((b) => b !== seq) } : { all: !!value, blocks: base.blocks });
      try { const answer = await put(pane.id, seq, value); remember(pane.id, answer); return answer; }
      catch (e) { if (prev) states.set(pane.id, prev); else states.delete(pane.id); throw e; }
    },
    delete(id) {
      states.delete(id);
      changes.delete(id);
    },
  };
}
