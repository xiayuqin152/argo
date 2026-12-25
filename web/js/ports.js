// Listening ports of the current workspace's terminals (docs/api.md v1.27).
// One compact status-bar item; the port list and Mac channel details share a
// small popover above the status bar. No sidebar or permanent panel.
import { h, icon, bus, morph, patchChildren, inert } from './util.js';
import { app, focusRef, stillFocused } from './state.js';
import { apiFor, onLinkRecovery, api } from './api.js';
import { activeHostID, pageHostID, sameHostID } from './host-client.js';
import { hostView } from './hosts.js';
import { toast, modal, registerDialog, menuOpen } from './ui.js';
import { writeClipboard } from './clipboard.js';
import { createImeGuard, bindImeGuard, isImeOwned } from './ime.js';
import { openExternal, inNativeShell, post as nativePost } from './bridge.js';
import { register } from './commands.js';
import { channelStatus, channelPanel, refreshChannels, newForward } from './channels.js';
import { normalizePorts, portLabel, portSignature, portUrl, refreshDelay, indicatorHidden, createPortNotices, portNoticeText, normalizeEphemeral, normalizeUnowned, unownedText, portItemModel } from './ports-model.js';
import { EGRESS_BLOCKED_MESSAGE, forwardTarget, portOpenModel, refusalNotice } from './host-egress-model.js';
import { deferRender } from './press.js';
import { paneOf, visiblePane } from './terminals.js';

let ports = [];
let unowned = { rows: [], total: 0 };
let unownedOpen = false;
let lastError = null;
let item = null;
let pop = null;
let popDialog = null;
let popIme = null;
let unbindPopIme = null;
let channelBody = null;
let timer = 0;
let refreshing = null; // the read owning the current host/workspace
let lastSignature = '';

const visible = () => document.visibilityState !== 'hidden';

// FT57-02: a port that newly shows up gets one toast (rules in
// createPortNotices: two scans in a row, no ephemeral :0 ports, one per
// terminal per minute). The user looking at its terminal (focused window,
// terminal on screen) already sees the server start, so that one is skipped.
const notices = createPortNotices({
  looking: (terminal) => document.visibilityState === 'visible' && document.hasFocus() && visiblePane('terminal:' + terminal),
});

function whoOf(p) {
  const pane = paneOf(p.terminal);
  if (pane?.agent) return `「${pane.label()}」`;
  const name = pane?.label() || p.title;
  return name ? `终端「${name}」` : '';
}

function announce(hostID, ws, list, eph) {
  for (const p of notices(ws, list, eph, hostID)) {
    toast(portNoticeText(p, whoOf(p)), '', { action: [
      { label: 'Argo 打开', run: () => act(p, 'argo', hostID) },
      { label: '系统浏览器', run: () => act(p, 'system', hostID) },
    ] });
  }
}

function makeItem() {
  const el = h('button.sb-item.ports.channels', {
    type: 'button', dataset: { key: 'ports' }, hidden: true, 'aria-label': '端口与通道', 'aria-haspopup': 'dialog', 'aria-expanded': 'false',
    onclick: (e) => { e.stopPropagation(); toggle(); },
  });
  el.hidden = true;
  return el;
}

export function portsItem() {
  if (!item) item = makeItem();
  renderItem();
  return item;
}

// The button keeps only an icon and compact counts (e.g. ⇄ 1 · 2); the full
// wording lives in its hover tooltip and aria-label, so a narrow status bar
// never pays for the words 「端口」「通道」.
function renderItem() {
  if (!item) return;
  const channels = channelStatus();
  renderItemWith(channels, portItemModel({ ports, lastError, channels }));
}

