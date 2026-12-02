// review-model: pure functions behind the 分支对比 view, review comments
// and MR mode (api.md v1.9, v1.11, v1.12). No vscode dependency, so
// node --test covers them. loomd (internal/review) does the git work, the
// 正式/测试 split, anchoring and the Agent texts; this module only shapes
// its answers for VS Code.
'use strict';

const EMPTY_TREE = '4b825dc642cb6eb9a060e54bf8d69288fbee4904';
const NAME_COLLATOR = new Intl.Collator(undefined);

// Comparison kinds of /api/review (internal/review compare.go).
const KINDS = ['worktree', 'branch', 'refs', 'agent', 'mr', 'since'];
const KIND_ALIASES = { uncommitted: 'worktree', working: 'worktree', 'merge-request': 'mr' };
const MODES = ['merge-base', 'direct'];

function emptyCount() {
  return { files: 0, added: 0, removed: 0 };
}

// sumTotals adds the totals loomd computed per repository:
// {files, added, removed, prod:{…}, test:{…}, generated:{…}} (FT71-02).
function sumTotals(groups) {
  const out = Object.assign(emptyCount(), { prod: emptyCount(), test: emptyCount(), generated: emptyCount() });
  for (const g of groups) {
    const t = g.totals;
    if (!t) continue;
    for (const [dst, src] of [[out, t], [out.prod, t.prod], [out.test, t.test], [out.generated, t.generated]]) {
      if (!src) continue;
      dst.files += src.files || 0;
      dst.added += src.added || 0;
      dst.removed += src.removed || 0;
    }
  }
  return out;
}

function formatCount(c) {
  return `${c.files} 个文件 +${c.added} −${c.removed}`;
}

// matchesFilter is a case-insensitive substring match on the path; several
// space-separated words must all match.
function matchesFilter(p, filter) {
  const words = String(filter || '').toLowerCase().split(/\s+/).filter(Boolean);
  const s = String(p).toLowerCase();
  return words.every((w) => s.includes(w));
}

// parseFilter splits the filter text (RV-16) into path words and state
// terms: is:unviewed|viewed|commented|prod|test|untouched|generated, status:<letters>
// (A M D R …, several allowed: status:AM). Any other word is part of the
// path.
const IS_TERMS = ['unviewed', 'viewed', 'commented', 'prod', 'test', 'untouched', 'generated'];
function parseFilter(filter) {
  const q = { words: [], is: [], status: '' };
  for (const w of String(filter || '').toLowerCase().split(/\s+/).filter(Boolean)) {
    const is = w.match(/^is:(\w+)$/);
    const st = w.match(/^status:([a-z?]+)$/);
    if (is && IS_TERMS.includes(is[1])) q.is.push(is[1]);
    else if (st) q.status += st[1].toUpperCase();
    else q.words.push(w);
  }
  return q;
}

// matchesQuery: a file entry of group passes every term of q; commented is
// the set of paths with a comment, untouched of those with a comment whose
// code did not change after 让 Agent 改 (FT71-03).
function matchesQuery(f, q, group, commented, untouched) {
  const s = String(f.path).toLowerCase();
  if (!q.words.every((w) => s.includes(w))) return false;
  if (q.status && !(f.status && q.status.includes(String(f.status)[0]))) return false;
  const viewed = !!(group.viewed && group.viewed.has(f.path));
  return q.is.every((t) => {
    switch (t) {
      case 'unviewed': return !f.unchanged && f.status !== 'D' && !viewed;
      case 'viewed': return viewed;
      case 'commented': return !!(commented && commented.has(f.path));
      case 'untouched': return !!(untouched && untouched.has(f.path));
      case 'prod': return !f.unchanged && !f.test && !f.generated;
      case 'generated': return !!f.generated;
      case 'test': return !!f.test;
      default: return true;
    }
  });
}

// fileEntries merges changed files with the unchanged paths (shown only
// with showUnchanged) and applies the filter; commented and untouched (Sets
// of paths) are for is:commented and is:untouched.
function fileEntries(group, opts) {
  const o = Object.assign({ filter: '', showUnchanged: false, commented: null, untouched: null }, opts);
  const list = (group.files || []).slice();
  if (o.showUnchanged) {
    for (const p of group.unchanged || []) list.push({ path: p, status: '', unchanged: true, added: 0, removed: 0 });
  }
  const q = parseFilter(o.filter);
  return list.filter((f) => matchesQuery(f, q, group, o.commented, o.untouched))
    .sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
}

