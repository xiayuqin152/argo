// The PATH of a process an e2e fixture starts (loomd, a terminal, a fake CLI).
//
// A fixture that spells its PATH ":/usr/bin:/bin", or appends process.env.PATH,
// lets a fake it forgot to write fall through to whatever agent CLI the machine
// has installed there (/usr/bin/claude) and spend the developer's quota. A
// fixture takes its PATH from safePath(): its own directories first, then one
// directory of links to the system tools that holds no agent CLI. The Go tests
// do the same through testisolate.Path (internal/testisolate/agentcli.go).
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { execFileSync } from 'node:child_process';

// The commands of the public agent catalog (internal/agent/providers/registry.go);
// internal/testisolate/agentcli_test.go keeps the Go copy equal to the catalog
// and web/dev/test/safe-path.test.mjs keeps this copy equal to the Go one.
export const AGENT_CLIS = ['claude', 'codex', 'gemini', 'opencode', 'cursor-agent', 'amp', 'qwen', 'copilot', 'kimi', 'crush', 'goose', 'aider', 'droid', 'kiro-cli', 'agy'];

export const SYSTEM_DIRS = ['/usr/local/sbin', '/usr/local/bin', '/usr/sbin', '/usr/bin', '/sbin', '/bin'];

export const SYSTEM_TOOLS = `
Xvfb ar as awk base64 basename bash bzip2 c++ cat cc chmod cmp cp curl cut
date dd df diff dirname du echo env false file find fish flock free g++ gcc getconf git
go gofmt grep gzip head hostname id jq kill ld ln locale ls make mkdir mkfifo mktemp
mv netstat node nodejs nproc od perl pgrep pkill printf ps pwd python python3
ranlib readlink realpath rm rmdir sed seq setsid sh sha256sum shasum sleep sort ss ssh stat stty tar
tee test timeout top touch tr true tty uname uniq unshare unzip wc which who xargs xz yes zip zsh
`.trim().split(/\s+/);

const originalPath = process.env.PATH || '';
const originalHome = os.homedir();
const originalArgoBuildHome = process.env.ARGO_BUILD_HOME || path.join(originalHome, '.local/share/argo-build');

// The variables an agent CLI or terminal multiplexer takes its account,
// gateway, socket, or configuration directory from. Importing this module
// drops them from process.env, so a fixture that builds its environment from
// `...process.env` never hands a real account or live herdr-core socket to the
// daemon it starts (the Go tests do the same in testisolate.Main).
export const AGENT_ENV = /^(ANTHROPIC_|OPENAI_|CLAUDE|CODEX_|GEMINI_|KIMI_|HERDR_|HC_(?!LAUNCHD_DIRECT$))|(_API_KEY|_TOKEN|_SECRET|_PASSWORD|_CREDENTIALS|_BASE_URL)$|^API_KEY$/i;
for (const key of Object.keys(process.env)) if (AGENT_ENV.test(key)) delete process.env[key];
process.env.HC_LAUNCHD_DIRECT = '1';

const real = (p) => { try { return fs.realpathSync(p); } catch { return null; } };

function inside(dir, p) {
  if (!dir || dir === path.sep) return false;
  const rel = path.relative(dir, p);
  return rel === '' || (!rel.startsWith('..' + path.sep) && rel !== '..' && !path.isAbsolute(rel));
}

// goDir is the directory of the go command on pathList, or ''.
export function goDir(pathList = originalPath) {
  for (const d of pathList.split(path.delimiter)) {
    if (d && path.isAbsolute(d)) {
      const target = real(path.join(d, 'go'));
      if (target) return path.dirname(target);
    }
  }
  return '';
}

