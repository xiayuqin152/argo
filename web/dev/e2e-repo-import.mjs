#!/usr/bin/env node
// URL clone + explicit bounded discovery against a private daemon. All clone
// remotes are local file:// bare fixtures; browsers never visit external URLs.
// --engine chromium|webkit|both, --loomd PATH, --shots DIR
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn, spawnSync } from 'node:child_process';
import { launchEngine } from './page-engine.mjs';
import { freePort } from './cdp.mjs';
import { loomdBinary, opt, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2), requested = opt(argv, '--engine', 'chromium');
const engines = requested === 'both' ? ['chromium', 'webkit'] : [requested];
assert(engines.every((engine) => ['chromium', 'webkit'].includes(engine)), 'invalid --engine');
const shots = path.resolve(opt(argv, '--shots', '/tmp/argo-repo-import-e2e'));
fs.mkdirSync(shots, { recursive: true });
const root = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'argo-repo-import-')));
const env = {};
for (const [key, value] of Object.entries(process.env)) {
  if (!/^(LOOM_|ORCA_|AGENTDESK_|VSCODE_|ELECTRON_|CLAUDE_|CODEX_|GIT_|XDG_|.*[Pp][Rr][Oo][Xx][Yy]$)/.test(key)) env[key] = value;
}
Object.assign(env, { HOME: path.join(root, 'home'), XDG_STATE_HOME: path.join(root, 'state'), XDG_CONFIG_HOME: path.join(root, 'config'),
  XDG_CACHE_HOME: path.join(root, 'cache'), XDG_DATA_HOME: path.join(root, 'data'), XDG_RUNTIME_DIR: path.join(root, 'run'),
  LOOM_CLI_PATH: path.join(root, 'empty-cli'), SHELL: '/bin/sh', GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null',
  GIT_AUTHOR_NAME: 'fixture', GIT_AUTHOR_EMAIL: 'fixture@invalid', GIT_COMMITTER_NAME: 'fixture', GIT_COMMITTER_EMAIL: 'fixture@invalid' });