// buildTree turns a flat file list into nodes:
//   {kind:'dir', name, path, children} | {kind:'file', name, path, file}
// layout 'flat' lists files by full path; 'tree' nests directories and
// compacts chains of single-child directories (a/b/c).
function buildTree(files, layout) {
  if (layout === 'flat') return files.map((f) => ({ kind: 'file', name: f.path, path: f.path, file: f }));
  const root = { children: new Map() };
  for (const f of files) {
    const parts = f.path.split('/');
    let node = root;
    for (let i = 0; i < parts.length - 1; i++) {
      const key = 'd:' + parts[i];
      if (!node.children.has(key)) {
        node.children.set(key, { kind: 'dir', name: parts[i], path: parts.slice(0, i + 1).join('/'), children: new Map() });
      }
      node = node.children.get(key);
    }
    node.children.set('f:' + parts[parts.length - 1], { kind: 'file', name: parts[parts.length - 1], path: f.path, file: f });
  }
  const finish = (node) => [...node.children.values()].map((c) => {
    if (c.kind !== 'dir') return c;
    let d = c;
    while (d.children.size === 1) {
      const only = d.children.values().next().value;
      if (only.kind !== 'dir') break;
      d = { kind: 'dir', name: d.name + '/' + only.name, path: only.path, children: only.children };
    }
    const children = finish(d);
    let fileCount = 0;
    for (const ch of children) fileCount += ch.kind === 'file' ? 1 : ch.fileCount;
    return { kind: 'dir', name: d.name, path: d.path, children, fileCount };
  }).sort((a, b) => (a.kind !== b.kind ? (a.kind === 'dir' ? -1 : 1) : NAME_COLLATOR.compare(a.name, b.name)));
  return finish(root);
}

function countFiles(nodes) {
  let n = 0;
  for (const x of nodes) n += x.kind === 'file' ? 1 : (typeof x.fileCount === 'number' ? x.fileCount : countFiles(x.children));
  return n;
}

// diffResources returns [resource, left, right] for vscode.changes and
// vscode.diff. compare.base is a commit (or the empty tree), compare.head
// a commit or "" for the working tree. uri(rel) is the working-tree URI of
// a repo-relative path, gitUri(uri, ref) the built-in git extension's
// toGitUri. Added and untracked files have no left side, deleted ones no
// right side.
function diffResources(compare, file, uri, gitUri) {
  const here = uri(file.path);
  const noLeft = file.status === 'A' || file.status === '?' || !compare.base || compare.base === EMPTY_TREE || file.unchanged;
  const left = noLeft ? undefined : gitUri(uri(file.oldPath || file.path), compare.base);
  let right;
  if (file.status !== 'D') right = compare.head ? gitUri(here, compare.head) : here;
  return [here, left, right];
}

function shortRef(ref) {
  if (!ref) return '工作区';
  return /^[0-9a-f]{40}$/.test(ref) ? ref.slice(0, 8) : ref;
}

// normalizeTarget turns a page or command request into a /api/review Spec
// {kind, base?, head?, mode?, committed?, run?, mr?, title?}. The page's
// `mode` may name the kind (未提交/branch/…) or the two-ref mode.
function normalizeTarget(msg) {
  const m = msg || {};
  let kind = KIND_ALIASES[m.kind] || m.kind;
  let mode = m.mode;
  const modeKind = KIND_ALIASES[mode] || mode;
  if (!kind && KINDS.includes(modeKind)) {
    kind = modeKind;
    mode = undefined;
  }
  if (!kind) kind = m.mr ? 'mr' : m.run ? 'agent' : (m.base || m.head) ? (m.head ? 'refs' : 'branch') : 'worktree';
  if (!KINDS.includes(kind)) throw new Error(`未知的对比对象 ${kind}`);
  if (mode && !MODES.includes(mode)) throw new Error(`mode 只能是 merge-base 或 direct`);
  const t = { kind };
  for (const k of ['base', 'head', 'run', 'mr', 'title']) if (m[k]) t[k] = String(m[k]);
  // Two checkpoint commits are siblings of HEAD. A merge-base comparison
  // would silently replace A with their common ancestor. All two-ref UI
  // entries mean A→B unless the caller explicitly chooses merge-base.
  if (kind === 'refs' && !mode) mode = 'direct';
  if (mode) t.mode = mode;
  if (m.committed) t.committed = true;
  return t;
}

