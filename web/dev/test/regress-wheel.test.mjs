// OR-8 (docs/api.md v1.15): wheel input in alternate-screen programs goes
// out once per animation frame. The browser half (xterm's wheel hook in
// web/js/terminals.js) is covered by web/dev/e2e-regress.mjs.
import test from 'node:test';
import assert from 'node:assert/strict';
import { frameBatcher } from '../../js/inputbatch.js';

function fakeFrames() {
  const q = [];
  return { schedule: (fn) => q.push(fn), tick: () => { const fns = q.splice(0); for (const f of fns) f(); return fns.length; }, get pending() { return q.length; } };
}

test('30 wheel notches within one frame become one input frame, in order', () => {
  const frames = fakeFrames();
  const sent = [];
  const b = frameBatcher((d) => sent.push(d), frames.schedule);
  for (let i = 0; i < 30; i++) b.push('\x1b[B');
  assert.equal(sent.length, 0);
  assert.equal(frames.pending, 1, 'one frame scheduled for the whole burst');
  frames.tick();
  assert.deepEqual(sent, ['\x1b[B'.repeat(30)]);
  frames.tick();
  assert.equal(sent.length, 1, 'nothing more to send');
});

test('a burst over several frames sends at most one frame per animation frame', () => {
  const frames = fakeFrames();
  const sent = [];
  const b = frameBatcher((d) => sent.push(d), frames.schedule);
  let ticks = 0;
  for (let i = 0; i < 30; i++) { b.push('\x1b[A'); if (i % 7 === 6) ticks += frames.tick() ? 1 : 0; }
  ticks += frames.tick() ? 1 : 0;
  assert.equal(sent.join(''), '\x1b[A'.repeat(30));
  assert.ok(sent.length <= ticks && sent.length < 30, `${sent.length} frames for 30 notches over ${ticks} animation frames`);
});

test('flush sends queued wheel input before other input', () => {
  const frames = fakeFrames();
  const sent = [];
  const b = frameBatcher((d) => sent.push(d), frames.schedule);
  b.push('\x1b[B'); b.push('\x1b[B');
  b.flush();
  sent.push('q'); // a key typed right after
  frames.tick();
  assert.deepEqual(sent, ['\x1b[B\x1b[B', 'q']);
  assert.equal(b.queued, 0);
});

test('bytes: an empty opener keeps the frame open; input in it goes out as one message', async () => {
  const { joinBytes } = await import('../../js/inputbatch.js');
  const frames = fakeFrames();
  const sent = [];
  const b = frameBatcher((d) => sent.push(d), frames.schedule, joinBytes);
  b.push(new Uint8Array(0)); // the wheel notch opens the frame
  assert.ok(b.pending);
  b.push(Uint8Array.of(27, 91, 66)); b.push(Uint8Array.of(113));
  frames.tick();
  assert.equal(sent.length, 1);
  assert.deepEqual([...sent[0]], [27, 91, 66, 113]);
  assert.ok(!b.pending);
  b.push(new Uint8Array(0)); frames.tick();
  assert.equal(sent.length, 1, 'a frame with no input sends nothing');
});
