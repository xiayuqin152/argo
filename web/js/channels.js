import { h, icon, bus, morph } from './util.js';
import { apiFor, onLinkRecovery } from './api.js';
import { activeHostID } from './host-client.js';
import { toastError } from './ui.js';
import { register } from './commands.js';
import { inNativeShell, shellHas, SHELL_CAP, post } from './bridge.js';
import { deferRender } from './press.js';
import { channelRows, channelState, channelBytes, channelRefused, channelSummary } from './channel-model.js';
import { forwardDraftFor, forwardParams } from './channel-forward-model.js';

let item, itemLabel, timer;
let combinedIndicator = false;
let rows = [], listeners = [], localPorts = [], error = '', fetching = null;
let host = activeHostID();
const views = new Set();
const mountedViews = new WeakSet();
const closing = new Set();
const opening = new Set();
const portDrafts = new Map();
const actionKey = (host, name) => `${host}:${name}`;
let forwardDraft = null;

export function newForward(port) {
  beginForward({});
  if (port) { forwardDraft.port = String(port); render(); }
}
function beginForward(c, editing = false) {
  forwardDraft = { ...forwardDraftFor(c), editing, target: host, busy: false, error: '' };
  render();
  queueMicrotask(() => { for (const view of views) if (view.isConnected) { view.querySelector('.channel-forward input:not(:disabled)')?.focus(); break; } });
}
async function saveForward(e) {
  e.preventDefault();
  const draft = forwardDraft;
  if (!draft || draft.busy || draft.target !== host) return;
  try {
    const params = forwardParams(draft);
    draft.busy = true; draft.error = ''; render();
    const client = apiFor(draft.target);
    if (draft.editing) await client.updateChannel(draft.name, params);
    else await client.openChannel(params);
    if (forwardDraft === draft) forwardDraft = null;
    await refresh();
  } catch (e) { draft.error = e.message || '保存转发失败'; }
  finally { draft.busy = false; render(); }
}
function forwardForm(d) {
  const field = (label, name, attrs = {}) => h('label', { key: name }, h('span', label), h('input', {
    name, 'aria-label': label, value: d[name], disabled: d.busy || name === 'name' && d.editing, ...attrs,
    oninput: (e) => { d[name] = e.target.value; },
  }));
  return h('form.channel-forward', { key: `forward:${d.target}:${d.editing ? d.name : 'new'}`, onsubmit: saveForward },
    h('h3.channel-section', d.editing ? '编辑转发' : '新建转发'),
    h('label', h('span', '方向'), h('select', { name: 'kind', 'aria-label': '方向', disabled: d.busy,
      onchange: (e) => { d.kind = e.target.value; render(); } },
    h('option', { value: 'to-mac', selected: d.kind === 'to-mac' }, '远程端口 → Mac 本地'),
    h('option', { value: 'from-mac', selected: d.kind === 'from-mac' }, 'Mac 端口 → 远程'))),
    field('目标 host', 'host', { required: true, placeholder: '127.0.0.1', title: d.kind === 'from-mac' ? 'Mac 只允许回环地址' : '从远程访问的主机地址' }),
    field('目标端口', 'port', { type: 'number', min: '1', max: '65535', required: true }),
    d.kind === 'from-mac' ? h('label', h('span', '远程 TCP 监听'), h('input', {
      type: 'checkbox', name: 'tcpEnabled', 'aria-label': '启用远程 TCP 监听', checked: d.tcpEnabled, disabled: d.busy,
      onchange: (e) => { d.tcpEnabled = e.target.checked; render(); },
    })) : null,
    field(d.kind === 'to-mac' ? 'Mac 本地端口' : '远程监听端口', 'localPort', { type: 'number',
      min: d.original?.kind === 'to-mac' && !d.original.localPort && d.localPort === String(d.original.port) ? '1' : '1024', max: '65535',
      disabled: d.busy || d.kind === 'from-mac' && !d.tcpEnabled, placeholder: '自动分配' }),
    d.original?.kind === 'to-mac' && !d.original.localPort && d.original.port < 1024
      ? h('p.channel-hint', `可保持现有端口 ${d.original.port}；新监听端口应为 1024–65535。`) : null,
    field('名称', 'name', { placeholder: '留空按目标端口命名', maxLength: 32 }),
    field('标签（可选）', 'label'),
    h('p.channel-hint', d.kind === 'from-mac' ? 'Mac 目标仅限回环地址。开启后按 Mac 授权策略确认并记录审计。' : '仅监听 Mac 的 127.0.0.1。保存后断线或睡眠唤醒会自动恢复。'),
    d.editing ? h('p.channel-hint', '只改标签会保持连接；修改映射会重建此转发。') : null,
    d.error ? h('p.channel-error', { role: 'alert' }, d.error) : null,
    h('div.channel-actions', h('button.btn.sm', { type: 'button', disabled: d.busy, onclick: () => { forwardDraft = null; render(); } }, '取消'),
      h('button.btn.sm.primary', { type: 'submit', disabled: d.busy }, d.busy ? '等待 Mac 授权…' : '保存转发')));
}

