// Actual TerminalPane/LiveSocket/flow/queue/xterm; controlled delivery, no PTY.
import test from 'node:test';
import assert from 'node:assert/strict';
import { harness } from './support/terminal-geometry-harness.mjs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { FitAddon } from '../../vendor/xterm/addon-fit.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';
import { extractText } from '../../js/termexport-model.js';

const bytes = s => new TextEncoder().encode(s);
const drain = p => new Promise(resolve => p.term.write('', resolve));
const size = (p, cols, rows = 8) => { p.host.offsetWidth = cols * 10; p.host.offsetHeight = rows * 10; };
const grid = p => [p.term.cols, p.term.rows];
const output = p => extractText(p.term.buffer.active, p.term.cols);
const input = '01234567890123456789\r\x1b[2KSTATUS\r\n';
function realTerminal(p) {
  const term = new Terminal({ cols: 20, rows: 8, scrollback: 100, allowProposedApi: true });
  term.loadAddon(new Unicode11Addon()); term.unicode.activeVersion = '11';
  const fit = new FitAddon(); term.loadAddon(fit);
  fit.proposeDimensions = () => ({ cols: p.host.offsetWidth / 10, rows: p.host.offsetHeight / 10 });
  const apply = fit.fit.bind(fit);
  fit.fit = () => {
    const previous = term._core._renderService;
    term._core._renderService = { clear() {}, refreshRows() {} };
    try { apply(); } finally { term._core._renderService = previous; }
  };
  return { term, fit };
}
async function setup(t, alternate = false) {
  const h = harness({ terminalFactory: realTerminal }), p = h.pane();
  t.after(() => { p.dispose(); h.close(); });
  size(p, 20); h.ready(p, { cols: 20, rows: 8 }); await drain(p); h.frame(); await drain(p);
  h.server.set('host-A/pane-A', [20, 8]);
  if (alternate) { p.sock.ws.message(bytes('\x1b[?1049h').buffer); await drain(p); }
  h.wire.length = 0;
  return { h, p };
}
async function request(h, p, cols, rows = 8) {
  size(p, cols, rows); p.refit(); h.frame(); await drain(p);
}

for (const alternate of [false, true]) {
  test(`late old-grid ${alternate ? 'alternate' : 'normal'} output remains at its stream geometry`, { timeout: 3000 }, async t => {
    const { h, p } = await setup(t, alternate);
    await request(h, p, 10);
    const beforeEvent = grid(p);
    p.sock.ws.message(bytes(input).buffer);
    p.sock.ws.message({ type: 'resize', cols: 10, rows: 8 }); await drain(p);
    console.log(JSON.stringify({ alternate, input, hex: Buffer.from(input).toString('hex'), beforeEvent,
      output: output(p), cursor: [p.term.buffer.active.cursorX, p.term.buffer.active.cursorY] }));
    assert.equal(output(p), 'STATUS', 'OLD_GRID_BYTES_MUST_PRECEDE_SERVER_RESIZE');
    assert.deepEqual(beforeEvent, [20, 8]);
    assert.deepEqual(grid(p), [10, 8]);
    assert.deepEqual([p.term.buffer.active.cursorX, p.term.buffer.active.cursorY], [0, 1]);
    assert.equal(p.term.buffer.active.type, alternate ? 'alternate' : 'normal');
    assert.equal(p.flow.stats.resets, 0); assert.equal(h.batch.stats.dropped, 0);
  });
}

test('same-size requests and keys do not wait for a resize event that v1 never sends', { timeout: 3000 }, async t => {
  const { h, p } = await setup(t);
  await request(h, p, 20);
  assert.equal(await p.sendNow(bytes('K')), true);
  assert.deepEqual(h.wire.map(x => x.kind), ['resize', 'ws-input']);
  assert.deepEqual(h.inputs()[0].grid, [20, 8]);
  assert.equal(p.geometry.waiter, null);
});

