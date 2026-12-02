// Pure model for worktree management (docs/api.md v1.44). The dialog and the
// node tests share these decisions; no DOM here.
import { relText } from './time-text.js';

export const FILTERS = [
  { id: 'all', label: '全部' },
  { id: 'safe', label: '可安全删除' },
  { id: 'dirty', label: '有改动' },
  { id: 'unmerged', label: '未合入' },
  { id: 'invalid', label: '失效' },
  // W-07 presets. 「陈旧可删」 is the server's `stale` (safe + 14 days without
  // a commit or a directory change); 「已合入但有改动」 is for review only and
  // never gets a batch delete.
  { id: 'stale', label: '陈旧可删', title: '可安全删除，且最后提交和目录修改都在 14 天前' },
  { id: 'mergedDirty', label: '已合入但有改动', title: '分支已合入但还有未提交的改动；只用于逐个复核，不提供批量删除' },
  // FT139-01: commits the confirmed prune saved under refs/argo/rescue/.
  { id: 'rescued', label: '已保存的提交', title: '清理失效记录时保存到 refs/argo/rescue/ 的提交：可以重建 worktree、审阅或删除' },
  // External worktrees found under the Project's scan roots (2026-11-10).
  // Hidden by default; shown/adopted one tree at a time and never batch-deleted.
  { id: 'external', label: '外部工作树', title: '扫描根里发现、但不是 Argo 创建的工作树：默认隐藏，可单独显示或接管' },
];

export const isInvalid = (e) => !!(e?.prunable || e?.missing);
export const isDirty = (e) => (e?.tracked || 0) + (e?.untracked || 0) > 0;
export const isUnmerged = (e) => !!e && !e.main && !isInvalid(e) && !!e.baseCommit && !e.merged;
export const hasIgnored = (e) => (e?.ignored || 0) > 0;
export const hasProtection = (e) => Array.isArray(e?.keepReasons) && e.keepReasons.length > 0;
export const isGitSafe = (e) => typeof e?.gitSafe === 'boolean' ? e.gitSafe : !!e?.safe;
export const KEEP_GROUPS = [
  { id: 'editor', label: '编辑器未保存' },
  { id: 'review', label: '审阅评论' },
  { id: 'link', label: 'MR / 需求' },
  { id: 'context', label: '最近上下文' },
];

// MR states are normalized by the optional adapter: open | merged | closed,
// with a separate draft flag. Only active review work is a keep reason. An
// absent or unrecognized status is conservatively treated as open.
export function mrKeepReason(mr) {
  if (!mr || mr.status === 'merged' || mr.status === 'closed') return null;
  const state = [mr.draft ? '草稿' : '', mr.status || 'open'].filter(Boolean).join(' · ');
  return {
    kind: 'link',
    label: `关联 MR !${mr.number}（${state}）`,
    items: [{
      label: mr.title || mr.url || `!${mr.number}`,
      stamp: JSON.stringify([mr.id, mr.number, mr.status, mr.draft, mr.head, mr.updated, mr.url]),
    }],
  };
}
// Stale can only narrow the Git-safe set. Non-Git keep reasons move the row to
// the same explicit review instead of silently dropping it from cleanup.
export const isStale = (e) => isGitSafe(e) && (typeof e?.gitStale === 'boolean' ? e.gitStale : !!e?.stale);
export const isMergedDirty = (e) => !!e && !e.main && !isInvalid(e) && !!e.merged && isDirty(e);

// Processes outside Argo working in a worktree (a CLI typed by hand, a
// script, another terminal multiplexer). The server names the host; the page
// owns the words.
export const HOST_LABELS = {
  terminal: '终端', orca: 'Orca 终端', tmux: 'tmux', screen: 'screen', script: '脚本', background: '后台',
  vscode: 'VS Code', iterm: 'iTerm', wezterm: 'WezTerm', warp: 'Warp', hyper: 'Hyper',
  tabby: 'Tabby', ghostty: 'Ghostty', kitty: 'kitty', alacritty: 'Alacritty',
};
export const hostLabel = (host) => HOST_LABELS[host] || (host ? String(host) : '');
const isOccupant = (o) => !!o && typeof o.pid === 'number';
export const occupantsOf = (e) => (Array.isArray(e?.occupants) ? e.occupants.filter(isOccupant) : []);
export const agentOccupants = (e) => (Array.isArray(e?.occupants) ? e.occupants.filter((o) => isOccupant(o) && o.agent) : []);
export const otherOccupants = (e) => (Array.isArray(e?.occupants) ? e.occupants.filter((o) => isOccupant(o) && !o.agent) : []);
export const hasOccupants = (e) => Array.isArray(e?.occupants) && e.occupants.some(isOccupant);
const hasAgentOccupant = (e) => Array.isArray(e?.occupants) && e.occupants.some((o) => isOccupant(o) && o.agent);

