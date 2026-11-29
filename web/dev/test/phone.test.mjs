import test from 'node:test';
import assert from 'node:assert/strict';
import { isPhoneChannel, phoneChannelText } from '../../js/phone-model.js';

test('phone channel status retains settings behavior', () => {
  assert.equal(phoneChannelText([]).open, false);
  assert.equal(phoneChannelText([{ name: 'wda', kind: 'from-mac', target: '127.0.0.1:8100' }]).open, false, 'an ordinary channel is not a phone channel');
  // BG72-03: the same set the Mac menu closes (needsPhone / deviceSpec).
  const open = phoneChannelText([{ name: 'adb', kind: 'adb', conns: 2 }, { name: 'hdc', kind: 'hdc', conns: 1 }, { name: 'usbmux', kind: 'usbmux' },
    { name: 'phone-8080', kind: 'phone' }, { name: 'adb-tcp', kind: 'from-mac', target: '127.0.0.1:5037' }]);
  assert.equal(open.open, true);
  assert.match(open.text, /^已开启：adb、hdc、usbmux、phone-8080、adb-tcp，3 个连接；关掉上面的开关不会关闭它们/);
});

test('phone channel fixture shares open, failure and disable state with /api/channels', async () => {
  const { phoneHttp } = await import('../mock-phone.mjs');
  const { installExtra } = await import('../mock-extra.mjs');
  let response;
  const helpers = {
    readBody: async (req) => req.body,
    sendJSON: (_res, code, body) => { response = { code, body }; },
    fail: (code, message) => { throw new Error(`${code}: ${message}`); },
  };
  const extra = installExtra({ ...helpers, HOME: '/mock-home', CONFIG: '/mock-config', STATE: '/mock-state' });
  const phone = async (pathname, body) => {
    assert.equal(await phoneHttp({ method: 'POST', body }, {}, new URL(pathname, 'http://fixture'), helpers), true);
  };
  const channels = async () => {
    assert.equal(await extra.api({ method: 'GET' }, {}, new URL('http://fixture/api/channels')), true);
    return response;
  };
  await phone('/__mock/phone/state', { adbOpen: true, channelsError: '' });
  assert.deepEqual(await channels(), { code: 200, body: { channels: [{ name: 'adb', kind: 'adb', state: 'ready', conns: 1, bytesIn: 0, bytesOut: 0 }], bridges: [] } });
  await phone('/__mock/phone/state', { channelsError: 'channel fixture unavailable' });
  assert.deepEqual(await channels(), { code: 500, body: { error: 'channel fixture unavailable' } });
  await phone('/__mock/phone/state', { channelsError: '' });
  await phone('/api/phone/disable', {});
  assert.deepEqual(await channels(), { code: 200, body: { channels: [], bridges: [] } });
});
