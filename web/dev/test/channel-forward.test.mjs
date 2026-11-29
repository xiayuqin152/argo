import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { forwardDraftFor, forwardParams } from '../../js/channel-forward-model.js';
import * as models from '../../js/channel-model.js';

test('forward form roundtrips independent listener, remote host, direction and label', () => {
  const c = { name: 'dash', kind: 'to-mac', target: 'internal.dev:3000', port: 3000, localPort: 9876, label: '仪表盘' };
  assert.deepEqual(forwardParams(forwardDraftFor(c)), { name: 'dash', toMac: 3000, host: 'internal.dev', localPort: 9876, label: '仪表盘' });
  assert.deepEqual(forwardParams(forwardDraftFor({ name: 'mac-web', kind: 'from-mac', target: '[::1]:8080', tcp: 9000 })),
    { name: 'mac-web', fromMac: '[::1]:8080', localPort: 9000, label: '' });
  assert.equal(forwardParams({ ...forwardDraftFor(), port: '3000' }).localPort, 0);
  assert.equal(forwardDraftFor({ kind: 'to-mac', port: 3000 }).localPort, '3000');
});

test('form rejects invalid ports, names and nonloopback Mac targets before mutation', () => {
  const valid = { ...forwardDraftFor(), port: '3000' };
  for (const change of [{ port: '0' }, { port: '65536' }, { port: '3e3' }, { localPort: '80' }, { localPort: '-1' }, { host: 'http://host' }, { name: '../x' }, { kind: 'from-mac', host: '192.0.2.1' }]) {
    assert.throws(() => forwardParams({ ...valid, ...change }), JSON.stringify(change));
  }
});

test('form submits to its bound host, retains errors, and clears on a host switch', async () => {
  let host = 'dev-a', reject = false;
  const calls = [];
  const source = fs.readFileSync(new URL('../../js/channels.js', import.meta.url), 'utf8').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sandbox = { ...models, forwardDraftFor, forwardParams, activeHostID: () => host,
    apiFor: (target) => ({ channels: async () => ({ channels: [], bridges: [] }),
      openChannel: async (params) => { calls.push({ target, params }); if (reject) throw Error('端口已被占用'); },
      updateChannel: async (name, params) => calls.push({ target, name, params }) }),
    h() {}, icon() {}, morph() {}, inNativeShell: () => false, bus: { emit() {}, on() {} }, onLinkRecovery() {}, register() {}, deferRender: () => false,
    window: { addEventListener() {} }, document: { addEventListener() {}, visibilityState: 'visible' }, queueMicrotask, setTimeout: () => 1, clearTimeout() {},
  };
  vm.runInNewContext(source + `\nthis.draft=()=>forwardDraft; this.newForward=newForward; this.save=saveForward; this.refresh=refresh; this.edit=beginForward;`, sandbox);
  sandbox.newForward(3000);
  assert.equal(sandbox.draft().localPort, '', 'detected port chooses an automatic independent listener');
  reject = true;
  await sandbox.save({ preventDefault() {} });
  assert.equal(sandbox.draft().error, '端口已被占用');
  assert.equal(sandbox.draft().busy, false);
  assert.equal(calls[0].target, 'dev-a');
  host = 'dev-b';
  await sandbox.refresh();
  assert.equal(sandbox.draft(), null);
  reject = false;
  sandbox.edit({ name: 'dash', kind: 'from-mac', target: 'localhost:3000', tcp: 9000 }, true);
  await sandbox.save({ preventDefault() {} });
  assert.equal(calls.at(-1).target, 'dev-b');
  assert.equal(calls.at(-1).name, 'dash');
  assert.equal(calls.at(-1).params.localPort, 9000);
  assert.equal(sandbox.draft(), null);
});