// idleText renders the server's idle seconds; -1 means the first observation
// of the process, so its earlier activity is unknown (not "idle 0 seconds").
export function idleText(seconds) {
  if (typeof seconds !== 'number' || Number.isNaN(seconds)) return '';
  if (seconds < 0) return '空闲时长未知';
  if (seconds < 5) return '刚刚活动';
  if (seconds < 60) return `空闲 ${Math.floor(seconds)} 秒`;
  if (seconds < 3600) return `空闲 ${Math.floor(seconds / 60)} 分钟`;
  if (seconds < 86400) return `空闲 ${Math.floor(seconds / 3600)} 小时`;
  return `空闲 ${Math.floor(seconds / 86400)} 天`;
}

export function occupantText(o) {
  const parts = [o?.command || '进程', `pid ${o?.pid}`];
  const host = hostLabel(o?.host);
  if (host) parts.push(host);
  const idle = idleText(o?.idleSeconds);
  if (idle) parts.push(idle);
  return parts.join(' · ');
}

export const occupantSummary = (list) => (Array.isArray(list) ? list : []).map(occupantText).join('；');

// ignoredText is the warning a delete confirmation must show for a worktree
// whose .gitignore-matched files would be removed with it.
export function ignoredText(e) {
  const n = e?.ignored || 0;
  if (!n) return '';
  const samples = Array.isArray(e.ignoredSample) ? e.ignoredSample : [];
  const hint = samples.length ? `（如 ${samples.join('、')}${n > samples.length ? '…' : ''}）` : '';
  return `包含 ${n} 个被 .gitignore 忽略的文件${hint}，删除后无法恢复`;
}

export function matches(e, filter) {
  switch (filter) {
    case 'safe': return !!e?.safe;
    case 'dirty': return isDirty(e);
    case 'unmerged': return isUnmerged(e);
    case 'invalid': return isInvalid(e);
    case 'stale': return isStale(e);
    case 'mergedDirty': return isMergedDirty(e);
    default: return true;
  }
}

export const filterEntries = (list, filter) => (Array.isArray(list) ? list.filter((e) => matches(e, filter)) : []);

export function counts(list) {
  const out = { total: 0, safe: 0, safeIgnored: 0, dirty: 0, unmerged: 0, invalid: 0, running: 0, locked: 0, stale: 0, staleIgnored: 0, mergedDirty: 0 };
  for (const e of list || []) {
    out.total++;
    const ignored = hasIgnored(e);
    const dirty = isDirty(e);
    const invalid = isInvalid(e);
    const stale = isStale(e);
    if (e.safe) {
      out.safe++;
      if (ignored) out.safeIgnored++;
    }
    if (dirty) out.dirty++;
    if (!e.main && !invalid && !!e.baseCommit && !e.merged) out.unmerged++;
    if (invalid) out.invalid++;
    if (e.running) out.running++;
    if (e.locked) out.locked++;
    if (stale) {
      out.stale++;
      if (ignored) out.staleIgnored++;
    }
    if (!e.main && !invalid && !!e.merged && dirty) out.mergedDirty++;
  }
  return out;
}

// The batch button follows the filter: 「陈旧可删」 removes only stale entries
// (the server re-checks with staleOnly), 「已合入但有改动」 has none, every
// other filter keeps the safe batch.
export function batchPlan(list, filter) {
  if (filter === 'rescued') return { kind: 'none', entries: [], reason: '保存的提交逐个处理' };
  if (filter === 'mergedDirty') return { kind: 'none', entries: [], reason: '复核用：逐个查看改动，不提供批量删除' };
  if (filter === 'stale') return { kind: 'stale', entries: (list || []).filter(isStale) };
  return { kind: 'safe', entries: (list || []).filter((e) => e.safe || (isGitSafe(e) && hasProtection(e) && !e.protectionError && !e.adopted)) };
}

