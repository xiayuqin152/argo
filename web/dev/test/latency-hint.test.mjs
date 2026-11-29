// FT37-02 latency hint model (web/js/latency-hint-model.js).
import test from 'node:test';
import assert from 'node:assert/strict';
import { rttMedian, pruneSamples, visibleChars, nextBurst, shouldHint, HINT_WINDOW_MS, BURST_GAP_MS } from '../../js/latency-hint-model.js';

const NOW = 100_000;

test('the RTT median covers the last 30 s, the report before the window included', () => {
  for (const [samples, want, why] of [
    [[], null, 'no report'],
    [[{ at: 0, ms: 250 }], 250, 'a value reported long ago still holds'],
    [[{ at: NOW - 40_000, ms: 90 }, { at: NOW - 20_000, ms: 260 }, { at: NOW - 1_000, ms: 280 }], 260, 'the old value counts once, at the window start'],
    [[{ at: NOW - 50_000, ms: 900 }, { at: NOW - 40_000, ms: 100 }, { at: NOW - 10_000, ms: 300 }], 200, 'only the last report before the window counts; even count averages'],
  ]) assert.equal(rttMedian(samples, NOW), want, why);
});

test('pruning keeps what the median still needs', () => {
  const s = [{ at: NOW - 50_000, ms: 1 }, { at: NOW - 40_000, ms: 2 }, { at: NOW - 10_000, ms: 3 }];
  assert.deepEqual(pruneSamples(s, NOW), s.slice(1));
  assert.deepEqual(pruneSamples(s.slice(0, 2), NOW), s.slice(1, 2), 'all old: the last one holds');
  assert.equal(rttMedian(pruneSamples(s, NOW), NOW), rttMedian(s, NOW));
  assert.equal(HINT_WINDOW_MS, 30_000);
});

test('visible characters: text and IME commits count, keys that are sequences or controls do not', () => {
  for (const [data, n] of [['a', 1], ['中文输入', 4], ['😀', 1], [' ', 1], ['\r', 0], ['\x7f', 0], ['\t', 0], ['\x1b[A', 0], ['\x1bb', 0], ['\x1b[200~x\x1b[201~', 0], ['ab\r', 2]]) {
    assert.equal(visibleChars(data), n, JSON.stringify(data));
  }
});

test('a burst counts per pane and restarts after a pause or in another pane', () => {
  let b = null;
  for (const [i, ch] of [...'abcdefghi'].entries()) b = nextBurst(b, 'p1', ch, i * 300);
  assert.equal(b.chars, 9);
  assert.equal(nextBurst(b, 'p1', 'j', b.at + 300).chars, 10);
  assert.equal(nextBurst(b, 'p1', 'j', b.at + BURST_GAP_MS).chars, 1, 'pause');
  assert.equal(nextBurst(b, 'p2', 'j', b.at + 300).chars, 1, 'other pane');
});

test('the hint shows once, above 200 ms, from the 10th character, unless turned off', () => {
  const base = { median: 250, chars: 10, shown: false, off: false };
  assert.equal(shouldHint(base), true);
  for (const [patch, why] of [[{ median: 200 }, 'at 200 ms'], [{ median: null }, 'no RTT (no Mac shell)'], [{ chars: 9 }, '9 characters'], [{ shown: true }, 'already shown this session'], [{ off: true }, '不再提示']]) {
    assert.equal(shouldHint({ ...base, ...patch }), false, why);
  }
});
