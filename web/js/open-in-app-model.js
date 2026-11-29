// 「在 Mac 上打开」 model: the catalog the Mac shell reports (installed
// VS Code / Cursor / Zed / Finder and the user's custom apps), what each entry
// can do for a local or a remote host, and the menu rows both entry points
// share. Pure data and text, no DOM and no bridge, so `node --test` drives it.
// The shell side is LoomKit/OpenInApp.swift; the bridge wiring is
// open-in-app.js and docs/api.md.

export const FINDER_ID = 'finder';
export const MAX_CUSTOM = 20;
export const CUSTOM_LABEL_MAX = 60;
export const CUSTOM_COMMAND_MAX = 300;

const ID = /^[A-Za-z0-9_-]{1,64}$/;
const REMOTES = new Set(['vscode', 'zed']);
const text = (v, max) => (typeof v === 'string' ? v.slice(0, max) : '');

// One `openInApps` reply → the apps the page will offer. Unknown fields are
// ignored, a malformed row is dropped, and the shell's order is kept (presets
// first, Finder, then the user's apps).
export function cleanCatalog(raw) {
  const out = [];
  const seen = new Set();
  for (const item of Array.isArray(raw) ? raw : []) {
    if (!item || typeof item !== 'object') continue;
    const id = typeof item.id === 'string' ? item.id : '';
    const label = text(item.label, CUSTOM_LABEL_MAX).trim();
    if (!ID.test(id) || !label || seen.has(id)) continue;
    seen.add(id);
    out.push({
      id,
      label,
      command: text(item.command, CUSTOM_COMMAND_MAX),
      installed: item.installed === true,
      remote: REMOTES.has(item.remote) ? item.remote : '',
      custom: item.custom === true || id.startsWith('custom-'),
    });
  }
  return out;
}

// Whether this entry can open a path of a host of this kind. A remote host has
// no Finder and no local-only app; the row stays visible (disabled) so the
// reason is on screen, never silently missing.
export function availability(app, hostKind) {
  const remoteHost = hostKind !== 'local';
  if (app.id === FINDER_ID) {
    return remoteHost
      ? { disabled: true, sub: '仅本地', title: 'Finder 只能打开这台 Mac 上的路径；远程工作区请用 VS Code / Cursor 的 Remote-SSH 或 Zed 的 SSH' }
      : { disabled: false, sub: '', title: '' };
  }
  if (remoteHost && !app.remote) {
    return { disabled: true, sub: '仅本地', title: `${app.label} 不支持通过 SSH 打开远程路径；请用 VS Code、Cursor 或 Zed` };
  }
  if (remoteHost) {
    return { disabled: false, sub: app.remote === 'zed' ? 'SSH' : 'Remote SSH', title: `${app.label} 用你已有的 ssh 配置打开这台远程上的工作区` };
  }
  return { disabled: false, sub: '', title: '' };
}

// The rows both menus add (workspace menu, file path menu). A header and the
// user's customize entry stay even when nothing is installed, so the menu
// says why instead of silently having no external-app group.
export function menuItems({ apps, hostKind, isDir, onOpen, onCustomize }) {
  const installed = (Array.isArray(apps) ? apps : []).filter((app) => app.installed);
  const rows = installed.map((app) => {
    const state = availability(app, hostKind);
    return {
      label: app.id === FINDER_ID ? (isDir ? '在 Finder 中打开' : '在 Finder 中显示') : `用 ${app.label} 打开`,
      icon: app.id === FINDER_ID ? 'folderOpen' : 'code',
      disabled: state.disabled,
      sub: state.sub || undefined,
      title: state.disabled ? state.title : undefined,
      onClick: state.disabled ? undefined : () => onOpen(app),
    };
  });
  return [
    { header: '在 Mac 上打开' },
    ...(rows.length ? rows : [{ label: '本地没有检测到已安装的编辑器', disabled: true, title: '安装 VS Code、Cursor 或 Zed 后重新打开菜单；也可以在设置里添加别的 App' }]),
    { label: '自定义外部 App…', icon: 'settings', onClick: onCustomize },
  ];
}

// Settings form validation, mirroring LoomKit/OpenInAppCustomRules so the user
// sees a problem without a round trip. '' means the list can be saved.
export function saveProblem(drafts) {
  if (!Array.isArray(drafts)) return 'App 列表无效';
  if (drafts.length > MAX_CUSTOM) return `最多添加 ${MAX_CUSTOM} 个外部 App`;
  const seen = new Set();
  for (const draft of drafts) {
    const label = String(draft?.label ?? '').trim();
    const command = String(draft?.command ?? '').trim();
    if (!label) return 'App 名称不能为空';
    if ([...label].length > CUSTOM_LABEL_MAX) return `App 名称最多 ${CUSTOM_LABEL_MAX} 个字`;
    if (!command) return `「${label}」的命令不能为空`;
    if (command.length > CUSTOM_COMMAND_MAX) return `「${label}」的命令最多 ${CUSTOM_COMMAND_MAX} 个字符`;
    if (/\s/.test(command)) return `「${label}」的命令只能填可执行文件本身（如 code、/usr/local/bin/subl），不能带参数或空格`;
    if (seen.has(command)) return `命令重复：${command}`;
    seen.add(command);
  }
  return '';
}

// What the settings page posts: trimmed label/command, no ids (the shell keeps
// the id of an unchanged command).
export function savePayload(drafts) {
  return (Array.isArray(drafts) ? drafts : []).map((draft) => ({
    label: String(draft?.label ?? '').trim(),
    command: String(draft?.command ?? '').trim(),
  }));
}

// The `openInApp` message, or null when the request is not shaped right.
export function openMessage({ id, hostID, appId, paths, line }) {
  const list = (Array.isArray(paths) ? paths : []).filter((p) => typeof p === 'string' && p.startsWith('/') && p.length <= 4096);
  if (!Number.isInteger(id) || id <= 0) return null;
  if (typeof hostID !== 'string' || !hostID) return null;
  if (typeof appId !== 'string' || !ID.test(appId)) return null;
  if (!list.length || list.length > 16) return null;
  const msg = { type: 'openInApp', id, hostID, appId, paths: list };
  // A line belongs to one file; a multi-root workspace has no line to go to.
  if (Number.isInteger(line) && line > 0 && list.length === 1) msg.line = line;
  return msg;
}

// The settings row's third column: how this app reaches a dev machine.
export function remoteLabel(app) {
  return app?.remote === 'vscode' ? 'Remote-SSH' : app?.remote === 'zed' ? 'SSH' : '仅本地';
}
