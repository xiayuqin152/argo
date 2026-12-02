// Pure helpers of the Agent composer add-ons (multisend.js): one message to
// several Agents (FT6-02), the sent history (FT6-03) and ; snippets from the
// message quick commands (FT6-01). No DOM access, so they run under
// `node --test`.
import { parseKey, contextOf } from './contexts.js';
import { searchCommands } from './quickcommands-model.js';
import { errorLine } from './error-model.js';
import { refPath, codeMention } from './linkage.js';
import { mention } from './drop-format.js';
import { contextReference } from './code-context-model.js';
import { isDeliveryUnknown, nativeLabel, UNKNOWN_DELIVERY_MESSAGE } from './delivery-model.js';
import { keyTerminal } from './manual-agents.js';

// ---------- targets (FT6-02) ----------
// The task a context belongs to: a task context itself, or a worktree root of
// one of the workspace's tasks. null otherwise.
export function taskOf(ws, ctx) {
  const k = parseKey(ctx);
  if (!k) return null;
  if (k.type === 'task') return k.name;
  return (ws?.tasks || []).find((t) => (t.roots || []).includes(k.path))?.name || null;
}

// An Agent can take a message while its terminal is listed and alive and the
// run has not ended.
const live = (a, terms) => !!a?.terminal && terms.get(a.terminal)?.alive !== false && terms.has(a.terminal) && a.exitCode == null && !a.endReason;

// The other Agents the composer of run can also send to, in the workspace's
// card order: the ones of the same task first. → {task, sameTask, others}
export function candidates({ ws, agents, terms, run }) {
  const list = [...(agents || [])];
  const ctxOf = (a) => a.context || contextOf(ws, a.cwd || '') || '';
  let rootToTask = null;
  const taskOfFast = (ctx) => {
    const k = parseKey(ctx);
    if (!k) return null;
    if (k.type === 'task') return k.name;
    if (!rootToTask) {
      rootToTask = new Map();
      for (const t of ws?.tasks || []) {
        for (const r of t.roots || []) {
          if (!rootToTask.has(r)) rootToTask.set(r, t.name || null);
        }
      }
    }
    return rootToTask.get(k.path) ?? null;
  };
  const self = list.find((a) => a.run === run);
  const task = self ? taskOfFast(ctxOf(self)) : null;
  const sameTask = [], others = [];
  for (const a of list) {
    if (a.run === run || !live(a, terms)) continue;
    (task && taskOfFast(ctxOf(a)) === task ? sameTask : others).push(a);
  }
  return { task, sameTask, others };
}

// The deliveries of the picked keys (manual-agents targetKey): the composer's
// own Agent and a hand-started CLI go by their terminal (the CLI has no run,
// deliver()'s terminal branch writes it), any other Agent by its run.
// → [{key, terminal} | {key, run}]
export function sendTargets(keys, own) {
  return keys.map((key) => {
    if (key === own.run) return { key, terminal: own.terminal };
    const terminal = keyTerminal(key);
    return terminal ? { key, terminal } : { key, run: key };
  });
}

// One delivery per target. done (Map key → result) keeps the targets that
// consumed the message, including unknown, so only proven notSent can retry.
// → [{key, terminal?, run?, r}] in target order
export async function deliverEach(done, targets, send) {
  return Promise.all(targets.map(async (t) => {
    const kept = done.get(t.key);
    if (kept) return { ...t, r: kept };
    let r;
    try { r = await send(t); } catch (e) { r = e.notSent ? { ok: false, notSent: true, error: errorLine(e) } : { ok: true, unknown: true, note: errorLine(e) }; }
    if (!r) r = { ok: true, unknown: true, note: '未收到有效投递回执' };
    if (isDeliveryUnknown(r)) r = { ...r, ok: true, unknown: true };
    if (r?.ok) done.set(t.key, r);
    return { ...t, r };
  }));
}

