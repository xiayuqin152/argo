#!/usr/bin/env node
// MR review opens and prepares the requested editor before bridge delivery.
// Private mock + fake extcli + Chromium; no live service or account is used.
// CDP Fetch and outgoing WebSocket frames are required for the navigation races.
//   node web/dev/e2e-review-open.mjs [--shots /tmp/argo-review-open]
import fs from 'node:fs';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { fakeExtcli, addRemotes } from './ext-fixture.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { launchEngine } from './page-engine.mjs';
import { opt, shotsDir } from './e2e-args.mjs';
import {
  ownedTempDir, trackTestEnv, registerProcess, registerDisposer, finishResources,
} from './test-resources.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const engine = opt(process.argv, '--engine', 'chromium');
if (engine !== 'chromium') throw Error('e2e-review-open requires Chromium CDP Fetch and outgoing WebSocket events');
const out = shotsDir(process.argv, '/tmp/argo-review-open');
const checks = [], errors = [], wire = [], screenshots = [];
const json = JSON.stringify;
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
let home, mock, browser, page, base, info;

// Each disposer still runs if another close fails; the owner watcher also
// reaps the registered private processes and removes their directories.
registerDisposer(() => page?.close());
registerDisposer(() => browser?.close());
registerDisposer(() => {
  if (mock && mock.exitCode === null && mock.signalCode === null) mock.kill('SIGTERM');
});

function ok(condition, label) {
  if (!condition) throw Error(label);
  checks.push(label);
  console.log('PASS', label);
}

const ev = expression => page.evaluate(expression);
async function until(test, label, timeout = 20000) {
  const deadline = Date.now() + timeout;
  let last;
  while (Date.now() < deadline) {
    try {
      last = typeof test === 'string' ? await ev(test) : await test();
      if (last) return last;
    } catch (error) { last = error.message; }
    await sleep(40);
  }
  throw Error(`timeout ${label}: ${json(last)}`);
}

function mockInfo(process) {
  return new Promise((resolve, reject) => {
    let output = '';
    const finish = (error, value) => {
      clearTimeout(timer);
      process.stdout.off('data', onData);
      process.off('error', onError);
      process.off('exit', onExit);
      if (error) reject(error); else resolve(value);
    };
    const onError = error => finish(error);
    const onExit = (code, signal) => finish(Error(`mock exited before ready: ${signal || code}`));
    const onData = data => {
      output += data;
      const match = output.match(/^LOOM_MOCK (.+)\r?\n/m);
      if (match) {
        try { finish(null, JSON.parse(match[1])); } catch (error) { finish(error); }
      }
    };
    const timer = setTimeout(() => finish(Error('mock did not start within 15s')), 15000);
    process.stdout.on('data', onData);
    process.once('error', onError);
    process.once('exit', onExit);
  });
}

async function api(url, body, method = body === undefined ? 'GET' : 'POST') {
  const response = await fetch(base + url, {
    method,
    headers: { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : json(body),
  });
  const text = await response.text();
  if (!response.ok) throw Error(`${method} ${url}: ${response.status} ${text}`);
  return text ? JSON.parse(text) : null;
}

async function click(expression) {
  const point = await ev(`(() => {
    const element = ${expression};
    if (!element) return null;
    element.scrollIntoView({ block: 'nearest' });
    const rect = element.getBoundingClientRect();
    return { x: rect.x + rect.width / 2, y: rect.y + rect.height / 2 };
  })()`);
  if (!point) throw Error('missing action: ' + expression);
  for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) {
    await page.send('Input.dispatchMouseEvent', { type, ...point, button: 'left', clickCount: 1 });
  }
}

async function shot(name) {
  const result = await page.send('Page.captureScreenshot', { format: 'png' });
  const filename = name + '.png';
  fs.writeFileSync(path.join(out, filename), Buffer.from(result.data, 'base64'));
  screenshots.push(filename);
}

function collectReviews(value, result = []) {
  if (value && typeof value === 'object') {
    if (value.type === 'review') result.push(value);
    for (const child of Object.values(value)) collectReviews(child, result);
  }
  return result;
}

