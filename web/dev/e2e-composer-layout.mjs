#!/usr/bin/env node
// Composer add-ons preserve explicit button names and keep the cold-cache
// warning beside Send. Native IME is covered by e2e-input/e2e-fork separately.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchEngine } from './page-engine.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { opt, shotsDir } from './e2e-args.mjs';

const engine = opt(process.argv, '--engine', 'chromium');
const out = shotsDir(process.argv, '/tmp/argo-composer-layout');
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-composer-layout-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(path.dirname(fileURLToPath(import.meta.url)), 'mock.mjs'), '--home', home, '--fast',
  ...(opt(process.argv, '--web') ? ['--web', opt(process.argv, '--web')] : [])], { stdio: ['ignore', 'pipe', 'inherit'] });
let browser, page;
try {
  const info = await new Promise((resolve, reject) => {
    mock.stdout.on('data', data => { const m = data.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
    mock.once('exit', code => reject(Error('private mock exited ' + code)));
  });
  const origin = `http://127.0.0.1:${info.port}`;
  const api = async (url, body, method = 'POST') => {
    const response = await fetch(origin + url, { method, headers: { authorization: 'Bearer ' + info.token, 'content-type': 'application/json' }, body: JSON.stringify(body) });
    assert.ok(response.ok, url + ' ' + response.status); return response.json();
  };
  const ws = await createProjectFixture(api, 'composer-layout', [roots.api]);
  const terminal = await api('/api/agents', { ws: ws.id, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api, cols: 100, rows: 30 });
  const run = terminal.agent.run;
  await api(`/__mock/agents/${run}/usage`, { context: 480000, window: 1000000 });
  await api(`/__mock/agents/${run}/cache`, { cache: { warm: false, observed: true, hitRatio: 0.9, expiresAt: new Date(Date.now() - 1200000).toISOString() } });
  await api(`/__mock/agents/${run}/state`, { state: 'done' });
  browser = await launchEngine(engine); page = await browser.connect();
  const errors = [];
  page.on('Runtime.exceptionThrown', p => errors.push(p.exceptionDetails));
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Page.navigate', { url: origin + '/?t=' + info.token });
  const ev = source => page.evaluate(source);
  const until = async (source, label) => {
    for (const end = Date.now() + 15000; Date.now() < end; await new Promise(resolve => setTimeout(resolve, 40))) if (await ev(source)) return;
    throw Error('composer layout timeout: ' + label);
  };
  await until(`document.documentElement?.dataset.ready==='1'`, 'ready');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.api)})`);
  await until(`!!__loom.term.paneOf(${JSON.stringify(terminal.id)})`, 'Agent pane');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(terminal.id)});import('/js/delivery.js').then(m=>m.toggleComposer(${JSON.stringify(terminal.id)},true))`);
  const composer = `__loom.term.paneOf(${JSON.stringify(terminal.id)}).el.querySelector('.dq-composer')`;
  await until(`${composer}?.querySelector('.dq-cold')?.hidden===false`, 'cold-cache warning');
  for (const width of [1440, 900]) {
    await page.send('Emulation.setDeviceMetricsOverride', { width, height: 900, deviceScaleFactor: 1, mobile: false });
    const layout = await ev(`(() => { const c=${composer}, cold=c.querySelector('.dq-cold'), send=c.querySelector('.dq-send');
      const a=cold.getBoundingClientRect(),b=send.getBoundingClientRect();
      const children=[...cold.parentElement.children],after=children.slice(children.indexOf(cold)+1).filter(e=>e.checkVisibility());
      return {buttons:[...c.querySelectorAll('button')].filter(b=>b.checkVisibility()).map(b=>({label:b.getAttribute('aria-label'),title:b.title,cls:b.className})),
        adjacent:after[0]===send,gap:b.left-a.right,aligned:Math.abs(a.top+a.height/2-b.top-b.height/2)<4,visible:cold.checkVisibility()}; })()`);
    for (const button of layout.buttons) assert.ok(button.label?.trim() && button.title.trim(), `composer button needs explicit name and hint: ${button.cls}`);
    assert.ok(layout.adjacent && layout.gap >= 0 && layout.gap < 80 && layout.aligned && layout.visible, 'cold-cache warning stays immediately beside Send: ' + JSON.stringify(layout));
    const shot = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(path.join(out, `composer-${width}.png`), Buffer.from(shot.data, 'base64'));
    console.log('PASS', engine, width, 'composer button names and warning placement');
  }
  assert.deepEqual(errors, []);
} finally {
  page?.close(); await browser?.close();
  if (mock.exitCode === null) { mock.kill('SIGTERM'); await new Promise(resolve => mock.once('exit', resolve)); }
  fs.rmSync(home, { recursive: true, force: true });
}
