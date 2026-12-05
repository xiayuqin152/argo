import { test } from 'node:test';
import assert from 'node:assert/strict';
import { findZonedTimes, zoneOffset, zonedHint } from '../../js/zoned-time.js';

const now = Date.parse('2026-11-03T14:45:00Z');
const found = (text) => findZonedTimes(text, now).map((t) => [t.text, new Date(t.ms).toISOString(), t.offset]);

test('FT91-01 finds only ISO times with an explicit zone', () => {
  for (const [text, want] of [
    ['earliest available at 2026-12-01T00:02:00Z.', [['2026-12-01T00:02:00Z', '2026-12-01T00:02:00.000Z', 0]]],
    ['于2026-11-03T17:45:00Z重置', [['2026-11-03T17:45:00Z', '2026-11-03T17:45:00.000Z', 0]]], // CJK runs into it
    ['2026-11-05T09:20:11.532Z 2026-11-03T17:45:00+08:00', [['2026-11-05T09:20:11.532Z', '2026-11-05T09:20:11.000Z', 0], ['2026-11-03T17:45:00+08:00', '2026-11-03T09:45:00.000Z', 480]]],
    ['2026-11-03T17:45:00-0530', [['2026-11-03T17:45:00-0530', '2026-11-03T23:15:00.000Z', -330]]],
    ['2026-11-03 17:45:00 UTC / 2026-11-03 17:45 GMT', [['2026-11-03 17:45:00 UTC', '2026-11-03T17:45:00.000Z', 0], ['2026-11-03 17:45 GMT', '2026-11-03T17:45:00.000Z', 0]]],
    ['11-03T17:45:00Z 重置', [['11-03T17:45:00Z', '2026-11-03T17:45:00.000Z', 0]]], // no year: the nearest one
    ['01-02T00:00:00Z', [['01-02T00:00:00Z', '2027-01-02T00:00:00.000Z', 0]]],
    // never guessed: no zone, Unix seconds, ranges, impossible dates, glued to words
    ['2026-11-03T17:45:00', []], ['1730000000', []], ['2026-11-05 10:00-11:00', []], ['11-03 17:45:00 UTC', []],
    ['2026-02-30T00:00:00Z', []], ['2026-11-03T25:00:00Z', []], ['2026-11-03T17:45:00+15:00', []],
    ['x2026-11-03T17:45:00Z', []], ['2026-11-03T17:45:00Zy', []], ['v1-11-03T17:45:00Z', []],
  ]) assert.deepEqual(found(text), want, text);
});

test('FT91-01 hint: user zone, weekday, relative time; nothing in the same offset', () => {
  const hint = (text, zone, at = now) => zonedHint(findZonedTimes(text, at)[0], zone, at);
  assert.equal(hint('2026-11-03T17:45:00Z', 'Asia/Shanghai'), '= 11-04 01:45 周三（Asia/Shanghai，用户时区）· 3 小时后');
  assert.equal(hint('2026-11-01T14:45:00Z', 'Asia/Shanghai'), '= 11-01 22:45 周日（Asia/Shanghai，用户时区）· 2 天前');
  assert.equal(hint('2026-11-03T14:44:30Z', 'Asia/Shanghai'), '= 11-03 22:44 周二（Asia/Shanghai，用户时区）· 现在');
  assert.equal(hint('2026-11-03T15:30:00Z', 'Asia/Shanghai'), '= 11-03 23:30 周二（Asia/Shanghai，用户时区）· 45 分钟后');
  assert.equal(hint('2025-11-03T17:45:00Z', 'America/Los_Angeles'), '= 2025-11-03 09:45 周一（America/Los_Angeles，用户时区）· 364 天前');
  for (const [text, zone] of [['2026-11-03T17:45:00+08:00', 'Asia/Shanghai'], ['2026-11-03T17:45:00+0800', 'Asia/Shanghai'], ['2026-11-03T17:45:00Z', 'UTC'],
    ['2026-01-03T17:45:00Z', 'Europe/London'], ['2026-11-03T17:45:00Z', 'No/Such_Zone'], ['2026-11-03T17:45:00Z', '']]) assert.equal(hint(text, zone), '', `${text} ${zone}`);
  assert.match(hint('2026-07-03T17:45:00Z', 'Europe/London'), /^= 07-03 18:45 /); // London summer is +01:00
  assert.equal(zoneOffset('', now), null);
  assert.equal(zoneOffset('No/Such_Zone', now), null);
  assert.equal(zoneOffset('UTC', NaN), null);
  assert.equal(zoneOffset('Antarctica/Casey', Date.parse('2022-10-01T16:00:00Z')), 480);
  assert.equal(zoneOffset('Antarctica/Casey', Date.parse('2022-10-01T16:00:59Z')), 480);
  assert.equal(zoneOffset('Antarctica/Casey', Date.parse('2022-10-01T16:01:00Z')), 660);
});
