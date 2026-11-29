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

const SEEN_KEY = 'loom.seenHealthWarnings';
let warnings = [];
let shownKey = '[]';
// The highest seq of the current ui socket's health frames; -1 until its
// snapshot arrives. A boot or retry response only fills in before that.
let pushSeq = -1;

// Browser recovery is shown when its pane first opens, not in the bar.
const visible = (list) => (Array.isArray(list) ? list : []).filter((w) => w && w.message && w.component !== 'browser');

// setHealthWarnings replaces the visible list and wakes the status bar when
// it changed.
export function setHealthWarnings(list) {
  const next = visible(list);
  const key = JSON.stringify(next);
  if (key === shownKey) return;
  warnings = next;
  shownKey = key;
  bus.emit('health-warnings');
}

export function healthWarnings() {
  return warnings;
}

// A response read outside the push (boot health, a retry's answer) is only
// used while no push has arrived on the current socket.
export function applyHealthRead(list) {
  if (pushSeq < 0) setHealthWarnings(list);
}

// The ui socket (re)opened: the next frame is its snapshot.
export function healthSocketOpened() {
  pushSeq = -1;
}

// applyHealthPush takes a {type:"health", seq, warnings} frame; a frame older
// than the newest one already applied is dropped.
export function applyHealthPush(m) {
  if (!Number.isInteger(m?.seq) || m.seq < pushSeq) return false;
  pushSeq = m.seq;
  setHealthWarnings(m.warnings);
  return true;
}

export function warningKey(w) {
  return `${w?.component || ''}\u0000${w?.message || ''}`;
}

// freshWarnings returns the startup warnings this tab has not shown yet and
// records them. sessionStorage is per tab session, so reloading the shell (a
// reconnect or a window reopen) does not repeat the same toast. Runtime
// warnings are never fresh.
export function freshWarnings(list, storage = globalThis.sessionStorage) {
  const seen = new Set();
  try {
    const raw = storage?.getItem(SEEN_KEY);
    if (raw) for (const k of JSON.parse(raw)) seen.add(k);
  } catch { /* a storage failure only means no dedupe, never a missing warning */ }
  const fresh = [];
  for (const w of visible(list)) {
    if (w.kind === 'runtime') continue;
    const k = warningKey(w);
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

const inFlight = new Set();
export const retriesInFlight = () => inFlight;

// retryWarning asks loomd to redo the failed operation once. The list update
// comes from the push (or the response when there is no socket); only a
// failure is reported, because the ⚠ item itself shows a recovery.
export async function retryWarning(w, { request, report }) {
  const k = retryKey(w);
  if (inFlight.has(k)) return;
  inFlight.add(k);
  try {
    const r = await request(w.component, w.key || '');
    applyHealthRead(r?.warnings);
  } catch (e) {
    if (e?.body?.warnings) applyHealthRead(e.body.warnings);
    // 409: it recovered (or was removed) before the click; the push says so.
    if (e?.status !== 409) report(`重试失败：${e?.message || e}`);
  } finally {
    inFlight.delete(k);
  }
}
