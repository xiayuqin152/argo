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


function bridgeSelectionChange(t, f) {
  // This is the unchanged bridge installed by the production Terminal.open.
  const binding = f.selection.onSelectionChange(() => f.p.term._core._onSelectionChange.fire());
  t.after(() => binding.dispose());
}

for (const mode of ['public', 'drag']) {
  test(`height trim removes the complete ${mode} selection without copying a replacement row`, { timeout: 2000 }, async t => {
    const f = fixture(t, { cols: 20, rows: 6, scrollback: 10 });
    await f.attach(lines(30));
    if (mode === 'public') f.p.term.select(0, 0, 10);
    else {
      f.selection._model.selectionStart = [0, 0];
      f.selection._model.selectionEnd = [10, 0];
    }
    const before = f.p.term.getSelection(), trims = [];
    assert.equal(before, 'ROW-00015-');
    const binding = f.p.term._core._bufferService.buffer.lines.onTrim(count => {
      trims.push({ count, selection: f.p.term.getSelection(), position: f.p.term.getSelectionPosition() });
    });
    t.after(() => binding.dispose());
    await f.localResize(20, 4);
    assert.equal(rowText(f.p.term, 0), 'ROW-00017-abcdef');
    f.p.copyOnSelect(); await Promise.resolve();
    t.diagnostic(JSON.stringify({ mode, before, after: f.p.term.getSelection(), trims, copies: f.env.copies }));
    assert.equal(f.p.term.hasSelection(), false, 'FULLY_TRIMMED_SELECTION_MUST_CLEAR');
    assert.equal(f.p.term.getSelection(), '');
    assert.equal(f.p.term.getSelectionPosition(), undefined);
    assert.deepEqual(f.env.copies, []);
  });
}

