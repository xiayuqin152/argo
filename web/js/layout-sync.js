// 沿用另一台 Mac 的布局 (FT28-03): the page side. Every save of a workspace
// layout also goes (debounced, synced part only) to loomd under this Mac's
// device id; when a workspace is opened the first time in this page session,
// the other devices' copies are read and a newer one is offered once. Only
// the Mac shell has a device id (its own id for this remote,
// `window.loomNative.hostID`); a plain browser neither sends nor offers.
import { apiFor } from './api.js';
import { activeHostID, workspaceKey } from './host-client.js';
import { store } from './util.js';
import { createLayoutPublisher, offerKey, pickOffer, syncLayout } from './layout-sync-model.js';

export const OFFERED_PREFIX = 'loom.layout.offered.';

export function syncDevice() {
  const id = typeof window !== 'undefined' ? window.loomNative?.hostID : null;
  return typeof id === 'string' && /^[A-Za-z0-9-]{1,64}$/.test(id) ? id : null;
}

const publisher = createLayoutPublisher({
  put: (key, savedAt, layout) => {
    const [hostID, wsId] = key.split('\0');
    return apiFor(hostID).saveWorkspaceLayout(wsId, syncDevice(), { savedAt, layout });
  },
});

// state.js: a workspace layout was written locally.
export function layoutSaved(hostID, wsId, ui) {
  if (syncDevice()) publisher.saved(workspaceKey(hostID, wsId), syncLayout(ui));
}
export const flushLayoutSync = () => publisher.flush();
// An undone apply is not published; the next save is the new baseline.
export const rebaseLayoutSync = (hostID, wsId) => publisher.rebase(workspaceKey(hostID, wsId));

// The in-flight check is also tied to its opening: a switch away and back to
// the same host/workspace must let the new opening supersede the old reply.
const checked = new Map();

export async function checkLayoutOffer({ hostID, wsId, since, ui, live, isCurrent = () => hostID === activeHostID() }) {
  const device = syncDevice();
  if (!device || !hostID || !wsId || !isCurrent()) return null;
  const key = workspaceKey(hostID, wsId);
  const old = checked.get(key);
  if (old?.done || old?.isCurrent()) return null;
  const check = { isCurrent };
  checked.set(key, check);
  // The terminal list has already reconciled. A drag while this read waits
  // must remain a change, rather than becoming the response's baseline.
  const initial = syncLayout(ui());
  let devices = null;
  try { devices = (await apiFor(hostID).workspaceLayouts(wsId))?.devices; } catch { /* changes may still be sent */ }
  if (checked.get(key) !== check || !isCurrent()) {
    if (checked.get(key) === check) checked.delete(key);
    return null;
  }
  check.done = true;
  const current = syncLayout(ui());
  const own = Array.isArray(devices) && devices.find(d => d?.device === device);
  publisher.baseline(key, initial, Number.isSafeInteger(own?.savedAt) ? own.savedAt : since);
  const changed = publisher.saved(key, current);
  if (!Array.isArray(devices)) return null;
  if (!changed && !own) publisher.seed(key, current, since);
  const offeredKey = OFFERED_PREFIX + encodeURIComponent(hostID) + '.' + wsId;
  const offer = pickOffer({ devices, self: device, since, offered: store.get(offeredKey, ''), live: live(), ui: ui() });
  if (offer) store.set(offeredKey, offerKey(offer));
  return offer;
}
