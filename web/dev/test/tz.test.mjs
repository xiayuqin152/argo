import { test } from 'node:test';
import assert from 'node:assert/strict';
import { dateIn, addDays, digestRange } from '../../js/tz.js';

// 2026-11-05 18:30Z: already 11-06 in Shanghai, still 11-05 in UTC.
const now = new Date('2026-11-05T18:30:00Z');

test('dateIn reads the calendar date in the given zone, not the runtime zone', () => {
  assert.equal(dateIn('Asia/Shanghai', now), '2026-11-06');
  assert.equal(dateIn('UTC', now), '2026-11-05');
  assert.equal(dateIn('America/Los_Angeles', now), '2026-11-05');
});

test('addDays crosses month and year ends', () => {
  assert.equal(addDays('2026-11-01', -1), '2026-10-31');
  assert.equal(addDays('2026-12-31', 1), '2027-01-01');
});

test('US-07: review ranges are date-only days of the user zone', () => {
  assert.deepEqual(digestRange('today', 'Asia/Shanghai', now), { from: '2026-11-06' });
  assert.deepEqual(digestRange('yesterday', 'Asia/Shanghai', now), { from: '2026-11-05', to: '2026-11-05' });
  assert.deepEqual(digestRange('week', 'Asia/Shanghai', now), { from: '2026-10-31' });
  // The same instant on a UTC-pinned loomd is still 11-05.
  assert.deepEqual(digestRange('today', 'UTC', now), { from: '2026-11-05' });
});

