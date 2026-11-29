// Third-party cookies in the Mac shell's browser (U142). The shell owns the
// policy (saved per host, applied to that host's own browser data store) and
// pushes each host's state as window.loomNative.browserCookies[hostID],
// {allowThirdParty, status}; this module reads those states and asks the shell
// to change one host's policy. One window shows every host, so a request names
// the host whose store it is about. Outside the shell, or in a shell that does
// not push the state, there is nothing to show.
import { h } from './util.js';
import { post } from './bridge.js';

const STATUSES = new Set(['applied', 'unsupported', 'failed']);
const REFRESH = '切换后已打开的网页需要刷新才生效。';
const BLOCKED = '部分内部控制台会提示「第三方 Cookie 被阻止」，可以用系统浏览器打开。';

// The pushed state of one host's store, or null when there is none (no shell,
// old shell, malformed, a host the shell has no browser for).
export function cookieState(native = window.loomNative, hostID = native?.hostID) {
  const s = native?.browserCookies?.[hostID];
  if (!s || typeof s.allowThirdParty !== 'boolean' || !STATUSES.has(s.status)) return null;
  return { allowThirdParty: s.allowThirdParty, status: s.status };
}

// What the row shows. "On" means third-party cookies really are accepted: a
// choice the browser could not deliver shows off and disabled, with the reason.
export function cookieRow({ allowThirdParty, status }) {
  if (allowThirdParty) {
    if (status === 'applied') {
      return { on: true, disabled: false, hint: `网页可以读写第三方 Cookie，和 Chrome 一致；跨站嵌入、单点登录和部分内部控制台依赖它。${REFRESH}` };
    }
    const why = status === 'unsupported'
      ? '这个 macOS 版本的 WebKit 没有提供放开的开关'
      : '已经请求 WebKit 放开，但它没有生效';
    return { on: false, disabled: true, hint: `${why}，Argo 浏览器仍会像 Safari 一样阻止第三方 Cookie。${BLOCKED}` };
  }
  const unconfirmed = status === 'failed' ? '没能确认 WebKit 已按这个设置生效。' : '';
  return { on: false, disabled: false, hint: `像 Safari 一样阻止第三方 Cookie。${BLOCKED}${unconfirmed}${REFRESH}` };
}

export const setThirdPartyCookies = (allowThirdParty, hostID) => post({ type: 'browserCookies', hostID, allowThirdParty: !!allowThirdParty });

// The state changed (the shell answers every request, and pushes after a reload).
export function onCookieState(fn) {
  window.addEventListener('loom:native', (e) => { if (e.detail?.type === 'browserCookies') fn(); });
}

// What Settings › 浏览器 shows: one row per host the shell reported a state for,
// in the host order (none without shell state). With several hosts each row
// names its host, since every host's browser keeps its own policy.
export function cookieRowModels(views, native = window.loomNative) {
  const multi = views.length > 1;
  return views.flatMap((view) => {
    const state = cookieState(native, view.id);
    if (!state) return [];
    return [{ hostID: view.id, state, label: multi ? `允许第三方 Cookie · ${view.name}` : '允许第三方 Cookie', ...cookieRow(state) }];
  });
}

// A click only asks the shell, about that row's host; a row that cannot be
// delivered asks for nothing.
export const askCookies = (m) => { if (!m.disabled) setThirdPartyCookies(!m.state.allowThirdParty, m.hostID); };

// The rows as nodes. The switch shows what the shell reported, never a hopeful
// local value.
export function cookieSettingsRows(views, native = window.loomNative) {
  return cookieRowModels(views, native).map((m) => h('div.set-row', h('div.lbl', m.label, h('small', m.hint)),
    h('div.switch', { role: 'switch', tabindex: '0', 'aria-checked': m.on ? 'true' : 'false', 'aria-disabled': m.disabled ? 'true' : 'false', 'aria-label': m.label,
      dataset: { key: 'browserCookies', host: m.hostID }, onclick: () => askCookies(m),
      onkeydown: (e) => { if (e.key === ' ' || e.key === 'Enter') { e.preventDefault(); askCookies(m); } } }, h('span.knob'))));
}
