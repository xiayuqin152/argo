// perf_storm: one output batch for every terminal pane (termbatch.js).
import test from 'node:test';
import assert from 'node:assert/strict';
import { TermBatch } from '../../js/termbatch.js';

const bytes = (s) => new Uint8Array(Buffer.from(s, 'latin1'));

function harness(opts = {}) {
  const frames = [], hidden = [], order = [], clock = { t: 0, hidden: false };
  const schedule = (queue, fn) => { queue.push(fn); return fn; };
  const cancel = (queue, fn) => { const at = queue.indexOf(fn); if (at >= 0) queue.splice(at, 1); };
  const batch = new TermBatch({
    schedule: fn => schedule(frames, fn), cancel: fn => cancel(frames, fn),
    scheduleHidden: (fn, ms = 0) => schedule(hidden, { fn, at: clock.t + ms }),
    cancelHidden: job => cancel(hidden, job),
    now: () => clock.t, isHidden: () => clock.hidden, hiddenGapMs: 0, ...opts,
  });
  const owner = (onScreen = false, name = '') => ({
    onScreen,
    writes: [], ops: [], cbs: [], checks: 0,
    isOnScreen() { this.checks++; return this.onScreen; },
    writeStream(b, cb) { this.writes.push(Buffer.from(b).toString('latin1')); order.push(name); if (cb) this.cbs.push(cb); },
    writeOp(fn, cb) { this.ops.push('op'); fn(); if (cb) this.cbs.push(cb); },
  });
  const runFrame = () => { frames.splice(0).forEach((fn) => fn()); };
  const runHidden = () => {
    const due = hidden.filter(job => job.at <= clock.t);
    for (const job of due) { cancel(hidden, job); job.fn(); }
  };
  return { batch, owner, order, clock, frames, hidden, runFrame, runHidden };
}

test('an off-screen pane writes all of a frame\'s messages once, in order', () => {
  const h = harness();
  const p = h.owner(false);
  for (const s of ['aa', 'bb', 'cc', 'dd']) h.batch.push(p, bytes(s));
  assert.equal(p.writes.length, 0, 'nothing is drawn before the shared frame');
  assert.ok(h.frames.length === 1, 'one frame is scheduled for any number of messages');
  h.runFrame();
  assert.equal(p.writes.length, 1, 'one xterm write per pane per frame');
  assert.equal(p.writes[0], 'aabbccdd');
  assert.equal(h.batch.queued, 0);
});

test('the pane on screen is written in the task the bytes arrived in (no added frame)', () => {
  const h = harness();
  const p = h.owner(true);
  h.batch.push(p, bytes('x'));
  assert.deepEqual(p.writes, ['x'], 'echo does not wait for a frame or a microtask');
  assert.equal(h.frames.length, 0);
});

test('a frame hands over at most frameBytes; the rest waits for the next frame', () => {
  const h = harness({ frameBytes: 8, chunk: 4 });
  const p = h.owner(false);
  h.batch.push(p, bytes('aaaabbbbcccc'));
  h.runFrame();
  assert.deepEqual(p.writes, ['aaaabbbb']);
  assert.equal(h.batch.queued, 4);
  h.runFrame();
  assert.deepEqual(p.writes, ['aaaabbbb', 'cccc']);
  assert.equal(h.batch.queued, 0);
});

test('panes on screen are drained before off-screen panes in a frame', () => {
  const h = harness();
  const hidden = h.owner(false, 'hidden'), shown = h.owner(false, 'shown');
  h.batch.push(hidden, bytes('hidden'));
  h.batch.push(shown, bytes('shown'));
  shown.onScreen = true;
  h.runFrame();
  assert.deepEqual(shown.writes, ['shown']);
  assert.deepEqual(hidden.writes, ['hidden']);
  assert.deepEqual(h.order, ['shown', 'hidden'], 'the visible pane is written first in the shared frame');
});

test('a reveal flushes the pane\'s queue at once', () => {
  const h = harness();
  const p = h.owner(false);
  h.batch.push(p, bytes('latest'));
  h.batch.flushOwner(p);
  assert.deepEqual(p.writes, ['latest']);
  h.runFrame();
  assert.deepEqual(p.writes, ['latest'], 'the frame has nothing left to write');
});

