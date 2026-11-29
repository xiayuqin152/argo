// Offline regressions from the independent completion review. Real pane/queues/xterm.
import test from 'node:test';
import assert from 'node:assert/strict';
import { harness } from './support/terminal-geometry-harness.mjs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';

const encode = text => new TextEncoder().encode(text);
const size = (p, cols, rows = 8) => { p.host.offsetWidth = cols * 10; p.host.offsetHeight = rows * 10; };
const drain = p => new Promise(resolve => p.term.write('', resolve));
async function settle(h, p) {
  p.flushOutbox(); await drain(p);
  h.frame(); await drain(p);
  h.frame(); await drain(p);
}
function picture(p) {
  const b = p.term.buffer.active;
  return {
    grid: [p.term.cols, p.term.rows], buffer: b.type,
    cursor: [b.cursorX, b.cursorY], base: b.baseY, viewport: b.viewportY,
    lines: Array.from({ length: b.length }, (_, y) => {
      const line = b.getLine(y);
      return { text: line.translateToString(true, 0, p.term.cols), wrapped: line.isWrapped };
    }),
  };
}
function observe(label, p) {
  const screen = picture(p);
  console.log(JSON.stringify({ label, screen }));
  return screen;
}
async function pane(t) {
  const h = harness({ terminalFactory: p => {
    const term = new Terminal({ cols: 20, rows: 8, scrollback: 100, allowProposedApi: true });
    return { term, fit: {
      proposeDimensions: () => ({ cols: p.host.offsetWidth / 10, rows: p.host.offsetHeight / 10 }),
      fit: () => term.resize(p.host.offsetWidth / 10, p.host.offsetHeight / 10),
    } };
  } });
  const p = h.pane();
  t.after(() => { p.dispose(); h.close(); });
  size(p, 20);
  h.ready(p, { cols: 20, rows: 8 });
  await settle(h, p);
  return { h, p };
}
const finish = p => {
  p.sock.ws.message({ type: 'exit', code: 0 });
  p.sock.ws.message({ type: 'output-end', end: p.flow.offset });
};
function reconnect(h, p, snapshot) {
  p.sock.ws.fail();
  h.advance(p.sock.nextDelay);
  p.sock.ws.open();
  p.sock.ws.message({ type: 'snapshot', outputEndSupported: true,
    cols: 20, rows: 8, prefix: 0, sizes: [], ...snapshot });
}

test('C1 completed normal screen is unchanged throughout repeated zero-byte resume', { timeout: 4000 }, async t => {
  const { h, p } = await pane(t);
  p.sock.ws.message(encode('0123456789ABCDEFGHIJ\r\n').buffer);
  finish(p); size(p, 10); await settle(h, p);
  const before = observe('C1 completed at local width', p);
  assert.deepEqual(before.lines.slice(0, 2).map(x => x.text), ['0123456789', 'ABCDEFGHIJ']);
  assert.deepEqual(before.cursor, [0, 2]);
  const samples = [];
  for (let round = 1; round <= 2; round++) {
    const offset = p.flow.since();
    reconnect(h, p, { offset, end: offset, resume: true });
    await settle(h, p);
    samples.push(observe(`C1 resume ${round} before final marker`, p));
    finish(p); await settle(h, p);
    samples.push(observe(`C1 resume ${round} after final marker`, p));
  }
  assert.equal(p.flow.stats.resets, 0);
  assert.equal(h.batch.stats.dropped, 0);
  assert.deepEqual(samples, samples.map(() => before), 'RETAINED_COMPLETED_SCREEN_MUST_NOT_ROUNDTRIP_THROUGH_SERVER_GRID');
});

test('C2 completed alternate screen survives resume and duplicate marker at smaller local rows', { timeout: 4000 }, async t => {
  const { h, p } = await pane(t);
  const text = '\x1b[?1049h' + Array.from({ length: 8 }, (_, i) => `\x1b[${i + 1};1Hrow-${i + 1}-ABCDEFGHIJ`).join('') + '\x1b[8;6H';
  p.sock.ws.message(encode(text).buffer);
  finish(p); size(p, 10, 4); await settle(h, p);
  const before = observe('C2 completed alternate', p);
  assert.equal(before.buffer, 'alternate');
  const offset = p.flow.since();
  reconnect(h, p, { offset, end: offset, resume: true });
  await settle(h, p);
  const during = observe('C2 resume before final marker', p);
  finish(p); await settle(h, p);
  const afterMarker = observe('C2 resume after final marker', p);
  finish(p); await settle(h, p);
  const duplicate = observe('C2 duplicate final marker', p);
  assert.equal(p.flow.stats.resets, 0);
  assert.deepEqual([during, afterMarker, duplicate], [before, before, before], 'ALTERNATE_RETAINED_SCREEN_MUST_BE_IDEMPOTENT');
});

