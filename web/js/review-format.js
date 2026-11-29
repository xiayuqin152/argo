// Review & comments, web side (docs/api.md v1.9, v1.11, v1.12): the message
// and data contracts this page uses, in one place (see web/docs/review.md).
// Pure module, no DOM: runs under `node --test` too.
//
// page → loomd (the "bridge" feed of the window socket /api/events; the message is the frame's data):
//   {type:"review", context, repo?, mode, base?, head?, run?, mr?}
//   {type:"pickedAgent", requestId, target}            reply to pickAgent
//   {id, result} | {id, error}                         reply to sendNote carrying an id
//   {type:"agentTextResult", requestId, ok, error?}  agentText 的投递回执
// loomd → page (same socket):
//   {type:"pickAgent", requestId, context?}
//   {type:"agentText", requestId, context?, target, text}
//   {type:"sendNote", id?, context?, target, text}
import { whenText } from './time-text.js';
import { bracketed } from './linkage.js';
import { redactText } from './redact.js';

export const REVIEW_MODES = ['worktree', 'branch', 'refs', 'agent', 'mr'];
// Same rule as loomd's ref check (v1.1 /api/git/show): ^[A-Za-z0-9._/@^~-]{1,100}$, no leading "-".
export function refOk(ref) {
  return typeof ref === 'string' && /^[A-Za-z0-9._/@^~-]{1,100}$/.test(ref) && !ref.startsWith('-') && !ref.includes('..');
}
// What to tell the user when refOk fails: a ref may be a branch, a tag or a commit.
export const refError = (label, ref) => `${label}「${ref}」不是有效的分支、标签或提交，请重新输入，例如 main、v1.2、a1b2c3d`;

// MR mode (v1.11) needs a parser for MR links; the site-specific one is
// registered by an optional site module (docs/api.md v1.16). Without
// one, `mode: "mr"` is rejected. parser(input) → {mr, …} | {error}.
let mrParser = null;
export function setMrParser(fn) { mrParser = typeof fn === 'function' ? fn : null; }
export const mrSupported = () => !!mrParser;

// Build a validated bridge `review` message. Throws Error(中文) on bad input.
export function reviewMessage({ context, repo, mode, base, head, run, mr, filter, note }) {
  if (typeof context !== 'string' || !context) throw new Error('缺少上下文');
  if (!REVIEW_MODES.includes(mode)) throw new Error('未知的审阅方式');
  const msg = { type: 'review', context, mode };
  if (repo !== undefined && repo !== null && repo !== '') {
    if (typeof repo !== 'string' || !repo.startsWith('/')) throw new Error('仓库路径不合法');
    msg.repo = repo;
  }
  const b = typeof base === 'string' ? base.trim() : '';
  const hd = typeof head === 'string' ? head.trim() : '';
  if (mode === 'branch' || mode === 'refs') {
    if (b && !refOk(b)) throw new Error(refError('基准', b));
    if (hd && !refOk(hd)) throw new Error(refError('对比', hd));
    if (mode === 'refs' && (!b || !hd)) throw new Error('任意两个引用需要同时填写基准和对比');
    if (b) msg.base = b;
    if (mode === 'refs') msg.head = hd;
  }
  if (mode === 'agent') {
    if (typeof run !== 'string' || !run) throw new Error('缺少 Agent');
    msg.run = run;
  }
  if (mode === 'mr') {
    if (!mrParser) throw new Error('这台 Argo 没有开启 MR 审阅');
    const p = mrParser(mr);
    if (p.error) throw new Error(p.error);
    msg.mr = p.mr;
  }
  // FT71-03: open the review filtered (is:untouched).
  if (filter !== undefined && filter !== null && filter !== '') {
    const f = String(filter).trim();
    if (f.length > 200 || /[\u0000-\u001f]/.test(f)) throw new Error('过滤条件不合法');
    if (f) msg.filter = f;
  }
  // FT126-03, FT71-03: the note to reveal once the view is open; a
  // malformed id is left out (the view still opens).
  if (typeof note === 'string' && /^[\w.:-]{1,128}$/.test(note)) msg.note = note;
  return msg;
}

// FT174-01: one candidate of 「审阅改动」 (GET /api/review/agent-repos):
// 「style/exp · 7 个文件」, a repository it only committed in says so.
export function agentRepoLabel(r) {
  const files = r.files > 0 ? `${r.files} 个文件` : r.commits ? '有提交' : '没有改动的文件';
  return `${r.name} · ${files}`;
}