test('a reset drops queued bytes instead of writing them after it', () => {
  const h = harness();
  const p = h.owner(false);
  h.batch.push(p, bytes('old screen'));
  h.batch.drop(p);
  h.runFrame();
  assert.deepEqual(p.writes, []);
  assert.equal(h.batch.stats.dropped, 10);
});

test('operations keep their place between bytes and are never merged across', () => {
  const h = harness();
  const p = h.owner(false);
  const seen = [];
  h.batch.push(p, bytes('before'));
  h.batch.push(p, () => seen.push('mark'));
  h.batch.push(p, bytes('after'));
  h.runFrame();
  assert.deepEqual(p.writes, ['before', 'after']);
  assert.deepEqual(seen, ['mark']);
  assert.equal(p.ops.length, 1);
});

test('a queue past forceBytes is handed over without waiting for a frame', () => {
  const h = harness({ forceBytes: 8 });
  const p = h.owner(false);
  h.batch.push(p, bytes('1234'));
  assert.equal(p.writes.length, 0);
  h.batch.push(p, bytes('5678'));
  assert.deepEqual(p.writes, ['12345678'], 'a throttled frame must not hold the ack window');
  assert.equal(h.batch.stats.forced, 1);
});

test('off-screen panes are parsed at most every hidden gap; reveal bypasses it', () => {
  const h = harness({ hiddenGapMs: 100 });
  const p = h.owner(false);
  h.batch.push(p, bytes('first'));
  h.runFrame();
  assert.deepEqual(p.writes, ['first']);
  h.batch.push(p, bytes('second'));
  h.clock.t = 10;
  h.runFrame();
  assert.deepEqual(p.writes, ['first'], 'still inside the 100 ms gap');
  h.clock.t = 100;
  h.runHidden();
  assert.deepEqual(p.writes, ['first', 'second']);
});

test('39 cooling panes wait for one deadline without empty animation-frame scans', () => {
  const h = harness({ hiddenGapMs: 100 });
  const owners = Array.from({ length: 39 }, () => h.owner());
  for (const p of owners) h.batch.push(p, 'A');
  h.runFrame();
  for (const p of owners) h.batch.push(p, 'B');
  const checks = owners.reduce((n, p) => n + p.checks, 0);
  for (const time of [16, 32, 48, 64, 80, 96, 99]) {
    h.clock.t = time; h.runHidden(); h.runFrame();
    assert.equal(h.frames.length, 0);
    assert.equal(owners.reduce((n, p) => n + p.checks, 0), checks);
  }
  assert.deepEqual(h.hidden.map(job => job.at), [100]);
  h.clock.t = 100; h.runHidden();
  assert.ok(owners.every(p => p.writes.join('') === 'AB'));
  assert.equal(h.batch.pending, 0);
  assert.equal(h.frames.length + h.hidden.length, 0);
});

test('more output for a cooling pane retains its timer and original deadline', () => {
  const h = harness({ hiddenGapMs: 100 }), p = h.owner();
  h.batch.push(p, 'A'); h.runFrame();
  h.batch.push(p, 'B');
  const timer = h.hidden[0];
  for (const time of [10, 30, 90]) {
    h.clock.t = time; h.batch.push(p, String(time));
    assert.equal(h.hidden[0], timer);
    assert.equal(h.hidden.length, 1);
    assert.equal(h.frames.length, 0);
  }
  h.clock.t = 100; h.runHidden();
  assert.equal(p.writes.join(''), 'AB103090');
  assert.equal(h.frames.length + h.hidden.length, 0);
});

test('an earlier cooling deadline replaces a later timer and preserves the other pane', () => {
  const h = harness({ hiddenGapMs: 100 }), a = h.owner(), b = h.owner();
  h.batch.push(a, 'A'); h.runFrame();
  h.clock.t = 40; h.batch.push(b, 'B'); h.runFrame();
  h.batch.push(b, 'b');
  const later = h.hidden[0];
  assert.equal(later.at, 140);
  h.clock.t = 50; h.batch.push(a, 'a');
  assert.equal(h.hidden.includes(later), false);
  assert.deepEqual(h.hidden.map(job => job.at), [100]);
  h.clock.t = 99; h.runHidden();
  assert.deepEqual(a.writes, ['A']);
  h.clock.t = 100; h.runHidden();
  assert.equal(a.writes.join(''), 'Aa');
  assert.deepEqual(b.writes, ['B']);
  assert.deepEqual(h.hidden.map(job => job.at), [140]);
  h.clock.t = 140; h.runHidden();
  assert.equal(b.writes.join(''), 'Bb');
  assert.equal(h.frames.length + h.hidden.length, 0);
});

