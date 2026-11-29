#!/usr/bin/env node
// keep-awake across two real, private loomds. The page stays on the local host
// while a remote fake Agent works, finishes, starts another turn and goes
// offline. No polling is added: the background host's existing agents feed
// refreshes the same HostScopedMap and the native bridge sees the transitions.
//
//   node web/dev/e2e-keep-awake.mjs --loomd <path> [--shots <dir>]
import fs from 'node:fs';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { loomdBinary, shotsDir } from './e2e-args.mjs';
import { createFixture } from './multihost-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-keep-awake');
const { checks, ok, wait, envFor, startHost, command, openRegister, call, project, cleanup, token, launchBrowser, openPage } = createFixture({ binary, out, prefix: 'loom-awake-' });
const J = JSON.stringify;
const LOCAL_ID = '11111111-1111-4111-8111-111111111111';
const REMOTE_ID = '22222222-2222-4222-8222-222222222222';
const ctl = `${out}/fake-ctl`;
fs.rmSync(ctl, { recursive: true, force: true });
fs.mkdirSync(ctl, { recursive: true });
const local = envFor('local');
const remote = envFor('remote');
local.token = token('a');
remote.token = token('b');
let chrome;
let reg;

const ev = (page, js) => page.evaluate(js);
const statePosts = (page) => ev(page, `window.__posts.filter((m) => m.type === 'keepAwake' && typeof m.online === 'boolean')`);
const lastPost = async (page) => (await statePosts(page)).at(-1);
const remoteCardState = (page, wsID, run) => ev(page, `__loom.app.agentsByWs.bound(${J(REMOTE_ID)}).get(${J(wsID)})?.find((a) => a.run === ${J(run)})?.state || ''`);