function renderItemWith(channels, model) {
  if (!item) return;
  const hidden = !app.wsId && indicatorHidden(ports, lastError) && !channels.visible;
  let itemSig = `${hidden ? '1' : '0'}|${model.fault ? '1' : '0'}|${model.segments.length}|`;
  for (let i = 0; i < model.segments.length; i++) {
    const seg = model.segments[i];
    itemSig += `${seg.kind}:${seg.value}:${seg.fault ? '1' : '0'},`;
  }
  itemSig += `|${model.text}`;
  if (item._itemSig === itemSig) return;
  item._itemSig = itemSig;
  item.hidden = hidden;
  const kids = [icon('arrowsRightLeft')];
  for (const seg of model.segments) {
    kids.push(h('span.sb-count' + (seg.fault ? '.fault' : '') + (seg.kind === 'channels' ? '.channels' : ''), String(seg.value)));
  }
  patchChildren(item, inert(kids));
  item.classList.toggle('channel-fault', model.fault);
  item.title = model.text;
  item.setAttribute('aria-label', model.text.replace(/\n/g, '，'));
}

function signature() {
  return signatureWith(portItemModel({ ports, lastError, channels: channelStatus() }));
}

function signatureWith(model) {
  return portSignature(ports, lastError, unowned) + '|' + model.signature;
}

function hostSignature() {
  const view = hostView(activeHostID());
  return `${activeHostID()}|${inNativeShell() ? 1 : 0}|${view?.browserViaDevMachine === true ? 1 : view?.browserViaDevMachine === false ? 0 : '?'}`;
}
function openModel(hostID = activeHostID()) {
  return portOpenModel({ view: hostView(hostID), hostID, pageHostID: pageHostID(), inShell: inNativeShell() });
}

