// Same-task race (docs/api.md v1.36), the parts without DOM: how a comparison
// row reads, what a pick will do, the start request, and how race members are
// grouped in the team list. node --test web/dev/test/race.test.mjs
import { validAutonomy } from './autonomy.js';
import { stampName } from './taskrules.js';
import { statusText } from './status-words.js';
import { ignoredText } from './worktrees-model.js';
import { freshOf, totalOf, formatCost } from './usagestats-model.js';
import { formatTokens } from './usage.js';

export const DEFAULT_AUTONOMY = 'full'; // the same default as `loomd task start`
export const MIN_MEMBERS = 2;

// "1m05s", "42s"; null when the member has not started.
export function durationText(sec) {
  if (!Number.isFinite(sec) || sec < 0) return '—';
  if (sec < 60) return `${sec}s`;
  const m = Math.floor(sec / 60), s = sec % 60;
  if (m < 60) return `${m}m${String(s).padStart(2, '0')}s`;
  return `${Math.floor(m / 60)}h${String(m % 60).padStart(2, '0')}m`;
}

export const changeText = (c) => `+${c?.added || 0} −${c?.deleted || 0}`;

// The state column: process state plus the worker's own outcome.
const STATE = { queued: statusText('queued'), starting: '启动中', running: statusText('running'), done: statusText('done'), failed: '失败', cancelled: '已取消', crashed: '崩溃', missing: '任务丢失' };
const OUTCOME = { reported_done: '汇报完成', partial: '部分完成', blocked: '受阻', unreported: '缺汇报', protocol_error: '协议错误', unsupported: '不支持', failed: '执行失败', cancelled: '已取消' };
export function stateText(m) {
  const base = STATE[m.state] || m.state || '未知';
  const out = OUTCOME[m.outcome];
  return out && !['failed', 'cancelled'].includes(m.outcome) ? `${base} · ${out}` : base;
}
export const stateTone = (m) => {
  if (m.outcome === 'reported_done') return 'ok';
  if (['failed', 'crashed', 'cancelled', 'protocol_error', 'blocked', 'missing'].includes(m.state) || ['failed', 'blocked', 'protocol_error'].includes(m.outcome)) return 'bad';
  if (['queued', 'starting', 'running'].includes(m.state)) return 'active';
  return 'warn';
};

// The 「Token / 费用」 column (FT56-04): the member session's tokens in the
// usage statistics' main figure (uncached input + output + cache write, no
// cache reads), its cost when the price table names the models, and the
// counters in the title. A cost missing some models ends in 「+」.
export function usageCell(u) {
  if (!u) return { text: '—', title: '还没有会话记录：成员还没开始，或它的 CLI 不写本地会话', dim: true };
  const n = (v) => formatTokens(v) || '0';
  const priced = u.cost !== undefined && u.cost !== null;
  const text = n(freshOf(u)) + (priced ? ' · ' + formatCost(u.cost, u.currency) + (u.costPartial ? '+' : '') : '');
  const lines = [
    `Token ${n(freshOf(u))}（未缓存输入 + 输出 + 缓存写，不含缓存读）`,
    `未缓存输入 ${n(u.input)} · 输出 ${n(u.output)} · 缓存读 ${n(u.cacheRead)} · 缓存写 ${n(u.cacheWrite)}`,
    `含缓存读共 ${n(totalOf(u))} · ${u.requests || 0} 次请求`,
    priced ? `估算花费 ${formatCost(u.cost, u.currency)}` : '价格表里没有这些模型：只显示 Token（价格按 config.json 的 usage.pricing 估算）',
  ];
  if (u.costPartial && u.unpriced?.length) lines.push('部分模型未定价：' + u.unpriced.join('、'));
  if (u.error) lines.push('会话记录有一部分没读出来：' + u.error);
  return { text, title: lines.join('\n'), dim: false };
}

