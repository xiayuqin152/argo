// Boots the real page state modules (util.js store, page-state.js,
// state.js, native-layout.js) once, in this process, against a fake
// localStorage and an optional Mac shell, then runs the scenario's actions.
// Module state (read-only keys, page-state session) is per page, so every
// scenario runs in its own process: state-upgrade.test.mjs spawns this.
//
// stdin: {localStorage, shell: null | {hostID, caps, pageState, hostLayout, hostLayoutStatus}, actions}
// stdout: one JSON result line.
import { readFileSync } from 'node:fs';

const input = JSON.parse(readFileSync(0, 'utf8'));
const data = new Map(Object.entries(input.localStorage || {}));
const failSet = new Set(input.failSet || []);
const localStorage = {
  get length() { return data.size; },
  key: (i) => [...data.keys()][i] ?? null,
  getItem: (k) => (data.has(k) ? data.get(k) : null),
  setItem: (k, v) => { if (failSet.has(k)) throw new Error('QuotaExceededError'); data.set(k, String(v)); },
  removeItem: (k) => { data.delete(k); },
};
const posts = [];
globalThis.localStorage = localStorage;
globalThis.document = { addEventListener() {}, hidden: false };
const win = { localStorage, addEventListener() {}, loomNative: input.pageHost ? { hostID: input.pageHost } : {} };
if (input.shell) {
  win.webkit = { messageHandlers: { loom: { postMessage: (m) => { if (input.shell.failLayoutSave && m.type === "layoutSave") throw new Error("bridge unavailable"); posts.push(JSON.parse(JSON.stringify(m))); } } } };
  win.loomNative = { platform: 'mac', hostID: input.shell.hostID, hostLayout: input.shell.hostLayout ?? null,
    ...(input.shell.hostLayoutStatus ? { hostLayoutStatus: input.shell.hostLayoutStatus } : {}),
    ...(input.shell.hostLayoutStatuses ? { hostLayoutStatuses: input.shell.hostLayoutStatuses } : {}),
    ...(Object.hasOwn(input.shell, 'hostLayouts') ? { hostLayouts: input.shell.hostLayouts } : {}),
    ...(input.shell.pageState !== undefined ? { pageState: input.shell.pageState } : {}) };
  win.loom = { shell: { build: 1, caps: input.shell.caps || [] } };
}
globalThis.window = win;

const { store, bus } = await import('../../../js/util.js');
const events = [];
bus.on('store-unreadable', (e) => events.push({ type: 'store-unreadable', ...e }));
bus.on('settings-save-error', (e) => events.push({ type: 'settings-save-error', ...e }));
bus.on('layout-save-error', (e) => events.push({ type: 'layout-save-error', message: e.message }));
const host = await import('../../../js/host-client.js');
if (input.shell?.hosts) host.setHostDirectory(input.shell.hosts);
const state = await import('../../../js/state.js');
const pageState = await import('../../../js/page-state.js');
const nativeLayout = await import('../../../js/native-layout.js');
const { OTHER_PER_HOST, OTHER_PER_WORKSPACE, storageSlot } = await import('../../../js/host-storage.js');
// Actions model callers using the current host's persisted state. Fixtures
// retain A2 keys so production migration is exercised before reads.
function actionKey(key) {
  if (OTHER_PER_HOST.includes(key)) return storageSlot(key, host.activeHostID());
  for (const prefix of OTHER_PER_WORKSPACE) {
    if (key.startsWith(prefix + '.') && /^[A-Za-z0-9_-]+$/.test(key.slice(prefix.length + 1))) return storageSlot(prefix, host.activeHostID(), key.slice(prefix.length + 1));
  }
  return key;
}


const results = [];
for (const a of input.actions || []) {
  switch (a.do) {
    case 'settings': results.push({ ...state.app.settings }); break;
    case 'saveSettings': Object.assign(state.app.settings, a.patch || {}); state.saveSettings(); results.push(true); break;
    case 'loadUi': results.push(state.loadUi(a.ws, a.host)); break;
    case 'beforeOpen': results.push(state.layoutSavedBeforeOpen(a.ws, a.host)); break;
    case 'loadAndSave': state.app.wsId = a.ws; state.app.ui = state.loadUi(a.ws); results.push(state.saveUiNow()); break;
    case 'saveUi': state.app.wsId = a.ws; state.app.ui = a.ui; results.push(state.saveUiNow()); break;
    case 'storeGet': results.push(store.get(actionKey(a.key), a.dflt ?? null)); break;
    case 'storeSet': results.push(store.set(actionKey(a.key), a.value)); break;
    case 'storeRemove': results.push(store.remove(actionKey(a.key))); break;
    case 'backup': results.push(store.backup(actionKey(a.key))); break;
    case 'unreadable': results.push(Object.fromEntries(store.unreadableKeys().map((k) => [k, store.unreadableWhy(k)]))); break;
    case 'pageStateStatus': results.push(pageState.pageStateStatus()); break;
    case 'nativeReadOnly': results.push(nativeLayout.nativeLayoutReadOnly(a.host)); break;
    case 'selectHost': host.setActiveHost(a.host); results.push(true); break;
    case 'flushLayout': results.push(win.__loomFlushLayout(a.id)); break;
    case 'scheduleUi': state.app.wsId = a.ws; state.app.ui = a.ui; state.saveUi(); results.push(true); break;
    case 'nativeFailure': input.shell.failLayoutSave = a.fail; results.push(true); break;
    default: throw new Error('unknown action ' + a.do);
  }
}
await new Promise((r) => setTimeout(r, 0));
process.stdout.write(JSON.stringify({ localStorage: Object.fromEntries(data), posts, results, events }) + '\n');
