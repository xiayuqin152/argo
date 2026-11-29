// Pure helpers for the history session library (docs/api.md v1.22 item 7),
// kept separate from the dialog so node can test them.
import { whenText } from './time-text.js';

export const ENGINE_LABELS = { claude: 'Claude', codex: 'Codex' };

export const engineLabel = (engine) => ENGINE_LABELS[engine] || engine || 'Agent';

export function sortSessions(list) {
  return [...(list || [])].sort((a, b) => {
    const at = Date.parse(a.updated) || 0;
    const bt = Date.parse(b.updated) || 0;
    if (at !== bt) return bt - at;
    return String(a.title || '').localeCompare(String(b.title || ''));
  });
}

// The server searches title and first prompt; this mirrors it for the list
// already on screen so typing filters immediately.
export function filterSessions(list, q) {
  q = String(q || '').trim().toLowerCase();
  if (!q) return list || [];
  return (list || []).filter((s) => `${s.title || ''}\n${s.firstPrompt || ''}`.toLowerCase().includes(q));
}

export function sessionMeta(s) {
  const parts = [engineLabel(s.engine)];
  if (s.messages) parts.push(`${s.messages} 条消息`);
  return parts.join(' · ');
}

// Last two path segments, enough to tell repos/worktrees apart in a row.
export function shortCwd(cwd) {
  if (!cwd) return '';
  const parts = String(cwd).split('/').filter(Boolean);
  return parts.length <= 2 ? String(cwd) : '…/' + parts.slice(-2).join('/');
}

// ---------- v1.38 历史会话正文搜索 ----------

export const matchRoleLabel = (role) => (role === 'user' ? '你' : role === 'assistant' ? 'Agent' : role || '');

// snippetParts turns the server's rune ranges into alternating plain/hit
// runs. Array.from counts code points, matching the server's rune offsets even
// for CJK and emoji.
export function snippetParts(snippet, ranges) {
  const chars = Array.from(String(snippet || ''));
  const sorted = [...(ranges || [])]
    .map(([start, end]) => [Number(start), Number(end)])
    .filter(([start, end]) => Number.isInteger(start) && Number.isInteger(end) && start >= 0 && end > start)
    .sort((a, b) => a[0] - b[0] || a[1] - b[1]);
  const parts = [];
  let at = 0;
  for (const [rawStart, rawEnd] of sorted) {
    const start = Math.min(chars.length, rawStart);
    const end = Math.min(chars.length, rawEnd);
    if (end <= at) continue;
    if (start > at) parts.push({ text: chars.slice(at, start).join(''), hit: false });
    const from = Math.max(start, at);
    if (end > from) parts.push({ text: chars.slice(from, end).join(''), hit: true });
    at = end;
  }
  if (at < chars.length) parts.push({ text: chars.slice(at).join(''), hit: false });
  return parts;
}

// bodySessions keeps only results that belong to the dialog's workspace and
// takes the displayed title/context from the workspace list. The dialog asks
// loomd for this workspace only (ws=, sessions_ux S3); the join still drops a
// result the workspace list does not have (it gives the title and context).
export function bodySessions(found, workspaceSessions, titleMatches = []) {
  const titles = new Set(titleMatches.map((s) => `${s.engine}\u0000${s.id}`));
  const known = new Map((workspaceSessions || []).map((s) => [`${s.engine}\u0000${s.id}`, s]));
  return (found || []).flatMap((s) => {
    const base = known.get(`${s.engine}\u0000${s.id}`);
    return base && !titles.has(`${s.engine}\u0000${s.id}`) ? [{ ...s, ...base }] : [];
  });
}

export function bodySearchNotice(result) {
  if (result?.truncated) return '搜索语料量太大，结果不完整；请尝试更具体的关键词或稍后重试';
  return '';
}

// The 「用…」 picker of one history row: the CLI profiles of the session's
// engine, preselected the CLI the session belongs to (loomd's `profile`).
// Without one — the original CLI was removed, or loomd could not decide it —
// nothing is preselected: the user picks, the page never swaps in the
// official claude/codex. A preselected profile missing from the catalog is
// still listed, so the row shows what will run.
// resumeProfiles (loomd) names the CLIs whose native home holds this session:
// the others would start a terminal that cannot find it, so they are marked
// 「会话目录不同」. Rows from an older daemon have no such list.
export function sessionCliChoice(profiles, s, label = (name) => name) {
  const usable = Array.isArray(s.resumeProfiles) ? new Set(s.resumeProfiles) : null;
  const options = (Array.isArray(profiles) ? profiles : [])
    .filter((p) => p && p.engine === s.engine && (!p.hidden || p.name === s.profile))
    .map((p) => {
      const unavailable = p.available === false && p.name !== s.profile;
      const otherHome = usable !== null && !usable.has(p.name);
      const note = unavailable ? '（不可用）' : otherHome ? '（会话目录不同）' : '';
      return { value: p.name, label: `用 ${label(p.name)}${note}`, disabled: unavailable || otherHome };
    });
  if (s.profile && !options.some((o) => o.value === s.profile)) {
    options.unshift({ value: s.profile, label: `用 ${label(s.profile)}`, disabled: false });
  }
  if (s.profile) return { options, value: s.profile, placeholder: '' };
  const placeholder = s.profileMissing ? `原 ${label(s.profileMissing)} 已不在，选择 CLI…` : '选择用哪个 CLI…';
  return { options, value: '', placeholder };
}

