// Reviewer acceptance scenarios, executed against the current shipped modules.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
const root = new URL('../../../', import.meta.url);
let source = fs.readFileSync(new URL('web/dev/test/terminal-selection-resize.test.mjs', root), 'utf8');
source = source.slice(0, source.indexOf('\ntest('))
  .replace("const root = new URL('../../../', import.meta.url);", 'const root = new URL(' + JSON.stringify(root.href) + ');');
const { fixture, lines, rowText } = await import('data:text/javascript;base64,' +
  Buffer.from(source + '\nexport { fixture, lines, rowText };').toString('base64'));

async function observe(t, f, before, label) {
  const term = f.p.term;
  f.p.copyOnSelect();
  await Promise.resolve();
  t.diagnostic(JSON.stringify({ label, before, after: term.getSelection(),
    hasSelection: term.hasSelection(), position: term.getSelectionPosition(), copies: f.env.copies,
    dimensions: [term.cols, term.rows], bufferLength: term.buffer.active.length }));
}

test('cached same-width height growth preserves surviving selection', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach(lines(30));
  const before = f.select(), row = rowText(f.p.term, 10), original = f.p.term;
  f.park(); f.reveal();
  await f.localResize(20, 7);
  assert.equal(f.p.term, original);
  assert.equal(rowText(f.p.term, 10), row, 'selected logical content remains at the same coordinates');
  await observe(t, f, before, 'height-grow-survivor');
  assert.equal(f.p.term.getSelection(), before, 'VALID_SELECTION_MUST_SURVIVE_HEIGHT_GROW');
  assert.deepEqual(f.env.copies, [before]);
});

test('same-width height shrink without clipping preserves surviving selection', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach(lines(30));
  const before = f.select(), row = rowText(f.p.term, 10);
  await f.localResize(20, 5);
  assert.equal(rowText(f.p.term, 10), row);
  await observe(t, f, before, 'height-shrink-survivor');
  assert.equal(f.p.term.getSelection(), before, 'VALID_SELECTION_MUST_SURVIVE_HEIGHT_SHRINK');
  assert.deepEqual(f.env.copies, [before]);
});

test('height shrink trims history while a later selected line survives', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6, scrollback: 10 });
  await f.attach(lines(30));
  f.p.term.select(0, 5, 10);
  const before = f.p.term.getSelection(), row = rowText(f.p.term, 5);
  assert.equal(f.p.term.buffer.active.length, 16);
  await f.localResize(20, 4);
  assert.equal(f.p.term.buffer.active.length, 14);
  assert.equal(rowText(f.p.term, 3), row, 'selected logical content survives the two-row trim');
  await observe(t, f, before, 'height-trim-survivor');
  assert.equal(f.p.term.getSelection(), before, 'SURVIVING_SELECTION_MUST_FOLLOW_HEIGHT_TRIM');
  assert.deepEqual(f.env.copies, [before]);
});

test('height shrink removes selected bottom content and prevents copying it', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach(Array.from({ length: 6 }, (_, i) => `ROW-${i}`).join('\r\n') + '\x1b[H');
  f.selection._model.selectionStart = [0, 5];
  f.selection._model.selectionEnd = [5, 5];
  const before = f.p.term.getSelection();
  assert.equal(before, 'ROW-5');
  await f.localResize(20, 4);
  assert.equal(f.p.term.buffer.active.length, 4);
  assert.equal(f.p.term.buffer.active.getLine(5), undefined);
  await observe(t, f, before, 'height-bottom-cropped');
  assert.equal(f.p.term.hasSelection(), false, 'CROPPED_SELECTION_MUST_CLEAR');
  assert.equal(f.p.term.getSelectionPosition(), undefined);
  assert.deepEqual(f.env.copies, []);
});

test('width growth without reflow preserves valid endpoints', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach(lines(30));
  const before = f.select(), row = rowText(f.p.term, 10), length = f.p.term.buffer.active.length;
  await f.localResize(30, 6);
  assert.equal(f.p.term.buffer.active.length, length);
  assert.equal(rowText(f.p.term, 10), row);
  await observe(t, f, before, 'width-grow-no-reflow');
  assert.equal(f.p.term.getSelection(), before, 'VALID_SELECTION_MUST_SURVIVE_UNREFLOWED_WIDTH_GROW');
  assert.deepEqual(f.env.copies, [before]);
});

