// W1 background-connection pacing. node --test web/dev/test/termconnect-model.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  nextBackground, BG_MAX_INFLIGHT, BG_INPUT_QUIET_MS, BG_OUTPUT_QUIET_MS, BG_MAX_DEFER_MS, BG_RECHECK_MS, BG_LATE_MS,
} from '../../js/termconnect-model.js';

// A quiet page with a queue and free slots: everything allows a start.
const idle = { now: 100000, queued: 1, inflight: 0, visiblePending: false, lastInputAt: -Infinity, lastOutputAt: -Infinity, deferFrom: 99000 };
const full = (over = {}) => nextBackground({ ...idle, ...over });
// start/wait only: most cases do not care about the hold origin
const ask = (over = {}) => { const { start, wait } = full(over); return { start, wait }; };

test('constants: two at a time, the pauses the task asked for', () => {
  assert.equal(BG_MAX_INFLIGHT, 2);
  assert.equal(BG_INPUT_QUIET_MS, 500);
  assert.equal(BG_OUTPUT_QUIET_MS, 150);
  assert.equal(BG_MAX_DEFER_MS, 2000);
});

test('a quiet page with a queue starts the next connection', () => {
  assert.deepEqual(ask(), { start: true, wait: 0 });
});

test('an empty queue starts nothing and asks for no recheck', () => {
  assert.deepEqual(ask({ queued: 0 }), { start: false, wait: 0 });
});

test('visible terminals go first: nothing starts while one is still connecting or replaying', () => {
  assert.deepEqual(ask({ visiblePending: true }), { start: false, wait: BG_RECHECK_MS });
});

test('never more than two background connections at once', () => {
  assert.deepEqual(ask({ inflight: 1 }), { start: true, wait: 0 }, 'one in flight leaves the second slot');
  assert.deepEqual(ask({ inflight: 2 }), { start: false, wait: BG_RECHECK_MS });
  assert.deepEqual(ask({ inflight: 3 }), { start: false, wait: BG_RECHECK_MS });
});

test('typing pauses the queue until 500 ms after the last keystroke', () => {
  assert.deepEqual(ask({ lastInputAt: 100000 - 100 }), { start: false, wait: 400 });
  assert.deepEqual(ask({ lastInputAt: 100000 - 499 }), { start: false, wait: 1 });
  assert.deepEqual(ask({ lastInputAt: 100000 - 500 }), { start: true, wait: 0 });
});

test('typing is never overridden, however long the queue has waited', () => {
  assert.deepEqual(ask({ lastInputAt: 100000 - 10, deferFrom: 100000 - 60000 }), { start: false, wait: 490 });
});

test('output of a visible terminal pauses the queue for 150 ms', () => {
  assert.deepEqual(ask({ lastOutputAt: 100000 - 50 }), { start: false, wait: 100 });
  assert.deepEqual(ask({ lastOutputAt: 100000 - 150 }), { start: true, wait: 0 });
});

test('a visible terminal that never goes quiet holds the queue for at most 2 s since the last start', () => {
  // The spinner of a working agent: output 10 ms ago, every time we look.
  assert.deepEqual(ask({ lastOutputAt: 100000 - 10, deferFrom: 100000 - 1000 }), { start: false, wait: 140 }, 'held 1 s so far');
  assert.deepEqual(ask({ lastOutputAt: 100000 - 10, deferFrom: 100000 - 1990 }), { start: false, wait: 10 }, 'the recheck lands on the cap');
  assert.deepEqual(ask({ lastOutputAt: 100000 - 10, deferFrom: 100000 - 2000 }), { start: true, wait: 0 }, 'at the cap one connection goes');
});

test('steady output shares the wait across the queue without bypassing foreground work', () => {
  const busy = { lastOutputAt: 99998, queued: 10 };
  assert.deepEqual(ask({ ...busy, deferFrom: 99801 }), { start: false, wait: 1 });
  assert.deepEqual(ask({ ...busy, deferFrom: 99800 }), { start: true, wait: 0 });
  assert.deepEqual(ask({ ...busy, queued: 100, deferFrom: 99851 }), { start: false, wait: 1 });
  assert.equal(ask({ ...busy, lastInputAt: 99999 }).start, false);
  assert.equal(ask({ ...busy, inflight: 2 }).start, false);
  assert.equal(ask({ ...busy, visiblePending: true }).start, false);
  assert.equal(ask({ ...busy, late: 50 }).start, false);
});

test('every wait is positive, so a recheck can never spin', () => {
  for (const over of [{ visiblePending: true }, { inflight: 2 }, { lastInputAt: 99999 }, { lastOutputAt: 99999 }, { lastOutputAt: 99999, deferFrom: 98001 }, { late: BG_LATE_MS + 1 }]) {
    const d = ask(over);
    assert.equal(d.start, false);
    assert.ok(d.wait >= 1, JSON.stringify(over));
  }
});

test('the 2 s hold is counted only while output is the one thing in the way', () => {
  // Waiting behind a connecting visible terminal or full slots restarts it, so
  // a slow link (visible live after 2 s) does not use the allowance up.
  assert.equal(full({ visiblePending: true, deferFrom: 90000 }).deferFrom, 100000);
  assert.equal(full({ inflight: 2, deferFrom: 90000 }).deferFrom, 100000);
  assert.equal(full({ lastInputAt: 99900, deferFrom: 90000 }).deferFrom, 100000, 'typing restarts it too');
  // Held by output alone: the origin stays, so the cap can be reached.
  assert.equal(full({ lastOutputAt: 99990, deferFrom: 99000 }).deferFrom, 99000);
  // A start is the new origin.
  assert.equal(full().deferFrom, 100000);
  // Output right after a slow visible connect still waits the full 2 s.
  const slow = full({ visiblePending: true, deferFrom: 90000 });
  assert.deepEqual(nextBackground({ ...idle, now: 100100, lastOutputAt: 100090, deferFrom: slow.deferFrom }), { start: false, wait: 140, deferFrom: 100000 });
});

test('a run that fires late looks again one task later instead of trusting the quiet', () => {
  // The page was busy 200 ms: the last output it has handled is 196 ms old,
  // but the output of that stall may still be queued behind this timer.
  assert.deepEqual(full({ lastOutputAt: 100000 - 196, late: 120, deferFrom: 99500 }), { start: false, wait: 1, deferFrom: 99500 }, 'the hold origin stays');
  assert.deepEqual(ask({ late: BG_LATE_MS }), { start: true, wait: 0 }, 'ordinary timer jitter still decides');
  assert.deepEqual(ask({ late: 500, deferFrom: 100000 - BG_MAX_DEFER_MS }), { start: true, wait: 0 }, 'a page that stays busy is still bound by the 2 s cap');
});
