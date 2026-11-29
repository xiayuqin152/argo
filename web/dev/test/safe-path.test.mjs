import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { AGENT_CLIS, AGENT_ENV, SYSTEM_DIRS, SYSTEM_TOOLS, buildToolDir, hostRipgrep, provideRipgrep, safePath, toolDir, toolEntries } from '../safe-path.mjs';

const REPO = path.resolve(path.dirname(new URL(import.meta.url).pathname), '../../..');
const exe = (p) => { fs.mkdirSync(path.dirname(p), { recursive: true }); fs.writeFileSync(p, '#!/bin/sh\nexit 0\n', { mode: 0o755 }); };

test('the fixture tool directory keeps system tools and no agent CLI', () => {
  const base = fs.mkdtempSync(path.join(os.tmpdir(), 'safe-path-'));
  const first = path.join(base, 'usr/bin'), second = path.join(base, 'bin'), goBin = path.join(base, 'go/bin'), home = path.join(base, 'home');
  for (const name of ['git', 'sh', 'ssh', 'cat', 'claude', 'codex', 'aider', 'unknown-agent']) exe(path.join(first, name));
  exe(path.join(second, 'cat'));
  exe(path.join(second, 'sleep'));
  fs.symlinkSync(path.join(first, 'claude'), path.join(first, 'perl'));
  // A wrapper the user keeps under home and links into a system directory is no system tool.
  exe(path.join(home, '.local/bin/my-wrapper'));
  fs.symlinkSync(path.join(home, '.local/bin/my-wrapper'), path.join(first, 'my-wrapper'));
  for (const name of ['go', 'gofmt', 'claude']) exe(path.join(goBin, name));
  // ripgrep installs under home: not a system tool either.
  exe(path.join(home, '.local/bin/rg'));
  const entries = toolEntries([first, path.join(base, 'missing'), second], goBin, home);
  assert.deepEqual([...entries.keys()].sort(), ['cat', 'git', 'go', 'gofmt', 'sh', 'sleep', 'ssh']);
  assert.equal(entries.get('cat'), path.join(first, 'cat'));
  const dst = path.join(base, 'tools');
  buildToolDir(dst, entries);
  assert.deepEqual(fs.readdirSync(dst).sort(), ['cat', 'git', 'go', 'gofmt', 'sh', 'sleep', 'ssh']);
});

test('import isolates default subprocess PATH even when a fixture forgets safePath', (t) => {
  const base = fs.mkdtempSync(path.join(os.tmpdir(), 'safe-path-default-'));
  t.after(() => fs.rmSync(base, { recursive: true, force: true }));
  const installed = path.join(base, 'installed');
  exe(path.join(installed, 'claude'));
  const result = spawnSync(process.execPath, ['--input-type=module', '-e', `
    import assert from 'node:assert/strict';
    import { spawnSync } from 'node:child_process';
    await import(${JSON.stringify(new URL('../safe-path.mjs', import.meta.url).href)});
    const result = spawnSync('claude', ['--version']);
    assert.equal(result.error?.code, 'ENOENT', 'a missing fake fell through to an installed CLI');
    assert.equal(process.env.ANTHROPIC_API_KEY, undefined);
  `], { env: { ...process.env, PATH: installed, HOME: base, ANTHROPIC_API_KEY: 'fake-account' }, encoding: 'utf8', timeout: 15000 });
  assert.equal(result.status, 0, result.stderr || String(result.error));
});

test('tool directories are private to a process and removed at exit', () => {
  const result = spawnSync(process.execPath, ['--input-type=module', '-e', `
    const { toolDir } = await import(${JSON.stringify(new URL('../safe-path.mjs', import.meta.url).href)});
    console.log(toolDir());
  `], { encoding: 'utf8', timeout: 15000 });
  assert.equal(result.status, 0, result.stderr || String(result.error));
  const childTools = result.stdout.trim();
  assert.notEqual(childTools, toolDir());
  assert.equal(fs.existsSync(childTools), false, 'a shared writable tool directory survived its process');
});

