// Pure terminal-link routing rules: no DOM imports, so the real modifier /
// swap / capability matrix and raw-URL validation are unit-testable.
export function isHttpUrl(raw) {
  if (typeof raw !== 'string' || !raw || /[\s\x00-\x1f]/.test(raw)) return false;
  try {
    const u = new URL(raw);
    return (u.protocol === 'http:' || u.protocol === 'https:') && !!u.host;
  } catch {
    return false;
  }
}

const action = (kind, native) => (kind === 'argo'
  ? { kind: 'argo', label: 'Argo 浏览器', icon: 'link' }
  : { kind: 'system', label: native ? '系统浏览器' : '在新标签页打开', icon: 'open' });
const primaryHint = (mac) => mac ? '⌘+点击' : 'Ctrl+点击';
const alternateHint = (mac) => mac ? '⇧⌘+点击' : 'Shift+Ctrl+点击';

// Native clients get the Argo/system pair in the order selected by the
// browserLinkSwap preference; shortcut hints follow menu position, so the
// first row is always the bare Cmd/Ctrl chord. Plain Web has no
// embedded-browser capability and offers only its current browser in a tab.
export function linkDestinations({ native = false, mac = false, swap = false } = {}) {
  const argo = action('argo', native);
  const system = action('system', native);
  if (!native) return { primary: { ...system, hint: primaryHint(mac) }, alternate: null };
  const primary = swap ? system : argo;
  const alternate = swap ? argo : system;
  return { primary: { ...primary, hint: primaryHint(mac) }, alternate: { ...alternate, hint: alternateHint(mac) } };
}

// FT64-02: a link a program asks to open (`loomd ui url`, the $BROWSER of
// Argo's terminals and Agents) goes where ⌘/Ctrl+click on a terminal link
// goes, but only when the caller's context is the one in view. A program in
// a background context (or one this page cannot place) must not switch the
// window under the user (BG121-01), and plain Web may not open a tab without
// a gesture: there the link is offered for one click. 'argo' | 'system' | 'offer'.
export function requestedLinkAction({ native = false, swap = false, foreground = false } = {}) {
  return native && foreground ? linkDestinations({ native, swap }).primary.kind : 'offer';
}

export function terminalLinkHint({ native = false, mac = false, swap = false } = {}) {
  if (!native) return mac ? '点击选择打开方式；⌘+点击在新标签打开' : '点击选择打开方式；Ctrl+点击在新标签打开';
  return swap
    ? `点击选择打开方式；${mac ? '⌘' : 'Ctrl'}+点击系统浏览器，${mac ? '⇧⌘' : 'Shift+Ctrl'}+点击 Argo 浏览器`
    : `点击选择打开方式；${mac ? '⌘' : 'Ctrl'}+点击 Argo 浏览器，${mac ? '⇧⌘' : 'Shift+Ctrl'}+点击系统浏览器`;
}

export function displayUrl(raw) {
  if (raw.length <= 78) return raw;
  return raw.slice(0, 56) + '…' + raw.slice(-18);
}

// FT66-04: a pane on another machine (terminal.remote). Its localhost is that
// machine's; Argo can only open the dev machine's, so ⌘/Ctrl+点击 asks first.
// Names only: a LAN address (10.x, 192.168.x) is the same host from here.
export function isLoopbackUrl(raw) {
  if (!isHttpUrl(raw)) return false;
  const h = new URL(raw).hostname.toLowerCase();
  return h === 'localhost' || h.endsWith('.localhost') || /^127(?:\.\d{1,3}){3}$/.test(h) || h === '[::1]' || h === '0.0.0.0';
}
const mod = (mac) => (mac ? '⌘' : 'Ctrl');
export const remoteLinkHint = (host, { mac = false } = {}) => `这是 ${host} 上的地址；${mod(mac)}+点击先确认：远程上同一端口是另一个服务`;
export const remotePathHint = (host, abs, { mac = false, line = 0 } = {}) => `这是 ${host} 上的路径；${mod(mac)}+点击打开的是远程上的同名文件 ${abs}${line ? ':' + line : ''}`;
export const remoteLoopbackLabels = (host, raw) => ({ header: `${host} 上的地址：${displayUrl(raw)}`, copy: '复制链接', open: '仍在远程打开' });