test('clock reads between pushes do not churn a timer for the same absolute deadline', () => {
  let readCost = 1;
  const h = harness({ hiddenGapMs: 100, now: () => {
    const value = h.clock.t; h.clock.t += readCost; return value;
  } });
  const p = h.owner();
  h.batch.push(p, 'A'); h.runFrame(); h.batch.push(p, 'B');
  const timer = h.hidden[0];
  for (const cost of [0.5, 0.25, 0.125]) {
    readCost = cost; h.batch.push(p, '!');
    assert.equal(h.hidden[0], timer, 'the last parse time fixes the deadline, regardless of clock read cost');
    assert.equal(h.hidden.length, 1);
    assert.equal(h.frames.length, 0);
  }
  h.clock.t = 200; h.runHidden();
  assert.equal(p.writes.join(''), 'AB!!!');
  assert.equal(h.frames.length + h.hidden.length, 0);
});

test('a newly ready off-screen pane cancels a cooldown timer and gets the next frame', () => {
  const h = harness({ hiddenGapMs: 100 }), a = h.owner(), b = h.owner();
  h.batch.push(a, 'A'); h.runFrame(); h.batch.push(a, 'a');
  const timer = h.hidden[0];
  h.clock.t = 20; h.batch.push(b, 'B');
  assert.equal(h.hidden.includes(timer), false);
  assert.equal(h.frames.length, 1);
  h.runFrame();
  assert.deepEqual(b.writes, ['B']);
  assert.deepEqual(a.writes, ['A']);
  assert.deepEqual(h.hidden.map(job => job.at), [100]);
  h.clock.t = 100; h.runHidden();
  assert.equal(a.writes.join(''), 'Aa');
  assert.equal(h.frames.length + h.hidden.length, 0);
});

test('visible push and reveal drain synchronously while another pane waits for its timer', () => {
  const h = harness({ hiddenGapMs: 100 }), a = h.owner(), b = h.owner(), shown = h.owner(true);
  h.batch.push(a, 'A'); h.batch.push(b, 'B'); h.runFrame();
  h.batch.push(a, 'a'); h.batch.push(b, 'b');
  const timer = h.hidden[0];
  h.clock.t = 10; h.batch.push(shown, 'echo');
  assert.deepEqual(shown.writes, ['echo']);
  assert.equal(h.hidden[0], timer);
  a.onScreen = true; h.batch.push(a, '!');
  assert.equal(a.writes.join(''), 'Aa!');
  b.onScreen = true; h.batch.flushOwner(b);
  assert.equal(b.writes.join(''), 'Bb');
  assert.equal(h.frames.length + h.hidden.length, 0);
  h.clock.t = 100; h.runHidden(); h.runFrame();
  assert.equal(a.writes.join(''), 'Aa!');
  assert.equal(b.writes.join(''), 'Bb');
});

test('forceBytes cancels a cooldown timer and immediately drains without duplicate callbacks', () => {
  const h = harness({ hiddenGapMs: 100, forceBytes: 8 }), p = h.owner();
  const acks = [];
  h.batch.push(p, 'A', () => acks.push('A')); h.runFrame();
  h.batch.push(p, '1234', () => acks.push('B'));
  const timer = h.hidden[0];
  h.clock.t = 10; h.batch.push(p, '5678', () => acks.push('C'));
  assert.equal(h.hidden.includes(timer), false);
  assert.equal(p.writes.join(''), 'A12345678');
  assert.equal(h.batch.stats.forced, 1);
  assert.equal(h.frames.length + h.hidden.length, 0);
  for (const cb of p.cbs.splice(0)) cb();
  assert.deepEqual(acks, ['A', 'B', 'C']);
  h.clock.t = 100; h.runHidden(); h.runFrame();
  assert.equal(p.writes.join(''), 'A12345678');
  assert.equal(p.cbs.length, 0);
});