test('safePath puts the fixture first and never reaches an installed agent CLI', () => {
  const p = safePath('/fixture/bin', '/other');
  assert.equal(p, `/fixture/bin:/other:${toolDir()}`);
  for (const name of AGENT_CLIS) assert.equal(fs.existsSync(path.join(toolDir(), name)), false, `${name} is reachable`);
  assert.equal(fs.existsSync(path.join(toolDir(), 'sh')), true);
  for (const dir of ['', '.', ...SYSTEM_DIRS]) assert.throws(() => safePath(dir), /requires a fixture directory/);
});

test('safePath can enumerate the installed system locales', (t) => {
  const systemLocale = SYSTEM_DIRS.map((dir) => path.join(dir, 'locale')).find((candidate) => {
    try { fs.accessSync(candidate, fs.constants.X_OK); return fs.statSync(candidate).isFile(); } catch { return false; }
  });
  if (!systemLocale) return t.skip('no system locale command installed');
  const options = { env: { PATH: safePath(), LC_ALL: 'C' }, encoding: 'utf8', timeout: 4000 };
  const expected = spawnSync(systemLocale, ['-a'], options);
  assert.equal(expected.status, 0, expected.stderr || String(expected.error));
  const actual = spawnSync('locale', ['-a'], options);
  assert.equal(actual.status, 0, `isolated PATH lost the system locale command: ${actual.stderr || actual.error}`);
  assert.equal(actual.stdout, expected.stdout);
  assert.ok(fs.existsSync(path.join(toolDir(), 'locale')));
});

test('a daemon home gets the developer ripgrep as a stub, never a link', () => {
  const base = fs.mkdtempSync(path.join(os.tmpdir(), 'safe-path-rg-'));
  const dev = path.join(base, 'dev/home/.local/bin'), other = path.join(base, 'other');
  exe(path.join(dev, 'rg'));
  fs.mkdirSync(other);
  // PATH first, then ~/.local/bin; a relative entry is not searched.
  assert.equal(hostRipgrep(['rel', other].join(path.delimiter), path.join(base, 'dev/home')), path.join(dev, 'rg'));
  exe(path.join(other, 'rg'));
  assert.equal(hostRipgrep(other, path.join(base, 'dev/home')), path.join(other, 'rg'));
  assert.equal(hostRipgrep(path.join(base, 'missing'), path.join(base, 'nohome')), '');
  const home = path.join(base, 'fixture-home');
  const stub = provideRipgrep(home, path.join(dev, 'it\'s rg'));
  assert.equal(stub, path.join(home, '.local/bin/rg'));
  assert.equal(fs.lstatSync(stub).isSymbolicLink(), false);
  assert.ok(fs.statSync(stub).mode & 0o111);
  assert.equal(fs.readFileSync(stub, 'utf8'), `#!/bin/sh\nexec '${path.join(dev, "it'\\''s rg")}' "$@"\n`);
  assert.throws(() => provideRipgrep(home, ''), /需要 ripgrep/);
});