for (const route of ['native-shrink', 'native-grow', 'deferred']) {
  test(`read-only copy during ${route} selection notification observes cleared endpoints`, { timeout: 2000 }, async t => {
    const f = fixture(t, { cols: route === 'native-grow' ? 10 : 20, rows: 6 });
    await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT' + (route === 'deferred' ? '\x1b[1;20H' : ''));
    if (route === 'deferred') await f.localResize(10, 6);
    f.p.term.select(0, route === 'native-grow' ? 2 : 1, 4);
    assert.equal(f.p.term.getSelection(), 'TAIL');
    bridgeSelectionChange(t, f);
    const notifications = [];
    const binding = f.p.term.onSelectionChange(() => {
      notifications.push({ selected: f.p.term.hasSelection(), text: f.p.term.getSelection(),
        position: f.p.term.getSelectionPosition() });
      f.p.copyOnSelect();
    });
    t.after(() => binding.dispose());
    if (route === 'deferred') await f.output('!');
    else await f.localResize(route === 'native-grow' ? 20 : 10, 6);
    const tailRow = route === 'native-grow' ? 1 : 2;
    assert.equal(rowText(f.p.term, tailRow), 'TAIL');
    assert.ok(notifications.length > 0, 'actual layout mutation must notify selection invalidation');
    assert.ok(notifications.every(n => !n.selected && n.text === '' && n.position === undefined));
    assert.equal(f.p.term.hasSelection(), false);
    assert.equal(f.p.term.getSelection(), '');
    f.p.copyOnSelect(); await Promise.resolve();
    assert.deepEqual(f.env.copies, []);
    t.diagnostic(JSON.stringify({ route, notifications, tailRow, copies: f.env.copies }));
  });
}

test('a public selection created reentrantly during deferred invalidation cannot retarget', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT\x1b[1;20H');
  await f.localResize(10, 6);
  f.p.term.select(0, 1, 4);
  bridgeSelectionChange(t, f);
  let created;
  const binding = f.p.term.onSelectionChange(() => {
    if (created !== undefined || f.p.term.hasSelection()) return;
    created = ''; // Bound reentry to one explicit public select call.
    const visible = rowText(f.p.term, 1).slice(0, 4);
    f.p.term.select(0, 1, 4);
    created = f.p.term.getSelection();
    assert.equal(created, visible, 'public select reads the buffer exposed during notification');
  });
  t.after(() => binding.dispose());
  await f.output('!');
  assert.notEqual(created, undefined, 'invalidation must notify the public listener');
  assert.equal(rowText(f.p.term, 2), 'TAIL');
  const after = f.p.term.getSelection();
  f.p.copyOnSelect(); await Promise.resolve();
  t.diagnostic(JSON.stringify({ created, after, position: f.p.term.getSelectionPosition(), copies: f.env.copies }));
  assert.ok(after === created || (!f.p.term.hasSelection() && after === ''), 'REENTRANT_SELECTION_MUST_NOT_RETARGET');
  assert.ok(f.env.copies.every(text => text === created), 'REENTRANT_SELECTION_MUST_NOT_COPY_OTHER_CONTENT');
  // The historical reviewer test assumed notification before reflow and asserted
  // TAIL at row 1. Keep its original source/log in research; the completed layout
  // exposes klmn here. The new selection must survive, not be silently cleared.
  assert.equal(created, 'klmn');
  assert.equal(after, created);
  assert.deepEqual(f.env.copies, [created]);
});

for (const mode of ['implicit', 'forward', 'reverse', 'reverse-word', 'column']) {
  test(`partial history trim retains only the original surviving ${mode} range`, { timeout: 2000 }, async t => {
    const f = fixture(t, { cols: 20, rows: 6, scrollback: 10 });
    await f.attach(lines(30));
    const model = f.selection._model;
    if (mode === 'implicit') f.p.term.select(4, 0, 46); // end: x=10, y=2
    else if (mode === 'reverse' || mode === 'reverse-word') {
      model.selectionStart = [mode === 'reverse-word' ? 4 : 10, 2];
      model.selectionStartLength = mode === 'reverse-word' ? 6 : 0;
      model.selectionEnd = [4, 0];
    } else {
      model.selectionStart = [4, 0]; model.selectionEnd = [10, 2];
      if (mode === 'column') f.selection._activeSelectionMode = 3;
    }
    const suffix = mode === 'column' ? '00017-' : 'ROW-00017-';
    assert.ok(f.p.term.getSelection().endsWith(suffix));
    bridgeSelectionChange(t, f);
    const notifications = [];
    const binding = f.p.term.onSelectionChange(() => {
      notifications.push(f.p.term.getSelection()); f.p.copyOnSelect();
    });
    t.after(() => binding.dispose());
    await f.localResize(20, 4);
    assert.equal(rowText(f.p.term, 0), 'ROW-00017-abcdef');
    assert.equal(f.p.term.getSelection(), suffix);
    assert.deepEqual(f.p.term.getSelectionPosition(), {
      start: { x: mode === 'column' ? 4 : 0, y: 0 }, end: { x: 10, y: 0 },
    });
    assert.deepEqual(notifications, [suffix]);
    assert.deepEqual(f.env.copies, [suffix]);
    if (mode === 'reverse-word') {
      // Continue the same drag beyond the retained word: its original anchor
      // starts at x=4, even though the prior reversed range ended at x=10.
      model.selectionEnd = [10, 1];
      assert.equal(f.p.term.getSelection(), '00017-abcdef\nROW-00018-');
    }
    await f.output(lines(1, 30));
    if (mode !== 'reverse-word') {
      assert.equal(f.p.term.hasSelection(), false, 'the remaining original row was now trimmed too');
      assert.equal(f.p.term.getSelection(), '');
      assert.deepEqual(f.env.copies, [suffix]);
    }
  });
}

for (const mode of ['implicit', 'exclusive-end', 'reverse-exclusive-end']) {
  test(`history trim clears a fully removed multi-row ${mode} range`, { timeout: 2000 }, async t => {
    const f = fixture(t, { cols: 20, rows: 6, scrollback: 10 });
    await f.attach(lines(30));
    if (mode === 'implicit') f.p.term.select(4, 0, 36); // inclusive row 1 end
    else {
      f.selection._model.selectionStart = mode === 'exclusive-end' ? [4, 0] : [0, 2];
      f.selection._model.selectionEnd = mode === 'exclusive-end' ? [0, 2] : [4, 0];
    }
    assert.ok(f.p.term.hasSelection());
    await f.localResize(20, 4);
    assert.equal(f.p.term.hasSelection(), false);
    assert.equal(f.p.term.getSelectionPosition(), undefined);
    f.p.copyOnSelect(); await Promise.resolve();
    assert.deepEqual(f.env.copies, []);
  });
}

test('partial implicit trim keeps the original grid after a valid width growth', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6, scrollback: 10 });
  await f.attach(lines(30));
  f.p.term.select(4, 0, 66); // old-grid end: x=10, y=3
  const before = f.p.term.getSelection();
  await f.localResize(30, 6);
  assert.equal(f.p.term.getSelection(), before);
  await f.localResize(30, 4);
  assert.equal(f.p.term.getSelection(), 'ROW-00017-abcdef\nROW-00018-');
  assert.deepEqual(f.p.term.getSelectionPosition(), { start: { x: 0, y: 0 }, end: { x: 10, y: 1 } });
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, ['ROW-00017-abcdef\nROW-00018-']);
});

