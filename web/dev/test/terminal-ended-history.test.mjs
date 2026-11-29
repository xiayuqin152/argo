// End-of-stream history uses the actual pane, queues and vendored xterm.
// Transport, visibility and parser scheduling are offline; no PTY or browser.
import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { harness } from './support/terminal-geometry-harness.mjs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { extractText } from '../../js/termexport-model.js';

const bytes = text => new TextEncoder().encode(text);
const size = (p, cols, rows = 8) => { p.host.offsetWidth = cols * 10; p.host.offsetHeight = rows * 10; };
const drain = p => new Promise(resolve => p.term.write('', resolve));
const grid = p => [p.term.cols, p.term.rows];
const cursor = p => [p.term.buffer.active.cursorX, p.term.buffer.active.cursorY];
const output = p => extractText(p.term.buffer.active, p.term.cols);
const exit = p => p.sock.ws.message({ type: 'exit', code: 0 });
const complete = p => p.sock.ws.message({ type: 'output-end', end: p.flow.offset });
const end = p => { exit(p); complete(p); };
const oldGrid = '01234567890123456789\r\x1b[2KSTATUS\r\n';
const history = '0123456789ABCDEFGHIJ\r\n';

function realTerminal(p) {
  const term = new Terminal({ cols: 20, rows: 8, scrollback: 100, allowProposedApi: true });
  return { term, fit: { proposeDimensions: () => ({ cols: p.host.offsetWidth / 10, rows: p.host.offsetHeight / 10 }),
    fit: () => term.resize(p.host.offsetWidth / 10, p.host.offsetHeight / 10) } };
}
async function settled(h, p) {
  p.flushOutbox(); await drain(p);
  h.frame(); await drain(p);
}
async function real(t, ready = true) {
  const h = harness({ terminalFactory: realTerminal }), p = h.pane();
  t.after(() => { p.dispose(); h.close(); });
  size(p, 20);
  if (ready) { h.ready(p, { cols: 20, rows: 8 }); await settled(h, p); }
  h.wire.length = 0;
  return { h, p };
}
function fake(t) {
  const h = harness(), p = h.pane();
  t.after(() => { p.dispose(); h.close(); });
  h.ready(p); h.wire.length = 0;
  return { h, p };
}
function assertHistory(p) {
  const observed = { grid: grid(p), lines: [0, 1].map(n => p.term.buffer.normal.getLine(n).translateToString(true)), cursor: cursor(p) };
  console.log(JSON.stringify({ endedHistory: observed }));
  assert.deepEqual(observed.grid, [10, 8], 'ENDED_HISTORY_MUST_FIT_AFTER_STREAM_END');
  assert.deepEqual(observed.lines, ['0123456789', 'ABCDEFGHIJ']);
  assert.deepEqual(observed.cursor, [0, 2]);
}

test('ended 20-to-10 history reflows cells and cursor after output-end', { timeout: 3000 }, async t => {
  const { h, p } = await real(t), term = p.term, socket = p.sock;
  p.sock.ws.message(bytes(history).buffer); await drain(p);
  end(p); await settled(h, p);
  size(p, 10); p.refit(); h.frame(); await drain(p);
  assertHistory(p);
  assert.equal(p.term, term); assert.equal(p.sock, socket);
  assert.equal(h.made.length, 1); assert.equal(p.flow.stats.resets, 0); assert.equal(h.batch.stats.dropped, 0);
});

test('early ended metadata cannot reflow late old-grid output before output-end', { timeout: 3000 }, async t => {
  const { h, p } = await real(t);
  p.info.alive = false;
  size(p, 10); p.applyMeasuredGrid(); await drain(p);
  assert.deepEqual(grid(p), [20, 8]);
  p.sock.ws.message(bytes(oldGrid).buffer); await drain(p);
  assert.equal(output(p), 'STATUS'); assert.deepEqual(cursor(p), [0, 1]);
  assert.deepEqual(grid(p), [20, 8]);
  end(p); await settled(h, p);
  assert.deepEqual(grid(p), [10, 8]);
  assert.equal(output(p), 'STATUS'); assert.deepEqual(cursor(p), [0, 1]);
});