// specParams are the query parameters of a Spec for /api/review/files.
function specParams(t) {
  const p = { kind: t.kind };
  if (t.base) p.base = t.base;
  if (t.head) p.head = t.head;
  if (t.mode) p.mode = t.mode;
  if (t.committed) p.committed = '1';
  if (t.run) p.run = t.run;
  return p;
}

// mrShort prints an MR as "!N" when a link is available, else the given
// reference, so the view header never has to show a long URL.
function mrShort(mr) {
  const m = String(mr || '').match(/merge_requests\/(\d+)/);
  return m ? `!${m[1]}` : String(mr || '');
}

// targetLabel names a comparison for the view header and editor titles.
function targetLabel(t, compare) {
  const c = compare || {};
  switch (t && t.kind) {
    case 'worktree': return '未提交改动';
    case 'branch': return `本分支（相对 ${t.base || c.baseRef || '默认基准'}）${t.committed ? '，只看已提交' : ''}`;
    case 'refs': return `引用对比 ${t.base || c.baseRef} → ${t.head || c.headRef}`;
    case 'agent': return `Agent 改动${t.title ? `：${t.title}` : ` ${t.run}`}`;
    case 'mr': return `MR ${mrShort(t.mr)}${t.title ? `：${t.title}` : ''}`.trim();
    case 'since': return '上次审阅之后';
    default: return '未选择';
  }
}

// compareEnds names both sides of the comparison in user terms, never an
// internal ref name: "HEAD → 工作区", "origin/main → 工作区", etc.
function compareEnds(t, compare) {
  const c = compare || {};
  switch (t && t.kind) {
    case 'worktree': return 'HEAD → 工作区';
    case 'branch': return `${defaultBaseText(c) || c.baseRef || t.base || '默认基准'} → ${t.committed ? (c.headRef || 'HEAD') : '工作区'}`;
    case 'refs': return `${c.baseRef || t.base || 'base'} → ${c.headRef || t.head || 'head'}`;
    case 'agent':
      // RV-07: with a start snapshot the user's earlier changes are not in it.
      if (c.inferred === 'snapshot') return 'Agent 启动时的工作区 → 当前工作区';
      // FT174-01: taken by Claude's hook before its first edit in this repository.
      if (c.inferred === 'edit') return 'Agent 首次编辑这个仓库前的工作区 → 当前工作区';
      // No snapshot (Codex has no hook before a write): the base is a guess.
      return c.inferred ? 'Agent 开始工作前的最后一个提交（基准是推断的） → 当前工作区（含开始前未提交内容）' : 'Agent 开始工作时的提交 → 当前工作区';
    case 'mr': return `${c.baseRef || t.base || 'base'} → ${c.headRef || t.head || 'head'}`;
    case 'since': return `${sinceLabel(c.since)} → 工作区`;
    default: return '';
  }
}

// viewTitle is the one-line description of what the review view shows:
// object, both ends and the number of changed files.
function viewTitle(t, compare, totals) {
  const files = totals && Number.isFinite(totals.files) ? `${totals.files} 个文件` : '文件数未知';
  return `${targetLabel(t, compare)} · ${compareEnds(t, compare)} · ${files}`;
}

// diffTitle is the tab title of one file: the file plus the same object and
// both ends, so several review tabs stay distinguishable.
function diffTitle(t, compare, rel) {
  const name = String(rel || '').split('/').pop() || String(rel || '');
  return `${name} — ${targetLabel(t, compare)}（${compareEnds(t, compare)}）`;
}

// updatedText is a short local "HH:MM:SS 更新" label for cached MR reads.
function updatedText(at) {
  if (!at) return '';
  const d = new Date(at);
  if (Number.isNaN(d.getTime())) return '';
  const p = (n) => String(n).padStart(2, '0');
  return `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())} 更新`;
}

