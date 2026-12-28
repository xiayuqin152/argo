// Review board (UT-07), the parts without DOM: one row per task family of a
// team (GET /api/tasks/board), what its cells say, and the queue that opens
// the selected rows' changes one after another. node --test web/dev/test/board.test.mjs
import { durationText, changeText, stateText, stateTone } from './race-model.js';

export { durationText, changeText, stateText, stateTone };

const ENDED = ['done', 'failed', 'cancelled', 'crashed'];
export const rowEnded = (row) => ENDED.includes(row?.state);
// The board refreshes itself while any family is still working.
export const boardSettled = (rows) => (rows || []).every(rowEnded);

// A row's changes can be opened when its family has a worktree whose
// numbers could be read: the comparison is base → branch.
export const reviewable = (row) => !!row?.worktree && !row.statsError;

// The changes cell: committed and uncommitted together against base.
export function changesText(row) {
  const w = row?.worktree;
  if (!w || row.statsError) return '—';
  return changeText(w.total);
}
export function uncommittedText(row) {
  const w = row?.worktree;
  if (!w || row.statsError) return '—';
  if (w.removed) return '工作树已删除';
  return w.uncommitted.files ? `${w.uncommitted.files} 文件 ${changeText(w.uncommitted)}` : '无';
}

// The report cell: the latest round's summary, else why there is none.
export function summaryText(row) {
  if (!row) return '';
  if (row.statsError) return '改动统计失败：' + row.statsError;
  if (row.summary) return row.summary;
  if (row.error && ['failed', 'crashed'].includes(row.state)) return '出错：' + row.error;
  if (rowEnded(row) && row.reportError && row.state !== 'cancelled') return row.reportError;
  return rowEnded(row) ? '—' : '进行中';
}

// The refs comparison of a row: an adopted worktree compares from the
// merge-base of its base ref (the server leaves baseCommit as the
// merge-base it measured), a created one from its recorded base commit.
export function reviewTarget(row) {
  const w = row.worktree;
  return { family: row.family, name: row.name, repo: w.repo, base: w.baseCommit || w.base, head: w.branch };
}

// The selected reviewable rows in board order.
export const queueOf = (rows, selected) => (rows || []).filter((r) => reviewable(r) && selected.has(r.family)).map(reviewTarget);

// The queue of 「依次打开改动」: next() returns the item to open and its
// place, or null once every item was opened.
export function reviewQueue(items) {
  let index = 0;
  return {
    get total() { return items.length; },
    get left() { return items.length - index; },
    next() {
      if (index >= items.length) return null;
      const item = items[index++];
      return { item, n: index, total: items.length };
    },
  };
}

// ---- merge preflight (FT30-02, GET /api/tasks/preflight) ----
const files = (list) => list.slice(0, 3).join('、') + (list.length > 3 ? ` 等 ${list.length} 个` : '');

const preflightCache = new WeakMap();
function preflightIndex(pf) {
  if (!pf || typeof pf !== 'object') return { rowByFamily: new Map(), pairsByFamily: new Map() };
  const rowsRef = pf.rows;
  const rowsLen = Array.isArray(rowsRef) ? rowsRef.length : -1;
  const pairsRef = pf.pairs;
  const pairsLen = Array.isArray(pairsRef) ? pairsRef.length : -1;
  const cached = preflightCache.get(pf);
  if (cached && cached.rowsRef === rowsRef && cached.rowsLen === rowsLen
    && cached.pairsRef === pairsRef && cached.pairsLen === pairsLen) {
    return cached;
  }
  const rowByFamily = new Map();
  if (Array.isArray(rowsRef)) {
    for (const r of rowsRef) {
      if (r && !rowByFamily.has(r.family)) rowByFamily.set(r.family, r);
    }
  }
  const pairsByFamily = new Map();
  const pushPair = (fam, p) => {
    let list = pairsByFamily.get(fam);
    if (!list) pairsByFamily.set(fam, list = []);
    list.push(p);
  };
  if (Array.isArray(pairsRef)) {
    for (const p of pairsRef) {
      if (!p) continue;
      pushPair(p.a, p);
      if (p.b !== p.a) pushPair(p.b, p);
    }
  }
  const entry = { rowsRef, rowsLen, pairsRef, pairsLen, rowByFamily, pairsByFamily };
  preflightCache.set(pf, entry);
  return entry;
}

// The 「合并」 cell of a row after a preflight: against its target, plus the
// other families it conflicts with.
export function preflightCell(family, pf, names = new Map()) {
  if (!pf) return null;
  if (!pf.supported) return { text: '无法预检', tone: 'idle', title: `这台主机的 git 太旧（需要 2.38+）：${pf.git || ''}` };
  const { rowByFamily, pairsByFamily } = preflightIndex(pf);
  const r = rowByFamily.get(family);
  if (!r) return { text: '—', tone: 'idle', title: '还没结束或没有工作树，不预检' };
  if (r.error) return { text: '无法预检', tone: 'bad', title: r.error };
  const others = pairsByFamily.get(family) || [];
  const parts = [], lines = [];
  if (r.conflicts.length) { parts.push(`与 ${r.into} 冲突 ${r.conflicts.length}`); lines.push(`与 ${r.into} 冲突：${r.conflicts.join('、')}`); }
  for (const p of others) {
    const other = names.get(p.a === family ? p.b : p.a) || (p.a === family ? p.b : p.a);
    if (p.error) { lines.push(`与「${other}」无法预检：${p.error}`); continue; }
    lines.push(`与「${other}」冲突：${p.files.join('、')}`);
  }
  if (others.length) parts.push(`与 ${others.length} 个任务冲突`);
  if (!parts.length) return { text: '可合并', tone: 'ok', title: `可以干净合并到 ${r.into}，与其他任务不冲突` };
  return { text: parts.join(' · '), tone: 'bad', title: lines.join('\n') };
}

