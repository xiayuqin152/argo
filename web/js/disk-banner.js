// FT47-02: one banner per mount while its disk refuses writes. It appears
// only after a refusal and is closed by the user; it offers read-only ways
// to find space (the worktrees that are safe and stale), never a delete.
import { h, icon, bus } from './util.js';
import { noteRefusal, bannerText } from './disk-banner-model.js';

const banners = new Map(); // key → {code, mount, summary, count}
const nodes = new Map();   // key → element

const host = () => document.getElementById('overlays') || document.body;

function render(key) {
  const b = banners.get(key);
  const { line, detail } = bannerText(b);
  const close = h('button.icon-btn', { type: 'button', title: '关闭', 'aria-label': '关闭磁盘提示', onclick: () => { banners.delete(key); nodes.get(key)?.remove(); nodes.delete(key); } }, icon('x'));
  const stale = b.code === 'disk_full' ? h('button.btn.sm', { type: 'button', onclick: () => { void import('./worktrees.js').then((m) => m.openWorktrees({ filter: 'stale' })); } }, '陈旧可删的工作树') : null;
  const node = h('div.disk-bar', { 'data-native-overlay': true, role: 'alert', dataset: { mount: b.mount, code: b.code } }, icon('warn', 'lead'),
    h('div.txt', h('div.nm', line), h('div.det', detail)), stale, close);
  const old = nodes.get(key);
  if (old) old.replaceWith(node); else host().append(node);
  nodes.set(key, node);
}

export function initDiskBanner() {
  bus.on('disk-refused', (body) => render(noteRefusal(banners, body)));
}
