// The e2e ownership/cleanup implementation shared by scripts and run-e2e.sh.
// A short-lived detached watcher holds only this owner's private markers. Its
// pipe closes even when the owner is SIGKILLed; it is not a daemon/service.
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { stageHerdrCoreSeed, toolDir } from './safe-path.mjs';

const MAX_TEST_HC_SOCKET_LEN = 70;

const self = fileURLToPath(import.meta.url);
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
const boot = fs.readFileSync('/proc/sys/kernel/random/boot_id', 'utf8').trim();
const uid = process.getuid();

function gone(error) { return error.code === 'ENOENT' || error.code === 'ESRCH'; }
function writeRecord(file, value) {
  const temporary = `${file}.${process.pid}.tmp`;
  fs.writeFileSync(temporary, JSON.stringify(value), { mode: 0o600 });
  fs.renameSync(temporary, file);
}

export function processIdentity(pid) {
  if (!Number.isInteger(pid) || pid <= 0) return null;
  try {
    const owner = fs.statSync(`/proc/${pid}`).uid;
    if (owner !== uid) return null;
    const raw = fs.readFileSync(`/proc/${pid}/stat`, 'utf8');
    const fields = raw.slice(raw.lastIndexOf(')') + 2).trim().split(/\s+/);
    if (fields[0] === 'Z' || fields[0] === 'X') return null;
    return { pid, uid: owner, start: fields[19], boot, ppid: Number(fields[1]), pgid: Number(fields[2]) };
  } catch (error) {
    if (gone(error)) return null;
    throw error;
  }
}

function same(a, b) {
  return a && b && a.pid === b.pid && a.uid === b.uid && a.start === b.start && a.boot === b.boot;
}

function ancestorPIDs(pid = process.pid) {
  const result = new Set();
  for (let identity = processIdentity(pid); identity && !result.has(identity.pid); identity = processIdentity(identity.ppid)) result.add(identity.pid);
  return result;
}

function allowedTempRoots() {
  const roots = [];
  for (const cand of [os.tmpdir(), '/tmp']) {
    try {
      const real = fs.realpathSync(cand);
      if (!roots.includes(real)) roots.push(real);
    } catch { /* ignore */ }
  }
  return roots;
}

// Resolve an existing private ancestor; XDG subdirectories need not exist yet.
// Neither the caller's HOME nor a broad directory such as /tmp is an owner.
function privatePath(value, { registered = false } = {}) {
  if (!value || !path.isAbsolute(value)) throw new Error('test resource requires an absolute private path');
  const absolute = path.resolve(value), roots = allowedTempRoots();
  if (registered && !fs.existsSync(absolute) && roots.some((tmp) => absolute.startsWith(tmp + path.sep))) return absolute;
  let existing = absolute;
  while (!fs.existsSync(existing)) existing = path.dirname(existing);
  const real = fs.realpathSync(existing);
  const tmp = roots.find((r) => absolute.startsWith(r + path.sep));
  if (real !== existing || !tmp) throw new Error(`test resource escaped private temp directory: ${value}`);
  let cursor = existing;
  while (cursor !== tmp && cursor.startsWith(tmp + path.sep)) {
    const stat = fs.statSync(cursor);
    if (stat.uid === uid && stat.isDirectory() && (stat.mode & 0o077) === 0) return absolute;
    cursor = path.dirname(cursor);
  }
  throw new Error(`test resource has no private owner directory: ${value}`);
}

function allocShortHCSocket(preferDir) {
  if (preferDir) {
    const cand = path.join(preferDir, 'hc.sock');
    if (Buffer.byteLength(cand) <= MAX_TEST_HC_SOCKET_LEN) return { sock: cand, extraDir: null };
  }
  for (const root of allowedTempRoots()) {
    const dir = fs.realpathSync(fs.mkdtempSync(path.join(root, 'ahc-')));
    fs.chmodSync(dir, 0o700);
    const cand = path.join(dir, 'hc.sock');
    if (Buffer.byteLength(cand) <= MAX_TEST_HC_SOCKET_LEN) return { sock: cand, extraDir: dir };
    fs.rmSync(dir, { recursive: true, force: true });
  }
  throw new Error(`cannot allocate short ARGO_HC_SOCKET (<= ${MAX_TEST_HC_SOCKET_LEN} bytes)`);
}

