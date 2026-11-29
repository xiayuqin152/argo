// A dev machine's editor loads on that host's own E_host origin (U133/D41 P2).
// Two real loomd processes: a `serve --local` page host with the desktop
// router, and a remote dev machine registered over the native channel. The
// node side acts as the Mac shell: it takes the editor cookie from the
// Bearer-authenticated native reply, installs it with CDP Network.setCookie,
// and only then acknowledges the page. The page must frame the remote's
// `/vscode/` on that origin and never through the local daemon's same-origin
// `/vscode/`.
//
//   LOOM_VSCODE_TARBALL=/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz \
//   LOOM_VSCODE_LANGPACK=/tmp/.../ms-ceintl.vscode-language-pack-zh-hans-1.108.2026021109 \
//     node web/dev/e2e-editor-remote.mjs [--loomd <path>] [--shots <dir>]
//
// The real workbench is started by the remote loomd from the private tarball;
// no Agent CLI, model, credential or user service is involved.
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { loomdBinary, shotsDir } from './e2e-args.mjs';
import { createFixture } from './multihost-fixture.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-editor-remote');
const tarball = process.env.LOOM_VSCODE_TARBALL || '/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz';
const langpack = process.env.LOOM_VSCODE_LANGPACK || '';
const { checks, ok, wait, envFor, startHost, command, openRegister, call, cleanup, token, launchBrowser, openPage } = createFixture({ binary, out });
const ev = (page, js) => page.evaluate(js);
const J = JSON.stringify;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function key(page, key, code, number, text, modifiers = 0) {
  for (const type of ['keyDown', 'keyUp']) {
    await page.send('Input.dispatchKeyEvent', { type, key, code, windowsVirtualKeyCode: number, text: type === 'keyDown' ? text : undefined, modifiers });
  }
}

if (!fs.existsSync(tarball)) {
  console.log(`SKIP: 需要 openvscode-server tarball（${tarball}）`);
  process.exit(0);
}
const manifest = langpack ? path.join(langpack, 'package.json') : '';
if (!manifest || !fs.existsSync(manifest)) {
  console.log(`SKIP: 需要 LOOM_VSCODE_LANGPACK 指向已解包的简体中文语言包（${langpack || '未设置'}）`);
  process.exit(0);
}

// The editor supervisor requires the pinned language pack before the server
// starts, and must not reach the network from the test tree.
function seedVSCode(host) {
  const sdk = path.join(host.env.XDG_DATA_HOME, 'loom/vscode');
  fs.mkdirSync(sdk, { recursive: true });
  execFileSync('/usr/bin/tar', ['--no-same-owner', '-xzf', tarball, '-C', sdk], { stdio: 'pipe', timeout: 120000, env: host.env });
  const pack = JSON.parse(fs.readFileSync(manifest, 'utf8'));
  const dest = path.join(host.env.XDG_DATA_HOME, 'loom/vscode-data/extensions', `${pack.publisher}.${pack.name}-${pack.version}`.toLowerCase());
  fs.cpSync(langpack, dest, { recursive: true });
  const machine = path.join(host.env.XDG_DATA_HOME, 'loom/vscode-data/user/Machine');
  fs.mkdirSync(machine, { recursive: true });
  fs.writeFileSync(path.join(machine, 'settings.json'), JSON.stringify({
    'files.autoSave': 'off', 'workbench.startupEditor': 'none', 'editor.minimap.enabled': false,
    'workbench.editor.enablePreview': false, 'workbench.welcomePage.walkthroughs.openOnInstall': false,
  }));
}

let remoteHost;

