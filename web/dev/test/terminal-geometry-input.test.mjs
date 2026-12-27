// Production TerminalPane / LiveSocket / TermFlow with controlled DOM, parser and transport.
// Optional TERMINAL_GEOMETRY_TRACES exports the actual wire for the isolated PTY replay.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { harness } from './support/terminal-geometry-harness.mjs';
import { INPUT_CHUNK, INPUT_HTTP_TIMEOUT_MS } from '../../js/inputbatch.js';

const artifactDir = process.env.TERMINAL_GEOMETRY_TRACES;
const tick = () => new Promise(setImmediate);
const bytes = text => new TextEncoder().encode(text);
function measure(h, p, cols, rows) {
  p.host.offsetWidth = cols * 10; p.host.offsetHeight = rows * 10;
  p.refit(); h.frame(); h.parse();
}
function disconnectAndResize(h, p) {
  p.sock.ws.fail();
  p.host.offsetWidth = 0; p.refit(); h.frame();
  measure(h, p, 120, 40);
}

for (const mode of ['http', 'reconnect']) {
  test(`${mode} entry: hold the key until replay, then resize on that WS before input`, async t => {
    const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p);
    disconnectAndResize(h, p);
    assert.deepEqual([p.term.cols, p.term.rows], [80, 24], 'disconnected measurement does not change the stream grid');
    if (mode === 'reconnect') { h.advance(1000); p.sock.ws.open(); }
    p.userInput('K', true, 'keyboard');
    await tick();
    assert.deepEqual(h.inputs(), [], 'neither HTTP nor an open-but-replaying WS may send K');
    if (mode === 'http') h.advance(1000);
    const ws = p.sock.ws;
    if (ws.readyState === 0) ws.open();
    ws.message({ type: 'snapshot', outputEndSupported: true, cols: 80, rows: 24, offset: 0, end: 3, prefix: 0, resume: true });
    ws.message(bytes('abc').buffer);
    h.frame();
    assert.deepEqual(h.inputs(), [], 'ready waits for the queued parser completion');
    h.parse(); h.frame(); h.parse(); await tick();
    const input = h.inputs().at(-1);
    assert.equal(input.kind, 'ws-input');
    assert.deepEqual(input.grid, [120, 40]);
    const before = h.wire.slice(0, h.wire.indexOf(input)).filter(e => e.kind === 'resize').at(-1);
    assert.deepEqual([before.cols, before.rows, before.connection], [120, 40, input.connection]);
    assert.equal(h.inputs().length, 1);
    assert.equal(p.inputQueue().pending, false);
    assert.deepEqual(h.warnings, []);
    if (artifactDir) fs.writeFileSync(path.join(artifactDir, `trace-after-${mode}.json`), JSON.stringify({
      kind: mode, localGrid: [p.term.cols, p.term.rows], input, wire: h.wire,
    }, null, 2) + '\n');
  });
}

test('latest disconnected resize wins; hidden replay waits for reveal without claiming a hidden grid', async t => {
  const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p); disconnectAndResize(h, p);
  const key = p.sendNow(bytes('K'));
  measure(h, p, 140, 50);
  p.host.offsetWidth = 0; p.refit(); h.frame();
  const count = h.wire.length;
  h.advance(1000); h.ready(p, { resume: true }); await tick();
  assert.equal(h.wire.length, count, 'a hidden view does not resize the PTY');
  measure(h, p, 140, 50);
  assert.equal(await key, true);
  assert.deepEqual(h.inputs().map(x => x.grid), [[140, 50]]);
  p.claimOnActivity(); p.claimOnActivity(); p.refit(); p.refit(); h.frame(); await tick();
  assert.equal(h.inputs().length, 1, 'duplicate resize/refit cannot replay a key');
  assert.equal(h.wire.filter(x => x.kind === 'resize').slice(1).every(x => x.cols === 140 && x.rows === 50), true);
});

for (const duringFit of [false, true]) {
  test(`a visible split that shrinks past its last row accepts broadcast input ${duringFit ? 'during' : 'after'} a fit`, async t => {
    const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p);
    p.host.offsetHeight = 10;
    p.applyMeasuredGrid();
    // The tab still includes this pane, but the split is now header-only.
    if (!duringFit) {
      p.host.offsetHeight = 0;
      h.parse();
    }
    const input = p.sendNow(bytes('two lines\r\n'));
    p.host.offsetHeight = 0;
    h.parse(); await tick();
    assert.deepEqual(h.inputs().map(x => [x.text, x.grid]), [['two lines\r\n', [80, 24]]]);
    assert.equal(await input, true);
    measure(h, p, 60, 15);
    assert.equal(await p.sendNow(bytes('K')), true);
    assert.deepEqual(h.inputs().map(x => x.grid), [[80, 24], [60, 15]]);
  });
}