export async function stopHerdrCoreSocket(sockPath, timeoutMs = 2000) {
  if (!sockPath) return;
  try { fs.lstatSync(sockPath); } catch { return; }
  const deadline = Date.now() + timeoutMs;
  await new Promise((resolve) => {
    let settled = false;
    const done = () => { if (!settled) { settled = true; clearTimeout(timer); sock.destroy(); resolve(); } };
    const sock = net.createConnection({ path: sockPath });
    const timer = setTimeout(done, Math.max(50, deadline - Date.now()));
    sock.once('error', done);
    sock.once('connect', () => {
      sock.write('{"jsonrpc":"2.0","id":1,"method":"server.stop","params":{}}\n');
    });
    let buf = '';
    sock.on('data', (chunk) => {
      buf += chunk.toString('utf8');
      if (buf.includes('\n')) done();
    });
    sock.once('close', done);
  });
  const waitEnd = Math.min(deadline, Date.now() + 500);
  while (Date.now() < waitEnd) {
    try { fs.lstatSync(sockPath); } catch { return; }
    await sleep(15);
  }
}

function selector(env) {
  return { key: 'XDG_STATE_HOME', value: privatePath(env.XDG_STATE_HOME) };
}

function scan(mark, excluded = ancestorPIDs(), hcSockets = []) {
  const result = new Map();
  const entry = `${mark.key}=${mark.value}`;
  const socketEntries = hcSockets.filter(Boolean).flatMap((s) => [`HC_SOCKET=${s}`, `ARGO_HC_SOCKET=${s}`]);
  for (const name of fs.readdirSync('/proc')) {
    if (!/^\d+$/.test(name) || excluded.has(Number(name))) continue;
    const identity = processIdentity(Number(name));
    if (!identity) continue;
    try {
      const envItems = fs.readFileSync(`/proc/${name}/environ`, 'utf8').split('\0');
      const matched = envItems.includes(entry) || socketEntries.some((se) => envItems.includes(se));
      if (!matched) continue;
      if (same(identity, processIdentity(identity.pid))) result.set(identity.pid, identity);
    } catch (error) {
      if (!gone(error) && error.code !== 'EACCES') throw error;
    }
  }
  return result;
}

function isOwnedProcess(identity) {
  let watcher;
  try { watcher = fs.readFileSync(`/proc/${identity.pid}/environ`, 'utf8').split('\0').find(entry => entry.startsWith('ARGO_E2E_RESOURCE_WATCHER=')); }
  catch (error) { if (gone(error)) return false; if (error.code !== 'EACCES') throw error; }
  // A descendant owner has its own lifeline watcher. Its marker can appear
  // after this exact identity was first captured, so recheck retained entries.
  if (watcher) { privatePath(watcher.slice('ARGO_E2E_RESOURCE_WATCHER='.length), { registered: true }); return false; }
  return same(identity, processIdentity(identity.pid));
}

// A captured child may scrub its environment (Chromium does). Extend only
// from a still-matching parent/group member, then retain each exact identity
// before any signal can orphan its descendants. No numeric PGID broadcast.
function collectOwned(mark, known, excluded, hcSockets = []) {
  const snapshot = new Map();
  for (const name of fs.readdirSync('/proc')) {
    const identity = processIdentity(Number(name));
    if (identity && !excluded?.has(identity.pid)) snapshot.set(identity.pid, identity);
  }
  for (const [pid, identity] of known) if (!same(identity, snapshot.get(pid)) || !isOwnedProcess(identity)) known.delete(pid);
  for (const [pid, identity] of scan(mark, excluded, hcSockets)) if (isOwnedProcess(identity)) known.set(pid, identity);
  let changed;
  do {
    changed = false;
    const groups = new Map([...known.values()].filter(identity => identity.pid === identity.pgid).map(identity => [identity.pgid, identity]));
    for (const identity of snapshot.values()) {
      if (known.has(identity.pid)) continue;
      const parent = known.get(identity.ppid);
      const parentMatches = same(parent, processIdentity(parent?.pid));
      // Only a still-live captured group leader proves a private group.
      // A normal child's inherited group also contains unrelated fixtures.
      const groupMatches = same(groups.get(identity.pgid), processIdentity(identity.pgid));
      if ((parentMatches || groupMatches) && isOwnedProcess(identity)) {
        known.set(identity.pid, identity); changed = true;
      }
    }
  } while (changed);
  return known;
}