test('C3 zero-F pending parser close then fresh replay rejects old completion and accepts current marker once', { timeout: 4000 }, async t => {
  const { h, p } = await pane(t);
  size(p, 10);
  const stale = p.sock.ws.onmessage;
  finish(p); // empty output, completion still in the real xterm WriteBuffer
  assert.equal(p.flow.ended, false);
  p.sock.ws.fail();
  await settle(h, p);
  assert.deepEqual(picture(p).grid, [20, 8]);
  assert.deepEqual(picture(p).cursor, [0, 0]);
  assert.equal(p.flow.ended, false);
  h.advance(p.sock.nextDelay); p.sock.ws.open();
  p.sock.ws.message({ type: 'snapshot', outputEndSupported: true,
    cols: 20, rows: 8, offset: 0, end: 0, prefix: 0, sizes: [], resume: false });
  stale({ data: JSON.stringify({ type: 'output-end', end: 0 }) });
  await settle(h, p);
  assert.deepEqual(picture(p).grid, [20, 8]);
  assert.equal(p.flow.ended, false);
  finish(p); await settle(h, p);
  const before = observe('C3 fresh zero-F completed', p);
  assert.deepEqual(before.grid, [10, 8]);
  assert.deepEqual(before.cursor, [0, 0]);
  assert.ok(before.lines.every(x => x.text === ''));
  const sends = h.wire.filter(x => x.kind === 'resize').length;
  finish(p); await settle(h, p);
  assert.deepEqual(picture(p), before);
  assert.equal(h.wire.filter(x => x.kind === 'resize').length, sends);
  assert.equal(p.flow.stats.resets, 1);
});

for (const pendingFit of [false, true]) {
  test(`conflicting marker latches failure with ${pendingFit ? 'a queued local fit' : 'completion still unparsed'}`, { timeout: 4000 }, async t => {
    const { h, p } = await pane(t), notices = [];
    p.showBanner = text => { if (text) notices.push(text); };
    p.sock.ws.message(encode('TAIL').buffer);
    finish(p);
    if (pendingFit) {
      await settle(h, p);
      size(p, 10); p.applyMeasuredGrid(); // fit now queued in the real WriteBuffer
    } else size(p, 10);
    const final = p.flow.offset;
    p.sock.ws.message({ type: 'output-end', end: final + 1 });
    finish(p); // a subsequent valid marker must not undo the failure
    await settle(h, p);
    observe('conflicting marker after parser drains', p);
    assert.ok(notices.length > 0);
    assert.equal(p.flow.ended, false, 'INVALID_MARKER_MUST_REVOKE_COMPLETION');
    assert.equal(p.flow.ending, false);
    assert.equal(p.term.cols, 20, 'FAILURE_MUST_REVOKE_QUEUED_LOCAL_FIT');
    assert.equal(p.flow.since(), null, 'a failed delivery requires fresh replay');
    p.sock.ws.fail(); h.advance(p.sock.nextDelay); p.sock.ws.open();
    p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols: 20, rows: 8,
      offset: final, end: final, resume: true, prefix: 0, sizes: [] });
    finish(p); await settle(h, p);
    assert.equal(p.flow.ended, false, 'resume cannot clear a failed screen');
    assert.equal(p.term.cols, 20);
    // Only a fresh authoritative snapshot can start a new completion attempt.
    p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols: 20, rows: 8,
      offset: 0, end: final, resume: false, prefix: 0, sizes: [] });
    p.sock.ws.message(encode('TAIL').buffer); finish(p); await settle(h, p);
    assert.equal(p.flow.ended, true);
    assert.equal(p.term.cols, 10);
  });
}

test('post-final bytes and changed F fail without parsing the tail at the history width', { timeout: 4000 }, async t => {
  const { h, p } = await pane(t), notices = [];
  p.showBanner = text => { if (text) notices.push(text); };
  p.sock.ws.message(encode('DONE\r\n').buffer); finish(p); size(p, 10);
  await settle(h, p);
  const before = picture(p), final = p.flow.offset;
  const tail = encode('01234567890123456789\r\x1b[2KSTATUS\r\n');
  p.sock.ws.message(tail.buffer);
  p.sock.ws.message({ type: 'output-end', end: final + tail.length });
  await settle(h, p);
  assert.ok(notices.length > 0, 'POST_FINAL_BYTES_MUST_FAIL_EXPLICITLY');
  assert.equal(p.flow.ended, false);
  assert.equal(p.flow.offset, final, 'final offset is immutable');
  assert.deepEqual(picture(p), before, 'illegal tail must not corrupt retained cells/cursor');
  size(p, 12); p.applyMeasuredGrid(); await settle(h, p);
  assert.deepEqual(picture(p), before, 'failed completion cannot authorize further local fitting');
});

