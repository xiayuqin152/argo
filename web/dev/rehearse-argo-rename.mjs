#!/usr/bin/env node
// Rehearsal of the loomd → argo rename on a private machine:
//
//   node web/dev/rehearse-argo-rename.mjs --old <loomd of Argo 1.0.9> --new <argo> --sb <empty dir>
//        [--variant plain|agent-hook] [--out <dir>]
//
// The old version is installed with its own `install` and autostart, serves,
// and runs two terminals (one that writes a counter, one that logs what is
// typed into it). Then the new binary installs over it, the old serve is
// stopped and the new one started, and the terminals must still be alive and
// interactive, with serve, supervisor, link and unit all under the argo name
// and nothing of the old names left. With --variant agent-hook a third
// terminal has the old link in its command line, like a running Agent whose
// hooks were written with it: the old link must stay (pointing at the new
// binary) until that terminal ends, and go with the next install after.
//
// Everything is private: HOME, every XDG directory, TMPDIR, PATH shims for
// crontab/systemctl/loginctl/systemd-run, free ports and the gateway port.
// Nothing of the user's install, autostart or daemon is read or written.
import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { safePath } from './safe-path.mjs';

const arg = (name, fallback) => { const i = process.argv.indexOf(name); return i < 0 ? fallback : process.argv[i + 1]; };
const OLD = path.resolve(arg('--old', ''));
const NEW = path.resolve(arg('--new', ''));
const SB = path.resolve(arg('--sb', ''));
const OUT = path.resolve(arg('--out', path.join(SB, 'out')));
const VARIANT = arg('--variant', 'plain');
if (!arg('--old') || !arg('--new') || !arg('--sb') || !['plain', 'agent-hook'].includes(VARIANT)) {
  console.error('usage: rehearse-argo-rename.mjs --old <loomd> --new <argo> --sb <empty dir> [--variant plain|agent-hook] [--out <dir>]');
  process.exit(2);
}
for (const f of [OLD, NEW]) if (!fs.existsSync(f)) { console.error('missing binary: ' + f); process.exit(2); }
if (fs.existsSync(SB) && fs.readdirSync(SB).length) { console.error(`--sb ${SB} is not empty`); process.exit(2); }

const HOME = path.join(SB, 'home');
const MARK = `argo-rename-rehearsal-${path.basename(SB)}`;
const SHIMS = path.join(SB, 'shims');
const STATE = path.join(HOME, '.local/state/loom');
const LINK = path.join(HOME, '.local/bin/argo');
const OLD_LINK = path.join(HOME, '.local/bin/loomd');
const CLI_ALIAS = path.join(HOME, '.local/bin/argo-cli');
const UNIT_DIR = path.join(HOME, '.config/systemd/user');
const CALLS = path.join(SB, 'calls.log');
for (const d of [HOME, SHIMS, OUT, path.join(SB, 'tmp'), path.join(SB, 'run')]) fs.mkdirSync(d, { recursive: true });

async function freePort() {
  return new Promise((resolve, reject) => {
    const s = net.createServer();
    s.listen(0, '127.0.0.1', () => { const { port } = s.address(); s.close(() => resolve(port)); });
    s.on('error', reject);
  });
}
const PORT = await freePort();
const GATEWAY = await freePort();
fs.mkdirSync(path.join(HOME, '.config/loom'), { recursive: true });
fs.writeFileSync(path.join(HOME, '.config/loom/config.json'), JSON.stringify({ gateway: { listen: `127.0.0.1:${GATEWAY}` } }));

// Stand-ins for what would reach the user's real systemd and crontab.
const shim = (name, body) => fs.writeFileSync(path.join(SHIMS, name), '#!/bin/sh\n' + body, { mode: 0o755 });
shim('systemctl', `echo systemctl "$@" >> ${CALLS}\n`);
shim('loginctl', 'echo yes\n');
shim('systemd-run', 'exit 1\n');
shim('crontab', `echo crontab "$@" >> ${CALLS}\nif [ "$1" = -l ]; then [ -f ${SB}/crontab ] && cat ${SB}/crontab || { echo 'no crontab for user' >&2; exit 1; }; elif [ "$1" = - ]; then cat > ${SB}/crontab; fi\n`);