for (const route of ['output', 'scrollback-option']) {
  test(`${route} front trim clears implicit anchors before reuse`, { timeout: 2000 }, async t => {
    const f = fixture(t, { cols: 20, rows: 6, scrollback: 10 });
    await f.attach(lines(30));
    f.p.term.select(0, 0, 10);
    assert.equal(f.p.term.getSelection(), 'ROW-00015-');
    bridgeSelectionChange(t, f);
    const notices = [];
    const binding = f.p.term.onSelectionChange(() => {
      notices.push({ text: f.p.term.getSelection(), first: rowText(f.p.term, 0) });
      f.p.copyOnSelect();
    });
    t.after(() => binding.dispose());
    if (route === 'output') await f.output(lines(2, 30));
    else { f.p.term.options.scrollback = 8; await Promise.resolve(); }
    assert.deepEqual(notices, [{ text: '', first: 'ROW-00017-abcdef' }]);
    assert.equal(f.p.term.hasSelection(), false);
    assert.deepEqual(f.env.copies, []);
  });
}

test('select-all retains the surviving buffer across history trim', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6, scrollback: 10 });
  await f.attach(lines(30));
  f.p.term.selectAll();
  await f.localResize(20, 4);
  const expected = Array.from({ length: 13 }, (_, i) => `ROW-${String(17 + i).padStart(5, '0')}-abcdef`).join('\n');
  assert.equal(f.p.term.getSelection().trimEnd(), expected);
  f.p.copyOnSelect(); await Promise.resolve();
  assert.equal(f.env.copies[0].trimEnd(), expected);
});

