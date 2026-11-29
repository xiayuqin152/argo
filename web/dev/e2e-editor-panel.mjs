#!/usr/bin/env node
// An explicit editor-show (review, directory actions) opens the editor from
// either the default file panel or a closed panel. Real page + private mock.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { launchEngine } from './page-engine.mjs';
import { opt } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const engine = opt(argv, '--engine', 'chromium');
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-editor-panel-'));
const roots = seed(home);
const mock = spawn(process.execPath, [opt(argv, '--mock', path.join(path.dirname(fileURLToPath(import.meta.url)), 'mock.mjs')), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const exited = new Promise((resolve) => mock.once('exit', resolve));
let browser;
try {
  const info = await new Promise((resolve, reject) => {
    let output = '';
    const timer = setTimeout(() => reject(Error('mock did not start')), 15000);
    mock.stdout.on('data', (data) => {
      output += data;
      const match = output.match(/LOOM_MOCK (.*)/);
      if (match) { clearTimeout(timer); resolve(JSON.parse(match[1])); }
    });
    mock.once('exit', (code) => { clearTimeout(timer); reject(Error(`mock exit ${code}`)); });
  });
  const request = async (url, body, method = body === undefined ? 'GET' : 'POST') => {
    const res = await fetch(`http://127.0.0.1:${info.port}${url}`, { method, headers: { Authorization: `Bearer ${info.token}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
    if (!res.ok) throw Error(`${method} ${url}: ${res.status}`);
    return res.json();
  };
  const ws = await createProjectFixture(request, 'Editor panel', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  browser = await launchEngine(engine);
  const page = await browser.connect();
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', JSON.stringify(${JSON.stringify(ws.id)}));` });
  await page.send('Page.navigate', { url: info.url });
  const until = async (expression, name) => {
    const deadline = Date.now() + 15000;
    let last;
    while (Date.now() < deadline) {
      last = await page.evaluate(expression);
      if (last) return last;
      await new Promise((resolve) => setTimeout(resolve, 30));
    }
    throw Error(`timeout ${name}: ${JSON.stringify(last)}`);
  };
  await until(`document.documentElement?.dataset.ready === '1' && __loom.app.wsId === ${JSON.stringify(ws.id)}`, 'page ready');
  assert.equal(await page.evaluate("import('/js/file-explorer.js').then((m) => m.rightPanel())"), 'files');
  for (const [mode, root] of [['files', roots.api], ['none', roots.web]]) {
    await page.evaluate(`import('/js/file-explorer.js').then((m) => m.setRightPanel(${JSON.stringify(mode)}))`);
    await page.evaluate(`__loom.bus.emit('editor-show', { ctx: ${JSON.stringify('root:' + root)}, root: ${JSON.stringify(root)} }); true`);
    await until(`__loom.app.settings.rightPanel === 'editor' && !document.querySelector('#code').classList.contains('collapsed') && [...document.querySelectorAll('.code-frame')].some((f) => !f.hidden && f.dataset.ctx === ${JSON.stringify('root:' + root)} && f.querySelector('iframe')?.src && f.querySelector('iframe').src !== 'about:blank')`, `editor-show from ${mode}`);
    assert.equal(await page.evaluate('__loom.app.ui.codeHidden'), false);
    console.log(`PASS [${engine}] editor-show from ${mode} opens the requested editor`);
  }
  await page.close();
} finally {
  await browser?.close();
  if (mock.exitCode === null) mock.kill('SIGTERM');
  await exited;
  fs.rmSync(home, { recursive: true, force: true });
}
