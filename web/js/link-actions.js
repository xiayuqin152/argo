// Terminal HTTP(S) link actions. Bare URL links and OSC 8 hyperlinks both use
// this module; the displayed label is never used as the destination.
import { bus, isMac } from './util.js';
import { inNativeShell, openExternal, post as nativePost } from './bridge.js';
import { activeHostID, pageHostID } from './host-client.js';
import { forwardTarget, loopbackOpenPlan, LOOPBACK_UNREACHABLE } from './host-egress-model.js';
import { hostView } from './hosts.js';
import { contextMenu, toast } from './ui.js';
import { writeClipboard } from './clipboard.js';
import { isHttpUrl, linkDestinations, terminalLinkHint, displayUrl, requestedLinkAction, isLoopbackUrl, remoteLoopbackLabels } from './link-routing.js';

export { isHttpUrl, linkDestinations, terminalLinkHint };
export { isLoopbackUrl, remoteLinkHint, remotePathHint } from './link-routing.js';

const seenEvents = new WeakSet();

// Feature modules put rows at the top of the plain-click menu (FT9-02: an
// internal MR link gets 「在 Argo 查看 MR」). fn(raw, {ctx}) returns
// contextMenu items, [] when the URL is not theirs. Modifier clicks never
// consult them, so ⌘/Ctrl+点击 keeps its destination.
const menuProviders = [];
export function registerLinkMenuItems(fn) { menuProviders.push(fn); }
function providedItems(raw, ctx) {
  const out = [];
  for (const fn of menuProviders) {
    // A broken provider never blocks the menu, but it is reported as a page
    // error (BG59-02) so a missing row has a trace.
    try { out.push(...(fn(raw, { ctx }) || [])); } catch (e) { reportError(e); }
  }
  return out;
}
const isMacPlatform = () => isMac;
const modHeld = (ev) => (isMacPlatform() ? !!ev?.metaKey : !!ev?.ctrlKey);

// The system-browser action is the same boundary as the Argo one (X5, U159): a
// remote host's loopback URL belongs to that machine, so the shell forwards it
// through the tunnel (`openPort`) instead of handing it to this Mac's default
// browser, and a page outside the shell refuses it. The page host's own
// loopback stays a plain system open (A behavior).
export function openSystem(raw, hostID = activeHostID()) {
  const plan = loopbackOpenPlan({ url: raw, want: 'system', view: hostView(hostID), hostID, pageHostID: pageHostID(), inShell: inNativeShell() });
  if (plan === 'refuse') { refuseLoopback(raw, hostID); return; }
  if (plan === 'tunnel') {
    const target = forwardTarget(raw);
    const message = { type: 'openPort', hostID, port: target.port, path: target.path };
    if (target.secure) message.secure = true;
    nativePost(message);
    return;
  }
  // The system action deliberately bypasses browserLinkSwap and the Argo
  // bus: the native bridge uses NSWorkspace's default browser; plain Web
  // opens a new tab in the user's current browser.
  openExternal(raw);
}

// The same notice the shell's own refusals use (ports.js, merged per host+URL).
export function refuseLoopback(raw, hostID = activeHostID()) {
  window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'loopbackRefusal', hostID, url: raw, message: LOOPBACK_UNREACHABLE } }));
}

function run(destination, raw, { ctx, key, hostID, claim, reuse, onArgo } = {}) {
  if (destination.kind === 'argo') {
    onArgo?.();
    // browser.js owns the pane wiring and will reject unsupported contexts.
    bus.emit('open-url', { url: raw, force: 'argo', ctx, key, hostID, claim, reuse });
    return;
  }
  openSystem(raw, hostID);
}

async function copy(raw) {
  try {
    await (typeof writeClipboard === 'function' ? writeClipboard(raw) : navigator.clipboard.writeText(raw));
    toast('已复制链接');
    return true;
  } catch { toast('复制链接失败：浏览器不允许访问剪贴板', 'err'); return false; }
}

function restore(focusTerminal, reason) {
  // Escape and explicit menu actions return to the originating terminal;
  // outside/blur/replace/programmatic closes leave focus where the user moved it.
  if (reason !== 'escape' && reason !== 'action') return false;
  if (typeof focusTerminal === 'function') {
    try { if (focusTerminal() !== false) return true; } catch { /* pane may have closed */ }
  }
  return false;
}

function placeMenu(ev, items, focusTerminal) {
  let x = Number.isFinite(ev?.clientX) ? ev.clientX : 8;
  let y = Number.isFinite(ev?.clientY) ? ev.clientY : 8;
  if (x === 0 && y === 0 && !ev?.detail) {
    const rect = ev?.currentTarget?.getBoundingClientRect?.() || ev?.target?.getBoundingClientRect?.();
    if (rect && Number.isFinite(rect.left) && Number.isFinite(rect.bottom)) {
      x = rect.left;
      y = rect.bottom + 4;
    }
  }
  const el = contextMenu(x, y, items, { label: '链接操作' });
  const baseRestore = el._restore;
  el._restore = (reason) => {
    if (restore(focusTerminal, reason)) return;
    baseRestore?.(reason);
  };
}

