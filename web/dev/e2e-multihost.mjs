#!/usr/bin/env node
// U133/D41 P0 two-host end-to-end. A `serve --local` page is the page's own
// daemon (host `self`); a second loomd is registered through the native test
// channel (`/api/hosts/register`) as a remote host. Both daemons and ptyds run
// in this script's private HOME/XDG tree.
//
// What it proves on a real page:
//   - a single-host page never reads /api/hosts (no new request in self mode);
//   - focusing the remote host sends every /api/* request and every WebSocket
//     through /api/hosts/<id>/… (a bypass of the host client shows up here);
//   - the remote workspace, terminal and its IO socket work through the proxy;
//   - a slow answer from the host the page left does not land in the new focus
//     (CDP Fetch holds the old host's workspace list while the page moves on);
//   - an unknown host sends nothing; an offline host is reported, not replaced
//     by the local one; back on `self` the leaf URLs are the unprefixed ones.
//
// Usage: node web/dev/e2e-multihost.mjs [--loomd <path>] [--shots <dir>]
import fs from 'node:fs';
import { loomdBinary, shotsDir } from './e2e-args.mjs';
import { createFixture } from './multihost-fixture.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-multihost');
const { checks, ok, wait, envFor, startHost, command, openRegister, call, cleanup, token, launchBrowser, openPage } = createFixture({ binary, out });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const ev = (page, js) => page.evaluate(js);
const J = JSON.stringify;
const pathOf = (url) => { const u = new URL(url); return u.pathname + u.search; };
// fetch() inputs the page issues are relative paths.
const pagePath = (url) => { const u = new URL(url, 'http://x'); return u.pathname + u.search; };

