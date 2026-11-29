#!/usr/bin/env node
// A finished background-connect queue must release its cached visible panes.
// Keep hidden IO handshakes pending while a visible terminal emits real output,
// close those hidden panes, then close the visible one and collect it natively.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const dir = path.dirname(fileURLToPath(import.meta.url));
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-term-retention-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(dir, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
let chrome, page, failed;
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
const ok = (condition, label) => { if (!condition) throw Error(label); console.log('PASS', label); };
try {
  const info = await new Promise((resolve, reject) => {
    mock.stdout.on('data', chunk => { const match = chunk.toString().match(/LOOM_MOCK (.*)/); if (match) resolve(JSON.parse(match[1])); });
    mock.once('exit', code => reject(Error('mock exited ' + code)));
  });
  const base = `http://127.0.0.1:${info.port}`;
  const auth = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
  const api = async (url, body, method = 'POST') => {
    const res = await fetch(base + url, { method, headers: auth, body: JSON.stringify(body || {}) });
    if (!res.ok) throw Error(`${method} ${url}: ${res.status} ${await res.text()}`);
    return res.json();
  };
  const ws = await createProjectFixture(api, 'terminal retention', [roots.api]);
  const ctx = 'root:' + roots.api;
  const make = () => api('/api/terminals', { ws: ws.id, cwd: roots.api, context: ctx });
  const visible = await make();
  const hidden = [];
  for (let n = 0; n < 3; n++) hidden.push(await make());
  await api('/__mock/io-delay', { hold: hidden.map(t => t.id) });
  chrome = await launchChrome();
  page = await connectPage(chrome.port);
  const ev = js => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', p => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  async function until(js, label, ms = 20000) {
    const end = Date.now() + ms;
    let last;
    while (Date.now() < end) {
      try { last = await ev(js); if (last) return last; } catch (error) { last = error.message; }
      await sleep(50);
    }
    throw Error(`timeout ${label}: ${JSON.stringify(last)}`);
  }
  await page.send('Page.navigate', { url: `${base}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement?.dataset.ready === '1' && __loom.term.workspaceStatus() === 'ready'`, 'page ready');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(visible.id)})`);
  await until(`__loom.term.paneOf(${JSON.stringify(visible.id)})?.sock?.state === 'open' && __loom.term.backgroundConnections().armed`, 'visible IO open while hidden connections remain queued');
  const marker = 'background-visible-retention-proof';
  ok(await ev(`__loom.term.writeTo(${JSON.stringify(visible.id)}, ${JSON.stringify('echo ' + marker + '\r')})`), 'write to the private visible terminal');
  await until(`(() => { const p=__loom.term.paneOf(${JSON.stringify(visible.id)}); const b=p?.term?.buffer.active; return b && Array.from({length:b.length},(_,i)=>b.getLine(i)?.translateToString()).some(s=>s?.includes(${JSON.stringify(marker)})) && __loom.term.backgroundConnections().armed; })()`, 'visible binary output passed through the armed background scheduler');
  await ev(`window.__closedVisiblePane = new WeakRef(__loom.term.paneOf(${JSON.stringify(visible.id)})); 0`);
  // End the queue without delivering hidden binary output that could refresh
  // its cached visible set and accidentally conceal the old reference.
  for (const term of hidden) {
    await ev(`__loom.term.closePane('terminal:' + ${JSON.stringify(term.id)}, { ask: false })`);
    await until(`!__loom.term.paneOf(${JSON.stringify(term.id)})`, 'hidden pane closed');
  }
  await until(`!__loom.term.backgroundConnections().armed && __loom.term.backgroundConnections().queued === 0`, 'background queue finished');
  await ev(`__loom.term.closePane('terminal:' + ${JSON.stringify(visible.id)}, { ask: false })`);
  await until(`!__loom.term.paneOf(${JSON.stringify(visible.id)}) && __loom.term.termPool.panes.size === 0 && !__loom.term.backgroundConnections().armed`, 'visible pane disposed and queue finished');
  let collected = false;
  for (let n = 0; n < 5; n++) {
    await page.send('HeapProfiler.collectGarbage');
    collected = await ev(`__closedVisiblePane.deref() === undefined`);
    if (collected) break;
    await ev(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve(true))))`);
  }
  ok(collected, 'the finished background queue releases the disposed visible terminal');
  ok(errors.length === 0, 'page has no runtime exceptions: ' + errors.join(' | '));
} catch (error) {
  failed = error;
  console.error('FAIL', error.stack || error.message);
} finally {
  page?.close();
  await chrome?.close();
  mock.kill('SIGTERM');
  if (mock.exitCode === null) await new Promise(resolve => mock.once('exit', resolve));
  fs.rmSync(home, { recursive: true, force: true });
}
if (failed) process.exitCode = 1;
