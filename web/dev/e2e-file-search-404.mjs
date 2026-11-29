#!/usr/bin/env node
// A current local page talks to the released 1.0.8 daemon through the real
// desktop router. That daemon predates /api/files/tree and /api/files/search:
// the file panel and ⌘P must name the remote to upgrade, not show its raw 404.
// Both daemons, their ptyds, the registration socket and the browser are private.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { loomdBinary, releasedLoomd, runMarker, shotsDir } from './e2e-args.mjs';
import { createFixture } from './multihost-fixture.mjs';

const OLD = '1eaecba9226a'; // released Argo 1.0.8, before the file explorer API
const argv = process.argv.slice(2);
const out = shotsDir(argv, '/tmp/argo-file-search-404');
const current = loomdBinary(argv);
const legacyBuild = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-file-search-old-build-'));
const localFx = createFixture({ binary: current, out, prefix: 'file-search-current-' });
let remoteFx = null;
const LOCAL_ID = '11111111-1111-4111-8111-111111111111';
const REMOTE_ID = '22222222-2222-4222-8222-222222222222';
const J = JSON.stringify;

async function response(host, route) {
  const res = await fetch(`${host.base}${route}`, { headers: { Authorization: `Bearer ${host.token}` } });
  return { status: res.status, body: await res.text() };
}

