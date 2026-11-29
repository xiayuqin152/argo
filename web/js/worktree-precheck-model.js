// Pure decisions for the parallel-worktree merge precheck (featscan4 #5).
// The server (internal/worktrees/precheck.go) owns the git reads; this only
// turns its PrecheckResult into row badges and same-file hints. No DOM here.

// mergeBadge summarises one worktree row's predicted merge. Returns null when
// the precheck has no row for this path or nothing is worth flagging.
export function mergeBadge(entry, precheck) {
  const m = precheck?.merges?.find((x) => x.path === entry?.path);
  if (!m) return null;
  if (m.error) {
    return { tone: 'warn', text: '预检不可用', title: `合并预检：${m.error}` };
  }
  if (!m.supported) return null;
  if (!m.clean) {
    const n = (m.conflicts || []).length;
    return {
      tone: 'warn',
      text: `合并冲突 ${n}`,
      title: `合入 ${m.base || 'base'} 预测冲突 ${n} 个文件：\n${(m.conflicts || []).join('\n')}`,
    };
  }
  return { tone: 'ok', text: '合并干净', title: `合入 ${m.base || 'base'} 预测无冲突` };
}

// sameFileHints returns the same-file warnings that name this worktree path,
// each with the other worktree basenames and the shared file.
export function sameFileHints(path, precheck) {
  if (!path || !Array.isArray(precheck?.sameFiles)) return [];
  return precheck.sameFiles
    .filter((w) => Array.isArray(w.worktrees) && w.worktrees.includes(path))
    .map((w) => ({
      file: w.path,
      worktrees: w.worktrees,
      others: w.worktrees.filter((p) => p !== path),
    }));
}

// sameFileBadge is the one compact pill a sidebar row gets for same-file
// overlaps; the dialog row shows the full list.
export function sameFileBadge(path, precheck) {
  const hints = sameFileHints(path, precheck);
  if (!hints.length) return null;
  const files = hints.length;
  const title = hints.slice(0, 10).map((h) => {
    const names = h.others.map((p) => p.split('/').pop()).join('、');
    return `${h.file}：与 ${names} 同改`;
  }).join('\n') + (hints.length > 10 ? '\n…' : '');
  return { tone: 'warn', text: `同改 ${files}`, title };
}

// warningsFor returns the precheck warnings that name this worktree (or its
// repository path). The server's warnings are human-readable strings; the
// sidebar only needs the ones that apply to the row it is drawing.
export function warningsFor(path, precheck) {
  if (!path || !Array.isArray(precheck?.warnings)) return [];
  return precheck.warnings.filter((w) => typeof w === 'string' && w.includes(path));
}

// precheckSummary is the dialog headline line.
export function precheckSummary(precheck) {
  if (!precheck) return '';
  const conflicts = (precheck.merges || []).filter((m) => !m.clean && !m.error && m.supported).length;
  const parts = [];
  if (!precheck.supported) parts.push('git 版本过旧，未做合并预测');
  parts.push(`预测冲突的工作树 ${conflicts} 个`);
  parts.push(`同改文件 ${(precheck.sameFiles || []).length} 个`);
  return parts.join(' · ');
}