try {
  const local = envFor('local');
  const remote = envFor('remote');
  local.token = token('a');
  remote.token = token('b');
  const LOCAL_ID = '11111111-1111-4111-8111-111111111111';
  const REMOTE_ID = '22222222-2222-4222-8222-222222222222';
  const GHOST_ID = '33333333-3333-4333-8333-333333333333';
  const REMOTE_PREFIX = `/api/hosts/${REMOTE_ID}/`;

  // Each daemon gets its own ptyd socket.
  await startHost(local, { local: true });
  await startHost(remote, { local: false });

  const chrome = await launchBrowser([], process.env);
  const page = await openPage(chrome);
  const rec = [];
  page.on('Network.requestWillBeSent', ({ request }) => rec.push({ kind: 'http', method: request.method, url: request.url }));
  page.on('Network.webSocketCreated', ({ url }) => rec.push({ kind: 'ws', method: 'WS', url }));
  const pageErrors = [];
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => { pageErrors.push(d.exception?.description || d.text); console.error('page exception:', d.exception?.description || d.text); });
  page.on('Runtime.consoleAPICalled', ({ type, args }) => { if (type === 'error') console.error('page console.error:', args.map((x) => x.value ?? x.description).join(' ')); });
  await page.send('Network.enable');
  await page.send('Runtime.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1100, height: 800, deviceScaleFactor: 1, mobile: false });

  // ---- 1. a single-host page: the existing requests only ----
  await page.send('Page.navigate', { url: `${local.base}/?t=${local.token}` });
  await wait(() => ev(page, `document.documentElement.dataset.ready === '1'`), 'page ready');
  await sleep(500);
  const apiPaths = () => rec.filter((r) => new URL(r.url).pathname.startsWith('/api/')).map((r) => new URL(r.url).pathname);
  ok(apiPaths().length > 0, 'the page talked to its own daemon on boot');
  ok(apiPaths().filter((p) => p === '/api/hosts').length === 1 && !apiPaths().some((p) => p.startsWith('/api/hosts/')), 'the page asks its own daemon who else exists exactly once, at boot, and sends nothing through a host prefix');
  ok(await ev(page, `__loom.activeHostID() === 'self' && __loom.hostDirectory().list().length === 1`), 'the directory holds only the page\'s own daemon');

  // ---- 1b. the one-time storage migration, on a real page load ----
  await ev(page, `(() => { localStorage.removeItem('loom.hostScope');
    localStorage.setItem('loom.ws.legacyw', JSON.stringify({ ctx: 'root:/legacy', contexts: {} }));
    localStorage.setItem('loom.layout.savedAt.legacyw', '7');
    localStorage.setItem('loom.lastWs', JSON.stringify('legacyw'));
    localStorage.setItem('loom.sidebar.projects.collapsed', JSON.stringify(['p1']));
    localStorage.setItem('loom.settings', JSON.stringify({ termFont: 15 })); })()`);
  await ev(page, `window.__beforeReload = true`);
  await page.send('Page.reload');
  await wait(() => ev(page, `window.__beforeReload === undefined && document.documentElement.dataset.ready === '1'`), 'page ready after reload');
  const migrated = await ev(page, `JSON.stringify(['loom.ws.self.legacyw', 'loom.layout.savedAt.self.legacyw', 'loom.lastWs.self', 'loom.sidebar.projects.collapsed.self', 'loom.ws.legacyw', 'loom.lastWs', 'loom.sidebar.projects.collapsed', 'loom.hostScope', 'loom.settings'].map((k) => localStorage.getItem(k)))`);
  ok(JSON.stringify(JSON.parse(migrated).map((v) => v !== null)) === JSON.stringify([true, true, true, true, false, false, false, true, true]) && JSON.parse(migrated)[8] === JSON.stringify({ termFont: 15 }), 'a reload moved the unscoped layout/sidebar keys to their host-scoped names once, removed the old ones, set the marker, and left loom.settings alone: ' + migrated);

  // ---- 2. register the hosts and prepare data on the remote ----
  const reg = await openRegister(local);
  await command(reg, { op: 'register', hostID: LOCAL_ID, name: '本机', kind: 'local', endpoint: `127.0.0.1:${local.port}`, bearer: local.token });
  await command(reg, { op: 'register', hostID: REMOTE_ID, name: '远端开发机', kind: 'remote', endpoint: `127.0.0.1:${remote.port}`, bearer: remote.token, capabilities: ['projects', 'terminals.flow'] });
  const directory = await call(local, 'GET', '/api/hosts');
  ok(directory.some((h) => h.id === REMOTE_ID && h.state === 'online' && h.kind === 'remote'), 'the local serve lists the registered remote as online');

  const remoteDir = `${remote.work}/remote-project`;
  fs.mkdirSync(remoteDir, { recursive: true });
  const remoteProject = await call(remote, 'POST', '/api/projects', { name: 'remote-only', path: remoteDir });
  const remoteWs = remoteProject.workspace;
  const remoteTerm = await call(remote, 'POST', '/api/terminals', { ws: remoteWs.id, cwd: remoteDir, context: 'root:' + remoteDir, command: ['/bin/bash', '--noprofile', '--norc', '-i'], cols: 80, rows: 24 });
  ok(remoteWs?.id && remoteTerm?.id, 'the remote daemon has its own project, workspace and terminal');
  // A second remote workspace to switch to inside that host (section 3b).
  const remoteDir2 = `${remote.work}/remote-project-2`;
  fs.mkdirSync(remoteDir2, { recursive: true });
  const remoteWs2 = (await call(remote, 'POST', '/api/projects', { name: 'remote-second', path: remoteDir2 })).workspace;
  await call(remote, 'POST', '/api/terminals', { ws: remoteWs2.id, cwd: remoteDir2, context: 'root:' + remoteDir2, command: ['/bin/bash', '--noprofile', '--norc', '-i'], cols: 80, rows: 24 });

  // ---- 3. focus the remote host: every request goes through its prefix ----
  const mark = rec.length;
  const focused = await ev(page, `__loom.focusHost(${J(REMOTE_ID)})`);
  ok(focused === true && await ev(page, `__loom.activeHostID() === ${J(REMOTE_ID)}`), 'focusHost moves the page to the remote host');
  await wait(() => ev(page, `__loom.app.wsId === ${J(remoteWs.id)}`), 'remote workspace opened');
  await wait(() => ev(page, `!!__loom.term.paneOf(${J(remoteTerm.id)})`), 'remote terminal pane');
  await wait(() => rec.slice(mark).some((r) => r.kind === 'ws' && new URL(r.url).pathname === `${REMOTE_PREFIX}terminals/${remoteTerm.id}/io`), 'remote terminal IO socket');
  ok(await ev(page, `__loom.app.workspaces.length === 2 && __loom.app.workspaces.every(w => w.hostID === ${J(REMOTE_ID)} && w.name)`), 'the sidebar shows only the remote host\'s workspaces, stamped with its host');
  ok(await ev(page, `__loom.term.paneOf(${J(remoteTerm.id)}).hostID === ${J(REMOTE_ID)}`), 'the terminal pane belongs to the remote host');
  await sleep(800);
  const since = rec.slice(mark);
  const apiSince = since.filter((r) => new URL(r.url).pathname.startsWith('/api/'));
  // The Mac channels belong to the daemon the page is served from (channels.js
  // pins them to the page host on purpose); nothing else may skip the prefix.
  // The unified sidebar also keeps the page host's own catalog (its projects and
  // workspaces) while another host has the focus.
  const PAGE_HOST_PINNED = new Set(['/api/channels', '/api/projects', '/api/workspaces']);
  const bypass = apiSince.filter((r) => { const p = new URL(r.url).pathname; return !p.startsWith(REMOTE_PREFIX) && p !== '/api/hosts' && !PAGE_HOST_PINNED.has(p); });
  ok(apiSince.length > 5 && bypass.length === 0, `every /api request and socket while focused on the remote carries its host prefix (${apiSince.length} seen, bypass: ${bypass.map((r) => `${r.method} ${pathOf(r.url)}`).join(', ') || 'none'})`);
  ok(since.filter((r) => new URL(r.url).pathname === '/api/hosts').length === 1, 'the directory is read exactly once, by focusHost');
  ok(since.some((r) => r.kind === 'ws' && new URL(r.url).pathname.startsWith(`${REMOTE_PREFIX}`)) && !since.some((r) => r.kind === 'ws' && !new URL(r.url).pathname.startsWith(REMOTE_PREFIX)), 'every WebSocket opened for the remote goes through its prefix');

  // Input and output through the proxied terminal socket.
  await ev(page, `__loom.term.paneOf(${J(remoteTerm.id)}).term.input('echo REMOTE_MARK_$((6*7))\\r', true)`);
  await wait(() => ev(page, `(() => { const b = __loom.term.paneOf(${J(remoteTerm.id)}).term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i)?.translateToString(true) + '\\n'; return s.includes('REMOTE_MARK_42'); })()`), 'remote terminal echo');
  ok(true, 'typing in the remote pane runs on the remote daemon and the output returns through the proxied socket');
  ok(await ev(page, `[...document.querySelectorAll('.code-frame iframe')].every(f => !String(f.src || '').includes('/vscode'))`), 'no local /vscode editor was opened for the remote host');
  // A title event stamped with another host must not retitle this host's terminal that happens to have the same id.
  const titleOf = () => ev(page, `__loom.term.paneOf(${J(remoteTerm.id)}).info.title`);
  const renamed = (title, hostID) => ev(page, `__loom.bus.emit('terminal-renamed', { ws: ${J(remoteWs.id)}, terminal: ${J(remoteTerm.id)}, title: ${J(title)}, pinned: true, hostID: ${J(hostID)} }); true`);
  const titleBefore = await titleOf();
  await renamed('FOREIGN-HOST-TITLE', 'self');
  ok(await titleOf() === titleBefore, 'a rename event of another host does not retitle the focused host\'s terminal of the same id');
  await renamed('REMOTE-OWN-TITLE', REMOTE_ID);
  ok(await titleOf() === 'REMOTE-OWN-TITLE', 'the focused host\'s own rename event is applied to its terminal');
  await renamed(titleBefore, REMOTE_ID);

  // ---- 3c. a page-hang report stays with the daemon that serves the page ----
  // freeze_s: the shell records a hang and waits for the page's ack, and there
  // is one page for every host. The upload must therefore go to the page host,
  // not follow the focus into the remote's prefixed route (the evidence is kept
  // by the daemon that serves the page; the page's own perf samples do the same).
  const diagMark = rec.length;
  const hangId = 'e2e-hang-' + Date.now();
  await ev(page, `window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hangReports', reports: [{
    id: ${J(hangId)}, startedAtMs: Date.now() - 5000, endedAtMs: Date.now(), durationMs: 5000,
    recovered: true, prompted: false, reloadedByUser: false,
    window: { visible: true, key: true, occluded: false, webView: { w: 1100, h: 800 }, nativeBrowserViews: 0, scale: 2 } }] } }))`);
  await wait(() => rec.slice(diagMark).some((r) => new URL(r.url).pathname.endsWith('/api/diag/perf')), 'the page-hang report was sent');
  const diagSince = rec.slice(diagMark).filter((r) => new URL(r.url).pathname.endsWith('/api/diag/perf'));
  ok(diagSince.length === 1 && new URL(diagSince[0].url).pathname === '/api/diag/perf', `while the remote host is focused the page-hang report goes to the page's own daemon, not through the remote prefix (${diagSince.map((r) => pathOf(r.url)).join(', ') || 'no request'})`);
  const diagHas = (base) => {
    const dir = `${base}/loom/diag`;
    return fs.existsSync(dir) && fs.readdirSync(dir).some((f) => f.startsWith('perf-') && fs.readFileSync(`${dir}/${f}`, 'utf8').includes(hangId));
  };
  // The request is recorded before loomd answers: wait for the file itself.
  await wait(() => Promise.resolve(diagHas(local.env.XDG_STATE_HOME)), 'the page host wrote the hang report');
  ok(diagHas(local.env.XDG_STATE_HOME), 'the page host\'s diag directory holds the report');
  ok(!diagHas(remote.env.XDG_STATE_HOME), 'the remote daemon did not receive it');

  const remoteShot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(`${out}/multihost-remote.png`, Buffer.from(remoteShot.data, 'base64'));

  // ---- 3b. a switch inside the remote host: the terminal list is still the first request ----
  // The list is the switch's critical path (e2e-switch-latency asserts it on
  // `self`); on a remote host it must be the same request with the host prefix.
  // A fetch wrapper records the order the page issues requests, not the order
  // Chromium finds a connection for them.
  await ev(page, `(() => { window.__http = []; const orig = globalThis.fetch; globalThis.fetch = function (input) { window.__http.push(String(typeof input === 'string' ? input : input?.url || '')); return orig.apply(this, arguments); }; })()`);
  const switchTo = await ev(page, `__loom.app.wsId === ${J(remoteWs.id)}`) ? remoteWs2 : remoteWs;
  await ev(page, `window.__http.length = 0`);
  await ev(page, `__loom.switchWorkspace(${J(switchTo.id)}); true`);
  await wait(() => ev(page, `__loom.app.wsId === ${J(switchTo.id)} && __loom.term.workspaceStatus() === 'ready'`), 'the switch inside the remote host finished');
  await sleep(400);
  const switchHttp = (await ev(page, `window.__http.slice()`)).map(pagePath);
  ok(switchHttp[0] === `${REMOTE_PREFIX}terminals?ws=${switchTo.id}`, `the first HTTP request after a switch on the remote host is its prefixed terminal list (${switchHttp[0] || 'no request'})`);
  ok(!switchHttp.some((p) => p.includes('agents/profiles') || p.includes('/channels')), 'a switch does not re-read the global profile or channel catalogs');
  ok(switchHttp.every((p) => p.startsWith(REMOTE_PREFIX) || p === '/api/channels'), 'every request of the switch carries the remote prefix');
  await ev(page, `__loom.switchWorkspace(${J(remoteWs.id)}); true`);
  await wait(() => ev(page, `__loom.app.wsId === ${J(remoteWs.id)} && __loom.term.workspaceStatus() === 'ready'`), 'back on the first remote workspace');

  // ---- 3d. a later navigation wins: staying on this host cancels a pending move ----
  // The move to the local host waits in readRouter(); an explicit request for
  // the host already on screen is the later navigation and must win (N5). The
  // superseded move must not switch hosts or touch the open workspace.
  const heldHosts = [];
  const onHostsPaused = (p) => heldHosts.push(p);
  page.on('Fetch.requestPaused', onHostsPaused);
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/hosts', requestStage: 'Request' }] });
  const moveHome = ev(page, `__loom.focusHost('self')`);
  await wait(() => Promise.resolve(heldHosts.length > 0), 'the move to the local host is held on the host directory');
  const stayRemote = await ev(page, `__loom.focusHost(${J(REMOTE_ID)})`);
  ok(stayRemote === true && await ev(page, `__loom.activeHostID() === ${J(REMOTE_ID)}`), 'the later, explicit stay on the current host wins');
  await page.send('Fetch.continueRequest', { requestId: heldHosts[0].requestId });
  const superseded = await moveHome;
  ok(superseded === false && await ev(page, `__loom.activeHostID() === ${J(REMOTE_ID)}`), 'the superseded move did not switch hosts');
  ok(await ev(page, `__loom.app.wsId === ${J(remoteWs.id)}`), 'and did not disturb the workspace that is open');
  await page.send('Fetch.disable');

  // ---- 4. a slow answer from the host the page left is dropped ----
  const localDir = `${local.work}/local-project`;
  fs.mkdirSync(localDir, { recursive: true });
  const localProject = await call(local, 'POST', '/api/projects', { name: 'local-only', path: localDir });
  const held = [];
  page.on('Fetch.requestPaused', (p) => held.push(p));
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/workspaces', requestStage: 'Request' }] }); // the page's own daemon only: the remote's is /api/hosts/<id>/workspaces
  const toLocal = ev(page, `__loom.focusHost('self')`); // asks the page's own daemon for its workspaces; held below
  await wait(() => held.length > 0, 'the local workspace list is held');
  ok(await ev(page, `__loom.activeHostID() === 'self'`), 'the focus moved to the local host while its list is still in flight');
  const toRemote = await ev(page, `__loom.focusHost(${J(REMOTE_ID)})`); // the answer the user is waiting for arrives first
  ok(toRemote === true && await ev(page, `__loom.activeHostID() === ${J(REMOTE_ID)}`), 'the page moved on to the remote host before the held answer');
  await page.send('Fetch.continueRequest', { requestId: held[0].requestId });
  const stale = await toLocal;
  await sleep(500);
  ok(stale === false, 'the superseded focusHost call reports that it did not complete');
  ok(await ev(page, `__loom.app.workspaces.every(w => w.hostID === ${J(REMOTE_ID)}) && __loom.app.workspaces.some(w => w.name === ${J(remoteWs.name)}) && !__loom.app.workspaces.some(w => w.id === ${J(localProject.workspace.id)})`), 'the late local list did not replace the remote workspaces');
  // The page left the local host before its list arrived, so that answer is
  // dropped; the host just left is read again by the catalog loop. Release
  // every request still held (that second read is one of them).
  for (const p of held.slice(1)) await page.send('Fetch.continueRequest', { requestId: p.requestId }).catch(() => {});
  await page.send('Fetch.disable');
  await wait(() => ev(page, `__loom.hosts.catalog('self')?.workspaces.some(w => w.id === ${J(localProject.workspace.id)}) === true`), 'the local catalog was re-read after the page left the local host');
  ok(true, 'the local host\'s list landed in its own catalog, never in the focused remote\'s lists');
  ok(await ev(page, `__loom.app.workspaces.every(w => w.hostID === ${J(REMOTE_ID)})`), 'and the focused remote\'s lists are still only its own');
  await wait(() => ev(page, `(() => { const t = document.querySelector('.sb-tree'); return !!t && t.textContent.includes(${J(remoteWs.name)}) && t.textContent.includes('local-only'); })()`), 'sidebar lists both hosts');
  ok(true, 'the sidebar lists both hosts\' projects (U133 P2): the remote\'s workspaces and the local project');

  // ---- 4b. X6: a committed move still finishes when a later move is cancelled ----
  // Move 1 (remote → local) commits, then waits on the local workspace list.
  // Move 2 (local → remote) starts but is held on readRouter(); a same-host
  // click on the local workspace cancels move 2. Move 1 must still run its
  // final applyLayout/sidebar/agents.syncSockets work, observable as the local
  // workspace's agent event stream.
  const x6Mark = rec.length;
  const heldX6 = [];
  page.on('Fetch.requestPaused', (p) => heldX6.push(p));
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/workspaces', requestStage: 'Request' }] });
  const clickRow = (host, ws) => ev(page, `(() => {
    const r = document.querySelector('.t-row[data-host=${JSON.stringify(host)}][data-ws=${JSON.stringify(ws)}]');
    if (!r) return false; r.click(); return true;
  })()`);
  ok(await clickRow('self', localProject.workspace.id), 'the local workspace row is clickable');
  await wait(() => ev(page, `__loom.activeHostID() === 'self'`), 'move 1 committed to the local host while its workspace list is held');
  await page.send('Fetch.enable', { patterns: [
    { urlPattern: '*/api/workspaces', requestStage: 'Request' },
    { urlPattern: '*/api/hosts', requestStage: 'Request' },
  ] });
  ok(await clickRow(REMOTE_ID, remoteWs.id), 'the remote workspace row starts move 2');
  await wait(() => Promise.resolve(heldX6.some((p) => new URL(p.request.url).pathname === '/api/hosts')), 'move 2 waits on the host directory');
  ok(await clickRow('self', localProject.workspace.id), 'a same-host click cancels the uncommitted move 2');
  const hostsHeld = heldX6.filter((p) => new URL(p.request.url).pathname === '/api/hosts');
  for (const p of hostsHeld) await page.send('Fetch.continueRequest', { requestId: p.requestId }).catch(() => {});
  for (const p of heldX6.filter((x) => new URL(x.request.url).pathname === '/api/workspaces')) {
    await page.send('Fetch.continueRequest', { requestId: p.requestId }).catch(() => {});
  }
  await page.send('Fetch.disable');
  await wait(() => rec.slice(x6Mark).some((r) => r.kind === 'ws'
    && new URL(r.url).pathname === '/api/events'),
  'the committed move opened the local workspace\'s agent stream after the cancelled move');
  ok(await ev(page, `__loom.activeHostID() === 'self'`), 'the committed move left the page on the local host');
  ok(await ev(page, `__loom.app.wsId === ${J(localProject.workspace.id)}`), 'and on its workspace');
  await ev(page, `__loom.focusHost(${J(REMOTE_ID)})`);
  await wait(() => ev(page, `__loom.activeHostID() === ${J(REMOTE_ID)} && __loom.app.wsId === ${J(remoteWs.id)}`), 'remote focused again for the next section');

  // ---- 5. an unknown host sends nothing; an offline one is reported ----
  const before = rec.length;
  const unknown = await ev(page, `__loom.focusHost(${J(GHOST_ID)}).then(() => 'moved', (e) => e.code)`);
  ok(unknown === 'host_unknown' && await ev(page, `__loom.activeHostID() === ${J(REMOTE_ID)}`), 'focusing an unknown host fails with host_unknown and leaves the focus alone');
  ok(!rec.slice(before).some((r) => r.url.includes(GHOST_ID)), 'no request was sent for the unknown host');
  await command(reg, { op: 'offline', hostID: REMOTE_ID });
  await ev(page, `__loom.focusHost('self')`);
  const offlineMark = rec.length;
  const offline = await ev(page, `__loom.hostApi(${J(REMOTE_ID)}).projects().then(() => 'ok', (e) => e.code + ':' + e.status)`);
  ok(offline === 'host_offline:503', 'an offline host is host_offline (503), not answered by another host');
  ok(!rec.slice(offlineMark).some((r) => r.url.includes(REMOTE_ID)), 'no request left the page for the offline host');
  await command(reg, { op: 'register', hostID: REMOTE_ID, name: '远端开发机', kind: 'remote', endpoint: `127.0.0.1:${remote.port}`, bearer: remote.token, capabilities: ['projects', 'terminals.flow'] });

  // ---- 6. back on the page's own daemon: the unprefixed leaf URLs ----
  await ev(page, `__loom.focusHost(${J(REMOTE_ID)})`);
  await ev(page, `__loom.focusHost('self')`);
  await wait(() => ev(page, `__loom.app.workspaces.some(w => w.id === ${J(localProject.workspace.id)}) && __loom.app.workspaces.every(w => w.hostID === 'self')`), 'local workspaces back');
  // Remote host-owned background reads may finish after focus changes. Probe
  // this explicit local caller so their unrelated order cannot decide routing.
  const probeMark = rec.length;
  const localRows = await ev(page, `(async()=>{ const {clientFor}=await import('/js/host-client.js'); return (await clientFor('self').fetch('/api/workspaces?e2e_local_route=1')).json(); })()`);
  const localProbe = rec.slice(probeMark).filter(r => new URL(r.url).searchParams.has('e2e_local_route'));
  ok(localRows.some(w=>w.id===localProject.workspace.id) && !localRows.some(w=>w.id===remoteWs.id) &&
    localProbe.length === 1 && new URL(localProbe[0].url).pathname === '/api/workspaces', 'on its own daemon the page sends the plain leaf URLs again');

  // ---- 7. the per-host caches keep same-id entries of two hosts apart ----
  // Real daemons never issue the same id twice, so the collision is planted.
  // app.agentsByWs is the page's cache of every host's agent lists; app.terms,
  // app.agents and app.git are rebuilt for the focused workspace on each
  // focus change, so they cannot carry a planted entry across it.
  const plant = (marker) => ev(page, `__loom.app.agentsByWs.set('COLLIDE', Object.assign([], { marker: ${J(marker)} })) && true`);
  const read = (host) => ev(page, `(${J(host)} ? __loom.app.agentsByWs.bound(${J(host)}) : __loom.app.agentsByWs).get('COLLIDE')?.marker ?? null`);
  await plant('self');
  await ev(page, `__loom.focusHost(${J(REMOTE_ID)})`);
  ok(await read() === null, 'while the remote has the focus, the first host\'s same id is not visible');
  ok(await read('self') === 'self', 'the first host\'s entry survived the focus change and the remote\'s own re-sync');
  await plant('remote');
  ok(await read() === 'remote' && await read('self') === 'self' && await read(REMOTE_ID) === 'remote', 'the same id on two hosts is two entries; neither overwrote the other');
  await ev(page, `__loom.focusHost('self')`);
  ok(pageErrors.length === 0, `the page threw no exception during the whole run (${pageErrors.length})`);

  const shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(`${out}/multihost-local.png`, Buffer.from(shot.data, 'base64'));
  console.log(`\n${checks.length} checks passed`);
} catch (e) {
  console.error('e2e-multihost failed:', e);
  process.exitCode = 1;
} finally {
  // The fixture closes the browser, every CDP/register socket and every daemon
  // it started, on a pass and on a failure alike; the process then exits by
  // itself with the code set above.
  await cleanup();
}
