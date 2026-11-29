// Combined production TerminalPane / LiveSocket / TermFlow / TermBatch and
// pinned xterm parser, Viewport and RenderService. DOM and clocks are controlled.
import test from 'node:test';
import assert from 'node:assert/strict';
import { harness } from './support/terminal-geometry-harness.mjs';
import { viewportFixture, write } from './support/xterm-viewport-harness.mjs';
import { extractText } from '../../js/termexport-model.js';

const bytes = text => new TextEncoder().encode(text);
const lines = n => Array.from({ length: n }, (_, i) =>
  `ROW-${String(i).padStart(6, '0')}-`.padEnd(20, 'x') + '\r\n').join('');
const send = (p, data) => p.sock.ws.message(data.slice().buffer);
const parsed = p => write(p.term, '');
const acks = h => h.wire.filter(e => e.kind === 'ack').map(e => e.n);

async function fixture(t) {
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
  const h = harness({ terminalFactory: () => ({ term: f.term }) }), p = h.pane();
  f.styleOps = [];
  for (const el of f.dom.document.body.querySelectorAll('*')) {
    el.style = new Proxy(el.style, { set(target, key, value) {
      if (f.styleOps.length < 20) f.styleOps.push({ axis: el.parentNode.className, key, value });
      target[key] = value; return true;
    } });
  }
  const dispose = () => { h.batch.drop(p); p.flow.closed(); h.close(); f.dispose(); };
  t.after(dispose);
  p.host.offsetWidth = 200; p.host.offsetHeight = 60;
  h.ready(p, { cols: 20, rows: 6 }); await parsed(p); h.frame(); await parsed(p); f.frame();
  h.wire.length = 0; f.resetStats();
  return { f, h, p, dispose,
    hide() { p.host.offsetWidth = 0; f.visible(false); f.resetStats(); f.styleOps.length = 0; },
    reconnect() { p.sock.ws.fail(); assert.equal(p.sock.retry(), true); p.sock.ws.open(); },
  };
}

test('hidden fresh reconnect drops the cooldown queue and resets after old parser bytes', { timeout: 5000 }, async t => {
  const { f, h, p, hide, reconnect } = await fixture(t);
  send(p, bytes('BASE')); await parsed(p); f.frame(); hide();
  // The first old write is already in xterm, with an unfinished OSC. The
  // second write and resize still belong to the batch that reset must drop.
  send(p, bytes('O'.repeat(33000) + '\x1b]0;old'));
  p.flushOutbox();
  const stale = bytes('MUST_DROP');
  send(p, stale); p.sock.ws.message({ type: 'resize', cols: 5, rows: 6 });
  const timer = h.batch._frame;
  assert.equal(timer.timer, true); assert.equal(timer.deadline, 100);
  assert.equal(h.batch.pending, 2);
  reconnect();
  const fresh = bytes('NEW总态\r\n' + 'N'.repeat(33000)), offset = 100000;
  p.sock.ws.message({ type: 'snapshot', cols: 20, rows: 6, offset,
    end: offset + fresh.length, prefix: 0, resume: false });
  assert.equal(h.timers.has(timer.id), false, 'reset cancels the old deadline');
  assert.equal(h.batch.stats.dropped, stale.length);
  send(p, fresh);
  assert.deepEqual(acks(h), [fresh.length], 'replay acknowledges receipt in the new window');
  h.frame(); await parsed(p); f.frame();
  assert.equal(extractText(p.term.buffer.active, p.term.cols), 'NEW总态\n' + 'N'.repeat(33000));
  assert.equal(p.term.cols, 20, 'the dropped old resize cannot run after reset');
  assert.equal(p.flow.stats.resets, 1); assert.equal(p.flow.since(), offset + fresh.length);
  assert.equal(p.syncing, false); assert.equal(h.batch.pending, 0);
  assert.deepEqual(acks(h), [fresh.length], 'old parser completion cannot acknowledge the new window');
  const hidden = { ...f.stats }, handedOff = h.batch.stats.bytes;
  // RIS resets the mouse protocol. PR79 already updates the disabled horizontal
  // slider once for that transition; ordinary hidden output adds no writes.
  assert.deepEqual(f.styleOps, [{ axis: 'invisible scrollbar horizontal', key: 'height', value: '0px' }]);
  assert.equal(hidden.styleWrites, 1); assert.equal(hidden.viewportSyncs, 0);
  assert.equal(hidden.scrollbarDimensions, 0); assert.equal(hidden.scrollbarPositions, 0);
  h.advance(100); await parsed(p);
  assert.equal(h.batch.stats.bytes, handedOff); assert.equal(h.batch._frame, null);
  p.host.offsetWidth = 200; p.ensureOpen(); f.visible(true); f.frame(); f.aligned();
  assert.equal(f.stats.viewportSyncs, 1); assert.equal(f.stats.styleWrites - hidden.styleWrites, 2);
  console.log(JSON.stringify({ scenario: 'fresh-reconnect', droppedBytes: stale.length,
    resets: p.flow.stats.resets, since: p.flow.since(), acks: acks(h), hidden,
    afterReveal: { ...f.stats }, pending: h.batch.pending }));
});