test('old parser ready, socket resize and close cannot release the next generation or another host', async t => {
  const h = harness(), a = h.pane('same', 'host-A'), b = h.pane('same', 'host-B'); t.after(() => h.close());
  const old = h.ready(a); h.ready(b);
  const staleClose = old.onclose, staleMessage = old.onmessage;
  old.message({ type: 'snapshot', outputEndSupported: true, cols: 80, rows: 24, offset: 0, end: 0, prefix: 0, resume: true });
  h.frame(); // ready is now queued in xterm, not yet called
  old.fail(); a.host.offsetWidth = 1200; a.host.offsetHeight = 400;
  a.refit(); h.frame();
  const key = a.sendNow(bytes('A'));
  h.advance(1000); a.sock.ws.open();
  h.parse(); staleClose({ code: 1006 });
  staleMessage({ data: JSON.stringify({ type: 'resize', cols: 2, rows: 1 }) });
  staleMessage({ data: bytes('STALE').buffer });
  await tick();
  assert.equal(a.syncing, true); assert.deepEqual(h.inputs(), []);
  assert.equal(await b.sendNow(bytes('B')), true);
  h.ready(a, { resume: true }); assert.equal(await key, true);
  assert.deepEqual(h.inputs().map(x => [x.host, x.id, x.text, x.grid]), [
    ['host-B', 'same', 'B', [80, 24]], ['host-A', 'same', 'A', [120, 40]],
  ]);
  assert.equal(a.term.parsed.some(x => x.text.includes('STALE')), false);
  for (let i = 0; i < 20; i++) { a.connect(); a.ensureOpen(); b.connect(); }
  assert.equal(h.made.length, 3); assert.equal(h.liveSockets.size, 2);
});

for (const change of ['resize', 'reconnect']) {
  test(`recheck ${change} between resize wakeup and queued input continuation`, async t => {
    const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p); disconnectAndResize(h, p);
    const key = p.sendNow(bytes('K'));
    h.advance(1000); h.ready(p, { resume: true });
    if (change === 'resize') measure(h, p, 140, 50);
    else { p.sock.ws.fail(); p.sock.wake(); p.sock.ws.open(); }
    await tick();
    if (change === 'reconnect') {
      assert.deepEqual(h.inputs(), []);
      h.ready(p, { resume: true });
    }
    assert.equal(await key, true);
    assert.deepEqual(h.inputs().map(x => x.grid), [change === 'resize' ? [140, 50] : [120, 40]]);
    assert.equal(h.inputs()[0].connection, h.made.at(-1).connection);
  });
}

test('known unchanged geometry retains HTTP fallback, including accepted input after disposal', async t => {
  const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p); p.sock.ws.fail();
  assert.equal(await p.sendNow(bytes('K')), true);
  assert.equal(h.inputs()[0].kind, 'http-input'); assert.deepEqual(h.inputs()[0].grid, [80, 24]);
  let release; h.httpHook = () => new Promise(resolve => { release = resolve; });
  const first = p.sendNow(bytes('A')), next = p.sendNow(bytes('B'));
  p.dispose(); h.httpHook = null; release();
  assert.deepEqual(await Promise.all([first, next]), [true, true]);
  assert.equal(h.inputs().map(x => x.text).join(''), 'KAB');
});