test('actual column reflow clears stale endpoints before copying', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach(lines(30));
  const before = f.select('drag');
  await f.localResize(10, 6);
  await observe(t, f, before, 'column-reflow');
  assert.equal(f.p.term.hasSelection(), false, 'REFLOWED_SELECTION_MUST_CLEAR');
  assert.equal(f.p.term.getSelection(), '');
  assert.equal(f.p.term.getSelectionPosition(), undefined);
  assert.deepEqual(f.env.copies, []);
});

test('same-grid cached reveal keeps valid selection and copies its original text', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach(lines(30));
  const before = f.select();
  f.park(); f.reveal();
  await f.localResize(20, 6);
  await observe(t, f, before, 'same-grid-reveal');
  assert.equal(f.p.term.getSelection(), before);
  assert.deepEqual(f.env.copies, [before]);
});

test('selection after resize must not retarget when deferred cursor rows reflow', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT\x1b[1;20H');
  await f.localResize(10, 6);
  assert.equal(rowText(f.p.term, 1), 'TAIL');
  f.p.term.select(0, 1, 4);
  const before = f.p.term.getSelection(), resizeEvents = [];
  assert.equal(before, 'TAIL');
  const binding = f.p.term.onResize(event => resizeEvents.push(event));
  t.after(() => binding.dispose());
  await f.output('!');
  assert.equal(rowText(f.p.term, 2), 'TAIL', 'deferred reflow moves the selected logical line');
  assert.deepEqual(resizeEvents, [], 'parser reflow does not publish a resize');
  const after = f.p.term.getSelection();
  f.p.copyOnSelect();
  await Promise.resolve();
  t.diagnostic(JSON.stringify({ before, after, position: f.p.term.getSelectionPosition(),
    row1: rowText(f.p.term, 1), row2: rowText(f.p.term, 2), copies: f.env.copies, resizeEvents }));
  // Either preserve the original logical selection or invalidate it completely.
  assert.ok(after === before || (!f.p.term.hasSelection() && after === ''),
    'DEFERRED_REFLOW_MUST_NOT_RETARGET_SELECTION');
  assert.ok(f.env.copies.every(text => text === before), 'DEFERRED_REFLOW_MUST_NOT_COPY_OTHER_CONTENT');
  assert.equal(after, '');
  assert.equal(f.p.term.hasSelection(), false);
  assert.equal(f.p.term.getSelectionPosition(), undefined);
  assert.deepEqual(f.env.copies, []);
});

for (const [from, to] of [[10, 15], [15, 10]]) {
  test('same-count native reflow ' + from + ' to ' + to + ' keeps the unaffected following selection', async t => {
    const f = fixture(t, { cols: from, rows: 6 });
    await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT');
    assert.equal(rowText(f.p.term, 2), 'TAIL');
    f.p.term.select(0, 2, 4);
    await f.localResize(to, 6);
    assert.equal(rowText(f.p.term, 2), 'TAIL');
    assert.equal(f.p.term.getSelection(), 'TAIL');
    f.p.copyOnSelect(); await Promise.resolve();
    assert.deepEqual(f.env.copies, ['TAIL']);
  });
}

test('same-count native reflow clears selection inside the changed group', async t => {
  const f = fixture(t, { cols: 15, rows: 6 });
  await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT');
  f.p.term.select(0, 1, 4);
  assert.equal(f.p.term.getSelection(), 'pqrs');
  await f.localResize(10, 6);
  assert.equal(rowText(f.p.term, 1), 'klmnopqrst');
  assert.equal(f.p.term.hasSelection(), false);
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, []);
});

test('same-count deferred reflow preserves selection in an unchanged following group', async t => {
  const f = fixture(t, { cols: 10, rows: 6 });
  await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT\x1b[1;10H');
  await f.localResize(15, 6);
  assert.equal(rowText(f.p.term, 2), 'TAIL');
  f.p.term.select(0, 2, 4);
  // LF from the wrapped suffix leaves the group's wrap boundary intact.
  // LF from its prefix would first unwrap that suffix, so would not repack it.
  await f.output('\x1b[2;1H\n');
  assert.equal(rowText(f.p.term, 0), 'abcdefghijklmno');
  assert.equal(rowText(f.p.term, 1), 'pqrst');
  assert.equal(rowText(f.p.term, 2), 'TAIL');
  assert.equal(f.p.term.getSelection(), 'TAIL');
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, ['TAIL']);
});