// The remove-safe body: exactly the confirmed paths (WS-1).
export function batchRequest(entries, { deleteBranch = false, includeIgnored = false, staleOnly = false } = {}) {
  return {
    deleteBranch, includeIgnored, staleOnly,
    paths: (entries || []).map((e) => e.path),
    expectedHeads: Object.fromEntries((entries || []).map((e) => [e.path, e.head || ''])),
  };
}

// 「清理失效记录」 (BG80-01): the stale records the dialog lists. A record
// whose HEAD commit no branch or tag holds (`unreferenced`) is only cleared
// when the user ticks 「先保存提交」 for it.
export function prunePlan(list) {
  return (list || []).filter((e) => !e.main && isInvalid(e)).map((e) => ({
    path: e.path,
    what: e.branch ? `分支 ${e.branch}` : `分离 HEAD ${String(e.head || '').slice(0, 8)}`,
    unreferenced: !!e.unreferenced,
  }));
}

// The prune body: the confirmed paths; rescue only for ticked unreferenced
// rows. An unreferenced row without the tick is left out entirely.
export function pruneRequest(plan, rescue = new Set()) {
  const rows = (plan || []).filter((r) => !r.unreferenced || rescue.has(r.path));
  return { paths: rows.map((r) => r.path), rescue: rows.filter((r) => r.unreferenced).map((r) => r.path) };
}

// Saved commits matching the search (repository, name, subject), newest
// first; rescueText is the row's second line.
export function rescuedRows(list, q) {
  const src = Array.isArray(list) ? list : [];
  const terms = String(q || '').toLowerCase().split(/\s+/).filter(Boolean);
  const filtered = terms.length
    ? src.filter((r) => {
      const hay = [r.repoName, r.repo, r.name, r.subject].filter(Boolean).join('\n').toLowerCase();
      return terms.every((t) => hay.includes(t));
    })
    : src.slice();
  return filtered.sort((a, b) => String(b.time || '').localeCompare(String(a.time || '')));
}
export function rescueText(r, now = Date.now()) {
  const ahead = r.ahead ? `领先 ${r.base || '默认分支'} ${r.ahead} 个提交` : `已在 ${r.base || '默认分支'} 里`;
  return [String(r.commit || '').slice(0, 9), r.subject || '', relText(r.time, now), ahead].filter(Boolean).join(' · ');
}

// Text search over repository, path and branch. Every whitespace-separated
// term must appear (case-insensitive) in one of them.
export function searchEntries(list, q) {
  const terms = String(q || '').toLowerCase().split(/\s+/).filter(Boolean);
  if (!terms.length) return Array.isArray(list) ? list : [];
  return (list || []).filter((e) => {
    const hay = [e.repoName, e.repo, e.path, e.branch].filter(Boolean).join('\n').toLowerCase();
    return terms.every((t) => hay.includes(t));
  });
}

export const SORTS = [
  { id: 'path', label: '按路径' },
  { id: 'recent', label: '最后提交：新→旧' },
  { id: 'oldest', label: '最后提交：旧→新' },
  { id: 'size', label: '大小：大→小' },
];

const commitMs = (e) => { const t = Date.parse(e?.lastCommit || ''); return Number.isNaN(t) ? null : t; };
// Sorting keeps the main checkout first inside its repository; unknown dates
// and sizes go last whatever the direction.
export function sortEntries(list, sort) {
  const src = list || [];
  if (sort !== 'recent' && sort !== 'oldest' && sort !== 'size') return src.slice();
  const bySize = sort === 'size';
  const asc = sort === 'oldest';
  const rows = src.map((e, i) => [e, i, bySize ? (e?.sizeBytes ?? null) : commitMs(e)]);
  rows.sort((a, b) => {
    const mainDiff = b[0].main - a[0].main;
    if (mainDiff) return mainDiff;
    const ka = a[2], kb = b[2];
    if (ka !== kb) {
      if (ka === null) return 1;
      if (kb === null) return -1;
      const d = asc ? ka - kb : kb - ka;
      if (d) return d;
    }
    return a[1] - b[1];
  });
  return rows.map((r) => r[0]);
}

