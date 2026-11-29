// FT73-02: the last toasts of this window, so a notice that vanished while
// the user looked elsewhere can be read again (「最近的提示」).
// FT134-03: the list also survives a reload of the same window (the Mac shell
// reloads after the page process exits, which is when the errors matter): it
// is kept in sessionStorage, closed with the window, never written by loomd or
// sent anywhere. What is stored is masked (redact.js, D79) and then cut to
// ENTRY_CHARS; the page that showed a toast keeps its text as shown. A
// toast's button does not survive a reload, its code is gone.
import { redactText } from './redact.js';

export const TOAST_LOG_MAX = 50;
export const ENTRY_CHARS = 2000;
export const STORE_KEY = 'loom.toastLog';

const clip = (s, max) => { const c = Array.from(s); return c.length <= max ? s : c.slice(0, max).join('') + '…'; };
const stored = (e) => ({ id: e.id, kind: e.kind, text: clip(redactText(e.text), ENTRY_CHARS), where: clip(redactText(e.where || ''), 200), at: e.at, load: e.load,
  ...(e.detail ? { detail: clip(redactText(e.detail), 500) } : {}) });

function read(store) {
  try {
    const v = JSON.parse(store?.getItem(STORE_KEY) || 'null');
    return v && Array.isArray(v.items) && Array.isArray(v.loads) ? v : { loads: [], items: [] };
  } catch { return { loads: [], items: [] }; } // unreadable: this window starts over
}

export function createToastLog({ max = TOAST_LOG_MAX, store = null, now = Date.now } = {}) {
  const saved = read(store);
  const loadAt = now();
  const items = saved.items.slice(-max);
  // Older loads only matter while they still have entries.
  const loads = [...saved.loads.filter((l) => items.some((e) => e.load === l)), loadAt];
  let seq = items.reduce((m, e) => Math.max(m, e.id), 0);
  let warned = false;
  const save = () => {
    if (!store) return;
    try {
      store.setItem(STORE_KEY, JSON.stringify({ loads: loads.filter((l) => l === loadAt || items.some((e) => e.load === l)), items: items.map(stored) }));
    } catch (err) {
      // Quota or a locked-down profile: the list still works for this page.
      if (!warned) { warned = true; console.warn('最近的提示没有存进 sessionStorage，刷新后会清空：', err?.message || err); }
    }
  };
  save();
  return {
    // where: the context the page showed when the toast appeared. acts: the
    // toast's buttons ([{label, run}]), kept so the list can still offer them
    // (FT142-01); they live exactly as long as this page. detail: the failed
    // requests behind it (FT73-03), only for 复制.
    add(kind, text, { where = '', at = Date.now(), acts, detail = '' } = {}) {
      const e = { id: ++seq, kind, text, where, at, load: loadAt };
      if (acts?.length) e.acts = acts;
      if (detail) e.detail = detail;
      items.push(e);
      if (items.length > max) items.shift();
      save();
      return e;
    },
    // take returns button i's run the first time any button of the entry is
    // used and marks the entry done, so the toast and the list run one of
    // them once between them.
    take(e, i = 0) {
      if (!e?.acts?.[i] || e.done) return null;
      e.done = true;
      return e.acts[i].run;
    },
    // toastUpdate rewrites a toast on screen; it stays one entry.
    update(e, text) { if (e) { e.text = text; save(); } },
    // This page load first, then each earlier load behind a divider that
    // names the reload that followed it; inside a load errors first, each
    // group newest first.
    list() {
      const out = [];
      const order = loads.slice().reverse();
      order.forEach((load, i) => {
        const group = items.filter((e) => e.load === load).reverse();
        if (i > 0 && group.length) out.push({ divider: true, at: loads[loads.indexOf(load) + 1] });
        out.push(...group.filter((e) => e.kind === 'err'), ...group.filter((e) => e.kind !== 'err'));
      });
      return out;
    },
  };
}