const env = {
  HOME, PATH: safePath(SHIMS, path.join(HOME, '.local/bin')), LANG: 'C.UTF-8', SHELL: '/bin/sh', TERM: 'xterm-256color', TZ: 'Asia/Shanghai',
  XDG_STATE_HOME: path.join(HOME, '.local/state'), XDG_DATA_HOME: path.join(HOME, '.local/share'), XDG_CONFIG_HOME: path.join(HOME, '.config'),
  XDG_CACHE_HOME: path.join(HOME, '.cache'), XDG_RUNTIME_DIR: path.join(SB, 'run'), TMPDIR: path.join(SB, 'tmp'),
  ARGO_REHEARSAL_MARK: MARK,
};

const result = { variant: VARIANT, old: OLD, new: NEW, sandbox: SB, ports: { http: PORT, gateway: GATEWAY }, steps: [], checks: [] };
const save = () => fs.writeFileSync(path.join(OUT, 'result.json'), JSON.stringify(result, null, 2));
const step = (name) => { result.steps.push(name); console.log('\n== ' + name); save(); };
const note = (name, value) => { result[name] = value; save(); };
let failed = 0;
function check(name, ok, detail) {
  result.checks.push({ name, ok: !!ok, detail });
  if (!ok) failed++;
  console.log(ok ? 'PASS' : 'FAIL', name, ok ? '' : JSON.stringify(detail));
  save();
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, what, timeout = 30000) {
  const end = Date.now() + timeout;
  let last;
  while (Date.now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`timed out: ${what} (${JSON.stringify(last)})`);
}
const run = (exe, args, opts = {}) => {
  const r = spawnSync(exe, args, { env, encoding: 'utf8', timeout: 90000, ...opts });
  fs.appendFileSync(path.join(OUT, 'commands.log'), `$ ${exe} ${args.join(' ')}\n${r.stdout}${r.stderr}[exit ${r.status}]\n\n`);
  return r;
};
const lstat = (p) => { try { return fs.lstatSync(p); } catch { return null; } };
const readlink = (p) => { try { return fs.readlinkSync(p); } catch { return null; } };
const read = (p) => { try { return fs.readFileSync(p, 'utf8'); } catch { return ''; } };
const calls = () => read(CALLS);

// Every process of this sandbox, found by the marker in its environment:
// serve, supervisor, ptyd and the terminals, with the name they run under.
function procs() {
  const out = [];
  for (const p of fs.readdirSync('/proc').filter((n) => /^\d+$/.test(n))) {
    try {
      if (!fs.readFileSync(`/proc/${p}/environ`, 'utf8').split('\0').includes(`ARGO_REHEARSAL_MARK=${MARK}`)) continue;
      const cmd = fs.readFileSync(`/proc/${p}/cmdline`, 'utf8').split('\0').filter(Boolean);
      const stat = fs.readFileSync(`/proc/${p}/stat`, 'utf8');
      out.push({ pid: +p, start: stat.slice(stat.lastIndexOf(')') + 2).split(' ')[19], exe: path.basename(fs.readlinkSync(`/proc/${p}/exe`).replace(/ \(deleted\)$/, '')), cmd: cmd.slice(0, 4) });
    } catch { /* gone, or not ours to read */ }
  }
  return out.sort((a, b) => a.pid - b.pid);
}
// Whether any process of the machine has this in its command line (the terminals
// of a ptyd may not carry the marker of the environment).
function cmdlineExists(text) {
  for (const p of fs.readdirSync('/proc').filter((n) => /^\d+$/.test(n))) {
    try { if (fs.readFileSync(`/proc/${p}/cmdline`, 'utf8').split('\0').join(' ').includes(text)) return true; } catch { /* gone */ }
  }
  return false;
}
const daemon = (list, sub) => list.find((p) => ['argo', 'loomd'].includes(p.exe) && p.cmd[1] === sub);
const serveProc = (list) => list.find((p) => ['argo', 'loomd'].includes(p.exe) && p.cmd[1] === 'serve' && !p.cmd.includes('--daemon'));