function requestLocal() {
  if (inNativeShell() && shellHas(SHELL_CAP.localPorts)) post({ type: 'localPorts', hostID: host });
}
window.addEventListener('loom:native', ({ detail: m }) => {
  if (m?.type !== 'localPorts' || m.hostID?.toLowerCase() !== host.toLowerCase()) return;
  localPorts = Array.isArray(m.ports) ? m.ports : []; render(); bus.emit('channel-status');
});
async function closeChannel(name) {
  const target = host;
  const key = actionKey(target, name);
  if (closing.has(key)) return;
  closing.add(key); render();
  try { await apiFor(target).closeChannel(name); await refresh(); }
  catch (e) { toastError('关闭通道失败：', e); }
  finally { closing.delete(key); render(); }
}
async function openBridge(name) {
  const target = host, key = actionKey(target, name);
  if (opening.has(key)) return;
  const draft = (portDrafts.get(key) || '').trim();
  const tcp = draft ? Number(draft) : null;
  if (tcp !== null && (!/^\d+$/.test(draft) || !Number.isInteger(tcp) || tcp < 1024 || tcp > 65535)) {
    toastError('开启通道失败：', new Error('端口应为 1024–65535；留空由系统自动分配'));
    return;
  }
  opening.add(key); render();
  try { await apiFor(target).openDeviceBridge(name, tcp); await refresh(); }
  catch (e) { toastError('开启通道失败：', e); }
  finally { opening.delete(key); render(); }
}

