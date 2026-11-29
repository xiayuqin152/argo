import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { channelRows, channelState, channelBytes, channelRefused, channelSummary } from '../../js/channel-model.js';

test('offline channels and unopened bridges retain distinct visible states', () => {
  const rows = channelRows({ channels: [{ name: 'adb', state: 'disconnected', bytesIn: 314572800, bytesOut: 7, lastError: 'Mac 已断开' }], bridges: [{ name: 'adb' }, { name: 'hdc', target: '127.0.0.1:8710' }, { name: 'usbmux', target: '/var/run/usbmuxd' }] });
  assert.equal(rows.length, 3);
  assert.equal(channelState(rows[0]), 'Mac 已断开');
  assert.equal(channelBytes(rows[0].bytesIn), '300.0 MiB');
  assert.equal(rows[0].lastError, 'Mac 已断开');
  assert.equal(channelState(rows[1]), '未开启');
});
test('refused connections stay visible and malformed records show nothing (BG90-02)', () => {
  const reason = '拒绝了一个连接：对端不是本用户的进程';
  assert.equal(channelRefused({ refused: { count: 2, reason, peer: '127.0.0.1:50122', last: '2026-11-06T01:02:03Z' } }),
    `已拒绝 2 个连接（最近来自 127.0.0.1:50122），最近一次：${reason}`);
  assert.equal(channelRefused({ refused: { count: 1, reason } }), `已拒绝 1 个连接，最近一次：${reason}`);
  for (const refused of [undefined, { count: 0, reason }, { count: '2', reason }, { count: 2 }]) assert.equal(channelRefused({ refused }), '');
});
test('malformed status is an error rather than an empty or ready list', () => {
  assert.throws(() => channelRows({}), /格式/);
  assert.throws(() => channelRows({ channels: [{ name: 'adb', state: 'ready' }], bridges: [] }), /字段/);
  assert.equal(channelState({ state: 'new-unknown-state' }), '状态未知');
  assert.equal(channelBytes(-1), '未知');
});

test('Mac port entry survives zero channels, binds a restored workspace, and ignores another host push', async () => {
  let active = 'mac';
  const reads = [], posts = [], icons = [], native = {};
  const item = { classList: { toggle() {} } };
  const source = fs.readFileSync(new URL('../../js/channels.js', import.meta.url), 'utf8')
    .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sandbox = {
    h: () => item, icon: (name) => icons.push(name), channelRows, channelState, channelBytes, channelRefused, channelSummary,
    activeHostID: () => active, inNativeShell: () => true, shellHas: () => true, SHELL_CAP: { localPorts: 'local.ports' },
    post: (m) => posts.push(m), window: { addEventListener: (name, fn) => { native[name] = fn; } },
    apiFor: (host) => ({ channels: async () => { reads.push(host); return { channels: [], bridges: [], listeners: [] }; } }),
    bus: { on() {}, emit() {} }, onLinkRecovery() {}, register() {}, deferRender: () => false,
    document: { visibilityState: 'visible', addEventListener() {} }, setTimeout: () => 1, clearTimeout() {},
  };
  vm.runInNewContext(source + '\nthis.start = channelsItem;', sandbox);
  active = 'dev'; // boot restored the last workspace without a host event
  sandbox.start();
  await new Promise((r) => setImmediate(r));
  assert.deepEqual(reads, ['dev']);
  assert.equal(item.hidden, false);
  assert.equal(item.textContent, 'Mac 端口');
  assert.deepEqual(icons, ['arrowsRightLeft']);
  assert.equal(posts.at(-1).hostID, 'dev');
  native['loom:native']({ detail: { type: 'localPorts', hostID: 'dev', ports: [{ port: 7788, service: '页面隧道' }, { port: 17777, service: 'SOCKS 出网' }] } });
  assert.match(item.title, /Mac 本地监听 2 个/);
  assert.equal(item.hidden, false);
  active = 'other';
  sandbox.start(); // a status-bar render must also notice a changed host
  await new Promise((r) => setImmediate(r));
  assert.deepEqual(reads, ['dev', 'other']);
  native['loom:native']({ detail: { type: 'localPorts', hostID: 'dev', ports: [{ port: 7788 }] } });
  assert.match(item.title, /Mac 本地监听 0 个/);
});