let token = '';
async function api(method, route, body) {
  const r = await fetch(`http://127.0.0.1:${PORT}${route}`, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body), signal: AbortSignal.timeout(30000) });
  const text = await r.text();
  let json = null;
  try { json = text ? JSON.parse(text) : null; } catch { json = text; }
  return { status: r.status, body: json };
}
const waitHealthy = async (what) => {
  token = (await until(() => read(path.join(STATE, 'token')).trim(), 'token file')).trim();
  return until(async () => { const r = await api('GET', '/api/health'); return r.status === 200 ? r.body : false; }, what);
};

// ---- the terminals the user has -----------------------------------------------------------
const T1_FILE = path.join(SB, 't1.count'), T2_PID = path.join(SB, 't2.pid'), T2_LOG = path.join(SB, 't2.log');
const counter = () => { const [pid, n] = read(T1_FILE).trim().split(' '); return { pid: +pid, n: +n }; };
async function typeInto(id, text) {
  const r = await api('POST', `/api/terminals/${id}/input`, { data: text });
  return r.status === 200;
}
async function proveTerminals(label, t1, t2) {
  const before = counter();
  await until(() => counter().n > before.n + 3, `${label}: the counter terminal keeps writing`);
  const after = counter();
  const alive = (await api('GET', '/api/terminals')).body;
  check(`${label}: both terminals are listed as alive`, [t1, t2].every((t) => alive.some((x) => x.id === t && x.alive)), alive.map((x) => ({ id: x.id, alive: x.alive })));
  check(`${label}: the counter terminal is the same process and keeps counting`, after.pid === result.t1pid && after.n > before.n, { before, after, pid: result.t1pid });
  const word = `${label.replace(/\W+/g, '-')}-${Date.now()}`;
  check(`${label}: input reaches the interactive terminal`, await typeInto(t2, word + '\n') && await until(() => read(T2_LOG).split('\n').includes(word), 'typed line logged', 10000).then(() => true).catch(() => false), { log: read(T2_LOG) });
  check(`${label}: the interactive terminal is the same process`, +read(T2_PID) === result.t2pid, { now: read(T2_PID), was: result.t2pid });
}