// FT174-02: one file an Agent left at a workspace root: 「main.gcno · 6.7 MB ·
// 11-04 13:05」 (local time).
export function looseLine(f, now = new Date()) {
  const n = Number(f.size) || 0;
  const size = n < 1024 ? `${n} B` : n < 1024 * 1024 ? `${(n / 1024).toFixed(1)} KB` : `${(n / 1024 / 1024).toFixed(1)} MB`;
  const at = whenText(f.at, now);
  return `${f.name} · ${size}${at ? ` · ${at}` : ''}`;
}

// FT71-03: the session pane line of an Agent the user sent comments to fix
// (GET /api/review/sent), split so 「未改」 can be its own button; null
// without such comments.
export function sentLine(sum) {
  if (!sum || !(sum.total > 0)) return null;
  const unknown = sum.total - (sum.changed || 0) - (sum.unchanged || 0);
  return {
    lead: `你发的 ${sum.total} 条评论：`,
    changed: sum.changed ? `${sum.changed} 条对应代码已改` : '',
    unchanged: sum.unchanged ? `${sum.unchanged} 条未改` : '',
    unknown: unknown > 0 ? `${unknown} 条无法比较` : '',
  };
}

// ---------- unresolved counts ----------
const nonNeg = (n) => (Number.isFinite(n) && n > 0 ? Math.floor(n) : 0);
// One count record (GET list item or pushed {type:"notes"} event) → {repo, open, unread} | null
export function parseCount(x) {
  if (!x || typeof x !== 'object' || typeof x.repo !== 'string' || !x.repo) return null;
  return { repo: x.repo, open: nonNeg(x.open), unread: nonNeg(x.unread) };
}
// Counts of a sidebar item ({roots}) from Map(repo -> {open, unread}).
export function countsFor(map, roots) {
  let open = 0, unread = 0;
  for (const r of roots || []) { const c = map.get(r); if (c) { open += c.open; unread += c.unread; } }
  return { open, unread };
}
export function countLabel({ open, unread }) {
  return [open ? `${open} 条未解决评论` : '', unread ? '有新回答' : ''].filter(Boolean).join('，');
}

// ---------- 问 Agent ----------
// The pickAgent dialog's choice → the bridge `target`.
//   {kind:"recent", terminal} | {kind:"agent", run} | {kind:"new", cli} | null (cancelled)
// choice.name (who the user saw) travels along so the extension can say
// whom it sent to and loomd can name the thread's target (RV-04).
export function pickedTarget(choice) {
  if (!choice) return null;
  const named = (t) => (typeof choice.name === 'string' && choice.name ? { ...t, name: choice.name.slice(0, 200) } : t);
  if (choice.kind === 'recent' && typeof choice.terminal === 'string' && choice.terminal) {
    return named(typeof choice.run === 'string' && choice.run ? { terminal: choice.terminal, run: choice.run } : { terminal: choice.terminal });
  }
  if (choice.kind === 'agent' && typeof choice.run === 'string' && choice.run) return named({ run: choice.run });
  if (choice.kind === 'agent' && typeof choice.terminal === 'string' && choice.terminal) return named({ terminal: choice.terminal });
  if (choice.kind === 'new' && typeof choice.cli === 'string' && choice.cli) return named({ newTask: { cli: choice.cli } });
  return null;
}
// RV-04: a follow-up in a thread goes to the thread's previous target when
// it is still there: the same live Agent run (its terminal may have
// changed), or the same CLI for a read-only answer. A terminal alone is not
// enough (BG1-24): after its Agent ended it may run another one, so the user
// confirms. null: the user picks again. agents: Map run → {terminal};
// live(id) tells a live Agent terminal.
export function followAnswer(prev, { agents, live }) {
  if (!prev || typeof prev !== 'object') return null;
  const name = typeof prev.name === 'string' && prev.name ? { name: prev.name.slice(0, 200) } : {};
  if (typeof prev.run === 'string' && prev.run) {
    const a = agents.get(prev.run);
    if (a?.terminal && live(a.terminal)) return { run: prev.run, ...name };
  }
  if (!prev.run && !prev.terminal && typeof prev.cli === 'string' && prev.cli) return { newTask: { cli: prev.cli }, ...name };
  return null;
}
// WF-07: the live Agents working in the comment's repository (cwd at or under
// it), most recently active first: working or waiting ones before the rest,
// then by when their state last changed. cwdOf/alive/since read the page's
// state; repo is the git top level the extension sent.
//
// RP-N: an Agent belongs to the innermost repository around its cwd, so one
// working in a repository nested in repo (gitRoots: the workspace's git
// roots) is not repo's. aliases are other names of repo (a workspace root
// reached through a symlink, from loomd); every path is compared literally.
export function repoAgents(list, repo, { cwdOf, alive, since, aliases = [], gitRoots = [] }) {
  if (typeof repo !== 'string' || !repo.startsWith('/')) return [];
  const clean = (p) => p.replace(/\/+$/, '') || '/';
  const under = (p, r) => p === r || p.startsWith(r === '/' ? '/' : r + '/');
  const names = [repo, ...aliases].filter((p) => typeof p === 'string' && p.startsWith('/')).map(clean);
  const nested = gitRoots.filter((g) => typeof g === 'string' && g.startsWith('/')).map(clean)
    .filter((g) => !names.includes(g) && names.some((n) => under(g, n)));
  const mine = (p) => typeof p === 'string' && names.some((n) => under(p, n)) && !nested.some((g) => under(p, g));
  const now = (a) => (a.state === 'working' || a.state === 'waiting' ? 1 : 0);
  return list.filter((a) => alive(a) && mine(cwdOf(a)))
    .map((a, i) => ({ a, i }))
    .sort((x, y) => now(y.a) - now(x.a) || since(y.a) - since(x.a) || x.i - y.i)
    .map((x) => x.a);
}
// FT71-01: what the compare dialog says about an empty base: the base each
// repository will use (loomd's default-base: value and source). list is
// [{name, info}] for the repositories compared; info null when not known.
export function baseHint(list, fallback = '默认 origin/HEAD 指向的分支') {
  const known = list.filter((x) => x.info && x.info.label);
  if (!known.length || known.length < list.length) return { placeholder: fallback, label: '' };
  const labels = [...new Set(known.map((x) => x.info.label))];
  if (labels.length === 1) return { placeholder: `默认：${labels[0]}`, label: labels[0] };
  return { placeholder: '默认：每个仓库各自的基准（悬停查看）', label: '各仓库的默认基准', title: known.map((x) => `${x.name}：${x.info.label}`).join('\n') };
}
export const requestIdOk = (id) => typeof id === 'string' && id.length > 0 && id.length <= 128;

