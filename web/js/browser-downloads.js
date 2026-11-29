// Where the user's own browser downloads go (B-07). The Mac shell owns the
// switch and pushes it as window.loomNative.browserDownloads {askLocation};
// off means straight to ~/Downloads, like Safari and Chrome.
import { h } from './util.js';
import { post } from './bridge.js';

export function downloadState(native = window.loomNative) {
  const s = native?.browserDownloads;
  return s && typeof s.askLocation === 'boolean' ? { askLocation: s.askLocation } : null;
}

export const setAskLocation = (askLocation) => post({ type: 'browserDownloads', askLocation: !!askLocation });

export function onDownloadState(fn) {
  window.addEventListener('loom:native', (e) => { if (e.detail?.type === 'browserDownloads') fn(); });
}

// Settings › 浏览器 row; null without shell state. Shows what the shell reported.
export function downloadSettingsRow() {
  const state = downloadState();
  if (!state) return null;
  const label = '每次询问保存位置';
  const ask = () => setAskLocation(!state.askLocation);
  return h('div.set-row', h('div.lbl', label, h('small', state.askLocation ? '每次下载都弹出保存框' : '关闭时直接存到「下载」文件夹（重名自动加编号）')),
    h('div.switch', { role: 'switch', tabindex: '0', 'aria-checked': state.askLocation ? 'true' : 'false', 'aria-label': label,
      dataset: { key: 'browserDownloadAsk' }, onclick: ask,
      onkeydown: (e) => { if (e.key === ' ' || e.key === 'Enter') { e.preventDefault(); ask(); } } }, h('span.knob')));
}