try {
  // The remote CLI is a real interactive fake: hooks drive loomd's own Agent
  // state, while gate files let this script finish a turn on demand.
  fs.writeFileSync(`${remote.base}/bin/claude`, `#!/bin/sh
FAKE_NAME=awakecc FAKE_CTL=${J(ctl)} FAKE_LOOMD=${J(binary)} exec ${J(process.execPath)} ${J(path.join(DIR, 'fake-agent.mjs'))} "$@"
`, { mode: 0o755 });
  const remoteConfig = JSON.parse(fs.readFileSync(`${remote.config}/config.json`, 'utf8'));
  remoteConfig.profiles = [{ name: 'AwakeClaude', engine: 'claude', command: 'claude' }];
  fs.writeFileSync(`${remote.config}/config.json`, JSON.stringify(remoteConfig), { mode: 0o600 });
  await startHost(local, { local: true });
  await startHost(remote, { local: false });
  reg = await openRegister(local);
  await command(reg, { op: 'register', hostID: LOCAL_ID, name: '本机', kind: 'local', endpoint: `127.0.0.1:${local.port}`, bearer: local.token });
  const registerRemote = () => command(reg, { op: 'register', hostID: REMOTE_ID, name: '远端开发机', kind: 'remote', endpoint: `127.0.0.1:${remote.port}`, bearer: remote.token, capabilities: ['projects', 'terminals.flow'] });
  await registerRemote();

  await project(local, 'local-awake', `${local.work}/local-awake`);
  const remoteProject = await project(remote, 'remote-awake', `${remote.work}/remote-awake`);
  const wsID = remoteProject.workspace.id;
  const agentTerm = await call(remote, 'POST', '/api/agents', { ws: wsID, cwd: `${remote.work}/remote-awake`, context: `root:${remote.work}/remote-awake`, profile: 'AwakeClaude', cols: 100, rows: 30 });
  const run = agentTerm.agent.run;
  const agentState = async () => {
    const cards = await call(remote, 'GET', `/api/agents?ws=${encodeURIComponent(wsID)}`);
    return cards.find((a) => a.run === run)?.state || '';
  };
  await wait(async () => !!(await agentState()), 'remote Agent registered');
  const prompt = async (gate) => {
    await call(remote, 'POST', `/api/terminals/${agentTerm.id}/input`, { data: `[fake {"hold":${J(gate)}}]\r` });
    await wait(async () => (await agentState()) === 'working', `remote Agent working (${gate})`).catch(async (e) => {
      const info = await call(remote, 'GET', `/api/terminals/${agentTerm.id}`);
      const screen = spawnSync(binary, ['terminal', 'read', agentTerm.id, '--screen'], { env: { ...remote.env, LOOM_RUN_ID: run }, encoding: 'utf8' });
      throw new Error(`${e.message}; card=${await agentState()}; terminal=${J(info)}; screen=${screen.stdout || ''}${screen.stderr || ''}`);
    });
  };
  await prompt('finish-1');

  chrome = await launchBrowser([], process.env);
  const page = await openPage(chrome);
  const pageErrors = [];
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => pageErrors.push(d.exception?.description || d.text));
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 850, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `
    window.__posts = [];
    window.loom = { shell: { build: 1300, caps: ['agent.keepawake'] } };
    window.loomNative = { hostID: ${J(LOCAL_ID)} };
    window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } };` });
  await page.send('Page.navigate', { url: `${local.base}/?t=${local.token}` });
  await wait(() => ev(page, `document.documentElement.dataset.ready === '1'`), 'page ready', 30000);
  await ev(page, `__loom.focusHost(${J(LOCAL_ID)})`);
  ok(await ev(page, `__loom.activeHostID() === ${J(LOCAL_ID)}`), 'the page keeps the local host focused throughout the checks');

  await wait(async () => (await lastPost(page))?.online === true && (await lastPost(page))?.working === true, 'initial remote working snapshot reaches keep-awake');
  await wait(async () => (await remoteCardState(page, wsID, run)) === 'working', 'background feed populates the remote cache');
  ok(true, 'remote working is read through the background agents feed while local remains focused');

  fs.writeFileSync(path.join(ctl, 'finish-1'), '');
  await wait(async () => (await remoteCardState(page, wsID, run)) === 'done', 'background feed observes remote done');
  await wait(async () => (await lastPost(page))?.online === true && (await lastPost(page))?.working === false, 'remote done releases keep-awake');
  ok(true, 'working → done on the unfocused host updates both cache and keep-awake');

  await prompt('finish-2');
  await wait(async () => (await remoteCardState(page, wsID, run)) === 'working', 'a new remote turn appears without focusing the remote');
  await wait(async () => (await lastPost(page))?.working === true, 'the new remote turn holds keep-awake again');
  ok(true, 'a remote Agent can start work while its host is unfocused');

  await command(reg, { op: 'offline', hostID: REMOTE_ID });
  await ev(page, `__loom.hosts.refresh()`);
  await wait(async () => (await lastPost(page))?.online === true && (await lastPost(page))?.working === false, 'offline host cannot contribute stale working');
  ok(true, 'host offline releases the automatic hold even though its cache still contains working');

  await registerRemote();
  await ev(page, `__loom.hosts.refresh()`);
  await wait(async () => (await lastPost(page))?.working === true, 'reconnect refreshes the still-working remote Agent');
  fs.writeFileSync(path.join(ctl, 'finish-2'), '');
  await wait(async () => (await lastPost(page))?.online === true && (await lastPost(page))?.working === false, 'the final remote done releases again');
  ok((await statePosts(page)).every((m) => m.hostID === LOCAL_ID), 'every bridge report carries the page host routing envelope');
  ok(pageErrors.length === 0, `no page exception (${pageErrors.join(' | ')})`);
  console.log(`\n${checks.length} keep-awake multi-host checks passed`);
} catch (e) {
  console.error('e2e-keep-awake failed:', e);
  process.exitCode = 1;
} finally {
  fs.writeFileSync(path.join(ctl, '_die'), '', { flag: 'w' });
  await cleanup();
}