// ---------- WF-20 筛选 ----------

export const DAY_FILTERS = [
  { id: '', label: '全部时间' },
  { id: 'today', label: '今天' },
  { id: 'yesterday', label: '昨天' },
  { id: '7d', label: '7 天' },
];

// inDay: today / yesterday are local calendar days; 7d is the last seven
// local days including today.
export function inDay(value, day, now = new Date()) {
  if (!day) return true;
  const d = new Date(value);
  if (isNaN(d)) return false;
  const start = new Date(now.getFullYear(), now.getMonth(), now.getDate());
  const dayMs = 24 * 3600 * 1000;
  const t = d.getTime();
  switch (day) {
    case 'today': return t >= start.getTime();
    case 'yesterday': { const y = new Date(start); y.setDate(start.getDate() - 1); return t >= y.getTime() && t < start.getTime(); }
    case '7d': { const w = new Date(start); w.setDate(start.getDate() - 6); return t >= w.getTime() && t < start.getTime() + dayMs; }
    default: return true;
  }
}

const within = (p, root) => p === root || String(p).startsWith(root.endsWith('/') ? root : root + '/');

// applySessionFilters keeps the sessions matching the chips: engine (''
// = every CLI), day (DAY_FILTERS id), roots (the current task's
// directories; null = no task filter) and who ('mine' leaves out the
// sessions a program started, FT90-01; '' = all).
export function applySessionFilters(list, { engine = '', day = '', roots = null, who = '' } = {}, now = new Date()) {
  return (list || []).filter((s) => (!engine || s.engine === engine)
    && inDay(s.updated, day, now)
    && (!roots || roots.some((r) => within(s.cwd || '', r)))
    && (who !== 'mine' || !programSession(s)));
}

// The engines present in a list, in label order, for the CLI chips.
export function sessionEngines(list) {
  const seen = new Set((list || []).map((s) => s.engine).filter(Boolean));
  return [...seen].sort((a, b) => engineLabel(a).localeCompare(engineLabel(b)));
}

// ---------- FT90-01 我开的 / 全部 ----------

export const WHO_FILTERS = [
  { id: 'mine', label: '我开的' },
  { id: 'all', label: '全部' },
];

// A session is a program's when loomd says so (claude -p, an SDK, codex
// exec, an Argo background task). A row without a kind (an older loomd) is
// the user's: nothing is hidden on a guess.
export const programSession = (s) => s?.kind === 'headless';

// originTag is the row's 「worker · <任务名>」 or 程序调用 mark; '' for the user's.
export function originTag(s) {
  if (s?.worker) return `worker · ${s.worker}`;
  return programSession(s) ? '程序调用' : '';
}

export const hiddenProgramsText = (n) => (n > 0 ? `另有 ${n} 个程序调用的会话` : '');

// ---------- sessions_ux r3: S11 / S6 / FT32-02 ----------

// S11: the dialog renders ROW_PAGE rows at a time.
export const ROW_PAGE = 100;
export function pageRows(list, limit = ROW_PAGE) {
  const rows = (list || []).slice(0, limit);
  return { rows, rest: (list || []).length - rows.length };
}

// S6: titles shared by more than one row; those rows also show their start.
export function duplicateTitles(list) {
  const seen = new Set();
  const dup = new Set();
  for (const s of list || []) {
    if (seen.has(s.title)) dup.add(s.title);
    seen.add(s.title);
  }
  return dup;
}

export function startLabel(created, now = new Date()) {
  const when = whenText(created, now);
  return when ? `开始于 ${when}` : '';
}

// FT32-02: the empty library's lines from GET /api/sessions/sources.
export function sourcesNotice(v) {
  if (!v || v.error) return [`读取会话目录失败：${v?.error || '未知错误'}`];
  const dirs = (v.dirs || []).map((d) => `${d.path}（${d.sessions} 个会话）`);
  const lines = [dirs.length ? `找过这些目录：${dirs.join('、')}` : '没有可读的会话目录'];
  if (v.elsewhere) lines.push(`其中 ${v.elsewhere} 个属于其他工作区`);
  if (v.unassigned) lines.push(`${v.unassigned} 个的工作目录不在任何工作区里`);
  for (const u of v.undeclared || []) lines.push(`${u.profile} 未声明 native_home，按引擎默认目录查找；若 wrapper 改了 CLAUDE_CONFIG_DIR / CODEX_HOME，请在「设置 → CLI 配置」填写实际目录`);
  return lines;
}
