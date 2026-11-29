#!/usr/bin/env node
// The mock must permit the same Blob-backed images as the production page.
// Check the real renderer, rather than only comparing CSP strings.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { createInterface } from 'node:readline';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-mock-csp-'));
seed(home);
const mock = spawn(process.execPath, [fileURLToPath(new URL('./mock.mjs', import.meta.url)), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'pipe'] });
let stderr = '', chrome, page;
mock.stderr.on('data', (data) => { stderr += data; });
const lines = createInterface({ input: mock.stdout });
const ready = new Promise((resolve, reject) => {
  lines.on('line', (line) => { if (line.startsWith('LOOM_MOCK ')) resolve(JSON.parse(line.slice(10))); });
  mock.once('error', reject);
  mock.once('exit', (code) => reject(Error(`mock exited ${code}: ${stderr}`)));
});
const until = async (source, label) => {
  for (const deadline = Date.now() + 10000; Date.now() < deadline;) {
    if (await page.evaluate(source)) return;
    await new Promise((resolve) => setTimeout(resolve, 30));
  }
  throw Error('Mock CSP timeout: ' + label);
};
try {
  const info = await ready;
  chrome = await launchChrome(); page = await connectPage(chrome.port);
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Page.navigate', { url: `http://127.0.0.1:${info.port}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement?.dataset.ready === '1'`, 'page ready');
  await page.evaluate(`window.blobImage = new Image(); blobImage.id = 'driver-blob-image';
    window.blobImageURL = URL.createObjectURL(new Blob(['<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1" fill="red"/></svg>'], {type:'image/svg+xml'}));
    blobImage.src = blobImageURL; document.body.append(blobImage); true`);
  await until(`blobImage.complete`, 'image settled');
  assert.equal(await page.evaluate('blobImage.naturalWidth'), 1, 'the mock CSP permits Blob-backed images');
  await page.evaluate('blobImage.remove(); URL.revokeObjectURL(blobImageURL); true');
  console.log('PASS mock CSP: Blob-backed image loaded in the real renderer');
} finally {
  page?.close(); await chrome?.close();
  if (mock.exitCode === null && mock.signalCode === null) {
    const stopped = new Promise((resolve) => mock.once('exit', resolve));
    mock.kill('SIGTERM'); await stopped;
  }
  lines.close(); fs.rmSync(home, { recursive: true, force: true });
}