export function recordOwned(env) { return scan(selector(env)); }

export function signalIdentity(identity, signal = 'SIGTERM') {
  if (!same(identity, processIdentity(identity?.pid))) return false;
  try { process.kill(identity.pid, signal); return true; }
  catch (error) { if (gone(error)) return false; throw error; }
}

export function killOwned(owned, env, signal = 'SIGTERM') {
  const current = recordOwned(env), signalled = [];
  for (const [pid, identity] of owned) {
    if (same(identity, current.get(pid)) && signalIdentity(identity, signal)) signalled.push(pid);
  }
  return signalled;
}

async function stopMarker(mark, known = new Map(), { graceMs = 500, waitMs = 5000, excluded, hcSockets = [] } = {}) {
  for (const sock of hcSockets) {
    try { await stopHerdrCoreSocket(sock, 2000); } catch { /* sweep follows */ }
  }
  const errors = [];
  const collect = () => {
    return collectOwned(mark, known, excluded || ancestorPIDs(), hcSockets);
  };
  const signal = value => {
    for (const identity of collect().values()) {
      try { signalIdentity(identity, value); } catch (error) { errors.push(error); }
    }
  };
  signal('SIGTERM');
  const started = Date.now();
  while (collect().size && Date.now() - started < waitMs) {
    if (Date.now() - started >= graceMs) signal('SIGKILL');
    await sleep(25);
  }
  if (known.size) errors.push(new Error(`test resource processes did not exit: ${[...known.keys()]}`));
  if (errors.length) throw new AggregateError(errors, 'test resource cleanup failed');
  return [];
}

export async function stopOwned(owned, env, options = {}) {
  const hcSockets = [env?.ARGO_HC_SOCKET, env?.HC_SOCKET].filter(Boolean);
  return stopMarker(selector(env), new Map(owned), { ...options, hcSockets });
}

// All disposers run, including after an earlier disposer throws. Callers can
// use the same primitive for browser, daemon and private-directory cleanup.
export async function disposeAll(disposers) {
  const errors = [];
  for (const dispose of disposers) {
    try { await dispose(); } catch (error) { errors.push(error); }
  }
  if (errors.length) throw new AggregateError(errors, 'test resource disposal failed: ' + details(errors));
}

function details(errors) { return errors.flatMap(error => error.errors ? [details(error.errors)] : [String(error)]).join('; '); }

let lifecycle;
function save(state) {
  const file = path.join(state.root, 'resources.json');
  fs.writeFileSync(file + '.tmp', JSON.stringify(state.entries), { mode: 0o600 });
  fs.renameSync(file + '.tmp', file);
}

function awaitWatcherReady(root, identity) {
  for (const deadline = Date.now() + 10000; ; Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 10)) {
    if (!same(identity, processIdentity(identity?.pid))) throw new Error('resource watcher exited before ready');
    const ready = path.join(root, 'ready.json');
    if (fs.existsSync(ready) && same(JSON.parse(fs.readFileSync(ready, 'utf8')), identity)) return;
    if (Date.now() > deadline) throw new Error('resource watcher did not acknowledge initialization');
  }
}

