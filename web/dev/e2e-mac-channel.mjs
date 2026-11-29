#!/usr/bin/env node
// Real private loomd + Chromium/WebKit + fake Mac control host. No physical Mac,
// gateway connection, model, user PTY, or installed device service is used.
// node web/dev/e2e-mac-channel.mjs [--engine chromium|webkit] [--loomd FILE] [--shots DIR]
import fs from 'node:fs';
import path from 'node:path';
import net from 'node:net';
import tls from 'node:tls';
import crypto from 'node:crypto';
import { once } from 'node:events';
import { spawn, spawnSync } from 'node:child_process';
import { freePort } from './cdp.mjs';
import { launchEngine } from './page-engine.mjs';
import { RawWebSocket } from './raw-ws.mjs';
import { loomdBinary, trackTestEnv } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const opt = (key, fallback) => argv.includes(key) ? argv[argv.indexOf(key) + 1] : fallback;
const ENGINE = opt('--engine', 'chromium');
if (!['chromium', 'webkit'].includes(ENGINE)) throw new Error(`--engine 需要 chromium 或 webkit，收到 ${ENGINE}`);
const evidence = opt('--shots', '/tmp/argo-feedback-20261101/mac_channel-evidence');
fs.mkdirSync(evidence, { recursive: true });
const base = fs.realpathSync(fs.mkdtempSync('/tmp/argo-mac-channel-'));
for (const d of ['home', 'state', 'config/loom', 'data', 'cache', 'runtime', 'bin']) fs.mkdirSync(path.join(base, d), { recursive: true, mode: 0o700 });
const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !/^(LOOM_|ORCA_|VSCODE_|CLAUDE_CONFIG_DIR|CODEX_HOME|HTTP_PROXY|HTTPS_PROXY|ALL_PROXY|http_proxy|https_proxy|all_proxy)/.test(k)));
Object.assign(env, { HOME: path.join(base, 'home'), XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_DATA_HOME: path.join(base, 'data'), XDG_CACHE_HOME: path.join(base, 'cache'), XDG_RUNTIME_DIR: path.join(base, 'runtime') });
env.LOOM_CLI_PATH = path.join(base, 'bin');
const largeNative = path.join(base, 'bin/large-native');
const fixtureFD = fs.openSync(largeNative, 'w', 0o700); fs.ftruncateSync(fixtureFD, 300 * 1024 * 1024); fs.closeSync(fixtureFD);
fs.writeFileSync(path.join(base, 'bin/launcher'), `#!/bin/sh\nexec '${largeNative}'\n`, { mode: 0o700 });
let binary = loomdBinary(argv, path.join(base, 'bin'));
binary = fs.realpathSync(binary);
fs.writeFileSync(path.join(base, 'config/loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });
trackTestEnv(env);
const run = (...args) => spawnSync(binary, args, { env, encoding: 'utf8', timeout: 30000 });
const asyncRun = (...args) => {
  const child = spawn(binary, args, { env, stdio: ['ignore', 'pipe', 'pipe'] });
  const done = new Promise((resolve, reject) => {
    let stdout = '', stderr = '';
    child.stdout.on('data', (d) => { stdout += d; }); child.stderr.on('data', (d) => { stderr += d; });
    child.on('error', reject); child.on('exit', (code, signal) => resolve({ code, signal, stdout, stderr }));
  });
  return { child, done };
};
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const until = async (f, message, timeout = 15000) => {
  const start = Date.now(); let value;
  while (Date.now() - start < timeout) { value = await f(); if (value) return value; await sleep(60); }
  throw new Error(`${message}: ${JSON.stringify(value)}`);
};
const ok = (value, message) => { if (!value) throw new Error(message); console.log('✓ ' + message); };
const port = await freePort();
const origin = `http://127.0.0.1:${port}`;
let host, chrome, page, activeCLI;
const owned = new Map();
function recordOwned() {
  for (const name of fs.readdirSync('/proc').filter((s) => /^\d+$/.test(s))) {
    try {
      const environment = fs.readFileSync(`/proc/${name}/environ`, 'utf8').split('\0');
      if (!environment.includes(`XDG_STATE_HOME=${env.XDG_STATE_HOME}`)) continue;
      const stat = fs.readFileSync(`/proc/${name}/stat`, 'utf8');
      owned.set(Number(name), stat.slice(stat.lastIndexOf(')') + 2).split(' ')[19]);
    } catch { /* process exited */ }
  }
}
// Test-only Mac gateway client. Every attach has its own TLS stream, just as
// the Mac app does. The fixture writes one 64 KiB chunk at a time with credit
// from the socket's drain event; neither side builds a 300 MiB buffer.
const gatewaySockets = new Set();
let gatewayAuth = {};
function line(socket) {
  return new Promise((resolve, reject) => {
    let buffer = Buffer.alloc(0);
    const fail = (e) => { cleanup(); reject(e); };
    const closed = () => fail(new Error('gateway closed before JSON line'));
    const cleanup = () => { socket.off('data', data); socket.off('error', fail); socket.off('end', closed); socket.off('close', closed); };
    const data = (chunk) => {
      buffer = Buffer.concat([buffer, chunk]);
      const end = buffer.indexOf(10);
      if (end < 0) { if (buffer.length > 65536) fail(new Error('oversized gateway line')); return; }
      socket.pause(); cleanup();
      if (buffer.length > end + 1) socket.unshift(buffer.subarray(end + 1));
      try { resolve(JSON.parse(buffer.subarray(0, end).toString())); } catch (e) { reject(e); }
    };
    socket.on('data', data); socket.once('error', fail); socket.once('end', closed); socket.once('close', closed); socket.resume();
  });
}
async function gatewayOpen(code, request) {
  const socket = tls.connect({ host: '127.0.0.1', port: code.port, minVersion: 'TLSv1.3', rejectUnauthorized: false });
  gatewaySockets.add(socket);
  socket.on('close', () => gatewaySockets.delete(socket));
  socket.on('error', () => {}); // each operation below handles its own failure
  await once(socket, 'secureConnect');
  const fingerprint = crypto.createHash('sha256').update(socket.getPeerCertificate().raw).digest('base64url');
  if (fingerprint !== code.fingerprint) throw new Error('fake Mac gateway fingerprint mismatch');
  socket.write(JSON.stringify({ v: 1, ...gatewayAuth, ...request }) + '\n');
  const response = await line(socket);
  if (!response.ok) throw new Error(`fake Mac gateway ${request.op}: ${JSON.stringify(response)}`);
  return { socket, response };
}
async function startGatewayMac() {
  const paired = run('pair', '--host', '127.0.0.1', '--no-qr');
  if (paired.status !== 0) throw new Error(paired.stderr);
  const fields = paired.stdout.split('\n').find((s) => /^(?:argo1|loom1):/.test(s))?.trim().split(':');
  if (!fields || fields.length !== 5) throw new Error('missing private pairing code');
  const code = { port: Number(fields[2]), fingerprint: fields[3] };
  const pair = await gatewayOpen(code, { op: 'pair', secret: fields[4], name: 'isolated fake Mac' });
  gatewayAuth = { device: pair.response.device, token: pair.response.token }; pair.socket.destroy();
  const { socket: control } = await gatewayOpen(code, { op: 'control' });
  control.write(JSON.stringify({ type: 'hello', version: 'e2e', capabilities: [] }) + '\n');
  let streamFailure;
  const transfer = async (message) => {
    const { socket } = await gatewayOpen(code, { op: 'attach', stream: message.stream });
    if (message.channel !== 'bulk') { socket.end('OK'); return; }
    const chunk = Buffer.alloc(64 * 1024, 0x5a);
    for (let sent = 0; sent < 300 * 1024 * 1024; sent += chunk.length) {
      if (!socket.write(chunk)) await once(socket, 'drain');
      if (sent % (1024 * 1024) === 0) await sleep(2);
    }
    socket.end();
  };
  const done = (async () => {
    try {
      for (;;) {
        const message = await line(control);
        if (message.type === 'open') transfer(message).catch((e) => { streamFailure = e; control.destroy(); });
      }
    } catch (e) { if (!closingGateway) streamFailure ||= e; }
  })();
  return { done, failure: () => streamFailure };
}
let closingGateway = false, gatewayMac;
const memory = [];
let memoryPhase = 'startup', daemonPID;
function sampleMemory() {
  if (!daemonPID) return;
  const status = fs.readFileSync(`/proc/${daemonPID}/status`, 'utf8');
  const fields = Object.fromEntries([...status.matchAll(/^(VmRSS|RssAnon):\s*(\d+) kB/gm)].map((m) => [m[1], Number(m[2]) * 1024]));
  memory.push({ phase: memoryPhase, at: Date.now(), pid: daemonPID, ...fields });
}
let memoryTimer;

let failed;
try {
  const started = run('serve', '--daemon', '--port', String(port));
  ok(started.status === 0, '私有 daemon 启动'); recordOwned();
  daemonPID = Number(fs.readFileSync(path.join(env.XDG_STATE_HOME, 'loom/loomd.pid'), 'utf8').trim().split(/\s+/)[0]);
  ok(Number.isInteger(daemonPID) && daemonPID > 0, '采样 PID 来自私有 loomd.pid');
  sampleMemory(); memoryTimer = setInterval(sampleMemory, 10);
  gatewayMac = await startGatewayMac();
  const token = run('token').stdout.trim();
  const headers = { Authorization: 'Bearer ' + token, Origin: origin };
  const get = async (endpoint) => { const r = await fetch(origin + endpoint, { headers }); if (!r.ok) throw new Error(`${endpoint}: ${r.status}`); return r.json(); };
  host = new RawWebSocket(origin.replace('http:', 'ws:') + '/api/mac/host', { headers });
  let sleepingRun = null, cancelReceived = false;
  const runs = new Map();
  host.onmessage = ({ data }) => {
    const m = JSON.parse(data);
    if (m.type === 'cancel') { if (m.id === sleepingRun) cancelReceived = true; return; }
    if (m.type === 'run-ack') {
      if (!runs.has(m.id)) return;
      if (m.seq === 1) host.send(JSON.stringify({ type: 'run-output', id: m.id, seq: 2, stream: 'stderr', data: Buffer.from('tool-stderr\n').toString('base64') }));
      else { host.send(JSON.stringify({ id: m.id, result: { exitCode: 7, warning: '有子进程仍持有输出，已关闭输出管道' }, effect: 'L0' })); runs.delete(m.id); }
      return;
    }
    if (m.type || !m.id) return;
    if (m.op === 'run') {
      if (m.args.tool === 'wait') { sleepingRun = m.id; return; }
      runs.set(m.id, true);
      host.send(JSON.stringify({ type: 'run-output', id: m.id, seq: 1, stream: 'stdout', data: Buffer.from('literal $(no-shell)\n').toString('base64') }));
    } else host.send(JSON.stringify({ id: m.id, result: {}, effect: 'L0' }));
  };
  await until(() => host.readyState === 1, '假 Mac host 连接');
  const opened = await asyncRun('channel', 'open', '--to-mac', String(await freePort()), '--name', 'wda', '--json').done;
  ok(opened.code === 0, '真实 CLI 开通用通道');
  const bridge = await asyncRun('device', 'bridge', 'enable', 'usbmux', '--json').done;
  ok(bridge.code === 0, '真实 CLI 开设备桥');
  const mux = JSON.parse(bridge.stdout);
  ok(fs.existsSync(mux.socket), '开发机有私有 usbmux socket');
  host.send(JSON.stringify({ type: 'channel-stats', channels: [{ name: 'wda', state: 'ready', conns: 2, bytesIn: 1024, bytesOut: 4096 }] }));
  await until(async () => (await get('/api/channels')).channels.find((c) => c.name === 'wda')?.bytesIn === 1024, 'Mac 统计回传');
  const tool = await asyncRun('mac', 'run', '/usr/bin/xcrun', 'simctl', 'list').done;
  ok(tool.code === 7 && tool.stdout === 'literal $(no-shell)\n' && tool.stderr.includes('tool-stderr') && tool.stderr.includes('有子进程仍持有输出'), 'mac run stdout/stderr、退出码 7 和输出截断提示');
  activeCLI = asyncRun('mac', 'run', 'wait');
  await until(() => sleepingRun, '取消前 fake run 已开始');
  activeCLI.child.kill('SIGINT');
  await activeCLI.done; activeCLI = null;
  await until(() => cancelReceived, 'CLI Ctrl-C 传到 Mac');
  ok(true, '真实 CLI 取消链');

  memoryPhase = 'browser';
  chrome = await launchEngine(ENGINE, [], env); recordOwned();
  page = await chrome.connect();
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `
    window.__channelReads = 0;
    const originalFetch = window.fetch;
    window.fetch = function (input, init) {
      if (String(input).includes('/api/channels')) window.__channelReads++;
      return originalFetch.call(this, input, init);
    };
  ` });
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: `${origin}/?t=${token}` });
  const ev = (script) => page.evaluate(script);
  const escape = async () => {
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  };
  const checkAnchored = async () => {
    const geometry = await ev(`(() => {
      const p = document.querySelector('.ports-pop').getBoundingClientRect();
      const item = document.querySelector('.sb-item.ports').getBoundingClientRect();
      return { bottom: p.bottom, top: p.top, height: p.height, left: p.left, right: p.right, itemTop: item.top,
        viewport: innerHeight, width: innerWidth, overflow: getComputedStyle(document.querySelector('.ports-pop')).overflowY };
    })()`);
    ok(geometry.bottom <= geometry.itemTop && geometry.itemTop - geometry.bottom <= 12, '弹层底边贴着底栏入口，不遮挡终端中部');
    ok(geometry.height <= geometry.viewport / 2 + 1 && geometry.overflow === 'auto', '弹层最高为视口一半，内容内部滚动');
    ok(geometry.top >= 0 && geometry.left >= 0 && geometry.right <= geometry.width, '弹层完整位于视口内');
  };
  await until(() => ev(`document.documentElement?.dataset.ready === '1'`), '页面启动', 30000);
  memoryPhase = 'relay'; sampleMemory();
  const beforeRelay = memory.at(-1).VmRSS;
  const bulk = await asyncRun('channel', 'open', '--from-mac', '127.0.0.1:3000', '--name', 'bulk', '--json').done;
  ok(bulk.code === 0, '开真实 TLS 中继通道');
  const bulkInfo = JSON.parse(bulk.stdout);
  let received = 0;
  const receiver = net.connect(bulkInfo.socket);
  receiver.setTimeout(15000, () => receiver.destroy(new Error('bulk relay timeout')));
  const transfer = (async () => {
    for await (const chunk of receiver) {
      if (chunk[0] !== 0x5a || chunk.at(-1) !== 0x5a) throw new Error('bulk data mismatch');
      received += chunk.length;
    }
  })();
  await until(() => received >= 150 * 1024 * 1024, '300 MiB 中途采样');
  sampleMemory();
  // A second small stream uses the same gateway control session during bulk.
  const small = await asyncRun('channel', 'open', '--from-mac', '127.0.0.1:3001', '--name', 'small', '--json').done;
  ok(small.code === 0, '大流期间小请求可开通道');
  const tiny = net.connect(JSON.parse(small.stdout).socket);
  tiny.setTimeout(2000, () => tiny.destroy(new Error('small relay blocked')));
  let tinyResult = ''; for await (const data of tiny) tinyResult += data;
  ok(tinyResult === 'OK', '300 MiB 中继不阻塞同时小流');
  ok((await asyncRun('channel', 'close', 'small').done).code === 0, '小流通道关闭');
  await transfer;
  ok(received === 300 * 1024 * 1024, '实际接收 300 MiB');
  if (gatewayMac.failure()) throw gatewayMac.failure();
  memoryPhase = 'after-relay'; sampleMemory(); await sleep(500); sampleMemory();
  const peak = Math.max(...memory.map((m) => m.VmRSS));
  const delta = peak - memory[0].VmRSS;
  ok(delta < 64 * 1024 * 1024, `启动、浏览器和 300 MiB 中继 RSS 峰值增量 ${(delta / 1048576).toFixed(1)} MiB < 64 MiB`);
  ok(memory.at(-1).VmRSS - beforeRelay < 64 * 1024 * 1024, '300 MiB 后 daemon RSS 增量 < 64 MiB');
  await until(() => ev(`(() => { const b = document.querySelector('.sb-item.channels'); return !!b && !b.hidden && b.textContent.trim() === '3'; })()`), '状态栏通道入口可见（紧凑计数 3）');
  await ev(`document.querySelector('.sb-item.channels').click()`);
  await until(() => ev(`!!document.querySelector('.ports-pop .channels-group .channel-status')`), '一次点击直接显示 Mac 端口与设备通道');
  ok(await ev(`document.querySelectorAll('#statusbar .ports, #statusbar > .channels').length === 1`), '底部只有一个端口与通道入口');
  await ev(`window.__channelPopover = document.querySelector('.ports-pop')`);
  await until(() => ev(`document.querySelector('.channel-status')?.textContent.includes('300.0 MiB')`), '显示真实中继的 300 MiB 字节统计');
  ok(await ev(`document.querySelector('.ports-pop') === window.__channelPopover && !document.querySelector('.backdrop, .dialog[aria-modal="true"], .modal')`), '通道直接在锚定弹层中展开，没有居中模态框，也不用再点一次');
  await checkAnchored();
  ok(await ev(`document.querySelector('.channel-status').textContent.includes('adb') && document.querySelector('.channel-status').textContent.includes('未开启') && document.querySelector('.channel-status').textContent.includes('usbmux')`), '设备桥未开启/已开启清晰区分');
  ok(await ev(`[...document.querySelectorAll('.channel-details')].every((d) => !d.open)`), '目标、监听等细节默认折叠');
  ok(await ev(`[...document.querySelectorAll('.channel-row[data-channel]')].every((row) => {
    const name = row.querySelector('.channel-title strong').getBoundingClientRect();
    const dot = row.querySelector('.channel-state-dot').getBoundingClientRect();
    const state = row.querySelector('.channel-state').getBoundingClientRect();
    const actions = row.querySelector('.channel-actions').getBoundingClientRect();
    const center = (r) => r.top + r.height / 2;
    return name.left < dot.left && dot.left < state.left && state.right <= actions.left &&
      Math.abs(center(name) - center(dot)) <= 2 && Math.abs(center(state) - center(actions)) <= 2;
  })`), '名称、状态点和状态文字靠左同行，通道开关靠右');
  const detail = `document.querySelector('.channel-status .channel-details')`;
  await ev(`${detail}.open = true`);
  const readCount = await ev(`window.__channelReads`);
  await ev(`document.querySelector('.ports-refresh').click()`);
  await until(() => ev(`window.__channelReads > ${readCount}`), '弹层刷新按钮重新读取通道');
  ok(await ev(`${detail}.open`), '刷新后用户展开的详情保持展开');
  await ev(`${detail}.open = false`);
  await escape();
  await until(() => ev(`!document.querySelector('.channel-status')`), 'Esc 关闭通道弹层');
  ok(await ev(`document.activeElement === document.querySelector('.sb-item.ports')`), 'Esc 后焦点回到底栏入口');
  await ev(`window.loom.command('macChannels')`);
  await until(() => ev(`!!document.querySelector('.ports-pop .channels-group .channel-status')`), '命令面板打开同一个锚定弹层');
  const occupied = net.createServer((socket) => socket.end('original service'));
  await new Promise((resolve) => occupied.listen(0, '127.0.0.1', resolve));
  try {
    const busyPort = occupied.address().port;
    await ev(`(() => { const r=document.querySelector('[data-channel="hdc"]');const i=r.querySelector('input');i.value=${JSON.stringify(String(busyPort))};i.dispatchEvent(new Event('input',{bubbles:true}));r.querySelector('button').click(); })()`);
    await until(() => ev(`document.body.textContent.includes('127.0.0.1:${busyPort} 已被占用')`), '指定占用端口给出明确错误');
    ok(!(await get('/api/channels')).channels.some((c) => c.name === 'hdc') && occupied.listening, '冲突不接管原监听，也不留下半开启设备桥');
    await ev(`(() => { const r=document.querySelector('[data-channel="hdc"]');const i=r.querySelector('input');i.value='';i.dispatchEvent(new Event('input',{bubbles:true}));r.querySelector('button').click(); })()`);
    const automatic = await until(async () => (await get('/api/channels')).channels.find((c) => c.name === 'hdc' && c.state === 'ready'), 'UI 开启设备桥并自动分配端口');
    ok(automatic.tcp >= 1024 && automatic.tcp !== busyPort, '系统实际分配空闲端口');
    await until(() => ev(`document.querySelector('[data-channel="hdc"]')?.textContent.includes('127.0.0.1:${automatic.tcp}')`), '界面显示实际监听端口');
    await ev(`document.querySelector('[data-channel="hdc"] button').click()`);
    await until(async () => !(await get('/api/channels')).channels.some((c) => c.name === 'hdc'), 'UI 关闭设备桥');
    await until(() => ev(`!!document.querySelector('[data-channel="hdc"] input')`), '关闭后恢复开启入口');
    const chosenPort = await freePort();
    await ev(`(() => { const r=document.querySelector('[data-channel="hdc"]');const i=r.querySelector('input');i.value=${JSON.stringify(String(chosenPort))};i.dispatchEvent(new Event('input',{bubbles:true}));r.querySelector('button').click(); })()`);
    await until(async () => (await get('/api/channels')).channels.some((c) => c.name === 'hdc' && c.tcp === chosenPort), 'UI 支持指定空闲端口');
    ok(true, '设备桥可在界面开启、指定端口、关闭后重开');
  } finally {
    await new Promise((resolve) => occupied.close(resolve));
  }
  await ev(`document.querySelectorAll('.toast-close').forEach((button) => button.click())`);
  for (const width of [1280, 900]) {
    await page.send('Emulation.setDeviceMetricsOverride', { width, height: 800, deviceScaleFactor: 1, mobile: false });
    ok(await ev(`(() => { const r=document.querySelector('.channel-status').getBoundingClientRect();return r.left>=0&&r.right<=innerWidth&&document.querySelector('.channel-status').scrollWidth<=r.width+1;})()`), `${width}px 无横向溢出`);
    await checkAnchored();
    const shot = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(path.join(evidence, `channels-${width}.png`), Buffer.from(shot.data, 'base64'));
  }
  host.close();
  await until(() => ev(`document.querySelector('.channel-status')?.textContent.includes('Mac 已断开')`), '断线状态刷新');
  await until(async () => (await get('/api/channels')).channels.every((c) => c.conns === 0), '断开后所有通道连接数归零');
  ok(await ev(`!document.querySelector('.channel-status').textContent.includes('2 个连接')`), '断开 UI 不显示过期连接数');
  // The merged status-bar entry carries a channel's own fault state: label,
  // channel-fault style and title, not just the channel count.
  await until(() => ev(`(() => { const b = document.querySelector('.sb-item.ports'); return !!b && !b.hidden && b.classList.contains('channel-fault') && !!b.querySelector('.sb-count.fault'); })()`), '合并入口以红色故障段显示通道故障');
  ok(await ev(`document.querySelector('.sb-item.ports').title.includes('通道故障：')`), '合并入口 title 给出故障通道');
  const entry = await ev(`(() => { const r = document.querySelector('.sb-item.ports').getBoundingClientRect(); return { x: Math.max(0, r.left - 8), y: Math.max(0, r.top - 8), width: r.width + 16, height: r.height + 16 }; })()`);
  const entryShot = await page.send('Page.captureScreenshot', { format: 'png', clip: { ...entry, scale: 2 } });
  fs.writeFileSync(path.join(evidence, 'statusbar-channel-fault.png'), Buffer.from(entryShot.data, 'base64'));
  const shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(evidence, 'channels-disconnected.png'), Buffer.from(shot.data, 'base64'));
  await escape();
  await until(() => ev(`!document.querySelector('.channel-status')`), '先关闭状态弹层');
  ok(await ev(`document.activeElement === document.querySelector('.sb-item.ports')`), '断线弹层关闭后焦点同样回到入口');
  await ev(`window.loom.command('macChannels')`);
  await until(() => ev(`!!document.querySelector('.channel-status')`), '命令面板同一入口');
  ok(await ev(`document.querySelector('.channel-status').textContent.includes('配对 TLS 网关') && document.querySelector('.channel-status').textContent.includes('argo API')`), '网关和 API 的实际监听地址出现在列表');
  const closeTarget = await ev(`[...document.querySelectorAll('.channel-status [data-channel]')].find(r=>r.querySelector('button')?.textContent==='关闭通道')?.dataset.channel`);
  ok(!!closeTarget, '已开启通道有关闭按钮');
  await ev(`document.querySelector('.channel-status [data-channel="${closeTarget}"] button').click()`);
  await until(async () => !(await get('/api/channels')).channels.some((c) => c.name === closeTarget), '点击关闭删除通道');
  ok(errors.length === 0, `页面无异常：${errors.join(';')}`);

  // Reconnect an authenticated fake Mac and exercise the actual master-off
  // event, rather than editing daemon state or deleting a socket manually.
  host = new RawWebSocket(origin.replace('http:', 'ws:') + '/api/mac/host', { headers });
  await until(() => host.readyState === 1, 'fake Mac 重连');
  host.send(JSON.stringify({ type: 'status', state: { enabled: false } }));
  await until(async () => (await get('/api/channels')).channels.length === 0, '总开关清空通道');
  // Revoke drops the channels from the list first, then closes each
  // listener (and its socket) after its connections end.
  await until(() => !fs.existsSync(mux.socket), '总开关删除开发机 socket');
  ok(true, '总开关删除开发机 socket');
  console.log(`真实 Argo + ${ENGINE} + fake Mac E2E 通过`);
} catch (e) { failed = e; console.error(e.stack); }
finally {
  clearInterval(memoryTimer);
  fs.writeFileSync(path.join(evidence, 'e2e-memory.json'), JSON.stringify({ pid: daemonPID, samples: memory }, null, 2));
  closingGateway = true; for (const socket of gatewaySockets) socket.destroy();
  if (gatewayMac) await gatewayMac.done;
  activeCLI?.child.kill('SIGTERM'); if (activeCLI) await activeCLI.done;
  host?.close(); page?.close?.(); if (chrome) await chrome.close();
  recordOwned(); run('stop');
  for (const [pid, start] of owned) {
    try {
      const stat = fs.readFileSync(`/proc/${pid}/stat`, 'utf8');
      if (stat.slice(stat.lastIndexOf(')') + 2).split(' ')[19] === start && fs.readFileSync(`/proc/${pid}/environ`, 'utf8').split('\0').includes(`XDG_STATE_HOME=${env.XDG_STATE_HOME}`)) process.kill(pid, 'SIGTERM');
    } catch { /* confirmed gone */ }
  }
  await sleep(300);
  const remaining = [...owned.keys()].filter((pid) => { try { return fs.readFileSync(`/proc/${pid}/environ`, 'utf8').split('\0').includes(`XDG_STATE_HOME=${env.XDG_STATE_HOME}`); } catch { return false; } });
  fs.writeFileSync(path.join(evidence, 'e2e-processes.json'), JSON.stringify({ base, owned: [...owned.keys()], remaining }, null, 2));
  if (remaining.length) { failed ||= new Error(`owned processes remain: ${remaining}`); }
  fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