test('changed-size input follows its request without using incoming resize as a per-request ack', { timeout: 3000 }, async t => {
  const { h, p } = await setup(t);
  size(p, 10);
  const key = p.sendNow(bytes('K')); await drain(p);
  assert.equal(await key, true);
  assert.deepEqual(grid(p), [20, 8], 'parser still owns the inbound old grid');
  assert.deepEqual(h.wire.map(x => x.kind), ['resize', 'ws-input']);
  assert.deepEqual(h.inputs()[0].grid, [10, 8], 'request precedes input on the same outbound stream');
  p.sock.ws.message(bytes(input).buffer);
  p.sock.ws.message({ type: 'resize', cols: 10, rows: 8 });
  p.sock.ws.message(bytes('K').buffer); await drain(p);
  assert.equal(output(p), 'STATUS\nK');
  assert.equal(h.inputs().length, 1);
});

test('successive requests preserve intermediate byte boundaries; a collapsed boundary needs no individual acknowledgements', { timeout: 3000 }, async t => {
  const { h, p } = await setup(t);
  await request(h, p, 10); await request(h, p, 30, 10);
  p.sock.ws.message(bytes(input).buffer);
  p.sock.ws.message({ type: 'resize', cols: 10, rows: 8 });
  p.sock.ws.message(bytes('abcdefghij\r\x1b[2KMIDDLE\r\n').buffer);
  p.sock.ws.message({ type: 'resize', cols: 30, rows: 10 }); await drain(p);
  assert.equal(output(p), 'STATUS\nMIDDLE');
  assert.deepEqual(grid(p), [30, 10]);
  await request(h, p, 12, 6); await request(h, p, 30, 10);
  // ptyd coalesces both requests at an output boundary into the final 30x10.
  p.sock.ws.message({ type: 'resize', cols: 30, rows: 10 }); await drain(p);
  assert.equal(await p.sendNow(bytes('K')), true);
  assert.deepEqual(h.inputs()[0].grid, [30, 10]);
  assert.deepEqual(grid(p), [30, 10]);
  assert.equal(output(p), 'STATUS\nMIDDLE');
});

test('a later remote owner resize requires the next local input to claim its measured size again', { timeout: 3000 }, async t => {
  const { h, p } = await setup(t);
  p.sock.ws.message({ type: 'resize', cols: 12, rows: 6 }); await drain(p);
  h.server.set('host-A/pane-A', [12, 6]);
  const key = p.sendNow(bytes('K')); await drain(p);
  assert.equal(await key, true);
  assert.deepEqual(h.inputs()[0].grid, [20, 8]);
  assert.deepEqual(grid(p), [12, 6], 'only the ordered incoming event may change parser geometry');
});

test('disconnect during resize keeps old-grid bytes for resume and holds user input until snapshot readiness', { timeout: 3000 }, async t => {
  const { h, p } = await setup(t);
  await request(h, p, 10);
  const old = p.sock.ws, stale = old.onmessage;
  old.fail();
  const key = p.sendNow(bytes('K'));
  h.advance(1000); p.sock.ws.open();
  assert.deepEqual(h.inputs(), []);
  const off = p.flow.since(), payload = bytes(input);
  p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols: 20, rows: 8, offset: off, end: off + payload.length,
    prefix: 0, resume: true, sizes: [{ offset: off + payload.length, cols: 10, rows: 8 }] });
  p.sock.ws.message(payload.buffer);
  stale({ data: JSON.stringify({ type: 'resize', cols: 2, rows: 1 }) });
  await drain(p); h.frame(); await drain(p);
  assert.equal(await key, true);
  assert.equal(output(p), 'STATUS'); assert.deepEqual(grid(p), [10, 8]);
  assert.deepEqual(h.inputs().map(x => x.grid), [[10, 8]]);
  assert.equal(p.flow.stats.resets, 0);
});
