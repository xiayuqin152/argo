// Pure text helpers of the checkpoint dialogs (docs/api.md v1.31), kept out
// of checkpoints.js so node tests can check them without a DOM.
import { whenText } from './time-text.js';

const short = (sha) => (sha ? sha.slice(0, 8) : '');
const branchName = (ref) => (!ref ? '' : ref === 'HEAD' ? '（分离 HEAD）' : ref.replace(/^refs\/heads\//, ''));

// originText names the Agent behind an automatic checkpoint, '' otherwise.
export function originText(cp) {
  if (!cp?.run) return '';
  const who = cp.agent ? `Agent「${cp.agent}」` : 'Agent';
  const turn = cp.turn ? ` 第 ${cp.turn} 轮` : '';
  return `${who}${turn}${cp.prompt ? `：${cp.prompt}` : ''}`;
}

export function sizeText(bytes) {
  const n = Number(bytes) || 0;
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(n < 10240 ? 1 : 0)} KB`;
  if (n < 1024 ** 3) return `${(n / 1024 / 1024).toFixed(n < 10 * 1024 * 1024 ? 1 : 0)} MB`;
  return `${(n / 1024 ** 3).toFixed(1)} GB`;
}

const listText = (items, max = 3) => items.slice(0, max).join('、') + (items.length > max ? ` 等 ${items.length} 个` : '');

// driftLines describes, per repository, what a working-tree restore leaves
// behind: HEAD/branch moves and staged entries that differ from the
// checkpoint. Each entry is {repo, lines: [string]}; repositories without
// drift are omitted.
export function driftLines(plan) {
  const out = [];
  for (const r of plan?.repos || []) {
    const lines = [];
    const hd = r.head;
    if (hd) {
      if (hd.branchChanged) lines.push(`分支已从 ${branchName(hd.fromBranch)} 换成 ${branchName(hd.toBranch)}；恢复不切换分支，HEAD 仍在 ${branchName(hd.toBranch)}。`);
      if (hd.from !== hd.to) {
        if (hd.ahead > 0) {
          lines.push(`HEAD 自检查点后前进了 ${hd.ahead} 个提交（${short(hd.from)} → ${short(hd.to)}）。恢复不撤销这些提交；如需一并撤回，可在终端执行 git reset --soft ${short(hd.from)}（只移动分支，不改工作树和暂存区）。`);
        } else if (!hd.from) {
          lines.push(`检查点时还没有提交，现在 HEAD 是 ${short(hd.to)}。恢复不撤销提交。`);
        } else {
          lines.push(`HEAD 已从 ${short(hd.from)} 变为 ${short(hd.to)}（不是单纯前进）。恢复不移动 HEAD，也不撤销提交。`);
        }
      }
    }
    if (r.indexUnknown) {
      lines.push('这个检查点没有记录暂存区，无法比较；恢复后先用 git status 查看暂存区。');
    } else if (r.staged?.length) {
      const carried = r.staged.filter((s) => s.carried).map((s) => s.rel);
      const other = r.staged.filter((s) => !s.carried).map((s) => s.rel);
      if (carried.length) lines.push(`暂存区有 ${carried.length} 个文件与检查点时不同：${listText(carried)}。不重置暂存区时，下一次提交会带上这些改动（提交的是暂存区里的版本，不是恢复后的工作树）。`);
      if (other.length) lines.push(`另有 ${other.length} 个文件的暂存内容与检查点时不同，但与当前 HEAD 一致：${listText(other)}。`);
    }
    if (lines.length) out.push({ repo: r.name, lines });
  }
  return out;
}

// agentMessage is what 「告诉 Agent」 sends after a restore: which files
// changed under it and that it must re-read them. At most max paths are
// listed; the rest are counted.
export function agentMessage(res, label, { max = 30 } = {}) {
  const groups = [
    ['改写', (res?.rewritten || []).map((f) => f.path)],
    ['删除', (res?.deleted || []).map((f) => f.path)],
    ['暂存区已重置', (res?.unstaged || []).map((f) => f.path)],
  ].filter(([, list]) => list.length);
  const lines = [`工作区刚被恢复到检查点「${label}」（这是用户在 Argo 里做的恢复，不是你的改动）。`];
  let left = max;
  for (const [name, list] of groups) {
    const shown = list.slice(0, Math.max(0, left));
    left -= shown.length;
    lines.push(`${name}（${list.length}）：`);
    for (const p of shown) lines.push(`- ${p}`);
    if (shown.length < list.length) lines.push(`- …另有 ${list.length - shown.length} 个`);
  }
  lines.push('这些文件的内容已经和你之前读到的不同。继续之前请重新读取它们；除非我要求，不要把被恢复的内容改回去。');
  return lines.join('\n');
}

// Checkpoints minutes apart differ by their seconds.
export const timeText = (iso) => whenText(iso, new Date(), { seconds: true });

// idTime reads the creation time out of a checkpoint id
// (20261105T150405.000000000Z-<hex>); null when it is not one.
export function idTime(id) {
  const m = /^(\d{4})(\d{2})(\d{2})T(\d{2})(\d{2})(\d{2})/.exec(id || '');
  return m ? new Date(Date.UTC(+m[1], m[2] - 1, +m[3], +m[4], +m[5], +m[6])) : null;
}

// deltaText is the row's 「相对上一个检查点 +a ~m -d」; '' for the first
// checkpoint and for records made before the delta was recorded.
export function deltaText(cp) {
  const d = cp?.delta;
  if (!d) return '';
  if (!d.added && !d.modified && !d.deleted) return '相对上一个检查点无文件变化';
  return `相对上一个检查点 +${d.added || 0} ~${d.modified || 0} -${d.deleted || 0}`;
}

// restoreLabel names what a pre-restore checkpoint undoes:
// 「恢复「<target note or time>」之前」, the target looked up in list (its
// id still dates it after the target was cleaned up).
export function restoreLabel(cp, list = []) {
  if (cp?.trigger !== 'restore' || !cp.restoreOf) return '';
  const target = list.find((x) => x.id === cp.restoreOf);
  const what = target?.note || timeText(target?.created || idTime(cp.restoreOf) || '');
  return what ? `恢复「${what}」之前` : '恢复之前';
}

// userNote hides the raw-id note rounds 1–2 wrote on pre-restore records.
export const userNote = (cp) => (cp?.note && cp.note !== `恢复前：${cp.restoreOf}` ? cp.note : '');

// costText is a repository's snapshot cost when it is worth showing (≥ 1 s
// or ≥ 1 MB of new objects); title is always the full line.
export function costText(repos = []) {
  const ms = repos.reduce((n, r) => n + (r.millis || 0), 0);
  const bytes = repos.reduce((n, r) => n + (r.addedBytes || 0), 0);
  const title = `快照耗时 ${(ms / 1000).toFixed(1)} 秒，新增对象约 ${sizeText(bytes)}`;
  return { text: ms >= 1000 || bytes >= 1024 * 1024 ? title : '', title };
}

// groupByDir groups plan files by their parent directory, keeping order.
export function groupByDir(files) {
  const groups = new Map();
  for (const f of files) {
    const i = f.rel.lastIndexOf('/');
    const dir = i < 0 ? '' : f.rel.slice(0, i);
    if (!groups.has(dir)) groups.set(dir, []);
    groups.get(dir).push(f);
  }
  return [...groups].map(([dir, list]) => ({ dir, files: list }));
}

// restorePaths turns the confirmation's selection into the request's
// paths: null when every listed file is selected (the plan's own scope),
// otherwise the selected absolute paths plus, with resetIndex, the staged
// paths whose work tree already matches (they are not listed as files).
export function restorePaths(plan, selected, resetIndex) {
  const listed = (plan?.repos || []).flatMap((r) => [...r.rewrite, ...r.delete]);
  if (listed.every((f) => selected.has(f.path))) return null;
  const out = listed.filter((f) => selected.has(f.path)).map((f) => f.path);
  if (resetIndex) {
    const files = new Set(listed.map((f) => f.path));
    for (const r of plan.repos) for (const s of r.staged || []) if (!files.has(s.path)) out.push(s.path);
  }
  return out;
}

// skippedDirsText lists a checkpoint's untracked directories left out for
// the totals ('' when none).
export function skippedDirsText(cp) {
  const dirs = (cp?.repos || []).flatMap((r) => (r.skippedDirs || []).map((d) => `${r.name}/${d.dir ? d.dir + '/' : ''}${d.loose ? '（直接的未跟踪文件）' : ''}（${sizeText(d.bytes)}，${d.files} 个文件）`));
  return dirs.length ? `未跟踪且过大，未记录：${listText(dirs)}；建议加入 .gitignore` : '';
}

// stagedRefs is the staged list a confirmation dialog shows, in the form the
// restore request confirms it ({repo: repository top level, rel}). With
// paths (a narrowed selection) only the entries inside it are confirmed:
// the server recomputes the staged list for that scope and must find the
// same set.
export function stagedRefs(plan, paths = null) {
  const inScope = (abs) => !paths || paths.some((p) => abs === p || abs.startsWith(p + '/'));
  return (plan?.repos || []).flatMap((r) => (r.staged || []).filter((s) => inScope(s.path)).map((s) => ({ repo: r.path, rel: s.rel })));
}

// pruneSummary is the confirmation text of 「清理旧检查点」 for a preview.
export function pruneSummary(plan) {
  const remove = plan?.remove || [];
  const manual = remove.filter((c) => c.trigger === 'manual').length;
  const lines = [];
  lines.push(remove.length
    ? `将删除 ${remove.length} 个检查点（手动 ${manual} 个，自动 ${remove.length - manual} 个），约可释放 ${sizeText(plan.bytes)}（仓库下一次 git gc 后回收）。`
    : '没有要删除的检查点。');
  if (plan?.otherRefs) lines.push(`另外删除 ${plan.otherRefs} 个对比或无记录的引用。`);
  lines.push(plan?.restoreKept ? `${plan.restoreKept} 个「恢复前」检查点不会删除，仍可用来撤销恢复。` : '「恢复前」检查点不会被清理。');
  if (plan?.pinnedKept) lines.push(`${plan.pinnedKept} 个固定的检查点不会删除。`);
  return lines;
}

// D73/FT16-04: the one-time 「开启自动检查点？」 prompt goes to the first
// Agent of the workspace that has changed a file and still has its terminal,
// only while the server's automatic switch is known to be off, the prompt was
// never answered and the workspace has no checkpoint at all. '' otherwise.
export function autoHintRun({ synced, auto, answered, checkpoints, agents }) {
  if (!synced || auto || answered || checkpoints !== 0) return '';
  return (agents || []).find((a) => a.edited && a.terminal && a.run)?.run || '';
}

// untrackedText is a repository's recorded untracked files for a row.
export function untrackedText(r) {
  const n = r?.untrackedCount || 0;
  return n ? `收录的未跟踪文件 ${n} 个` : '';
}

// confirmedFiles is the rewrite/delete list a restore confirms (BG157-01):
// exactly the listed files the dialog has ticked, in the server's form.
// loomd touches nothing outside it.
export function confirmedFiles(plan, selected) {
  return (plan?.repos || []).flatMap((r) => [
    ...r.rewrite.filter((f) => selected.has(f.path)).map((f) => ({ repo: r.path, rel: f.rel, kind: 'rewrite' })),
    ...r.delete.filter((f) => selected.has(f.path)).map((f) => ({ repo: r.path, rel: f.rel, kind: 'delete' })),
  ]);
}

// unconfirmedReason says why the restore left a path alone.
export const unconfirmedReason = (u) => (u?.kind === 'delete' ? '确认后新出现，没有删除' : '确认后才有改动，没有改写');