function content(open = new Set()) {
  const children = [];
  children.push(forwardDraft ? forwardForm(forwardDraft) : h('button.btn.sm', { type: 'button', key: 'new-forward', onclick: () => newForward() }, '新建转发'));
  const summary = channelSummaryOf();
  if (error) children.push(h('p.channel-error', { role: 'alert', key: 'error' }, `查询失败：${error}`));
  else if (summary.faultText) children.push(h('p.channel-error', { role: 'alert', key: 'fault' }, summary.faultText));
  if (rows.length) children.push(h('h3.channel-section', { key: 'channel-title' }, 'Mac 通道'));
  for (const c of rows) {
    const key = actionKey(host, c.name), busy = opening.has(key), disabled = c.state === 'disabled' && c.bridge;
    const detailKey = `channel:${c.name}`;
    children.push(h('article.channel-row', { key: detailKey, dataset: { channel: c.name } },
      h('div.channel-heading',
        h('div.channel-title', h('strong', { title: c.name }, c.label || c.name),
          c.label ? h('code.channel-name', c.name) : null,
          h('span.channel-state-dot', { dataset: { state: c.state }, 'aria-hidden': 'true' }),
          h('span.channel-state', `${c.bridge ? '设备桥 · ' : ''}${channelState(c)}`)),
        h('div.channel-actions',
          c.kind === 'to-mac' || c.kind === 'from-mac' ? h('button.btn.sm', { type: 'button', disabled: closing.has(key), onclick: () => beginForward(c, true) }, '编辑') : null,
          disabled ? h('label.channel-port', { title: '远程 TCP 端口；留空由系统自动分配' }, h('input', {
            type: 'number', min: '1024', max: '65535', step: '1', placeholder: '自动分配',
            'aria-label': `${c.name} 远程 TCP 端口`, value: portDrafts.get(key) || '', disabled: busy,
            oninput: (e) => portDrafts.set(key, e.target.value),
          })) : null,
          disabled
            ? h('button.btn.sm', { type: 'button', disabled: busy, onclick: () => openBridge(c.name) }, busy ? '开启中…' : '开启通道')
            : h('button.btn.sm', { type: 'button', disabled: closing.has(key), onclick: () => closeChannel(c.name) }, closing.has(key) ? '关闭中…' : '关闭通道'))),
      h('details.channel-details', { dataset: { detail: detailKey }, open: open.has(detailKey) },
        h('summary.channel-transfer', `${c.conns || 0} 个连接 · 接收 ${channelBytes(c.bytesIn)} · 发送 ${channelBytes(c.bytesOut)}`),
        h('div.channel-detail-list',
          h('code.channel-target', `目标 ${c.target || `127.0.0.1:${c.port}`}`),
          c.socket ? h('code.channel-target', `远程 Unix 监听 ${c.socket}`) : null,
          c.tcp ? h('code.channel-target', `远程 TCP 监听 127.0.0.1:${c.tcp}`) : null,
          c.kind === 'to-mac' && c.port ? h('code.channel-target', `Mac TCP 监听 127.0.0.1:${c.localPort || c.port}`) : null)),
      c.error || c.lastError ? h('div.channel-error', { role: 'alert' }, c.error || c.lastError) : null,
      channelRefused(c) ? h('div.channel-error', channelRefused(c)) : null));
  }
  if (localPorts.length) children.push(h('h3.channel-section', { key: 'local-title' }, 'Mac 本地监听'));
  for (const p of localPorts) children.push(h('article.channel-row', { key: `local:${p.port}` },
    h('div.channel-heading',
      h('div.channel-title', h('strong', p.service), h('code.channel-address', `127.0.0.1:${p.port}`)),
      p.channel ? h('button.btn.sm', { type: 'button', onclick: () => closeChannel(p.channel) }, '关闭通道') :
        p.remotePort ? h('button.btn.sm', { type: 'button', onclick: () => post({ type: 'localPorts', hostID: host, closeForward: p.remotePort }) }, '关闭转发') :
          p.disconnect ? h('button.btn.sm', { type: 'button', title: '停止本 Mac 到该远程的连接；可从宿主列表重新连接', onclick: () => post({ type: 'localPorts', hostID: host, disconnect: true }) }, '断开该远程') :
            h('small', '本地运行时服务'))));
  if (listeners.length) children.push(h('h3.channel-section', { key: 'service-title' }, '服务监听'));
  for (const l of listeners) children.push(h('article.channel-row', { key: `service:${l.name}` },
    h('div.channel-heading',
      h('div.channel-title', h('strong', l.name), h('small', '随远程服务运行'), h('code.channel-address', l.address)))));
  children.push(h('details.channel-help', { key: 'help', dataset: { detail: 'help' }, open: open.has('help') },
    h('summary', '通道与端口说明'),
    h('div',
      h('p.channel-hint', 'Mac 目标使用设备服务的标准地址。转发端口默认由系统自动分配，也可指定；已占用会报错，请换一个端口或留空。'),
      h('p.channel-hint', '断线、睡眠唤醒后，已开启的通道会自动恢复。手动关闭后保持关闭，可在这里重新开启。网关与 API 属于服务连接，关闭本 Mac 的连接用「断开该远程」。'))));
  return children;
}
// The one summary drives the merged status-bar entry and every channel view.
// A channel whose state is a fault must show even when the count is unchanged.
function channelSummaryOf() {
  return channelSummary({ rows, error, local: localPorts.length, native: inNativeShell() });
}
function morphView(view) {
  // Refreshing must not collapse details the user opened in this particular
  // view (the settings page and the status-bar popover can coexist).
  const open = new Set([...view.querySelectorAll('details[data-detail]')].filter((d) => d.open).map((d) => d.dataset.detail));
  morph(view, content(open));
}
function render() {
  // The channel panel now lives inside the bottom-anchored ports popover. A
  // repaint during a pointer press (live channel stats arrive every 2 s) can
  // change its height and shift the popover — and the pressed port button —
  // under the pointer. Queue the paint until the click lands, like the other
  // live surfaces. The queued render replays before click-handler focus
  // microtasks, so forward forms still mount and focus on the click that opens
  // them.
  if (deferRender(render)) return;
  if (item) {
    const summary = channelSummaryOf();
    // A Mac page always has a way to inspect its ports, even without a
    // device bridge. Local API/tunnel listeners are useful on their own.
    item.hidden = !summary.visible;
    itemLabel.textContent = summary.fault ? '通道异常' : summary.count ? `通道 ${summary.count}` : 'Mac 端口';
    const counts = `Mac 本地监听 ${summary.local} 个 · 已开启通道 ${summary.count} 个 · 点击查看端口与通道`;
    item.title = error || (summary.faultText ? `${summary.faultText} · ${counts}` : counts);
    item.classList.toggle('channel-fault', summary.fault);
  }
  for (const view of views) {
    // The bottom popover may defer mounting during a pointer press. Prepare
    // its content while detached; remove only views that were mounted before.
    if (!view.isConnected && mountedViews.has(view)) { views.delete(view); continue; }
    if (view.isConnected) mountedViews.add(view);
    morphView(view);
  }
}
async function refresh() {
  // Boot can restore a remote workspace before the first host event. Bind
  // the read here too, instead of keeping the page host captured at import.
  const current = activeHostID();
  if (host !== current) { host = current; rows = []; listeners = []; localPorts = []; error = ''; forwardDraft = null; render(); }
  if (fetching?.host === host) return;
  const target = host;
  const read = { host: target };
  fetching = read;
  try {
    const data = await apiFor(target).channels();
    if (fetching !== read || target !== host) return;
    rows = channelRows(data); listeners = Array.isArray(data.listeners) ? data.listeners : []; error = '';
  } catch (e) { if (fetching === read && target === host) error = e.status === 0 ? '' : e.message || '通道状态读取失败'; }
  finally {
    if (fetching !== read) return;
    fetching = null; render(); bus.emit('channel-status'); requestLocal(); clearTimeout(timer);
    if (target !== host) void refresh();
    else if (document.visibilityState !== 'hidden' && (combinedIndicator || item?.isConnected || [...views].some((view) => view.isConnected))) {
      timer = setTimeout(refresh, [...views].some((view) => view.offsetParent !== null) ? 2000 : 15000);
    }
  }
}
export function channelsItem() {
  if (!item) {
    itemLabel = h('span');
    item = h('button.sb-item.channels', { type: 'button', dataset: { key: 'channels' }, onclick: showChannels, 'aria-haspopup': 'dialog', 'aria-label': 'Mac 端口与通道' }, icon('arrowsRightLeft'), itemLabel);
    void refresh();
  } else if (host !== activeHostID()) void refresh();
  render(); return item;
}
// The status bar mounts one combined port indicator. Keep its summary, the
// popover and the settings renderer on the same current state.
export function channelStatus() {
  combinedIndicator = true;
  if (!item) channelsItem();
  else if (host !== activeHostID()) void refresh();
  return channelSummaryOf();
}
export function channelPanel() {
  for (const view of views) if (!view.isConnected) views.delete(view);
  const view = h('div.channel-status');
  views.add(view);
  morphView(view);
  queueMicrotask(() => { void refresh(); });
  return view;
}
export function channelSettings() {
  return channelPanel();
}
export function refreshChannels() {
  return refresh();
}
function showChannels() {
  bus.emit('open-channels');
}
register('macChannels', { title: 'Mac 通道与监听端口', run: showChannels });
bus.on('host', () => { void refresh(); });
onLinkRecovery(() => { if (item) void refresh(); });
document.addEventListener('visibilitychange', () => { clearTimeout(timer); if (document.visibilityState !== 'hidden' && item) void refresh(); });
