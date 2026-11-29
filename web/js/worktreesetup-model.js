// FT128-03: the one-off hint after Argo creates a worktree of a repository
// without initialisation settings, and what 「设置」 pre-fills. The hint itself
// comes from GET /api/worktree-setup/hint (docs/api.md v1.43).

const SHOWN_FILES = 3;

const fileList = (files) => (files.length > SHOWN_FILES
  ? `${files.slice(0, SHOWN_FILES).join('、')} 等 ${files.length} 个文件` : files.join('、') + ' ');

const depCommands = (deps) => deps.map((d) => d.init).filter(Boolean);

// setupHintText is the toast text for repository name, '' for no hint.
export function setupHintText(hint, name) {
  if (!hint?.show) return '';
  const files = hint.files || [], deps = hint.deps || [];
  let text = '';
  if (files.length) text += `主检出里有 ${fileList(files)}没进 git，要在新工作树里自动复制吗？`;
  if (deps.length) {
    const cmds = depCommands(deps);
    text += `${deps.map((d) => d.dir).join('、')} 不会复制，` + (cmds.length ? `可以设初始化命令 ${cmds.join('、')}。` : '可以在初始化命令里安装依赖。');
  }
  return text && `${name}：${text}`;
}

// setupPrefill is the settings dialog's starting copy list and init command,
// or null when the repository already has settings (they win) or no hint.
export function setupPrefill(config, hint) {
  if (!hint?.show) return null;
  const c = config || {};
  if (c.copy?.length || c.init || c.archive || c.check) return null;
  return { copy: hint.copy || [], init: depCommands(hint.deps || []).join(' && ') };
}

// copyModesFor keeps only explicit modes for current, de-duplicated Copy rows.
// Missing/unknown values stay ordinary copies; in particular node_modules never
// becomes shared through a hint, a stale mode entry, or a default.
export function copyModesFor(paths, modes = {}) {
  const out = {}, seen = new Set();
  for (const path of paths || []) {
    if (seen.has(path)) continue;
    seen.add(path);
    const mode = modes?.[path];
    if (mode === 'clone' || mode === 'shared') out[path] = mode;
  }
  return out;
}

export function sharedCopyPaths(paths, modes = {}) {
  const active = copyModesFor(paths, modes);
  return [...new Set((paths || []).filter((path) => active[path] === 'shared'))];
}

export function samePathSet(a, b) {
  const left = new Set(a || []), right = new Set(b || []);
  return left.size === right.size && [...left].every((path) => right.has(path));
}