function ensureLifecycle() {
  if (lifecycle) return lifecycle;
  const inheritedRun = process.env.ARGO_E2E_RUN ? privatePath(process.env.ARGO_E2E_RUN) : null;
  const inheritedRegistry = process.env.ARGO_E2E_REGISTRY ? privatePath(process.env.ARGO_E2E_REGISTRY) : null;
  const root = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'argo-test-owner-')));
  const run = inheritedRun || root;
  process.env.ARGO_E2E_RUN = run;
  const registry = inheritedRegistry || root;
  process.env.ARGO_E2E_REGISTRY = registry;
  process.env.HC_LAUNCHD_DIRECT = '1';
  const initialPaths = [toolDir()];
  const initialSockets = [];
  const inheritedHCSocket = process.env.ARGO_HC_SOCKET || null;
  if (!inheritedRun || !process.env.ARGO_HC_SOCKET) {
    const { sock, extraDir } = allocShortHCSocket(root);
    process.env.ARGO_HC_SOCKET = sock;
    initialSockets.push(sock);
    if (extraDir) initialPaths.push(extraDir);
  } else {
    initialSockets.push(process.env.ARGO_HC_SOCKET);
  }
  const state = { root, run, registry, inheritedHCSocket, entries: [{ marker: { key: 'ARGO_E2E_RUN', value: run }, paths: initialPaths, hcSockets: initialSockets }], disposers: new Set() };
  const owner = { ...processIdentity(process.pid), ancestors: [...ancestorPIDs()].map(processIdentity).filter(Boolean), registry };
  try {
    fs.writeFileSync(path.join(root, 'owner.json'), JSON.stringify(owner), { mode: 0o600 });
    save(state);
  } catch (error) {
    fs.rmSync(root, { recursive: true, force: true });
    throw error;
  }
  const env = { ...process.env };
  delete env.ARGO_E2E_RUN;
  delete env.ARGO_E2E_SUITE_RUN;
  delete env.XDG_STATE_HOME;
  delete env.ARGO_HC_SOCKET;
  delete env.HC_SOCKET;
  env.ARGO_E2E_RESOURCE_WATCHER = root;
  state.watcher = spawn(process.execPath, [self, '--watch', root], { env, detached: true, stdio: ['pipe', 'ignore', 'inherit'] });
  const watcherIdentity = processIdentity(state.watcher.pid);
  state.wait = new Promise(resolve => {
    state.watcher.once('error', error => resolve({ error: String(error) }));
    state.watcher.once('exit', (code, signal) => resolve({ code, signal }));
  });
  state.watcher.stdin.on('error', error => { state.pipeError = error; });
  try {
    fs.mkdirSync(path.join(registry, 'watchers'), { recursive: true, mode: 0o700 });
    state.record = path.join(registry, 'watchers', `${owner.pid}-${owner.start}.json`);
    writeRecord(state.record, { owner, watcher: watcherIdentity, complete: false });
    awaitWatcherReady(root, watcherIdentity);
    // Extracting a seed may spawn tar. Register ownership before starting any child.
    if (!process.env.ARGO_HERDR_CORE_SEED) {
      const seeded = stageHerdrCoreSeed(path.join(root, 'seed'));
      if (seeded) {
        process.env.ARGO_HERDR_CORE_SEED = seeded;
        if (process.env.LOOM_TEST_HERDR_CORE === undefined) process.env.LOOM_TEST_HERDR_CORE = seeded;
      }
    }
  } catch (error) {
    state.watcher.stdin.end();
    signalIdentity(watcherIdentity, 'SIGKILL');
    for (const deadline = Date.now() + 5000; same(watcherIdentity, processIdentity(watcherIdentity?.pid)); Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 10)) {
      if (Date.now() > deadline) throw new AggregateError([error, new Error('failed watcher did not exit; recovery journal retained')]);
    }
    fs.rmSync(root, { recursive: true, force: true });
    throw error;
  }
  state.watcher.unref();
  state.watcher.stdin.unref();
  lifecycle = state;
  process.once('beforeExit', () => finishResources().catch(error => { console.error(error); process.exitCode ||= 1; }));
  for (const [signal, code] of [['SIGINT', 130], ['SIGTERM', 143], ['SIGHUP', 129]]) {
    process.once(signal, () => {
      // exit is deliberately after every asynchronous disposer and watcher.
      finishResources().then(() => process.exit(code), error => { console.error(error); process.exit(1); });
    });
  }
  return state;
}