test('two nested appearance wrappers hand down only the precise ripgrep dependency', (t) => {
  const base = fs.mkdtempSync(path.join(os.tmpdir(), 'nested-rg-'));
  t.after(() => fs.rmSync(base, { recursive: true, force: true }));
  const dependencyBin = path.join(base, "dependency's bin");
  const rg = path.join(dependencyBin, 'rg');
  fs.mkdirSync(dependencyBin);
  fs.writeFileSync(rg, '#!/bin/sh\nprintf "private-rg %s\\n" "$1"\n', { mode: 0o700 });
  exe(path.join(dependencyBin, 'claude'));
  for (const name of ['safe-path.mjs', 'e2e-appearance-features.mjs']) {
    fs.copyFileSync(path.join(REPO, 'web/dev', name), path.join(base, name));
  }
  // Exercise the real wrapper bytes. Only argument/binary setup and its
  // child scenario are fakes; no daemon or browser is needed by this check.
  fs.writeFileSync(path.join(base, 'e2e-args.mjs'), `
    import fs from 'node:fs';
    import './safe-path.mjs';
    export const opt = (args, key, fallback = null) => args.includes(key) ? args[args.indexOf(key) + 1] : fallback;
    export const loomdBinary = () => process.execPath;
    export const shotsDir = (args) => { const dir = opt(args, '--shots'); fs.mkdirSync(dir, { recursive: true }); return dir; };
  `);
  fs.writeFileSync(path.join(base, 'e2e-session-vault.mjs'), `
    import assert from 'node:assert/strict';
    import fs from 'node:fs';
    import path from 'node:path';
    import { spawnSync } from 'node:child_process';
    import { provideRipgrep, toolDir } from './safe-path.mjs';
    const depth = Number(process.env.FIXTURE_DEPTH);
    assert.equal(process.env.LOOM_TEST_RG, process.env.FIXTURE_RG, 'nested wrapper lost the precise ripgrep dependency');
    assert.equal(fs.existsSync(path.join(toolDir(), 'rg')), false, 'rg entered the general tool whitelist');
    for (const command of ['rg', 'claude']) {
      assert.equal(spawnSync(command, ['--version']).error?.code, 'ENOENT', command + ' escaped onto PATH');
    }
    const home = path.join(process.env.FIXTURE_ROOT, 'home-' + depth);
    const stub = provideRipgrep(home);
    assert.equal(fs.lstatSync(stub).isSymbolicLink(), false);
    const result = spawnSync(stub, ['--version'], { encoding: 'utf8' });
    assert.equal(result.status, 0, result.stderr || String(result.error));
    assert.equal(result.stdout, 'private-rg --version\\n');
    console.log('precise dependency at depth=' + depth);
    if (depth > 1) {
      const nested = spawnSync(process.execPath, [path.join(process.env.FIXTURE_ROOT, 'e2e-appearance-features.mjs'), '--only', '^e2e-session-vault\\\\.mjs$', '--shots', path.join(process.env.FIXTURE_ROOT, 'shots-' + depth)], {
        env: { ...process.env, FIXTURE_DEPTH: String(depth - 1) }, encoding: 'utf8', timeout: 15000,
      });
      process.stdout.write(nested.stdout || '');
      assert.equal(nested.status, 0, nested.stderr || String(nested.error));
    }
  `);
  const env = { ...process.env, HOME: path.join(base, 'caller-home'), PATH: safePath(dependencyBin), FIXTURE_ROOT: base, FIXTURE_RG: rg, FIXTURE_DEPTH: '2' };
  delete env.LOOM_TEST_RG;
  const result = spawnSync(process.execPath, [path.join(base, 'e2e-appearance-features.mjs'), '--only', '^e2e-session-vault\\.mjs$', '--shots', path.join(base, 'shots')], { env, encoding: 'utf8', timeout: 30000 });
  assert.equal(result.status, 0, `nested dependency handoff failed:\n${result.stdout}\n${result.stderr || result.error}`);
  assert.match(result.stdout, /precise dependency at depth=2/);
  assert.match(result.stdout, /precise dependency at depth=1/);
});

test('an explicitly unavailable ripgrep dependency never falls back to the caller PATH', (t) => {
  const base = fs.mkdtempSync(path.join(os.tmpdir(), 'explicit-rg-'));
  t.after(() => fs.rmSync(base, { recursive: true, force: true }));
  const bin = path.join(base, 'bin');
  exe(path.join(bin, 'rg'));
  const result = spawnSync(process.execPath, ['--input-type=module', '-e', `
    import assert from 'node:assert/strict';
    const { hostRipgrep, provideRipgrep } = await import(${JSON.stringify(new URL('../safe-path.mjs', import.meta.url).href)});
    assert.equal(hostRipgrep(), ${JSON.stringify(path.join(bin, 'rg'))}, 'the caller really has a dependency');
    assert.throws(() => provideRipgrep(${JSON.stringify(path.join(base, 'home'))}), /需要 ripgrep/);
  `], { env: { ...process.env, HOME: base, PATH: safePath(bin), LOOM_TEST_RG: '' }, encoding: 'utf8', timeout: 15000 });
  assert.equal(result.status, 0, result.stderr || String(result.error));
  assert.equal(fs.existsSync(path.join(base, 'home/.local/bin/rg')), false);
});

