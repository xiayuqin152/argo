// FT16-03: what macOS allows for Argo's notifications, as the Mac shell
// reads it (at launch, whenever Argo becomes active, after the permission
// prompt). null until the shell says: an older shell never does, and the
// page then shows nothing new.
//   loom:native {type:'notifyAuth', state:'granted'|'denied'|'notDetermined'}
//   loom:native {type:'notifyDropped'}: the first needs-you notice macOS did
//     not let through; the shell sends it once until notifications are allowed.
import { post } from './bridge.js';

const STATES = new Set(['granted', 'denied', 'notDetermined']);
let state = null;
const listeners = new Set();
const dropped = new Set();

export const notifyAuth = () => state;
export const onNotifyAuth = (fn) => { listeners.add(fn); return () => listeners.delete(fn); };
export const onNotifyDropped = (fn) => { dropped.add(fn); return () => dropped.delete(fn); };
export const openNotificationSettings = () => post({ type: 'openNotificationSettings' });

// The switches can be on while macOS drops everything: only `denied` says so.
export const notifyBlocked = (s = state) => s === 'denied';

export function applyNotifyNative(d) {
  if (d?.type === 'notifyAuth' && STATES.has(d.state)) {
    if (d.state === state) return false;
    state = d.state;
    for (const fn of listeners) fn(state);
    return true;
  }
  if (d?.type === 'notifyDropped') { for (const fn of dropped) fn(); return true; }
  return false;
}

if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
  window.addEventListener('loom:native', (e) => applyNotifyNative(e.detail));
}