export function testRunMarker() { const state = ensureLifecycle(); return { ARGO_E2E_RUN: state.run, ARGO_E2E_REGISTRY: state.registry }; }

export function trackTestEnv(env, { root } = {}) {
  const mark = selector(env), state = ensureLifecycle();
  env.ARGO_E2E_RUN = state.run;
  env.ARGO_E2E_REGISTRY = state.registry;
  env.HC_LAUNCHD_DIRECT = '1';
  if (!env.ARGO_HERDR_CORE_SEED && process.env.ARGO_HERDR_CORE_SEED) {
    env.ARGO_HERDR_CORE_SEED = process.env.ARGO_HERDR_CORE_SEED;
  }
  if (!env.XDG_RUNTIME_DIR && env.XDG_STATE_HOME) {
    const defaultRun = path.join(path.dirname(privatePath(env.XDG_STATE_HOME)), 'run');
    fs.mkdirSync(defaultRun, { recursive: true, mode: 0o700 });
    env.XDG_RUNTIME_DIR = defaultRun;
  }
  let entry = state.entries.find(entry => entry.marker.key === mark.key && entry.marker.value === mark.value);
  if (!entry) { entry = { marker: mark, paths: [], hcSockets: [] }; state.entries.push(entry); }
  entry.hcSockets ||= [];
  let commonRoot = root ? privatePath(root) : null;
  if (root) {
    if (!entry.paths.includes(commonRoot)) entry.paths.push(commonRoot);
  } else if (env.HOME && !process.argv.includes('--keep')) {
    // A private HOME and its sibling XDG directories normally share the
    // mkdtemp root. Record that exact root, never a directory-prefix sweep.
    const paths = [env.HOME, env.XDG_STATE_HOME, env.XDG_CONFIG_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR].filter(Boolean).map(privatePath);
    let common = paths[0];
    while (!paths.every(value => value === common || value.startsWith(common + path.sep))) common = path.dirname(common);
    if (!allowedTempRoots().includes(common)) {
      commonRoot = privatePath(common);
      if (!entry.paths.includes(commonRoot)) entry.paths.push(commonRoot);
    }
  }
  if (env !== process.env && (!env.ARGO_HC_SOCKET || env.ARGO_HC_SOCKET === process.env.ARGO_HC_SOCKET || (state.inheritedHCSocket && env.ARGO_HC_SOCKET === state.inheritedHCSocket))) {
    const existingSock = entry.hcSockets[0];
    if (existingSock) {
      env.ARGO_HC_SOCKET = existingSock;
    } else {
      const { sock, extraDir } = allocShortHCSocket(commonRoot);
      env.ARGO_HC_SOCKET = sock;
      entry.hcSockets.push(sock);
      if (extraDir && !entry.paths.includes(extraDir)) entry.paths.push(extraDir);
    }
  } else if (env.ARGO_HC_SOCKET && !entry.hcSockets.includes(env.ARGO_HC_SOCKET)) {
    entry.hcSockets.push(env.ARGO_HC_SOCKET);
  }
  save(state);
  return env;
}

// Allocate inside the already recoverable owner root, before any child operation.
export function ownedTempDir(prefix) {
  const state = ensureLifecycle();
  return fs.mkdtempSync(path.join(state.root, prefix));
}

export function registerPath(dir) {
  const state = ensureLifecycle();
  state.entries[0].paths.push(privatePath(dir));
  save(state);
}

export function registerProcess(proc, env) {
  const state = ensureLifecycle(), mark = selector(env);
  const entry = state.entries.find(entry => entry.marker.key === mark.key && entry.marker.value === mark.value);
  if (!entry) throw new Error('register private environment before spawning a resource');
  const identity = processIdentity(proc.pid);
  if (identity) { (entry.identities ||= []).push(identity); save(state); }
  return identity;
}

export function registerDisposer(dispose) {
  const state = ensureLifecycle();
  let pending;
  const once = () => pending ||= Promise.resolve().then(dispose);
  state.disposers.add(once);
  return once;
}

