// Output completion with the retained-pane cadence and switch diagnostics.
// Production pane/flow/batch/xterm; transport, layout and clock are offline.
import test from 'node:test';
import assert from 'node:assert/strict';
import { harness } from './support/terminal-geometry-harness.mjs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';

const bytes = text => new TextEncoder().encode(text);
const send = (p, text) => p.sock.ws.message(bytes(text).buffer);
const size = (p, cols, rows = 8) => { p.host.offsetWidth = cols * 10; p.host.offsetHeight = rows * 10; };
const parsed = p => new Promise(resolve => p.term.write('', resolve));
const end = p => p.sock.ws.message({ type: 'output-end', end: p.flow.offset });
async function settle(h, p) {
  p.flushOutbox(); await parsed(p);
  h.frame(); await parsed(p);
  h.frame(); await parsed(p);
}
function picture(p) {
  const b = p.term.buffer.active;
  return { grid: [p.term.cols, p.term.rows], buffer: b.type, cursor: [b.cursorX, b.cursorY],
    lines: Array.from({ length: b.length }, (_, y) => b.getLine(y).translateToString(true, 0, p.term.cols)),
    cells: Array.from({ length: b.length }, (_, y) => Array.from({ length: p.term.cols }, (_, x) => {
      const cell = b.getLine(y).getCell(x);
      return [cell.getChars(), cell.getWidth(), cell.getFgColor(), cell.getBgColor()];
    })) };
}
async function fixture(t) {
  const h = harness({ terminalFactory: p => {
    const term = new Terminal({ cols: 20, rows: 8, allowProposedApi: true });
    return { term, fit: { proposeDimensions: () => ({ cols: p.host.offsetWidth / 10, rows: p.host.offsetHeight / 10 }),
      fit: () => term.resize(p.host.offsetWidth / 10, p.host.offsetHeight / 10) } };
  } }), p = h.pane();
  p.ws = 'ws'; p.el.offsetParent = {};
  t.after(() => { p.dispose(); h.close(); assert.equal(h.batch.pending, 0); assert.equal(h.liveSockets.size, 0); });
  size(p, 20); h.ready(p, { cols: 20, rows: 8 }); await settle(h, p);
  return { h, p };
}
function reveal(h, p) {
  const r = h.switchTimings.begin(p);
  h.switchTimings.mark(r, 'revealMs');
  p.ensureOpen(); p.applyMeasuredGrid();
}
function resume(h, p, m) {
  p.sock.ws?.fail(); assert.equal(p.sock.retry(), true); p.sock.ws.open();
  p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols: 20, rows: 8,
    prefix: 0, sizes: [], ...m });
}

test('ordered switch diagnostics do not certify a grid before its server boundary', { timeout: 4000 }, async t => {
  const { h, p } = await fixture(t);
  size(p, 10); reveal(h, p); await settle(h, p);
  assert.equal(p.term.cols, 20);
  const timing = h.switchTimings.read(p);
  assert.equal(timing.status, 'partial', 'OUTBOUND_RESIZE_IS_NOT_A_PARSED_GRID');
  assert.equal(timing.reason, 'server-grid-pending');
  assert.equal(timing.outputParsedMs, 0);
  assert.deepEqual([timing.gridMs, timing.nextFrameMs], [null, null]);
  send(p, '01234567890123456789\r\x1b[2KSTATUS\r\n');
  p.sock.ws.message({ type: 'resize', cols: 10, rows: 8 }); await settle(h, p);
  assert.deepEqual(picture(p).cursor, [0, 1]);
  assert.equal(picture(p).lines[0], 'STATUS');
  assert.equal(h.switchTimings.read(p).gridMs, null, 'a late event must not invent a completed switch observation');
});