for (const queue of ['WriteBuffer', 'TermBatch']) {
  test(`output-end waits for the final old-grid output still in ${queue}`, { timeout: 3000 }, async t => {
    const { h, p } = await real(t);
    if (queue === 'TermBatch') size(p, 0);
    p.sock.ws.message(bytes(oldGrid).buffer);
    end(p);
    assert.deepEqual(grid(p), [20, 8], 'output-end receipt is not parser completion');
    if (queue === 'TermBatch') assert.ok(h.batch.pending > 0);
    size(p, 10); p.ensureOpen(); p.applyMeasuredGrid();
    await settled(h, p);
    assert.deepEqual(grid(p), [10, 8]);
    assert.equal(output(p), 'STATUS'); assert.deepEqual(cursor(p), [0, 1]);
    assert.equal(h.batch.pending, 0); assert.equal(h.batch.stats.dropped, 0);
  });
}

test('ended snapshot drains split replay and its resize history before fitting', { timeout: 3000 }, async t => {
  const { h, p } = await real(t, false), seen = [], resize = p.term.resize.bind(p.term);
  p.term.resize = (cols, rows) => { seen.push(cols); resize(cols, rows); };
  const first = bytes(oldGrid), last = bytes('abcdefghijkl\r\x1b[2KTAIL\r\n');
  p.info.alive = false; size(p, 10);
  h.ready(p, { cols: 20, rows: 8, end: first.length + last.length, sizes: [{ offset: first.length, cols: 12, rows: 8 }] });
  p.sock.ws.message(first.slice(0, 7).buffer);
  p.refit(); h.frame(); await drain(p);
  assert.equal(p.syncing, true); assert.deepEqual(grid(p), [20, 8]);
  assert.equal(output(p), ''); // this replay segment has not reached its boundary
  p.sock.ws.message(first.slice(7).buffer);
  p.sock.ws.message(last.buffer);
  end(p);
  await settled(h, p);
  assert.deepEqual(seen, [20, 12, 10]);
  assert.equal(output(p), 'STATUS\nTAIL'); assert.deepEqual(cursor(p), [0, 2]);
  assert.equal(h.batch.stats.dropped, 0); assert.equal(p.flow.stats.resets, 0);
});

test('output-end stays behind queued resize and the bytes on both sides', t => {
  const { h, p } = fake(t), seen = [], resize = p.term.resize.bind(p.term);
  p.term.resize = (cols, rows) => { seen.push({ cols, parsed: p.term.parsed.map(x => ({ ...x })) }); resize(cols, rows); };
  p.sock.ws.message(bytes('BEFORE').buffer);
  p.sock.ws.message({ type: 'resize', cols: 60, rows: 24 });
  p.sock.ws.message(bytes('AFTER').buffer);
  end(p); size(p, 40, 24); p.applyMeasuredGrid();
  assert.equal(p.term.cols, 80);
  h.parse(); h.frame(); h.parse();
  const parsed = [{ text: 'BEFORE', grid: [80, 24] }, { text: 'AFTER', grid: [60, 24] }];
  assert.deepEqual(p.term.parsed, parsed);
  assert.equal(p.term.cols, 40);
  assert.deepEqual(seen.find(x => x.cols === 60).parsed, parsed.slice(0, 1));
  assert.deepEqual(seen.find(x => x.cols === 40).parsed, parsed);
});

test('warm reveal fits ended history even when an earlier request already claimed the wanted size', { timeout: 3000 }, async t => {
  const { h, p } = await real(t), term = p.term, socket = p.sock;
  size(p, 10); p.applyMeasuredGrid(); await drain(p); // no v1 resize event arrives
  size(p, 0);
  p.sock.ws.message(bytes(history).buffer); end(p);
  await settled(h, p);
  assert.deepEqual(grid(p), [20, 8]);
  size(p, 10); p.ensureOpen(); p.claimOnActivity(); await drain(p);
  assertHistory(p);
  assert.equal(p.term, term); assert.equal(p.sock, socket); assert.equal(h.made.length, 1);
  assert.equal(p.flow.stats.resets, 0); assert.equal(h.batch.stats.dropped, 0);
});

