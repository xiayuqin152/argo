#!/usr/bin/env node
// U133/D41 P2 end-to-end: one window shows the projects of the local host and of
// every paired dev machine. A `serve --local` page is the page's own daemon; a
// second loomd is registered through the native test channel as a remote host
// (two isolated daemons + ptyds, one private HOME/XDG tree).
//
// What it proves on a real page (plain browser, then a simulated Mac shell):
//   A. hosts are labeled once above their projects, with each row still naming
//      its owner to screen readers; no duplicate paths or empty project prompt;
//   B. a local project with no project of its own still opens into the dev machine;
//   C. same project name and same absolute path on two hosts never cross: each row
//      opens its own host, each terminal runs on its own host;
//   D. after the remote is disconnected, its projects stay (cached, with the state
//      and age), the local host still accepts input, and nothing is sent to the
//      remote; a reload keeps the cached projects and is not held up by it;
//   E. 「新建项目」 has a host selector (default: the focused host), browsing goes
//      to the selected host, the write lands on that host only, and a host that is
//      down is refused instead of replaced;
//   F. settings has a 开发机 page and the status bar a host menu;
//   H. a page whose daemon is an ordinary serve (not the desktop router) never asks
//      for the host directory and shows a single host;
//   G. in the shell: a deferred / needs-pairing host shows its state and one
//      action that asks the shell (hostAction), 「＋ 配对新远程…」 asks the shell
//      to pair, the page opens the workspace the user was last in on its own host
//      even while that host is still connecting, and the status bar names the
//      focused host's state.
//
// Usage: node web/dev/e2e-multihost-sidebar.mjs [--loomd <path>] [--shots <dir>]
import fs from 'node:fs';
import { loomdBinary, shotsDir } from './e2e-args.mjs';
import { createFixture } from './multihost-fixture.mjs';
import { freePort } from './cdp.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-multihost-sidebar');
const { ok, wait, envFor, startHost, command, openRegister, call, project, cleanup, token, runtime, launchBrowser, openPage, openNewPage } = createFixture({ binary, out, prefix: 'lmh-sb-' });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (page, js) => page.evaluate(js);
const J = JSON.stringify;

const LOCAL_ID = '11111111-1111-4111-8111-111111111111';
const REMOTE_ID = '22222222-2222-4222-8222-222222222222';
const DEV3 = '33333333-3333-4333-8333-333333333333'; // deferred: waits for the user
const DEV4 = '44444444-4444-4444-8444-444444444444'; // needs pairing

const ROWS = `[...document.querySelectorAll('.sb-tree .t-row, .sb-tree .host-row')].map((r) => ({
  host: r.dataset.host || '', ws: r.dataset.ws || '', row: r.classList.contains('host-row'), down: r.classList.contains('down'),
  project: r.classList.contains('project-row'), selected: r.getAttribute('aria-selected') === 'true',
  label: r.getAttribute('aria-label'), meta: r.closest('.ws-card')?.querySelector('.ws-meta')?.textContent || '', tag: r.querySelector('.host-tag')?.textContent || '',
  name: r.querySelector('.nm')?.textContent || '', text: r.textContent.replace(/\\s+/g, ' ').trim() }))`;
const rows = (page) => ev(page, ROWS);
const headings = (page) => ev(page, `[...document.querySelectorAll('.sb-tree > .host-heading')].map(h => [h.dataset.hostHeading, h.innerText.trim()])`);
const bufferText = (page, id) => ev(page, `(() => { const p = __loom.term.paneOf(${J(id)}); if (!p) return ''; const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i)?.translateToString(true) + '\\n'; return s; })()`);
const clickWs = (page, host, ws) => ev(page, `(() => { const r = document.querySelector('.t-row[data-host=${J(host)}][data-ws=${J(ws)}]'); if (!r) return false; r.click(); return true; })()`);
const shot = async (page, name) => { const s = await page.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(`${out}/${name}.png`, Buffer.from(s.data, 'base64')); };

const pageErrors = [];
// `fresh`: a tab of its own, so scripts another session injected into the first
// tab (the simulated Mac shell) do not reach it.
async function newPage(chrome, { fresh = false } = {}) {
  const page = fresh ? await openNewPage(chrome) : await openPage(chrome);
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => { pageErrors.push(d.exception?.description || d.text); console.error('page exception:', d.exception?.description || d.text); });
  const rec = [];
  page.on('Network.requestWillBeSent', ({ request }) => rec.push({ kind: 'http', method: request.method, url: request.url }));
  page.on('Network.webSocketCreated', ({ url }) => rec.push({ kind: 'ws', method: 'WS', url }));
  await page.send('Network.enable');
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1180, height: 820, deviceScaleFactor: 1, mobile: false });
  return { page, rec };
}
const open = async (page, base, tok) => {
  await page.send('Page.navigate', { url: `${base}/?t=${tok}` });
  await wait(() => ev(page, `document.documentElement.dataset.ready === '1'`), 'page ready', 30000);
};