function clickTrack(f, flushFrame) {
  const scroll = f.viewport._scrollableElement;
  const target = scroll._verticalScrollbar.domNode.domNode;
  const state = () => ({ y: f.term.buffer.active.viewportY,
    scrollTop: scroll.getScrollPosition().scrollTop, ...scroll.getScrollDimensions() });
  let beforeHandler, countsBeforeHandler;
  const capture = () => { beforeHandler = state(); countsBeforeHandler = { ...f.stats }; };
  target.addEventListener('pointerdown', capture, true);
  const previous = globalThis.Element; globalThis.Element = f.dom.Node;
  target.setPointerCapture = () => {}; target.releasePointerCapture = () => {};
  try {
    if (flushFrame) f.frame();
    const y = f.dimensions.css.canvas.height / 2;
    const pointer = { button: 0, buttons: 1, pointerId: 1, offsetX: 0, offsetY: y, pageX: 0, pageY: y };
    assert.equal(f.dom.dispatch(target, 'pointerdown', pointer).defaultPrevented, true);
    f.dom.dispatch(target, 'pointerup', { ...pointer, buttons: 0 });
    const after = state(); f.frame();
    assert.deepEqual(state(), after, 'the later display frame retains the pointer-selected row');
    // The real scrollbar keeps fractional-row pixels (forceIntegerValues=false)
    // while Viewport._handleScroll rounds to the nearest buffer row.
    assert.equal(Math.round(after.scrollTop / f.dimensions.css.cell.height), after.y);
    assert.equal(f.viewport._latestYDisp, after.y); assert.equal(f.viewport._syncPending, false);
    return { beforeHandler, countsBeforeHandler, after, afterFrame: { ...f.stats } };
  } finally {
    target.removeEventListener('pointerdown', capture, true);
    if (previous === undefined) delete globalThis.Element; else globalThis.Element = previous;
  }
}

test('hidden deadline resize and reveal cancellation retain first pointerdown geometry', { timeout: 5000 }, async t => {
  const results = [];
  for (const flushFrame of [true, false]) {
    const { f, h, p, hide, dispose } = await fixture(t);
    try {
      send(p, bytes(lines(120))); await parsed(p); f.frame();
      p.term.scrollToLine(40); f.frame(); hide();
      const before = { ...h.batch.stats };
      send(p, bytes('TAIL\r\n')); p.sock.ws.message({ type: 'resize', cols: 10, rows: 6 });
      assert.equal(h.batch._frame.timer, true); assert.equal(h.batch._frame.deadline, 100);
      // Six display opportunities must not rescan a cooling batch.
      for (let i = 0; i < 6; i++) { h.advance(16); h.frame(); f.frame(); }
      h.advance(3);
      assert.equal(h.batch.stats.frameFlushes, before.frameFlushes);
      assert.equal(h.batch.stats.bytes, before.bytes); assert.equal(p.term.cols, 20);
      h.advance(1); await parsed(p); f.frame();
      assert.equal(h.batch.stats.frameFlushes - before.frameFlushes, 1);
      assert.equal(p.term.cols, 10); assert.equal(p.term.buffer.active.viewportY, 80);
      send(p, bytes('TAIL2\r\n'));
      const timer = h.batch._frame;
      assert.equal(timer.deadline, 200);
      p.host.offsetWidth = 100; p.ensureOpen(); await parsed(p);
      assert.equal(h.timers.has(timer.id), false, 'ensureOpen cancels the remaining cooldown');
      assert.equal(h.batch.pending, 0); assert.equal(h.batch._frame, null);
      const hidden = { ...f.stats };
      assert.equal(hidden.styleWrites, 0); assert.equal(hidden.viewportSyncs, 0);
      f.visible(true);
      const result = clickTrack(f, flushFrame);
      assert.equal(result.beforeHandler.y, 80);
      assert.equal(result.beforeHandler.scrollTop, 80 * 18);
      assert.equal(result.beforeHandler.scrollHeight, p.term.buffer.active.length * 18);
      assert.equal(result.countsBeforeHandler.viewportSyncs, 1);
      assert.equal(result.countsBeforeHandler.requestedScrolls, 0);
      const handedOff = h.batch.stats.bytes;
      h.advance(100); await parsed(p);
      assert.equal(h.batch.stats.bytes, handedOff); assert.equal(h.batch._frame, null);
      console.log(JSON.stringify({ scenario: 'deadline-resize-reveal-pointer', flushFrame,
        coolingFrameFlushes: 0, dueFrameFlushes: 1, hidden, ...result }));
      results.push(result);
    } finally { dispose(); }
  }
  assert.deepEqual(results[1].beforeHandler, results[0].beforeHandler);
  assert.deepEqual(results[1].after, results[0].after);
});