// Rows are keyed and updated in place (morph), so a refresh keeps the
// keyboard on its button (A-03) and a press on it until the click.
// One popover, both groups at once: workspace ports on top and the Mac's
// channels below; no second click to expand the device channels.
function renderPop(itemModel, channels) {
  if (!pop) return;
  // The popover is bottom-anchored and now carries both groups (ports and the
  // channel panel). A repaint landing between pointerdown and pointerup could
  // change its height and move the pressed button under the pointer — nested
  // frozen morphs cannot hold every shared subtree, so queue the whole paint
  // until the click lands, like the other live surfaces.
  if (deferRender(renderPop)) return;
  const ch = channels || channelStatus();
  const im = itemModel || portItemModel({ ports, lastError, channels: ch });
  const sig = signatureWith(im) + '|' + hostSignature();
  if (sig === lastSignature) return;
  lastSignature = sig;
  const had = pop.contains(document.activeElement) && document.activeElement !== pop;
  const live = pop.querySelector('.ports-group details.ports-unowned');
  if (live) unownedOpen = live.open;
  const kids = [];
  kids.push(h('div.ports-head', { key: 'head' }, h('span', '监听端口与设备通道')));

  // Group 1: the focused workspace's listening ports.
  const portGroup = [h('div.ports-group-head', { key: 'ports-head' }, h('span', '工作区监听端口'), h('span', ports.length ? `${ports.length} 个` : ''))];
  if (lastError) portGroup.push(h('div.ports-err', { key: 'err', role: 'alert' }, `扫描失败：${lastError}`));
  if (!ports.length && !lastError) portGroup.push(h('div.ports-empty', { key: 'empty' }, '当前工作区的终端没有监听端口'));
  const hostID = activeHostID();
  const model = openModel(hostID);
  for (const p of ports) {
    const meta = [p.process, p.title].filter(Boolean).join(' · ');
    const acts = [
      h('button', { type: 'button', title: '保存为持久转发', onclick: () => { newForward(p.port); } }, '转发到 Mac'),
      model.argo === 'hidden' ? null : h('button', {
        type: 'button',
        title: model.argo === 'blocked-egress' ? '远程浏览器未出网：用系统浏览器打开' : '在 Argo 浏览器打开',
        onclick: () => { act(p, 'argo', hostID); },
      }, 'Argo'),
      h('button', { type: 'button', title: '在系统浏览器打开', onclick: () => { act(p, 'system', hostID); } }, '系统'),
      model.copy ? h('button', { type: 'button', title: '复制地址', onclick: () => { act(p, 'copy', hostID); } }, '复制') : null,
    ];
    portGroup.push(h('div.ports-row', { key: `port:${p.address}:${p.port}:${p.terminal}`, dataset: { key: `${p.address}:${p.port}` }, title: `${p.address}:${p.port}  PID ${p.pid}${p.worktree ? `  工作树 ${p.worktree}（${p.portRange}）` : ''}`, 'aria-label': portLabel(p) },
      h('div.ports-main',
        h('code.ports-addr', `:${p.port}`),
        p.worktreeName ? h('span.ports-wt', { title: `该端口在 ${p.worktree} 的分配段 ${p.portRange} 内` }, '工作树 ', p.worktreeName) : null,
        h('span.ports-meta', meta || '未知进程')),
      h('div.ports-acts', ...acts.filter(Boolean))));
  }
  // FT57-03: backgrounded processes this host cannot attribute, listed and
  // never acted on. Folded by default; the fold (read off the live node
  // above) survives repaints and reopening.
  if (unowned.total && !lastError) {
    const more = unowned.total - unowned.rows.length;
    portGroup.push(h('details.ports-unowned', { key: 'unowned', open: unownedOpen },
      h('summary', unownedText(unowned.total)),
      h('div.ports-unowned-list', unowned.rows.map((u) => h('span', h('code.ports-addr', `:${u.port}`), u.process ? ' ' + u.process : '')),
        more > 0 ? h('span', `…另 ${more} 个`) : null)));
  }
  kids.push(h('section.ports-group', { key: 'ports-group' }, portGroup));

  // Group 2: the Mac side — device channels, local listeners and forwards.
  // The same channel summary as the status-bar entry names a fault here too.
  channelBody ||= channelPanel();
  kids.push(h('section.channels-group', { key: 'channels-group' },
    h('div.ports-group-head',
      h('span', 'Mac 端口与设备通道'),
      h('button.ports-refresh', { type: 'button', onclick: () => { void refreshChannels(); } }, '刷新')),
    ch.faultText || ch.error ? h('div.ports-err', { role: 'alert' }, ch.faultText || `通道查询失败：${ch.error}`) : null,
    channelBody));
  pop.setAttribute('aria-label', '监听端口与设备通道');
  morph(pop, kids, { freeze: 'all' }); // the popover grows upwards from the status bar
  // The focused row went away with the data: stay inside the popover.
  if (had && !pop.contains(document.activeElement)) focusFirst();
  position();
}

function syncViews() {
  if (!item && !pop) return;
  const channels = channelStatus();
  const model = portItemModel({ ports, lastError, channels });
  if (item) renderItemWith(channels, model);
  if (pop) renderPop(model, channels);
}

function position() {
  if (!pop || !item) return;
  const r = item.getBoundingClientRect();
  const width = pop.offsetWidth || 360;
  const left = r.width ? Math.max(6, Math.min(r.left, innerWidth - width - 6)) : 8;
  pop.style.left = `${left}px`;
}

