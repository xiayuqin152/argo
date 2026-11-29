// Sparse checkout (部分检出, 2026-11) decisions shared by every page surface:
// the new-task/add-repository dialogs, the per-repository worktree settings,
// the workspace card and the worktree manager. Pure functions only; the
// daemon validates again and is authoritative.

// How many directories a one-line label shows before it counts the rest.
export const SPARSE_SHOWN = 2;

// dirsText joins a directory set for one line.
export function dirsText(dirs, max = SPARSE_SHOWN) {
  const list = (dirs || []).filter(Boolean);
  if (!list.length) return '';
  if (list.length <= max) return list.join('、');
  return list.slice(0, max).join('、') + `…等 ${list.length} 个`;
}

// parseDirs splits an editor value: one repository-relative directory per
// line, commas also accepted; blanks and duplicates dropped.
export function parseDirs(text) {
  const seen = new Set();
  const out = [];
  for (const part of String(text || '').split(/[\n,]/)) {
    const p = part.trim();
    if (!p || seen.has(p)) continue;
    seen.add(p);
    out.push(p);
  }
  return out;
}

// dirsError mirrors the daemon's directory rules: repository-relative, no
// `..`, no `.git`, and none of cone mode's pattern characters (a pattern
// would silently widen the set). '' means no local complaint.
export function dirsError(dirs) {
  for (const raw of dirs || []) {
    const p = String(raw).trim();
    if (!p) return '目录不能为空';
    if (p.startsWith('/') || /^[A-Za-z]:[\\/]/.test(p)) return `「${p}」是绝对路径，需要仓库相对路径`;
    const parts = p.split('/');
    if (parts.includes('..')) return `「${p}」不能指向仓库外`;
    if (parts.includes('.git')) return `「${p}」不能包含 .git`;
    if (/[*?[\]\\]/.test(p) || p.startsWith('!')) return `「${p}」含稀疏模式保留字符（* ? [ ] \\ 或以 ! 开头）`;
  }
  return '';
}

// commonPresetNames lists the preset names every selected repository defines,
// so one choice applies to the whole task. configs is a list of the
// worktreeSetup `config` objects (a missing one contributes no names).
export function commonPresetNames(configs) {
  const sets = (configs || []).map((c) => new Set(((c && c.sparsePresets) || []).map((p) => p && p.name).filter(Boolean)));
  if (!sets.length) return [];
  return [...sets[0]].filter((name) => sets.every((s) => s.has(name)));
}

// presetPaths is the directory set of one preset, [] when it is not defined.
export function presetPaths(config, name) {
  const p = ((config && config.sparsePresets) || []).find((x) => x && x.name === name);
  return p && Array.isArray(p.paths) ? p.paths : [];
}

// gitSparse is the directory set GET /api/git/status reported for one root.
export function gitSparse(entry) {
  return Array.isArray(entry?.sparse) ? entry.sparse : [];
}

// sparseRoots picks the roots of paths (a workspace's focused directories)
// whose checkout is partial: [{root, dirs}].
export function sparseRoots(gitMap, paths) {
  const out = [];
  for (const p of paths || []) {
    const dirs = gitSparse(gitMap && gitMap.get ? gitMap.get(p) : null);
    if (dirs.length) out.push({ root: p, dirs });
  }
  return out;
}

// sparseLabel is the workspace card's one-line text: 「部分检出：src、docs」,
// with the other partial repositories counted. '' when nothing is partial.
export function sparseLabel(roots, max = SPARSE_SHOWN) {
  const list = roots || [];
  if (!list.length) return '';
  const rest = list.length > 1 ? `（另有 ${list.length - 1} 个仓库）` : '';
  return `部分检出：${dirsText(list[0].dirs, max)}${rest}`;
}

// sparseTitle is the tooltip behind that label: every partial root with its
// directory set.
export function sparseTitle(roots) {
  return (roots || []).map((r) => `${r.root}：${(r.dirs || []).join('、')}`).join('\n');
}
