// E_host isolation without a real workbench. Two real `serve --local` daemons
// would need the openvscode artifact; the editor is only a static HTML page to
// this test, so the remote side is a tiny HTTP server registered through the
// native channel exactly like a dev machine. This runs in the default suite.
//
// Covers: per-host origin selection, local daemon never serving /vscode/, ack
// failure and the dismissible empty state (E3), offline/reconnect preserving
// the iframe (E4), a changed E_host (E6), two remotes not crossing origins,
// and one credential renewal with a shortened TTL (E8).
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { loomdBinary, shotsDir } from './e2e-args.mjs';
import { createFixture } from './multihost-fixture.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-editor-stub');
const { checks, ok, wait, envFor, startHost, command, openRegister, call, cleanup, token, launchBrowser, openPage } = createFixture({ binary, out });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (page, js) => page.evaluate(js);
const J = JSON.stringify;

// A dev machine's API, just enough for the page to focus it and open an editor.
function startStub(root, name, roots = [root]) {
  const requests = [];
  let nextEditorURL = null, pendingEditorURL = null;
  const server = http.createServer((req, res) => {
    const url = new URL(req.url, 'http://stub');
    requests.push({ method: req.method, path: url.pathname, query: url.search, headers: req.headers });
    const json = (body, status = 200) => { res.writeHead(status, { 'Content-Type': 'application/json' }); res.end(JSON.stringify(body)); };
    if (url.pathname === '/api/health') return json({ home: root, capabilities: ['editor'], vscode: true, version: 'stub' });
    if (url.pathname === '/api/projects') return json([{ id: 'stub-project', name, path: root }]);
    if (url.pathname === '/api/project-layout') return json({ groups: [], pinnedWorkspaces: [] });
    if (url.pathname === '/api/workspaces') return json([{ id: 'stub-ws', projectId: 'stub-project', name, updated: new Date().toISOString(), roots: roots.map((r) => ({ path: r, name: path.basename(r), repo: '', kind: 'folder' })), tasks: [] }]);
    if (url.pathname === '/api/terminals') return json([]);
    if (url.pathname === '/api/profiles') return json([]);
    if (url.pathname === '/api/git/status' || url.pathname === '/api/index/status') return json([]);
    if (url.pathname === '/api/vscode/url') {
      const answer = (ready) => json({ url: '/vscode/?stub=1', scope: '/stub/scope.code-workspace', folders: [root], ready });
      if (nextEditorURL) {
        const held = nextEditorURL; nextEditorURL = null; pendingEditorURL = held;
        held.waiting = true; held.reply = (ready) => { pendingEditorURL = null; answer(ready); };
        return;
      }
      return answer(true);
    }
    if (url.pathname === '/vscode/' || url.pathname === '/vscode') {
      res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' });
      return res.end(`<!doctype html><meta charset="utf-8"><title>stub editor</title><h1 id="stub-editor">${name}</h1>`);
    }
    return json({ error: 'stub: not found' }, 404);
  });
  return new Promise((resolve) => server.listen(0, '127.0.0.1', () => resolve({
    server, port: server.address().port, requests,
    holdEditorURL: () => { if (nextEditorURL || pendingEditorURL) throw new Error('editor URL already held'); return (nextEditorURL = { waiting: false }); },
    close: () => { pendingEditorURL?.reply(true); return new Promise((r) => server.close(r)); },
  })));
}

const stubs = [];

