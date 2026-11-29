#!/usr/bin/env node
// The existing independent server-browser prototype, with two private Chromium
// profiles. Proves the real CDP path refreshes a cached resource without deleting
// the site's cookie/localStorage. This is not a production Web browser host.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import { setTimeout as sleep } from 'node:timers/promises';
import { startServer } from '../../prototypes/browser-server/server.mjs';
import { shotsDir, trackTestEnv } from './e2e-args.mjs';
import { ownedTempDir, registerProcess } from './test-resources.mjs';

const argv = process.argv.slice(2), shots = shotsDir(argv, '/tmp/argo-browser-hard-reload-cache');
const realHome = process.env.REAL_HOME || os.homedir();
const executable = process.env.LOOM_PROTOTYPE_CHROME || process.env.LOOM_CHROME || path.join(realHome, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell');
assert.ok(fs.existsSync(executable), 'Chromium executable exists');
const home = ownedTempDir('argo-hard-reload-cache-');
const previous = { HOME: process.env.HOME, LOOM_PROTOTYPE_CHROME: process.env.LOOM_PROTOTYPE_CHROME };
process.env.HOME = home;
for (const key of ['XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'XDG_DATA_HOME', 'XDG_CACHE_HOME', 'XDG_RUNTIME_DIR']) {
  previous[key] = process.env[key]; process.env[key] = path.join(home, key.toLowerCase());
  fs.mkdirSync(process.env[key], { recursive: true, mode: 0o700 });
}
trackTestEnv(process.env);
// Only the disposable test browsers use --no-sandbox, like web/dev/cdp.mjs.
const quote = (s) => "'" + s.replaceAll("'", "'\\''") + "'";
const launcher = path.join(home, 'chrome-test');
fs.writeFileSync(launcher, `#!/bin/sh\nexec ${quote(executable)} --no-sandbox "$@"\n`, { mode: 0o700 });
process.env.LOOM_PROTOTYPE_CHROME = launcher;
let version = 1, assetHits = 0, backend;
const fixture = http.createServer((req, res) => {
  if (req.url === '/asset.js') {
    assetHits++;
    res.writeHead(200, { 'Content-Type': 'text/javascript', 'Cache-Control': 'public, max-age=3600' });
    res.end(`window.assetVersion=${version}`); return;
  }
  res.writeHead(200, { 'Content-Type': 'text/html', 'Cache-Control': 'no-store' });
  res.end('<!doctype html><meta charset="utf-8"><title>缓存刷新示例</title><script src="/asset.js"></script><p>缓存刷新示例</p>');
});
const checks = [];
const ok = (condition, label) => { assert.ok(condition, label); checks.push(label); console.log('PASS', label); };
try {
  await new Promise((resolve) => fixture.listen(0, '127.0.0.1', resolve));
  const url = `http://127.0.0.1:${fixture.address().port}/`;
  backend = await startServer({ stateDir: path.join(home, 'state'), fixtureURL: url });
  for (const b of backend.browsers.values()) registerProcess(b.proc, process.env);
  const tab = [...backend.tabs.values()].find((t) => t.workspace === 'alpha');
  const api = async (op, args = {}, expected = 200, identity = 'first') => {
    const response = await fetch(`${backend.origin}/w/alpha/agent`, {
      method: 'POST', headers: { Authorization: `Bearer ${backend.credentials.alpha.agents[identity].token}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({ op, tab: tab.saved.id, args }),
    });
    const body = await response.json();
    assert.equal(response.status, expected, JSON.stringify(body));
    return body;
  };
  const ev = async (script) => (await api('eval', { script })).value;
  const wait = async (script, label) => {
    const deadline = Date.now() + 15000;
    while (Date.now() < deadline) {
      if (await ev(script)) return;
      await sleep(50);
    }
    throw new Error(`timeout ${label}`);
  };
  await wait('window.assetVersion === 1', 'initial resource');
  version = 2;
  // Each completion marker is lost with its document; do not accept the old page.
  await ev(`window.unsaved='draft'; localStorage.setItem('kept','yes'); document.cookie='kept=yes; SameSite=Strict'; true`);
  await api('reload');
  await wait(`document.readyState === 'complete' && !window.unsaved`, 'normal reload');
  ok(await ev('window.assetVersion === 1'), '普通刷新仍使用已缓存的子资源');
  const before = assetHits;
  await ev(`window.unsaved='draft'; true`);
  await api('reload', { hard: true });
  await wait(`document.readyState === 'complete' && window.assetVersion === 2 && !window.unsaved`, 'hard reload');
  ok(assetHits > before, '硬刷新通过真实 CDP 忽略缓存，拿到新资源');
  ok(await ev(`localStorage.getItem('kept') === 'yes' && document.cookie.includes('kept=yes')`), '硬刷新保留站点存储和 Cookie');
  await api('reload', { hard: 'true' }, 400);
  await api('reload', { hard: null }, 400);
  await api('reload', { hard: true }, 403, 'second');
  ok(true, '拒绝非法参数和其他 Agent 的标签');
  const viewer = async (route, body) => {
    const response = await fetch(`${backend.origin}/w/alpha/${route}`, { method: 'POST', headers: { Authorization: `Bearer ${backend.credentials.alpha.viewer}`, 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
    assert.equal(response.status, 200, await response.clone().text());
    return response.json();
  };
  const { session } = await viewer('attach', { tab: tab.saved.id, viewport: { width: 640, height: 480, dpr: 1 } });
  await viewer('takeover', { session, active: true });
  await api('reload', { hard: true }, 409);
  await viewer('takeover', { session, active: false });
  version = 3;
  await ev(`window.unsaved='draft'; true`);
  await api('reload', { hard: false });
  await wait(`document.readyState === 'complete' && !window.unsaved`, 'explicit normal reload');
  ok(await ev('window.assetVersion === 2'), '显式 hard:false 保持普通刷新，用户接管时拒绝硬刷新');
  fs.writeFileSync(path.join(shots, 'chromium-cache-results.json'), JSON.stringify({ engine: 'chromium', scope: 'independent server-browser prototype', checks, assetHits }, null, 2));
} finally {
  if (backend) {
    const receipts = await backend.close();
    fs.writeFileSync(path.join(shots, 'chromium-cache-cleanup.json'), JSON.stringify(receipts, null, 2));
  }
  fixture.closeAllConnections();
  await new Promise((resolve) => fixture.close(resolve));
  for (const [key, value] of Object.entries(previous)) {
    if (value === undefined) delete process.env[key]; else process.env[key] = value;
  }
  if (!argv.includes('--keep')) fs.rmSync(home, { recursive: true, force: true });
}
