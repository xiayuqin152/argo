// Pure rules of "fork an agent" (docs/api.md v1.20), shared by fork.js and
// its node tests: which CLIs the dialog offers and how, the request body, and
// how forks nest under their source in the sidebar and the drawer.

export const GROUPS = [
  { engine: 'claude', label: 'Claude 系' },
  { engine: 'codex', label: 'Codex 系' },
  { engine: 'other', label: '其他' },
];
export const PLACEMENTS = [
  { value: 'right', label: '右侧拆分' },
  { value: 'down', label: '下方拆分' },
  { value: 'tab', label: '新标签' },
];
export const CONTEXT_NOTE = '上下文截至最近一条完成的消息';
export const RECENT_MAX = 8;
export const PROMPT_MAX = 64 * 1024; // bytes, as loomd checks

// engine family of a profile: claude, codex, or other (any other engine)
export const engineOf = (p) => (p?.engine === 'claude' || p?.engine === 'codex' ? p.engine : 'other');

// native: the same engine family carries the session; else a handoff text.
export function forkMode(sourceEngine, target) {
  const e = engineOf(target);
  return e !== 'other' && e === engineOf({ engine: sourceEngine }) ? 'native' : 'handoff';
}
export const modeLabel = (mode) => (mode === 'native' ? '原生上下文' : '交接文本');

// FT36-02: on the same engine the user picks the native fork (the whole
// context) or a new session that carries only the handoff summary. Another
// engine has the handoff only.
export const CONTEXT_CHOICES = [
  { value: 'native', label: '带完整上下文（原生分叉）' },
  { value: 'handoff', label: '聚焦交接（新会话）' },
];
export const contextChoices = (sourceEngine, target) => (forkMode(sourceEngine, target) === 'native' ? CONTEXT_CHOICES : []);
export const HANDOFF_CONTEXTS = [
  { value: 'focused', label: '聚焦交接（推荐）' },
  { value: 'full', label: '先读完整会话记录' },
];

// The 「精简重开…」 entry: a long session (context over 60% and compacted at
// least twice) is worth restarting with only the summary.
export function slimWorthy(usage) {
  const percent = Number.isFinite(usage?.percent) ? usage.percent : -1;
  return percent > 60 && Number.isFinite(usage?.compactions) && usage.compactions >= 2;
}

// The default CLI of 「换 CLI 接着做…」 on a history session: the first
// available CLI of another engine, else the first available one.
export function otherTarget(groups) {
  const all = groups.flatMap((g) => g.items).filter((i) => i.available);
  return (all.find((i) => i.mode === 'handoff') || all[0])?.profile.name || '';
}

// The dialog's CLI choices: grouped by engine family, hidden profiles left
// out, the most recently used first (inside a group, and groups by their most
// recent member); the rest keep loomd's order. Unavailable ones are listed
// but disabled.
export function groupProfiles(profiles, { sourceEngine, recent = [] } = {}) {
  const rank = (p) => { const i = recent.indexOf(p.name); return i < 0 ? Infinity : i; };
  const groups = GROUPS.map((g) => ({ ...g, items: [] }));
  (profiles || []).forEach((p, order) => {
    if (!p || p.hidden || typeof p.name !== 'string' || !p.name) return;
    groups.find((g) => g.engine === engineOf(p)).items.push({ profile: p, mode: forkMode(sourceEngine, p), rank: rank(p), order, available: p.available !== false });
  });
  for (const g of groups) g.items.sort((a, b) => a.rank - b.rank || a.order - b.order);
  const best = (g) => (g.items.length ? g.items[0].rank : Infinity);
  const home = (g) => (g.engine === engineOf({ engine: sourceEngine }) ? 0 : 1);
  return groups.filter((g) => g.items.length)
    .sort((a, b) => best(a) - best(b) || home(a) - home(b) || GROUPS.findIndex((x) => x.engine === a.engine) - GROUPS.findIndex((x) => x.engine === b.engine));
}

// The default target: the source's own CLI when it is offered, else the
// first available choice.
export function defaultTarget(groups, sourceProfile) {
  const all = groups.flatMap((g) => g.items);
  return (all.find((i) => i.profile.name === sourceProfile && i.available) || all.find((i) => i.available))?.profile.name || '';
}

export function pushRecent(list, name, max = RECENT_MAX) {
  return [name, ...(Array.isArray(list) ? list : []).filter((x) => x !== name && typeof x === 'string')].slice(0, max);
}