test('a budget-limited forced flush cancels the old timer and schedules the remaining bytes', () => {
  const h = harness({ hiddenGapMs: 100, frameBytes: 4, chunk: 4, forceBytes: 8 }), p = h.owner();
  h.batch.push(p, 'AAAA'); h.runFrame();
  h.batch.push(p, 'BBBB');
  const timer = h.hidden[0];
  h.clock.t = 10; h.batch.push(p, 'CCCC');
  assert.equal(h.hidden.includes(timer), false);
  assert.equal(p.writes.join(''), 'AAAABBBB');
  assert.equal(h.batch.queued, 4);
  assert.deepEqual(h.hidden.map(job => job.at), [110]);
  h.clock.t = 109; h.runHidden();
  assert.equal(p.writes.join(''), 'AAAABBBB');
  h.clock.t = 110; h.runHidden();
  assert.equal(p.writes.join(''), 'AAAABBBBCCCC');
  assert.equal(h.batch.pending, 0);
  assert.equal(h.frames.length + h.hidden.length, 0);
});

test('page visibility flush cancels timers in both directions and selects the current scheduler', () => {
  const h = harness({ hiddenGapMs: 100 }), p = h.owner();
  h.batch.push(p, 'A'); h.runFrame(); h.batch.push(p, 'B');
  const visibleTimer = h.hidden[0];
  h.clock.t = 10; h.clock.hidden = true; h.batch.flushAll();
  assert.equal(h.hidden.includes(visibleTimer), false);
  assert.equal(p.writes.join(''), 'AB');
  assert.equal(h.frames.length + h.hidden.length, 0);
  h.batch.push(p, 'C');
  assert.deepEqual(h.hidden.map(job => job.at), [110]);
  const hiddenTimer = h.hidden[0];
  h.clock.t = 20; h.clock.hidden = false; h.batch.flushAll();
  assert.equal(h.hidden.includes(hiddenTimer), false);
  assert.equal(p.writes.join(''), 'ABC');
  assert.equal(h.frames.length + h.hidden.length, 0);
  const fresh = h.owner(); h.batch.push(fresh, 'D');
  assert.equal(h.frames.length, 1);
  assert.equal(h.hidden.length, 0);
  h.runFrame();
  assert.deepEqual(fresh.writes, ['D']);
});

test('drop retains another cooling pane, cancels the final timer and resets a reused owner', () => {
  const h = harness({ hiddenGapMs: 100 }), a = h.owner(), b = h.owner();
  h.batch.push(a, 'A'); h.batch.push(b, 'B'); h.runFrame();
  h.batch.push(a, 'discard-a'); h.batch.push(b, 'discard-b');
  const timer = h.hidden[0];
  h.batch.drop(a);
  assert.equal(h.hidden[0], timer);
  h.batch.drop(b);
  assert.equal(h.frames.length + h.hidden.length, 0);
  assert.equal(h.batch.queued, 0);
  assert.equal(h.batch.pending, 0);
  h.clock.t = 20; h.batch.push(a, 'new');
  assert.equal(h.frames.length, 1, 'a new stream does not inherit the dropped cadence');
  h.runFrame();
  assert.equal(a.writes.join(''), 'Anew');
  assert.deepEqual(b.writes, ['B']);
  assert.equal(h.frames.length + h.hidden.length, 0);
});

for (const action of ['drop', 'flushOwner']) {
  test(`${action} of the earliest owner moves the timer to the remaining deadline`, () => {
    const h = harness({ hiddenGapMs: 100 }), a = h.owner(), b = h.owner();
    h.batch.push(a, 'A'); h.runFrame();
    h.clock.t = 40; h.batch.push(b, 'B'); h.runFrame();
    h.batch.push(a, 'a'); h.batch.push(b, 'b');
    const early = h.hidden[0];
    assert.equal(early.at, 100);
    h.clock.t = 50; h.batch[action](a);
    assert.equal(h.hidden.includes(early), false);
    assert.deepEqual(h.hidden.map(job => job.at), [140]);
    const checks = b.checks;
    h.clock.t = 100; h.runHidden(); h.runFrame();
    assert.equal(b.checks, checks, 'the removed deadline does no work');
    h.clock.t = 140; h.runHidden();
    assert.equal(b.writes.join(''), 'Bb');
    assert.equal(a.writes.join(''), action === 'drop' ? 'A' : 'Aa');
    assert.equal(h.batch.pending, 0);
    assert.equal(h.frames.length + h.hidden.length, 0);
  });
}

