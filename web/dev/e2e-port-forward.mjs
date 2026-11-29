#!/usr/bin/env node
// Real private daemon + Chromium/WebKit. The test Mac implements the existing
// authenticated host/gateway protocols and owns actual loopback listeners.
// No physical Mac, real user daemon or user terminal is used.
// node web/dev/e2e-port-forward.mjs --engine both --loomd FILE --shots DIR
import assert from 'node:assert/strict';
import fs from 'node:fs';
import net from 'node:net';
import tls from 'node:tls';
import crypto from 'node:crypto';
import path from 'node:path';
import { once } from 'node:events';
import { spawn } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { RawWebSocket } from './raw-ws.mjs';
import { freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { opt, loomdBinary, shotsDir, chromePath, trackTestEnv, recordOwned, stopOwned } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const engines = opt(argv, '--engine', 'chromium') === 'both' ? ['chromium', 'webkit'] : [opt(argv, '--engine', 'chromium')];
assert(engines.every((v) => ['chromium', 'webkit'].includes(v)));
const shots = shotsDir(argv, '/tmp/argo-verify-1110/feat-port-forward');
const binary = fs.realpathSync(loomdBinary(argv));
const pwPath = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
const pwModule = await import(pathToFileURL(pwPath).href);
const pw = pwModule.default || pwModule;
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
async function until(fn, message, ms = 20000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) { last = await fn(); if (last) return last; await sleep(70); }
  throw Error(`${message}: ${JSON.stringify(last)}`);
}
function jsonLine(socket) {
  return new Promise((resolve, reject) => {
    let buffer = Buffer.alloc(0);
    const cleanup = () => { socket.off('data', data); socket.off('error', fail); socket.off('close', closed); };
    const fail = (e) => { cleanup(); reject(e); };
    const closed = () => fail(Error('test gateway closed'));
    const data = (chunk) => {
      buffer = Buffer.concat([buffer, chunk]);
      const end = buffer.indexOf(10);
      if (end < 0) return;
      socket.pause(); cleanup();
      if (buffer.length > end + 1) socket.unshift(buffer.subarray(end + 1));
      try { resolve(JSON.parse(buffer.subarray(0, end).toString())); } catch (e) { reject(e); }
    };
    socket.on('data', data); socket.once('error', fail); socket.once('close', closed); socket.resume();
  });
}