test('hidden resumed reconnect retains split UTF-8, geometry and the original deadline', { timeout: 5000 }, async t => {
  const { f, h, p, hide, reconnect } = await fixture(t);
  send(p, bytes('BASE')); await parsed(p); f.frame(); hide();
  const text = '总态 e\u0301 𠀀😀', payload = bytes(text);
  send(p, payload.subarray(0, 2)); p.flushOutbox();
  send(p, payload.subarray(2)); p.sock.ws.message({ type: 'resize', cols: 20, rows: 8 });
  const timer = h.batch._frame, offset = p.flow.since(), screenEpoch = p.flow.screenEpoch;
  reconnect();
  assert.ok(p.sock.ws.url.endsWith(`&since=${offset}`));
  p.sock.ws.message({ type: 'snapshot', cols: 20, rows: 8, offset, end: offset, prefix: 0, resume: true });
  assert.equal(h.batch._frame, timer, 'resume retains the queued suffix, resize and deadline');
  assert.equal(p.flow.screenEpoch, screenEpoch); assert.equal(p.flow.stats.resets, 0);
  h.advance(99); await parsed(p);
  assert.equal(p.syncing, true); assert.equal(p.term.rows, 6);
  h.advance(1); await parsed(p); f.frame();
  assert.equal(extractText(p.term.buffer.active, p.term.cols), 'BASE' + text);
  assert.equal(p.term.buffer.active.getLine(0).getCell(4).getWidth(), 2);
  assert.equal(p.term.buffer.active.getLine(0).getCell(5).getWidth(), 0);
  assert.equal(p.term.rows, 8); assert.equal(p.syncing, false); assert.equal(p.flow.stats.resumes, 1);
  const live = bytes('\r\n' + 'L'.repeat(32768));
  send(p, live); h.advance(99); await parsed(p);
  assert.deepEqual(acks(h), [], 'live output is acknowledged after parsing, not receipt');
  h.advance(1); await parsed(p); f.frame();
  assert.deepEqual(acks(h), [live.length]); assert.equal(p.flow.since(), offset + live.length);
  assert.equal(extractText(p.term.buffer.active, p.term.cols), 'BASE' + text + '\n' + 'L'.repeat(32768));
  assert.equal(h.batch.pending, 0); assert.equal(h.batch._frame, null);
  const hidden = { ...f.stats };
  assert.equal(hidden.styleWrites, 0); assert.equal(hidden.viewportSyncs, 0);
  p.host.offsetWidth = 200; p.host.offsetHeight = 80; p.ensureOpen(); f.visible(true); f.frame(); f.aligned();
  assert.equal(f.stats.viewportSyncs, 1); assert.equal(f.stats.styleWrites, 3);
  assert.deepEqual(f.styleOps.map(x => x.key), ['height', 'height', 'top']);
  console.log(JSON.stringify({ scenario: 'resumed-reconnect', retainedDeadline: timer.deadline,
    resets: p.flow.stats.resets, resumes: p.flow.stats.resumes, since: p.flow.since(),
    acks: acks(h), hidden, afterReveal: { ...f.stats }, pending: h.batch.pending }));
});