// Rows grouped by repository in first-seen order (the server sorts by repo).
export function groupEntries(list) {
  const groups = new Map();
  for (const e of list || []) {
    const key = e.repo || '';
    if (!groups.has(key)) groups.set(key, { repo: key, name: e.repoName || key.split('/').pop() || key, entries: [] });
    groups.get(key).entries.push(e);
  }
  return [...groups.values()];
}

// statusText returns the one-line state shown in the table.
// BG132-01: loomd could not read the initialisation state; the row is kept
// like an initialising one, but says why.
const setupUnknown = (e) => e.setupState === 'unknown';

export function statusText(e) {
  if (!e) return '—';
  if (e.main) return '主检出';
  if (isInvalid(e)) return '失效';
  if (e.locked) return '已锁';
  if (e.running || hasAgentOccupant(e)) return '运行中';
  if (hasOccupants(e)) return '有进程占用';
  if (e.occupantsUnknown) return '占用情况未知';
  if (e.adopted) return '接管保留';
  if (e.protectionError) return '状态未知';
  if (e.initializing) return setupUnknown(e) ? '初始化状态未知' : '初始化中';
  if (isDirty(e)) return '有改动';
  if (isUnmerged(e)) return e.squashMerged ? '可能已 squash 合入' : '未合入';
  if (hasProtection(e)) return '需复核';
  if (e.safe) return '可安全删除';
  return '—';
}

export function statusTone(e) {
  if (!e) return '';
  if (e.main) return 'dim';
  if (isInvalid(e)) return 'warn';
  if (e.locked || e.running || e.occupantsUnknown || hasOccupants(e) || e.initializing || e.adopted || e.protectionError || hasProtection(e)) return 'warn';
  if (isDirty(e) || isUnmerged(e)) return '';
  return e.safe ? 'ok' : '';
}

// removalPlan explains what a delete would lose and whether the row may be
// deleted at all. `blocked` means no delete button (main checkout, locked,
// running, adopted, unreadable protection, or a stale record that needs prune).
export function removalPlan(e) {
  if (!e) return { blocked: '没有这条记录', reasons: [], files: [], unmergedCommits: 0, force: false };
  if (e.main) return { blocked: '主检出不能删除', reasons: [], files: [], unmergedCommits: 0, force: false };
  if (e.locked) return { blocked: '工作树被锁定，请先 git worktree unlock', reasons: [], files: [], unmergedCommits: 0, force: false };
  const agents = [];
  const others = [];
  if (Array.isArray(e.occupants)) {
    for (let i = 0; i < e.occupants.length; i++) {
      const o = e.occupants[i];
      if (!isOccupant(o)) continue;
      if (o.agent) agents.push(o);
      else others.push(o);
    }
  }
  if (e.running || agents.length) {
    return {
      blocked: agents.length ? `有正在运行的 Agent：${occupantSummary(agents)}，先停止它` : '有运行中的 Agent 或终端，先停止它',
      reasons: [], files: [], unmergedCommits: 0, force: false,
    };
  }
  if (e.adopted) return { blocked: '这是任务接管的已有工作树，Argo 不删除；需要时自行用 git worktree remove', reasons: [], files: [], unmergedCommits: 0, force: false };
  if (e.protectionError) return { blocked: `非 Git 保留状态没有读到，暂不删除：${e.protectionError}`, reasons: [], files: [], unmergedCommits: 0, force: false };
  if (e.initializing) return { blocked: setupUnknown(e) ? `${e.setupError || '工作树初始化状态未知'}，暂不删除` : '正在初始化，等初始化结束再删除', reasons: [], files: [], unmergedCommits: 0, force: false };
  if (isInvalid(e)) return { blocked: '目录已不存在，请用「清理失效记录」', reasons: [], files: [], unmergedCommits: 0, force: false };
  const gitReasons = [];
  const files = Array.isArray(e.changedFiles) ? e.changedFiles : [];
  if (e.tracked) gitReasons.push(`${e.tracked} 个已跟踪改动`);
  if (e.untracked) gitReasons.push(`${e.untracked} 个未跟踪文件`);
  if (e.baseCommit && !e.merged) gitReasons.push(`分支未合入 ${e.base || 'base'}${e.squashMerged ? '（可能已 squash 合入）' : ''}`);
  // Processes are shown as their own chips in the row and as a group in the
  // review dialog, so they stay out of the one-line reason list.
  const processReasons = others.length ? [`工作树里有其他进程：${occupantSummary(others)}`] : [];
  const keepReasons = [];
  const reasons = gitReasons.slice();
  const byKind = new Map();
  if (Array.isArray(e.keepReasons)) {
    for (let i = 0; i < e.keepReasons.length; i++) {
      const r = e.keepReasons[i];
      if (!r || typeof r.label !== 'string') continue;
      keepReasons.push(r);
      reasons.push(r.label);
      let bucket = byKind.get(r.kind);
      if (!bucket) {
        bucket = { reasons: [], items: [] };
        byKind.set(r.kind, bucket);
      }
      bucket.reasons.push(r.label);
      if (Array.isArray(r.items)) {
        for (let j = 0; j < r.items.length; j++) bucket.items.push(r.items[j]);
      }
    }
  }
  const unmergedCommits = e.merged ? 0 : (e.ahead || 0);
  const groups = [];
  if (gitReasons.length || files.length || e.ignored) groups.push({ kind: 'git', label: 'Git 与文件', reasons: gitReasons, items: [] });
  if (processReasons.length) groups.push({ kind: 'process', label: '工作树里的进程', reasons: processReasons, items: [] });
  for (const group of KEEP_GROUPS) {
    const bucket = byKind.get(group.id);
    if (bucket) groups.push({ kind: group.id, label: group.label, reasons: bucket.reasons, items: bucket.items });
  }
  return {
    blocked: '',
    reasons,
    gitReasons,
    keepReasons,
    groups,
    files,
    filesMore: !!e.changedFilesTruncated,
    unmergedCommits,
    force: !isGitSafe(e) || others.length > 0 || !!e.occupantsUnknown,
    protected: hasProtection(e),
    ignored: e.ignored || 0,
    ignoredSample: Array.isArray(e.ignoredSample) ? e.ignoredSample : [],
    ignoredText: ignoredText(e),
    occupants: others,
    occupantsUnknown: !!e.occupantsUnknown,
  };
}