for (const dir of [env.HOME, env.XDG_STATE_HOME, env.XDG_CONFIG_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, env.LOOM_CLI_PATH, path.join(env.XDG_CONFIG_HOME, 'loom')]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });
trackTestEnv(env);
const binary = loomdBinary(argv, path.join(root, 'bin'));
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const wait = async (fn, label, ms = 20000) => {
  const end = Date.now() + ms; let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(80); }
  throw new Error(`timeout: ${label}; last=${JSON.stringify(last)}`);
};
const git = (cwd, ...args) => {
  const result = spawnSync('git', ['-C', cwd, ...args], { env, encoding: 'utf8', timeout: 15000 });
  assert.equal(result.status, 0, result.stderr); return result.stdout.trim();
};
const init = (dir) => { fs.mkdirSync(dir, { recursive: true }); git(dir, 'init', '-q', '-b', 'main'); };
const source = path.join(root, 'source'); init(source);
fs.writeFileSync(path.join(source, 'hello.txt'), 'local fixture\n');
fs.writeFileSync(path.join(source, '.mcp.json'), '{"mcpServers":{"fixture":{"command":"never-run"}}}');
git(source, 'add', '.'); git(source, 'commit', '-qm', 'fixture');
const bare = path.join(root, 'fixture.git'); git(root, 'clone', '-q', '--bare', '--', source, bare);
const cancelBare = path.join(root, 'cancel.git'); git(root, 'clone', '-q', '--bare', '--', source, cancelBare);
// A controlled slow git process makes cancellation deterministic. All other
// calls still run the real git; the slow operand also names a local bare repo.
const realGit = process.env.PATH.split(path.delimiter).map((p) => path.join(p, 'git')).find((p) => fs.existsSync(p));
assert(realGit, 'git executable missing');
const fixtureBin = path.join(root, 'git-bin'); fs.mkdirSync(fixtureBin);
fs.writeFileSync(path.join(fixtureBin, 'git'), `#!/bin/sh
slow=0
controlled=0
for arg do
  case "$arg" in */cancel.git) slow=1;; --no-recurse-submodules) controlled=1;; esac
  dest=$arg
done
if [ "$slow" = 1 ] && [ "$controlled" = 1 ]; then
  printf partial > "$dest/partial"
  printf 'Receiving objects: 1%% (1/100)\\r' >&2
  sleep 30
  exit 1
fi
exec '${realGit.replaceAll("'", "'\\''")}' "$@"
`, { mode: 0o700 });
env.PATH = safePath(fixtureBin);
// The daemon resolves tools through its login shell, whose PATH is private too.
fs.writeFileSync(path.join(env.HOME, '.profile'), 'export PATH=' + "'" + env.PATH.replaceAll("'", "'\\''") + "'\n", { mode: 0o600 });
const port = await freePort(), base = `http://127.0.0.1:${port}`;
const tokenFile = path.join(root, 'token'); fs.writeFileSync(tokenFile, '0123456789abcdef'.repeat(4), { mode: 0o600 });
const token = fs.readFileSync(tokenFile, 'utf8');
const daemon = spawn(binary, ['serve', '--local', '--port', String(port), '--token-file', tokenFile], { env, stdio: ['ignore', 'pipe', 'pipe'] });
let log = ''; daemon.stdout.on('data', (b) => { log += b; }); daemon.stderr.on('data', (b) => { log += b; });
const auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
const api = async (method, endpoint, body) => {
  const response = await fetch(base + endpoint, { method, headers: auth, ...(body ? { body: JSON.stringify(body) } : {}) });
  const text = await response.text(); assert(response.ok, `${endpoint}: ${response.status} ${text}`); return text ? JSON.parse(text) : null;
};
const cli = (...args) => {
  const result = spawnSync(binary, ['cli', 'project', ...args], { env, encoding: 'utf8', timeout: 30000 });
  assert.equal(result.status, 0, result.stderr); return JSON.parse(result.stdout);
};
const errors = [];
try {
  await wait(async () => { if (daemon.exitCode !== null) throw new Error(log); return api('GET', '/api/health'); }, 'private daemon', 60000);
  // Exercise the actual argv/JSON control transport as an ordinary user.
  const cliParent = path.join(root, 'cli-targets'); fs.mkdirSync(cliParent);
  const cliClone = cli('clone', '--url', 'file://' + bare, '--parent', cliParent);
  assert.equal(fs.readFileSync(path.join(cliClone.path, 'hello.txt'), 'utf8'), 'local fixture\n');
  assert.equal(cli('scan', '--path', cliParent).repositories.length, 1);
  const cliImported = cli('import', '--name', 'CLI fixture', '--paths', JSON.stringify([cliClone.path]));
  assert.equal(cliImported.created[0].project.roots[0].path, cliClone.path);
  const cancelling = spawn(binary, ['cli', 'project', 'clone', '--url', 'file://' + cancelBare, '--parent', cliParent], { env, stdio: 'ignore' });
  await wait(() => fs.existsSync(path.join(cliParent, 'cancel', 'partial')), 'CLI clone started');
  cancelling.kill('SIGINT');
  await wait(() => cancelling.exitCode !== null || cancelling.signalCode !== null, 'Ctrl+C exits CLI');
  await wait(() => !fs.existsSync(path.join(cliParent, 'cancel')), 'Ctrl+C removes owned partial clone');
  assert(fs.existsSync(path.join(cliParent, 'fixture', 'hello.txt')));
  console.log('PASS user CLI clone / scan / import / Ctrl+C cleanup (local file:// fixture)');

  for (const engine of engines) {
    const parent = path.join(root, engine, 'clones'), scanRoot = path.join(root, engine, 'repos');
    fs.mkdirSync(parent, { recursive: true });
    const a = path.join(scanRoot, 'a'), b = path.join(scanRoot, 'nested', 'b'); init(a); init(b);
    init(path.join(scanRoot, 'node_modules', 'ignored')); fs.symlinkSync(scanRoot, path.join(scanRoot, 'loop'));
    const browser = await launchEngine(engine);
    let page;
    try {
      page = await browser.connect(); const ev = (js) => page.evaluate(js);
      page.on('Runtime.exceptionThrown', (event) => errors.push(`[${engine}] ${event.exceptionDetails.exception?.description || event.exceptionDetails.text}`));
      await page.send('Runtime.enable'); await page.send('Page.enable');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 1000, deviceScaleFactor: 1, mobile: false });
      // The scenario uses the private app and file:// git transport.
      await page.send('Page.navigate', { url: base + '/?t=' + token });
      const until = (js, label) => wait(() => ev(js), label);
      await until(`document.documentElement.dataset.ready === '1'`, 'page ready');
      const fill = (id, value) => ev(`(() => {const e=document.getElementById(${JSON.stringify(id)});e.value=${JSON.stringify(value)};e.dispatchEvent(new Event('input',{bubbles:true}));})()`);
      const select = (id, value) => ev(`(() => {const e=document.getElementById(${JSON.stringify(id)});e.value=${JSON.stringify(value)};e.dispatchEvent(new Event('change',{bubbles:true}));})()`);
      const click = async (expression) => {
        const point = await ev(`(() => {const e=${expression};if(!e)throw Error('missing target');e.scrollIntoView({block:'center'});const b=e.getBoundingClientRect();return {x:b.x+b.width/2,y:b.y+b.height/2};})()`);
        await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', ...point });
        await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', button: 'left', clickCount: 1, ...point });
        await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', button: 'left', clickCount: 1, ...point });
      };
      const open = async () => { await click(`document.querySelector('button[aria-label="新建项目"]')`); await until(`!!document.getElementById('np-source')`, 'new project dialog'); };
      const start = () => click(`document.getElementById('np-repo-start')`);
      const save = async () => { await click(`document.querySelector('.dialog footer .primary')`); await until(`!document.getElementById('np-source')`, 'project saved'); };
      const cancel = async () => { await click(`[...document.querySelectorAll('.dialog footer button')].find(e=>e.textContent==='取消')`); await until(`!document.getElementById('np-source')`, 'dialog cancelled'); };
      const scanned = () => until(`document.getElementById('np-repo-status').textContent.includes('请勾选')`, 'scan results');

      await open(); await fill('np-name', `Clone ${engine}`); await select('np-source', 'clone');
      await fill('np-path', parent); await fill('np-url', 'file://' + bare); await start();
      await until(`document.getElementById('np-repo-status').textContent.startsWith('已克隆：')`, 'streamed clone completion');
      assert(await ev(`document.querySelector('.dialog').textContent.includes('现有信任提示')`));
      await save();
      const cloned = (await api('GET', '/api/projects')).find((p) => p.name === `Clone ${engine}`);
      assert.equal(cloned.roots[0].path, path.join(parent, 'fixture'));
      assert.equal(fs.readFileSync(path.join(cloned.path, '.mcp.json'), 'utf8').includes('never-run'), true);
      console.log(`PASS ${engine}: clone progress → project registration; trust path retained`);

      await open(); await select('np-source', 'clone'); await fill('np-path', parent); await fill('np-url', 'file://' + bare); await start();
      await until(`document.getElementById('np-repo-status').textContent.includes('目标目录已存在')`, 'existing clone refused');
      await cancel();
      console.log(`PASS ${engine}: existing target refused`);

      await open(); await select('np-source', 'clone'); await fill('np-path', parent); await fill('np-url', 'file://' + cancelBare); await start();
      await until(`document.getElementById('np-repo-status').textContent.includes('1%')`, 'live clone progress');
      await click(`[...document.querySelectorAll('.dialog button')].find(e=>e.textContent==='停止')`);
      await until(`document.getElementById('np-repo-status').textContent.includes('已取消克隆')`, 'clone cancellation');
      await wait(() => !fs.existsSync(path.join(parent, 'cancel')), 'owned partial clone removed');
      assert.equal(fs.readFileSync(path.join(parent, 'fixture', 'hello.txt'), 'utf8'), 'local fixture\n');
      await cancel();
      console.log(`PASS ${engine}: clone cancellation removes its partial target and preserves completed siblings`);

      await open(); await fill('np-name', `Group ${engine}`); await select('np-source', 'scan'); await fill('np-path', scanRoot);
      assert.deepEqual(await ev(`['np-depth','np-limit','np-seconds'].map(id=>document.getElementById(id).value)`), ['3', '200', '10']);
      await start(); await scanned();
      assert.equal(await ev(`document.querySelectorAll('#np-repositories input').length`), 2);
      assert.equal(await ev(`document.querySelectorAll('#np-repositories input:checked').length`), 0);
      assert(!(await api('GET', '/api/projects')).some((p) => p.name === `Group ${engine}`), 'discovery registered a project');
      await click(`[...document.querySelectorAll('.dialog button')].find(e=>e.textContent==='全选')`);
      const screenshot = await page.send('Page.captureScreenshot', { format: 'png' });
      fs.writeFileSync(path.join(shots, `${engine}-selection.png`), Buffer.from(screenshot.data, 'base64'));
      await save();
      const grouped = (await api('GET', '/api/projects')).find((p) => p.name === `Group ${engine}`);
      assert.deepEqual(grouped.roots.map((r) => r.path).sort(), [a, b].sort());
      console.log(`PASS ${engine}: bounded scan, symlink/node_modules skips, unchecked results, grouped import`);

      const before = (await api('GET', '/api/projects')).length;
      await open(); await select('np-source', 'scan'); await fill('np-path', scanRoot); await select('np-group', 'separate');
      await start(); await scanned(); await click(`[...document.querySelectorAll('.dialog button')].find(e=>e.textContent==='全选')`); await save();
      const projects = await api('GET', '/api/projects');
      assert.equal(projects.length, before + 2);
      assert(projects.some((p) => p.name === 'a' && p.roots.length === 1 && p.path === a));
      assert(projects.some((p) => p.name === 'b' && p.roots.length === 1 && p.path === b));
      console.log(`PASS ${engine}: separate project batch import`);

      // Block one metadata read locally to make the Stop button observable.
      const blocked = path.join(scanRoot, 'blocked', '.git'); fs.mkdirSync(blocked, { recursive: true });
      assert.equal(spawnSync('mkfifo', [path.join(blocked, 'HEAD')], { env }).status, 0);
      await open(); await select('np-source', 'scan'); await fill('np-path', scanRoot); await start();
      await click(`[...document.querySelectorAll('.dialog button')].find(e=>e.textContent==='停止')`);
      await until(`document.getElementById('np-repo-status').textContent.includes('扫描已停止')`, 'scan cancellation');
      await cancel();
      console.log(`PASS ${engine}: scan cancellation`);
      await page.close();
    } catch (error) {
      if (page) {
        const screenshot = await page.send('Page.captureScreenshot', { format: 'png' });
        fs.writeFileSync(path.join(shots, `${engine}-failure.png`), Buffer.from(screenshot.data, 'base64'));
        fs.writeFileSync(path.join(shots, `${engine}-failure.json`), JSON.stringify({ errors,
          page: await page.evaluate(`({text:document.body.innerText, buttons:[...document.querySelectorAll('button')].filter(e=>e.getAttribute('aria-label')==='新建项目').map(e=>({html:e.outerHTML,rect:e.getBoundingClientRect().toJSON()}))})`) }, null, 2));
      }
      throw error;
    } finally { await browser.close(); }
  }
  assert.deepEqual(errors, []);
  console.log('PASS e2e-repo-import: ' + engines.join(', '));
} finally {
  fs.writeFileSync(path.join(shots, 'daemon.log'), log);
  daemon.kill('SIGTERM');
  assert.deepEqual(await stopOwned(recordOwned(env), env), [], 'private processes remained after cleanup');
  fs.rmSync(root, { recursive: true, force: true });
}