test('the agent CLI list is the one the Go tests use', () => {
  const go = fs.readFileSync(path.join(REPO, 'internal/testisolate/agentcli.go'), 'utf8');
  const body = go.match(/var AgentCLIs = \[\]string\{([^}]*)\}/s)[1];
  assert.deepEqual([...body.matchAll(/"([^"]+)"/g)].map((m) => m[1]), AGENT_CLIS);
  const tools = go.match(/var SystemTools = strings.Fields\(`([^`]+)`\)/s)[1].trim().split(/\s+/);
  assert.deepEqual(SYSTEM_TOOLS, tools);
});

// A PATH spelled from the system directories, or taken from the caller's own,
// finds whatever agent CLI the machine has installed there. A line that only
// holds text about a PATH says `safe-path:data`.
const PATH_FROM_SYSTEM = /(?:\bPATH\s*[:=]|env\.PATH\s*=|'PATH'\s*,).*(?:\/usr\/(?:local\/)?s?bin\b|:\/s?bin\b|'\/s?bin\b)/;

function fixtures() {
  const dirs = [path.join(REPO, 'web/dev'), path.join(REPO, 'vscode-ext/loom-bridge/test')];
  return dirs.flatMap((dir) => fs.readdirSync(dir).filter((f) => f.endsWith('.mjs')).map((f) => path.join(dir, f)));
}

// Static relative imports are the fixture entrypoints' execution dependencies.
function importsIsolation(file, seen = new Set()) {
  if (path.basename(file) === 'safe-path.mjs') return true;
  if (seen.has(file)) return false;
  seen.add(file);
  const imports = [...fs.readFileSync(file, 'utf8').matchAll(/(?:from\s*|import\s*)['"]([^'"]+\.mjs)['"]/g)];
  return imports.some(([, name]) => name.startsWith('.') && importsIsolation(path.resolve(path.dirname(file), name), seen));
}

test('every e2e entrypoint imports default environment isolation', () => {
  const missing = fixtures().filter((file) => path.basename(file).startsWith('e2e-') && !importsIsolation(file));
  assert.deepEqual(missing.map((file) => path.relative(REPO, file)), []);
});

test('e2e fixtures build their PATH with safePath', () => {
  const bad = [];
  for (const file of fixtures()) {
    if (file.endsWith('safe-path.mjs')) continue;
    fs.readFileSync(file, 'utf8').split('\n').forEach((line, i) => {
      if (PATH_FROM_SYSTEM.test(line) && !line.includes('safePath(') && !line.includes('safe-path:data')) bad.push(`${path.relative(REPO, file)}:${i + 1}: ${line.trim()}`);
    });
  }
  assert.deepEqual(bad, [], 'use safePath(...dirs) from web/dev/safe-path.mjs');
});

test('the PATH scan matches what it is meant to', () => {
  for (const [line, want] of [
    ["const env = { PATH: `${runtime}/bin:/usr/bin:/bin` };", true],
    ["env.PATH = '/usr/local/bin:/usr/bin:/bin';", true],
    ["PATH: `${BIN}:/usr/local/bin:/usr/bin:/bin`,", true],
    ['const env = { PATH: safePath(runtime + "/bin") };', false],
    ["SHELL: '/bin/bash', LANG: 'C.UTF-8'", false],
    ["ok(card.includes('env.PATH'), 'the card says which key')", false],
  ]) assert.equal(PATH_FROM_SYSTEM.test(line) && !line.includes('safePath('), want, line);
});

test('importing the module leaves no agent account in the environment', () => {
  assert.deepEqual(Object.keys(process.env).filter((k) => AGENT_ENV.test(k)), []);
  for (const key of ['ANTHROPIC_API_KEY', 'ANTHROPIC_BASE_URL', 'OPENAI_API_KEY', 'CLAUDE_CONFIG_DIR', 'CLAUDECODE', 'CODEX_HOME', 'GEMINI_API_KEY', 'GOOGLE_API_KEY', 'OPENROUTER_API_KEY', 'CUSTOM_BASE_URL', 'HC_SOCKET', 'HC_SESSION', 'HC_TERMINAL_ID', 'HERDR_SOCKET_PATH', 'HERDR_SESSION']) assert.ok(AGENT_ENV.test(key), key);
  assert.equal(process.env.HC_LAUNCHD_DIRECT, '1');
  assert.equal(AGENT_ENV.test('PATH') || AGENT_ENV.test('LOOM_RUN_ID') || AGENT_ENV.test('HC_LAUNCHD_DIRECT'), false);
});
