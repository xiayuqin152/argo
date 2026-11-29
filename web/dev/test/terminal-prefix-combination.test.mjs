// PR82 prefix recovery with PR71 parser reset, PR76 cadence and PR79 display.
// Reuse the real modules; only transport, DOM and scheduler delivery are fake.
import test from 'node:test';
import assert from 'node:assert/strict';
import { harness } from './support/terminal-geometry-harness.mjs';
import { viewportFixture, write } from './support/xterm-viewport-harness.mjs';
import { extractText } from '../../js/termexport-model.js';

const bytes = text => new TextEncoder().encode(text);
const mode = bytes('\x1b[31m\x1b[?1049h\x1b[?2004h');
const offset = 100;
const send = (p, data) => p.sock.ws.message(data.slice().buffer);
const since = p => new URL(p.sock.ws.url, 'http://fixture.invalid').searchParams.get('since');
const parsed = p => write(p.term, '');

async function fixture(t, output) {
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 }), delivered = [];
  const original = f.term.write;
  f.term.write = function(data, cb) {
    if (data.length) delivered.push(...(typeof data === 'string' ? bytes(data) : data));
    return original.call(this, data, cb);
  };
  const h = harness({ terminalFactory: () => ({ term: f.term }) }), p = h.pane();
  t.after(() => { p.flow.closed(); h.batch.drop(p); h.close(); f.dispose();
    assert.equal(h.batch.pending, 0); assert.equal(h.liveSockets.size, 0); });
  p.host.offsetWidth = 200; p.host.offsetHeight = 60;
  p.sock.ws.open();
  p.sock.ws.message({ type: 'snapshot', cols: 20, rows: 6, offset,
    end: offset + output.length, prefix: mode.length, resume: false });
  await parsed(p); h.frame(); await parsed(p); f.frame();
  p.host.offsetWidth = 0; f.visible(false); f.resetStats();
  assert.equal(p.flow.stats.resets, 0); assert.deepEqual(delivered, []);
  const reconnect = () => { p.sock.ws.fail(); assert.equal(p.sock.retry(), true); p.sock.ws.open(); };
  return { f, h, p, delivered, reconnect };
}

for (const window of ['batch', 'parser-queued', 'parser-half-CSI']) {
  test(`prefix loss requests fresh replay with old bytes in ${window}`, { timeout: 5000 }, async t => {
    const fresh = bytes('NEW总态\r\nTAIL');
    const { f, h, p, delivered, reconnect } = await fixture(t, fresh);
    // A partial prefix is a TermFlow boundary probe. Current ptyd sends the
    // whole prefix in one WS message; this is not simulated TCP fragmentation.
    const partial = mode.subarray(0, 3); // unfinished CSI
    send(p, partial); reconnect();
    assert.equal(since(p), null, 'LOST_PREFIX_MUST_REQUEST_FRESH');
    const timer = h.batch._frame;
    assert.equal(timer.timer, true); assert.equal(timer.deadline, 100);
    if (window !== 'batch') p.flushOutbox();
    if (window === 'parser-half-CSI') await parsed(p);
    assert.deepEqual(delivered, window === 'batch' ? [] : [...partial]);
    // An open/close without any snapshot must not restore the invalid offset.
    reconnect(); assert.equal(since(p), null, 'LOST_PREFIX_MUST_REQUEST_FRESH');
    assert.equal(p.flow.since(), null);
    const start = 2000;
    p.sock.ws.message({ type: 'snapshot', cols: 20, rows: 6, offset: start,
      end: start + fresh.length, prefix: 0, resume: false });
    assert.equal(h.timers.has(timer.id), false);
    assert.equal(h.batch.stats.dropped, window === 'batch' ? partial.length : 0);
    send(p, fresh); h.frame(); await parsed(p); f.frame();
    assert.equal(extractText(p.term.buffer.active, p.term.cols), 'NEW总态\nTAIL', 'FRESH_TEXT_MUST_SURVIVE_OLD_CSI');
    assert.equal(p.term.buffer.active.type, 'normal');
    assert.equal(p.flow.stats.resets, 1); assert.equal(p.flow.stats.resumes, 0);
    assert.equal(p.flow.since(), start + fresh.length); assert.equal(p.syncing, false);
    assert.deepEqual(delivered, [...(window === 'batch' ? [] : partial), 0x18, 0x1b, 0x63, ...fresh]);
    assert.equal(p.flow.unacked, fresh.length, 'only current replay bytes belong to the ack window');
    assert.deepEqual(h.wire.filter(e => e.kind === 'ack'), []);
    assert.equal(f.stats.viewportSyncs, 0); assert.equal(f.stats.scrollbarDimensions, 0);
    assert.equal(f.stats.scrollbarPositions, 0);
    // The existing RIS mouse-protocol reset writes horizontal slider height
    // once; ordinary hidden output adds no display geometry writes.
    assert.equal(f.stats.styleWrites, 1);
    const hidden = { ...f.stats }, count = delivered.length;
    h.advance(100); await parsed(p);
    assert.equal(delivered.length, count); assert.equal(h.batch._frame, null);
    p.host.offsetWidth = 200; p.ensureOpen(); f.visible(true); f.frame(); f.aligned();
    assert.equal(f.stats.viewportSyncs, 1); assert.equal(f.stats.renderRows, 1);
    console.log(JSON.stringify({ scenario: 'missing-prefix', window, requestedSince: null,
      deliveredBytes: delivered.length, droppedBytes: h.batch.stats.dropped,
      resets: p.flow.stats.resets, since: p.flow.since(), hidden, reveal: { ...f.stats } }));
  });
}