// The check column. Wording matches `loomd task race status`.
export function checkInfo(c) {
  const code = c?.exitCode != null ? ` exit ${c.exitCode}` : '';
  switch (c?.state) {
    case 'none': return { text: '未设置检查', tone: 'idle' };
    case 'waiting': return { text: '等待完成', tone: 'idle' };
    case 'checking': return c.queue ? { text: '排队中', tone: 'idle' } : { text: '检查中', tone: 'active' };
    case 'passed': return { text: '通过', tone: 'ok' };
    case 'failed': return { text: '失败' + code, tone: 'bad' };
    case 'timeout': return { text: '超时', tone: 'bad' };
    case 'skipped': return { text: '未运行', tone: 'idle' };
    case 'cancelled': return { text: '已取消', tone: 'idle' };
    default: return { text: '出错', tone: 'bad' };
  }
}
export function checkTitle(c) {
  if (!c || c.state === 'none') return '这次比较没有设置检查命令';
  const lines = [c.command ? `命令：${c.command}` : '', c.queue ? `排队：${c.queue}` : '', c.error || '', c.durationMs ? `用时 ${(c.durationMs / 1000).toFixed(1)}s` : '', c.log ? `日志：${c.log}` : '', ...(c.tail?.length ? ['末尾输出：', ...c.tail] : [])];
  return lines.filter(Boolean).join('\n');
}

// A race is pickable once every member ended and no check is still running,
// and only once (a pick records the winner).
export function pickBlocker(view) {
  if (!view) return '还在读取';
  if (view.winner) return `已选择 ${view.winner}`;
  if (!view.settled) return '等所有成员结束、检查跑完后才能选';
  return '';
}

// What picking `member` will do, for the confirmation dialog.
export function pickPlan(view, member) {
  const winner = view.members.find((m) => m.name === member);
  if (!winner) throw new Error(`没有成员 ${member}`);
  const losers = view.members.filter((m) => m.name !== member);
  return {
    winner,
    remove: losers.filter((m) => !m.worktreeRemoved).map((m) => ({ name: m.name, path: m.path, dirty: (m.uncommitted?.files || 0) > 0 })),
    keep: view.members.map((m) => m.branch),
    base: view.base,
    winnerDirty: (winner.uncommitted?.files || 0) > 0,
  };
}

// Run the pick confirmation without letting a stale view (pickPlan throws when
// the member disappeared) or a network failure escape as an unhandled
// rejection. Returns {done, error}; a user cancel is {done:false, error:''}.
export async function pickSafely(dialog, view, member) {
  try { return { done: (await dialog(view, member)) === true, error: '' }; }
  catch (e) { return { done: false, error: e?.message || String(e) }; }
}

// A pick refused only because a loser worktree holds files matched by
// .gitignore. The server answers 409 {code:"ignored_files", worktrees:[…]};
// the page must key off the code, not the error text.
export function ignoredRefusal(err) {
  if (!err || err.status !== 409 || err.body?.code !== 'ignored_files') return null;
  const list = Array.isArray(err.body.worktrees) ? err.body.worktrees : [];
  return list.length ? list : null;
}

// The confirmation line for one refused loser. ignoredText is the worktree
// manager's wording, imported so both dialogs cannot drift apart.
export function ignoredLine(w) {
  const who = w?.member ? `败者工作树 ${w.member} ` : `工作树 ${w?.path || ''} `;
  return who + ignoredText(w);
}

// What cancelling the second confirmation leaves behind.
export function ignoredCancelNote(view) {
  return view?.winner
    ? `已取消：工作树保留，已选定的赢家 ${view.winner} 不受影响。`
    : '已取消：工作树保留，没有记录胜者，也没有改动任何东西。';
}

// FT56-02: members ticked for a member-to-member diff, at most two; ticking
// a third drops the oldest tick. Names no longer in the view are dropped.
export function pairToggle(picked, name, on, view) {
  const live = new Set((view?.members || []).map((m) => m.name));
  const rest = (picked || []).filter((n) => n !== name && live.has(n));
  return (on ? [...rest, name] : rest).slice(-2);
}

// The openReview fields comparing two ticked members, in table order: the
// earlier row is the base, the later one the head. null unless exactly two.
export function pairReview(view, picked) {
  if (!view || picked?.length !== 2) return null;
  const rows = view.members.filter((m) => picked.includes(m.name));
  if (rows.length !== 2) return null;
  return { mode: 'refs', repo: view.repo, base: rows[0].branch, head: rows[1].branch };
}

// FT56-05: who member `from`'s changes can go to. A target must have ended
// (the reference is sent as a continuation of its session). The winner is
// the default once picked; before that the first ended member.
export function shareTargets(view, from) {
  const list = (view?.members || []).filter((m) => m.name !== from).map((m) => ({
    name: m.name,
    why: ['queued', 'starting', 'running'].includes(m.state) ? '还在运行，结束后才能发给它' : '',
  }));
  const ok = (n) => list.some((x) => x.name === n && !x.why);
  const selected = view?.winner && ok(view.winner) ? view.winner : list.find((x) => !x.why)?.name || '';
  return { list, selected };
}

