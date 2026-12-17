#!/usr/bin/env node
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';

const pw = (await import(process.env.LOOM_PLAYWRIGHT || '/tmp/argo-deep-20261215.ZlAb2akw/pw/node_modules/playwright-core/index.mjs')).default;

const dir = path.dirname(fileURLToPath(import.meta.url));
const engineAt = process.argv.indexOf('--engine');
const shotAt = process.argv.indexOf('--screenshots');
const shotDir = shotAt >= 0 ? process.argv[shotAt + 1] : '';
const engines = process.argv.includes('--both') ? ['chromium', 'webkit'] : [engineAt < 0 ? 'chromium' : process.argv[engineAt + 1]];
if (!engines.every((e) => ['chromium', 'webkit'].includes(e))) throw new Error('--engine requires chromium|webkit');
if (shotDir) fs.mkdirSync(shotDir, { recursive: true });

const LOCAL_ID = '00000000-0000-4000-8000-000000000001';
const LEGACY_ID = '00000000-0000-4000-8000-000000000002';
const LINUX_ID = '00000000-0000-4000-8000-000000000003';

for (const engine of engines) {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-rsu-e2e-'));
  const roots = seed(home);
  const proc = spawn(process.execPath, [path.join(dir, 'mock.mjs'), '--home', home, '--fast', '--desktop-router', '--host-id', LOCAL_ID], { stdio: ['ignore', 'pipe', 'inherit'] });
  let browser;
  try {
    const info = await new Promise((resolve, reject) => {
      let output = '';
      const timer = setTimeout(() => reject(new Error('mock timeout')), 15000);
      proc.stdout.on('data', (d) => {
        output += d;
        const m = output.match(/LOOM_MOCK (.*)/);
        if (m) {
          clearTimeout(timer);
          resolve(JSON.parse(m[1]));
        }
      });
      proc.on('exit', (c) => reject(new Error('mock exit ' + c)));
    });

    await fetch(`http://127.0.0.1:${info.port}/api/projects`, {
      method: 'POST',
      headers: { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' },
      body: JSON.stringify({ name: 'DemoRepo', path: roots.container }),
    });

    browser = engine === 'webkit'
      ? await pw.webkit.launch({ headless: true })
      : await pw.chromium.launch({
        headless: true,
        executablePath: process.env.LOOM_CHROME || path.join(os.homedir(), '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell'),
        args: ['--no-sandbox'],
      });

    const context = await browser.newContext({ viewport: { width: 1280, height: 840 } });
    const shellHosts = () => [
      { id: LOCAL_ID, name: '本地', kind: 'local', state: 'online', message: '', attempt: 0, max: 3, address: '' },
      { id: LEGACY_ID, name: '旧版测试节点', kind: 'remote', state: 'online', message: '', attempt: 0, max: 3, address: '198.51.100.11:3432' },
      { id: LINUX_ID, name: '主力开发机', kind: 'remote', state: remoteShellState, message: '', attempt: 0, max: 3, address: '198.51.100.24:3432' },
    ];
    let remoteShellState = 'online';

    await context.addInitScript(({ localID, initialHosts }) => {
      window.__nativePosts = [];
      window.loomNative = {
        hostID: localID,
        hosts: initialHosts,
        links: {},
      };
      window.webkit = {
        messageHandlers: {
          loom: {
            postMessage(msg) {
              window.__nativePosts.push(msg);
            },
          },
        },
      };
      window.loom = { shell: { build: 5263, caps: ['app.update.check', 'device.tools'] } };
    }, { localID: LOCAL_ID, initialHosts: shellHosts() });

    const page = await context.newPage();
    const errors = [];
    page.on('pageerror', (e) => errors.push(String(e)));

    let remoteCurrent = { version: '1.0.105', build: 5262, commit: '3067ce9ff97490de0b8e75eb0495e4a24738a2c3' };
    const remoteTarget = { version: '1.0.106', build: 5263, commit: '0123456789abcdef0123456789abcdef01234567' };
    const remoteSha = 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855';
    let holdUpgradeHandover = false;
    let remoteChecks = 0;
    let remoteUpdates = 0;

    await page.route('**/api/hosts**', async (route) => {
      const req = route.request();
      const u = new URL(req.url());
      const p = u.pathname;
      const m = req.method();

      if (p === '/api/hosts' && m === 'GET') {
        await route.fulfill({
          status: 200,
          json: [
            { id: LOCAL_ID, name: '本地', kind: 'local', state: 'online', capabilities: ['desktop.router', 'files.source', 'agents.attention'] },
            { id: LEGACY_ID, name: '旧版测试节点', kind: 'remote', state: 'online', capabilities: ['files.source', 'agents.attention'] },
            {
              id: LINUX_ID,
              name: '主力开发机',
              kind: 'remote',
              state: remoteShellState === 'online' ? 'online' : 'offline',
              capabilities: ['files.source', 'agents.attention', 'runtime.argo-update'],
            },
          ],
        });
        return;
      }

      if (p === `/api/hosts/${LEGACY_ID}/workspaces` && m === 'GET') {
        await route.fulfill({ status: 200, json: [] });
        return;
      }
      if (p === `/api/hosts/${LEGACY_ID}/projects` && m === 'GET') {
        await route.fulfill({ status: 200, json: [] });
        return;
      }

      if ((p === `/api/hosts/${LINUX_ID}/runtime/argo` || p === '/api/runtime/argo') && m === 'GET') {
        if (holdUpgradeHandover) {
          await route.fulfill({ status: 503, json: { error: '服务正在原地重启' } });
          return;
        }
        const check = u.searchParams.get('check') === '1';
        if (check) remoteChecks += 1;
        const avail = check && remoteTarget.build > remoteCurrent.build;
        await route.fulfill({
          status: 200,
          json: {
            supported: true,
            supervised: true,
            canUpdate: true,
            updating: false,
            current: remoteCurrent,
            link: '/home/dev/.local/bin/argo',
            checked: check,
            ...(check ? {
              status: avail ? 'available' : 'current',
              available: avail,
              latest: remoteTarget,
              latestSha256: remoteSha,
            } : {}),
            rolledBack: [],
          },
        });
        return;
      }

      if (p === `/api/hosts/${LINUX_ID}/runtime/argo/update` && m === 'POST') {
        remoteUpdates += 1;
        const prev = remoteCurrent;
        holdUpgradeHandover = true;
        await route.fulfill({
          status: 200,
          json: {
            status: 'restarted',
            current: prev,
            target: remoteTarget,
            sha256: remoteSha,
            link: '/home/dev/.local/bin/argo',
            restarted: true,
          },
        });
        return;
      }

      if (p === `/api/hosts/${LINUX_ID}/health` && m === 'GET') {
        await route.fulfill({
          status: 200,
          json: {
            version: remoteCurrent.version,
            build: remoteCurrent.build,
            host: LINUX_ID,
            capabilities: ['files.source', 'agents.attention', 'runtime.argo-update'],
          },
        });
        return;
      }

      if (p === `/api/hosts/${LINUX_ID}/components` && m === 'GET') {
        await route.fulfill({
          status: 200,
          json: {
            components: [
              { name: 'supervise', label: '看护进程', pids: [501], build: 'v1.0.90-39b97b8f', current: false, restart: 'idle', why: '和 Argo 服务一起重启，终端与运行中会话不受影响' },
              { name: 'ptyd', label: '终端守护进程', pids: [502], build: 'v1.0.74-adbd641d', current: false, restart: 'idle', pending: false, gaveUp: true, error: '重启失败 3 次，已放弃：存在活动连接', why: '没有受管终端时才重启' },
              { name: 'serve', label: 'Argo 服务', pids: [500], build: `v${remoteCurrent.version}`, current: true },
            ],
          },
        });
        return;
      }

      if (p.startsWith(`/api/hosts/${LINUX_ID}/`)) {
        const sub = p.slice(`/api/hosts/${LINUX_ID}`.length);
        await route.continue({ url: `${u.origin}/api${sub}${u.search}` });
        return;
      }

      await route.continue();
    });

    await page.goto(info.url);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');

    await page.evaluate(() => window.loom.command('settingsPanel'));
    await page.locator('.settings-nav [data-cat="hosts"]').click();

    const localCard = page.locator(`#settings-panel-hosts .host-card[data-host="${LOCAL_ID}"]`);
    const legacyCard = page.locator(`#settings-panel-hosts .host-card[data-host="${LEGACY_ID}"]`);
    const linuxCard = page.locator(`#settings-panel-hosts .host-card[data-host="${LINUX_ID}"]`);

    await linuxCard.getByText(/v1\.0\.105（build 5262）/).waitFor();
    await legacyCard.getByText(/执行一次 argo update/).waitFor();
    assert.equal(await localCard.getByRole('button', { name: /检查更新/ }).count(), 0, 'Mac local host must not render Linux server update');

    // Click Check Update on Linux remote host
    await linuxCard.getByRole('button', { name: '主力开发机：检查更新' }).click();
    await linuxCard.getByRole('button', { name: '主力开发机：升级到 v1.0.106' }).waitFor();
    await linuxCard.getByText(/发现新版本 v1\.0\.106（build 5263）/).waitFor();
    assert.equal(remoteChecks, 1);

    if (shotDir && engine === 'chromium') {
      await page.screenshot({ path: path.join(shotDir, '01-hosts-update-available-dark.png') });
      await page.setViewportSize({ width: 760, height: 780 });
      await page.screenshot({ path: path.join(shotDir, '02-hosts-update-available-narrow.png') });
      await page.setViewportSize({ width: 1280, height: 840 });
    }

    // Trigger One-Click Upgrade; simulate remote briefly going connecting during handover
    await linuxCard.getByRole('button', { name: '主力开发机：升级到 v1.0.106' }).click();
    await linuxCard.getByRole('button', { name: '主力开发机：等待重连…' }).waitFor();

    remoteShellState = 'connecting';
    await page.evaluate((hosts) => window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hosts', hosts } })), shellHosts());
    await linuxCard.getByText(/服务端正在切换到 v1\.0\.106/).waitFor();

    if (shotDir && engine === 'chromium') {
      await page.screenshot({ path: path.join(shotDir, '03-hosts-reconnecting-dark.png') });
    }

    // Complete handover -> remote comes back online on v1.0.106
    remoteCurrent = remoteTarget;
    holdUpgradeHandover = false;
    remoteShellState = 'online';
    await page.evaluate((hosts) => window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hosts', hosts } })), shellHosts());

    await linuxCard.getByText(/已升级到 v1\.0\.106（build 5263）/).waitFor();
    assert.equal(remoteUpdates, 1);

    if (shotDir && engine === 'chromium') {
      await page.screenshot({ path: path.join(shotDir, '04-hosts-upgraded-dark.png') });
    }

    // Focus remote Linux host and verify Settings -> 关于 shows Argo 服务端更新 + gaveUp retry without duplicate prefix
    await linuxCard.getByRole('button', { name: '主力开发机：在侧栏打开' }).click();
    await page.evaluate(() => window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'openSettings', section: 'about' } })));

    const aboutPanel = page.locator('#settings-panel-about');
    await aboutPanel.locator('.argo-server-update').getByText(/Argo 服务端更新/).waitFor();
    await aboutPanel.locator('.argo-server-update').getByText(/v1\.0\.106（build 5263）/).waitFor();
    await aboutPanel.getByRole('button', { name: '重试重启' }).waitFor();
    const aboutText = await aboutPanel.textContent();
    assert.doesNotMatch(aboutText, /重启失败：重启失败/);
    assert.doesNotMatch(aboutText, /\b(null|undefined|loomd|Loom)\b/);

    // Switch to Light appearance and verify visual rendering in Settings -> 关于 and 远程
    if (shotDir && engine === 'chromium') {
      await page.screenshot({ path: path.join(shotDir, '05-about-server-update-dark.png') });
      await page.locator('.settings-nav [data-cat="appearance"]').click();
      await page.locator('[data-key="uiAppearance"]').getByText('亮色').click();
      await page.locator('.settings-nav [data-cat="about"]').click();
      await aboutPanel.locator('.argo-server-update').waitFor();
      await page.screenshot({ path: path.join(shotDir, '06-about-server-update-light.png') });
      await page.locator('.settings-nav [data-cat="hosts"]').click();
      await linuxCard.waitFor();
      await page.screenshot({ path: path.join(shotDir, '07-hosts-upgraded-light.png') });
    }

    assert.deepEqual(errors, []);
    console.log(`${engine}: remote server version display, check, handover reconnect, legacy hint, and About integration passed`);
  } finally {
    await browser?.close();
    await new Promise((resolve) => {
      if (proc.exitCode !== null || proc.signalCode !== null) resolve();
      else {
        proc.once('exit', resolve);
        proc.kill('SIGKILL');
      }
    });
    fs.rmSync(home, { recursive: true, force: true });
  }
}