// sinceLabel names a review point (RV-01): when and why it was taken.
function sinceLabel(p) {
  if (!p || !p.at) return '上次审阅';
  const d = new Date(p.at);
  if (Number.isNaN(d.getTime())) return '上次审阅';
  const pad = (n) => String(n).padStart(2, '0');
  const why = p.why === 'fix' ? '交给 Agent 改' : '标已看';
  return `上次审阅（${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())} ${why}）`;
}

// defaultBaseText names a base loomd chose (compare.baseSource, FT71-01):
// the value and where it came from; '' for a base the user gave.
const BASE_SOURCES = { task: '任务创建时的基准', 'task-commit': '任务创建时的基准提交', origin: 'origin/HEAD', main: '默认分支', master: '默认分支' };
function defaultBaseText(c) {
  const why = c && BASE_SOURCES[c.baseSource];
  if (!why || !c.baseRef) return '';
  return `${c.baseSource === 'task-commit' ? shortRef(c.baseRef) : c.baseRef}（${why}）`;
}

// includesWorktree: the right side of the comparison is the working tree.
function includesWorktree(compare) {
  return !!compare && !compare.head;
}

// liveCompare: the comparison changes without a new target when files or
// HEAD change (working tree on the right, or HEAD itself as the head).
function liveCompare(compare) {
  return includesWorktree(compare) || (!!compare && compare.headRef === 'HEAD');
}

// watchRepos are the repositories whose changes the view refreshes on
// (reviewWatch, WF-06): those of the live comparisons, sorted, once each.
function watchRepos(groups) {
  return [...new Set(groups.filter((g) => liveCompare(g.compare)).map((g) => g.repo))].sort();
}

// groupsKey is what a refresh shows of the groups; an automatic refresh
// that reads the same key repaints nothing.
function groupsKey(groups) {
  return JSON.stringify(groups.map((g) => [g.repo, g.error || '', g.compare || null, g.files, g.totals || null, g.unchanged, [...g.viewed].sort()]));
}

// agentScope explains which files an Agent comparison lists (tooltip), and
// leftOut names, per reason, the files it found but did not list: a short
// text for the totals row and an explanation for its tooltip.
const AGENT_SCOPE = 'Agent 改动 = 它编辑记录里的文件 + 它工作时段内用命令（Bash 等）改动的文件。'
  + '命令改动按文件修改时间推断：落在它的工作时段内、不是开工后随提交（pull、checkout、提交）进来的、'
  + '不是其他 Agent 编辑记录里的、不在同一仓库其他 Agent 的工作时段内、也不是你在编辑器里最后保存的。'
  + '局限：其他 Agent 用 Bash 改了这个仓库而编辑记录里没有这个仓库的文件时，无法区分。';
const LEFT_OUT = [
  ['unlisted', '个无法归属', '这些文件在它工作时被改动，但同一时段其他 Agent 也在这个仓库工作（或编辑记录里有这些文件），无法区分，未列入'],
  ['viaCommits', '个随提交进入', '这些文件是它开工后随提交（pull、checkout、rebase、提交）进来的，不算它的命令改动'],
  ['unknown', '个来源不明', '这些文件在它工作时被改动，同一时段有一个记录读不了的 Agent 可能在工作（见健康警告），无法判断来源，未列入'],
  ['truncated', '个超出上限', '命令改动太多，超出列表上限的没有列出'],
];
function leftOut(groups) {
  const out = [];
  for (const [key, short, why] of LEFT_OUT) {
    const n = groups.reduce((s, g) => s + ((g.compare && g.compare[key]) || 0), 0);
    if (n) out.push({ text: `${n} ${short}`, why: `${n} ${short}：${why}` });
  }
  return out;
}

// docSide maps a document version to a review side: the base commit of a
// comparison is the old side, anything else (working tree or head) new.
function docSide(ref, compares) {
  return ref && compares.some((c) => c && c.base === ref) ? 'old' : 'new';
}

function joinPath(repo, rel) {
  let a = String(repo);
  while (a.endsWith('/')) a = a.slice(0, -1);
  let b = String(rel);
  while (b.startsWith('/')) b = b.slice(1);
  return a + '/' + b;
}