// The preview line under the share dialog's file list.
export function sharePreviewText(p) {
  if (!p?.files?.length) return '这个范围里它没有改动，换一个范围再试';
  const kib = p.bytes < 10240 ? (p.bytes / 1024).toFixed(1) : String(Math.round(p.bytes / 1024));
  return `${p.files.length} 个文件，diff ${kib} KiB，` + (p.full ? '原样附上' : '太大：只发分支名、文件列表和查看命令，让对方自己 git diff');
}

// The POST /api/tasks/race body of the 「同题对比…」 dialog. mode 'clis' is one
// member per CLI; mode 'role' is `count` members of one role (FT56-01), the
// way `loomd task race start --role r --count k` does it. An empty base keeps
// the server's default (the repository's current branch).
export const MAX_ROLE_COUNT = 5;
export function startBody({ workspace, repo, prompt, mode = 'clis', clis, role, count, base, check, autonomy, name, run }) {
  const p = String(prompt || '').trim();
  if (!repo) throw new Error('请选择仓库');
  if (!p) throw new Error('请填写提示词');
  const body = { workspace, repo, name, prompt: p };
  if (mode === 'role') {
    if (!role) throw new Error('请选择角色');
    const n = Number(count);
    if (!Number.isInteger(n) || n < MIN_MEMBERS || n > MAX_ROLE_COUNT) throw new Error(`份数要在 ${MIN_MEMBERS}–${MAX_ROLE_COUNT} 之间`);
    Object.assign(body, { role, count: n });
  } else {
    const list = [...new Set(clis || [])];
    if (list.length < MIN_MEMBERS) throw new Error(`至少选 ${MIN_MEMBERS} 个 CLI`);
    body.clis = list;
  }
  if (autonomy && !validAutonomy(autonomy)) throw new Error('权限级别不合法');
  body.autonomy = autonomy || DEFAULT_AUTONOMY;
  const b = String(base || '').trim();
  if (b.startsWith('-')) throw new Error('基线不能以 - 开头');
  if (b) body.base = b;
  const c = String(check || '').trim();
  if (c) body.check = c;
  if (run) body.run = run;
  return body;
}

// race-MMDD-HHMMSS, local time: unique per second, readable in a branch list.
export const raceName = (now = new Date()) => stampName('race', now);

// CLIs that can run background tasks: Claude or Codex engine, installed.
export const raceCandidates = (profiles) => (profiles || []).filter((p) => (p.engine === 'claude' || p.engine === 'codex') && p.available !== false);
// Roles that can run N copies: the same rule on the role's CLI (GET /api/roles
// carries its engine and availability).
export const raceRoles = (roles) => raceCandidates(roles);

// ---- team list grouping ----
export const raceOf = (record) => record?.task?.race || null;

// Race members stay together at the position of the race's first member; the
// leader (index 0) and everything else keep their order. Contiguous tree
// descendants (`treeDepth` deeper than the race row) stay attached to their parent.
export function groupRaceMembers(records) {
  const groups = new Map(), out = [];
  for (let i = 0; i < records.length; i++) {
    const record = records[i];
    const id = i && raceOf(record)?.id;
    if (!id) { out.push(record); continue; }
    if (!groups.has(id)) {
      const members = [];
      groups.set(id, members);
      out.push(members);
    }
    const bucket = groups.get(id);
    bucket.push(record);
    if (Number.isFinite(record.treeDepth)) {
      const baseDepth = record.treeDepth;
      while (i + 1 < records.length && Number.isFinite(records[i + 1].treeDepth) && records[i + 1].treeDepth > baseDepth) {
        bucket.push(records[++i]);
      }
    }
  }
  return out.flat();
}

// {key, label, id, count} for the group a record belongs to, else null.
export function raceGroupOf(records, record) {
  let race = raceOf(record);
  if (Number.isFinite(record?.treeDepth) && record.treeDepth > 1 && Array.isArray(records)) {
    const idx = records.indexOf(record);
    let targetDepth = record.treeDepth;
    for (let j = idx - 1; j >= 1; j--) {
      const d = records[j]?.treeDepth;
      if (!Number.isFinite(d)) break;
      if (d < targetDepth) {
        targetDepth = d;
        const ancRace = raceOf(records[j]);
        if (ancRace) race = ancRace;
        if (d <= 1) break;
      }
    }
  }
  if (!race) return null;
  const count = records.filter((x) => raceOf(x)?.id === race.id).length;
  return { key: 'race:' + race.id, id: race.id, label: `同题对比 ${race.id}`, count };
}
