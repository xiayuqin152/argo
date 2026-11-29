import test from 'node:test';
import assert from 'node:assert/strict';
import { simulatorTarget, simulatorPoint, deviceLabel } from '../../js/simulator-model.js';

test('Simulator input requires the visible workspace, host, lease and frame device', () => {
  const target = { hostID: 'mac-a', ws: 'ws-a', session: { id: 'lease', device: { udid: 'device' } }, frame: { session: 'lease', udid: 'device' }, activeHost: 'mac-a', activeWS: 'ws-a', visible: true };
  assert.equal(simulatorTarget(target), true);
  for (const changed of [{ activeHost: 'mac-b' }, { activeWS: 'ws-b' }, { visible: false }, { session: null }, { frame: null }, { frame: { session: 'old', udid: 'device' } }, { frame: { session: 'lease', udid: 'other' } }]) {
    assert.equal(simulatorTarget({ ...target, ...changed }), false, JSON.stringify(changed));
  }
});
test('Simulator pointer normalization rejects the letterbox and outside points', () => {
  const rect = { left: 100, top: 50, width: 200, height: 400 };
  assert.deepEqual(simulatorPoint({ clientX: 150, clientY: 250 }, rect), { x: .25, y: .5 });
  assert.equal(simulatorPoint({ clientX: 99, clientY: 100 }, rect), null);
  assert.equal(simulatorPoint({ clientX: 150, clientY: 451 }, rect), null);
  assert.equal(simulatorPoint({ clientX: NaN, clientY: 100 }, rect), null);
  assert.equal(simulatorPoint({ clientX: 100, clientY: 100 }, { ...rect, width: 0 }), null);
});
test('device choices show iOS version, booted and unavailable states', () => {
  assert.equal(deviceLabel({ name: 'iPhone', version: '18.5', state: 'Booted', available: true }), 'iPhone · iOS 18.5 · 已启动');
  assert.match(deviceLabel({ name: 'iPad', version: '19.0', available: false }), /不可用/);
});