// POST /api/agents/{run}/fork body; throws a readable error.
// FT34-03: the preview's choices — sections left out (keys loomd accepts)
// and the conversation's first turn. {} when nothing was changed.
export const OPTIONAL_SECTIONS = ['conversation', 'files', 'terminal'];
export function handoffOptions({ omit = [], from = 1, context = 'focused' } = {}) {
  const o = {};
  const left = OPTIONAL_SECTIONS.filter((k) => omit.includes(k));
  if (left.length) o.omit = left;
  if (Number.isInteger(from) && from > 1) o.from = from;
  if (context === 'full') o.context = 'full';
  return o;
}
// The query of GET …/handoff for those choices.
export function previewQuery(opts) {
  const o = handoffOptions(opts);
  const q = new URLSearchParams();
  if (o.omit) q.set('omit', o.omit.join(','));
  if (o.from) q.set('from', String(o.from));
  if (o.context) q.set('context', o.context);
  return q.toString();
}
export const previewSummary = (chars) => `交接内容（约 ${Number.isFinite(chars) ? chars.toLocaleString('zh-CN') : '?'} 字）· 预览`;

// The entry that hands a run to another CLI with the summary (FT34-01 history
// rows, FT21-02 stopped automatic continuation and error rows).
export const SWITCH_CLI_LABEL = '换 CLI 接着做…';

// FT34-04: a writable handoff fork offers to mark its source as handed.
export const handOffOffered = (mode, readonly) => mode === 'handoff' && !readonly;
export const handedText = (to) => `已交接给 ${to?.name || '另一个 Agent'}`;

// mode 'handoff' asks for the summary on a CLI that could fork natively;
// handoff is the preview's choices, handOff marks the source (both only for
// a handoff fork).
export function forkBody({ prompt = '', cli = '', placement = 'right', readonly = false, mode = '', handoff = null, handOff = false } = {}) {
  if (typeof prompt !== 'string') throw new Error('指令必须是文本');
  if (new TextEncoder().encode(prompt).length > PROMPT_MAX) throw new Error('指令太长（最多 64 KB）');
  if (!PLACEMENTS.some((p) => p.value === placement)) throw new Error('位置只能是右侧、下方或新标签');
  const body = { placement, readonly: !!readonly };
  if (prompt.trim()) body.prompt = prompt.trim();
  if (cli) body.cli = cli;
  if (mode === 'handoff') body.mode = 'handoff';
  if (mode !== 'native' && handoff) { const o = handoffOptions(handoff); if (Object.keys(o).length) body.handoff = o; }
  if (handOff && handOffOffered(mode === 'native' ? 'native' : 'handoff', readonly)) body.handOff = true;
  return body;
}

export const forkLabel = (title) => `分叉自 ${title || '另一个 Agent'}`;

// Agents in display order with forks right under their source:
// [{a, depth}]. A fork whose source is not in the list stays at the top
// level (it still says where it came from).
export function nestForks(list) {
  const byRun = new Map(list.map((a) => [a.run, a]));
  const kids = new Map();
  const roots = [];
  for (const a of list) {
    const src = a.fork?.run;
    if (src && src !== a.run && byRun.has(src)) { if (!kids.has(src)) kids.set(src, []); kids.get(src).push(a); }
    else roots.push(a);
  }
  const out = [];
  const seen = new Set();
  const walk = (a, depth) => {
    if (seen.has(a.run)) return;
    seen.add(a.run);
    out.push({ a, depth });
    for (const k of kids.get(a.run) || []) walk(k, depth + 1);
  };
  for (const a of roots) walk(a, 0);
  for (const a of list) walk(a, 0); // a cycle has no root
  return out;
}

// forks of run among the agents
export const forksOf = (agents, run) => [...agents].filter((a) => a.fork?.run === run);

// UD-09: what each fork made on this page asked for (the request body), so a
// fork that never started can be retried with the same instruction. Newest
// first, bounded.
export const ASKED_MAX = 20;
export function pushAsked(list, run, body, max = ASKED_MAX) {
  if (!run || !body) return Array.isArray(list) ? list : [];
  return [{ run, body }, ...(Array.isArray(list) ? list : []).filter((x) => x && x.run !== run)].slice(0, max);
}

// retryBody(list, card) → {body, saved}: the failed fork's own request, or
// (made elsewhere, e.g. `loomd agent fork`) the same CLI without an
// instruction. The same source run gives the same context either way.
export function retryBody(list, card) {
  const hit = (Array.isArray(list) ? list : []).find((x) => x?.run === card?.run && x.body && typeof x.body === 'object');
  if (hit) return { body: hit.body, saved: true };
  return { body: forkBody({ cli: card?.profile || '' }), saved: false };
}