try {
  const local = envFor('local');
  local.token = token('a');
  // E8: a credential lifetime short enough to observe one renewal (the page
  // renews 60s before expiry).
  local.env.LOOM_EDITOR_TTL_MS = '62000';
  await startHost(local, { local: true });

  const rootA = path.join(local.work, 'stub-a');
  const rootB = path.join(local.work, 'stub-b');
  fs.mkdirSync(rootA); fs.mkdirSync(rootB);
  const rootA2 = path.join(local.work, 'stub-a2');
  const rootA3 = path.join(local.work, 'stub-a3');
  const rootA4 = path.join(local.work, 'stub-a4');
  const rootB2 = path.join(local.work, 'stub-b2');
  const rootB3 = path.join(local.work, 'stub-b3');
  const rootB4 = path.join(local.work, 'stub-b4');
  for (const dir of [rootA2, rootA3, rootA4, rootB2, rootB3, rootB4]) fs.mkdirSync(dir);
  const stubA = await startStub(rootA, 'A', [rootA, rootA2, rootA3, rootA4]);
  const stubB = await startStub(rootB, 'B', [rootB, rootB2, rootB3, rootB4]);
  stubs.push(stubA, stubB);

  const LOCAL_ID = '11111111-1111-4111-8111-111111111111';
  const A_ID = '22222222-2222-4222-8222-222222222222';
  const B_ID = '33333333-3333-4333-8333-333333333333';
  const reg = await openRegister(local);
  const register = (id, name, stub) => command(reg, { op: 'register', hostID: id, name, kind: 'remote', endpoint: `127.0.0.1:${stub.port}`, bearer: token('b'), capabilities: ['editor'] });
  await command(reg, { op: 'register', hostID: LOCAL_ID, name: '本机', kind: 'local', endpoint: `127.0.0.1:${local.port}`, bearer: local.token });
  await register(A_ID, '开发机 A', stubA);
  await register(B_ID, '开发机 B', stubB);

  const chrome = await launchBrowser([], process.env);
  const page = await openPage(chrome);
  const rec = [];
  page.on('Network.requestWillBeSent', ({ request }) => rec.push(request.url));
  const pageErrors = [];
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => pageErrors.push(d.exception?.description || d.text));
  await page.send('Network.enable');
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Page.addScriptToEvaluateOnNewDocument', {
    source: `window.webkit = { messageHandlers: { loom: { postMessage() {} } } };`,
  });
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1200, height: 820, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: `${local.base}/?t=${local.token}` });
  await wait(() => ev(page, `document.documentElement.dataset.ready === '1'`), 'page ready');

  let failNextAck = false;
  const editorEvents = [];
  reg.onmessage = async ({ data }) => {
    let message; try { message = JSON.parse(data); } catch { return; }
    if (message.type !== 'editor' || !message.editor || !message.cookie) return;
    const { origin } = message.editor;
    if (failNextAck) {
      failNextAck = false;
      await ev(page, `window.dispatchEvent(new CustomEvent('loom:native',{detail:${J({
        type: 'editorCookie', hostID: message.hostID, ok: false, message: '测试：Cookie 装不进去',
      })}}))`);
      return;
    }
    const installed = await page.send('Network.setCookie', {
      url: origin + '/vscode/', name: message.cookie.name, value: message.cookie.value,
      path: message.cookie.path, httpOnly: message.cookie.httpOnly, sameSite: message.cookie.sameSite,
      expires: Math.floor(Date.parse(message.cookie.expires) / 1000),
    });
    if (!installed.success) throw new Error(`CDP 装 cookie 失败：${JSON.stringify(installed)}`);
    editorEvents.push({ hostID: message.hostID, origin, expiresAt: message.editor.expiresAt, value: message.cookie.value });
    await ev(page, `window.dispatchEvent(new CustomEvent('loom:native',{detail:${J({
      type: 'editorCookie', hostID: message.hostID, origin, expiresAt: message.editor.expiresAt, ok: true,
    })}}))`);
  };

  const focus = async (id, ws) => {
    ok(await ev(page, `__loom.focusHost(${J(id)})`) === true, `focus ${id}: ${JSON.stringify(await ev(page, '__loom.hosts.views()'))}`);
    await wait(() => ev(page, `__loom.activeHostID() === ${J(id)} && __loom.app.wsId === ${J(ws)}`), `workspace on ${id}`);
    // File panels are the default; this fixture explicitly tests editors.
    await ev(page, `import('/js/util.js').then((m) => m.bus.emit('toggle-code', true))`);
  };
  const openEditor = async (root, count) => {
    const ctx = 'root:' + root;
    ok(await ev(page, `__loom.code.selectRoot(${J(ctx)}, ${J(root)})`) === true, `open editor ${path.basename(root)}`);
    await wait(() => ev(page, `[...document.querySelectorAll('.code-frame iframe')].filter(f => f.getAttribute('src') && f.src !== 'about:blank').length >= ${count}`), 'editor iframe', 30000);
  };
  const iframes = () => ev(page, `[...document.querySelectorAll('.code-frame iframe')].map(f => f.src).filter(s => s && s !== 'about:blank')`);

  // ---- A: origin selection, the local daemon is never the editor ----------
  await focus(A_ID, 'stub-ws');
  await wait(() => ev(page, `__loom.hasCap('editor')`), 'A advertises its editor');
  failNextAck = true;
  await ev(page, `__loom.code.selectRoot(${J('root:' + rootA)}, ${J(rootA)})`);
  await wait(() => ev(page, `document.querySelector('.editor-unavailable')?.textContent.includes('测试：Cookie 装不进去')`), 'failure state names the shell error');
  ok(await ev(page, `__loom.code.frameCount() === 1`), 'the failed frame is still present until dismissed');

  // ---- E3: 知道了 really closes the state and frees the slot ---------------
  await ev(page, `document.querySelector('.editor-unavailable button:last-child').click()`);
  await wait(() => ev(page, `!document.querySelector('.editor-unavailable')`), 'dismiss removes the state');
  ok(await ev(page, `__loom.code.frameCount() === 0`), 'dismissing drops the failed frame and its editor slot');

  await openEditor(rootA, 1);
  {
    const [src] = await iframes();
    const directory = await call(local, 'GET', '/api/hosts');
    const origin = directory.find((h) => h.id === A_ID)?.editorOrigin;
    ok(!!origin && src?.startsWith(origin + '/vscode/'), 'the A iframe uses A\'s own E_host origin');
    ok(new URL(src).origin !== new URL(local.base).origin, 'the A iframe is not the local page origin');
    ok(!rec.some((u) => u.startsWith(local.base + '/vscode/')), 'the local daemon never served an editor document');
    const seen = stubA.requests.find((r) => r.path === '/vscode/');
    ok(!!seen && !seen.headers.cookie && !seen.headers['x-loom-session'] && String(seen.headers.authorization || '').startsWith('Bearer '), 'E_host strips browser credentials and uses the registered host bearer');
  }

  // ---- E8: one renewal with the shortened TTL ------------------------------
  await wait(() => editorEvents.length >= 2, 'one credential renewal', 30000);
  ok(editorEvents[0].value !== editorEvents[1].value && Date.parse(editorEvents[1].expiresAt) > Date.parse(editorEvents[0].expiresAt),
    'renewal rotates the credential on the same host');
  ok(editorEvents[0].origin === editorEvents[1].origin, 'renewal keeps the host\'s editor origin');
  ok(rec.some((u) => new URL(u).pathname.endsWith('/editor') && new URL(u).search === '?refresh=1'), 'the page asked for an early rotation');
  ok((await iframes())[0]?.startsWith(editorEvents[1].origin + '/vscode/'), 'the loaded iframe keeps its origin across renewal');

  // ---- B: a second host gets its own origin, never A's ---------------------
  await focus(B_ID, 'stub-ws');
  await openEditor(rootB, 2);
  const two = await iframes();
  const directory = await call(local, 'GET', '/api/hosts');
  const originA = directory.find((h) => h.id === A_ID)?.editorOrigin;
  const originB = directory.find((h) => h.id === B_ID)?.editorOrigin;
  ok(!!originA && !!originB && originA !== originB, 'two dev machines have distinct E_host origins');
  ok(two.length === 2 && two.some((s) => s.startsWith(originA + '/vscode/')) && two.some((s) => s.startsWith(originB + '/vscode/')),
    'each iframe stays on its own host origin');

  // ---- E4: offline keeps the iframe and a top bar, not a full overlay ------
  await command(reg, { op: 'offline', hostID: B_ID });
  await ev(page, `__loom.hosts.refresh()`);
  await wait(() => ev(page, `!!document.querySelector('.editor-notice')`), 'offline notice appears');
  const covered = await ev(page, `(() => { const f=[...document.querySelectorAll('.code-frame iframe')].find(f => f.src.startsWith(${J(originB)})); if(!f) return null; const r=f.getBoundingClientRect(); return document.elementFromPoint(r.left+r.width/2, r.top+r.height/2) !== f; })()`);
  ok(covered === false, 'the offline notice does not cover the editor; its text stays selectable');
  ok((await iframes()).some((s) => s.startsWith(originB + '/vscode/')), 'the offline iframe is preserved');

  // Reconnect on a new route: the page shows the reload path. It must not
  // evict the iframe when the native close flow cannot confirm it.
  await register(B_ID, '开发机 B', stubB);
  await ev(page, `__loom.hosts.refresh()`);
  await wait(() => ev(page, `!!document.querySelector('.editor-notice button')`), 'reconnected notice offers reload');
  await ev(page, `document.querySelector('.editor-notice button').click()`);
  await wait(() => ev(page, `[...document.querySelectorAll('.toast, .notice, [role=alert]')].some(t => t.textContent.includes('无法重新加载')||t.textContent.includes('保留窗口'))`), 'reload refusal is explained', 10000);
  ok((await iframes()).some((s) => s.startsWith(originB + '/vscode/')), 'a reload that cannot close natively keeps the iframe');

  // ---- E6: a new E_host on the same host retires the old one ---------------
  await openEditor(rootB2, 3);
  await ev(page, `__loom.hosts.refresh()`);
  await wait(() => ev(page, `[...document.querySelectorAll('.editor-notice')].some(n => n.textContent.includes('来源已变化'))`), 'origin change is announced');
  const bFrames = (await iframes()).filter((s) => s.includes('/vscode/') && !s.startsWith(originA + '/vscode/'));
  ok(bFrames.length === 2 && new Set(bFrames.map((s) => new URL(s).origin)).size === 2,
    'the re-registered host has two distinct editor origins, and the old frame is kept');
  ok(bFrames.includes(originB + '/vscode/?stub=1'), 'the old iframe stays on its own dead origin instead of being silently replaced');

  // Hold A's URL readiness while moving to B (N13 has no frame health read). Both hosts have the same
  // workspace and logical tab ids, but the late response belongs only to A.
  const addTab = (id, root) => ev(page, `(() => { const s = __loom.app.ui.editorTabs;
    s.tabs.push({ id: ${J(id)}, title: 'fixture', context: ${J('root:')} + ${J(root)}, roots: [${J(root)}] });
    s.active = ${J(id)}; __loom.app.ui.codeHidden = false; window.__editorShows ||= {};
    window.__editorShows[${J(id)}] = __loom.code.show(); return true; })()`);
  const frameFor = (root) => `[...document.querySelectorAll('.code-frame')].findLast(f => f.dataset.root === ${J(root)})`;
  await focus(A_ID, 'stub-ws');
  const late = stubA.holdEditorURL();
  await addTab('shared-health-tab', rootA2);
  await wait(() => Promise.resolve(late.waiting), 'A editor readiness is held');
  await ev(page, `window.__aHealthShow = window.__editorShows['shared-health-tab']; true`);
  await focus(B_ID, 'stub-ws');
  const bHealth = stubB.holdEditorURL();
  // Create B's frame in the same microtask as A's completion, before any
  // unrelated background health refresh can obscure a cross-host write.
  await ev(page, `__loom.code.setEditorHealth({ vscode: true });
    window.__aHealthShow.then((f) => { window.__aFinishedOnOwnFrame = !!f?.installView;
      const s = __loom.app.ui.editorTabs;
      s.tabs.push({ id: 'shared-health-tab', title: 'fixture', context: ${J('root:' + rootB3)}, roots: [${J(rootB3)}] });
      s.active = 'shared-health-tab'; __loom.app.ui.codeHidden = false;
      window.__editorShows['shared-health-tab'] = __loom.code.show();
      window.__bStartedMissing = !!${frameFor(rootB3)}?.querySelector('.vscode-missing'); }); true`);
  late.reply(false);
  await wait(() => ev(page, `window.__aFinishedOnOwnFrame`), 'A health answer finished on its own frame');
  await wait(() => ev(page, `!!${frameFor(rootA2)}?.querySelector('.vscode-missing')`), 'late missing-editor state stays on A frame');
  ok(await ev(page, `window.__bStartedMissing === false`), 'B does not inherit A missing health while its own request is pending');
  await wait(() => Promise.resolve(bHealth.waiting), 'B frame reads its own URL readiness');
  bHealth.reply(true);
  await wait(() => ev(page, `!!${frameFor(rootB3)}?.querySelector('iframe[src]')`), 'B editor opens after A health returns');
  const keys = await ev(page, '__loom.code.frameKeys()');
  ok(keys.includes(`${A_ID}|stub-ws|shared-health-tab`) && keys.includes(`${B_ID}|stub-ws|shared-health-tab`), 'same workspace and tab ids keep separate host frames');
  ok(await ev(page, `!${frameFor(rootB3)}.querySelector('.vscode-missing')`), 'A missing-editor reply does not block B');

  // During boot an already known health snapshot is the frame's read.
  const beforeBoot = stubB.requests.filter((r) => r.path === '/api/health').length;
  await ev(page, `__loom.code.setEditorHealth({ vscode: true }, { boot: true })`);
  await addTab('boot-health-tab', rootB4);
  await wait(() => ev(page, `!!${frameFor(rootB4)}?.querySelector('iframe[src]')`), 'boot-snapshot editor opens');
  ok(stubB.requests.filter((r) => r.path === '/api/health').length === beforeBoot, 'known boot health is reused without a second editor health request');
  await ev(page, `__loom.code.endBootEditorState()`);

  // An old response must not change health or replace a new frame that uses
  // the same host/workspace/tab key after its predecessor was closed.
  await focus(A_ID, 'stub-ws');
  ok(await ev(page, `__loom.code.activateTab('shared-health-tab')`), 'return to A\'s previously unavailable editor');
  await wait(() => ev(page, `!!${frameFor(rootA2)}?.querySelector('iframe[src]')`), 'A install view settles after returning');
  const obsolete = stubA.holdEditorURL();
  await addTab('replaced-health-tab', rootA3);
  await wait(() => Promise.resolve(obsolete.waiting), 'old A URL readiness is held');
  await ev(page, `window.__oldEditorPending = true; window.__oldEditorShow = window.__editorShows['replaced-health-tab']; window.__oldEditorShow.then(() => { window.__oldEditorPending = false; }); true`);
  ok(await ev(page, `window.__oldEditorPending`), 'old frame is still waiting for health');
  ok(await ev(page, `__loom.code.closeTab('replaced-health-tab')`) === true, 'close the not-yet-opened A frame');
  // A known boot snapshot lets the replacement proceed while the old health
  // request is retired with its frame; the replacement has its own request.
  await ev(page, `__loom.code.setEditorHealth({ vscode: true }, { boot: true })`);
  await addTab('replaced-health-tab', rootA3);
  await wait(() => ev(page, `!!${frameFor(rootA3)}?.querySelector('iframe[src]')`), 'replacement A frame opens');
  await ev(page, `__loom.code.endBootEditorState()`);
  await wait(() => ev(page, `!window.__oldEditorPending`), 'closed frame cancels its old URL request');
  obsolete.reply(false);
  ok(await ev(page, `window.__oldEditorShow.then((f) => f === null)`), 'old health response is discarded after its frame was replaced');
  ok(await ev(page, `!${frameFor(rootA3)}.querySelector('.vscode-missing')`), 'old frame health cannot replace the new frame');
  await addTab('after-replaced-health', rootA4);
  await wait(() => ev(page, `!!${frameFor(rootA4)}?.querySelector('iframe[src]')`), 'old frame health cannot poison a later A frame');

  ok(pageErrors.length === 0, `no page exceptions (${pageErrors.join(' | ') || 'none'})`);
  console.log(`\n${checks.length} checks passed`);
} finally {
  await cleanup();
  for (const stub of stubs) await stub.close();
}