try {
  remoteFx = createFixture({ binary: releasedLoomd(OLD, legacyBuild), out, prefix: 'file-search-legacy-' });
  const local = localFx.envFor('local');
  const remote = remoteFx.envFor('remote');
  local.token = localFx.token('a');
  remote.token = remoteFx.token('b');
  Object.assign(local.env, runMarker());
  Object.assign(remote.env, runMarker());
  await localFx.startHost(local, { local: true });
  await remoteFx.startHost(remote, { local: false });
  const reg = await localFx.openRegister(local);
  await localFx.command(reg, { op: 'register', hostID: LOCAL_ID, name: '本地', kind: 'local', endpoint: `127.0.0.1:${local.port}`, bearer: local.token });
  await localFx.command(reg, { op: 'register', hostID: REMOTE_ID, name: '旧远程', kind: 'remote', endpoint: `127.0.0.1:${remote.port}`, bearer: remote.token });

  const localDir = `${local.work}/repo`;
  const remoteDir = `${remote.work}/repo`;
  for (const dir of [localDir, remoteDir]) {
    fs.mkdirSync(dir, { recursive: true });
    fs.writeFileSync(`${dir}/main.txt`, 'needle here\n');
  }
  const { workspace: localWs } = await localFx.project(local, 'current', localDir);
  const { workspace: remoteWs } = await remoteFx.project(remote, 'legacy', remoteDir);
  const query = (ws, dir, mode) => `/api/files/search?ws=${ws.id}&path=${encodeURIComponent(dir)}${mode === 'quick' ? '' : '&q=needle'}&mode=${mode}`;

  // Pin the actual failure at both ends of the router before driving the page.
  for (const [label, leaf] of [['tree', `/api/files/tree?ws=${remoteWs.id}&path=${encodeURIComponent(remoteDir)}`], ['name', query(remoteWs, remoteDir, 'name')], ['content', query(remoteWs, remoteDir, 'content')], ['quick', query(remoteWs, remoteDir, 'quick')]]) {
    const direct = await response(remote, leaf);
    const routed = await response(local, `/api/hosts/${REMOTE_ID}${leaf.slice(4)}`);
    localFx.ok(direct.status === 404 && direct.body.includes('没有这个接口'), `1.0.8 direct ${label} is the reported missing API`);
    localFx.ok(routed.status === 404 && routed.body.includes('没有这个接口'), `the real router preserves the old remote's ${label} 404`);
  }
  const currentAnswer = await response(local, query(localWs, localDir, 'name'));
  localFx.ok(currentAnswer.status === 200, 'the current local daemon serves the same name-search URL');

  const chrome = await localFx.launchBrowser([], process.env);
  const page = await localFx.openPage(chrome);
  const pageErrors = [];
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => pageErrors.push(d.exception?.description || d.text));
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  const ev = (js) => page.evaluate(js);
  await page.send('Page.navigate', { url: `${local.base}/?t=${local.token}` });
  await localFx.wait(() => ev(`document.documentElement.dataset.ready === '1'`), 'current page ready');
  // 1.0.8 also predates the unrelated sidebar-layout read. Answer only that
  // read so the page can enter the workspace; every file API below still comes
  // from the real old daemon through the router and returns its actual 404.
  page.on('Fetch.requestPaused', async (p) => {
    await page.send('Fetch.fulfillRequest', { requestId: p.requestId, responseCode: 200,
      responseHeaders: [{ name: 'Content-Type', value: 'application/json' }],
      body: Buffer.from(JSON.stringify({ groups: [], pinnedWorkspaces: [] })).toString('base64') });
  });
  await page.send('Fetch.enable', { patterns: [{ urlPattern: `*/api/hosts/${REMOTE_ID}/project-layout`, requestStage: 'Request' }] });
  localFx.ok(await ev(`__loom.focusHost(${J(REMOTE_ID)})`) === true, 'focus the released old remote');
  await page.send('Fetch.disable');
  await localFx.wait(() => ev(`__loom.app.wsId === ${J(remoteWs.id)}`), 'old remote workspace opens');
  await localFx.wait(() => ev(`document.querySelector('#files .files-message.error-text')?.textContent.includes('「旧远程」上的 Argo 版本较旧')`), 'file tree names the old remote to upgrade');
  localFx.ok(true, 'file tree shows the upgrade hint');

  await ev(`document.querySelector('.files-search').value='needle';document.querySelector('.files-search').dispatchEvent(new Event('input'))`);
  await localFx.wait(() => ev(`document.querySelector('#files .files-hint')?.textContent.includes('搜索失败：「旧远程」上的 Argo 版本较旧，没有查找文件功能。请升级这个 Argo，再重新连接。')`), 'name search has the actionable upgrade hint');
  localFx.ok(true, 'name search shows the upgrade hint');
  const dark = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(out, 'file-search-404-dark.png'), Buffer.from(dark.data, 'base64'));

  await ev(`document.querySelectorAll('.files-mode button')[1].click();document.querySelector('.files-search').value='needle';document.querySelector('.files-search').dispatchEvent(new Event('input'))`);
  await localFx.wait(() => ev(`document.querySelector('#files .files-hint')?.textContent.includes('「旧远程」')`), 'content search uses the same upgrade hint');
  localFx.ok(true, 'content search shows the upgrade hint');

  await ev(`document.activeElement?.blur();window.loom.command('quickOpen')`);
  await localFx.wait(() => ev(`document.querySelector('.quick-open-dialog .qo-foot')?.textContent.includes('部分文件夹读取失败：「旧远程」上的 Argo 版本较旧')`), 'Quick Open names the old remote too');
  localFx.ok(true, 'Quick Open shows the upgrade hint');
  await ev(`document.querySelector('.quick-open-dialog input').value='main';document.querySelector('.quick-open-dialog input').dispatchEvent(new Event('input'))`);
  await ev(`(async () => { const { app, saveSettings } = await import('/js/state.js'); app.settings.uiAppearance = 'light'; saveSettings(); })()`);
  await localFx.wait(() => ev(`document.documentElement.dataset.theme === 'light'`), 'light appearance');
  const light = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(out, 'file-search-404-light.png'), Buffer.from(light.data, 'base64'));
  localFx.ok(pageErrors.length === 0, 'no page exceptions: ' + pageErrors.join('; '));
  console.log(`\n${localFx.checks.length} checks passed; screenshots: ${out}`);
} finally {
  await localFx.cleanup();
  await remoteFx?.cleanup();
  fs.rmSync(legacyBuild, { recursive: true, force: true });
}