export function projectFor(e, preferred) {
  const ids = Array.isArray(e?.projectIds) ? e.projectIds : [];
  if (preferred && preferred !== 'all' && ids.includes(preferred)) return preferred;
  return ids[0] || '';
}

export function humanSize(n) {
  if (n === null || n === undefined) return '—';
  const unit = 1024;
  if (n < unit) return `${n} B`;
  const names = ['KB', 'MB', 'GB', 'TB'];
  let v = n / unit, i = 0;
  while (v >= unit && i < names.length - 1) { v /= unit; i++; }
  return `${v.toFixed(v >= 100 ? 0 : 1)} ${names[i]}`;
}

export function relativeBase(e) {
  if (!e || e.main) return '—';
  if (!e.baseCommit) return '没有基准分支';
  const parts = [];
  if (e.merged) parts.push('已合入');
  else parts.push('未合入');
  if (e.ahead) parts.push(`+${e.ahead}`);
  if (e.behind) parts.push(`−${e.behind}`);
  return parts.join(' ');
}

export function changeText(e) {
  if (!e || isInvalid(e)) return '—';
  const t = e.tracked || 0, u = e.untracked || 0;
  const base = (!t && !u) ? '干净' : `${t} 已跟踪 / ${u} 未跟踪`;
  return hasIgnored(e) ? `${base} · 忽略 ${e.ignored}` : base;
}

export function associationText(e) {
  const a = Array.isArray(e?.associations) ? e.associations : [];
  if (!a.length) return '—';
  return a.map((x) => x.label + (x.dispatched ? '（LD 外派）' : '') + (x.running ? '（运行中）' : '')).join('、');
}

export function summaryText(list) {
  const c = counts(list);
  return `共 ${c.total} 个 · 可安全删除 ${c.safe} 个 · 有改动 ${c.dirty} 个 · 失效 ${c.invalid} 个`;
}

// Describe the branch outcome using the server's merge status.
export function branchRemovalText(entry, deleteBranch) {
  const branch = entry.branch || '（分离 HEAD）';
  if (!entry.branch) return '当前为分离 HEAD，没有分支可删除。';
  if (!deleteBranch) return `分支 ${branch} 会保留。`;
  if (entry.branch === entry.base) return `分支 ${branch} 是基准分支，会保留。`;
  if (entry.merged) return `分支 ${branch} 已合入 ${entry.base || 'base'}，会一起删除。`;
  return `分支 ${branch} 未确认已合入，会保留。`;
}