for (const [window, cut] of [['batch', 3], ['parser', 7]]) {
  test(`received mode prefix resumes ${window} bytes without reset before reveal`, { timeout: 5000 }, async t => {
    const output = bytes('\x1b[31m甲界Z\x1b[0m\r\n尾');
    const { f, h, p, delivered, reconnect } = await fixture(t, output);
    send(p, mode); send(p, output.subarray(0, cut)); reconnect();
    assert.equal(since(p), String(offset + cut));
    if (window === 'parser') { p.flushOutbox(); await parsed(p); }
    const previousTimer = h.batch._frame, screenEpoch = p.flow.screenEpoch;
    p.sock.ws.message({ type: 'snapshot', cols: 20, rows: 6, offset: offset + cut,
      end: offset + output.length, prefix: 0, resume: true });
    p.sock.ws.message({ type: 'resize', cols: 20, rows: 8 });
    for (const byte of output.subarray(cut)) send(p, Uint8Array.of(byte));
    const timer = h.batch._frame;
    assert.equal(timer.timer, true); assert.equal(timer.deadline, 100);
    if (window === 'batch') assert.equal(timer, previousTimer);
    h.advance(99); h.frame(); await parsed(p); f.frame();
    assert.equal(p.syncing, true); assert.equal(p.term.rows, 6);
    assert.equal(h.batch.stats.frameFlushes, 0, 'cooling replay does not poll frames');
    assert.equal(p.flow.stats.resets, 0); assert.equal(p.flow.screenEpoch, screenEpoch);
    p.host.offsetWidth = 200; p.host.offsetHeight = 80; p.ensureOpen(); await parsed(p);
    assert.equal(h.timers.has(timer.id), false, 'reveal cancels the retained deadline');
    assert.equal(h.batch.pending, 0); assert.equal(h.batch._frame, null);
    assert.equal(h.batch.stats.dropped, 0); assert.equal(p.syncing, false);
    assert.equal(p.flow.stats.resumes, 1); assert.equal(p.flow.stats.resets, 0);
    assert.equal(p.term.buffer.active.type, 'alternate'); assert.equal(p.term.modes.bracketedPasteMode, true);
    assert.equal(extractText(p.term.buffer.active, p.term.cols), '甲界Z\n尾');
    const line = p.term.buffer.active.getLine(0);
    assert.equal(line.getCell(0).getFgColor(), 1); assert.equal(line.getCell(0).getWidth(), 2);
    assert.equal(line.getCell(1).getWidth(), 0); assert.equal(p.term.rows, 8);
    assert.equal(p.flow.since(), offset + output.length);
    assert.deepEqual(delivered, [...mode, ...output], 'prefix and output reach the parser exactly once; no reset bytes');
    assert.equal(f.stats.styleWrites, 0); assert.equal(f.stats.viewportSyncs, 0);
    const hidden = { ...f.stats }, count = delivered.length;
    f.visible(true); f.frame(); f.aligned();
    assert.equal(f.stats.viewportSyncs, 1); assert.equal(f.stats.renderRows, 1);
    assert.equal(f.viewport._scrollableElement.getScrollDimensions().height, 8 * 18);
    h.advance(1); await parsed(p);
    assert.equal(delivered.length, count); assert.equal(h.batch._frame, null);
    console.log(JSON.stringify({ scenario: 'received-prefix', window, cut,
      retainedDeadline: timer.deadline, deliveredBytes: delivered.length, resets: p.flow.stats.resets,
      resumes: p.flow.stats.resumes, since: p.flow.since(), hidden, reveal: { ...f.stats } }));
  });
}