function relPath(repo, abs) {
  const r = String(repo).replace(/\/+$/, '') + '/';
  return String(abs).startsWith(r) ? String(abs).slice(r.length) : null;
}

// repoOf picks the deepest repository containing an absolute path.
function repoOf(repos, abs) {
  let best = null;
  for (const r of repos) if (relPath(r, abs) !== null && (!best || r.length > best.length)) best = r;
  return best;
}

// selectionLines turns a 0-based VS Code range {start:{line}, end:{line,
// character}} into 1-based inclusive lines; a selection ending at column 0
// of the next line does not include that line.
function selectionLines(range) {
  const startLine = range.start.line + 1;
  let endLine = range.end.line + 1;
  if (range.end.character === 0 && range.end.line > range.start.line) endLine--;
  return { startLine, endLine };
}

// newNoteBody is POST /api/review/notes for a comment written on a
// document (ref "" = working tree; loomd reads the anchor itself).
function newNoteBody(doc, lines, body, mr) {
  const out = { repo: doc.repo, path: doc.rel, side: doc.side, ref: doc.ref || '', startLine: lines.startLine, endLine: lines.endLine, body };
  if (mr && mr.url) {
    out.mr = mr.url;
    if (mr.head) out.mrHead = mr.head;
  }
  return out;
}

// ontoCopy is the copy of a thread written on an older commit to draw at
// the compared head (RV-09, loomd's note.onto), null when there is none;
// movedFrom keeps the version it was written on.
function ontoCopy(n) {
  const o = n && n.onto;
  if (!o || !o.ref || o.ref === n.ref) return null;
  const c = Object.assign({}, n, { ref: o.ref, startLine: o.startLine, endLine: o.endLine, outdated: !!o.outdated, movedFrom: n.ref });
  delete c.onto;
  return c;
}

// noteOnDocument: a local note is shown on the document of its version
// (same path and ref; ref "" is the working tree).
function noteOnDocument(n, abs, ref) {
  return joinPath(n.repo, n.path) === abs && (n.ref || '') === (ref || '');
}

const STATUS_LABELS = { pending: '待回答', answered: '已回答', resolved: '已解决' };

// unsent (RV-11): the user's last word has not gone to any Agent yet — a new
// comment, or a follow-up not sent — so nobody is going to answer it.
// A comment that went to the MR is not waiting for an Agent either.
function unsent(n) {
  return !n.sentToAgent && (n.status || 'pending') === 'pending' && !(n.mr && (n.mr.published || n.mr.draft));
}

// clockText is a time of today as HH:MM, another day as MM-DD HH:MM (local).
function clockText(iso) {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const p2 = (x) => String(x).padStart(2, '0');
  const hm = `${p2(d.getHours())}:${p2(d.getMinutes())}`;
  return d.toDateString() === new Date().toDateString() ? hm : `${p2(d.getMonth() + 1)}-${p2(d.getDate())} ${hm}`;
}

// FT50-02: where an Agent comparison's file came from, beside its diff (the
// diff itself is not split). savedAt: the user also saved it in Argo's
// editor after the Agent started; shell: not in the Agent's records, found
// through git status and its busy time.
function sourceTags(f) {
  const tags = [], why = [];
  if (f.source === 'shell') {
    tags.push('不是 Agent 记录的改动');
    why.push('来源：命令改动（不在 Agent 的编辑记录里，按修改时间落在它的工作时段内推断）。可能是 Agent 用命令改的，也可能是你在终端里手敲的改动：Argo 只看得到它编辑器里的保存');
  }
  if (f.savedAt) {
    const at = clockText(f.savedAt);
    tags.push(`你也改过（${at}）`);
    why.push(`你在 Agent 开始之后也在 Argo 编辑器里保存过这个文件（最后一次 ${at}），diff 里可能有你的改动；终端里手敲的改动 Argo 看不到`);
  }
  return { tags, why };
}

// FT71-03: loomd compares the lines a comment sent with 让 Agent 改 was on
// then with the working tree now (note.touched, open comments only).
const TOUCHED_LABELS = { changed: '发出后已改动', unchanged: '发出后未改动' };
const untouched = (n) => n.touched === 'unchanged';