// toolEntries lists [name, source] for every executable in dirs (the first
// directory that has a name wins) except agent CLIs and anything that resolves
// into home, then go and gofmt from goBin.
export function toolEntries(dirs, goBin, home) {
  const skip = new Set(AGENT_CLIS);
  const realHome = real(home) || home;
  const out = new Map();
  const add = (dir, name) => {
    if (skip.has(name) || !SYSTEM_TOOLS.includes(name) || out.has(name)) return;
    const src = path.join(dir, name);
    const target = real(src);
    if (!target || inside(realHome, target) || skip.has(path.basename(target))) return;
    out.set(name, target);
  };
  for (const dir of dirs) {
    let names;
    try { names = fs.readdirSync(dir, { withFileTypes: true }); } catch { continue; }
    for (const e of names) if (!e.isDirectory()) add(dir, e.name);
  }
  if (goBin) for (const name of ['go', 'gofmt']) if (fs.existsSync(path.join(goBin, name))) add(goBin, name);
  return out;
}

// buildToolDir fills dst with a link per entry.
export function buildToolDir(dst, entries) {
  fs.mkdirSync(dst, { recursive: true, mode: 0o700 });
  for (const [name, src] of entries) fs.symlinkSync(src, path.join(dst, name));
}

let cached;

// A fresh, process-private directory cannot inherit extra executables from a
// previous run. Construct it completely before returning it; errors propagate.
export function toolDir() {
  if (cached) return cached;
  const entries = toolEntries(SYSTEM_DIRS, goDir(), originalHome);
  // Runner helpers can be killed before they create a lifecycle of their
  // own. Their tools must already lie inside the existing watcher boundary.
  const scoped = process.env.ARGO_E2E_RESOURCE_WATCHER || process.env.ARGO_E2E_SUITE_ROOT;
  let parent = os.tmpdir();
  if (scoped) {
    const stat = fs.statSync(scoped), absolute = path.resolve(scoped);
    if (fs.realpathSync(scoped) !== absolute || !absolute.startsWith(fs.realpathSync(os.tmpdir()) + path.sep) || stat.uid !== process.getuid() || !stat.isDirectory() || (stat.mode & 0o077)) throw new Error('fixture tools require an owned private watcher root');
    parent = absolute;
  }
  const dir = fs.mkdtempSync(path.join(parent, 'argo-e2e-tools-'));
  try {
    buildToolDir(dir, entries);
  } catch (err) {
    fs.rmSync(dir, { recursive: true, force: true });
    throw err;
  }
  process.once('exit', () => fs.rmSync(dir, { recursive: true, force: true }));
  cached = dir;
  return dir;
}

// safePath is the PATH for a fixture's process: dirs first, then the system tools.
export function safePath(...dirs) {
  for (const dir of dirs) {
    if (!dir || !path.isAbsolute(dir) || SYSTEM_DIRS.some((system) => (real(system) || system) === (real(dir) || dir))) {
      throw new Error(`safePath requires a fixture directory, received: ${dir}`);
    }
  }
  return [...dirs, toolDir()].join(path.delimiter);
}

// A new fixture is safe even when it spawns with the default environment.
process.env.PATH = safePath();

// ripgrep installs under home, so it is no system tool of a fixture's PATH. A
// daemon that finds none downloads one (serve's dependency install): a real
// network request, and a conversation search that races it answers 503. A
// fixture whose daemon searches hands it the developer's rg with
// provideRipgrep(home), where the daemon looks after PATH (~/.local/bin/rg):
// a stub in the fixture's private home, never a link.
export function hostRipgrep(pathList = originalPath, home = originalHome) {
  for (const dir of [...pathList.split(path.delimiter), path.join(home, '.local/bin')]) {
    if (!dir || !path.isAbsolute(dir)) continue;
    const p = path.join(dir, 'rg');
    try { fs.accessSync(p, fs.constants.X_OK); if (fs.statSync(p).isFile()) return p; } catch { /* next */ }
  }
  return '';
}