test('an early timer callback re-arms the remaining deadline without polling rAF', () => {
  const h = harness({ hiddenGapMs: 100 }), p = h.owner();
  h.batch.push(p, 'A'); h.runFrame(); h.batch.push(p, 'B');
  const early = h.hidden.shift();
  h.clock.t = 99; early.fn();
  assert.deepEqual(p.writes, ['A']);
  assert.deepEqual(h.hidden.map(job => job.at), [100]);
  assert.equal(h.frames.length, 0);
  h.clock.t = 100; h.runHidden();
  assert.equal(p.writes.join(''), 'AB');
  assert.equal(h.frames.length + h.hidden.length, 0);
});

test('timer flush preserves byte, operation and acknowledgement order, including empty bytes', () => {
  const h = harness({ hiddenGapMs: 100 }), p = h.owner();
  const seen = [];
  p.writeStream = (b, cb) => { seen.push(`write:${Buffer.from(b).toString()}`); cb?.(); };
  p.writeOp = (fn, cb) => { fn(); cb?.(); };
  h.batch.push(p, 'prime'); h.runFrame(); seen.length = 0;
  h.batch.push(p, 'A', () => seen.push('ack:A'));
  h.batch.push(p, () => seen.push('op'), () => seen.push('ack:op'));
  h.batch.push(p, 'B', () => seen.push('ack:B'));
  h.batch.push(p, '', () => seen.push('ack:empty'));
  h.clock.t = 99; h.runHidden();
  assert.deepEqual(seen, []);
  h.clock.t = 100; h.runHidden();
  assert.deepEqual(seen, ['write:A', 'ack:A', 'op', 'ack:op', 'write:B', 'ack:B', 'ack:empty']);
  assert.equal(h.batch.pending, 0);
  assert.equal(h.frames.length + h.hidden.length, 0);
});

test('flushOwner cancels a pending zero-byte operation timer without losing its callback', () => {
  const h = harness({ hiddenGapMs: 100 }), p = h.owner();
  h.batch.push(p, 'prime'); h.runFrame();
  let op = 0, ack = 0;
  h.batch.push(p, () => op++, () => ack++);
  assert.equal(h.batch.queued, 0);
  assert.equal(h.batch.pending, 1);
  h.batch.flushOwner(p);
  assert.equal(op, 1);
  for (const cb of p.cbs.splice(0)) cb();
  assert.equal(ack, 1);
  assert.equal(h.frames.length + h.hidden.length, 0);
});

test('a hidden tab is batched with a timer; rAF would never run there', () => {
  const h = harness({ isHidden: () => true });
  const p = h.owner(false);
  for (let i = 0; i < 20; i++) h.batch.push(p, bytes('x'));
  assert.equal(h.frames.length, 0, 'no animation frame is asked for while hidden');
  assert.equal(h.hidden.length, 1, 'one timer for the whole batch');
  h.runHidden();
  assert.equal(p.writes.length, 1);
  assert.equal(p.writes[0], 'x'.repeat(20));
});

test('a randomized storm arrives byte-for-byte, in order, across many frames', () => {
  const h = harness({ frameBytes: 32, chunk: 8 });
  const p = h.owner(false);
  const timeline = [];
  p.writeStream = (b, cb) => { timeline.push(Buffer.from(b).toString('latin1')); if (cb) p.cbs.push(cb); };
  p.writeOp = (fn, cb) => { timeline.push('\u0000op'); fn(); if (cb) p.cbs.push(cb); };
  let expected = '';
  let seed = 12345;
  const rnd = () => (seed = (seed * 1103515245 + 12345) & 0x7fffffff);
  for (let i = 0; i < 300; i++) {
    if (rnd() % 23 === 0) { h.batch.push(p, () => {}); expected += '\u0000op'; continue; }
    const s = `msg-${i}-${'x'.repeat(rnd() % 31)}\n`;
    h.batch.push(p, bytes(s));
    expected += s;
  }
  for (let guard = 0; guard < 1000 && h.batch.pending; guard++) h.runFrame();
  assert.equal(h.batch.pending, 0, 'the whole storm was handed over');
  assert.equal(timeline.join(''), expected, 'every byte, in stream order, with operations in place');
  assert.equal(h.batch.stats.dropped, 0);
});