let exitCode = 2;
try {
  // -- the old machine ---------------------------------------------------------------------------
  step('old version: install, autostart, serve');
  let r = run(OLD, ['install']);
  check('old install works', r.status === 0, r.stderr);
  check('old install made the loomd link and nothing else', !!readlink(OLD_LINK) && !lstat(LINK), { link: readlink(OLD_LINK) });
  r = run(OLD_LINK, ['autostart', 'enable']);
  check('old autostart enabled as loomd.service', r.status === 0 && fs.existsSync(path.join(UNIT_DIR, 'loomd.service')) && !fs.existsSync(path.join(UNIT_DIR, 'argo.service')), { out: r.stdout + r.stderr });
  r = run(OLD_LINK, ['serve', '--daemon', '--port', String(PORT)]);
  check('old serve --daemon starts', r.status === 0, r.stderr);
  const oldHealth = await waitHealthy('old serve health');
  note('oldVersion', { version: oldHealth.version, commit: oldHealth.commit });
  const oldProcs = procs();
  note('oldProcesses', oldProcs);
  check('old serve and supervisor run as loomd', serveProc(oldProcs)?.exe === 'loomd' && oldProcs.some((p) => p.exe === 'loomd' && p.cmd[1] === '_supervise'), oldProcs);

  step('the user\'s terminals');
  const repo = path.join(SB, 'repo');
  fs.mkdirSync(repo);
  spawnSync('git', ['init', '-q', repo], { env });
  const created = (await api('POST', '/api/projects', { name: 'rename', path: repo })).body;
  const ws = created.workspace.id;
  const start = async (title, argv) => {
    const r = await api('POST', '/api/terminals', { ws, cwd: repo, title, command: argv, cols: 100, rows: 30 });
    if (r.status !== 200) throw new Error(`terminal ${title}: ${r.status} ${JSON.stringify(r.body)}`);
    return r.body.id;
  };
  const t1 = await start('counter', ['/bin/sh', '-c', `n=0; while :; do n=$((n+1)); echo "$$ $n" > '${T1_FILE}.tmp'; mv '${T1_FILE}.tmp' '${T1_FILE}'; sleep 0.2; done`]);
  const t2 = await start('interactive', ['/bin/sh', '-c', `echo $$ > '${T2_PID}'; while IFS= read -r l; do echo "$l" >> '${T2_LOG}'; done`]);
  let t3 = null;
  if (VARIANT === 'agent-hook') {
    // what a running Claude is: a process whose command line (here) holds the old link path
    t3 = await start('agent with the old hook path', ['/bin/sh', '-c', `exec sleep 100000 # ${OLD_LINK} hook`]);
  }
  await until(() => counter().n > 2 && read(T2_PID), 'terminals running');
  result.t1pid = counter().pid;
  result.t2pid = +read(T2_PID);
  check('before: input reaches the interactive terminal', await typeInto(t2, 'before-upgrade\n') && await until(() => read(T2_LOG).includes('before-upgrade'), 'first line logged', 10000).then(() => true).catch(() => false), { log: read(T2_LOG) });
  const ptyd0 = daemon(procs(), 'ptyd');
  note('ptydBefore', ptyd0);
  check('ptyd runs as loomd', ptyd0?.exe === 'loomd', ptyd0);
  const serve0 = serveProc(procs());

  // -- the new install ----------------------------------------------------------------------------
  step('new binary: argo install');
  r = run(NEW, ['install']);
  check('new install succeeds with "ok <dir>" on stdout', r.status === 0 && /^ok \S+\n$/.test(r.stdout), { stdout: r.stdout, stderr: r.stderr });
  const dir = r.stdout.trim().split(' ')[1];
  note('installDir', dir);
  check('argo link points at <version>/argo', readlink(LINK) === path.join(dir, 'argo') && fs.existsSync(path.join(dir, 'argo')), { link: readlink(LINK) });
  check('argo-cli follows argo', readlink(CLI_ALIAS) === 'argo', { alias: readlink(CLI_ALIAS) });
  check('the old unit is gone and argo.service starts the argo link', !fs.existsSync(path.join(UNIT_DIR, 'loomd.service')) && read(path.join(UNIT_DIR, 'argo.service')).includes(`ExecStart=${LINK} serve --daemon`), { units: fs.readdirSync(UNIT_DIR) });
  check('systemctl was told: enable argo, stop + disable loomd', ['enable argo.service', 'stop loomd.service', 'disable loomd.service'].every((c) => calls().includes('systemctl --user ' + c)), calls());
  if (VARIANT === 'plain') {
    check('the old loomd link is removed', !lstat(OLD_LINK), { link: readlink(OLD_LINK) });
    check('the install says so', r.stderr.includes('已移除旧的 ' + OLD_LINK), r.stderr);
  } else {
    check('the old loomd link stays for the live agent and points at the new binary', readlink(OLD_LINK) === path.join(dir, 'argo'), { link: readlink(OLD_LINK) });
    check('the install says why', r.stderr.includes('暂时保留'), r.stderr);
  }
  check('the running old serve was not touched by the install', serveProc(procs())?.pid === serve0.pid, procs());

  // -- the restart ----------------------------------------------------------------------------------
  step('stop the old serve (new CLI), start the new one');
  r = run(LINK, ['stop']);
  check('argo stop stops a serve and supervisor that run as loomd', r.status === 0 && !serveProc(procs()) && !daemon(procs(), '_supervise'), { out: r.stdout + r.stderr, procs: procs() });
  const ptyd1 = daemon(procs(), 'ptyd');
  check('ptyd and its terminals survived the stop', ptyd1?.pid === ptyd0.pid && ptyd1.start === ptyd0.start, { ptyd0, ptyd1 });
  r = run(LINK, ['serve', '--daemon', '--port', String(PORT)]);
  check('argo serve --daemon starts', r.status === 0, r.stderr + r.stdout);
  const health = await waitHealthy('new serve health');
  const newVersion = JSON.parse(run(NEW, ['version', '--json']).stdout);
  check('the new serve reports the new version', health.version === newVersion.version && health.commit === newVersion.commit, { health: { version: health.version, commit: health.commit }, newVersion });
  const after = procs();
  note('newProcesses', after);
  check('serve and supervisor now run as argo', serveProc(after)?.exe === 'argo' && after.some((p) => p.exe === 'argo' && p.cmd[1] === '_supervise'), after);
  const ptyd2 = daemon(after, 'ptyd');
  check('ptyd is the same process (and keeps its loomd name until its terminals end)', ptyd2?.pid === ptyd0.pid && ptyd2.start === ptyd0.start && ptyd2.exe === 'loomd', ptyd2);
  await proveTerminals('after the upgrade', t1, t2);

  step('the commands');
  r = run(CLI_ALIAS, ['version', '--json']);
  check('argo-cli works through the alias', r.status === 0 && JSON.parse(r.stdout).version === newVersion.version, r.stderr);
  r = run(LINK, ['status', '--json']);
  const status = r.status === 0 ? JSON.parse(r.stdout) : {};
  check('argo status verifies serve, supervisor and the old-named ptyd', status.serve?.verified && status.supervisor?.verified && status.ptyd?.verified !== false, status);
  check('nothing under the old names is installed', !fs.existsSync(path.join(UNIT_DIR, 'loomd.service')) && (VARIANT === 'agent-hook' || !lstat(OLD_LINK)), { link: readlink(OLD_LINK) });

  if (VARIANT === 'agent-hook') {
    step('the agent ends, the next install retires the old link');
    check('the old link still resolves for the live agent', fs.existsSync(OLD_LINK) && fs.realpathSync(OLD_LINK) === fs.realpathSync(LINK), { old: readlink(OLD_LINK) });
    const del = await api('DELETE', `/api/terminals/${t3}`);
    check('the agent terminal ends', del.status === 200 || del.status === 204, del);
    await until(() => !cmdlineExists(`sleep 100000 # ${OLD_LINK}`), 'agent terminal process gone', 15000);
    r = run(NEW, ['install']);
    check('the install after it removes the old link', r.status === 0 && !lstat(OLD_LINK) && r.stderr.includes('已移除旧的 ' + OLD_LINK), { stderr: r.stderr, link: readlink(OLD_LINK) });
    await proveTerminals('after the old link went', t1, t2);
  }

  step('uninstall lists the new names (dry run)');
  r = run(LINK, ['uninstall', '--dry-run'], { input: 'no\n' });
  check('uninstall --dry-run lists argo.service and the argo link, not loomd', r.status === 0 && r.stdout.includes('~/.local/bin/argo') && !/loomd\.service/.test(r.stdout), r.stdout.slice(0, 1500));
  exitCode = failed ? 1 : 0;
} catch (e) {
  console.error(e.stack);
  note('fatal', e.stack);
  exitCode = 2;
} finally {
  step('cleanup: stop the sandbox daemon, end what is left');
  run(fs.existsSync(LINK) ? LINK : OLD_LINK, ['stop']);
  for (const p of procs()) { try { process.kill(p.pid, 'SIGKILL'); } catch { /* gone */ } }
  note('exitCode', exitCode);
  console.log(`\n${result.checks.length - failed} passed, ${failed} failed; evidence in ${OUT}`);
  process.exit(exitCode);
}