try {
  home = ownedTempDir('review-open-');
  const roots = seed(home);
  addRemotes(roots);
  const fake = fakeExtcli(home);
  const env = {
    ...process.env, ...fake.env, HOME: home,
    XDG_CONFIG_HOME: path.join(home, 'config'), XDG_STATE_HOME: path.join(home, 'state'),
    XDG_CACHE_HOME: path.join(home, 'cache'), XDG_DATA_HOME: path.join(home, 'data'),
    XDG_RUNTIME_DIR: path.join(home, 'run'),
  };
  for (const key of ['XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR']) {
    fs.mkdirSync(env[key], { recursive: true, mode: 0o700 });
  }
  trackTestEnv(env);
  mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast', '--ext', 'on'], {
    env, stdio: ['ignore', 'pipe', 'pipe'],
  });
  registerProcess(mock, env);
  mock.stderr.on('data', data => fs.appendFileSync(path.join(out, 'mock.log'), data));
  info = await mockInfo(mock);
  base = `http://127.0.0.1:${info.port}`;
  const ws = await createProjectFixture(api, 'review-source', [roots.api, roots.web, roots.tools], {
    focus: [roots.api, roots.web, roots.tools],
  });
  const other = await api('/api/workspaces', { projectId: ws.projectId, name: 'second workspace' });
  browser = await launchEngine(engine);
  page = await browser.connect();
  page.on('Runtime.exceptionThrown', ({ exceptionDetails }) => {
    errors.push(exceptionDetails.exception?.description || exceptionDetails.text);
  });
  page.on('Network.webSocketFrameSent', ({ response }) => {
    try { wire.push(JSON.parse(response.payloadData)); } catch { /* non-JSON frame */ }
  });
  await page.send('Runtime.enable');
  await page.send('Network.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: base + '/?t=' + info.token });
  await until(`document.documentElement.dataset.ready === '1' && __loom.app.wsId === ${json(ws.id)}`, 'page ready');

  const mr = 'https://code.example.com/demo/svc-api/merge_requests/11';
  const summary = (await api('/api/ext/example/mr/search?role=author&status=open')).items.find(item => item.url === mr);
  const log = async () => ((await api('/__mock/bridge/log?ws=' + ws.id)).log || []).filter(message => message.type === 'review');
  const panel = mode => ev(`import('/js/file-explorer.js').then(m => m.setRightPanel(${json(mode)}))`);
  const reviewButton = `[...document.querySelectorAll('.dialog button')].find(b => b.textContent.includes('在 VS Code 审阅'))`;
  async function clickMR() {
    // Use the same known summary as the My MR panel, without the mock's
    // unimplemented MR-info route. The actual detail action receives a mouse click.
    await ev(`Promise.all([import('/js/ext/mr.js'), import('/js/ext/format.js')]).then(([m, f]) => {
      void m.mrDetail(f.normalizeMr(${json(summary)}));
    })`);
    await until(`!!(${reviewButton})`, 'MR detail action');
    await click(reviewButton);
  }

  for (const [index, mode] of ['files', 'history', 'none'].entries()) {
    await panel(mode);
    const before = (await log()).length, wireStart = wire.length;
    await clickMR();
    await until(async () => (await log()).length > before, 'MR delivered from ' + mode);
    const sent = (await log()).at(-1), source = await ev('__loom.code.source()');
    ok(sent.delivered && sent.mode === 'mr' && sent.mr === mr && sent.repo === roots.api,
      'actual MR detail button delivers from ' + mode + (index === 0 ? ' (cold)' : ' (warm)'));
    ok(await ev(`__loom.app.settings.rightPanel === 'editor' && !__loom.app.ui.codeHidden &&
      !!document.querySelector('.code-frame:not([hidden]) iframe[src]')`), 'editor surface visible from ' + mode);
    const payload = wire.slice(wireStart).flatMap(message => collectReviews(message)).find(message => message.mr === mr);
    ok(payload?.context === source.context && payload?.window === source.window && json(payload?.folders) === json(source.folders),
      'bridge message binds exact context/window/folders from ' + mode);
    await until(`!(${reviewButton})`, 'MR detail closes after editor accepted');
    if (index === 0) await shot('cold-mr-review');
  }

  await ev(`__loom.bus.emit('toggle-code-focus', true); true`);
  ok(await ev('__loom.app.ui.codeFocused === true'), 'editor focus mode entered');
  await clickMR();
  await until(`!(${reviewButton})`, 'focus mode MR detail closes');
  ok(await ev(`__loom.app.ui.codeFocused === true && __loom.app.settings.rightPanel === 'editor' && !__loom.app.ui.codeHidden`),
    'review keeps focused editor visible');
  await ev(`__loom.bus.emit('toggle-code-focus', false); true`);

  // A URL failure keeps the originating action open and displays the cause.
  await ev(`__loom.switchContext(${json('root:' + roots.web)})`);
  await panel('files');
  await api('/__mock/vscode/url-error', { error: 'fixture editor unavailable' });
  const beforeError = (await log()).length;
  await clickMR();
  await until(`[...document.querySelectorAll('.toast')].some(t => t.textContent.includes('fixture editor unavailable'))`, 'visible URL failure');
  ok(await ev(`!!(${reviewButton})`), 'failed editor preparation keeps MR detail open');
  ok((await log()).length === beforeError, 'failed editor never receives review');
  await shot('visible-editor-failure');
  await api('/__mock/vscode/url-error', { error: '' });
  await click(reviewButton);
  await until(async () => (await log()).length > beforeError, 'MR retry after editor recovers');
  ok((await log()).at(-1).delivered, 'same MR detail action retries the failed editor');
  await until(`!(${reviewButton})`, 'recovered MR detail closes');
  // Retire this tab so the following navigation race gets a cold URL.
  const recoveredTab = await ev('__loom.code.editorTab().id');
  await ev(`__loom.code.closeTab(${json(recoveredTab)})`);

  // One interceptor owns both races, so a request is never continued twice.
  const held = [];
  let directoryBody = null;
  page.on('Fetch.requestPaused', paused => {
    const pathname = new URL(paused.request.url).pathname;
    if (pathname === '/api/vscode/url') held.push(paused);
    else if (pathname === '/api/hosts' && directoryBody) {
      void page.send('Fetch.fulfillRequest', {
        requestId: paused.requestId, responseCode: 200,
        responseHeaders: [{ name: 'Content-Type', value: 'application/json' }],
        body: Buffer.from(json(directoryBody)).toString('base64'),
      });
    } else void page.send('Fetch.continueRequest', { requestId: paused.requestId });
  });
  async function releaseURLs() {
    for (const paused of held.splice(0)) await page.send('Fetch.continueRequest', { requestId: paused.requestId });
    await page.send('Fetch.disable');
    await sleep(500);
  }

  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/vscode/url*', requestStage: 'Request' }] });
  await ev(`window.__pendingReview = import('/js/review.js').then(m => m.openReview(${json('root:' + roots.web)},
    { mode: 'mr', mr: ${json(mr)}, repo: ${json(roots.web)} })); true`);
  await until(() => held.length > 0, 'held workspace URL');
  const beforeSwitch = (await log()).length;
  await ev(`__loom.switchWorkspace(${json(other.id)})`);
  await until(`__loom.app.wsId === ${json(other.id)}`, 'actual workspace switch');
  await releaseURLs();
  ok(await ev('window.__pendingReview') === false, 'workspace navigation returns a failed review result');
  ok((await log()).length === beforeSwitch, 'late review never delivers after workspace switch');
  ok(((await api('/__mock/bridge/log?ws=' + other.id)).log || []).every(message => message.type !== 'review'),
    'new workspace receives no old review');
  await ev(`__loom.switchWorkspace(${json(ws.id)})`);
  await until(`__loom.app.wsId === ${json(ws.id)}`, 'source workspace restored');

  // A cached offline host exercises real focusHost with the same workspace IDs.
  const remote = '22222222-2222-4222-8222-222222222222';
  await ev(`import('/js/hosts.js').then(m => m.noteCatalog(${json(remote)}, __loom.app.projects, __loom.app.workspaces))`);
  // Keep the destination editor closed: offline editor startup is a separate scenario.
  await ev(`Promise.all([import('/js/state.js'), import('/js/host-storage.js'), import('/js/util.js')]).then(([state, slot, util]) => {
    const ui = state.defaultUi();
    ui.codeHidden = true;
    ui.editorTabs = { tabs: [], active: null, manual: true };
    util.store.set(slot.storageSlot(slot.LAYOUT_WS, ${json(remote)}, ${json(ws.id)}), ui);
  })`);
  directoryBody = [{ id: remote, name: 'Private offline host', kind: 'remote', state: 'offline', capabilities: ['editor'] }];
  await page.send('Fetch.enable', { patterns: [
    { urlPattern: '*/api/hosts', requestStage: 'Request' },
    { urlPattern: '*/api/vscode/url*', requestStage: 'Request' },
  ] });
  await ev(`window.__hostReview = import('/js/review.js').then(m => m.openReview(${json('root:' + roots.tools)},
    { mode: 'mr', mr: ${json(mr)}, repo: ${json(roots.tools)} })); true`);
  await until(() => held.length > 0, 'held host URL');
  const beforeHost = (await log()).length;
  await ev(`__loom.focusHost(${json(remote)}, { ws: ${json(ws.id)} })`);
  await until(`__loom.activeHostID() === ${json(remote)}`, 'actual host focus switch');
  await releaseURLs();
  ok(await ev('window.__hostReview') === false, 'host navigation returns a failed review result');
  ok((await log()).length === beforeHost, 'late review never delivers after host switch with same workspace IDs');
  ok(errors.length === 0, 'no page exceptions');

  fs.writeFileSync(path.join(out, 'result.json'), json({
    engine, checks, errors, reviewMessages: await log(),
    wireReviews: wire.flatMap(message => collectReviews(message)),
    hostSwitch: 'real focusHost to cached offline fixture host', screenshots,
  }, null, 2));
  console.log(`PASS ${checks.length} checks`);
} catch (error) {
  console.error(error);
  fs.writeFileSync(path.join(out, 'failure.json'), json({ error: error.stack, checks, errors }, null, 2));
  process.exitCode = 1;
} finally {
  const receipt = await finishResources();
  fs.writeFileSync(path.join(out, 'resource-receipt.json'), json(receipt, null, 2));
  console.log('Private fixture cleaned:', home);
}
