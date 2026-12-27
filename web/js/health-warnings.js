// loomd health warnings (GET /api/health → warnings[]; FT16-01 pushes their
// changes on the ui socket). They describe state that is still wrong: a
// quarantined state file at startup, or a background guarantee that broke
// while running (a notification target that keeps failing, an automatic
// checkpoint, the daily review, the TPS calibration source). They stay
// visible without interrupting: the status bar shows a compact ⚠ N whose menu
// holds each warning with 「重试」 and 「去设置」. A startup warning is toasted
// once per tab session (OR-012); a runtime one never is, and never notifies:
// the channel that broke may be the one that would carry the report.
import { bus } from './util.js';
import { activeHostID } from './host-client.js';

const SEEN_KEY = 'loom.seenHealthWarnings';
const states = new Map(); // hostID → { warnings, shownKey, pushSeq, inFlight }
let currentHost = activeHostID();

function stateOf(hostID = activeHostID()) {
  const id = hostID || 'self';
  let st = states.get(id);
  if (!st) {
    st = { warnings: [], shownKey: '[]', pushSeq: -1, inFlight: new Set() };
    states.set(id, st);
  }
  return st;
}

bus.on('host', () => {
  const next = activeHostID();
  for (const id of new Set([currentHost, next])) {
    if (!id) continue;
    const st = stateOf(id);
    st.warnings = [];
    st.shownKey = '[]';
    st.pushSeq = -1;
  }
  currentHost = next;
  bus.emit('health-warnings');
});
bus.on('hosts-removed', (ids) => {
  for (const id of ids || []) states.delete(id);
});

// Browser recovery is shown when its pane first opens, not in the bar.
const visible = (list) => (Array.isArray(list) ? list : []).filter((w) => w && w.message && w.component !== 'browser');

// setHealthWarnings replaces the visible list and wakes the status bar when
// it changed on the active host.
export function setHealthWarnings(list, hostID = activeHostID()) {
  const id = hostID || activeHostID();
  const st = stateOf(id);
  const next = visible(list);
  const key = JSON.stringify(next);
  if (key === st.shownKey) return;
  st.warnings = next;
  st.shownKey = key;
  if (id === activeHostID()) bus.emit('health-warnings');
}

export function healthWarnings(hostID = activeHostID()) {
  return stateOf(hostID).warnings;
}

// A response read outside the push (boot health, a retry's answer) is only
// used while no push has arrived on the current socket.
export function applyHealthRead(list, hostID = activeHostID()) {
  const id = hostID || activeHostID();
  if (id !== activeHostID()) return;
  const st = stateOf(id);
  if (st.pushSeq < 0) setHealthWarnings(list, id);
}

// The ui socket (re)opened: the next frame is its snapshot.
export function healthSocketOpened(hostID = activeHostID()) {
  const id = hostID || activeHostID();
  if (id !== activeHostID()) return;
  stateOf(id).pushSeq = -1;
}

// applyHealthPush takes a {type:"health", seq, warnings} frame; a frame older
// than the newest one already applied is dropped.
export function applyHealthPush(m, hostID = activeHostID()) {
  const id = hostID || activeHostID();
  if (id !== activeHostID()) return false;
  const st = stateOf(id);
  if (!Number.isInteger(m?.seq) || m.seq < st.pushSeq) return false;
  st.pushSeq = m.seq;
  setHealthWarnings(m.warnings, id);
  return true;
}

export function warningKey(w) {
  return `${w?.component || ''}\u0000${w?.message || ''}`;
}

// freshWarnings returns the startup warnings this tab has not shown yet and
// records them. sessionStorage is per tab session, so reloading the shell (a
// reconnect or a window reopen) does not repeat the same toast. Runtime
// warnings are never fresh.
export function freshWarnings(list, storage = globalThis.sessionStorage, hostID = '') {
  const seen = new Set();
  const prefix = hostID ? `${hostID}\u0000` : '';
  try {
    const raw = storage?.getItem(SEEN_KEY);
    if (raw) for (const k of JSON.parse(raw)) seen.add(k);
  } catch { /* a storage failure only means no dedupe, never a missing warning */ }
  const fresh = [];
  for (const w of visible(list)) {
    if (w.kind === 'runtime') continue;
    const k = prefix + warningKey(w);
    if (seen.has(k)) continue;
    seen.add(k);
    fresh.push(w);
  }
  try { storage?.setItem(SEEN_KEY, JSON.stringify([...seen])); } catch { /* ignore */ }
  return fresh;
}

const SETTINGS_LABEL = { notify: '通知', agent: 'Agent' };
const retryKey = (w) => `${w.component}\u0000${w.key || ''}`;

// warningMenuItems is the ⚠ N menu: each warning's text, then its actions.
// busy holds the retries in flight (retryKey); a second click while one runs
// is shown, not sent.
export function warningMenuItems(list, { retry, settings, busy = new Set() }) {
  const items = [];
  for (const w of list) {
    if (items.length) items.push('-');
    items.push({ header: w.message, title: w.message });
    if (w.retry) {
      const running = busy.has(retryKey(w));
      items.push(running
        ? { label: '正在重试…', disabled: true }
        : { label: `重试（${w.retry}）`, onClick: () => retry(w) });
    }
    if (w.settings) items.push({ label: `去设置 → ${SETTINGS_LABEL[w.settings] || w.settings}`, onClick: () => settings(w.settings) });
  }
  return items;
}

export const retriesInFlight = (hostID = activeHostID()) => stateOf(hostID).inFlight;

// retryWarning asks loomd to redo the failed operation once. The list update
// comes from the push (or the response when there is no socket); only a
// failure is reported, because the ⚠ item itself shows a recovery.
export async function retryWarning(w, { hostID = activeHostID(), request, report }) {
  const id = hostID || activeHostID();
  const inFlight = stateOf(id).inFlight;
  const k = retryKey(w);
  if (inFlight.has(k)) return;
  inFlight.add(k);
  try {
    const r = await request(w.component, w.key || '');
    applyHealthRead(r?.warnings, id);
  } catch (e) {
    if (e?.body?.warnings) applyHealthRead(e.body.warnings, id);
    // 409: it recovered (or was removed) before the click; the push says so.
    if (e?.status !== 409 && id === activeHostID()) report(`重试失败：${e?.message || e}`);
  } finally {
    inFlight.delete(k);
  }
}