// noteLabel is the thread label: state, unread, outdated, sent, MR.
function noteLabel(n) {
  const parts = [unsent(n) ? '未发送' : STATUS_LABELS[n.status] || '待回答'];
  if (n.unread) parts.unshift('● 新回答');
  if (n.outdated) parts.push(n.startLine ? `已过时（原在第 ${linesLabel(n)} 行）` : '已过时');
  if (n.from) parts.push(`来自 ${n.from.replace(/^agent:/, 'Agent ')}`);
  if (n.sentToAgent) parts.push(n.sentTo && n.sentTo.name ? `已发给 ${n.sentTo.name}` : '已发给 Agent');
  if (TOUCHED_LABELS[n.touched]) parts.push(TOUCHED_LABELS[n.touched]);
  if (n.mr && n.mr.published) parts.push('已发布到 MR');
  else if (n.mr && n.mr.draft) parts.push('MR 草稿');
  if (n.movedFrom) parts.push(`写在 ${shortRef(n.movedFrom)} 上`);
  return parts.join(' · ');
}

// author of a note message: the user, or the Agent's CLI name (v1.12).
function messageAuthor(m) {
  if (!m || m.author === 'user') return { name: '我', agent: false };
  return { name: m.cliName || String(m.author || 'Agent').replace(/^agent:/, '') || 'Agent', agent: true };
}

// noteContext is the comment thread's contextValue; package.json menus
// match flags with `commentThread =~ /\bflag\b/`.
// compare is the opened MR's comparison (kind mr) of the view, or null.
function noteContext(n, mr, compare) {
  const flags = ['loomNote', n.status === 'resolved' ? 'resolved' : 'unresolved'];
  if (n.unread) flags.push('unread');
  if (!publishBlock(n, mr, compare)) flags.push('publishable');
  if (n.sentToAgent || n.sentTo) flags.push('sent');
  if (n.outdated) flags.push('outdated');
  return flags.join(' ');
}

// publishBlock is why a local note may not go to the MR, '' when it may
// (RV-14): it must have been written on this MR, on the version whose line
// numbers the MR uses — the head for the new side, the merge base the MR
// diff starts from (compare.base) for the old side. loomd checks the same
// against the MR's current state before it writes.
function publishBlock(n, mr, compare) {
  if (n.movedFrom) return `写在 ${shortRef(n.movedFrom)} 上，这里只是在当前版本上的显示位置`;
  if (!mr || !mr.url) return '没有打开的 MR';
  if (n.mr && n.mr.published) return '已发布到 MR';
  if (n.outdated) return '评论已过时（代码已改动）';
  if (!n.mr || n.mr.url !== mr.url || n.repo !== mr.repo) return '不是在这个 MR 上写的评论';
  if (!compare || compare.kind !== 'mr' || !mr.head || compare.head !== mr.head) return '还没有打开这个 MR 的对比，无法确认评论所在的版本';
  if (!n.ref) return '写在工作区上，不是 MR 的版本';
  const want = n.side === 'old' ? compare.base : compare.head;
  if (n.ref !== want) return `写在 ${shortRef(n.ref)} 上，不是 MR 现在的版本`;
  return '';
}

// publishLine is one note in the publish confirmation: file:lines and the
// start of its first line.
function publishLine(n) {
  const first = String((n.messages && n.messages[0] && n.messages[0].body) || '').split('\n')[0].trim();
  return `${n.path}:${linesLabel(n)}　${first.length > 40 ? first.slice(0, 40) + '…' : first}`;
}

// notesByRepo groups notes by repository, in first-seen order (RV-02:
// every repository's comments go to that repository's Agent).
function notesByRepo(list) {
  const groups = new Map();
  for (const n of list) {
    if (!groups.has(n.repo)) groups.set(n.repo, { repo: n.repo, notes: [] });
    groups.get(n.repo).notes.push(n);
  }
  return [...groups.values()];
}

function linesLabel(n) {
  const range = n.startLine === n.endLine ? `${n.startLine}` : `${n.startLine}-${n.endLine}`;
  return n.side === 'old' ? `${range} (旧版本)` : range;
}