function act(p, kind, hostID = activeHostID()) {
  const url = portUrl(p.port);
  if (!url) return;
  const targetHost = hostID || activeHostID();
  const model = openModel(targetHost);
  if (kind === 'copy') {
    if (!model.copy) { toast('复制的是本地地址，对远程上的端口没有意义', 'warn'); return; }
    const clip = typeof writeClipboard === 'function' ? writeClipboard(url) : (navigator.clipboard?.writeText ? navigator.clipboard.writeText(url) : Promise.reject(new Error('no clipboard')));
    clip.then(() => toast(`已复制 ${url}`), () => toast('复制失败', 'err'));
    return;
  }
  if (kind === 'argo') {
    if (model.argo !== 'allow') {
      if (model.argo === 'blocked-egress') offerSystemBrowser(p, targetHost);
      return;
    }
    if (sameHostID(targetHost, activeHostID()) && !app.ui.ctx) { toast('先选择一个上下文，再在 Argo 浏览器打开', 'warn'); return; }
    // Pass hostID so browser.js enforces U159 loopback isolation if focus moved.
    bus.emit('open-url', { url, force: 'argo', hostID: targetHost });
    closePop();
    return;
  }
  // System browser. The Mac shell decides between the local host and an
  // on-demand tunnel forward; a plain Web page can reach localhost directly,
  // and only for the page's own host.
  if (model.system === 'blocked') { toast('这台远程的端口需要 Mac 客户端经隧道打开', 'warn'); return; }
  closePop();
  if (model.system === 'shell') nativePost({ type: 'openPort', port: p.port, hostID: targetHost });
  else openExternal(url);
}

// The dev machine's browser does not egress through the dev machine: opening
// its localhost in the Argo browser would reach this Mac's port. Say why, and
// offer the path that still works (the shell tunnels the system browser).
function offerSystemBrowser(p, hostID = activeHostID()) {
  offerSystemBrowserPort(p.port, hostID);
}

// Shared with the terminal-link routes (browser.js/link-actions.js), which
// reach the same boundary with a URL instead of a port row. `path` keeps the
// link's path/query and `secure` its https scheme (X3); the shell validates the
// path again before it builds the forwarded URL.
function offerSystemBrowserTarget(target, hostID = activeHostID()) {
  if (!target || !Number.isInteger(target.port) || target.port < 1 || target.port > 65535) return;
  const fields = { type: 'openPort', port: target.port, hostID };
  if (target.path) fields.path = target.path;
  if (target.secure) fields.secure = true;
  modal({
    title: 'Argo 浏览器打不开这个端口',
    center: true,
    body: h('div', h('p', EGRESS_BLOCKED_MESSAGE), h('p.hint', '系统浏览器会经 Argo 的隧道转发到远程。')),
    buttons: [{ label: '取消', value: false }, { label: '用系统浏览器打开', value: true, primary: true }],
  }).then((yes) => { if (yes) nativePost(fields); });
}

export function offerSystemBrowserPort(port, hostID = activeHostID()) {
  offerSystemBrowserTarget({ port }, hostID);
}

export function offerSystemBrowserUrl(raw, hostID = activeHostID()) {
  offerSystemBrowserTarget(forwardTarget(raw), hostID);
}

function focusables() {
  if (!pop) return [];
  return [...pop.querySelectorAll('button:not(:disabled), input:not(:disabled), select:not(:disabled), summary, [tabindex]:not([tabindex="-1"])')]
    .filter((el) => el.getClientRects().length > 0);
}
function focusFirst() {
  (focusables()[0] || pop)?.focus({ preventScroll: true });
}
function openPop() {
  if (pop) { focusFirst(); return; }
  channelBody = null;
  lastSignature = '';
  pop = h('div.ports-pop', { 'data-native-overlay': true, role: 'dialog', 'aria-label': '监听端口与设备通道', tabindex: '-1' });
  (document.getElementById('overlays') || document.body).append(pop);
  popIme = createImeGuard();
  unbindPopIme = bindImeGuard(pop, popIme);
  popDialog = registerDialog({
    close: () => closePop(false),
    onShortcut: (id) => { if (id === 'closeTab' || id === 'openPorts') closePop(true); },
  });
  item?.setAttribute('aria-expanded', 'true');
  renderPop();
  document.addEventListener('mousedown', onOutside, true);
  document.addEventListener('keydown', onKey, true);
  // A-03: however it was opened (status bar click/Enter, palette), the
  // keyboard goes into the popover.
  focusFirst();
  void refresh({ manual: true });
  schedule();
}