try {
  const local = envFor('local');
  const remote = envFor('remote');
  local.token = token('a');
  remote.token = token('b');
  await startHost(local, { local: true });
  await startHost(remote, { local: false });
  const common = `${runtime}/common/shared`; // the same absolute path on both hosts
  const alpha = await project(local, 'alpha', `${local.work}/alpha`, { terminal: true });
  const lshared = await project(local, 'shared', common, { terminal: true });
  const beta = await project(remote, 'beta', `${remote.work}/beta`, { terminal: true });
  const rshared = await project(remote, 'shared', common, { terminal: true });
  ok(alpha.workspace.id && lshared.workspace.id && beta.workspace.id && rshared.workspace.id, 'each daemon has its own projects, workspaces and terminals (same name and same path on both for "shared")');

  const reg = await openRegister(local);
  // The shell declares the local host first; the router refuses a remote before it.
  await command(reg, { op: 'register', hostID: LOCAL_ID, name: '本机', kind: 'local', endpoint: `127.0.0.1:${local.port}`, bearer: local.token });
  const registerRemote = () => command(reg, { op: 'register', hostID: REMOTE_ID, name: '远端开发机', kind: 'remote', endpoint: `127.0.0.1:${remote.port}`, bearer: remote.token, capabilities: ['projects', 'terminals.flow'] });
  await registerRemote();

  const chrome = await launchBrowser([], process.env);
  let { page, rec } = await newPage(chrome);

  // ---- A. both hosts' projects at startup ----
  await open(page, local.base, local.token);
  await wait(async () => (await rows(page)).some((r) => r.name === 'beta'), 'the remote host\'s project is listed');
  let list = await rows(page);
  const projectsOf = (host) => list.filter((r) => r.project && r.host === host).map((r) => r.name).sort();
  ok(JSON.stringify(projectsOf('self')) === JSON.stringify(['alpha', 'shared']) && JSON.stringify(projectsOf(REMOTE_ID)) === JSON.stringify(['beta', 'shared']), `the sidebar lists both hosts' projects under their own host (${J(list.filter((r) => r.project).map((r) => [r.host === 'self' ? '本机' : '远端', r.name]))})`);
  const hostName = (r) => r.host === REMOTE_ID ? '远端开发机' : '本地';
  ok(J(await headings(page)) === J([['self', '本地'], [REMOTE_ID, '远端开发机']]), 'each machine is named once above its projects');
  ok(list.filter((r) => r.project).every((r) => !r.tag && r.label.includes(hostName(r))), 'projects identify their host to screen readers without repeating a visible badge');
  ok(await ev(page, `(() => {
    let host;
    return [...document.querySelectorAll('.sb-tree > .project-row, .sb-tree > .host-heading')].every(r => {
      if (r.dataset.hostHeading) { host = r.dataset.hostHeading; return true; }
      return r.dataset.host === host;
    });
  })()`), 'both projects named shared are under the right heading');
  const workspaces = list.filter((r) => r.ws);
  ok(workspaces.length === 4 && workspaces.every((r) => r.label.includes(hostName(r)) && !r.meta), 'workspace rows keep their accessible host without repeating their project name or host on a second line');
  ok(await ev(page, `document.querySelectorAll('#files .right-panel-tab').length === 3 && document.querySelectorAll('#files > header button[aria-label="收起右侧面板"]').length === 1 && !document.querySelector('.files-toolbar')`), 'files, history and delegates share one toolbar and collapse action');
  ok(!list.some((r) => r.text.includes('暂无项目')) && !list.some((r) => r.row), 'no 「暂无项目」 and no host status row while every host is up and has projects');
  ok(await ev(page, `document.querySelector('.hosts-item')?.textContent.trim() === '1 台远程'`), 'the status bar shows how many dev machines are up');
  await shot(page, 'A-both-hosts');

  // ---- C. same name and same path on two hosts never cross ----
  ok(await clickWs(page, 'self', lshared.workspace.id), 'the local "shared" row can be clicked');
  await wait(() => ev(page, `__loom.activeHostID() === 'self' && __loom.app.wsId === ${J(lshared.workspace.id)} && !!__loom.term.paneOf(${J(lshared.terminal.id)})`), 'local shared opened');
  ok(await ev(page, `__loom.app.ws.roots[0].path === ${J(common)} && __loom.app.ws.hostID === 'self'`), 'the local row opened the local daemon\'s workspace');
  await ev(page, `__loom.term.paneOf(${J(lshared.terminal.id)}).term.input('echo LOCAL_$((6*7))\\r', true)`);
  await wait(async () => (await bufferText(page, lshared.terminal.id)).includes('LOCAL_42'), 'local echo');
  ok(await clickWs(page, REMOTE_ID, rshared.workspace.id), 'the remote "shared" row (same name, same path) can be clicked');
  await wait(() => ev(page, `__loom.activeHostID() === ${J(REMOTE_ID)} && __loom.app.wsId === ${J(rshared.workspace.id)} && !!__loom.term.paneOf(${J(rshared.terminal.id)})`), 'remote shared opened');
  ok(await ev(page, `__loom.app.ws.roots[0].path === ${J(common)} && __loom.app.ws.hostID === ${J(REMOTE_ID)} && __loom.term.paneOf(${J(rshared.terminal.id)}).hostID === ${J(REMOTE_ID)}`), 'the remote row, with the same path, opened the remote daemon\'s workspace and terminal');
  await ev(page, `__loom.term.paneOf(${J(rshared.terminal.id)}).term.input('echo REMOTE_$((6*7))\\r', true)`);
  await wait(async () => (await bufferText(page, rshared.terminal.id)).includes('REMOTE_42'), 'remote echo');
  ok(!(await bufferText(page, rshared.terminal.id)).includes('LOCAL_42'), 'what was typed on the local host did not reach the remote terminal');
  const remoteTerms = await call(remote, 'GET', `/api/terminals?ws=${rshared.workspace.id}`);
  const localTerms = await call(local, 'GET', `/api/terminals?ws=${lshared.workspace.id}`);
  ok(remoteTerms.some((t) => t.id === rshared.terminal.id) && localTerms.some((t) => t.id === lshared.terminal.id) && !remoteTerms.some((t) => t.id === lshared.terminal.id), 'each terminal lives on the daemon of the row that opened it');
  list = await rows(page);
  ok(list.filter((r) => r.selected).length === 1 && list.find((r) => r.selected).host === REMOTE_ID && list.find((r) => r.selected).ws === rshared.workspace.id, 'only the remote "shared" row is selected, not the local one with the same name');

  // ---- F. settings page and the host menu ----
  await ev(page, `window.loom.command('settingsPanel')`);
  await wait(() => ev(page, `!!document.querySelector('.settings-tab[data-cat="hosts"]')`), '开发机 settings category');
  await ev(page, `document.querySelector('.settings-tab[data-cat="hosts"]').click()`);
  await wait(() => ev(page, `document.querySelectorAll('#settings-panel-hosts .host-card').length === 2`), 'a card per host').catch(async (e) => { console.log('settings DOM', await ev(page, `document.querySelector('#settings-panel-hosts')?.outerHTML`)); throw e; });
  ok(await ev(page, `[...document.querySelectorAll('#settings-panel-hosts .host-card')].map((c) => c.textContent).join('|').includes('远端开发机') && document.querySelector('#settings-panel-hosts').textContent.includes('已连接')`), 'the 开发机 settings page lists every host with its state');
  await shot(page, 'F-settings-hosts');
  await ev(page, `window.loom.command('settingsPanel')`);
  await ev(page, `document.querySelector('.hosts-item').click()`);
  await wait(() => ev(page, `!!document.querySelector('.menu[aria-label="远程"]')`), 'host menu');
  ok(await ev(page, `[...document.querySelectorAll('.menu[aria-label="远程"] button')].map((b) => b.textContent).join('|').includes('管理远程…')`), 'the status bar host menu lists the hosts and 「管理远程…」');
  await ev(page, `document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })); document.querySelector('.menu')?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);

  // ---- E. 「新建项目」 with a host selector ----
  const openDialog = async () => {
    await ev(page, `document.querySelector('#sidebar [aria-label="新建项目"]').click()`);
    await wait(() => ev(page, `!!document.querySelector('#np-name')`), 'new project dialog');
  };
  const closeDialog = async () => { await ev(page, `[...document.querySelectorAll('.dialog button, .modal button')].find((b) => b.textContent.trim() === '取消')?.click()`); await wait(() => ev(page, `!document.querySelector('#np-name')`), 'dialog closed'); };
  await openDialog();
  ok(await ev(page, `document.querySelector('#np-host')?.value === ${J(REMOTE_ID)}`), 'the dialog\'s position defaults to the host of the focused workspace (the remote)');
  ok(await ev(page, `[...document.querySelector('#np-host').options].map((o) => o.textContent).join('|')`).then((t) => t.includes('本地') && t.includes('远端开发机') && t.includes('已连接')), 'the selector lists every host with its state');
  await shot(page, 'E-new-project-dialog');
  await closeDialog();
  ok(await clickWs(page, 'self', alpha.workspace.id), 'back to a local workspace');
  await wait(() => ev(page, `__loom.activeHostID() === 'self' && __loom.app.wsId === ${J(alpha.workspace.id)}`), 'local alpha opened');
  await openDialog();
  ok(await ev(page, `document.querySelector('#np-host').value === 'self'`), 'with a local workspace focused the position defaults to the local host');
  // choose the remote, type a path that only exists there, browse it
  const gammaDir = `${remote.work}/gamma`;
  fs.mkdirSync(gammaDir, { recursive: true });
  await ev(page, `(() => { const s = document.querySelector('#np-host'); s.value = ${J(REMOTE_ID)}; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  const mark = rec.length;
  await ev(page, `document.querySelector('#np-path').value = ${J(gammaDir)}; document.querySelector('.path-field button').click()`);
  await wait(() => ev(page, `!!document.querySelector('.browse-list')`), 'browser dialog');
  // The local sidebar can concurrently discover repositories (repos=1).
  const browseRequests = () => rec.slice(mark).map((r) => new URL(r.url)).filter((u) => u.pathname.endsWith('/browse'));
  await wait(() => browseRequests().some((u) => u.pathname === `/api/hosts/${REMOTE_ID}/browse` && u.searchParams.get('path') === gammaDir), 'remote folder browser opened the requested directory');
  ok(!browseRequests().some((u) => u.pathname === '/api/browse' && (u.searchParams.get('repos') !== '1' || u.searchParams.get('path') === gammaDir)), 'the folder picker sent no local browse request');
  ok(await ev(page, `[...document.querySelectorAll('.dialog h2, .dialog .title, .modal h2, [role="dialog"] h2')].map((e) => e.textContent).join('|').includes('远端开发机')`), 'the browser says whose folders they are');
  await ev(page, `[...document.querySelectorAll('.dialog button, .modal button')].filter((b) => b.textContent.trim() === '取消').pop().click()`);
  await wait(() => ev(page, `!document.querySelector('.browse-list')`), 'browser closed');
  await ev(page, `(() => { const n = document.querySelector('#np-name'), p = document.querySelector('#np-path'); n.value = 'gamma'; p.value = ${J(gammaDir)}; })()`);
  const writeMark = rec.length;
  await ev(page, `[...document.querySelectorAll('.dialog button, .modal button')].find((b) => b.textContent.trim() === '创建').click()`);
  await wait(() => ev(page, `__loom.activeHostID() === ${J(REMOTE_ID)} && __loom.app.ws?.name && __loom.app.projects.some((p) => p.name === 'gamma')`), 'the page moved to the new project on the remote');
  const remoteProjects = await call(remote, 'GET', '/api/projects');
  const localProjects = await call(local, 'GET', '/api/projects');
  ok(remoteProjects.some((p) => p.name === 'gamma') && !localProjects.some((p) => p.name === 'gamma'), 'the project was created on the remote daemon and not on the local one');
  ok(!rec.slice(writeMark).some((r) => r.method === 'POST' && new URL(r.url).pathname === '/api/projects'), 'no write for it went to the local daemon');
  list = await rows(page);
  ok(list.some((r) => r.project && r.name === 'gamma' && r.host === REMOTE_ID && r.label.includes('远端开发机')) && list.filter((r) => r.ws && r.host === REMOTE_ID).every((r) => r.label.includes('远端开发机')), 'the new project is listed under the remote and labeled with its origin');

  // ---- D. disconnect the remote ----
  ok(await clickWs(page, 'self', alpha.workspace.id), 'local alpha again');
  await wait(() => ev(page, `__loom.activeHostID() === 'self' && __loom.app.wsId === ${J(alpha.workspace.id)} && !!__loom.term.paneOf(${J(alpha.terminal.id)})`), 'local alpha opened');
  const offlineMark = rec.length;
  await command(reg, { op: 'offline', hostID: REMOTE_ID });
  await ev(page, `__loom.hosts.refresh()`);
  await wait(async () => (await rows(page)).some((r) => r.row && r.host === REMOTE_ID && r.down && r.text.includes('连接中断')), 'the remote shows 连接中断');
  list = await rows(page);
  ok(['beta', 'shared', 'gamma'].every((n) => list.some((r) => r.project && r.host === REMOTE_ID && r.name === n)), 'the remote\'s projects stay listed while it is down (cached)');
  ok(list.find((r) => r.row).text.includes('缓存'), 'the status row says the projects are a cache and how old');
  await wait(() => ev(page, `document.querySelector('.hosts-item')?.textContent.trim() === '远程 0/1'`), 'the status bar host item counts it as down');
  await ev(page, `__loom.term.paneOf(${J(alpha.terminal.id)}).term.input('echo STILL_$((6*7))\\r', true)`);
  await wait(async () => (await bufferText(page, alpha.terminal.id)).includes('STILL_42'), 'local echo while the remote is down');
  await sleep(600);
  ok(!rec.slice(offlineMark).some((r) => r.url.includes(REMOTE_ID)), 'with the remote down, nothing was sent to it and the local terminal still takes input');
  await shot(page, 'D-remote-down');
  // opening the cached remote workspace is allowed; it is never answered by the local daemon
  const fallbackMark = rec.length;
  ok(await clickWs(page, REMOTE_ID, rshared.workspace.id), 'a cached remote workspace can be opened while the remote is down');
  await wait(() => ev(page, `__loom.activeHostID() === ${J(REMOTE_ID)} && __loom.app.wsId === ${J(rshared.workspace.id)}`), 'cached remote workspace focused');
  await sleep(800);
  // The local catalog becomes a background host. Its read-only summary
  // is expected even with a cached workspace on the disconnected host.
  const misplaced = rec.slice(fallbackMark).filter(({ method, url }) => {
    const u = new URL(url);
    if (url.includes(REMOTE_ID) || url.includes(rshared.workspace.id) || url.includes(rshared.terminal.id)) return true;
    if (u.origin === local.base && method === 'GET' && u.pathname === '/api/agents' && u.search === '?members=summary') return false;
    return /\/api\/(terminals|workspaces\/|agents)/.test(u.pathname);
  }).map(r => `${r.method} ${new URL(r.url).pathname}`);
  ok(misplaced.length === 0, 'while the remote is the focused host and down, no terminal or agent request went to the local daemon in its place' +
    (misplaced.length ? ' ' + misplaced.join(', ') : ''));
  // the dialog refuses a host that is down
  await openDialog();
  ok(await ev(page, `document.querySelector('#np-host').value === ${J(REMOTE_ID)} && document.querySelector('.path-field button').disabled === true`), 'a host that is down stays selected, with browsing disabled');
  ok(await ev(page, `document.querySelector('.host-pick-state')?.textContent.includes('连接后才能')`), 'and the dialog says to connect first');
  await ev(page, `(() => { document.querySelector('#np-name').value = 'delta'; document.querySelector('#np-path').value = ${J(`${remote.work}/delta`)}; })()`);
  const refuseMark = rec.length;
  await ev(page, `[...document.querySelectorAll('.dialog button, .modal button')].find((b) => b.textContent.trim() === '创建').click()`);
  await wait(() => ev(page, `[...document.querySelectorAll('.error-text')].some((e) => /尚未连接/.test(e.textContent))`), 'refusal message');
  ok(!rec.slice(refuseMark).some((r) => r.method === 'POST'), 'creating on a host that is down sent nothing, to it or to any other host');
  await closeDialog();
  // reload with the remote still down: its projects come from the cache and the page is not held up
  await ev(page, `window.__beforeReload = true`);
  const reloadMark = rec.length;
  await page.send('Page.reload');
  await wait(() => ev(page, `window.__beforeReload === undefined && document.documentElement.dataset.ready === '1'`), 'ready after reload with the remote down', 30000);
  await wait(async () => (await rows(page)).some((r) => r.project && r.host === REMOTE_ID && r.name === 'beta'), 'cached remote projects after reload');
  list = await rows(page);
  ok(list.some((r) => r.row && r.host === REMOTE_ID && r.text.includes('连接中断') && r.text.includes('缓存')), 'a reload with the remote down still lists its cached projects, with the state and age');
  await sleep(500);
  ok(!rec.slice(reloadMark).some((r) => r.url.includes(`/api/hosts/${REMOTE_ID}/`)), 'the reload sent nothing to the remote that is down, and was not held up by it');
  await shot(page, 'D-reload-cached');
  // the remote comes back
  await registerRemote();
  await ev(page, `__loom.hosts.refresh()`);
  await wait(async () => !(await rows(page)).some((r) => r.row && r.host === REMOTE_ID), 'the remote is up again');
  ok(true, 'the status row goes away when the remote is registered again');

  // ---- B. no local project: the page opens into the dev machine ----
  const empty = envFor('empty');
  empty.token = token('c');
  await startHost(empty, { local: true });
  const reg2 = await openRegister(empty);
  await command(reg2, { op: 'register', hostID: LOCAL_ID, name: '本机', kind: 'local', endpoint: `127.0.0.1:${empty.port}`, bearer: empty.token });
  await command(reg2, { op: 'register', hostID: REMOTE_ID, name: '远端开发机', kind: 'remote', endpoint: `127.0.0.1:${remote.port}`, bearer: remote.token, capabilities: ['projects', 'terminals.flow'] });
  const second = await newPage(chrome);
  await open(second.page, empty.base, empty.token);
  await wait(() => ev(second.page, `__loom.activeHostID() === ${J(REMOTE_ID)} && !!__loom.app.wsId`), 'the page opened into the dev machine', 30000);
  list = await rows(second.page);
  ok(!list.some((r) => r.text.includes('暂无项目')) && list.some((r) => r.project && r.host === REMOTE_ID), 'a local host with no project: the sidebar lists the dev machine\'s projects and not 「暂无项目」');
  ok(list.find((r) => r.selected)?.host === REMOTE_ID, 'and a workspace of the dev machine is open');
  await shot(second.page, 'B-empty-local-opens-remote');
  reg2.close();
  second.page.close();

  // ---- G. in the shell ----
  const shellPage = await newPage(chrome);
  const shellHosts = (extra = {}) => [
    { id: LOCAL_ID, name: '本机', kind: 'local', state: 'online', browserViaDevMachine: false },
    { id: REMOTE_ID, name: '远端开发机', kind: 'remote', state: extra.remote || 'online', attempt: extra.attempt || 0, max: 3,
      ...(typeof extra.browserViaDevMachine === 'boolean' ? { browserViaDevMachine: extra.browserViaDevMachine } : {}) },
    { id: DEV3, name: '备用开发机', kind: 'remote', state: 'deferred', message: '钥匙串需要你确认' },
    { id: DEV4, name: '旧开发机', kind: 'remote', state: 'needs-pairing', message: '设备凭据已失效' },
  ];
  await registerRemote();
  await shellPage.page.send('Page.addScriptToEvaluateOnNewDocument', { source: `
    window.__posts = [];
    window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } };
    window.loomNative = { hostID: ${J(LOCAL_ID)}, hosts: JSON.parse(localStorage.getItem('__e2e_hosts') || 'null') || ${J(shellHosts())} };` });
  await open(shellPage.page, local.base, local.token);
  const sp = shellPage.page;
  await wait(async () => (await rows(sp)).some((r) => r.project && r.host === REMOTE_ID), 'shell: remote projects listed');
  list = await rows(sp);
  ok(list.some((r) => r.row && r.host === DEV3 && r.text.includes('待连接') && r.text.includes('连接')) && list.some((r) => r.row && r.host === DEV4 && r.text.includes('需重新配对')), 'a host that waits for the user and one that needs pairing each get a status row with their state');
  const byHost = new Map(await headings(sp));
  ok(byHost.get(LOCAL_ID) === '本机' && byHost.get(REMOTE_ID) === '远端开发机', 'the shell labels groups with the actual local and remote host names');
  await ev(sp, `(() => { const row = document.querySelector('.host-row[data-host="${DEV3}"]'); row._keep = 1; row.querySelector('.host-action')._keep = 1; __loom.sidebar.render(); })()`);
  ok(await ev(sp, `document.querySelector('.host-row[data-host="${DEV3}"]')?._keep === 1 && document.querySelector('.host-row[data-host="${DEV3}"] .host-action')?._keep === 1`), 'a redraw that changes nothing keeps a host\'s status row and its button (hover and focus survive)');
  await ev(sp, `document.querySelector('.host-row[data-host="${DEV3}"] .host-action').click(); document.querySelector('.host-row[data-host="${DEV4}"] .host-action').click()`);
  const posts = await ev(sp, `window.__posts.filter((m) => m.type === 'hostAction')`);
  ok(posts.some((m) => m.op === 'connect' && m.hostID === DEV3) && posts.some((m) => m.op === 'pair' && m.hostID === DEV4), 'the one-click actions ask the shell: connect the deferred host, pair the old one (nothing is dialled by the page)');
  await shot(sp, 'G-shell-hosts');
  await ev(sp, `document.querySelector('#sidebar [aria-label="新建项目"]').click()`);
  await wait(() => ev(sp, `!!document.querySelector('#np-host')`), 'dialog in shell');
  ok(await ev(sp, `[...document.querySelector('#np-host').options].some((o) => o.textContent.includes('配对新远程'))`), 'in the shell the selector ends with 「＋ 配对新远程…」');
  await ev(sp, `(() => { const s = document.querySelector('#np-host'); s.value = '__add-host__'; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  ok(await ev(sp, `window.__posts.some((m) => m.type === 'hostAction' && m.op === 'add') && document.querySelector('#np-host').value !== '__add-host__'`), 'choosing it asks the shell to pair and leaves the selection where it was');
  await ev(sp, `[...document.querySelectorAll('.dialog button, .modal button')].find((b) => b.textContent.trim() === '取消').click()`);

  // ---- H1. leaving a host takes its terminal and browser views with it ----
  // While the host is still the active one, its panes are torn down exactly as a
  // same-host workspace switch takes them down, and its browser pane sends an
  // invisible frame naming that host. A frame sent after the page moved could
  // only name the new host, and the shell would leave the old native view on
  // screen (D45 regression).
  ok(await clickWs(sp, LOCAL_ID, alpha.workspace.id), 'open the local workspace before leaving it');
  await wait(() => ev(sp, `__loom.activeHostID() === ${J(LOCAL_ID)} && __loom.app.wsId === ${J(alpha.workspace.id)} && !!__loom.term.paneOf(${J(alpha.terminal.id)})`), 'the local workspace and terminal are open');
  await ev(sp, `__loom.term.paneOf(${J(alpha.terminal.id)}).focus(); true`);
  ok(await ev(sp, `document.activeElement?.closest?.('.pane[data-term]')?.dataset.term === ${J(alpha.terminal.id)}`), 'the local terminal owns the keyboard focus');
  // The shell owns the tab catalog; simulate its push so the pane has a tab.
  await ev(sp, `window.loom.browser({ type: 'tabs', hostID: ${J(LOCAL_ID)}, ws: __loom.app.wsId, revision: 5, active: 'b1',
    tabs: [{ id: 'b1', ws: __loom.app.wsId, url: 'https://example.com/', title: 'e2e', active: true }] })`);
  await wait(() => ev(sp, `__loom.browser._debug.tabs.some((t) => t.id === 'b1')`), 'the local browser catalog has a tab');
  ok(await ev(sp, `!!__loom.browser.newBrowserPane({ tab: 'b1', focus: false })`), 'a local browser pane exists');
  await wait(() => ev(sp, `__loom.browser._debug.panes.size === 1`), 'the browser pane is registered');
  const localPane = await ev(sp, `[...__loom.browser._debug.panes.values()][0].key`);
  const frameMark = await ev(sp, `window.__posts.length`);
  await ev(sp, `__loom.browser._debug.flushFrames(); true`);
  await sleep(300);
  const localFrames = await ev(sp, `window.__posts.filter((m) => m.type === 'browserFrame').map((m) => [m.pane, m.hostID, m.visible])`);
  ok(localFrames.some(([pane, hostID]) => pane === localPane && hostID === LOCAL_ID), `the local pane frames name their own host (${J(localFrames)}, pane ${J(localPane)})`);
  ok(await clickWs(sp, REMOTE_ID, beta.workspace.id), 'switch to the dev machine');
  await wait(() => ev(sp, `__loom.activeHostID() === ${J(REMOTE_ID)} && __loom.app.wsId === ${J(beta.workspace.id)} && !!__loom.term.paneOf(${J(beta.terminal.id)})`), 'the dev machine\'s workspace is open');
  const framesAfter = await ev(sp, `window.__posts.slice(${frameMark})`);
  ok(framesAfter.some((m) => m.type === 'browserFrame' && m.pane === localPane && m.hostID === LOCAL_ID && m.visible === false),
    'leaving the host hides its native browser view, and the frame names that host');
  ok(await ev(sp, `!document.querySelector('.pane[data-term=${JSON.stringify(alpha.terminal.id)}]')`), 'the left host\'s terminal pane is no longer in the page');
  ok(await ev(sp, `document.querySelectorAll('.term-body .ctx-space:not([hidden])').length === 1`), 'exactly the current host\'s context space is shown');
  ok(await ev(sp, `!document.activeElement?.closest?.('.pane[data-term]')`), 'keyboard focus is not left on the old host\'s terminal');
  ok(await ev(sp, `__loom.browser._debug.panes.size === 0`), 'and its browser panes are gone');

  // focus the remote, then the shell reports it dropped: the status bar names it and offers the reconnect
  ok(await clickWs(sp, REMOTE_ID, beta.workspace.id), 'open the remote\'s workspace');
  await wait(() => ev(sp, `__loom.activeHostID() === ${J(REMOTE_ID)} && __loom.app.wsId === ${J(beta.workspace.id)} && !!__loom.term.paneOf(${J(beta.terminal.id)})`), 'remote opened in shell');
  ok(await ev(sp, `(() => { const cur = [...document.querySelectorAll('.sb-tree .t-row[aria-selected="true"]')]; return cur.length === 1 && cur[0].dataset.ws === ${J(beta.workspace.id)} && cur[0].dataset.host === ${J(REMOTE_ID)}; })()`), 'with a dev machine\'s workspace open, exactly one row of the whole list is current: that workspace (no row of another host is marked)');
  await ev(sp, `window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hosts', hosts: ${J(shellHosts({ remote: 'offline', attempt: 1 }))} } }))`);
  await wait(() => ev(sp, `document.querySelector('#statusbar [data-key="reconnect"]')?.textContent.includes('连接中断（重连 1/3）')`), 'status bar names the focused host');
  ok(await ev(sp, `document.querySelector('#statusbar [data-key="reconnect"]').textContent.includes('远端开发机')`), 'the status bar item names the focused dev machine, not "argo"');
  // L1: the host row's action keeps keyboard focus when a redraw replaces the
  // row (the attempt counter changes its text).
  await wait(() => ev(sp, `!!document.querySelector('.host-row[data-host="${REMOTE_ID}"] .host-action')`), 'the dropped host row has its action');
  await ev(sp, `document.querySelector('.host-row[data-host="${REMOTE_ID}"] .host-action').focus(); true`);
  await ev(sp, `window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hosts', hosts: ${J(shellHosts({ remote: 'offline', attempt: 2 }))} } }))`);
  await wait(() => ev(sp, `document.querySelector('#statusbar [data-key="reconnect"]')?.textContent.includes('2/3')`), 'the second reconnect attempt is shown');
  ok(await ev(sp, `(() => { const a = document.activeElement; return !!a?.classList?.contains('host-action') && a.closest('.host-row')?.dataset.host === ${J(REMOTE_ID)}; })()`), 'a redraw that changes the host row keeps focus on that host\'s action button');
  await ev(sp, `window.__posts.length = 0; document.querySelector('#statusbar [data-key="reconnect"]').click()`);
  ok(await ev(sp, `window.__posts.some((m) => m.type === 'hostAction' && m.op === 'reconnect' && m.hostID === ${J(REMOTE_ID)})`), 'its button asks the shell to reconnect that host');
  await shot(sp, 'G-shell-remote-down');
  // reload: the shell lists the remote as connecting (no route yet): the page opens the remembered workspace from its cache
  await ev(sp, `localStorage.setItem('__e2e_hosts', ${J(JSON.stringify(shellHosts({ remote: 'connecting' })))})`);
  await command(reg, { op: 'offline', hostID: REMOTE_ID });
  await ev(sp, `window.__beforeReload = true`);
  const restoreMark = shellPage.rec.length;
  await sp.send('Page.reload');
  await wait(() => ev(sp, `window.__beforeReload === undefined && document.documentElement.dataset.ready === '1'`), 'ready while the remote is still connecting', 30000);
  ok(await ev(sp, `__loom.activeHostID() === ${J(REMOTE_ID)} && __loom.app.wsId === ${J(beta.workspace.id)}`), 'the page opens the workspace the user was last in, on its own host, while that host is still connecting');
  list = await rows(sp);
  ok(list.some((r) => r.project && r.host === REMOTE_ID && r.name === 'beta'), 'the cached projects of that host are listed meanwhile');
  await sleep(500);
  ok(!shellPage.rec.slice(restoreMark).some((r) => r.url.includes(`/api/hosts/${REMOTE_ID}/`)), 'nothing was sent to the host that is not up yet, and nothing was answered by the local daemon in its place');
  // the route is registered and the shell says online: the terminal attaches
  await registerRemote();
  await ev(sp, `window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hosts', hosts: ${J(shellHosts())} } }))`);
  await wait(() => ev(sp, `__loom.term.workspaceStatus() === 'ready' && !!__loom.term.paneOf(${J(beta.terminal.id)})`), 'the remote\'s terminal attached after it connected', 30000);
  ok(true, 'once the host is up the page reads its terminals again and the cached layout reattaches the same terminal');

  // ---- I. third-party cookies: one switch per host, each applied to its own browser store ----
  const cookieState = (hostID, allowThirdParty, status = 'applied') => ev(sp, `(() => {
    const n = window.loomNative; (n.browserCookies = n.browserCookies || {})[${J(hostID)}] = { allowThirdParty: ${allowThirdParty}, status: ${J(status)} };
    window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'browserCookies', hostID: ${J(hostID)}, allowThirdParty: ${allowThirdParty}, status: ${J(status)} } }));
  })()`);
  const cookieSwitches = () => ev(sp, `[...document.querySelectorAll('#settings [data-key="browserCookies"]')].map((x) => ({ host: x.dataset.host, label: x.getAttribute('aria-label'), checked: x.getAttribute('aria-checked'), disabled: x.getAttribute('aria-disabled') }))`);
  await cookieState(LOCAL_ID, true);
  await cookieState(REMOTE_ID, true);
  ok(await ev(sp, `window.loom.command('settingsPanel')`), 'open settings');
  await wait(() => ev(sp, `!!document.querySelector('#settings:not([hidden]) .settings-tab')`), 'settings visible');
  await ev(sp, `document.querySelector('#settings .settings-tab[data-cat="browser"]').click()`);
  await wait(() => ev(sp, `document.querySelector('#settings-panel-browser')?.hidden === false`), 'browser category visible');
  let switches = await cookieSwitches();
  ok(switches.length === 2 && switches[0].host === LOCAL_ID && switches[1].host === REMOTE_ID, 'a host the shell reported a browser store for has a row, the others (deferred, needs pairing) have none, in the host order');
  ok(switches[0].label.includes('本机') && switches[1].label.includes('远端开发机'), 'with several hosts each row names its host');
  await ev(sp, `window.__posts.length = 0; document.querySelector('#settings [data-key="browserCookies"][data-host="${REMOTE_ID}"]').click()`);
  const cookiePosts = await ev(sp, `window.__posts.filter((m) => m.type === 'browserCookies')`);
  ok(cookiePosts.length === 1 && cookiePosts[0].hostID === REMOTE_ID && cookiePosts[0].allowThirdParty === false, 'the remote\'s switch asks the shell about the remote\'s store only (hostID of that row, not the focused host\'s by accident)');
  switches = await cookieSwitches();
  ok(switches[1].checked === 'true', 'the switch does not move before the shell answers');
  await cookieState(REMOTE_ID, false);
  await wait(async () => (await cookieSwitches())[1]?.checked === 'false', 'the remote\'s row turns off after its answer');
  switches = await cookieSwitches();
  ok(switches[0].checked === 'true', 'the local host\'s row keeps its own policy');
  await ev(sp, `window.__posts.length = 0; document.querySelector('#settings [data-key="browserCookies"][data-host="${LOCAL_ID}"]').click()`);
  const localPosts = await ev(sp, `window.__posts.filter((m) => m.type === 'browserCookies')`);
  ok(localPosts.length === 1 && localPosts[0].hostID === LOCAL_ID && localPosts[0].allowThirdParty === false, 'while the remote is the focused host, the local row still asks about the local store');
  await cookieState(LOCAL_ID, true, 'unsupported');
  await wait(async () => (await cookieSwitches())[0]?.disabled === 'true', 'a store that cannot deliver disables its own row');
  switches = await cookieSwitches();
  ok(switches[1].disabled === 'false' && switches[1].checked === 'false', 'and leaves the other host\'s row as it was');
  await shot(sp, 'I-cookies-per-host');
  await ev(sp, `document.querySelector('.settings-back')?.click()`);
  await wait(() => ev(sp, `document.getElementById('settings').hidden`), 'settings closed');

  // ---- N3/F9: a host removed from the shell's saved list loses its page storage ----
  // The shell cannot clear this origin's localStorage; the page does it when
  // the shell's authoritative host list no longer has the host. Another host's
  // keys and window-wide settings stay.
  const DEV5 = '55555555-5555-4555-8555-555555555555';
  const hostKeys = [`loom.ws.${DEV5}.w1`, `loom.lastWs.${DEV5}`, `loom.layout.savedAt.${DEV5}.w1`, `loom.closed.${DEV5}.w1`, `loom.hostCatalog.${DEV5}`, `loom.layout.stash.${DEV5}`, `loom.sidebar.repoHint.off.${DEV5}`];
  await ev(sp, `window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hosts', hosts: ${J([...shellHosts(), { id: DEV5, name: '待删除开发机', kind: 'remote', state: 'online' }])} } }))`);
  await wait(() => ev(sp, `__loom.hosts.views().some((v) => v.id === '${DEV5}')`), 'the extra saved host is listed');
  const storageAfterRemove = await ev(sp, `(() => {
    for (const key of ${J(hostKeys)}) localStorage.setItem(key, 'x');
    localStorage.setItem('loom.layout.owner', '${DEV5}');
    localStorage.setItem('loom.ws.${LOCAL_ID}.keep', 'keep');
    localStorage.setItem('loom.settings', '{"termFont":15}');
    // The shell event applies the removal synchronously. Snapshot in this
    // turn so an unrelated settings save cannot replace the fixture record.
    window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hosts', hosts: ${J(shellHosts())} } }));
    return {
      gone: ${J(hostKeys)}.map((k) => localStorage.getItem(k)),
      owner: localStorage.getItem('loom.layout.owner'),
      keptKey: localStorage.getItem('loom.ws.${LOCAL_ID}.keep'),
      settings: localStorage.getItem('loom.settings'),
    };
  })()`);
  ok(await ev(sp, `!__loom.hosts.views().some((v) => v.id === '${DEV5}')`), 'the extra host is gone from the shell list');
  ok(storageAfterRemove.gone.every((v) => v === null), 'the removed host\'s layout, recents and cached catalog are gone');
  ok(storageAfterRemove.owner === null, 'the removed host no longer owns the origin\'s layout');
  ok(storageAfterRemove.keptKey === 'keep' && storageAfterRemove.settings === '{"termFont":15}', 'another host\'s key and window settings are untouched');

  // ---- J. R2/R3: a dev machine's loopback stays on the dev machine ----
  // The shell's host row says whether that host's browser really egresses
  // through it. With direct egress, a terminal link and a port row must not
  // send `browser open`; the shell's tunnel (system browser) is the only path.
  const setEgress = async (on) => {
    await ev(sp, `window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hosts', hosts: ${J(shellHosts({ browserViaDevMachine: on }))} } }))`);
    await wait(() => ev(sp, `__loom.hosts.views().find((v) => v.id === ${J(REMOTE_ID)})?.browserViaDevMachine === ${on}`), `browser egress ${on ? 'on' : 'off'} reached the page`);
  };
  const linkPoint = (needle, occurrence) => ev(sp, `(() => {
    const p = __loom.term.paneOf(${J(beta.terminal.id)});
    if (!p) return null;
    const b = p.term.buffer.active;
    let found = -1, n = -1;
    for (let i = 0; i < b.length; i++) {
      const line = b.getLine(i); if (!line) continue;
      const text = line.translateToString(true);
      if (!text.includes(${J(needle)})) continue;
      n++; if (n === ${occurrence}) { found = i; break; }
    }
    if (found < 0) return null;
    const text = b.getLine(found).translateToString(true);
    const col = text.indexOf(${J(needle)});
    const screen = p.el.querySelector('.xterm-screen').getBoundingClientRect();
    const cw = screen.width / p.term.cols, ch = screen.height / p.term.rows;
    return { x: screen.left + (col + 2) * cw, y: screen.top + (found - b.viewportY + 0.5) * ch };
  })()`);
  const clickPoint = async (p, modifiers = 0) => {
    assertPoint(p);
    await sp.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: p.x, y: p.y, modifiers });
    await sleep(80);
    await sp.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: p.x, y: p.y, button: 'left', clickCount: 1, modifiers });
    await sp.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: p.x, y: p.y, button: 'left', clickCount: 1, modifiers });
    await sleep(200);
  };
  const assertPoint = (p) => { if (!p) throw new Error('link point missing'); };
  const LINK_URL = 'http://localhost:3000/docs?x=1';
  await setEgress(false);
  await ev(sp, `__loom.term.paneOf(${J(beta.terminal.id)}).focus(); __loom.term.refitAll(); true`);
  await ev(sp, `__loom.term.paneOf(${J(beta.terminal.id)}).term.input('echo ${LINK_URL}\\r', true)`);
  // The command echo can arrive a frame before the line we actually click.
  await wait(() => linkPoint(LINK_URL, 1), 'the dev machine terminal displays the echoed link');
  const linkOpenBefore = await ev(sp, `window.__posts.filter((m) => m.type === 'browser' && m.op === 'open').length`);
  await clickPoint(await linkPoint(LINK_URL, 1), 2); // Ctrl+click: Argo on Linux
  await wait(() => ev(sp, `document.querySelector('.dialog h2')?.textContent === 'Argo 浏览器打不开这个端口'`), 'egress off: the terminal link explains the boundary');
  ok(await ev(sp, `window.__posts.filter((m) => m.type === 'browser' && m.op === 'open').length === ${linkOpenBefore}`),
    'egress off: a dev-machine terminal loopback link sends no browser open');
  // X3: the system-browser exit keeps the path/query and goes through the tunnel.
  await ev(sp, `document.querySelector('.dialog footer .btn.primary').click(); true`);
  await wait(() => ev(sp, `!document.querySelector('.dialog')`), 'the boundary notice closes');
  const forwarded = await ev(sp, `window.__posts.filter((m) => m.type === 'openPort').at(-1)`);
  ok(forwarded?.port === 3000 && forwarded?.path === '/docs?x=1' && forwarded?.secure !== true && forwarded?.hostID === REMOTE_ID,
    `egress off: the forwarded system open keeps port/path/query (${JSON.stringify(forwarded)})`);
  ok(!(await ev(sp, `window.__posts.some((m) => m.type === 'openExternal')`)),
    'egress off: the dev-machine loopback never goes to the Mac default browser');

  // X5: the link menu's system action is the same boundary. Shift+Ctrl is the
  // system chord on Linux; it must use the tunnel too.
  let systemForwarded = false;
  for (let attempt = 0; attempt < 4 && !systemForwarded; attempt++) {
    const mark = await ev(sp, `window.__posts.length`);
    await ev(sp, `__loom.term.paneOf(${J(beta.terminal.id)}).focus(); __loom.term.refitAll(); true`);
    await clickPoint(await linkPoint(LINK_URL, 1), 10);
    await sleep(250);
    systemForwarded = await ev(sp, `window.__posts.slice(${mark}).some((m) => m.type === 'openPort' && m.port === 3000 && m.path === '/docs?x=1')`);
    ok(!(await ev(sp, `window.__posts.slice(${mark}).some((m) => m.type === 'openExternal')`)),
      'the system chord never hands a dev-machine loopback to the Mac default browser');
  }
  ok(systemForwarded, 'the system chord forwards the dev-machine loopback through the tunnel');

  await setEgress(true);
  const linkOpenMark = await ev(sp, `window.__posts.length`);
  // A terminal can scroll between reading the link's pixel and pressing it;
  // re-point and retry until the production gesture reaches the link.
  let linkOpened = false;
  for (let attempt = 0; attempt < 6 && !linkOpened; attempt++) {
    await ev(sp, `__loom.term.paneOf(${J(beta.terminal.id)}).focus(); __loom.term.refitAll(); true`);
    await clickPoint(await linkPoint(LINK_URL, 1), 2);
    await sleep(250);
    linkOpened = await ev(sp, `window.__posts.slice(${linkOpenMark}).some((m) => m.type === 'browser' && m.op === 'open' && typeof m.url === 'string' && m.url.startsWith('http://localhost:3000/docs?x=1'))`);
  }
  ok(linkOpened, 'egress on: a dev-machine terminal loopback link opens Argo normally');
  // R3: the port popover follows the same egress state.
  const devPort = await freePort();
  await ev(sp, `__loom.term.paneOf(${J(beta.terminal.id)}).term.input('python3 -m http.server ${devPort} --bind 127.0.0.1\\r', true)`);
  await wait(() => ev(sp, `(() => { const e = document.querySelector('.sb-item.ports'); return e && !e.hidden && e.querySelector('.sb-count')?.textContent === '1'; })()`),
    'the dev machine\'s listening port is counted', 30000);
  await setEgress(false);
  await ev(sp, `document.querySelector('.sb-item.ports').click(); true`);
  await wait(() => ev(sp, `!!document.querySelector('.ports-pop .ports-row')`), 'the port popover opens on the dev machine');
  ok(await ev(sp, `!!document.querySelector('.ports-pop .ports-row button[title="远程浏览器未出网：用系统浏览器打开"]')`),
    'egress off: the dev port row marks Argo as blocked');
  const portOpenBefore = await ev(sp, `window.__posts.filter((m) => m.type === 'browser' && m.op === 'open').length`);
  await ev(sp, `window.__portOpenUrls = []; __loom.bus.on('open-url', (m) => window.__portOpenUrls.push(m)); true`);
  await ev(sp, `document.querySelector('.ports-pop .ports-row button[title="远程浏览器未出网：用系统浏览器打开"]').click(); true`);
  await wait(() => ev(sp, `document.querySelector('.dialog h2')?.textContent === 'Argo 浏览器打不开这个端口'`), 'the port row explains the boundary');
  ok(await ev(sp, `window.__portOpenUrls.length === 0`), 'egress off: the port row does not even ask the browser to open');
  ok(await ev(sp, `window.__posts.filter((m) => m.type === 'browser' && m.op === 'open').length === ${portOpenBefore}`),
    'egress off: the dev port row sends no browser open');
  await ev(sp, `document.querySelector('.dialog footer .btn').click(); document.querySelector('.sb-item.ports').click(); true`);
  await setEgress(true);
  await ev(sp, `document.querySelector('.sb-item.ports').click(); true`);
  await wait(() => ev(sp, `!!document.querySelector('.ports-pop .ports-row button[title="在 Argo 浏览器打开"]')`),
    'egress on: the dev port row allows Argo');
  // Open another link while the old pane is still waiting for the Mac to
  // close its group. Its native receipt must not swallow the second link.
  await ev(sp, `(() => {
    const pane = [...__loom.browser._debug.panes.values()][0];
    window.__closing = pane.id;
    window.__closeResult = __loom.term.closePane(pane.key);
  })()`);
  await wait(() => ev(sp, `!!__loom.browser._debug.panes.get(window.__closing)?.groupCloseRequest`), 'first browser group awaits the native close receipt');
  const portAllowMark = await ev(sp, `window.__posts.length`);
  await ev(sp, `document.querySelector('.ports-pop .ports-row button[title="在 Argo 浏览器打开"]').click(); true`);
  await wait(() => ev(sp, `window.__posts.slice(${portAllowMark}).some((m) => m.type === 'browser' && m.op === 'open' && m.url === 'http://localhost:${devPort}/')`),
    'egress on: the dev port row opens Argo');
  ok(true, 'egress on: the dev port row opens the port in the Argo browser');
  ok(await ev(sp, `(() => {
    const first = __loom.browser._debug.panes.get(window.__closing);
    const opened = window.__posts.slice(${portAllowMark}).find(m => m.type === 'browser' && m.op === 'open');
    return !!first?.groupCloseRequest && !!opened.group && opened.group !== first.st.group;
  })()`), 'the new port opens in a different group while the first is closing');
  await ev(sp, `(() => {
    const pending = window.__posts.findLast(m => m.op === 'groupClosePrepare');
    __loom.browser.onNativeBrowser({ ...pending, type: 'groupCloseResult', ok: true });
  })()`);
  await wait(() => ev(sp, `window.__posts.some(m => m.op === 'groupClosed')`), 'the first browser group is closed on the correct host');
  await ev(sp, `(async () => {
    const pending = window.__posts.findLast(m => m.op === 'groupClosed');
    __loom.browser.onNativeBrowser({ ...pending, type: 'groupCloseResult', ok: true });
    await window.__closeResult;
  })()`);
  ok(await ev(sp, `!__loom.browser._debug.panes.has(window.__closing) && __loom.browser._debug.panes.size === 1`), 'confirming the first close preserves the newly opened pane');

  // ---- H. a page served by an ordinary serve never asks for the host directory ----
  const plain = await newPage(chrome, { fresh: true });
  await open(plain.page, remote.base, remote.token);
  await wait(async () => (await rows(plain.page)).some((r) => r.project && r.name === 'beta'), 'the ordinary serve\'s own projects are listed');
  await sleep(800);
  ok(!plain.rec.some((r) => new URL(r.url).pathname === '/api/hosts'), 'a page whose daemon is not the desktop router sends no /api/hosts request (so nothing 404s in its console)');
  ok(await ev(plain.page, `!document.querySelector('.hosts-item') && !document.querySelector('.sb-tree .host-row')`), 'and shows one host: no host menu, no host rows');
  plain.page.close();

  ok(pageErrors.length === 0, `the pages threw no exception during the whole run (${pageErrors.length})`);
  console.log(`\n${out}: checks passed`);
} catch (e) {
  console.error('e2e-multihost-sidebar failed:', e);
  process.exitCode = 1;
} finally {
  // The fixture closes the browser, every page/socket and every daemon on a
  // pass and on a failure alike; the process then exits by itself instead of
  // hanging on an open handle until the runner's timeout.
  await cleanup();
}
