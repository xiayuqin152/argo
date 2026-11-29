// Explicit Mac bootstrap/messages for browser fixtures. Mirrors the fields
// HostLayoutBootstrap installs before page scripts; no events or storage keys
// are intercepted, rewritten or silently assigned to the current host.
export const FIXTURE_HOST = '11111111-1111-4111-8111-111111111111';

function install({ hostID, caps, build, state, record }) {
  if (window !== window.top) return;
  window[record] = [];
  window.loomNative = {
    platform: 'mac', hostID, titlebarHeight: 0, titlebarLeftInset: 0,
    hostLayouts: {}, hostLayoutStatuses: {}, links: {}, pageState: null,
    hosts: [{ id: hostID, name: 'Fixture host', kind: 'local', state: 'online' }],
    ...state,
  };
  window.loom = window.loom || {};
  window.loom.shell = Object.freeze({ build, caps });
  window.webkit = { messageHandlers: { loom: {
    postMessage: (message) => window[record].push(JSON.parse(JSON.stringify(message))),
  } } };
}

// `state` is intentionally explicit, including absent/newer/error bootstrap
// states. Callers may override hostID/hosts there to exercise malformed input.
export function nativeShellScript({ hostID, caps = [], build = 1, state = {}, record = '__posts' }) {
  if (typeof hostID !== 'string' || !hostID) throw new TypeError('native fixture needs an explicit hostID');
  return `(${install.toString()})(${JSON.stringify({ hostID, caps, build, state, record })});`;
}

// Bind positive events at their source, like NativeBridge does. Wrong-host
// tests pass that wrong host explicitly; missing-field tests keep dispatching
// their raw message directly. Neither path patches window.dispatchEvent.
export function nativeMessage(hostID, detail) {
  if (typeof hostID !== 'string' || !hostID) throw new TypeError('native message needs an explicit hostID');
  return { ...detail, hostID };
}

export function nativeEventScript(hostID, detail) {
  return `window.dispatchEvent(new CustomEvent('loom:native', {detail:${JSON.stringify(nativeMessage(hostID, detail))}}));`;
}