for (const resume of [true, false]) {
  test(`${resume ? 'resume retains' : 'fresh snapshot discards'} old resize but never reuses a queued old output-end`, t => {
    const { h, p } = fake(t), old = p.sock.ws, stale = old.onmessage;
    p.sock.ws.message({ type: 'resize', cols: 60, rows: 24 });
    if (resume) p.sock.ws.message(bytes('OLD').buffer);
    end(p); old.fail(); size(p, 40, 24);
    h.advance(1000); p.sock.ws.open();
    const offset = resume ? p.flow.since() : 100, cols = resume ? 60 : 50;
    p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols, rows: 24, offset, end: offset + (resume ? 0 : 3), prefix: 0, sizes: [], resume });
    if (!resume) p.sock.ws.message(bytes('NEW').buffer);
    stale({ data: JSON.stringify({ type: 'output-end', end: offset }) });
    h.parse(); h.frame(); h.parse();
    assert.equal(p.term.cols, cols, 'a new stream needs its own ordered output-end');
    // This queue fixture records writes, including the performance branch's
    // parser-ordered CAN/RIS reset. Real xterm consumes those control bytes.
    assert.deepEqual(p.term.parsed, resume ? [{ text: 'OLD', grid: [60, 24] }]
      : [{ text: '\x18\x1bc', grid: [80, 24] }, { text: 'NEW', grid: [50, 24] }]);
    end(p); h.parse(); h.frame(); h.parse();
    assert.equal(p.term.cols, 40);
    assert.equal(p.flow.stats.resets, resume ? 0 : 1);
    assert.equal(h.made.length, 2);
  });

  test(`${resume ? 'resume preserves completed geometry' : 'fresh replay restores stream geometry'} after history was locally reflowed`, { timeout: 3000 }, async t => {
    const { h, p } = await real(t), term = p.term;
    p.sock.ws.message(bytes(history).buffer); end(p); size(p, 10); await settled(h, p);
    assertHistory(p);
    p.sock.ws.fail(); h.advance(1000); p.sock.ws.open();
    const offset = resume ? p.flow.since() : 0;
    p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols: 20, rows: 8, offset, end: resume ? offset : bytes(history).length, prefix: 0, sizes: [], resume });
    if (!resume) p.sock.ws.message(bytes(history).buffer);
    await settled(h, p);
    assert.deepEqual(grid(p), [resume ? 10 : 20, 8], 'only fresh replay rebuilds at the recorded stream geometry');
    assert.equal(p.flow.ended, resume, 'completed screen survives a matching empty resume');
    end(p); await settled(h, p);
    assertHistory(p);
    assert.equal(p.term, term); assert.equal(h.made.length, 2);
    assert.equal(p.flow.stats.resets, resume ? 0 : 1);
  });
}

test('automatic replies bypass the output-end/geometry fence; human input keeps request-before-input order', async t => {
  const { h, p } = fake(t);
  p.sock.ws.message(bytes('TAIL').buffer); end(p); size(p, 40, 24);
  const key = p.sendNow(bytes('K'));
  assert.equal(await p.sendNow(bytes('DA'), false), true);
  assert.deepEqual(h.inputs().map(x => [x.text, x.user]), [['DA', false]]);
  h.parse(); assert.equal(await key, true);
  assert.deepEqual(h.inputs().map(x => [x.text, x.user]), [['DA', false], ['K', true]]);
  const input = h.inputs().at(-1), request = h.wire.filter(x => x.kind === 'resize').at(-1);
  assert.ok(h.wire.indexOf(request) < h.wire.indexOf(input));
  assert.equal(request.connection, input.connection); assert.equal(p.geometry.waiter, null);
});

test('release invalidates a queued output-end without fitting the revived terminal', t => {
  const { h, p } = fake(t);
  end(p); p.release(); p.revive(); p.opened = true;
  size(p, 40, 24); h.ready(p);
  h.parse(); h.frame(); h.parse();
  assert.equal(p.term.cols, 80);
  assert.equal(h.made.length, 2); assert.equal(h.made[0].closes, 1);
});