test('channel panel prepares a form before the bottom popover finishes mounting', async () => {
  let scheduled = 0;
  const source = fs.readFileSync(new URL('../../js/channels.js', import.meta.url), 'utf8').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sandbox = { ...models, forwardDraftFor, forwardParams, activeHostID: () => 'dev',
    h: (tag, ...children) => ({ tag, children, isConnected: false, querySelectorAll: () => [] }),
    morph: (node, children) => { node.children = children; }, icon() {}, inNativeShell: () => false,
    apiFor: () => ({ channels: async () => ({ channels: [], bridges: [] }) }),
    bus: { emit() {}, on() {} }, onLinkRecovery() {}, register() {}, deferRender: () => false, window: { addEventListener() {} },
    document: { addEventListener() {}, visibilityState: 'visible' }, queueMicrotask, setTimeout: () => ++scheduled, clearTimeout() {},
  };
  vm.runInNewContext(source + '\nthis.panel=channelPanel; this.newForward=newForward;', sandbox);
  const view = sandbox.panel();
  sandbox.newForward(3000);
  assert(view.children.some((child) => child.tag === 'form.channel-forward'));
  await new Promise((resolve) => setImmediate(resolve));
  assert(view.children.some((child) => child.tag === 'form.channel-forward'), 'a refresh before mount must retain the pending view');
  assert.equal(scheduled, 0, 'a pending unmounted view does not start background polling');
});

test('legacy socket-only and privileged to-mac edits preserve original admission and consent', () => {
  for (const original of [
    { name: 'socket-only', kind: 'from-mac', target: 'localhost:3000' },
    { name: 'legacy-80', kind: 'to-mac', port: 80 },
    { name: 'legacy-3000', kind: 'to-mac', port: 3000 },
  ]) {
    const draft = forwardDraftFor(original);
    draft.label = 'renamed';
    const params = forwardParams(draft);
    assert(!Object.hasOwn(params, 'localPort'), JSON.stringify(params));
    if (original.kind === 'to-mac') assert(!Object.hasOwn(params, 'host'), 'default target must retain the old Spec');
  }
  const draft = forwardDraftFor({ name: 'socket-only', kind: 'from-mac', target: 'localhost:3000' });
  assert.equal(draft.tcpEnabled, false);
  draft.tcpEnabled = true;
  assert.equal(forwardParams(draft).localPort, 0, 'TCP requires an explicit enabling choice');
  const old = forwardDraftFor({ name: 'legacy-80', kind: 'to-mac', port: 80 });
  old.localPort = '81';
  assert.throws(() => forwardParams(old), /1024/);
});

test('label size and controls match daemon validation', () => {
  const draft = { ...forwardDraftFor(), port: '3000' };
  assert.throws(() => forwardParams({ ...draft, label: 'a\nb' }), /控制字符/);
  assert.throws(() => forwardParams({ ...draft, label: '字'.repeat(54) }), /160/);
  assert.equal(forwardParams({ ...draft, label: '字'.repeat(53) }).label.length, 53);
});

test('duplicate labels retain a visible unique forwarding name', () => {
  const source = fs.readFileSync(new URL('../../js/channels.js', import.meta.url), 'utf8').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sandbox = { ...models, forwardDraftFor, forwardParams, activeHostID: () => 'dev',
    h: (tag, ...args) => ({ tag, args }), inNativeShell: () => false, bus: { on() {} }, onLinkRecovery() {}, register() {},
    window: { addEventListener() {} }, document: { addEventListener() {} },
  };
  vm.runInNewContext(source + `\nrows=['first','second'].map(name=>({name,label:'same',kind:'from-mac',target:'localhost:3000',state:'ready',bytesIn:0,bytesOut:0})); this.result=content();`, sandbox);
  const names = [];
  const visit = (value) => {
    if (Array.isArray(value)) value.forEach(visit);
    else if (value?.tag) { if (value.tag === 'code.channel-name') names.push(value.args[0]); value.args.forEach(visit); }
  };
  visit(sandbox.result);
  assert.deepEqual(names, ['first', 'second']);
});