// A wrapper passes the one resolved executable through LOOM_TEST_RG (the
// Go fixtures use the same handoff). Do not recover a stripped parent PATH
// or fall back to another executable when an explicit dependency is empty.
export function provideRipgrep(home, rg = process.env.LOOM_TEST_RG ?? hostRipgrep()) {
  if (!rg) throw new Error('需要 ripgrep（rg）：PATH 和 ~/.local/bin/rg 里都没有。运行 `argo setup`（或 `argo rg`）安装，然后重试');
  const stub = path.join(home, '.local/bin/rg');
  fs.mkdirSync(path.dirname(stub), { recursive: true, mode: 0o700 });
  fs.writeFileSync(stub, `#!/bin/sh\nexec '${rg.replaceAll("'", "'\\''")}' "$@"\n`, { mode: 0o755 });
  return stub;
}

function herdrCoreTargetName() {
  const osPart = process.platform === 'linux' ? 'linux' : process.platform === 'darwin' ? 'macos' : '';
  const archPart = process.arch === 'x64' ? 'x86_64' : process.arch === 'arm64' ? 'aarch64' : '';
  return osPart && archPart ? `${osPart}-${archPart}` : '';
}

// hostHerdrCore resolves the host herdr-core executable or cached 0.1.22 tarball
// before HOME/PATH are isolated, matching testisolate.Main's lookup order.
export function hostHerdrCore(pathList = originalPath, home = originalHome, buildHome = originalArgoBuildHome) {
  const candidates = [
    ...pathList.split(path.delimiter).filter((d) => d && path.isAbsolute(d)).map((d) => path.join(d, 'herdr-core')),
    home ? path.join(home, '.local/bin/herdr-core') : '',
    process.platform === 'darwin' && home ? path.join(home, '.local/share/herdr-core/active/Herdr Core.app/Contents/MacOS/herdr-core') : '',
  ];
  for (const p of candidates) {
    if (!p) continue;
    try { fs.accessSync(p, fs.constants.X_OK); if (fs.statSync(p).isFile()) return p; } catch { /* next */ }
  }
  const target = herdrCoreTargetName();
  if (target && buildHome) {
    const tarball = path.join(buildHome, 'downloads', `herdr-core-0.1.22-${target}.tar.gz`);
    try { if (fs.statSync(tarball).isFile()) return tarball; } catch { /* none */ }
  }
  return '';
}

// stageHerdrCoreSeed copies (never links) the resolved host herdr-core into
// dstDir/herdr-core so isolated e2e daemons can start private owned instances.
export function stageHerdrCoreSeed(dstDir, source = process.env.LOOM_TEST_HERDR_CORE ?? hostHerdrCore()) {
  if (!source) return '';
  fs.mkdirSync(dstDir, { recursive: true, mode: 0o700 });
  const dst = path.join(dstDir, 'herdr-core');
  if (path.resolve(source) === path.resolve(dst) && fs.existsSync(dst)) return dst;
  if (source.endsWith('.tar.gz') || source.endsWith('.tgz')) {
    const tmp = fs.mkdtempSync(path.join(dstDir, '.hc-extract-'));
    try {
      const tarBin = path.join(toolDir(), 'tar');
      execFileSync(fs.existsSync(tarBin) ? tarBin : 'tar', ['-xzf', source, '-C', tmp]);
      const extracted = [
        path.join(tmp, 'herdr-core'),
        path.join(tmp, 'Herdr Core.app/Contents/MacOS/herdr-core'),
      ].find((p) => fs.existsSync(p));
      if (!extracted) throw new Error(`herdr-core binary missing from ${source}`);
      fs.copyFileSync(extracted, dst + '.tmp');
      fs.chmodSync(dst + '.tmp', 0o755);
      fs.renameSync(dst + '.tmp', dst);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
    return dst;
  }
  fs.copyFileSync(source, dst + '.tmp');
  fs.chmodSync(dst + '.tmp', 0o755);
  fs.renameSync(dst + '.tmp', dst);
  return dst;
}