export function finishResources() {
  if (!lifecycle) return Promise.resolve();
  const state = lifecycle;
  return state.finishing ||= (async () => {
    const errors = [];
    try { await disposeAll(state.disposers); } catch (error) { errors.push(error); }
    // The watcher independently closes all registered markers and paths.
    state.watcher.ref();
    state.watcher.stdin.end();
    const status = await state.wait;
    if (state.pipeError) errors.push(state.pipeError);
    let receipt;
    try { receipt = JSON.parse(fs.readFileSync(path.join(state.root, 'result.json'), 'utf8')); }
    catch (error) { errors.push(error); }
    if (status.code !== 0 || receipt?.errors.length) errors.push(new Error(`resource watcher failed: ${JSON.stringify(receipt || status)}`));
    fs.rmSync(state.root, { recursive: true, force: true });
    if (errors.length) throw new AggregateError(errors, 'test resource cleanup failed: ' + details(errors));
    return receipt;
  })();
}

async function watch(root) {
  privatePath(root);
  const owner = JSON.parse(fs.readFileSync(path.join(root, 'owner.json'), 'utf8'));
  if (owner.uid !== uid || owner.boot !== boot) throw new Error('resource watcher owner identity mismatch');
  const known = new Map();
  const observed = new Map();
  const excluded = new Set([process.pid, ...owner.ancestors.map(identity => identity.pid)]);
  const errors = [];
  let entries = [];
  const observe = () => {
    if (owner.pollOwner) Object.assign(owner, JSON.parse(fs.readFileSync(path.join(root, 'owner.json'), 'utf8')));
    entries = JSON.parse(fs.readFileSync(path.join(root, 'resources.json'), 'utf8'));
    for (const entry of entries) {
      privatePath(entry.marker.value, { registered: true });
      let identities = known.get(entry.marker.value);
      if (!identities) known.set(entry.marker.value, identities = new Map());
      for (const identity of entry.identities || []) { identities.set(identity.pid, identity); observed.set(`${identity.pid}/${identity.start}`, identity); }
      for (const [pid, identity] of collectOwned(entry.marker, identities, excluded, entry.hcSockets || [])) observed.set(`${pid}/${identity.start}`, identity);
    }
  };
  const records = path.join(owner.registry, 'watchers');
  fs.mkdirSync(records, { recursive: true, mode: 0o700 });
  if (owner.pollOwner) writeRecord(path.join(records, `${owner.pid}-${owner.start}.json`), { owner, watcher: processIdentity(process.pid), complete: false });
  observe();
  writeRecord(path.join(root, 'ready.json'), processIdentity(process.pid));
  let timer, done = false;
  await new Promise(resolve => {
    const finish = () => { if (done) return; done = true; clearTimeout(timer); resolve(); };
    if (!owner.pollOwner) { process.stdin.on('data', () => {}); process.stdin.once('end', finish); process.stdin.resume(); }
    const poll = () => {
      if (done) return;
      try {
        observe();
        if (owner.pollOwner && (!same(owner, processIdentity(owner.pid)) || fs.existsSync(path.join(root, 'complete')))) { finish(); return; }
      } catch (error) { errors.push(String(error)); }
      if (!done) timer = setTimeout(poll, 100);
    };
    timer = setTimeout(poll, 100);
  });
  observe();
  const completionFile = path.join(root, 'completion.json');
  let completion = fs.existsSync(completionFile) ? JSON.parse(fs.readFileSync(completionFile, 'utf8')) : null;
  if (completion && !completion.timedOut) {
    // Freeze the same watcher's captured identities before its first fallback
    // signal. Already observed children may outlive a leader and have no env.
    const residual = new Map();
    for (const identities of known.values()) for (const identity of identities.values()) {
      if (same(identity, processIdentity(identity.pid))) residual.set(identity.pid, identity);
    }
    completion = { ...completion, residual: [...residual.values()], code: completion.scriptCode || (residual.size ? 1 : 0) };
    writeRecord(completionFile, completion);
    if (residual.size) console.error('processes left behind by scenario before fallback: ' + JSON.stringify(completion.residual));
  }
  for (const entry of entries) {
    try {
      await stopMarker(entry.marker, known.get(entry.marker.value), { excluded, hcSockets: entry.hcSockets || [] });
      for (const dir of entry.paths) {
        try { fs.rmSync(privatePath(dir, { registered: true }), { recursive: true, force: true }); }
        catch (error) { errors.push(String(error)); }
      }
    } catch (error) { errors.push(String(error)); }
  }
  // A runner and its script use the same registry. The outer watcher awaits
  // descendant owners' watchers, which finish even if the script was KILLed.
  for (const name of fs.readdirSync(records)) {
    if (!name.endsWith('.json')) continue; // atomic writers have not published their .tmp files yet
    const file = path.join(records, name);
    let child = JSON.parse(fs.readFileSync(file, 'utf8'));
    if (!child.owner.ancestors.some(identity => same(identity, owner)) || child.owner.pid === owner.pid) continue;
    for (const deadline = Date.now() + 10000; same(child.watcher, processIdentity(child.watcher?.pid)); await sleep(25)) {
      if (Date.now() > deadline) { errors.push(`descendant resource watcher did not exit: ${child.watcher.pid}`); break; }
    }
    child = JSON.parse(fs.readFileSync(file, 'utf8'));
    if (!child.complete || child.errors?.length) errors.push(`descendant resource cleanup failed: ${JSON.stringify(child)}`);
  }
  // All suite-marker producers have exited. Consume their last atomic
  // publication now, including a claim published during fallback shutdown.
  if (owner.pollOwner) Object.assign(owner, JSON.parse(fs.readFileSync(path.join(root, 'owner.json'), 'utf8')));
  for (const claim of owner.suiteClaims || []) {
    try {
      privatePath(claim.target, { registered: true });
      // The atomic link is the claim. A replacement belongs to its new owner.
      const stat = fs.lstatSync(claim.lock);
      if (stat.uid === uid && stat.isSymbolicLink() && fs.readlinkSync(claim.lock) === claim.target) fs.unlinkSync(claim.lock);
    } catch (error) { if (!gone(error)) errors.push(String(error)); }
  }
  const receipt = { owner, watcher: processIdentity(process.pid), errors, completion, processes: [...observed.values()] };
  writeRecord(path.join(root, 'result.json'), receipt);
  writeRecord(path.join(records, `${owner.pid}-${owner.start}.json`), { ...receipt, complete: true });
  if (process.env.ARGO_E2E_RESOURCE_RECEIPT) writeRecord(process.env.ARGO_E2E_RESOURCE_RECEIPT, receipt);
  if (errors.length) console.error('resource watcher cleanup failed: ' + errors.join('; '));
  process.exitCode = errors.length ? 1 : 0;
  if (!same(owner, processIdentity(owner.pid))) fs.rmSync(root, { recursive: true, force: true });
}