test('exit followed by a delayed PTY tail stays ordered until actual output-end', { timeout: 3000 }, async t => {
  const { h, p } = await real(t);
  exit(p); await settled(h, p);
  assert.equal(p.info.alive, false);
  size(p, 10); p.refit(); h.frame(); await drain(p);
  assert.deepEqual(grid(p), [20, 8], 'process exit is not output completion');
  p.sock.ws.message(bytes(oldGrid).buffer); await settled(h, p);
  assert.equal(output(p), 'STATUS', 'V1_EXIT_IS_NOT_PTY_READ_EOF');
  assert.deepEqual(cursor(p), [0, 1]); assert.deepEqual(grid(p), [20, 8]);
  complete(p); await settled(h, p);
  assert.deepEqual(grid(p), [10, 8]); assert.equal(output(p), 'STATUS');
  assert.deepEqual(cursor(p), [0, 1]);
});

test('invalid output-end requires fresh replay before a valid final marker can authorize fitting', t => {
  const { h, p } = fake(t), notices = [];
  p.showBanner = text => notices.push(text);
  size(p, 40, 24);
  p.sock.ws.message(bytes('TAIL').buffer); exit(p);
  p.sock.ws.message({ type: 'output-end', end: p.flow.offset + 1 });
  h.parse(); h.frame(); h.parse();
  assert.equal(p.term.cols, 80); assert.equal(notices.length, 1);
  complete(p); h.parse(); h.frame(); h.parse();
  assert.equal(p.term.cols, 80, 'a later valid marker cannot undo the failure');
  h.ready(p, { cols: 80, rows: 24, offset: 0, end: 4 });
  p.sock.ws.message(bytes('TAIL').buffer);
  h.wire.length = 0;
  complete(p); complete(p);
  assert.equal(p.term.cols, 80);
  h.parse(); h.frame(); h.parse();
  assert.equal(p.term.cols, 40);
  assert.equal(h.wire.filter(x => x.kind === 'resize').length, 1);
});

test('a final marker cannot bypass an incomplete snapshot replay or recover without fresh replay', { timeout: 3000 }, async t => {
  const { h, p } = await real(t, false), notices = [];
  p.showBanner = text => { if (text) notices.push(text); }; size(p, 10);
  h.ready(p, { cols: 20, rows: 8, end: bytes(history).length });
  p.sock.ws.message(bytes(history.slice(0, 5)).buffer);
  complete(p); await settled(h, p);
  assert.deepEqual(grid(p), [20, 8]); assert.equal(notices.length, 1);
  p.sock.ws.message(bytes(history.slice(5)).buffer); end(p); await settled(h, p);
  assert.deepEqual(grid(p), [20, 8]); assert.equal(p.flow.ended, false);
  h.ready(p, { cols: 20, rows: 8, end: bytes(history).length });
  p.sock.ws.message(bytes(history).buffer); end(p); await settled(h, p);
  assertHistory(p);
});

test('gap invalidates the byte cursor; a negative final offset cannot authorize history fitting', t => {
  const { h, p } = fake(t), notices = [];
  p.showBanner = text => notices.push(text); size(p, 40, 24);
  p.sock.ws.message({ type: 'gap', dropped: 1 });
  p.sock.ws.message({ type: 'output-end', end: -1 });
  h.parse(); h.frame(); h.parse();
  assert.equal(p.flow.ended, false); assert.equal(p.term.cols, 80); assert.equal(notices.length, 1);
  h.ready(p, { cols: 60, offset: 100, end: 100 });
  end(p); h.parse(); h.frame(); h.parse();
  assert.equal(p.flow.ended, true); assert.equal(p.term.cols, 40);
});

