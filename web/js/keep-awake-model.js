// Pure keep-awake rules, shared by the page bridge and node tests. No polling:
// the caller supplies the host/agent collections the page already maintains.
export const KEEP_AWAKE_MODES = Object.freeze(['auto', 'on', 'off']);
export const normalizeKeepAwakeMode = (mode) => KEEP_AWAKE_MODES.includes(mode) ? mode : 'auto';

export function keepAwakeState(native = globalThis.window?.loomNative) {
  const s = native?.keepAwake;
  if (!s || typeof s.active !== 'boolean' || !KEEP_AWAKE_MODES.includes(s.mode)) return null;
  return { mode: normalizeKeepAwakeMode(s.mode), active: s.active, reason: typeof s.reason === 'string' ? s.reason : '' };
}

export function keepAwakeHint({ mode, active, reason = '' }) {
  const base = mode === 'auto'
    ? '任一已连接主机上有 Agent 运行，或正在操控手机或 Argo 内置浏览器时保持唤醒；全部空闲、等你回答、操控结束或主机离线时释放。浏览器命令结束后保留 5 分钟。'
    : mode === 'on'
      ? '页面有已连接主机时始终保持唤醒；页面断开或全部主机离线时释放。'
      : '不阻止 Mac 进入空闲睡眠。';
  return `${base}只阻止系统空闲睡眠，显示器可照常关闭；合上笔记本盖子且没有外接显示器时仍会睡眠，这是 macOS 系统行为。${active ? `现在：保持唤醒中${reason ? `（${reason}）` : ''}。` : ''}`;
}

export function keepAwakeStatusText(state) {
  return `${state?.reason || 'Argo 正在保持唤醒'}，已阻止睡眠（屏幕可熄灭）`;
}

// Online is true when at least one host is usable. Working ignores cached
// cards of an offline host: its last known "working" is not a current fact.
// Device control follows the same rule and is reset on transport loss.
export function keepAwakePageState(hosts, listsForHost, control = {}) {
  let online = false;
  for (const host of hosts || []) {
    if (!host?.online || typeof host.id !== 'string') continue;
    online = true;
    for (const list of listsForHost(host.id) || []) {
      if ((list || []).some((agent) => agent?.state === 'working')) {
        return { online, working: true, phone: control.phone === true, browser: control.browser === true };
      }
    }
  }
  return { online, working: false, phone: online && control.phone === true, browser: online && control.browser === true };
}

export function keepAwakeRequested(mode, page) {
  if (!page?.online || mode === 'off') return false;
  if (mode === 'on') return true;
  return mode === 'auto' && (page.working === true || page.phone === true || page.browser === true);
}

// Reports only real transitions. If the native post fails, the last state is
// not remembered and the next existing Agent/host/control event retries it.
export function createKeepAwakePublisher(read, send) {
  let last = null;
  return () => {
    const next = read();
    if (last && last.online === next.online && last.working === next.working &&
        last.phone === next.phone && last.browser === next.browser) return false;
    const message = { type: 'keepAwake', online: next.online, working: next.working,
      phone: next.phone === true, browser: next.browser === true };
    if (send(message) === false) return false;
    last = { online: message.online, working: message.working, phone: message.phone, browser: message.browser };
    return true;
  };
}