function closePop(restoreFocus = true) {
  if (!pop) return;
  // A keyboard user inside the popover goes back to the status-bar item
  // instead of falling to <body> when the popover is removed.
  const back = pop.contains(document.activeElement);
  const d = popDialog;
  popDialog = null;
  d?.remove();
  unbindPopIme?.();
  unbindPopIme = null;
  popIme = null;
  pop.remove();
  pop = null;
  channelBody = null;
  item?.setAttribute('aria-expanded', 'false');
  document.removeEventListener('mousedown', onOutside, true);
  document.removeEventListener('keydown', onKey, true);
  if (restoreFocus && back && item?.isConnected && !item.hidden) item.focus({ preventScroll: true });
  schedule();
}

function toggle() {
  if (pop) closePop();
  else openPop();
}

function onOutside(e) {
  if (!pop || (popDialog && !popDialog.isTop()) || menuOpen()) return;
  if (pop.contains(e.target) || item?.contains(e.target)) return;
  closePop(false);
}

function onKey(e) {
  if (!pop || (popDialog && !popDialog.isTop()) || menuOpen() || popIme?.ownsKeyDown(e) || isImeOwned(e)) return;
  if (e.key === 'Escape' && !e.defaultPrevented) {
    e.preventDefault();
    e.stopPropagation();
    closePop(true);
    item?.focus();
    return;
  }
  // Tab stays inside the open popover (it lives in #overlays, after the page).
  if (e.key === 'Tab' && pop?.contains(document.activeElement)) {
    const controls = focusables();
    if (!controls.length) { e.preventDefault(); return; }
    const i = controls.indexOf(document.activeElement);
    const next = i < 0 ? (e.shiftKey ? controls.length - 1 : 0) : (i + (e.shiftKey ? -1 : 1) + controls.length) % controls.length;
    e.preventDefault();
    controls[next].focus();
  }
}

function schedule() {
  clearTimeout(timer);
  timer = 0;
  const delay = refreshDelay(!!pop, document.visibilityState);
  if (!delay || !app.wsId) return;
  // The popover refreshes while it is open; the closed status-bar count is
  // low-frequency. A hidden page stops asking entirely.
  timer = setTimeout(() => { void refresh(); }, delay);
}

async function refresh({ manual = false } = {}) {
  const focus = focusRef(), ws = focus.wsID;
  if (!manual && !visible()) {
    if (refreshing && (refreshing.focus.hostID !== focus.hostID || refreshing.focus.wsID !== ws)) {
      refreshing.controller.abort();
      refreshing = null;
    }
    clearTimeout(timer);
    timer = 0;
    return;
  }
  if (refreshing?.focus.hostID === focus.hostID && refreshing.focus.wsID === ws) {
    refreshing.pending = true;
    return;
  }
  // A different scope starts immediately. Only this feature's read carries
  // the signal, so leaving it never cancels another consumer's shared GET.
  refreshing?.controller.abort();
  refreshing = null;
  clearTimeout(timer);
  timer = 0;
  if (!ws) {
    ports = [];
    unowned = { rows: [], total: 0 };
    lastError = null;
    syncViews();
    schedule();
    return;
  }
  const read = { focus, controller: new AbortController(), pending: false };
  refreshing = read;
  try {
    const t0 = app.terminalsLoadingPromise;
    if (t0 && typeof t0.then === 'function') {
      const timeout = typeof setTimeout === 'function'
        ? new Promise((resolve) => setTimeout(resolve, 150)) : Promise.resolve();
      const aborted = new Promise((resolve) => {
        if (read.controller.signal.aborted) resolve();
        else read.controller.signal.addEventListener?.('abort', resolve, { once: true });
      });
      await Promise.race([t0.catch(() => {}), timeout, aborted]);
      if (refreshing !== read || read.controller.signal.aborted) return;
    }
    const r = await apiFor(focus.hostID).workspacePorts(ws, !!pop, { signal: read.controller.signal });
    if (refreshing !== read || !stillFocused(focus)) return;
    ports = normalizePorts(r);
    unowned = normalizeUnowned(r);
    lastError = null;
    announce(focus.hostID, ws, ports, normalizeEphemeral(r));
  } catch (e) {
    if (refreshing !== read || !stillFocused(focus)) return;
    lastError = e?.message || '端口扫描失败';
    if (manual) toast(lastError, 'err');
  } finally {
    if (refreshing !== read) return;
    refreshing = null;
    syncViews();
    if (read.pending) void refresh(); else schedule();
  }
}