// FT66-04: ⌘/Ctrl+点击 on a localhost link in a pane that is on another
// machine: the address is that machine's, so ask before opening the dev
// machine's same port. Two rows only; nothing opens without the second click.
function openRemoteMenu(raw, ev, target, { remoteHost, focusTerminal, ctx, key, hostID, onArgo }) {
  const t = remoteLoopbackLabels(remoteHost, raw);
  placeMenu(ev, [
    { header: t.header, title: raw, url: true },
    { label: t.copy, icon: 'copy', onClick: () => { void copy(raw); } },
    { label: t.open, icon: target.icon, title: `${target.label}：${raw}`, onClick: () => run(target, raw, { ctx, key, hostID, onArgo }) },
  ], focusTerminal);
}

function openMenu(raw, ev, { native, mac, swap, focusTerminal, ctx, key, remoteHost, hostID, onArgo }) {
  const { primary, alternate } = linkDestinations({ native, mac, swap });
  const extra = providedItems(raw, ctx);
  const remote = remoteHost && isLoopbackUrl(raw);
  const items = [
    { header: remote ? remoteLoopbackLabels(remoteHost, raw).header : displayUrl(raw), title: raw, url: true },
    ...(extra.length ? [...extra, '-'] : []),
    { label: '复制链接', icon: 'copy', onClick: () => { void copy(raw); } },
    '-',
    { label: primary.label, icon: primary.icon, key: primary.hint, onClick: () => run(primary, raw, { ctx, key, hostID, onArgo }) },
  ];
  if (alternate) items.push({ label: alternate.label, icon: alternate.icon, key: alternate.hint, onClick: () => run(alternate, raw, { ctx, key, hostID, onArgo }) });
  placeMenu(ev, items, focusTerminal);
}

// Returns true only when this module handled the gesture. Shift-only, Alt,
// non-left buttons and invalid/unsafe schemes are left to the terminal/TUI.
export function handleTerminalLink(raw, ev, opts = {}) {
  if (!isHttpUrl(raw)) return false;
  if (ev && ev.button !== undefined && ev.button !== 0) return false;
  if (ev?.altKey) return false;
  const mod = modHeld(ev);
  if (ev?.shiftKey && !mod) return false;
  const native = !!opts.native;
  const mac = opts.mac ?? isMacPlatform();
  const swap = !!opts.swap;
  // The capture listener is the only action route. If a second callback ever
  // receives the exact same DOM event, it belongs to the same gesture; never
  // suppress a later event merely because its URL/position looks similar.
  if (ev && typeof ev === 'object') {
    if (seenEvents.has(ev)) return true;
    seenEvents.add(ev);
  }
  ev?.preventDefault?.();
  if (!opts.keepPropagation) ev?.stopPropagation?.();
  if (mod) {
    const { primary, alternate } = linkDestinations({ native, mac, swap });
    const target = ev.shiftKey ? (alternate || primary) : primary;
    if (opts.remoteHost && isLoopbackUrl(raw)) openRemoteMenu(raw, ev, target, opts);
    else run(target, raw, { ctx: opts.ctx, key: opts.key, hostID: opts.hostID, onArgo: opts.onArgo });
  } else {
    openMenu(raw, ev, { native, mac, swap, focusTerminal: opts.focusTerminal, ctx: opts.ctx, key: opts.key, remoteHost: opts.remoteHost, hostID: opts.hostID, onArgo: opts.onArgo });
  }
  return true;
}

// FT64-02: open a link a program asked for (`loomd ui url`) where ⌘/Ctrl+click
// on a terminal link would, when its context is in view; otherwise (plain
// Web, a background context, an unknown caller) show it with 打开, the click
// being the gesture a new tab needs and the user's consent to a context
// switch (BG121-01). `where` names the caller's context in that toast.
// Returns what was done.
// reuse is the caller's own browser tab loomd moves to the link when Argo opens
// it (an Agent with a page of its own gets the link there, not in one more
// tab): the page then opens nothing and answers `reused`. Returns {opened,
// reused}: what was done, and whether loomd was left to show it.
export function openRequestedLink(raw, { native, swap, ctx, key, hostID = activeHostID(), foreground, where, claim, reuse } = {}) {
  if (!isHttpUrl(raw)) throw new Error('只能打开 http(s) 链接');
  const targetHost = hostID || activeHostID();
  const act = requestedLinkAction({ native, swap, foreground });
  if (act !== 'offer') {
    // A claim goes only with an immediate open: an offered link opens later, if
    // at all, and loomd withdraws its claim when it hears "offer".
    const viaLoomd = act === 'argo' && !!reuse && !!claim && argoOpens(raw, targetHost);
    run({ kind: act }, raw, { ctx, key, hostID: targetHost, claim, reuse: viaLoomd });
    return { opened: act, reused: viaLoomd };
  }
  // Without a known context the Argo browser has no place to open it: the
  // system browser (or a new tab) does, never the context in view.
  const target = native && ctx ? linkDestinations({ native, swap }).primary : { kind: 'system' };
  const who = where ? `「${where}」里的程序要打开链接：` : '终端里的程序要打开链接：';
  toast(who + displayUrl(raw), '', { action: { label: '打开', run: () => run(target, raw, { ctx, key, hostID: targetHost }) } });
  return { opened: act, reused: false };
}

// Whether the Argo browser opens raw at all (the page's loopback plan): only
// then may loomd move the caller's page to it.
function argoOpens(raw, hostID = activeHostID()) {
  const targetHost = hostID || activeHostID();
  if (isLoopbackUrl(raw) && targetHost !== activeHostID()) return false;
  const plan = loopbackOpenPlan({ url: raw, want: 'argo', view: hostView(targetHost), hostID: targetHost, pageHostID: pageHostID(), inShell: inNativeShell() });
  return plan === 'open' || plan === 'argo';
}