test('a visible pane writes its whole queue in the arrival task, even past the frame budget', () => {
  const h = harness({ frameBytes: 4, chunk: 4 });
  const p = h.owner(true);
  h.batch.push(p, bytes('1234'));
  h.batch.push(p, bytes('5678'));
  assert.deepEqual(p.writes, ['1234', '5678'], 'each arrival is written in its own task, as in A2');
  assert.equal(h.batch.pending, 0);
});

// Review F1/F2 (perf_storm r2): a big message is cut into 64 KiB pieces and a
// budget can hand them to xterm in different writes, so a cut can fall inside
// a UTF-8 character. That is safe only because the pieces stay bytes all the
// way into xterm's write(Uint8Array), whose UTF-8 decoder keeps a split
// character across writes (e2e-mac-perf 6d checks the real xterm buffer).
// Here: the batch is byte-transparent and never turns bytes into strings.
const CHUNK64 = 64 << 10;
function utf8Storm(size = 200 << 10, chunk = CHUNK64) {
  const lines = [];
  let n = 0;
  for (let i = 0; n < size; i++) {
    const s = `U${String(i).padStart(5, '0')} 中文输出🙂测试😀混排${'汉'.repeat(i % 5)}\r\n`;
    lines.push(s);
    n += Buffer.byteLength(s);
  }
  // Shift with ASCII until every chunk boundary falls inside a character.
  for (let pad = 0; pad < 64; pad++) {
    const text = 'p'.repeat(pad) + '\r\n' + lines.join('');
    const b = new Uint8Array(Buffer.from(text, 'utf8'));
    const cuts = [];
    for (let at = chunk; at < b.length; at += chunk) cuts.push(at);
    if (cuts.every((at) => (b[at] & 0xc0) === 0x80)) return { text, b, cuts };
  }
  throw new Error('no padding puts every chunk boundary inside a character');
}

test('a 200 KB CJK/emoji message cut at 64 KiB inside characters reaches the pane as the same bytes', () => {
  const { text, b, cuts } = utf8Storm();
  assert.ok(b.length >= 200 << 10 && cuts.length >= 3, 'at least three 64 KiB cuts');
  const h = harness({ frameBytes: CHUNK64, chunk: CHUNK64 });
  const p = h.owner(false);
  const writes = [];
  p.writeStream = (x, cb) => { writes.push(x); cb?.(); };
  let done = 0;
  h.batch.push(p, b, () => done++);
  for (let guard = 0; guard < 100 && h.batch.pending; guard++) h.runFrame();
  assert.equal(h.batch.pending, 0);
  assert.equal(done, 1, 'the flow callback runs once, after the last piece');
  assert.ok(writes.length >= 4, `the frame budget split the message over writes (${writes.length})`);
  for (const w of writes) assert.ok(w instanceof Uint8Array && w.length <= CHUNK64, 'each write is bytes, at most one chunk');
  let end = 0, midChar = 0;
  for (const w of writes.slice(0, -1)) { end += w.length; if ((b[end] & 0xc0) === 0x80) midChar++; }
  assert.ok(midChar >= 3, `writes end inside a character (${midChar}): the case under test happens`);
  assert.deepEqual(Buffer.concat(writes), Buffer.from(b), 'byte-for-byte, in order');
  const dec = new TextDecoder('utf-8', { fatal: true });
  assert.equal(writes.map((w, i) => dec.decode(w, { stream: i < writes.length - 1 })).join(''), text, 'a stateful decoder (what xterm does) gets every character back');
  // Control: a consumer that decoded each write on its own would garble the
  // text. This is what a future string consumer must not do.
  assert.ok(writes.map((w) => new TextDecoder().decode(w)).join('').includes('�'), 'per-write decoding would show U+FFFD');
});

test('a drop between the pieces of a split character writes nothing of the old stream after it', () => {
  const { b } = utf8Storm();
  const h = harness({ frameBytes: CHUNK64, chunk: CHUNK64 });
  const p = h.owner(false);
  const writes = [];
  p.writeStream = (x) => writes.push(x);
  h.batch.push(p, b);
  h.runFrame();
  assert.equal(writes.length, 1);
  assert.equal(writes[0][writes[0].length - 1] >= 0x80, true, 'the first write ends inside a character');
  h.batch.drop(p);
  for (let guard = 0; guard < 10 && h.frames.length; guard++) h.runFrame();
  assert.equal(writes.length, 1, 'the rest of the character never lands on the reset screen');
  assert.equal(h.batch.queued, 0);
});