for (const stop of ['timeout', 'dispose', 'release', 'paste-timeout']) {
  test(`${stop}: geometry wait settles with the existing notice and no late input`, async t => {
    const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p); disconnectAndResize(h, p);
    const text = stop === 'paste-timeout' ? '\x1b[200~' + 'p'.repeat(INPUT_CHUNK + 1) + '\x1b[201~' : 'K';
    const pending = p.sendNow(bytes(text));
    const g = p.geometry;
    const closed = stop === 'dispose' || stop === 'release';
    if (closed) p[stop](); else h.advance(INPUT_HTTP_TIMEOUT_MS);
    assert.equal(await pending, false);
    assert.equal(g.waiter, null); assert.equal(p.inputQueue().pending, false);
    assert.deepEqual(h.inputs(), []);
    assert.equal(h.warnings.length, 1);
    assert.match(h.warnings[0], closed ? /连接中断/ : /超时/);
    if (!closed) {
      h.ready(p, { resume: true }); await tick();
      assert.deepEqual(h.inputs(), [], 'expired bytes never reappear');
      assert.equal(await p.sendNow(bytes('N')), true);
      assert.deepEqual(h.inputs().map(x => [x.text, x.grid]), [['N', [120, 40]]]);
    }
  });
}

test('automatic HTTP/WS replies bypass geometry waits while keeping their own order and user=false', async t => {
  const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p); p.sock.ws.fail();
  let release; h.httpHook = ({ user }) => user === false ? new Promise(resolve => { release = resolve; }) : undefined;
  const reply1 = p.sendNow(bytes('DA'), false);
  measure(h, p, 120, 40);
  const key = p.sendNow(bytes('K'));
  h.advance(1000); p.sock.ws.open();
  const reply2 = p.sendNow(bytes('DSR'), false);
  h.httpHook = null; release();
  assert.deepEqual(await Promise.all([reply1, reply2]), [true, true]);
  assert.deepEqual(h.inputs().map(x => [x.kind, x.text, x.user]), [['http-input', 'DA', false], ['ws-input', 'DSR', false]]);
  assert.equal(p.syncing, true);
  h.ready(p, { resume: true }); assert.equal(await key, true);
  assert.deepEqual(h.inputs().at(-1).grid, [120, 40]);
  assert.equal(h.inputs().at(-1).user, true);
});

test('split bracketed paste and following key retain one user FIFO behind geometry', async t => {
  const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p); disconnectAndResize(h, p);
  const text = '\x1b[200~' + '中'.repeat(INPUT_CHUNK) + '\x1b[201~';
  const paste = p.sendNow(bytes(text)), key = p.sendNow(bytes('K'));
  assert.equal(await p.sendNow(bytes('DA'), false), true);
  h.advance(1000); h.ready(p, { resume: true });
  assert.deepEqual(await Promise.all([paste, key]), [true, true]);
  const user = h.inputs().filter(x => x.user);
  assert.equal(user.map(x => x.text).join(''), text + 'K');
  assert.equal(user.every(x => x.kind === 'ws-input' && x.grid[0] === 120 && x.grid[1] === 40), true);
  assert.deepEqual(h.warnings, []);
});

test('returning to an old reported grid cannot bypass a newer unconfirmed resize', async t => {
  const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p);
  measure(h, p, 120, 40); // send succeeded, daemon report has not arrived
  p.sock.ws.fail(); measure(h, p, 80, 24);
  const key = p.sendNow(bytes('K')); await tick();
  assert.deepEqual(h.inputs(), [], 'the earlier 80x24 report predates the successful 120x40 send');
  h.advance(1000); h.ready(p, { cols: 120, rows: 40, resume: true });
  assert.equal(await key, true);
  assert.deepEqual(h.inputs().map(x => [x.kind, x.grid]), [['ws-input', [80, 24]]]);
});

test('a daemon-confirmed resize keeps the existing HTTP fallback available', async t => {
  const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p); measure(h, p, 120, 40);
  p.sock.ws.message({ type: 'resize', cols: 120, rows: 40 }); h.frame(); h.parse();
  p.sock.ws.fail();
  assert.equal(await p.sendNow(bytes('K')), true);
  assert.deepEqual(h.inputs().map(x => [x.kind, x.grid]), [['http-input', [120, 40]]]);
});

test('queued explicit HTTP write keeps its place between keys waiting for geometry', async t => {
  const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p); disconnectAndResize(h, p);
  const first = p.sendNow(bytes('K'));
  const write = p.inputQueue().run(async signal => {
    assert.equal(signal.aborted, false);
    h.wire.push({ kind: 'explicit-http-write', text: 'image path' });
    return true;
  });
  const next = p.sendNow(bytes('Z'));
  h.advance(1000); h.ready(p, { resume: true });
  assert.deepEqual(await Promise.all([first, write, next]), [true, true, true]);
  assert.deepEqual(h.wire.filter(x => x.text).map(x => x.text), ['K', 'image path', 'Z']);
});
