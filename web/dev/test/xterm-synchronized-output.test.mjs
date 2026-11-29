import test from 'node:test';
import assert from 'node:assert/strict';
import { viewportFixture, write } from './support/xterm-viewport-harness.mjs';

const BEGIN = '\x1b[?2026h', END = '\x1b[?2026l';
const screen = text => '\x1b[H\x1b[2K' + text;

// Keep the actual parser, RenderService and SyncOutputHandler. Only their
// browser timer and the renderer's pixels are controlled; no real-time sleeps.
function fixture(t, options = {}) {
  const f = viewportFixture(t, { visible: true, ...options });
  let now = 0, nextID = 0;
  const timers = new Map(), draws = [], timerEvents = [];
  f.dom.window.setTimeout = (fn, delay) => {
    const id = ++nextID;
    timers.set(id, { at: now + delay, fn });
    timerEvents.push({ at: now, action: 'start', deadline: now + delay });
    return id;
  };
  f.dom.window.clearTimeout = id => {
    if (timers.delete(id)) timerEvents.push({ at: now, action: 'cancel' });
  };
  const renderer = f.render._renderer.value;
  const renderRows = renderer.renderRows;
  renderer.renderRows = function(start, end) {
    renderRows.call(this, start, end);
    draws.push({ at: now, start, end, text: f.term.buffer.active.getLine(0).translateToString(true) });
  };
  const advance = to => {
    assert.ok(to >= now);
    for (;;) {
      const next = [...timers].sort((a, b) => a[1].at - b[1].at)[0];
      if (!next || next[1].at > to) break;
      const [id, timer] = next;
      timers.delete(id); now = timer.at;
      timerEvents.push({ at: now, action: 'fire' });
      timer.fn();
    }
    now = to;
  };
  t.after(() => {
    f.dispose();
    assert.equal(timers.size, 0, 'the real sync handler disposes all timers');
  });
  return { ...f, draws, timerEvents, advance,
    deadlines: () => [...timers.values()].map(timer => timer.at),
    shown: () => draws.at(-1)?.text,
    mode: () => f.term.modes.synchronizedOutputMode,
  };
}

for (const mode of ['hidden', 'detached']) {
  test(`${mode} END cancels the old block before another synchronized block`, { timeout: 5000 }, async t => {
    const f = fixture(t, { mode });
    await write(f.term, screen('COMMITTED')); f.frame();
    f.advance(20); await write(f.term, BEGIN + screen('PARTIAL'));
    assert.deepEqual(f.deadlines(), [1020]);
    f.advance(100); f.visible(false);
    f.advance(300); await write(f.term, screen('COMPLETE') + END);
    assert.equal(f.mode(), false);
    assert.deepEqual(f.deadlines(), [], 'hidden END cancels the completed block timer');
    assert.equal(f.draws.length, 1, 'hidden completion does not draw');
    f.advance(400); await write(f.term, BEGIN + screen('NEXT'));
    assert.equal(f.mode(), true);
    assert.deepEqual(f.deadlines(), [], 'a hidden new block keeps the existing deferred start policy');
    f.advance(800); f.visible(true); f.frame();
    assert.deepEqual(f.deadlines(), [1800]);
    f.advance(1020); f.frame();
    assert.equal(f.mode(), true, 'the old deadline cannot end the new block');
    assert.equal(f.shown(), 'COMMITTED', 'no partial next frame is published');
    assert.equal(f.draws.length, 1);
    f.advance(1200); await write(f.term, screen('NEXT COMPLETE') + END); f.frame();
    assert.equal(f.mode(), false);
    assert.deepEqual(f.deadlines(), []);
    assert.equal(f.shown(), 'NEXT COMPLETE');
    assert.equal(f.draws.length, 2);
    console.log(JSON.stringify({ scenario: mode, timers: f.timerEvents, draws: f.draws }));
  });
}