// The composer's last-send line for more than one target. name(run) labels
// a target. rows are the same per-target results the page lists under the
// line (FT102-02), retry names who a retry goes to, queued the runs that
// hold the message. → {kind: delivered|queued|unknown|native|failed, state, title, rows,
// retry, queued, multi}
export function sendSummary(all, name) {
  const queued = all.filter((x) => x.r.ok && !x.r.delivered && !x.r.pasted && !x.r.item?.native && !isDeliveryUnknown(x.r));
  const pasted = all.filter(x => x.r.ok && x.r.pasted && !isDeliveryUnknown(x.r));
  const native = all.filter(x => x.r.ok && x.r.item?.native);
  const unknown = all.filter(x => isDeliveryUnknown(x.r));
  const failed = all.filter((x) => !x.r.ok && !isDeliveryUnknown(x.r));
  const waiting = queued.filter((x) => x.r.queue?.state === 'waiting').length;
  const parts = [];
  if (failed.length === all.length) parts.push(`${all.length} 个都没发出`);
  else {
    if (!native.length && !unknown.length && !pasted.length) parts.push(`已发给 ${all.length - failed.length} 个`);
    else {
      const accepted = native.filter(x => x.r.item.native.state === 'accepted').length;
      const delivered = all.filter(x => x.r.ok && x.r.delivered).length;
      if (delivered) parts.push(`${delivered} 个已送达`);
      if (accepted) parts.push(`${accepted} 个 Codex 已接收`);
      if (native.length - accepted + unknown.length) parts.push(`${native.length - accepted + unknown.length} 个接收结果未知`);
    }
    if (queued.length) parts.push(`${queued.length} 个排队${waiting ? `（${waiting} 个在等你回答）` : ''}`);
    if (pasted.length) parts.push(`${pasted.length} 个已粘贴，请到终端确认`);
    if (failed.length) parts.push(`${failed.length} 个失败`);
  }
  const rows = all.map((x) => {
    const run = x.run || x.key, who = name(run);
    if (!x.r.ok && !isDeliveryUnknown(x.r)) return { key: x.key, run, name: who, kind: 'failed', text: `${who}：发送失败：${x.r.error || '未知原因'}` };
    if (x.r.item?.native) return { key: x.key, run, name: who, kind: 'native', text: `${who}：${nativeLabel(x.r.item)}` };
    if (isDeliveryUnknown(x.r)) return { key: x.key, run, name: who, kind: 'unknown', text: `${who}：${UNKNOWN_DELIVERY_MESSAGE}` };
    if (x.r.pasted) return { key: x.key, run, name: who, kind: 'pasted', text: `${who}：已粘贴，请到终端确认` };
    if (x.r.delivered) return { key: x.key, run, name: who, kind: 'delivered', text: `${who}：已送达` };
    return { key: x.key, run, name: who, kind: 'queued', text: `${who}：已排队${x.r.queue?.hold ? `（${x.r.queue.hold}）` : ''}` };
  });
  const failedNames = rows.filter((r) => r.kind === 'failed').map((r) => r.name);
  return {
    kind: failed.length ? 'failed' : unknown.length ? 'unknown' : queued.length ? 'queued' : pasted.length ? 'pasted' : native.length ? 'native' : 'delivered',
    state: parts.join('，'),
    title: rows.map((r) => r.text).join('\n'),
    rows,
    retry: failed.length ? `重试 ${failed.length} 个（${failedNames.slice(0, 2).join('、')}${failedNames.length > 2 ? ' 等' : ''}）` : '',
    queued: queued.map((x) => x.run || x.key),
    multi: true,
  };
}

// FT102-01: after a multi-send that reached at least one Agent the composer
// goes back to its own Agent (picked null) and keeps the group for one 再发
// (⌥↩). Nothing reached: the choice stays for the retry. → {picked: null |
// 'keep', group: [run] | null}
export function afterSend(self, all) {
  if (all.length < 2 || !all.some((x) => x.r.ok)) return { picked: 'keep', group: null };
  return { picked: null, group: all.map((x) => x.run || x.key) };
}

// The send button's words while the targets are not just this Agent ('' for
// the default 「发送」).
export function sendLabel(set, self, name) {
  if (!set.size) return '未选发送对象';
  if (set.size === 1 && set.has(self)) return '';
  return set.size === 1 ? `发送给 ${name([...set][0])}` : `发送给 ${set.size} 个`;
}

// ---------- references per target (FT136-01) ----------
// A dropped file or a ⌘L reference names a file of the sender's checkout.
// Each target reads it from its own directory: a target in another worktree
// of the same repository gets its own copy's path (relative when it is under
// its cwd), any other target the sender's file, absolute.
const rootOf = (p, roots) => {
  let best = null;
  for (const r of roots || []) {
    const base = String(r.path || '').replace(/\/+$/, '');
    if (base && (p === base || p.startsWith(base + '/')) && (!best || base.length > best.base.length)) best = { ...r, base };
  }
  return best;
};