async function scenario(engine) {
  const root = fs.realpathSync(fs.mkdtempSync('/tmp/argo-forward-'));
  const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|CLAUDE_CONFIG_DIR|CODEX_HOME|HTTP_PROXY|HTTPS_PROXY|ALL_PROXY|http_proxy|https_proxy|all_proxy)/.test(key)));
  for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'runtime' })) {
    env[key] = path.join(root, dir); fs.mkdirSync(env[key], { recursive: true, mode: 0o700 });
  }
  fs.mkdirSync(path.join(root, 'config/loom'), { recursive: true });
  fs.mkdirSync(path.join(root, 'bin'));
  fs.symlinkSync(binary, path.join(root, 'bin/argo-cli'));
  fs.writeFileSync(path.join(root, 'config/loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }));
  trackTestEnv(env);
  const cli = (args, executable = binary) => new Promise((resolve, reject) => {
    const child = spawn(executable, args, { env, stdio: ['ignore', 'pipe', 'pipe'] });
    let stdout = '', stderr = '';
    child.stdout.on('data', (v) => { stdout += v; }); child.stderr.on('data', (v) => { stderr += v; });
    child.once('error', reject); child.once('exit', (code) => resolve({ code, stdout, stderr }));
  });
  const argo = async (...args) => {
    const r = await cli(['channel', ...args], path.join(root, 'bin/argo-cli'));
    assert.equal(r.code, 0, r.stderr); return r.stdout;
  };
  const listen = (server, port = 0) => new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen({ host: '127.0.0.1', port, exclusive: true }, () => { server.off('error', reject); resolve(server.address().port); });
  });
  const port = await freePort();
  const base = `http://127.0.0.1:${port}`;
  let browser, page, host, control, auth, pairing, token;
  const sockets = new Set(), saved = new Map(), servers = new Map(), audit = [], snapshots = [], errors = [];
  let fixtureFailure;
  const track = (socket) => { sockets.add(socket); socket.once('close', () => sockets.delete(socket)); socket.on('error', () => {}); return socket; };
  async function gateway(request) {
    const socket = track(tls.connect({ host: '127.0.0.1', port: pairing.port, minVersion: 'TLSv1.3', rejectUnauthorized: false }));
    await once(socket, 'secureConnect');
    assert.equal(crypto.createHash('sha256').update(socket.getPeerCertificate().raw).digest('base64url'), pairing.fingerprint);
    socket.write(JSON.stringify({ v: 1, ...auth, ...request }) + '\n');
    const response = await jsonLine(socket);
    if (!response.ok) { socket.destroy(); throw Error(JSON.stringify(response)); }
    return { socket, response };
  }
  async function startGateway() {
    const paired = await cli(['pair', '--host', '127.0.0.1', '--no-qr']);
    assert.equal(paired.code, 0, paired.stderr);
    const fields = paired.stdout.split('\n').find((v) => v.startsWith('argo1:')).trim().split(':');
    pairing = { port: Number(fields[2]), fingerprint: fields[3] }; auth = {};
    const pair = await gateway({ op: 'pair', secret: fields[4], name: 'isolated forwarding test Mac' });
    auth = { device: pair.response.device, token: pair.response.token }; pair.socket.destroy();
    control = (await gateway({ op: 'control' })).socket;
    control.write(JSON.stringify({ type: 'hello', version: 'forward-e2e', capabilities: [] }) + '\n');
    const current = control;
    (async () => {
      try {
        for (;;) {
          const m = await jsonLine(current);
          if (m.type !== 'open') continue;
          const spec = saved.get(m.channel);
          if (!spec || spec.kind !== 'from-mac') throw Error('unknown reverse channel');
          const dest = new URL('tcp://' + spec.target);
          const { socket } = await gateway({ op: 'attach', stream: m.stream });
          const local = track(net.connect(Number(dest.port), dest.hostname.replace(/^\[|\]$/g, '')));
          socket.pipe(local); local.pipe(socket); socket.resume();
        }
      } catch (e) { if (current === control) fixtureFailure = e; }
    })();
  }
  async function openMac(s) {
    let resolved = { ...s };
    if (s.kind === 'to-mac') {
      const server = net.createServer(async (local) => {
        track(local);
        const dest = new URL('tcp://' + (s.target || `127.0.0.1:${s.port}`));
        try {
          const { socket } = await gateway({ op: 'connect', host: dest.hostname.replace(/^\[|\]$/g, ''), port: Number(dest.port) });
          local.pipe(socket); socket.pipe(local); socket.resume();
        } catch (e) { fixtureFailure = e; local.destroy(); }
      });
      const localPort = await listen(server, s.localPort === -1 ? 0 : s.localPort || s.port);
      resolved = { ...s, ...(s.localPort ? { localPort } : {}) };
      servers.set(s.name, server);
    }
    saved.set(s.name, resolved);
    return resolved;
  }
  const closeMac = async (name) => {
    const server = servers.get(name); servers.delete(name);
    if (server) { server.close(); await until(() => !server.listening, 'test Mac listener closed'); }
    saved.delete(name);
  };
  async function connectMac() {
    let snapshotDone;
    const snapshot = new Promise((resolve, reject) => { snapshotDone = { resolve, reject }; });
    host = new RawWebSocket(base.replace('http:', 'ws:') + '/api/mac/host', { headers: { Authorization: 'Bearer ' + token, Origin: base } });
    const current = host;
    host.onmessage = ({ data }) => {
      const m = JSON.parse(data);
      (async () => {
        if (m.type === 'channels') {
          snapshots.push(m.channels);
          for (const s of m.channels) {
            const consent = (value) => Object.fromEntries(Object.entries(value).filter(([k]) => ['name', 'kind', 'target', 'port', 'tcp', 'localPort'].includes(k)));
            assert.deepEqual(consent(saved.get(s.name)), consent(s));
            if (s.kind === 'to-mac') await openMac(saved.get(s.name));
          }
          current.send(JSON.stringify({ type: 'channel-stats', channels: m.channels.map((s) => ({ name: s.name, state: 'ready', conns: 0, bytesIn: 0, bytesOut: 0 })) }));
          snapshotDone.resolve(); return;
        }
        if (m.type || !m.id) return;
        audit.push({ op: m.op, args: m.args });
        try {
          let result = {};
          if (m.op === 'channel.close') await closeMac(m.args.name);
          if (m.op === 'channel.open') {
            const resolved = await openMac(m.args);
            if (resolved.kind === 'to-mac') result = { localPort: resolved.localPort || resolved.port };
          }
          current.send(JSON.stringify({ id: m.id, result, effect: 'L0' }));
        } catch (e) { current.send(JSON.stringify({ id: m.id, code: 'failed', error: e.code === 'EADDRINUSE' ? 'Mac 端口已被占用' : e.message })); }
      })().catch((e) => { fixtureFailure = e; snapshotDone.reject(e); });
    };
    await snapshot;
  }
  async function suspendMac() {
    const oldHost = host; host = null; oldHost?.close();
    const oldControl = control; control = null; oldControl?.destroy();
    for (const server of servers.values()) server.close(); servers.clear();
    for (const socket of sockets) socket.destroy();
  }
  const request = async (endpoint, body, method = body === undefined ? 'GET' : 'POST') => {
    const r = await fetch(base + endpoint, { method, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await r.text();
    if (!r.ok) throw Error(`${r.status}: ${text}`);
    return text ? JSON.parse(text) : null;
  };
  const shot = async (name) => page.screenshot({ path: path.join(shots, `${engine}-${name}.png`) });
  const ok = (message) => console.log(`✓ [${engine}] ${message}`);
  try {
    const start = await cli(['serve', '--daemon', '--port', String(port)]); assert.equal(start.code, 0, start.stderr);
    token = (await cli(['token'])).stdout.trim();
    await startGateway(); await connectMac();
    for (const [method, endpoint, body] of [['POST', '/api/channels/open', { toMac: 3000 }], ['PUT', '/api/channels/example', { toMac: 3000 }], ['POST', '/api/channels/close', { name: 'x' }]]) {
      assert.equal((await fetch(base + endpoint, { method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })).status, 401);
    }
    ok('新建、编辑、关闭写入均要求鉴权');
    const beforeInvalid = audit.length;
    await assert.rejects(() => request('/api/channels/open', { fromMac: 'localhost:05037' }), /400/);
    const invalidCLI = await cli(['channel', 'open', '--from-mac', 'localhost:+5037'], path.join(root, 'bin/argo-cli'));
    assert.equal(invalidCLI.code, 2);
    assert.equal(audit.length, beforeInvalid);
    const usageCLI = await cli(['channel', 'edit'], path.join(root, 'bin/argo-cli'));
    assert(usageCLI.stderr.includes('argo-cli channel edit') && !usageCLI.stderr.includes('loomd channel'));
    ok('非规范设备端口在 Mac 操作前被拒绝，CLI 错误保留 argo-cli 名称');
    const project = path.join(root, 'project'); fs.mkdirSync(project);
    const ws = await createProjectFixture(request, '端口转发验收', [project]);
    const httpPort = await freePort();
    const term = await request('/api/terminals', { ws: ws.id, cwd: project, context: 'root:' + project, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 25, title: '工作区服务' });
    await request(`/api/terminals/${term.id}/input`, { data: `python3 -m http.server ${httpPort} --bind 127.0.0.1\r` });
    await until(async () => (await request(`/api/workspaces/${ws.id}/ports`)).ports.some((p) => p.port === httpPort), 'detected workspace listener');
    browser = engine === 'webkit' ? await pw.webkit.launch({ headless: true }) : await pw.chromium.launch({ executablePath: chromePath(), headless: true, args: ['--no-sandbox', '--disable-gpu'] });
    page = await browser.newPage({ viewport: { width: 1280, height: 900 } });
    // WPE's pageerror stream also contains caught network diagnostics when
    // this scenario intentionally takes the remote offline. Collect actual
    // uncaught errors/rejections from every document instead.
    await page.exposeFunction('__argoUncaught', (message) => errors.push(message));
    await page.addInitScript(() => {
      window.addEventListener('error', e => { if (e.error || e.message) void window.__argoUncaught(e.error?.stack || e.message); });
      window.addEventListener('unhandledrejection', e => void window.__argoUncaught(e.reason?.stack || String(e.reason)));
    });
    await page.goto(base + '/?t=' + token);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
    await page.locator('.sb-item.ports:not([hidden])').click();
    await page.getByRole('button', { name: '转发到 Mac', exact: true }).first().click();
    const form = page.locator('.channel-forward');
    await form.waitFor();
    assert.equal(await form.locator('[name=port]').inputValue(), String(httpPort));
    assert.equal(await form.locator('[name=localPort]').inputValue(), '');
    await form.locator('[name=name]').fill('workspace-web');
    await form.locator('[name=label]').fill('工作区预览');
    await shot('01-create');
    await form.getByRole('button', { name: '保存转发', exact: true }).click();
    await until(async () => (await request('/api/channels')).channels.some((c) => c.name === 'workspace-web' && c.localPort > 0), 'saved mapped listener');
    let channel = (await request('/api/channels')).channels.find((c) => c.name === 'workspace-web');
    assert.notEqual(channel.localPort, httpPort);
    assert.equal((await fetch(`http://127.0.0.1:${channel.localPort}`, { signal: AbortSignal.timeout(5000) })).status, 200);
    ok('检测端口复用表单，自动分配 Mac 端口并经真实网关传输 HTTP');
    const row = page.locator('[data-channel=workspace-web]');
    const labelAudit = audit.length;
    const held = track(net.connect(channel.localPort, '127.0.0.1'));
    await once(held, 'connect');
    held.write('GET / HTTP/1.0\r\n');
    await row.getByRole('button', { name: '编辑', exact: true }).click();
    await form.locator('[name=label]').fill('只改标签');
    await form.getByRole('button', { name: '保存转发', exact: true }).click();
    await until(async () => (await request('/api/channels')).channels.find((c) => c.name === 'workspace-web')?.label === '只改标签', 'label-only saved');
    await form.waitFor({ state: 'detached' });
    assert.equal(audit.length, labelAudit, 'label-only update must send no Mac operation');
    const heldResponse = new Promise((resolve, reject) => { let bytes = ''; held.on('data', (v) => { bytes += v; }); held.once('end', () => resolve(bytes)); held.once('error', reject); });
    held.write('\r\n');
    assert((await heldResponse).startsWith('HTTP/1.0 200'));
    ok('只改标签保持现有连接，Mac 操作与授权次数均不增加');
    await row.getByRole('button', { name: '编辑', exact: true }).click();
    const explicit = await freePort();
    await form.locator('[name=localPort]').fill(String(explicit));
    await form.locator('[name=host]').fill('localhost');
    await form.locator('[name=label]').fill('已编辑预览');
    await form.getByRole('button', { name: '保存转发', exact: true }).click();
    await until(async () => (await request('/api/channels')).channels.find((c) => c.name === 'workspace-web')?.localPort === explicit, 'edit uses explicit port');
    assert.equal((await fetch(`http://127.0.0.1:${explicit}`, { signal: AbortSignal.timeout(5000) })).status, 200);
    await until(async () => await row.locator('strong').textContent() === '已编辑预览', 'edited label rendered');
    await row.locator('summary').click();
    await shot('02-edited');
    const geometry = await page.locator('.ports-pop').evaluate((el) => { const r = el.getBoundingClientRect(); const bar = document.querySelector('.sb-item.ports').getBoundingClientRect(); return { bottom: r.bottom, top: r.top, bar: bar.top }; });
    assert(geometry.bottom <= geometry.bar + 2 && geometry.top >= 0, JSON.stringify(geometry));
    ok('可编辑标签、目标和本地端口，弹层仍贴底栏');

    const busy = net.createServer(); const busyPort = await listen(busy);
    try {
      await row.getByRole('button', { name: '编辑', exact: true }).click();
      await form.locator('[name=localPort]').fill(String(busyPort));
      await form.getByRole('button', { name: '保存转发', exact: true }).click();
      await until(() => form.locator('[role=alert]').allTextContents().then((values) => values.some((v) => v.includes('已被占用'))), 'collision message');
      assert.equal((await request('/api/channels')).channels.find((c) => c.name === 'workspace-web').localPort, explicit);
      const conn = net.connect(busyPort, '127.0.0.1'); await once(conn, 'connect'); conn.destroy();
      await shot('03-conflict');
      await form.getByRole('button', { name: '取消', exact: true }).click();
    } finally { busy.close(); }
    ok('端口冲突清晰可见，原监听和原转发保留');

    await page.getByRole('button', { name: '新建转发', exact: true }).click();
    await form.locator('[name=kind]').selectOption('from-mac');
    await form.locator('[name=port]').fill(String(httpPort));
    await form.locator('[name=name]').fill('mac-reverse');
    await form.locator('[name=label]').fill('Mac 服务');
    await form.getByRole('button', { name: '保存转发', exact: true }).click();
    channel = await until(async () => (await request('/api/channels')).channels.find((c) => c.name === 'mac-reverse'), 'reverse saved');
    assert(channel.tcp >= 1024);
    assert.equal((await fetch(`http://127.0.0.1:${channel.tcp}`, { signal: AbortSignal.timeout(5000) })).status, 200);
    ok('Mac → 开发机方向自动监听，通过 reverse/attach 传输');
    const busyDev = net.createServer(); const busyDevPort = await listen(busyDev);
    try {
      const beforeDevConflict = audit.length;
      await page.locator('[data-channel=mac-reverse]').getByRole('button', { name: '编辑', exact: true }).click();
      await form.locator('[name=localPort]').fill(String(busyDevPort));
      await form.getByRole('button', { name: '保存转发', exact: true }).click();
      await until(() => form.locator('[role=alert]').allTextContents().then((values) => values.some((v) => v.includes('已被占用'))), 'dev collision before Mac');
      assert.equal(audit.length, beforeDevConflict);
      assert.equal((await fetch(`http://127.0.0.1:${channel.tcp}`, { signal: AbortSignal.timeout(5000) })).status, 200);
      await form.getByRole('button', { name: '取消', exact: true }).click();
    } finally { busyDev.close(); }
    await argo('open', '--from-mac', `localhost:${httpPort}`, '--name', 'socket-only', '--json');
    const socketAudit = audit.length;
    await page.getByRole('button', { name: '刷新', exact: true }).click();
    await page.locator('[data-channel=socket-only]').getByRole('button', { name: '编辑', exact: true }).click();
    assert.equal(await form.locator('[name=tcpEnabled]').isChecked(), false);
    assert.equal(await form.locator('[name=localPort]').isDisabled(), true);
    await shot('05-socket-only');
    await form.locator('[name=label]').fill('仍为私有 socket');
    await form.getByRole('button', { name: '保存转发', exact: true }).click();
    await until(async () => (await request('/api/channels')).channels.find((c) => c.name === 'socket-only')?.label === '仍为私有 socket', 'socket-only label saved');
    assert.equal(audit.length, socketAudit);
    assert.equal((await request('/api/channels')).channels.find((c) => c.name === 'socket-only').tcp || 0, 0);
    await argo('close', 'socket-only');
    ok('远程端口冲突不触发 Mac 操作；旧 socket-only 标签编辑不新增 TCP');
    assert(audit.some((r) => r.op === 'channel.open' && r.args.name === 'mac-reverse' && r.args.tcp === channel.tcp));
    await suspendMac();
    await until(async () => (await request('/api/channels')).channels.every((c) => c.state === 'disconnected'), 'sleep disconnected');
    await request('/api/channels/close', { name: 'mac-reverse' }); saved.delete('mac-reverse');
    await startGateway(); await connectMac();
    assert.equal(snapshots.at(-1).length, 1);
    assert.equal(snapshots.at(-1)[0].localPort, explicit);
    assert.equal((await fetch(`http://127.0.0.1:${explicit}`, { signal: AbortSignal.timeout(5000) })).status, 200);
    await page.reload(); await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.locator('.sb-item.ports:not([hidden])').click();
    await until(() => page.locator('.ports-pop .channels-group [data-channel=workspace-web]').count(), '一次打开即见通道分组，page reload kept saved label');
    await shot('04-restored');
    ok('模拟睡眠重连后恢复相同端口；离线关闭的通道不复活，刷新保留标签');

    await argo('open', '--from-mac', `localhost:${httpPort}`, '--local-port', '0', '--name', 'cli-test', '--label', 'CLI 转发', '--json');
    let listed = JSON.parse(await argo('list', '--json'));
    assert(listed.channels.some((c) => c.name === 'cli-test' && c.tcp >= 1024 && c.label === 'CLI 转发'));
    await argo('edit', 'cli-test', '--from-mac', `localhost:${httpPort}`, '--local-port', '0', '--label', 'CLI 编辑', '--json');
    await argo('close', 'cli-test');
    listed = JSON.parse(await argo('list', '--json')); assert(!listed.channels.some((c) => c.name === 'cli-test'));
    ok('argo-cli channel 新建、列出、编辑和关闭通过');

    await suspendMac();
    assert.equal((await cli(['stop'])).code, 0);
    assert.equal((await cli(['serve', '--daemon', '--port', String(port)])).code, 0);
    await startGateway(); await connectMac();
    assert.equal(snapshots.at(-1)[0].localPort, explicit);
    assert.equal(snapshots.at(-1)[0].label, '已编辑预览');
    await page.reload(); await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.locator('.sb-item.ports:not([hidden])').click();
    await until(() => page.locator('.ports-pop .channels-group [data-channel=workspace-web]').count(), '弹层直接渲染通道分组');
    await page.locator('.ports-pop .channels-group [data-channel=workspace-web]').getByRole('button', { name: '关闭通道', exact: true }).click();
    await until(async () => !(await request('/api/channels')).channels.length, 'UI close persisted');
    await until(() => saved.size === 0, 'Mac close acknowledged');
    assert.equal(errors.length, 0, errors.join('\n')); assert.ifError(fixtureFailure);
    ok('私有 daemon 重启恢复；Web 关闭同步清理并持久化');
    fs.writeFileSync(path.join(shots, `${engine}-result.json`), JSON.stringify({ engine, passed: true, screenshots: 5, audit: audit.map(({ op, args }) => ({ op, name: args.name })), snapshots: snapshots.map((rows) => rows.map((c) => c.name)), errors }, null, 2));
  } catch (e) {
    if (page) await shot('failure').catch(() => {});
    throw e;
  } finally {
    await browser?.close(); await suspendMac();
    await cli(['stop']);
    const remaining = await stopOwned(recordOwned(env), env);
    assert.equal(remaining.length, 0, `private processes left: ${remaining}`);
  }
}
for (const engine of engines) await scenario(engine);