test('argo loss retains known channels; a channel failure has its own class', async () => {
  let reply = { channels: [{ name: 'adb', state: 'ready', bytesIn: 0, bytesOut: 0 }], bridges: [] };
  let failure;
  const listeners = {};
  const item = { classList: { toggle(c, on) { this[c] = on; } } };
  const source = fs.readFileSync(new URL('../../js/channels.js', import.meta.url), 'utf8')
    .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sandbox = {
    h: () => item, icon() {}, channelRows, channelState, channelBytes, channelRefused, channelSummary, activeHostID: () => 'self',
    window: { addEventListener() {} }, inNativeShell: () => false,
    apiFor: () => ({ channels: async () => { if (failure) throw failure; return reply; } }),
    bus: { on: (name, fn) => { listeners[name] = fn; }, emit() {} },
    // A channel read is tied to a real link recovery, never to every socket
    // (re)connect a workspace switch starts.
    onLinkRecovery: (fn) => { listeners.recovery = fn; },
    register() {}, deferRender: () => false, document: { visibilityState: 'visible', addEventListener() {} },
    setTimeout: () => 1, clearTimeout() {},
  };
  vm.runInNewContext(source + '\nthis.start = channelsItem; this.refresh = refresh;', sandbox);
  sandbox.start();
  await new Promise((r) => setImmediate(r));
  assert.equal(item.textContent, '通道 1');
  assert.equal(typeof listeners.recovery, 'function');
  assert.equal(listeners.conn, undefined);
  failure = { status: 0, message: '无法连接 Argo' };
  await sandbox.refresh();
  assert.equal(item.textContent, '通道 1');
  assert.equal(item.hidden, false);
  assert.equal(item.classList['channel-fault'], false);
  assert.notEqual(item.classList.stopped, true);
  failure = null;
  reply.channels[0].state = 'disconnected';
  await sandbox.refresh();
  assert.equal(item.classList['channel-fault'], true);
  assert.notEqual(item.classList.stopped, true);
  reply = { channels: [], bridges: [] };
  await sandbox.refresh();
  failure = { status: 0, message: '无法连接 Argo' };
  await sandbox.refresh();
  assert.equal(item.hidden, true);
  failure = { status: 500, message: '读取通道失败' };
  await sandbox.refresh();
  assert.equal(item.textContent, '通道异常');
  assert.equal(item.title, '读取通道失败');
});

test('a stalled old host cannot block the new hosts channel panel or replace its ports', async () => {
  let active = 'slow';
  const reads = [], pending = {}, item = { classList: { toggle() {} } };
  const source = fs.readFileSync(new URL('../../js/channels.js', import.meta.url), 'utf8')
    .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sandbox = {
    h: () => item, icon() {}, channelRows, channelState, channelBytes, channelRefused, channelSummary, activeHostID: () => active,
    window: { addEventListener() {} }, inNativeShell: () => false,
    apiFor: (host) => ({ channels: () => { reads.push(host); return new Promise((resolve) => { pending[host] = resolve; }); } }),
    bus: { on() {}, emit() {} }, onLinkRecovery() {}, register() {}, deferRender: () => false,
    document: { visibilityState: 'visible', addEventListener() {} }, setTimeout: () => 1, clearTimeout() {},
  };
  vm.runInNewContext(source + '\nthis.start=channelsItem;', sandbox);
  sandbox.start();
  active = 'fast'; sandbox.start();
  assert.deepEqual(reads, ['slow', 'fast'], 'the selected host must not wait for the old request timeout');
  pending.fast({ channels: [{ name: 'hdc', state: 'ready', tcp: 34567, bytesIn: 0, bytesOut: 0 }], bridges: [] });
  await new Promise((r) => setImmediate(r));
  assert.equal(item.textContent, '通道 1');
  pending.slow({ channels: [], bridges: [] });
  await new Promise((r) => setImmediate(r));
  assert.equal(item.textContent, '通道 1', 'the late old response cannot erase the current host');
});
