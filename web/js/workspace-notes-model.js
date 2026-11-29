// 「工作区详情」 (WN): one Markdown note and a set of titled requirement / MR /
// document links per workspace. Pure part: the list marker's wording, the
// client-side check of a link draft (the server re-checks), and the per-page
// cache that keeps opening the popover from turning into a request per MR
// link. The internal adapter is injected by main.js (the core does not name it).

export const LINK_KINDS = ['requirement', 'mr', 'doc'];
export const LINK_KIND_LABELS = { requirement: '需求', mr: 'MR', doc: '文档' };
// Mirrors internal/workspace: the server is the authority, these only keep a
// draft honest and the textarea bounded.
export const NOTE_MAX = 20000;
export const LINK_MAX = 50;
export const TITLE_MAX = 100;
export const URL_MAX = 2000;

export const linkKindLabel = (kind) => LINK_KIND_LABELS[kind] || '链接';

// The server's list marker: {notes: bool, links: int}.
export function normalizeDetails(raw) {
  return { notes: raw?.notes === true, links: Number.isInteger(raw?.links) && raw.links > 0 ? raw.links : 0 };
}
export function hasDetails(raw) {
  const d = normalizeDetails(raw);
  return d.notes || d.links > 0;
}
// One sentence for a row's tooltip and its accessible label.
export function detailsText(raw) {
  const d = normalizeDetails(raw);
  return [d.notes ? '有备注' : '', d.links ? `${d.links} 个链接` : ''].filter(Boolean).join('，');
}

// cleanLinkDraft mirrors the server's checks so an obvious mistake never
// leaves the popover: {link} when valid, {error} with the sentence to show.
export function cleanLinkDraft({ kind, title, url } = {}) {
  const k = String(kind ?? '');
  if (!LINK_KINDS.includes(k)) return { error: '链接类型必须是需求、MR 或文档' };
  const t = String(title ?? '').trim();
  if (!t || [...t].length > TITLE_MAX) return { error: `标题为 1–${TITLE_MAX} 个字` };
  if (/[\u0000-\u001f\u007f]/.test(t)) return { error: '标题里有控制字符' };
  const u = String(url ?? '').trim();
  if (!u || u.length > URL_MAX || /[ \t\n\r\u0000-\u001f\u007f]/.test(u)) return { error: '链接需要是 http(s) 网址' };
  let parsed;
  try { parsed = new URL(u); } catch { return { error: '链接需要是 http(s) 网址' }; }
  if ((parsed.protocol !== 'http:' && parsed.protocol !== 'https:') || !parsed.hostname) return { error: '链接需要是 http(s) 网址' };
  // WHATWG URL reads `https:///host` as host "host"; Go's url.Parse sees no
  // host there and the server refuses it. Require a real authority.
  if (!/^https?:\/\/[^/?#\s]+/i.test(u)) return { error: '链接需要是 http(s) 网址' };
  return { link: { kind: k, title: t, url: u } };
}

// createLinkFactsCache: one read per key (a link URL) for ttl milliseconds,
// shared by concurrent callers. null (not an internal MR, adapter off, read
// failed) is cached too: reopening the popover must not retry a failure in a
// loop.
export function createLinkFactsCache({ ttl = 30000, now = Date.now } = {}) {
  const values = new Map(); // key -> {at, value}
  const pending = new Map(); // key -> Promise
  return {
    get(url, load) {
      const key = String(url ?? '');
      if (!key) return Promise.resolve(null);
      const hit = values.get(key);
      if (hit && now() - hit.at < ttl) return Promise.resolve(hit.value);
      const running = pending.get(key);
      if (running) return running;
      const p = Promise.resolve().then(() => load(url)).catch(() => null).then((value) => {
        values.set(key, { at: now(), value });
        pending.delete(key);
        return value;
      });
      pending.set(key, p);
      return p;
    },
    clear() { values.clear(); pending.clear(); },
  };
}
