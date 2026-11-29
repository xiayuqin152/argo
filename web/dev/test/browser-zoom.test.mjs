import test from 'node:test';
import assert from 'node:assert/strict';
import * as M from '../../js/browser-model.js';

test('zoomState: a shell event is kept with its level and mode, anything else is not a zoom', () => {
  assert.deepEqual(M.zoomState({ level: 0.67, mode: 'adaptive' }), { level: 0.67, mode: 'adaptive' });
  assert.deepEqual(M.zoomState({ level: 1, mode: 'manual' }), { level: 1, mode: 'manual' });
  assert.deepEqual(M.zoomState({ level: '1.25', mode: 'manual' }), { level: 1.25, mode: 'manual' });
  assert.deepEqual(M.zoomState({ level: 0.8, mode: 'bogus' }), { level: 0.8, mode: 'adaptive' });
  for (const bad of [null, undefined, {}, { level: 0 }, { level: -1 }, { level: 'x' }, { level: NaN }, { level: Infinity }, { level: null }]) assert.equal(M.zoomState(bad), null, JSON.stringify(bad));
});

test('zoomPill: none at the plain 100% of adaptive mode, otherwise the rounded percentage and who chose it', () => {
  assert.equal(M.zoomPill(null), null);
  assert.equal(M.zoomPill({ level: 1, mode: 'adaptive' }), null);
  assert.equal(M.zoomPill({ level: 1.0004, mode: 'adaptive' }), null);
  assert.deepEqual(M.zoomPill({ level: 0.67, mode: 'adaptive' }), { text: '67%', manual: false, title: '网页缩放 67%（自动适应窗格宽度）' });
  assert.deepEqual(M.zoomPill({ level: 1.1, mode: 'manual' }), { text: '110%', manual: true, title: '网页缩放 110%（手动，这个网站记住了）' });
  // A level the user chose stays visible at 100%: it is how they find their way back to adaptive.
  assert.deepEqual(M.zoomPill({ level: 1, mode: 'manual' }), { text: '100%', manual: true, title: '网页缩放 100%（手动，这个网站记住了）' });
  assert.equal(M.zoomPill({ level: 0.8, mode: 'adaptive' }).text, '80%');
  assert.equal(M.zoomPill({ level: 0.9, mode: 'adaptive' }).text, '90%');
});

test('zoomMenu: adaptive and 100% are the radio pair, in and out are plain steps', () => {
  const items = M.zoomMenu({ level: 0.67, mode: 'adaptive' }, { adaptive: '⌘0', in: '⌘=', out: '⌘-' });
  assert.deepEqual(items.filter((i) => i !== '-').map((i) => i.header || i.action), ['网页缩放 67%', 'adaptive', 'actual', 'in', 'out']);
  const [, adaptive, actual, , zoomIn, zoomOut] = items;
  assert.equal(adaptive.checked, true); assert.equal(actual.checked, false);
  assert.equal(zoomIn.checked, undefined); assert.equal(zoomOut.checked, undefined);
  assert.deepEqual([adaptive.key, zoomIn.key, zoomOut.key], ['⌘0', '⌘=', '⌘-']);
  // Chosen by hand: 100% is the one marked, whether or not the page is at 100% now.
  const manual = M.zoomMenu({ level: 1, mode: 'manual' });
  assert.equal(manual[1].checked, false); assert.equal(manual[2].checked, true);
  const stepped = M.zoomMenu({ level: 1.25, mode: 'manual' });
  assert.equal(stepped[1].checked, false); assert.equal(stepped[2].checked, false);
  assert.equal(stepped[0].header, '网页缩放 125%');
  // No state yet: adaptive at 100%.
  assert.equal(M.zoomMenu(null)[0].header, '网页缩放 100%'); assert.equal(M.zoomMenu(null)[1].checked, true);
});

test('AUTO_SPLIT_SHARE: the browser gets 60% beside an Agent terminal', () => {
  assert.equal(M.AUTO_SPLIT_SHARE, 0.6);
});
