// loomd-owned settings, shared by the settings page and checkpoint entry
// points. One state and write queue per host/resource survives page closes.
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app, saveSettings, setTransientSetting, DEFAULT_SETTINGS } from './state.js';
import { bus } from './util.js';

const CHECKPOINT = { fields: { checkpointAuto: 'auto', checkpointKeep: 'keep' },
  get: (a, ws) => a.checkpointSettings(ws), put: (a, body) => a.updateCheckpointSettings(body) };
const HOST = [
  CHECKPOINT,
  { fields: { browserAgentTools: 'agentTools', browserAgentTabLimit: 'agentTabLimit' }, get: (a) => a.browserSettings(),
    put: (a, body) => a.setBrowserSettings(body) },
  { fields: { phoneAgentTools: 'agentTools' }, get: (a) => a.phoneSettings(), put: (a, body) => a.setPhoneSettings(body) },
  { fields: { uiAgentTools: 'agentTools' }, get: (a) => a.uiSettings(), put: (a, body) => a.setUiSettings(body) },
  { fields: { continuePlan: 'plan', continuePlanLimit: 'planLimit', autoResume: 'errors' }, get: (a) => a.continueSettings(),
    put: (a, body) => a.setContinueSettings(body) },
  { fields: { fastForwardLocalMain: 'fastForwardLocalMain' }, get: (a) => a.gitSettings(), put: (a, body) => a.setGitSettings(body) },
  { fields: { autoManageCLI: 'enabled' }, get: (a) => a.autoManageSettings(), put: (a, body) => a.setAutoManageSettings(body) },
];
export const sourceOf = (key) => HOST.find((src) => key in src.fields);
const valid = (key, v) => typeof v === typeof DEFAULT_SETTINGS[key] && (typeof v !== 'number' || (Number.isInteger(v) && v > 0));
const hostStates = new Map();
export function hostState(id = activeHostID()) {
  if (!hostStates.has(id)) hostStates.set(id, { sources: new Map(), defaults: {}, errors: {}, readVersion: 0, sync: null, syncAt: 0 });
  return hostStates.get(id);
}
// Changes synchronously when a new intent for this field enters the queue.
export function hostFieldVersion(key, id = activeHostID()) {
  return hostState(id).sources.get(sourceOf(key))?.fields[key]?.version ?? 0;
}
function sourceState(src, host) {
  if (!host.sources.has(src)) host.sources.set(src, { fields: {}, writing: 0, wrote: 0, tail: null, answer: null });
  return host.sources.get(src);
}

// A PUT acknowledges its own fields. It also confirms siblings that have
// never been read from this host, without replacing their pending choices.
// An overlapping GET can establish the same initial values: pending choices
// survive, and confirmed fields/metadata stay owned by their newer history.
function applyHost(src, v, host, state, versions, initialOnly = false) {
  let all = true;
  for (const [key, name] of Object.entries(src.fields)) {
    const owned = versions && key in versions;
    if ((initialOnly || versions && !owned) && state.fields[key]?.confirmed) continue;
    if (!valid(key, v?.[name])) {
      if (!versions || owned) all = false;
      continue;
    }
    const field = state.fields[key] ||= { value: v[name], version: 0, pending: 0 };
    field.saved = v[name];
    field.confirmed = true;
    if (initialOnly ? !field.pending : !versions || (owned ? versions[key] === field.version : !field.pending)) field.value = field.saved;
    if (valid(key, v?.defaults?.[name])) host.defaults[key] = v.defaults[name];
    delete host.errors[key];
  }
  if (all && (!initialOnly || !state.answer)) state.answer = v;
  return all;
}
function showHostSource(src, state, { persist = true } = {}) {
  for (const [key, field] of Object.entries(state.fields)) {
    if (persist && field.confirmed) app.settings[key] = field.value;
    else setTransientSetting(key, field.value);
  }
  if (src === CHECKPOINT && state.answer) {
    // The fields above have already been merged with pending choices. Only
    // metadata comes from the full response; it cannot reapply old auto/keep.
    const autoErr = state.answer.autoError?.message || '';
    if (persist) app.settings.checkpointAutoError = autoErr;
    else setTransientSetting('checkpointAutoError', autoErr);
    app.checkpointHintAnswered = !!state.answer.hintAnswered;
    app.checkpointSynced = true;
  }
}
export function restoreHostSettings() {
  for (const src of HOST) {
    for (const key of Object.keys(src.fields)) setTransientSetting(key, DEFAULT_SETTINGS[key]);
  }
  setTransientSetting('checkpointAutoError', '');
  const host = hostState();
  for (const [src, state] of host.sources) showHostSource(src, state, { persist: false });
}
function refreshHostSource(src, state, id, { batch = false } = {}) {
  if (id !== activeHostID()) return;
  showHostSource(src, state);
  if (!Object.values(state.fields).some((f) => !f.confirmed && f.pending > 0)) saveSettings();
  bus.emit('host-settings', { batch });
}