try {
  const local = envFor('local');
  const remote = envFor('remote');
  remoteHost = remote;
  local.token = token('a');
  remote.token = token('b');
  const LOCAL_ID = '11111111-1111-4111-8111-111111111111';
  const REMOTE_ID = '22222222-2222-4222-8222-222222222222';

  await startHost(local, { local: true });
  await startHost(remote, { local: false });
  seedVSCode(remote);

  const remoteDir = `${remote.work}/remote-editor`;
  fs.mkdirSync(remoteDir, { recursive: true });
  fs.writeFileSync(path.join(remoteDir, 'hello.txt'), 'hello from the dev machine\n');
  const remoteProject = await call(remote, 'POST', '/api/projects', { name: 'remote-editor', path: remoteDir });
  const remoteWs = remoteProject.workspace;

  const reg = await openRegister(local);
  await command(reg, { op: 'register', hostID: LOCAL_ID, name: '本机', kind: 'local', endpoint: `127.0.0.1:${local.port}`, bearer: local.token });
  await command(reg, { op: 'register', hostID: REMOTE_ID, name: '远端开发机', kind: 'remote', endpoint: `127.0.0.1:${remote.port}`, bearer: remote.token, capabilities: ['projects'] });

  const chrome = await launchBrowser([], process.env);
  const page = await openPage(chrome);
  const rec = [];
  page.on('Network.requestWillBeSent', ({ request }) => rec.push(request.url));
  const pageErrors = [];
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => pageErrors.push(d.exception?.description || d.text));
  await page.send('Network.enable');
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1200, height: 820, deviceScaleFactor: 1, mobile: false });

  // The Mac shell: the cookie arrives only on the Bearer-authenticated native
  // connection. Install it in the browser's cookie jar and tell the page once
  // the store accepted it.
  const editorEvents = [];
  reg.onmessage = async ({ data }) => {
    let message; try { message = JSON.parse(data); } catch { return; }
    if (message.type !== 'editor' || !message.editor || !message.cookie) return;
    const { origin } = message.editor;
    const result = await page.send('Network.setCookie', {
      url: origin + '/vscode/',
      name: message.cookie.name,
      value: message.cookie.value,
      path: message.cookie.path,
      httpOnly: message.cookie.httpOnly,
      sameSite: message.cookie.sameSite,
      expires: Math.floor(Date.parse(message.cookie.expires) / 1000),
    });
    if (!result.success) throw new Error(`CDP 装 cookie 失败：${JSON.stringify(result)}`);
    editorEvents.push({ hostID: message.hostID, origin, expiresAt: message.editor.expiresAt });
    await ev(page, `window.dispatchEvent(new CustomEvent('loom:native',{detail:${J({
      type: 'editorCookie', hostID: message.hostID, origin, expiresAt: message.editor.expiresAt, ok: true,
    })}}))`);
  };

  await page.send('Page.addScriptToEvaluateOnNewDocument', {
    source: `window.webkit = { messageHandlers: { loom: { postMessage() {} } } };`,
  });
  await page.send('Page.navigate', { url: `${local.base}/?t=${local.token}` });
  await wait(() => ev(page, `document.documentElement.dataset.ready === '1'`), 'page ready');

  // Focus the dev machine and open its workspace.
  ok(await ev(page, `__loom.focusHost(${J(REMOTE_ID)})`) === true, 'focusHost moves the page to the dev machine');
  await wait(() => ev(page, `__loom.activeHostID() === ${J(REMOTE_ID)} && __loom.app.wsId === ${J(remoteWs.id)}`), 'remote workspace opened');
  await wait(() => ev(page, `__loom.hasCap('editor')`), 'the dev machine advertises its editor');

  const ctx = 'root:' + remoteDir;
  ok(await ev(page, `__loom.code.selectRoot(${J(ctx)}, ${J(remoteDir)})`) === true, 'the editor tab opens on the dev machine');
  try {
    await wait(() => ev(page, `!!__loom.code.source()`), 'the page has a visible editor source', 90000);
    await wait(() => editorEvents.length > 0, 'the router issued an editor origin over the native connection');
  } catch (e) {
    const state = await ev(page, `JSON.stringify({ native: !!window.webkit, src: __loom.code.source(), frames: [...document.querySelectorAll('.code-frame')].map(w => ({ hidden: w.hidden, html: w.textContent.slice(0, 300), src: w.querySelector('iframe')?.src })) })`);
    console.error('editor state:', state);
    console.error('requests:', rec.filter((u) => new URL(u).pathname.includes('/editor') || new URL(u).pathname.includes('/api/health')).join('\n'));
    throw e;
  }
  const { origin } = editorEvents[0];
  const directory = await call(local, 'GET', '/api/hosts');
  const remoteEntry = directory.find((h) => h.id === REMOTE_ID);
  ok(remoteEntry?.editorOrigin === origin, 'the directory exposes the same per-host editor origin the page frames');

  const frames = await ev(page, `[...document.querySelectorAll('.code-frame iframe')].map(f => f.src)`);
  if (!frames.length) console.error('no iframe:', await ev(page, `JSON.stringify([...document.querySelectorAll('.code-frame')].map(w => ({ hidden: w.hidden, html: w.textContent.slice(0, 300) })))`));
  ok(frames.length === 1, `one editor iframe is open (${frames.length})`);
  ok(frames[0].startsWith(origin + '/vscode/'), `the iframe URL is that host's /vscode/ path on its own origin (${frames[0] || 'none'})`);
  ok(new URL(frames[0]).origin !== new URL(local.base).origin, 'the iframe origin is not the local page origin');
  const editorPaths = rec.map((url) => new URL(url).pathname).filter((p) => p.startsWith('/vscode/'));
  ok(rec.filter((url) => new URL(url).pathname.startsWith('/vscode/')).every((url) => url.startsWith(origin)),
    `every editor request went to the dev machine's editor origin (${editorPaths.join(', ') || 'none'})`);
  ok(!rec.some((url) => url.startsWith(local.base + '/vscode/')), 'no editor document was requested from the local daemon');

  await wait(() => ev(page, `!!__loom.code.source()?.window`), 'the real workbench reports its bridge window', 120000);
  ok(await ev(page, `__loom.code.source().ws === ${J(remoteWs.id)}`), 'the editor source belongs to the dev machine workspace');
  const workbench = await ev(page, `!!__loom.code.editorTab()`);
  ok(workbench, 'a native editor tab is open');

  // The sandboxed real workbench must still accept input and save to the dev
  // machine: quick-open hello.txt, type, Ctrl+S, then read the file on disk.
  await ev(page, `__loom.code.focus()`);
  await key(page, 'p', 'KeyP', 80, undefined, 2);
  await sleep(1200);
  await page.send('Input.insertText', { text: 'hello.txt' });
  await sleep(800);
  await key(page, 'Enter', 'Enter', 13);
  await sleep(1800);
  await page.send('Input.insertText', { text: '\nREMOTE_EDIT_42' });
  await sleep(300);
  await key(page, 's', 'KeyS', 83, undefined, 2);
  const saved = await (async () => {
    const end = Date.now() + 15000;
    while (Date.now() < end) {
      if (fs.readFileSync(path.join(remoteDir, 'hello.txt'), 'utf8').includes('REMOTE_EDIT_42')) return true;
      await sleep(200);
    }
    return false;
  })();
  ok(saved, 'the sandboxed dev-machine workbench opens a file, edits it and saves it on the dev machine');

  // Switch away and back: the remote iframe stays on the same origin and the
  // page reuses the issued credential instead of asking for another one.
  const beforeSwitch = editorEvents.length;
  // A plain page is its own daemon (`self`); the saved local UUID only exists
  // in the Mac shell's host list.
  await ev(page, `__loom.focusHost('self')`);
  await sleep(500);
  ok(await ev(page, `[...document.querySelectorAll('.code-frame')].every(w => w.hidden)`),
    'the dev machine editor is hidden while another host is focused');
  await ev(page, `__loom.focusHost(${J(REMOTE_ID)})`);
  await wait(() => ev(page, `__loom.code.source()?.window`), 'the remote editor source returns');
  ok(editorEvents.length === beforeSwitch, 'switching hosts reuses the origin and credential');
  const after = await ev(page, `[...document.querySelectorAll('.code-frame iframe')].map(f => f.src)`);
  ok(after.includes(frames[0]), 'the same-iframe origin is kept across the host switch');

  // A 401 would mean the cookie never reached the store; the workbench window
  // above already proves an authenticated editor document and its bridge.
  ok(pageErrors.length === 0, `no page exceptions (${pageErrors.join(' | ') || 'none'})`);
  console.log(`\n${checks.length} checks passed`);
} finally {
  // The VS Code supervisor is detached from loomd and keeps running after the
  // private host tree is removed. Stop it through the remote host's own
  // private state before cleanup, then fall back to the exact PID it recorded,
  // so no test process outlives the run.
  if (remoteHost?.env) {
    try { execFileSync(binary, ['vscode', 'stop'], { env: remoteHost.env, stdio: 'pipe', timeout: 30000 }); } catch { /* never installed */ }
    try {
      const pid = Number(fs.readFileSync(path.join(remoteHost.env.XDG_STATE_HOME, 'loom/vscode/vscode.pid'), 'utf8').trim());
      if (Number.isInteger(pid) && pid > 1 && pid !== process.pid) {
        try { process.kill(pid, 'SIGTERM'); } catch { /* already gone */ }
        for (let i = 0; i < 50; i += 1) {
          try { process.kill(pid, 0); } catch { break; }
          await sleep(100);
        }
        try { process.kill(pid, 0); process.kill(pid, 'SIGKILL'); } catch { /* gone */ }
      }
    } catch { /* no supervisor */ }
  }
  await cleanup();
}