export const NOTE_MAX = 64 << 10;
// Note text coming from the bridge is typed into a terminal: keep \n and \t,
// fold CR/CRLF to \n, drop every other control character (so ESC[201~ cannot
// end the bracketed paste early and nothing is "typed" as a key), mask
// credentials, then cap the size.
export function cleanNote(text) {
  if (typeof text !== 'string') return '';
  let s = text.replace(/\r\n?/g, '\n').replace(/[\u0000-\u0008\u000b-\u001f\u007f-\u009f]/g, '');
  s = redactText(s);
  if (s.length > NOTE_MAX) s = s.slice(0, NOTE_MAX);
  return s;
}
// v1.10: Agent terminals always get a bracketed paste; plain shells only when they turned on 2004.
export function notePayload(text, { agent, bracketedMode }) {
  const s = cleanNote(text);
  if (!s) return '';
  return agent || bracketedMode ? bracketed(s) : s;
}
// Resolve a sendNote target against what the page knows.
//   terms: Map(id -> {agent?}); agents: Map(run -> {terminal})
// → {terminal} | {error}
export function resolveNoteTarget(target, { terms, agents }) {
  if (!target || typeof target !== 'object') return { error: '缺少目标 Agent' };
  if (target.newTask) return { error: '新开只读解答由 Argo 启动，不经过页面写入' };
  if (typeof target.terminal === 'string' && target.terminal) {
    return terms.has(target.terminal) ? { terminal: target.terminal } : { error: '目标终端不在当前工作区' };
  }
  if (typeof target.run === 'string' && target.run) {
    const a = agents.get(target.run);
    return a?.terminal && terms.has(a.terminal) ? { terminal: a.terminal } : { error: '目标 Agent 不在当前工作区' };
  }
  return { error: '缺少目标 Agent' };
}

// ---------- 把未解决评论交给 Agent (RV-02) ----------
// One repository's share (pickAgent purpose "handoff"): only its own live
// Agents are offered; with none, the other live Agents for an explicit
// choice (nothing preselected) or skipping. Never another repository's Agent
// by default.
export function handoffAgents(list, repo, deps) {
  const own = repoAgents(list, repo, deps);
  return { own, others: own.length ? [] : list.filter((a) => deps.alive(a)) };
}
// The handoff dialog's answer → the bridge target: {run} | {skip:true} | null (cancelled).
export function handoffTarget(choice) {
  if (choice === 'skip') return { skip: true };
  if (choice && typeof choice.run === 'string' && choice.run) return { run: choice.run };
  return choice && typeof choice.terminal === 'string' && choice.terminal ? { terminal: choice.terminal } : null;
}