for (const route of ['native-shrink', 'native-grow', 'deferred', 'bottom-crop', 'front-trim']) {
  test(`reentrant public selection observes the completed ${route} layout`, { timeout: 2000 }, async t => {
    const f = fixture(t, { cols: route === 'native-grow' ? 10 : 20, rows: 6, scrollback: 10 });
    if (route === 'front-trim') { await f.attach(lines(30)); f.p.term.select(0, 0, 10); }
    else if (route === 'bottom-crop') {
      await f.attach('TAIL\r\nONE\r\nTWO\r\nTHREE\r\nFOUR\r\nLOST\x1b[H');
      f.p.term.select(0, 5, 4);
    } else {
      await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT' + (route === 'deferred' ? '\x1b[1;20H' : ''));
      if (route === 'deferred') await f.localResize(10, 6);
      f.p.term.select(0, route === 'native-grow' ? 2 : 1, 4);
    }
    bridgeSelectionChange(t, f);
    const wanted = route === 'front-trim' ? 'ROW-00017-' : 'TAIL';
    const notices = [];
    let created = false;
    const binding = f.p.term.onSelectionChange(() => {
      notices.push(f.p.term.getSelection());
      if (created || f.p.term.hasSelection()) return;
      created = true;
      let row = -1;
      for (let i = 0; i < f.p.term.buffer.active.length; i++) {
        if (rowText(f.p.term, i).startsWith(wanted)) { row = i; break; }
      }
      assert.ok(row >= 0);
      f.p.term.select(0, row, wanted.length);
      f.p.copyOnSelect();
    });
    t.after(() => binding.dispose());
    if (route === 'deferred') await f.output('!');
    else if (route === 'front-trim' || route === 'bottom-crop') await f.localResize(20, 4);
    else await f.localResize(route === 'native-grow' ? 20 : 10, 6);
    assert.deepEqual(notices, ['', wanted]);
    assert.equal(f.p.term.getSelection(), wanted);
    assert.deepEqual(f.env.copies, [wanted]);
    const expectedRow = route === 'native-grow' ? 1 : route === 'native-shrink' || route === 'deferred' ? 2 : 0;
    assert.deepEqual(f.p.term.getSelectionPosition(), { start: { x: 0, y: expectedRow }, end: { x: wanted.length, y: expectedRow } });
  });
}

for (const action of ['select', 'selectLines', 'selectAll', 'clearSelection', 'dispose']) {
  test(`explicit ${action} consumes pending layout invalidation`, { timeout: 2000 }, async t => {
    const f = fixture(t, { cols: 20, rows: 6 });
    await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT');
    f.p.term.select(0, 1, 4);
    bridgeSelectionChange(t, f);
    const notices = [];
    const binding = f.p.term.onSelectionChange(() => notices.push(f.p.term.getSelection()));
    t.after(() => binding.dispose());
    f.p.term.resize(10, 6);
    assert.equal(f.p.term.hasSelection(), false, 'anchors clear synchronously');
    assert.deepEqual(notices, [], 'public notification waits for the layout stack to unwind');
    if (action === 'select') f.p.term.select(0, 1, 4); // Same endpoints as the invalidated selection.
    else if (action === 'selectLines') f.p.term.selectLines(2, 2);
    else f.p.term[action]();
    const expected = action === 'dispose' ? [] : [action === 'clearSelection' ? '' : f.p.term.getSelection()];
    assert.deepEqual(notices, expected, 'explicit APIs retain synchronous notifications');
    await Promise.resolve();
    assert.deepEqual(notices, expected, 'no stale queued invalidation follows the explicit event');
  });
}

test('a notification can resize again and establish a selection on the new grid', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT');
  f.p.term.select(0, 1, 4);
  bridgeSelectionChange(t, f);
  const notices = [];
  let reentered = false;
  const binding = f.p.term.onSelectionChange(() => {
    notices.push(f.p.term.getSelection());
    if (reentered) return;
    reentered = true;
    f.p.term.select(0, 2, 4);
    f.p.term.resize(30, 6);
    f.p.term.select(0, 1, 4);
    f.p.copyOnSelect();
  });
  t.after(() => binding.dispose());
  f.p.term.resize(10, 6); // The callback changes the final grid to 30 columns.
  await Promise.resolve();
  assert.equal(f.p.term.cols, 30);
  assert.equal(f.p.term.getSelection(), 'TAIL');
  assert.deepEqual(notices, ['', 'TAIL', 'TAIL']);
  assert.deepEqual(f.env.copies, ['TAIL']);
});

test('buffer activation binds the new range listeners before public reentry', { timeout: 2000 }, async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach('abcdefghijklmnopqrst\r\nTAIL\r\nFOOT');
  f.p.term.select(0, 1, 4);
  f.p.term.resize(10, 6); // Leave an old-buffer invalidation pending.
  await f.output('\x1b[?1049h\x1b[HALT');
  f.p.term.resize(20, 6);
  f.p.term.select(0, 0, 3);
  // Normal-buffer activation inherits the alternate cursor. Keep it outside
  // the long first row so the nested resize really performs native reflow.
  await f.output('\x1b[3;1H');
  bridgeSelectionChange(t, f);
  let returned = false;
  const notices = [];
  const binding = f.p.term.onSelectionChange(() => {
    notices.push({ buffer: f.p.term.buffer.active.type, text: f.p.term.getSelection() });
    if (returned || f.p.term.buffer.active.type !== 'normal') return;
    returned = true;
    f.p.term.select(0, 1, 4);
    assert.equal(f.p.term.getSelection(), 'TAIL');
    f.p.term.resize(10, 6);
  });
  t.after(() => binding.dispose());
  await f.output('\x1b[?1049l');
  assert.equal(returned, true);
  assert.equal(rowText(f.p.term, 2), 'TAIL');
  assert.equal(f.p.term.hasSelection(), false);
  assert.deepEqual(notices, [
    { buffer: 'normal', text: '' }, { buffer: 'normal', text: 'TAIL' }, { buffer: 'normal', text: '' },
  ]);
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, []);
});