async function runCommand(seconds, command, { lifeline = false } = {}) {
  trackTestEnv(process.env);
  const child = spawn(command[0], command.slice(1), { env: process.env, stdio: 'inherit' });
  const wait = new Promise((resolve, reject) => { child.once('error', reject); child.once('exit', (code, signal) => resolve({ code, signal })); });
  let timedOut = false;
  let timer;
  let exit;
  let parentGone = false;
  // A Node-test wrapper can itself be killed before its runner exits. The
  // pipe belongs only to that wrapper; EOF closes this owner's private tree.
  const disconnected = () => {
    parentGone = true;
    finishResources().catch(error => { console.error(error); process.exitCode ||= 1; });
  };
  if (lifeline) { process.stdin.once('end', disconnected); process.stdin.resume(); }
  const complete = code => {
    process.exitCode = code;
    writeRecord(path.join(lifecycle.root, 'completion.json'), { scriptCode: code, code, timedOut, residual: [] });
  };
  try {
    registerProcess(child, process.env);
    timer = setTimeout(() => {
      timedOut = true;
      process.exitCode = 124;
      // Publish before closing the lifeline, even if the child exits slowly.
      Promise.resolve().then(() => complete(124)).finally(() => finishResources()).catch(error => { console.error(error); process.exitCode ||= 1; });
    }, Number(seconds) * 1000);
    exit = await wait;
    if (!timedOut) complete(exit.code ?? 1);
  } finally {
    clearTimeout(timer);
    if (lifeline) { process.stdin.removeListener('end', disconnected); process.stdin.pause(); }
    const receipt = await finishResources();
    if (receipt?.completion) process.exitCode = receipt.completion.code;
  }
  return { exit, timedOut, parentGone };
}