test('missing or false capability keeps the released local-fit behavior, including its known active-stream limitation', { timeout: 3000 }, async t => {
  const released = execFileSync('git', ['show', '021959c7bd5bd98ada010dee50b73f8d04faa2e7:web/js/terminals.js'], { encoding: 'utf8', timeout: 5000 });
  for (const capability of [undefined, false, 'true']) {
    const observed = [];
    for (const source of [released, undefined]) {
      const h = harness({ source, terminalFactory: realTerminal }), p = h.pane();
      t.after(() => { p.dispose(); h.close(); });
      size(p, 20); p.sock.ws.open();
      p.sock.ws.message({ type: 'snapshot', cols: 20, rows: 8, offset: 0, end: 0, prefix: 0, sizes: [], outputEndSupported: capability });
      await settled(h, p);
      size(p, 10); p.refit(); h.frame(); await drain(p);
      assert.deepEqual(grid(p), [10, 8], 'legacy keeps its published local fitting');
      p.sock.ws.message(bytes(oldGrid).buffer); await drain(p);
      observed.push({ text: output(p), cursor: cursor(p) });
      exit(p); size(p, 20); p.refit(); h.frame(); await drain(p);
      assert.deepEqual(grid(p), [20, 8], 'legacy ended history must continue fitting without a new marker');
    }
    assert.deepEqual(observed[1], observed[0]);
    assert.deepEqual(observed[1], { text: '0123456789\nSTATUS', cursor: [0, 2] }, 'legacy limitation is retained, not reported fixed');
  }
});

test('capability is negotiated again on reconnect in both directions', { timeout: 3000 }, async t => {
  const { h, p } = await real(t);
  for (const supported of [false, true]) {
    p.sock.ws.fail(); h.advance(p.sock.nextDelay); p.sock.ws.open();
    assert.equal(p.flow.outputEndSupported, false, 'a new attachment cannot inherit peer capability');
    const offset = p.flow.since();
    h.ready(p, { cols: 20, rows: 8, offset, end: offset, resume: true, outputEndSupported: supported });
    await settled(h, p);
    size(p, 10); p.refit(); h.frame(); await drain(p);
    assert.deepEqual(grid(p), [supported ? 20 : 10, 8]);
    size(p, 20); p.refit(); h.frame(); await drain(p);
  }
  assert.equal(h.made.length, 3);
});

test('two views complete independently and reflow history to their own widths', { timeout: 3000 }, async t => {
  const { h, p: a } = await real(t), b = h.pane();
  t.after(() => b.dispose());
  size(b, 20); h.ready(b, { cols: 20, rows: 8 }); await settled(h, b);
  for (const p of [a, b]) { p.sock.ws.message(bytes(history).buffer); exit(p); }
  size(a, 10); size(b, 12);
  a.applyMeasuredGrid(); b.applyMeasuredGrid(); await drain(a); await drain(b);
  assert.deepEqual(grid(a), [20, 8]); assert.deepEqual(grid(b), [20, 8]);
  complete(a); await settled(h, a);
  assertHistory(a); assert.deepEqual(grid(b), [20, 8]);
  complete(b); await settled(h, b);
  assert.deepEqual(grid(b), [12, 8]);
  assert.deepEqual([0, 1].map(n => b.term.buffer.normal.getLine(n).translateToString(true)), ['0123456789AB', 'CDEFGHIJ']);
  assert.deepEqual(cursor(b), [0, 2]); assertHistory(a);
  assert.equal(h.made.length, 2); assert.equal(h.batch.stats.dropped, 0);
});

test('released page ignores the new capability and final event and keeps its existing geometry', { timeout: 3000 }, async t => {
  const source = execFileSync('git', ['show', '021959c7bd5bd98ada010dee50b73f8d04faa2e7:web/js/terminals.js'], { encoding: 'utf8', timeout: 5000 });
  const h = harness({ source, terminalFactory: realTerminal }), p = h.pane();
  t.after(() => { p.dispose(); h.close(); });
  size(p, 20); h.ready(p, { cols: 20, rows: 8 }); await settled(h, p);
  size(p, 10); p.refit(); h.frame(); await drain(p);
  p.sock.ws.message(bytes(oldGrid).buffer); end(p); await settled(h, p);
  assert.equal(output(p), '0123456789\nSTATUS'); assert.deepEqual(cursor(p), [0, 2]);
  assert.equal(p.flow.ended, false, 'released pane ignores an unknown event');
  size(p, 20); p.refit(); h.frame(); await drain(p);
  assert.deepEqual(grid(p), [20, 8]); assert.equal(h.made.length, 1);
});