test('END and a new BEGIN in one hidden parser write retire the old deadline', { timeout: 5000 }, async t => {
  const f = fixture(t);
  await write(f.term, screen('COMMITTED')); f.frame();
  f.advance(20); await write(f.term, BEGIN + screen('PARTIAL'));
  f.advance(100); f.visible(false);
  f.advance(300); await write(f.term, screen('COMPLETE') + END + BEGIN + screen('NEXT'));
  assert.equal(f.mode(), true);
  assert.deepEqual(f.deadlines(), [], 'END is observed even when the write ends in synchronized mode');
  f.advance(800); f.visible(true); f.frame();
  assert.deepEqual(f.deadlines(), [1800]);
  f.advance(1020); f.frame();
  assert.equal(f.mode(), true);
  assert.equal(f.shown(), 'COMMITTED');
  f.advance(1799); f.frame(); assert.equal(f.shown(), 'COMMITTED');
  f.advance(1800); f.frame();
  assert.equal(f.mode(), false, 'the new block retains the existing 1000ms fallback');
  assert.equal(f.shown(), 'NEXT');
  assert.deepEqual(f.deadlines(), []);
  console.log(JSON.stringify({ scenario: 'one-write', timers: f.timerEvents, draws: f.draws }));
});

test('hidden END retains a full reveal refresh after discarding buffered row ranges', { timeout: 5000 }, async t => {
  const f = fixture(t);
  await write(f.term, screen('COMMITTED')); f.frame();
  f.advance(20); await write(f.term, BEGIN + screen('PARTIAL'));
  f.advance(100); f.visible(false);
  f.advance(300); await write(f.term, screen('COMPLETE') + '\x1b[24;1HLAST' + END);
  assert.deepEqual(f.deadlines(), []);
  assert.equal(f.draws.length, 1);
  f.advance(800); f.visible(true); f.frame();
  assert.equal(f.shown(), 'COMPLETE');
  assert.equal(f.term.buffer.active.getLine(23).translateToString(true), 'LAST');
  assert.deepEqual(f.draws.at(-1), { at: 800, start: 0, end: 23, text: 'COMPLETE' });
  f.advance(1020); f.frame();
  assert.equal(f.draws.length, 2, 'the retired deadline does not schedule another render');
});

test('an active block retains its original timer while hidden and across repeated BEGIN', { timeout: 5000 }, async t => {
  const f = fixture(t);
  await write(f.term, screen('COMMITTED')); f.frame();
  f.advance(20); await write(f.term, BEGIN + screen('PARTIAL'));
  f.advance(100); f.visible(false);
  f.advance(400); await write(f.term, BEGIN + '!');
  assert.deepEqual(f.deadlines(), [1020]);
  f.advance(800); f.visible(true); f.frame();
  assert.deepEqual(f.deadlines(), [1020], 'reveal does not restart an active timer');
  f.advance(1019); f.frame();
  assert.equal(f.mode(), true); assert.equal(f.shown(), 'COMMITTED');
  f.advance(1020); f.frame();
  assert.equal(f.mode(), false); assert.equal(f.shown(), 'PARTIAL!');
  assert.equal(f.draws.length, 2);
});

test('visible END and ordinary hidden output keep their existing refresh behavior', { timeout: 5000 }, async t => {
  const f = fixture(t);
  await write(f.term, screen('COMMITTED')); f.frame();
  f.advance(20); await write(f.term, BEGIN + screen('PARTIAL'));
  f.advance(300); await write(f.term, screen('COMPLETE') + END); f.frame();
  assert.equal(f.mode(), false); assert.deepEqual(f.deadlines(), []);
  assert.equal(f.shown(), 'COMPLETE');
  f.advance(400); f.visible(false);
  await write(f.term, screen('PLAIN')); f.frame();
  assert.deepEqual(f.deadlines(), []); assert.equal(f.shown(), 'COMPLETE');
  f.advance(800); f.visible(true); f.frame();
  assert.equal(f.shown(), 'PLAIN'); assert.equal(f.draws.length, 3);
  assert.deepEqual(f.deadlines(), []);
});