if (process.argv[1] && path.resolve(process.argv[1]) === self) {
  try {
    if (process.argv[2] === '--identity') console.log(JSON.stringify(processIdentity(Number(process.argv[3]))));
    else if (process.argv[2] === '--init-suite') {
      const root = privatePath(process.argv[3]), identity = processIdentity(Number(process.argv[4]));
      if (!identity || !ancestorPIDs().has(identity.pid)) throw new Error('suite must be a captured ancestor');
      writeRecord(path.join(root, 'owner.json'), { ...identity, ancestors: [...ancestorPIDs(identity.pid)].map(processIdentity).filter(Boolean), registry: root, pollOwner: true, suiteClaims: [] });
      writeRecord(path.join(root, 'resources.json'), [{ marker: { key: 'ARGO_E2E_SUITE_RUN', value: root }, paths: [] }]);
      console.log(JSON.stringify(identity));
    }
    else if (process.argv[2] === '--suite-port') {
      const root = privatePath(process.argv[3]), lock = path.resolve(process.argv[4]);
      const owner = JSON.parse(fs.readFileSync(path.join(root, 'owner.json'), 'utf8'));
      if (!same(owner, processIdentity(owner.pid)) || !ancestorPIDs().has(owner.pid)) throw new Error('suite owner changed before port allocation');
      const parent = path.dirname(lock), stat = fs.statSync(parent);
      if (!lock.startsWith(fs.realpathSync(os.tmpdir()) + path.sep) || fs.realpathSync(parent) !== parent || stat.uid !== uid) throw new Error('port lock requires an owned temp parent');
      const target = path.join(root, 'claims', path.basename(lock));
      fs.mkdirSync(target, { recursive: true, mode: 0o700 });
      (owner.suiteClaims ||= []).push({ lock, target });
      // Publish recovery before the single atomic acquisition. There is no
      // state where a created lock has no journal record.
      writeRecord(path.join(root, 'owner.json'), owner);
      try { fs.symlinkSync(target, lock); }
      catch (error) { if (error.code === 'EEXIST') process.exitCode = 3; else throw error; }
    }
    else if (process.argv[2] === '--watch') await watch(process.argv[3]);
    else if (process.argv[2] === '--ready') awaitWatcherReady(privatePath(process.argv[3]), processIdentity(Number(process.argv[4])));
    else if (process.argv[2] === '--run') await runCommand(process.argv[3], process.argv.slice(4));
    else if (process.argv[2] === '--run-child') {
      const result = await runCommand(process.argv[3], process.argv.slice(4), { lifeline: true });
      if (!result.parentGone) console.log('# child-runner-result ' + JSON.stringify(result));
    }
    else if (['--cleanup-run', '--assert-run'].includes(process.argv[2])) {
      const mark = { key: 'ARGO_E2E_RUN', value: privatePath(process.argv[3], { registered: true }) };
      const hcSockets = process.argv[4] ? [process.argv[4]] : [];
      const found = scan(mark, ancestorPIDs(), hcSockets);
      const count = found.size;
      await stopMarker(mark, found, { hcSockets });
      if (process.argv[2] === '--assert-run' && count) throw new Error('processes left behind by scenario');
    } else if (process.argv[2] === '--stop-hc-socket') {
      await stopHerdrCoreSocket(process.argv[3], Number(process.argv[4] || 2000));
    } else throw new Error('unknown test-resources command');
  } catch (error) { console.error(error); process.exitCode ||= 1; }
}
