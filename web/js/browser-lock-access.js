// Mac 锁屏或熄屏（未进入系统休眠）时是否保留 Agent 浏览器授权。Mac 壳持有此开关
// （默认开启），经 window.loomNative.browserLockAccess {allowWhenLocked} 推送给页面。
import { h } from './util.js';
import { post } from './bridge.js';

export function lockAccessState(native = window.loomNative) {
  const s = native?.browserLockAccess;
  return s && typeof s.allowWhenLocked === 'boolean' ? { allowWhenLocked: s.allowWhenLocked } : null;
}

export const setLockAccess = (allowWhenLocked) => post({ type: 'browserLockAccess', allowWhenLocked: !!allowWhenLocked });

export function onLockAccessState(fn) {
  window.addEventListener('loom:native', (e) => { if (e.detail?.type === 'browserLockAccess') fn(); });
}

// Settings › 浏览器 row; null without shell state (plain web / older shell).
export function lockAccessSettingsRow() {
  const state = lockAccessState();
  if (!state) return null;
  const label = '锁屏或熄屏时仍允许 Agent 使用浏览器';
  const flip = () => setLockAccess(!state.allowWhenLocked);
  return h('div.set-row', { dataset: { keywords: 'lock screen display sleep 锁屏 熄屏 休眠 浏览器授权' } },
    h('div.lbl', label, h('small', state.allowWhenLocked
      ? 'Mac 锁屏、熄屏或切换会话但未系统休眠时，保留浏览器授权供 Agent 继续操作；进入系统休眠仍会暂停'
      : '关闭时锁屏、熄屏或切换用户会立即暂停 Agent 浏览器授权，亮屏解锁后自动恢复')),
    h('div.switch', { role: 'switch', tabindex: '0', 'aria-checked': state.allowWhenLocked ? 'true' : 'false', 'aria-label': label,
      dataset: { key: 'browserLockAccess' }, onclick: flip,
      onkeydown: (e) => { if (e.key === ' ' || e.key === 'Enter') { e.preventDefault(); flip(); } } }, h('span.knob')));
}