export function initPorts() {
  portsItem();
  bus.on('open-channels', () => openPop());
  bus.on('channel-status', syncViews);
  // A dev machine loopback navigation the shell refused (N2). Non-modal, and
  // the same host+URL within 3 s merges into one notice with a count.
  const refusals = new Map();
  function showLoopbackRefusal(detail) {
    const key = `${detail?.hostID || ''}\u0000${detail?.url || ''}`;
    const message = typeof detail?.message === 'string' && detail.message
      ? detail.message : '这台远程的浏览器没有经远程出网，不能打开远程上的环回地址';
    const now = Date.now();
    const previous = refusals.get(key);
    const next = refusalNotice(previous && previous.el.isConnected ? previous : null, { key, message, now });
    if (next.action === 'merge' && previous) {
      previous.count = next.count; previous.at = next.at;
      previous.el.textContent = next.text;
      return;
    }
    let box = document.querySelector('.toasts');
    // native-overlay-exempt: live region container; each visible toast registers its own rectangle.
    if (!box) { box = h('div.toasts', { role: 'status', 'aria-live': 'polite' }); document.body.append(box); }
    const el = h('div.toast.err', { 'data-native-overlay': true }, next.text);
    box.append(el);
    const entry = { key, el, text: message, count: next.count, at: next.at };
    refusals.set(key, entry);
    setTimeout(() => { el.remove(); if (refusals.get(key) === entry) refusals.delete(key); }, 6000);
  }
  let soon = 0;
  const clearSoon = () => { clearTimeout(soon); soon = 0; };
  bus.on('host', () => closePop(false));
  bus.on('workspace', () => {
    clearSoon();
    ports = [];
    unowned = { rows: [], total: 0 };
    lastError = null;
    lastSignature = '';
    syncViews();
    void refresh();
  });
  bus.on('terminals-changed', () => {
    if (!visible()) return;
    clearTimeout(soon);
    soon = setTimeout(() => { soon = 0; void refresh(); }, 800);
  });
  // D-reconnect: ports may have opened/closed while the page was offline.
  // A live loomd is a new authoritative read even when the window never lost
  // visibility (a dropped network does not fire visibilitychange). Only a
  // real outage qualifies; the sockets a workspace switch starts also go
  // through connecting → ok and must not add a second read of the same data.
  onLinkRecovery(() => { if (visible()) void refresh(); });
  document.addEventListener('visibilitychange', () => {
    if (!visible()) {
      clearTimeout(timer);
      timer = 0;
      clearSoon();
      return;
    }
    void refresh();
  });
  window.addEventListener('pagehide', () => { clearTimeout(timer); timer = 0; clearSoon(); });
  window.addEventListener('pageshow', (e) => { if (e.persisted) void refresh(); });
  window.addEventListener('loom:native', (e) => {
    if (e.detail?.type === 'portsError') toast(e.detail.message || '系统浏览器打开端口失败', 'err');
    else if (e.detail?.type === 'loopbackRefusal') showLoopbackRefusal(e.detail);
  });
  window.addEventListener('resize', position);
  if (app.wsId) void refresh();
  else schedule();
}

// 「打开端口…」: command palette entry and the same popover surface.
register('openPorts', {
  title: '打开端口…', icon: 'link', category: '端口', enabled: () => !!app.wsId,
  run: () => {
    if (pop) focusFirst();
    else openPop();
    return true;
  },
});
