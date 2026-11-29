// Shared argument and binary resolution for the web/dev e2e scripts.
//
// The suite has one interface:
//   node web/dev/e2e-<name>.mjs [--loomd <path>] [--shots <dir>] [--keep]
// LOOM_CHROME names the Chromium executable. Without --loomd a script builds
// this worktree's loomd once; run-e2e.sh builds it once for the whole run and
// passes it down, so a suite does not rebuild per script.
import { execFileSync, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import { writeLangpackFixture } from './vscode-langpack-fixture.mjs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
// Importing it drops the agent CLIs' accounts from process.env (see safe-path.mjs).
import './safe-path.mjs';
import { testRunMarker, ownedTempDir, registerPath, trackTestEnv } from './test-resources.mjs';
export { recordOwned, killOwned, stopOwned, trackTestEnv, disposeAll, finishResources } from './test-resources.mjs';

export const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');

// opt returns the value after name, or fallback when the flag is absent.
export function opt(argv, name, fallback = null) {
  const at = argv.indexOf(name);
  return at >= 0 && at + 1 < argv.length ? argv[at + 1] : fallback;
}

export function flag(argv, name) {
  return argv.includes(name);
}

// shotsDir resolves --shots (or the script's default) and creates it.
export function shotsDir(argv, fallback) {
  const dir = path.resolve(opt(argv, '--shots', fallback));
  fs.mkdirSync(dir, { recursive: true });
  return dir;
}

const CHROME_CANDIDATES = (home) => [
  path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell'),
  path.join(home, '.cache/ms-playwright/chromium-1248/chrome-linux64/chrome'),
];

// runMarker returns the harness's ARGO_E2E_RUN entry for a script that builds
// its own environment from scratch. Children stay discoverable by the
// post-run /proc scan and by run-e2e.sh's signal cleanup. A standalone run
// gets the same private marker and lifeline watcher.
export function runMarker() { return testRunMarker(); }

// chromePath reads LOOM_CHROME (falling back to the local Playwright install).
export function chromePath() {
  const home = process.env.HOME || os.homedir();
  const found = process.env.LOOM_CHROME || CHROME_CANDIDATES(home).find((c) => fs.existsSync(c));
  if (!found || !fs.existsSync(found)) {
    throw new Error('LOOM_CHROME 必须指向 Chromium 可执行文件（或安装到 Playwright 默认路径）');
  }
  return found;
}

// installVSCode installs the pinned openvscode-server release into the
// script's private XDG data dir, so /api/health reports vscode:true and the
// editor iframe path runs without touching a user installation.
//
// Offline (no marketplace access and no cached language pack VSIX):
// LOOM_VSCODE_DATA_SEED=<dir> names a tree laid out like XDG_DATA_HOME with
// loom/vscode/<pinned release> and loom/vscode-data/extensions/<pinned zh-hans
// pack> (e.g. a read-only copy of a real install); it is copied (not linked,
// so the run cannot change the seed) instead of installing.
export function installVSCode(binary, env, tarball = process.env.LOOM_VSCODE_TARBALL || '/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz') {
  const seed = process.env.LOOM_VSCODE_DATA_SEED;
  if (seed) {
    const data = path.join(env.XDG_DATA_HOME, 'loom');
    fs.mkdirSync(path.join(data, 'vscode-data', 'extensions'), { recursive: true, mode: 0o700 });
    fs.cpSync(path.join(seed, 'loom', 'vscode'), path.join(data, 'vscode'), { recursive: true, verbatimSymlinks: true });
    for (const name of fs.readdirSync(path.join(seed, 'loom', 'vscode-data', 'extensions')).filter((n) => n.startsWith('ms-ceintl.vscode-language-pack-zh-hans-'))) {
      fs.cpSync(path.join(seed, 'loom', 'vscode-data', 'extensions', name), path.join(data, 'vscode-data', 'extensions', name), { recursive: true });
    }
    return seed;
  }
  if (!tarball || !fs.existsSync(tarball)) throw new Error('缺少 openvscode-server tarball：' + (tarball || '未设置 LOOM_VSCODE_TARBALL'));
  // loomd vscode install also installs the pinned zh-hans language pack. Use
  // the already verified VSIX from the real user cache when present, so the
  // test does not depend on marketplace network access.
  const downloads = env.XDG_CACHE_HOME ? path.join(env.XDG_CACHE_HOME, 'loom', 'downloads') : '';
  const source = process.env.LOOM_VSCODE_LANGPACK_VSIX || path.join(os.userInfo().homedir, '.cache/loom/downloads/vspackage');
  if (downloads && fs.existsSync(source)) {
    fs.mkdirSync(downloads, { recursive: true, mode: 0o700 });
    const dest = path.join(downloads, 'vspackage');
    if (!fs.existsSync(dest)) fs.copyFileSync(source, dest);
  }
  // Without that VSIX, a private fixture pack in the run's data dir lets
  // `vscode install` find the pinned pack in place instead of downloading.
  if (!(downloads && fs.existsSync(path.join(downloads, 'vspackage')))) {
    writeLangpackFixture(path.join(env.XDG_DATA_HOME, 'loom', 'vscode-data', 'extensions'));
  }
  const r = spawnSync(binary, ['vscode', 'install', '--tarball', tarball], { env, encoding: 'utf8', timeout: 120000 });
  if (r.status !== 0) throw new Error('argo vscode install 失败：' + (r.stderr || r.stdout || ('exit ' + r.status)));
  return tarball;
}

// loomdBinary returns the --loomd path, or builds this worktree's loomd into
// dir (default: a per-run temporary directory).
//
// This is the only supported way for a web/dev script to obtain loomd:
// run-e2e.sh builds it once and passes --loomd down, so a suite never rebuilds
// per script. The fallback build must keep -buildvcs=false because a checkout
// under /tmp (a detached worktree) cannot read the main repository's git data,
// and VCS stamping would fail with `exit status 128`. test/e2e-loomd-build-guard
// rejects a direct `go build ./cmd/loomd` in any other script.
export function loomdBinary(argv, dir) {
  const given = opt(argv, '--loomd');
  if (argv.includes('--loomd') && !given) throw new Error('--loomd 需要 <path>');
  if (given) {
    const binary = path.resolve(given);
    if (!fs.existsSync(binary)) throw new Error('--loomd 文件不存在：' + binary);
    return fs.realpathSync(binary);
  }
  dir ||= ownedTempDir('loom-e2e-bin-');
  registerPath(dir);
  fs.mkdirSync(dir, { recursive: true });
  return buildLoomd(REPO, path.join(dir, 'argo'));
}

// releasedLoomd builds loomd as it was at a released revision (`git archive`
// of this repository), for version-skew tests that need the old daemon itself.
export function releasedLoomd(rev, dir) {
  registerPath(dir);
  const env = buildEnvironment();
  const src = path.join(dir, 'src-' + rev);
  fs.mkdirSync(src, { recursive: true });
  execFileSync('sh', ['-c', 'git -C "$1" archive "$2" | tar -x -C "$3"', 'sh', REPO, rev, src], { env });
  return buildLoomd(src, path.join(dir, 'Argo-' + rev));
}

function buildEnvironment() {
  const root = ownedTempDir('build-env-');
  // Resolve the caller's existing module cache before replacing HOME. It is
  // an input/cache shared by Go builds, never a disposable fixture path.
  const go = fs.existsSync('/usr/local/go/bin/go') ? '/usr/local/go/bin/go' : 'go';
  const moduleCache = process.env.GOMODCACHE || execFileSync(go, ['env', 'GOMODCACHE'], { env: process.env, encoding: 'utf8' }).trim();
  const env = { ...process.env, HOME: path.join(root, 'home'), XDG_CONFIG_HOME: path.join(root, 'config'), XDG_CACHE_HOME: path.join(root, 'cache'), XDG_STATE_HOME: path.join(root, 'state'), XDG_DATA_HOME: path.join(root, 'data'), XDG_RUNTIME_DIR: path.join(root, 'run'), GOMODCACHE: moduleCache, GOTOOLCHAIN: 'local', GOFLAGS: '-mod=mod -buildvcs=false -p=2', GOPROXY: 'off' };
  trackTestEnv(env, { root });
  for (const key of ['HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_STATE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR']) fs.mkdirSync(env[key], { recursive: true, mode: 0o700 });
  return env;
}

function buildLoomd(cwd, binary) {
  const env = buildEnvironment();
  const go = fs.existsSync('/usr/local/go/bin/go') ? '/usr/local/go/bin/go' : 'go';
  try {
    execFileSync(go, ['build', '-o', binary, './cmd/loomd'], {
      cwd, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'],
      env,
    });
  } catch (e) {
    throw new Error(`go build ./cmd/loomd 失败（${cwd}）：` + String(e.stderr || e.message));
  }
  return binary;
}

// taskFixtureConfig is the config.json of a private loomd whose script starts
// background tasks, scheduled runs, races or checks.
//
// Admission holds a new task while the host's sampled CPU or memory is at
// tasks.maxCPU / tasks.maxMem (75% / 50% by default), so on a busy development
// machine the fixture's tasks queue and the script fails for reasons that have
// nothing to do with the feature under test. These two limits are always on in
// loomd (0 is refused as a config error), so 1 (100%) is the loosest value; Go
// e2e fixtures use the same. A script that tests admission itself sets its own
// tasks.maxCPU / tasks.maxMem and they win over these.
export function taskFixtureConfig(config) {
  return { ...config, tasks: { maxCPU: 1, maxMem: 1, ...config.tasks } };
}

// hostCounters reads the host's cumulative CPU time and used memory (Linux
// /proc, the counters loomd's admission samples too), or null where there is
// no /proc. hostBusy is the CPU busy percentage between two readings: a
// latency assertion on a shared machine compares itself with the budget only
// when the host was quiet while it measured, and says so when it was not.
export function hostCounters() {
  try {
    const cpu = fs.readFileSync('/proc/stat', 'utf8').split('\n', 1)[0].trim().split(/\s+/).slice(1, 9).map(Number);
    const mem = {};
    for (const line of fs.readFileSync('/proc/meminfo', 'utf8').split('\n')) {
      const [key, value] = line.split(/:\s+/);
      if (value) mem[key] = parseInt(value, 10);
    }
    if (cpu.length < 8 || cpu.some(Number.isNaN) || !(mem.MemTotal > 0) || !(mem.MemAvailable >= 0)) return null;
    return { total: cpu.reduce((a, b) => a + b, 0), idle: cpu[3] + cpu[4], memUsedPercent: 100 * (1 - mem.MemAvailable / mem.MemTotal) };
  } catch {
    return null;
  }
}

export function hostBusy(from, to) {
  if (!from || !to || to.total <= from.total) return null;
  return 100 * (1 - (to.idle - from.idle) / (to.total - from.total));
}

// fakeCLI pins a fake CLI shell script to the loomd under test: it puts
// LOOMD=<absolute path> right after the shebang and the script exits 97
// unless that file is executable. Fakes call `"$LOOMD" hook`, never a
// `loomd` looked up on PATH, which outside the sandbox is the user's live
// install.
export function fakeCLI(loomd, script) {
  if (!loomd || !path.isAbsolute(loomd)) throw new Error('fake CLI 需要 Argo 的绝对路径，收到：' + loomd);
  const nl = script.indexOf('\n');
  if (!script.startsWith('#!') || nl < 0) throw new Error('fake CLI 脚本需要以 #! 开头');
  const quoted = "'" + loomd.replaceAll("'", "'\\''") + "'";
  return script.slice(0, nl + 1) +
    `LOOMD=${quoted}\n[ -x "$LOOMD" ] || { echo "fake CLI：Argo 不可执行：$LOOMD" >&2; exit 97; }\n` +
    script.slice(nl + 1);
}
