// Real LiveSocket / TerminalPane / TermFlow / TermBatch / xterm, with the
// existing controlled socket/DOM harness. No PTY, browser or native UI.
import test from 'node:test';
import assert from 'node:assert/strict';
import { harness } from './support/terminal-geometry-harness.mjs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';
import { extractText } from '../../js/termexport-model.js';

const encode = text => new TextEncoder().encode(text);
const prefix = encode('\x1b[?1049h');
const offset = 16384;
const output = encode('\x1b[31m甲🙂Z\x1b[0m\r\n尾');
const expected = '甲🙂Z\n尾';
const parsed = p => new Promise(resolve => p.term.write('', resolve));
const send = (ws, bytes) => ws.message(bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength));
const since = ws => new URL(ws.url, 'http://fixture.invalid').searchParams.get('since');

function fixture(t) {
  const h = harness({ terminalFactory: () => {
    const term = new Terminal({ cols: 40, rows: 6, allowProposedApi: true });
    term.loadAddon(new Unicode11Addon());
    term.unicode.activeVersion = '11';
    return { term };
  } });
  const p = h.pane();
  p.host.offsetWidth = 400; p.host.offsetHeight = 60;
  t.after(() => {
    p.dispose(); h.close();
    assert.equal(h.batch.pending, 0);
    assert.equal(h.batch.size, 0);
    assert.equal(h.liveSockets.size, 0);
  });
  const snapshot = (ws, { resume = false, start = offset, end = offset + output.length } = {}) => {
    ws.message({ type: 'snapshot', cols: 40, rows: 6, offset: start, end,
      prefix: resume ? 0 : prefix.length, resume, sizes: [] });
  };
  const reconnect = () => {
    p.sock.ws.fail();
    h.advance(p.sock.nextDelay);
    const ws = p.sock.ws;
    assert.ok(ws);
    ws.open();
    return ws;
  };
  return { h, p, snapshot, reconnect };
}

for (const interruptedAgain of [false, true]) {
  test(`disconnect before mode prefix requests fresh replay${interruptedAgain ? ', even after another open without snapshot' : ''}`, { timeout: 5000 }, async t => {
    const { h, p, snapshot, reconnect } = fixture(t);
    const first = p.sock.ws;
    first.open(); snapshot(first);
    await parsed(p); // drain the initial geometry operation, no prefix yet
    let ws = reconnect();
    await parsed(p);
    const requests = [since(ws)];
    if (interruptedAgain) {
      ws = reconnect(); // this connection did not receive a snapshot
      requests.push(since(ws));
    }
    // Mirror ptyd.attach: an in-range since resumes without a mode prefix.
    const resume = since(ws) !== null;
    snapshot(ws, { resume });
    if (!resume) send(ws, prefix);
    for (const byte of output) send(ws, Uint8Array.of(byte));
    await parsed(p); h.frame(); await parsed(p);
    t.diagnostic(JSON.stringify({ prefix: [...prefix], output: [...output], requests,
      buffer: p.term.buffer.active.type, text: extractText(p.term.buffer.active, p.term.cols),
      nextOffset: p.flow.since() }));
    assert.equal(p.term.buffer.active.type, 'alternate', 'mode prefix must not be skipped after disconnect');
    assert.deepEqual(requests, interruptedAgain ? [null, null] : [null]);
    assert.equal(extractText(p.term.buffer.active, p.term.cols), expected);
    assert.equal(p.flow.since(), offset + output.length);
  });
}

for (const cut of [3, 7]) {
  test(`received prefix keeps resume across ${cut === 3 ? 'ANSI' : 'UTF-8'} split, theme and resize`, { timeout: 5000 }, async t => {
    const { h, p, snapshot, reconnect } = fixture(t);
    const first = p.sock.ws, term = p.term;
    first.open(); snapshot(first, { end: offset }); send(first, prefix);
    await parsed(p); h.frame(); await parsed(p);
    send(first, output.subarray(0, cut)); await parsed(p);
    const ws = reconnect();
    assert.equal(since(ws), String(offset + cut));
    p.term.options.theme = { foreground: '#dddddd', background: '#222222' };
    snapshot(ws, { resume: true, start: offset + cut });
    p.host.offsetWidth = 500;
    p.resizeScreen(50, 6);
    // A late message on the disconnected socket must not duplicate bytes.
    send(first, encode('STALE'));
    for (const byte of output.subarray(cut)) send(ws, Uint8Array.of(byte));
    await parsed(p); h.frame(); await parsed(p);
    assert.equal(p.term, term);
    assert.equal(p.term.cols, 50);
    assert.equal(p.term.buffer.active.type, 'alternate');
    assert.equal(extractText(p.term.buffer.active, p.term.cols), expected);
    const line = p.term.buffer.active.getLine(0);
    assert.equal(line.getCell(0).getWidth(), 2);
    assert.equal(line.getCell(2).getWidth(), 2);
    assert.equal(line.getCell(0).getFgColor(), 1);
    assert.equal(p.flow.since(), offset + output.length);
    assert.equal(p.flow.stats.resets, 0);
  });
}

test('received but unparsed prefix stays queued through reconnect', { timeout: 5000 }, async t => {
  const { h, p, snapshot, reconnect } = fixture(t);
  p.host.offsetWidth = 0; // retain the prefix in the production TermBatch
  const first = p.sock.ws;
  first.open(); snapshot(first, { end: offset }); send(first, prefix);
  assert.equal(p.term.buffer.active.type, 'normal');
  assert.ok(h.batch.pending > 0);
  const ws = reconnect();
  assert.equal(since(ws), String(offset));
  snapshot(ws, { resume: true }); send(ws, output);
  p.host.offsetWidth = 400; p.flushOutbox();
  await parsed(p); h.frame(); await parsed(p);
  assert.equal(p.term.buffer.active.type, 'alternate');
  assert.equal(extractText(p.term.buffer.active, p.term.cols), expected);
  assert.equal(p.flow.since(), offset + output.length);
  assert.equal(p.flow.stats.resets, 0);
});