// All callers, including checkpoint hint writes, use this same resource tail.
// Capture the host and partial body before waiting for an earlier request.
export function writeHost(src, body, { hostID: id = activeHostID(), onError } = {}) {
  const a = apiFor(id), host = hostState(id), state = sourceState(src, host);
  const patch = { ...body }, versions = {};
  for (const [key, name] of Object.entries(src.fields)) {
    if (!(name in patch)) continue;
    const def = DEFAULT_SETTINGS[key];
    const field = state.fields[key] ||= { value: def, fallback: def, version: 0, pending: 0, confirmed: false };
    if (!field.confirmed && !field.pending) field.fallback = field.value;
    versions[key] = ++field.version;
    field.pending++;
    field.value = patch[name];
  }
  state.writing++; state.wrote++;
  refreshHostSource(src, state, id);
  const run = async () => {
    try {
      const v = await src.put(a, patch);
      if (!applyHost(src, v, host, state, versions)) throw new Error('回答里没有当前值');
      return v;
    } catch (err) {
      for (const [key, version] of Object.entries(versions)) {
        const field = state.fields[key];
        if (version !== field.version) continue;
        if (field.confirmed) field.value = field.saved;
        else {
          field.value = field.fallback;
          host.errors[key] ||= '尚未读到这台主机的当前值';
        }
        if (id === activeHostID()) onError?.(err);
      }
      throw err;
    } finally {
      for (const key in versions) state.fields[key].pending--;
      state.writing--; state.wrote++;
      refreshHostSource(src, state, id);
    }
  };
  const next = state.tail ? state.tail.then(run, run) : run();
  state.tail = next;
  const done = () => { if (state.tail === next) state.tail = null; };
  next.then(done, done);
  return next;
}

// An overlapping read only initializes unknown fields; it cannot replace
// confirmed fields or metadata. Reads from before leaving a host are retired.
// Retired GETs also cannot feed API dedupe
// when a caller explicitly asks for a fresh read after returning to a host.
export function readHost(src, id = activeHostID(), ws = app.wsId, { batch = false } = {}) {
  const host = hostState(id), state = sourceState(src, host), a = apiFor(id);
  const version = host.readVersion, previous = state.reading;
  const run = async () => {
    if (previous) await previous.catch(() => {});
    if (host.readVersion !== version) return null;
    const wrote = state.wrote, writing = state.writing > 0;
    const sameVisit = () => host.readVersion === version;
    const unchanged = () => !writing && state.wrote === wrote;
    const unconfirmed = () => Object.keys(src.fields).filter((key) => !state.fields[key]?.confirmed);
    let applied = false;
    try {
      const v = await src.get(a, ws);
      if (!sameVisit() || (!unchanged() && !unconfirmed().length)) return null;
      applied = true;
      if (!applyHost(src, v, host, state, undefined, !unchanged())) throw new Error('回答里没有当前值');
      return unchanged() ? v : null;
    } catch (err) {
      if (!sameVisit() || (!unchanged() && !unconfirmed().length)) return null;
      for (const key of unchanged() ? Object.keys(src.fields) : unconfirmed()) host.errors[key] = err.message || String(err);
      applied = true;
      throw err;
    } finally {
      if (sameVisit() && applied) refreshHostSource(src, state, id, { batch });
    }
  };
  const reading = run().finally(() => { if (state.reading === reading) state.reading = null; });
  state.reading = reading;
  return reading;
}
export function syncHost({ fresh = false } = {}) {
  const id = activeHostID(), host = hostState(id);
  if (host.sync || (!fresh && Date.now() - host.syncAt < 10000)) return host.sync;
  host.syncAt = Date.now();
  const sync = Promise.all(HOST.map((src) => readHost(src, id, app.wsId, { batch: true }).catch(() => false))).finally(() => { if (host.sync === sync) host.sync = null; });
  host.sync = sync;
  return sync;
}
let settingsHost = activeHostID();
bus.on('host', () => {
  const leaving = hostState(settingsHost);
  leaving.readVersion++;
  leaving.sync = null;
  leaving.syncAt = 0;
  settingsHost = activeHostID();
  app.checkpointSynced = false;
  app.checkpointHintAnswered = false;
  restoreHostSettings();
});
