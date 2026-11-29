// FT44-02 / FT44-01: one way to write a time, with now and zone injected.
// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { whenText, clockText, fullText, relText, spanText, waitText, overnight, setUserZone, userZone } from '../../js/time-text.js';

const SH = { zone: 'Asia/Shanghai' };
// 2026-11-06 09:00 in Shanghai.
const now = new Date('2026-11-06T01:00:00Z');

test('whenText across midnight, the year and a missing time', () => {
  for (const [at, want] of [
    ['2026-11-06T00:30:00+08:00', '00:30'], // just after midnight is today
    ['2026-11-05T23:59:00+08:00', '昨天 23:59'], // one minute before it is yesterday
    ['2026-11-05T19:10:00+08:00', '昨天 19:10'],
    ['2026-11-07T09:00:00+08:00', '明天 09:00'], // a scheduled run
    ['2026-11-04T14:02:00+08:00', '11 月 4 日 14:02'],
    ['2026-01-01T00:00:00+08:00', '1 月 1 日 00:00'],
    ['2025-12-31T23:59:00+08:00', '2025-12-31'],
    ['', ''], [null, ''], ['not a date', ''],
  ]) assert.equal(whenText(at, now, SH), want, String(at));
  // On New Year's Day the evening before is still 「昨天」, not last year's date.
  assert.equal(whenText('2025-12-31T22:00:00+08:00', new Date('2026-01-01T08:00:00+08:00'), SH), '昨天 22:00');
  assert.equal(whenText('2026-11-06T08:59:07+08:00', now, { ...SH, seconds: true }), '08:59:07');
});

test('the zone, not the runtime, decides the day', () => {
  const at = '2026-11-05T17:30:00Z'; // 01:30 on the 6th in Shanghai, 09:30 on the 5th in Los Angeles
  assert.equal(whenText(at, now, SH), '01:30');
  assert.equal(whenText(at, now, { zone: 'America/Los_Angeles' }), '09:30'); // now is 18:00 on the 5th there
  assert.equal(fullText(at, SH), '2026-11-06 01:30:00');
  assert.equal(fullText(at, { zone: 'UTC' }), '2026-11-05 17:30:00');
  assert.equal(fullText(at, { ...SH, seconds: false }), '2026-11-06 01:30'); // a saved export
  // A chart axis: the clock alone, in the zone (two zones, so the runtime's own cannot pass both).
  assert.deepEqual([clockText(at, SH), clockText(at, { zone: 'UTC' })], ['01:30', '17:30']);
  assert.equal(clockText(''), '');
  // The page-wide zone is what callers without an explicit zone use.
  const before = userZone();
  try {
    setUserZone('America/Los_Angeles');
    assert.equal(whenText(at, now), '09:30');
  } finally { setUserZone(before); }
});

test('relText and spanText units', () => {
  const ago = (ms) => new Date(now.getTime() - ms);
  for (const [ms, want] of [
    [0, '刚刚'], [59_999, '刚刚'], [-3600_000, '刚刚'],
    [60_000, '1 分钟前'], [59 * 60_000, '59 分钟前'], [3600_000, '1 小时前'],
    [23 * 3600_000 + 59 * 60_000, '23 小时前'], [86400_000, '1 天前'], [400 * 86400_000, '400 天前'],
  ]) assert.equal(relText(ago(ms), now), want, String(ms));
  assert.equal(relText('nope', now), '');
  assert.equal(spanText(30_000), '不到 1 分钟');
});

test('a waiting question says how long and since when, and is 隔夜 after 8 hours', () => {
  assert.equal(waitText('2026-11-05T19:10:00+08:00', now, SH), '等了 13 小时（昨天 19:10）');
  assert.equal(waitText('2026-11-06T08:58:00+08:00', now, SH), '等了 2 分钟（08:58）');
  assert.equal(waitText(undefined, now, SH), '');
  const h8 = new Date(now.getTime() - 8 * 3600_000);
  assert.equal(overnight(h8, now), false);
  assert.equal(overnight(new Date(h8.getTime() - 1000), now), true);
  assert.equal(overnight('', now), false);
});

// Every user-visible time goes through time-text.js; the exceptions name
// files or branches (taskrules stampName race-1106-021530, terminal exports,
// diagnostic bundles, phone frames), where the clock is an id.
test('no page module writes a clock or date of its own', async () => {
  const fs = await import('node:fs');
  const path = await import('node:path');
  const root = path.join(path.dirname(new URL(import.meta.url).pathname), '..', '..', 'js');
  const files = fs.readdirSync(root, { recursive: true }).filter((f) => f.endsWith('.js') && f !== 'time-text.js');
  // A Date's own clock; a number's toLocaleString (「1,234 字」) is not a time.
  const own = /getHours\(|toLocale(Time|Date)String\(|toDateString\(|toLocaleString\([^)]*\b(hour|minute|month|day|year)|new Date\([^)]*\)\.toLocaleString\(/;
  const stray = files.filter((f) => !['taskrules.js', 'termexport-model.js', 'diagbundle-model.js', 'phone-model.js'].includes(f) && own.test(fs.readFileSync(path.join(root, f), 'utf8')));
  assert.deepEqual(stray, []);
});