test('completed resume interrupted before its repeated marker retains cells/cursor and supports warm reveal', { timeout: 4000 }, async t => {
  const { h, p } = await pane(t);
  p.sock.ws.message(encode('0123456789ABCDEFGHIJ\r\n').buffer); finish(p); size(p, 10);
  await settle(h, p);
  const before = picture(p), final = p.flow.offset;
  reconnect(h, p, { offset: final, end: final, resume: true });
  await settle(h, p);
  p.sock.ws.fail(); await settle(h, p);
  assert.deepEqual(picture(p), before, 'COMPLETED_RESUME_MUST_NOT_RESTORE_OLD_GRID');
  assert.equal(p.flow.ended, true);
  size(p, 0);
  h.advance(p.sock.nextDelay); p.sock.ws.open();
  p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols: 20, rows: 8,
    offset: final, end: final, resume: true, prefix: 0, sizes: [] });
  await settle(h, p);
  size(p, 10); p.ensureOpen(); p.claimOnActivity(); await settle(h, p);
  assert.deepEqual(picture(p), before);
  assert.equal(p.flow.stats.resets, 0);
  assert.equal(h.batch.stats.dropped, 0);
});

for (const reason of ['history-unavailable', 'read-failed', 'aborted']) {
  test(`explicit ${reason} before snapshot is visible and cannot turn into successful history`, { timeout: 4000 }, async t => {
    const { h, p } = await pane(t), notices = [];
    p.showBanner = text => { if (text) notices.push(text); };
    p.sock.ws.fail(); h.advance(p.sock.nextDelay); p.sock.ws.open();
    p.sock.ws.message({ type: 'exit', code: 0 });
    p.sock.ws.message({ type: 'output-error', reason });
    size(p, 10); p.refit(); await settle(h, p);
    assert.ok(notices.some(x => /历史|读取|中断/.test(x)), 'UNREPLAYABLE_OR_FAILED_OUTPUT_MUST_BE_VISIBLE');
    assert.equal(p.flow.ended, false);
    assert.equal(p.term.cols, 20, 'missing snapshot plus an error must not choose legacy fitting');
    p.sock.ws.message({ type: 'output-end', end: 0 });
    await settle(h, p);
    assert.equal(p.flow.ended, false);
  });
}

test('ordinary banner updates cannot hide a failed output delivery', { timeout: 4000 }, async t => {
  const { h, p } = await pane(t);
  p.banner = { hidden: true, textContent: '', title: '', classList: { remove() {}, toggle() {} },
    setAttribute() {}, removeAttribute() {} };
  delete p.showBanner; // exercise the production presentation method as well
  p.sock.ws.message({ type: 'output-error', reason: 'history-unavailable' });
  const message = p.banner.textContent;
  assert.match(message, /没有安全回放起点/);
  p.showBanner('进程已退出');
  assert.equal(p.banner.textContent, message);
  p.showBanner(null);
  assert.equal(p.banner.textContent, message);
  p.sock.ws.fail(); h.advance(p.sock.nextDelay); p.sock.ws.open();
  assert.equal(p.banner.textContent, message);
  p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols: 20, rows: 8,
    offset: 0, end: 0, resume: false, prefix: 0, sizes: [] });
  await settle(h, p);
  assert.equal(p.banner.hidden, true, 'fresh replay clears the prior failure notice');
});

for (const change of ['offset', 'end', 'prefix', 'sizes']) {
  test(`completed screen rejects contradictory resume ${change} without a grid round trip`, { timeout: 4000 }, async t => {
    const { h, p } = await pane(t), notices = [];
    p.showBanner = text => { if (text) notices.push(text); };
    p.sock.ws.message(encode('0123456789ABCDEFGHIJ\r\n').buffer); finish(p); size(p, 10);
    await settle(h, p);
    const before = picture(p), final = p.flow.offset;
    const snapshot = { offset: final, end: final, prefix: 0, sizes: [], resume: true };
    if (change === 'offset') snapshot.offset--;
    if (change === 'end') snapshot.end++;
    if (change === 'prefix') snapshot.prefix = 1;
    if (change === 'sizes') snapshot.sizes = [{ offset: final, cols: 30, rows: 8 }];
    reconnect(h, p, snapshot);
    p.sock.ws.message({ type: 'output-end', end: final }); await settle(h, p);
    assert.ok(notices.length > 0);
    assert.equal(p.flow.ended, false);
    assert.deepEqual(picture(p), before);
    assert.equal(p.flow.stats.resets, 0);
  });
}