// The absolute path the target at cwd should read for abs.
export function mapPath(abs, cwd, roots) {
  if (!cwd) return abs;
  const src = rootOf(abs, roots), dst = rootOf(cwd, roots);
  if (!src || !dst || src.base === dst.base || !src.repo || src.repo !== dst.repo) return abs;
  return dst.base + abs.slice(src.base.length);
}

// The draft for one target: every dropped @path still in it as the sender
// typed it ({abs, word}) rewritten for that target. A word the user edited is
// no longer found and stays as written; a word that is only the start of a
// longer path (`@a.go` in `@a.go.bak`) is not it.
const PATHCHAR = /[\w./\-~#:*?[\]"@]/;
export function retargetDrops(text, drops, cwd, roots) {
  let out = text;
  for (const d of drops || []) {
    const to = mention(refPath(mapPath(d.abs, cwd, roots), cwd));
    if (!d.word || to === d.word) continue;
    let at = 0, next = '';
    for (;;) {
      const i = out.indexOf(d.word, at);
      if (i < 0) { next += out.slice(at); break; }
      const before = out[i - 1], after = out[i + d.word.length];
      const whole = (before === undefined || !PATHCHAR.test(before)) && (after === undefined || !PATHCHAR.test(after));
      next += out.slice(at, i) + (whole ? to : d.word);
      at = i + d.word.length;
    }
    out = next;
  }
  return out;
}

// A ⌘L reference (code-context snapshot) for the target at cwd; code is the
// snapshot's text for a CLI that cannot open the file (needsCodeText).
export const codeRefFor = (snapshot, cwd, roots, snapshotPath, code = '') =>
  contextReference({ ...snapshot, path: mapPath(snapshot.path, cwd, roots) }, cwd, snapshotPath, code);

// What the target at cwd will read for each reference of the draft: refs
// {drops: [{abs, word}], code: {path, startLine, endLine} | null}.
export function refForms(refs, cwd, roots) {
  const out = (refs?.drops || []).map((d) => mention(refPath(mapPath(d.abs, cwd, roots), cwd)));
  const c = refs?.code;
  if (c?.path) out.push(codeMention({ path: mapPath(c.path, cwd, roots), cwd, startLine: c.startLine, endLine: c.endLine }));
  return out;
}

// ---------- sent history (FT6-03) ----------
// Per Agent run, newest last: {at, text, ref}. Only what the user typed and
// the label of the references it carried; never the referenced content.
// One localStorage key per host (BG22-01): another host can be served from
// the same origin (a reused tunnel port), and ⌥↑ must not offer it what was
// sent to this one.
export const HISTORY_KEY = 'loom.sentHistory';
export const HISTORY_PER_AGENT = 50;
export const HISTORY_RUNS = 30; // Agents kept, least recently used dropped
export const HISTORY_TEXT_MAX = 32 << 10; // longer messages are not kept
export const HISTORY_TIMES = 10; // send times kept per text and Agent

const validHost = (h) => typeof h === 'string' && h.length > 0 && h.length <= 200 && !/[\u0000-\u001f\u007f]/.test(h);
// The host the page talks to: the Mac shell's host id, else the dev
// machine's name from /api/health. null when neither is known (no history).
export function historyHost({ shell, server } = {}) {
  if (validHost(shell)) return shell;
  return validHost(server) ? server : null;
}
export const historyKey = (host) => (validHost(host) ? `${HISTORY_KEY}:${encodeURIComponent(host)}` : null);

export function loadHistory(storage, key) {
  if (!key) return new Map();
  try {
    const v = JSON.parse(storage?.getItem(key) || '{}');
    if (!v || typeof v !== 'object' || Array.isArray(v)) return new Map();
    const ok = (e) => e && typeof e.text === 'string' && e.text && Number.isFinite(e.at);
    return new Map(Object.entries(v).map(([run, list]) => [run, Array.isArray(list) ? list.filter(ok) : []]).filter(([run, list]) => run && list.length));
  } catch { return new Map(); }
}

// record adds one sent message to every run that took it (the Map order is
// the use order) and trims; → whether anything was kept.
export function recordSent(hist, runs, { text, ref = '', at }) {
  if (!text?.trim() || text.length > HISTORY_TEXT_MAX || !runs.length) return false;
  for (const run of runs) {
    const old = (hist.get(run) || []).find((e) => e.text === text);
    const list = (hist.get(run) || []).filter((e) => e.text !== text);
    // times: when this text was sent to this Agent (latest HISTORY_TIMES),
    // for the 「存为常用话术」 suggestion (FT137-04). An entry written
    // before it existed counts its last send.
    const times = [...(old ? old.times || [old.at] : []), at].slice(-HISTORY_TIMES);
    list.push(ref ? { at, text, ref, times } : { at, text, times });
    hist.delete(run);
    hist.set(run, list.slice(-HISTORY_PER_AGENT));
  }
  while (hist.size > HISTORY_RUNS) hist.delete(hist.keys().next().value);
  return true;
}

// FT137-04: what the user keeps sending, from this page's history only:
// the same text sent to at least minAgents Agents and minCount times in the
// last days days, at most maxLen characters, not already a message quick
// command. → [{text, count, agents, last}], most sent first, then sent to
// the most Agents.
export function messageSuggestions(hist, { now = Date.now(), existing = [], days = 7, minAgents = 2, minCount = 5, maxLen = 500, max = 5 } = {}) {
  const have = new Set(existing.filter((it) => it.kind === 'message').map((it) => String(it.text || '').trim()));
  const since = now - days * 86400e3;
  const seen = new Map();
  for (const list of hist.values()) {
    for (const e of list) {
      const text = String(e.text || '').trim();
      if (!text || Array.from(text).length > maxLen || have.has(text)) continue;
      const recent = (e.times || [e.at]).filter((t) => t >= since);
      if (!recent.length) continue;
      const s = seen.get(text) || { text, count: 0, agents: 0, last: 0 };
      s.count += recent.length;
      s.agents += 1;
      s.last = Math.max(s.last, ...recent);
      seen.set(text, s);
    }
  }
  return [...seen.values()].filter((s) => s.agents >= minAgents && s.count >= minCount)
    .sort((a, b) => b.count - a.count || b.agents - a.agents || b.last - a.last || (a.text < b.text ? -1 : 1)).slice(0, max);
}

// The new message command form for a suggested text: the text as sent, the
// name its first line cut at 20 code points.
export function messageDraft(text) {
  const line = Array.from(String(text).replace(/\s+/g, ' ').trim());
  return { kind: 'message', name: line.length > 20 ? line.slice(0, 19).join('') + '…' : line.join(''), text, target: 'current', cwd: { kind: 'project' } };
}

export function saveHistory(storage, key, hist) {
  if (!key) return false;
  try { storage?.setItem(key, JSON.stringify(Object.fromEntries(hist))); return true; } catch { return false; }
}

// Newest first: run's own messages, or (all) every Agent's, one row per text.
export function recallList(hist, run, all = false) {
  const rows = all ? [...hist.values()].flat() : [...(hist.get(run) || [])];
  rows.sort((a, b) => b.at - a.at);
  const seen = new Set();
  return rows.filter((e) => !seen.has(e.text) && seen.add(e.text));
}

// ↑ / ⌥↑ / ↓ in the composer. ↑ recalls while the box is empty or still
// shows an untouched recalled message with the caret at its start; ↓ walks
// back while the caret is at the end. key: {key, alt, value, start, end};
// nav: the last recall ({index, all, value}) or null; lists: (all) → rows.
// → null (not ours) | {value, caret, nav, entry}
export function recallKey({ key, alt = false, value, start, end }, nav, lists) {
  const active = !!nav && value === nav.value;
  if (key === 'ArrowUp') {
    if (!(value === '' || (active && start === 0 && end === 0))) return null;
    const index = active && nav.all === alt ? nav.index + 1 : 0;
    const entry = lists(alt)[index];
    if (!entry) return null;
    return { value: entry.text, caret: 0, nav: { index, all: alt, value: entry.text }, entry };
  }
  if (key === 'ArrowDown' && active && start === value.length && end === value.length) {
    const index = nav.index - 1;
    if (index < 0) return { value: '', caret: 0, nav: null, entry: null };
    const entry = lists(nav.all)[index];
    if (!entry) return null;
    return { value: entry.text, caret: entry.text.length, nav: { ...nav, index, value: entry.text }, entry };
  }
  return null;
}

// ---------- ; snippets (FT6-01) ----------
// A ; at the start of the box, a line or after a space starts a lookup of
// the message quick commands; the query runs up to the caret.
// → {start, q} | null
export function semiQuery(value, caret) {
  const m = /(?:^|\s);([^\s;]*)$/.exec(value.slice(0, caret));
  return m ? { start: caret - m[1].length - 1, q: m[1] } : null;
}

export const matchSnippets = (items, q) => searchCommands(items || [], q);

// Replace ;query with the message text. → {value, caret}
export function applySnippet(value, start, caret, text) {
  return { value: value.slice(0, start) + text + value.slice(caret), caret: start + text.length };
}