// ---- MR (extension backend JSON as loomd passes it through) ----

function dataOf(raw) {
  return raw && typeof raw === 'object' && raw.data && typeof raw.data === 'object' ? raw.data : raw || {};
}

function normKey(k) {
  return String(k).toLowerCase().replace(/_/g, '');
}

// findKey is a breadth-first search for a non-empty string under one of
// keys (snake_case or CamelCase), the rule loomd's ParseMRInfo uses.
function findKey(doc, keys) {
  const want = new Set(keys.map(normKey));
  const queue = [doc];
  while (queue.length) {
    const v = queue.shift();
    if (Array.isArray(v)) {
      queue.push(...v);
    } else if (v && typeof v === 'object') {
      for (const [k, x] of Object.entries(v)) if (typeof x === 'string' && x && want.has(normKey(k))) return x;
      for (const x of Object.values(v)) if (x && typeof x === 'object') queue.push(x);
    }
  }
  return '';
}

// mrHead is the MR's head commit in `mr get` output.
function mrHead(raw) {
  return findKey(raw, ['source_commit_id', 'source_commit', 'head_commit_id', 'head_sha']);
}

function userName(u) {
  if (!u || typeof u !== 'object') return typeof u === 'string' ? u : '';
  const d = u.DisplayName || u.display_name;
  return (d && (d.Content || d.content)) || u.Username || u.username || u.Name || u.name || '';
}

// mrSummary is the view header of an opened MR (POST /api/review/mr/open).
function mrSummary(opened) {
  const o = opened || {};
  const mr = dataOf(o.raw).merge_request || {};
  const info = o.info || {};
  const reviewers = (Array.isArray(mr.Reviewers) ? mr.Reviewers : [])
    .map((r) => userName(r.Reviewer || r.User || r.user || r)).filter(Boolean);
  return {
    url: (o.ref && o.ref.url) || mr.URL || '',
    number: Number(mr.Number || mr.NumberId || 0) || 0,
    title: info.title || mr.Title || '',
    author: userName(mr.CreatedBy),
    state: mr.Status || '',
    reviewStatus: mr.ReviewStatus || '',
    checks: mr.CheckRunSummaryStatus || '',
    reviewers,
    source: info.sourceBranch || mr.SourceBranchName || '',
    target: info.targetBranch || mr.TargetBranchName || '',
    head: info.headCommit || '',
    repo: o.repo || '',
    needFetch: !!o.needFetch,
    spec: o.spec || null,
  };
}

// mrThreads parses `comment list`: inline threads with a position, general
// threads and the overall review notes.
function mrThreads(raw) {
  const d = dataOf(raw);
  const inline = [];
  const general = [];
  for (const t of Array.isArray(d.threads) ? d.threads : []) {
    const comments = (Array.isArray(t.Comments) ? t.Comments : []).map((c) => ({
      id: String(c.Id || ''), author: userName(c.CreatedBy) || '未知', body: String(c.Content || ''), at: c.CreatedAt || '',
    }));
    const pos = (Array.isArray(t.Positions) ? t.Positions : []).find((p) => p && p.Path) || null;
    const th = {
      id: String(t.Id || ''), status: t.Status === 'resolved' ? 'resolved' : 'open', outdated: !!t.Outdated, comments,
    };
    if (pos && pos.StartLine >= 1) {
      inline.push(Object.assign(th, {
        path: pos.Path, side: pos.Side === 'old' ? 'old' : 'new',
        startLine: pos.StartLine, endLine: Math.max(pos.StartLine, pos.EndLine || pos.StartLine),
      }));
    } else {
      general.push(th);
    }
  }
  const reviews = (Array.isArray(d.review_notes) ? d.review_notes : []).map((r) => ({
    id: String(r.Id || ''), author: userName(r.Author) || '未知', body: String(r.Content || ''), status: r.ReviewStatus || '', at: r.CreatedAt || '',
  }));
  return { inline, general, reviews };
}

// mrViewed is the set of files marked viewed in `file-review get`.
function mrViewed(raw) {
  const d = dataOf(raw);
  const out = new Set();
  for (const f of Array.isArray(d.files) ? d.files : []) if (f && f.viewed && f.path) out.add(f.path);
  for (const p of Array.isArray(d.viewed_files) ? d.viewed_files : []) if (typeof p === 'string') out.add(p);
  return out;
}

