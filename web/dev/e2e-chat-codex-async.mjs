#!/usr/bin/env node
// Real Argo, PTY and browser with a local, deterministic Codex menu. No account.
import fs from 'node:fs';
import path from 'node:path';
import { createFixture, token } from './multihost-fixture.mjs';
import { loomdBinary, shotsDir } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const out = shotsDir(argv, '/tmp/argo-codex-async');
const { ok, wait, envFor, startHost, project, launchBrowser, openPage, cleanup } =
  createFixture({ binary: loomdBinary(argv), out, prefix: 'argo-codex-async-' });
const host = envFor('local');
const home = host.env.HOME;
const cwd = path.join(host.work, 'sample');
const errors = [], posts = [], responses = [];
const json = JSON.stringify;
let page;
const ev = code => page.evaluate(code);
const prompt = "document.querySelector('.chat-question [data-ask-role=prompt]')?.textContent";
const button = i => "document.querySelectorAll('.chat-question [data-ask-role=opt]')[" + i + "]";
async function question(title) {
  await wait(() => ev(prompt + '?.trim() === ' + json(title)), title);
  ok(await ev("!document.querySelector('.chat-question [data-ask-role=term]')"), title + ' is actionable in ChatUI');
}
async function shot(name) {
  const { data } = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(out, name + '.png'), Buffer.from(data, 'base64'));
}

try {
  fs.mkdirSync(cwd);
  const command = path.join(host.base, 'bin', 'fixture-codex');
  fs.writeFileSync(command, fs.readFileSync(new URL('./fixtures/codex-async.py', import.meta.url)), { mode: 0o700 });
  host.env.CODEX_HOME = path.join(home, '.codex');
  fs.mkdirSync(host.env.CODEX_HOME);
  fs.writeFileSync(path.join(host.config, 'config.json'), json({
    gateway: { listen: '127.0.0.1:0' }, ext: false, profiles: [{ name: 'ReplayCodex', engine: 'codex', command }],
  }));
  host.token = token('a');
  await startHost(host, { local: true });
  const { workspace } = await project(host, 'Sample', cwd, { terminal: true });
  page = await openPage(await launchBrowser());
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => errors.push(d.exception?.description || d.text));
  page.on('Network.requestWillBeSent', ({ request }) => {
    if (request.method === 'POST' && request.url.endsWith('/reply')) posts.push(request.postData);
  });
  page.on('Network.responseReceived', ({ response }) => {
    if (response.url.endsWith('/reply')) responses.push(response.status);
  });
  for (const domain of ['Runtime', 'Page', 'Network']) await page.send(domain + '.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1240, height: 880, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: host.base + '/?t=' + host.token });
  await wait(() => ev("document.documentElement.dataset.ready === '1'"), 'page ready');
  await ev(`__loom.switchWorkspace(${json(workspace.id)})`);
  await ev("(() => { if (__loom.app.settings.workspaceMode !== 'session') __loom.bus.emit('run', 'toggleWorkspaceMode'); })()");
  const launch = await ev(`__loom.term.newAgent('ReplayCodex', ${json(cwd)})`);
  ok(launch?.id, 'offline Codex fixture running');
  await ev(`__loom.term.focusTerminal(${json(launch.id)})`);

  await question('现在切换吗？');
  ok(await ev(`${button(0)}.textContent === '立即  切换' && ${button(1)}.textContent === '继续等待'`), 'option spacing is preserved');
  await shot('options');
  await ev(`(() => { const btn = ${button(1)}; btn.click(); btn.click(); })()`);
  await question('请选择颜色？');

  // The duplicate arrives only after the page displays the next question.
  fs.writeFileSync(path.join(home, 'replay'), '');
  await wait(() => fs.existsSync(path.join(home, 'replayed')), 'duplicate first reply');
  await ev('__loom.agents.refreshWs(__loom.app.wsId)');
  ok(await ev(`${prompt} === '请选择颜色？' && ${button(0)}.textContent === '红色'`), 'a delayed duplicate cannot consume the next question');
  await ev(button(0) + '.click()');

  await question('需要补充什么？');
  await ev("document.querySelector('.chat-question [data-ask-role=input]').focus()");
  await page.send('Input.insertText', { text: '保留草稿' });
  await shot('free-form');
  await ev("document.querySelector('.chat-question [data-ask-role=reply]').click()");
  await wait(() => fs.existsSync(path.join(home, 'done')), 'exact PTY input through the final Enter');
  await wait(() => ev("!document.querySelector('.chat-question')"), 'final question dismissed');
  await wait(() => responses.length >= 3, 'three HTTP receipts');
  const ids = posts.map(data => JSON.parse(data).questionID);
  ok(ids.length === 3 && ids.every(Boolean) && new Set(ids).size === 3, 'one POST per question, even on double click');
  ok(json(responses) === '[200,200,200]', 'three successful replies');
  ok(!errors.length, 'no browser exceptions ' + json(errors));
  console.log('PASS e2e-chat-codex-async');
} catch (error) {
  const unexpected = path.join(home, 'unexpected');
  if (fs.existsSync(unexpected)) console.error(fs.readFileSync(unexpected, 'utf8'));
  if (page) await shot('failed');
  throw error;
} finally {
  await cleanup();
}