// The last preflight per family, for the member cards (page memory only).
const lastPreflight = new Map();
const preflightKey = (hostID, family) => `${hostID || ''}\0${family}`;
export function rememberPreflight(pf, rows, hostID = '') {
  if (!pf?.supported) return;
  const names = new Map((rows || []).map((r) => [r.family, r.name]));
  const { pairsByFamily } = preflightIndex(pf);
  for (const r of pf.rows || []) {
    const list = pairsByFamily.get(r.family) || [];
    const pairs = [];
    for (const p of list) {
      if (p.error) continue;
      const otherId = p.a === r.family ? p.b : p.a;
      pairs.push({ other: names.get(otherId) || otherId, files: p.files });
    }
    lastPreflight.set(preflightKey(hostID, r.family), { head: r.head, into: r.into, error: r.error, conflicts: r.conflicts, pairs });
  }
}

// The member card's preflight lines: [{text, tone}], [] when none was run.
export function preflightLines(family, hostID = '') {
  const p = lastPreflight.get(preflightKey(hostID, family));
  if (!p) return [];
  if (p.error) return [{ text: `合并预检：无法预检（${p.error}）`, tone: 'warn' }];
  const out = [];
  if (p.conflicts.length) out.push({ text: `合并预检：与 ${p.into} 冲突：${files(p.conflicts)}`, tone: 'bad' });
  for (const x of p.pairs) out.push({ text: `合并预检：与「${x.other}」冲突 ${x.files.length} 个文件：${files(x.files)}`, tone: 'bad' });
  if (!out.length) out.push({ text: `合并预检：可以干净合并到 ${p.into}`, tone: 'ok' });
  return out;
}

// ---- LD review state (UT-09) and merge (UT-10) ----
const REVIEW = { pending: ['待审', 'idle'], changes: ['打回', 'warn'], accepted: ['已验收', 'ok'], merged: ['已合入', 'ok'] };
export const REVIEW_FILTERS = [['all', '全部'], ...Object.entries(REVIEW).map(([key, [text]]) => [key, text])];

// These are family records, independent of result-opened, ack and Argo checks.
// No comparison with a newer round or the current branch is implied.
export function ldReviewState(row) {
  if (row?.reviewError) return 'unknown';
  if (row?.review) return Object.hasOwn(REVIEW, row.review.state) ? row.review.state : 'unknown';
  return row?.state === 'done' && row.outcome === 'reported_done' ? 'pending' : '';
}
export const reviewRows = (rows, filter) => filter === 'all' ? rows : rows.filter((row) => ldReviewState(row) === filter);

export function reviewCell(row) {
  if (ldReviewState(row) === 'unknown') return { text: '审查状态未知', tone: 'bad', title: row.reviewError || '未知的 LD 审查记录状态' };
  const r = row?.review;
  if (!r) return { text: ldReviewState(row) === 'pending' ? '待审（无记录）' : '—', tone: 'idle', title: '还没有 LD 审查记录（argo task review）' };
  const [baseText, baseTone] = REVIEW[r.state];
  const stale = r.state === 'accepted' && !!row?.reviewStale;
  const text = stale ? '已验收（已失效）' : baseText;
  const tone = stale ? 'warn' : baseTone;
  const lines = [
    stale ? (row.reviewStaleReason || '分支代码树已变化，需重新验收') : '',
    r.head ? `head ${r.head.slice(0, 8)}` : '',
    r.tree_sha ? `tree ${r.tree_sha.slice(0, 8)}` : '',
    r.merge ? `merge ${r.merge.slice(0, 8)}` : '',
    r.into ? `合到 ${r.into}` : '',
    r.notes ? (r.notes.attached ? `审查意见已随 ${r.notes.attached} 发出` : '审查意见待随下一次 send 发出') : '',
  ].filter(Boolean);
  return { text, tone, title: lines.join('\n') || text };
}
// A family can be merged once its latest round ended and it has a worktree.
export const mergeable = (row) => rowEnded(row) && !!row?.worktree && !row.worktree.removed && row.review?.state !== 'merged';

export function boardLevelBadge(row) {
  const lvl = row?.level;
  return Number.isInteger(lvl) && lvl >= 1 && lvl <= 3 ? `L${lvl}` : '';
}

export function boardTreeRows(rows) {
  const list = Array.isArray(rows) ? rows : [];
  if (list.length <= 1) return list.map((r) => ({ ...r, treeDepth: 0 }));
  const nodes = list.map((row) => ({ row, parent: null, children: [] }));
  const byExec = new Map();
  for (const n of nodes) {
    if (n.row?.family) byExec.set(String(n.row.family), n);
    if (n.row?.latest) byExec.set(String(n.row.latest), n);
  }
  for (const n of nodes) {
    const pid = n.row?.parentTaskId;
    if (pid === null || pid === undefined || String(pid) === '') continue;
    const p = byExec.get(String(pid));
    if (p && p !== n) n.parent = p;
  }
  const roots = [];
  for (const n of nodes) (n.parent ? n.parent.children : roots).push(n);
  const out = [];
  const visited = new Set();
  const visit = (n, depth) => {
    if (visited.has(n)) return;
    visited.add(n);
    out.push({ ...n.row, treeDepth: Math.min(2, depth) });
    for (const c of n.children) visit(c, depth + 1);
  };
  for (const r of roots) visit(r, 0);
  for (const n of nodes) {
    if (!visited.has(n)) visit(n, 0);
  }
  return out;
}