// mrThreadOnDocument: an MR thread on the new side is shown on the head
// version, on the old side on the base version.
function mrThreadOnDocument(t, repo, abs, side) {
  return joinPath(repo, t.path) === abs && t.side === side;
}

// ---- messages to the page (through loomd) ----

// pickAgentMessage asks the page to choose the target Agent; it answers
// {type:"pickedAgent", requestId, target} with target null when cancelled.
// purpose "handoff" (RV-02) is one repository's share of 「把未解决评论交给
// Agent」: the page offers that repository's Agents only, or an explicit
// choice / skip when it has none; skipping answers target {skip:true}.
// target (RV-04) is the thread's previous target: the page preselects it,
// and answers purpose "followup" with it at once while it is alive.
function pickAgentMessage(requestId, purpose, repo, target) {
  const m = { type: 'pickAgent', requestId, purpose };
  if (repo) m.repo = repo;
  if (target) m.target = target;
  return m;
}

// sendTarget maps a picked target to POST /api/review/notes/send fields:
// {kind:"new", cli} starts a read-only answer task in loomd; every other
// target is a terminal the page writes the returned text to.
// The page answers 「新开一个只读解答」 as {newTask:{cli}} (web/js
// review-format.js pickedTarget); {kind:"new", cli} is the extension's own
// fallback without a page. A terminal target also names who it is (`to`),
// which loomd keeps on the threads for follow-ups (RV-04).
function sendTarget(target) {
  if (!target || typeof target !== 'object') throw new Error('没有选择 Agent');
  const cli = target.kind === 'new' ? target.cli : target.newTask && target.newTask.cli;
  if (target.kind === 'new' || target.newTask) {
    if (!cli) throw new Error('新开只读解答需要指定 CLI');
    return { target: 'new', cli: String(cli) };
  }
  const to = {};
  for (const k of ['run', 'terminal', 'name']) if (typeof target[k] === 'string' && target[k]) to[k] = target[k];
  return Object.keys(to).some((k) => k !== 'name') ? { target: 'terminal', to } : { target: 'terminal' };
}

// followTarget is a thread's previous target as a pickAgent target: the
// page answers a follow-up with it at once while it is still there.
function followTarget(n) {
  const t = n && n.sentTo;
  if (!t || typeof t !== 'object') return null;
  const out = {};
  for (const k of ['run', 'terminal', 'cli', 'name']) if (typeof t[k] === 'string' && t[k]) out[k] = t[k];
  return out.run || out.terminal || out.cli ? out : null;
}

// anchorBlock is an outdated thread's code as it was when it was written
// (RV-08), shown above its messages.
function anchorBlock(n) {
  const code = n && n.anchor && typeof n.anchor.selected === 'string' ? n.anchor.selected : '';
  if (!code) return '';
  const fence = code.includes('```') ? '~~~~' : '```';
  return `评论时第 ${linesLabel(n)} 行的代码（现在已改动，找不到原位置）：\n\n${fence}\n${code}\n${fence}`;
}

function agentTextMessage(requestId, target, text) {
  return { type: 'agentText', requestId, target, text };
}

module.exports = {
  EMPTY_TREE, KINDS, sumTotals, formatCount, matchesFilter, parseFilter, fileEntries, buildTree, countFiles, diffResources,
  shortRef, normalizeTarget, specParams, targetLabel, compareEnds, viewTitle, diffTitle, updatedText, includesWorktree, liveCompare, watchRepos, groupsKey, AGENT_SCOPE, leftOut, docSide, joinPath, relPath, repoOf,
  sourceTags, clockText, selectionLines, newNoteBody, noteOnDocument, ontoCopy, unsent, untouched, noteLabel, messageAuthor, noteContext, linesLabel,
  findKey, mrHead, mrSummary, mrThreads, mrViewed, mrThreadOnDocument, pickAgentMessage, sendTarget, agentTextMessage,
  publishBlock, publishLine, notesByRepo, sinceLabel, followTarget, anchorBlock, defaultBaseText,
};
