// FT65-02: web tabs out of sight for 30 minutes release their page. The Mac
// shell owns the switch (off by default, preserving page state) and pushes it as
// window.loomNative.browserSleep {enabled}.
import { h } from './util.js';
import { post } from './bridge.js';

export function sleepState(native = window.loomNative) {
  const s = native?.browserSleep;
  return s && typeof s.enabled === 'boolean' ? { enabled: s.enabled } : null;
}

export const setSleep = (enabled) => post({ type: 'browserSleep', enabled: !!enabled });

export function onSleepState(fn) {
  window.addEventListener('loom:native', (e) => { if (e.detail?.type === 'browserSleep') fn(); });
}

// Settings › 浏览器 row; null without shell state (an older shell).
export function sleepSettingsRow(performanceMode = 'high') {
  const state = sleepState();
  if (!state) return null;
  const label = '长时间未显示的网页休眠';
  const idleText = performanceMode === 'eco' ? '30 分钟' : '3 小时';
  const flip = () => setSleep(!state.enabled);
  return h('div.set-row', h('div.lbl', label, h('small', `${idleText}没显示、Agent 没在用、没有下载/对话框/未提交的输入时释放网页进程；再次打开会重新加载`)),
    h('div.switch', { role: 'switch', tabindex: '0', 'aria-checked': state.enabled ? 'true' : 'false', 'aria-label': label,
      dataset: { key: 'browserSleep' }, onclick: flip,
      onkeydown: (e) => { if (e.key === ' ' || e.key === 'Enter') { e.preventDefault(); flip(); } } }, h('span.knob')));
}
