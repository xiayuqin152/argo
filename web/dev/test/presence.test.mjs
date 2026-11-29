import test from 'node:test';
import assert from 'node:assert/strict';
import { shouldReportPresent, nextPresentAt, PRESENT_EVERY, PRESENT_ACTIVE_FOR } from '../../js/presence-model.js';

const now = 1_700_000_000_000;

test('presence needs a visible focused page with recent input', () => {
  assert.equal(shouldReportPresent({ visible: true, focused: true, lastActivity: now - 1000, lastSent: 0, now }), true);
  assert.equal(shouldReportPresent({ visible: false, focused: true, lastActivity: now - 1000, lastSent: 0, now }), false);
  assert.equal(shouldReportPresent({ visible: true, focused: false, lastActivity: now - 1000, lastSent: 0, now }), false);
  assert.equal(shouldReportPresent({ visible: true, focused: true, lastActivity: now - PRESENT_ACTIVE_FOR - 1, lastSent: 0, now }), false);
  assert.equal(shouldReportPresent({ visible: true, focused: true, lastActivity: 0, lastSent: 0, now }), false);
});

test('presence reports at most once every 30 seconds', () => {
  assert.equal(shouldReportPresent({ visible: true, focused: true, lastActivity: now - 1000, lastSent: now - PRESENT_EVERY + 1, now }), false);
  assert.equal(shouldReportPresent({ visible: true, focused: true, lastActivity: now - 1000, lastSent: now - PRESENT_EVERY, now }), true);
});

test('nextPresentAt respects both the activity window and the throttle', () => {
  assert.equal(nextPresentAt({ visible: true, focused: true, lastActivity: now, lastSent: 0 }), now);
  assert.equal(nextPresentAt({ visible: true, focused: true, lastActivity: now, lastSent: now - 10_000 }), now + 20_000);
  assert.equal(nextPresentAt({ visible: true, focused: true, lastActivity: now, lastSent: now }), now + PRESENT_EVERY);
  assert.equal(nextPresentAt({ visible: false, focused: true, lastActivity: now, lastSent: 0 }), null);
  assert.equal(nextPresentAt({ visible: true, focused: true, lastActivity: 0, lastSent: 0 }), null);
});
