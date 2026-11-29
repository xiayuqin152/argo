#!/usr/bin/env node
// N2: the Mac shell delivers focusHost/openSettings only after the page booted.
// The page registers its `loom:native` listener in `initHosts`, which runs
// after `didFinish`, and only then sets `document.documentElement.dataset.ready`.
//
// This e2e runs the exact `NativeBridge.pageBootWait` script from
// mac/Sources/LoomKit/Connection.swift in Chromium:
//   1. listener installed, ready not set → the event waits, then arrives when
//      the page sets its ready marker (the didFinish-but-not-booted case);
//   2. ready already set → the event arrives without waiting.
//
//   node web/dev/e2e-shell-boot-event.mjs
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage } from './cdp.mjs';
import { REPO } from './e2e-args.mjs';

const CONNECTION = path.join(REPO, 'mac/Sources/LoomKit/Connection.swift');
const MARKER = 'public static let pageBootWait = """';

function pageBootWait() {
  const source = fs.readFileSync(CONNECTION, 'utf8');
  const marker = source.indexOf(MARKER);
  assert.ok(marker >= 0, `NativeBridge.pageBootWait not found in ${CONNECTION}`);
  const from = marker + MARKER.length;
  const to = source.indexOf('"""', from);
  assert.ok(to > from, 'pageBootWait must be a closed triple-quoted string');
  return source.slice(from, to);
}

const wait = pageBootWait();
const event = `window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'focusHost', hostID: 'host-b' } }));`;
const deliver = `(async () => {\n${wait}\n${event}\n})()`;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
try {
  await page.evaluate(`window.__events = []; window.addEventListener('loom:native', (e) => window.__events.push(e.detail)); 0`);

  // 1. didFinish fired, boot not done: wait for the page's own ready marker.
  assert.equal(await page.evaluate(`document.documentElement.dataset.ready || ''`), '');
  const pending = page.send('Runtime.evaluate', { expression: deliver, awaitPromise: true, returnByValue: true });
  await sleep(150);
  assert.deepEqual(await page.evaluate('window.__events'), [],
    'the event must not reach the page before its boot listeners exist');

  await page.evaluate(`document.documentElement.dataset.ready = '1'; 0`);
  const result = await pending;
  assert.equal(result.exceptionDetails, undefined,
    `the boot wait threw: ${result.exceptionDetails?.exception?.description || ''}`);
  assert.deepEqual(await page.evaluate('window.__events'),
    [{ type: 'focusHost', hostID: 'host-b' }],
    'the event must arrive once the page sets its ready marker');

  // 2. an already booted page (a reload of the shell page) takes it at once.
  await page.evaluate(`window.__events = []; 0`);
  await page.evaluate(deliver);
  assert.deepEqual(await page.evaluate('window.__events'),
    [{ type: 'focusHost', hostID: 'host-b' }],
    'an already ready page delivers without waiting');

  console.log('PASS e2e-shell-boot-event: waits for boot, then delivers; ready delivers at once');
} finally {
  page.close();
  await chrome.close();
}