test('deferred normalization with unchanged boundaries keeps selection in its group', async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach('abcdefghijklmnopqrst\r\nTAIL\x1b[1;20H');
  await f.localResize(10, 6); await f.localResize(20, 6);
  f.p.term.select(0, 0, 4);
  await f.output('\n');
  assert.equal(f.p.term.getSelection(), 'abcd');
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, ['abcd']);
});

test('Unicode pending copy keeps its payload while deferred movement clears physical selection', async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  const tail = '尾🙂é';
  await f.attach('界🙂é'.repeat(4) + '\r\n' + tail + '\r\nFOOT\x1b[1;20H');
  await f.localResize(10, 6);
  f.p.term.select(0, 1, 5);
  assert.equal(f.p.term.getSelection(), tail);
  let resolve; f.env.pending.push({ promise: new Promise(done => { resolve = done; }) });
  f.p.copyOnSelect();
  await f.output('!');
  assert.equal(rowText(f.p.term, 2), tail);
  assert.equal(f.p.term.hasSelection(), false);
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, [tail]);
  f.p.term.select(0, 2, 5); f.p.copyOnSelect(); await Promise.resolve();
  resolve(); await Promise.resolve();
  assert.deepEqual(f.env.copies, [tail, tail]);
  assert.equal(f.p.term.getSelection(), tail);
});

test('implicit multi-row Unicode selection retains its original cell grid on valid width growth', async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach('界🙂é\r\n甲🙂z\r\nEND');
  f.p.term.select(0, 0, 25);
  const before = f.p.term.getSelection();
  assert.equal(before, '界🙂é\n甲🙂z');
  await f.localResize(30, 6);
  assert.equal(f.p.term.getSelection(), before);
  assert.deepEqual(f.p.term.getSelectionPosition(), { start: { x: 0, y: 0 }, end: { x: 5, y: 1 } });
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, [before]);
});

test('normal-buffer reflow does not clear an alternate-buffer selection and listeners rebind', async t => {
  const f = fixture(t, { cols: 10, rows: 6 });
  await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT');
  await f.output('\x1b[?1049h\x1b[HALT');
  f.p.term.select(0, 0, 3);
  assert.equal(f.p.term.getSelection(), 'ALT');
  await f.localResize(15, 6);
  assert.equal(f.p.term.buffer.active.type, 'alternate');
  assert.equal(f.p.term.getSelection(), 'ALT');
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, ['ALT']);
  await f.output('\x1b[?1049l');
  f.p.term.select(0, 0, 4);
  assert.equal(f.p.term.getSelection(), 'abcd');
  await f.localResize(8, 6);
  assert.equal(f.p.term.hasSelection(), false);
});

test('an exclusive selection end before the reflowed group stays valid', async t => {
  const f = fixture(t, { cols: 10, rows: 6 });
  await f.attach('HEAD\r\nabcdefghijklmnopqrst\r\nFOOT');
  f.selection._model.selectionStart = [0, 0];
  f.selection._model.selectionEnd = [0, 1];
  assert.equal(f.p.term.getSelection(), 'HEAD\n');
  await f.localResize(15, 6);
  assert.equal(f.p.term.getSelection(), 'HEAD\n');
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, ['HEAD\n']);
});

test('select-all keeps its full-buffer meaning across actual reflow', async t => {
  const f = fixture(t, { cols: 10, rows: 6 });
  await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT');
  f.p.term.selectAll();
  const before = f.p.term.getSelection().trimEnd();
  await f.localResize(30, 6);
  assert.equal(f.p.term.hasSelection(), true);
  assert.equal(f.p.term.getSelection().trimEnd(), before);
  f.p.copyOnSelect(); await Promise.resolve();
  assert.equal(f.env.copies[0].trimEnd(), before);
});

test('wide-cell wrap boundaries unchanged by one-column growth keep selection', async t => {
  const f = fixture(t, { cols: 10, rows: 6 });
  await f.attach('abcdefghij界xy\r\nTAIL\r\nFOOT');
  f.p.term.select(0, 1, 4);
  const before = f.p.term.getSelection();
  assert.equal(before, '界xy');
  await f.localResize(11, 6);
  assert.equal(rowText(f.p.term, 0), 'abcdefghij');
  assert.equal(rowText(f.p.term, 1), before, 'wide cell still starts the same physical row');
  assert.equal(f.p.term.getSelection(), before);
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, [before]);
});
