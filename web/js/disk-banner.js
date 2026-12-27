// FT47-02: one banner per mount while its disk refuses writes. It appears
// only after a refusal and is closed by the user; it offers read-only ways
// to find space (the worktrees that are safe and stale), never a delete.
import { h, icon, bus } from './util.js';
import { activeHostID } from './host-client.js';
import { noteRefusal, bannerText } from './disk-banner-model.js';

const bannersByHost = new Map(); // hostID → Map(key → {code, mount, summary, count})
const nodesByHost = new Map();   // hostID → Map(key → element)

const host = () => document.getElementById('overlays') || document.body;
const mapFor = (outer, hostID) => {
  let m = outer.get(hostID);
  if (!m) outer.set(hostID, m = new Map());
  return m;
};

function render(hostID, key) {
  const banners = mapFor(bannersByHost, hostID);
  const nodes = mapFor(nodesByHost, hostID);
  const b = banners.get(key);
  if (!b) return;
  const { line, detail } = bannerText(b);
  const close = h('button.icon-btn', { type: 'button', title: '关闭', 'aria-label': '关闭磁盘提示', onclick: () => { banners.delete(key); nodes.get(key)?.remove(); nodes.delete(key); } }, icon('x'));
  const stale = b.code === 'disk_full' ? h('button.btn.sm', { type: 'button', onclick: () => {
    if (activeHostID() !== hostID) return;
    void import('./worktrees.js').then((m) => { if (activeHostID() === hostID) m.openWorktrees({ filter: 'stale' }); });
  } }, '陈旧可删的工作树') : null;
  const node = h('div.disk-bar', { 'data-native-overlay': true, role: 'alert', dataset: { mount: b.mount, code: b.code, host: hostID } }, icon('warn', 'lead'),
    h('div.txt', h('div.nm', line), h('div.det', detail)), stale, close);
  const old = nodes.get(key);
  nodes.set(key, node);
  if (activeHostID() === hostID) {
    if (old?.isConnected) old.replaceWith(node); else host().prepend(node);
  } else {
    old?.remove();
  }
}

function syncActiveHost() {
  const current = activeHostID();
  for (const [hostID, nodes] of nodesByHost) {
    if (hostID !== current) {
      for (const node of nodes.values()) node.remove();
    }
  }
  const activeNodes = nodesByHost.get(current);
  if (!activeNodes) return;
  const container = host();
  for (const node of [...activeNodes.values()].reverse()) {
    if (!node.isConnected) container.prepend(node);
  }
}

export function initDiskBanner() {
  bus.on('disk-refused', (body, hostID = activeHostID()) => {
    const owner = hostID || activeHostID();
    render(owner, noteRefusal(mapFor(bannersByHost, owner), body));
  });
  bus.on('host', syncActiveHost);
  bus.on('hosts-removed', (ids = []) => {
    for (const id of ids) {
      for (const node of nodesByHost.get(id)?.values() || []) node.remove();
      nodesByHost.delete(id);
      bannersByHost.delete(id);
    }
  });
}