for (const alternate of [false, true]) test(`cooled ${alternate ? 'alternate' : 'normal'} completion keeps its warm resume screen and fresh rebuild`, { timeout: 5000 }, async t => {
  const { h, p } = await fixture(t), term = p.term, socket = p.sock;
  const text = alternate
    ? '\x1b[?1049h' + Array.from({ length: 8 }, (_, i) => `\x1b[${i + 1};1Hrow-${i + 1}-ABCDEFGHIJ`).join('') + '\x1b[8;6H'
    : '0123456789ABCDEFGHIJ\r\n';
  size(p, 0); send(p, text); p.sock.ws.message({ type: 'exit', code: 0 }); end(p);
  const timer = h.batch._frame;
  assert.equal(timer.timer, true); assert.equal(timer.deadline, 100);
  h.advance(99); await parsed(p);
  assert.equal(p.flow.ended, false); assert.equal(p.info.alive, false);
  assert.equal(p.term.cols, 20, 'exit and a cooling batch cannot certify completion');
  size(p, 10, alternate ? 4 : 8); reveal(h, p); await settle(h, p);
  assert.equal(h.timers.has(timer.id), false);
  assert.equal(p.flow.ended, true);
  const before = picture(p), final = p.flow.offset;
  assert.deepEqual(before.grid, [10, alternate ? 4 : 8]);
  if (!alternate) {
    assert.deepEqual(before.lines.slice(0, 2), ['0123456789', 'ABCDEFGHIJ']);
    assert.deepEqual(before.cursor, [0, 2]);
  }
  let fences = 0;
  const op = p.writeOp.bind(p);
  p.writeOp = (...args) => { fences++; return op(...args); };
  reveal(h, p); await settle(h, p);
  assert.equal(fences, 0, 'settled warm history needs no empty parser fence');
  const warmFences = fences;
  assert.equal(h.switchTimings.read(p).reason, 'same-grid-no-fence');
  resume(h, p, { offset: final, end: final, resume: true }); await settle(h, p);
  assert.deepEqual(picture(p), before, 'completed resume must never restore the recorded server grid');
  p.sock.ws.fail(); await settle(h, p);
  assert.deepEqual(picture(p), before, 'closing before a duplicate marker retains screen completion');
  assert.equal(p.flow.ended, true);
  assert.equal(p.flow.stats.resets, 0); assert.equal(h.batch.stats.dropped, 0);
  assert.equal(p.term, term); assert.equal(p.sock, socket);
  // A fresh replay rebuilds from its stream geometry and needs a new F.
  assert.equal(p.sock.retry(), true); p.sock.ws.open();
  p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols: 20, rows: 8,
    offset: 0, end: final, prefix: 0, sizes: [], resume: false });
  await settle(h, p);
  assert.equal(p.flow.ended, false); assert.deepEqual(picture(p).grid, [20, 8]);
  send(p, text); await settle(h, p);
  assert.equal(p.term.cols, 20, 'fresh bytes alone cannot authorize local history reflow');
  end(p); await settle(h, p);
  assert.deepEqual(picture(p), before); assert.equal(p.flow.stats.resets, 1);
  const { cells, ...screen } = before;
  t.diagnostic(JSON.stringify({ alternate, final, screen, warmFences }));
});

test('warm switch failure cancels queued fitting and cannot complete its diagnostic', { timeout: 4000 }, async t => {
  const { h, p } = await fixture(t);
  send(p, 'DONE\r\n'); end(p); await settle(h, p);
  const before = picture(p), final = p.flow.offset;
  size(p, 10); reveal(h, p);
  p.sock.ws.message({ type: 'output-end', end: final + 1 });
  end(p); await settle(h, p);
  assert.equal(p.flow.outputFailure, 'invalid-boundary'); assert.equal(p.flow.ended, false);
  assert.deepEqual(picture(p), before);
  const timing = h.switchTimings.read(p);
  assert.equal(timing.status, 'partial', 'FAILED_OUTPUT_CANNOT_CERTIFY_A_FITTED_GRID');
  assert.equal(timing.reason, 'output-failed');
  assert.deepEqual([timing.gridMs, timing.nextFrameMs], [null, null]);
  resume(h, p, { offset: final, end: final, resume: true }); end(p); await settle(h, p);
  assert.equal(p.flow.since(), null); assert.equal(p.flow.ended, false);
  assert.deepEqual(picture(p), before);
});

test('supported prefix loss still requires fresh replay and revokes the old completion callback', { timeout: 4000 }, async t => {
  const { h, p } = await fixture(t);
  size(p, 0);
  p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols: 20, rows: 8,
    offset: 100, end: 104, prefix: 5, sizes: [], resume: false });
  send(p, '\x1b[');
  p.sock.ws.fail(); assert.equal(p.flow.since(), null);
  assert.equal(p.sock.retry(), true); p.sock.ws.open(); p.sock.ws.fail();
  assert.equal(p.flow.since(), null, 'an empty open/close must not make the incomplete prefix resumable');
  assert.equal(p.sock.retry(), true); p.sock.ws.open();
  p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols: 20, rows: 8,
    offset: 0, end: 6, prefix: 0, sizes: [], resume: false });
  send(p, 'DONE\r\n'); end(p);
  assert.equal(p.flow.ending, true); p.sock.ws.fail();
  assert.equal(p.flow.ending, false);
  size(p, 10); await settle(h, p);
  assert.equal(p.flow.ended, false); assert.equal(p.term.cols, 20);
  resume(h, p, { offset: 6, end: 6, resume: true }); end(p); await settle(h, p);
  assert.equal(p.flow.ended, true); assert.equal(p.term.cols, 10);
  assert.equal(picture(p).lines[0], 'DONE'); assert.deepEqual(picture(p).cursor, [0, 1]);
});
