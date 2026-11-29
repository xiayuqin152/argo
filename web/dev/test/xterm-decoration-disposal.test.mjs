import test from 'node:test';
import assert from 'node:assert/strict';
import { loadDecorationXterm, decorationHarness, write } from './support/xterm-decoration-harness.mjs';

const xterm = await loadDecorationXterm();

async function fixture(context, history = 100, scrollback = history) {
  const term = new xterm.Terminal({ cols: 20, rows: 4, scrollback, allowProposedApi: true });
  const marks = [];
  let harness;
  context.after(() => { for (const mark of marks) mark.dispose(); harness?.dispose(); term.dispose(); });
  await write(term, Array.from({ length: history }, (_, index) => `line ${index}`).join('\r\n'));
  harness = decorationHarness(xterm.DecorationRenderer, term);
  return { term, harness, marks, decorate(row, options) {
    const mark = harness.decorate(row, options);
    marks.push(mark);
    return mark;
  } };
}

function assertLiveIndex(term, decorations) {
  const service = term._core._decorationService;
  const expected = decorations.filter(decoration => !decoration.isDisposed);
  assert.deepEqual(new Set(service.decorations), new Set(expected), 'index retains exactly the live decorations');
  for (const row of new Set(expected.map(decoration => decoration.marker.line))) {
    assert.deepEqual(new Set(service.getDecorationsAtCell(0, row)),
      new Set(expected.filter(decoration => decoration.marker.line === row)), 'cell lookup must find every live same-line decoration');
  }
}

test('disposing the third of four same-line markers preserves all live decorations', async context => {
  const { term, harness, decorate } = await fixture(context);
  const marks = Array.from({ length: 4 }, () => decorate(40));
  term.scrollToLine(80); harness.flush();
  const removed = [];
  term._core._decorationService.onDecorationRemoved(decoration => removed.push(decoration));
  marks[2].marker.dispose();
  term.scrollToLine(40); harness.refresh();
  assert.equal(marks.filter(({ decoration }) => !decoration.isDisposed && decoration.element?.style.display === 'block').length,
    3, 'all three live same-line decorations must render after marker disposal');
  assert.deepEqual(removed, [marks[2].decoration]);
  assertLiveIndex(term, marks.map(mark => mark.decoration));
});

test('marker disposal immediately releases displayed ownership and empty frames visit nothing', async context => {
  const { term, harness, decorate } = await fixture(context);
  const marks = [0, 1, 2, 3].map(row => decorate(row));
  term.scrollToTop(); harness.flush();
  const target = marks[2];
  const removed = [];
  term._core._decorationService.onDecorationRemoved(decoration => removed.push(decoration));
  let markerState;
  target.marker.onDispose(() => { markerState = [target.marker.isDisposed, target.marker.line]; });
  target.marker.dispose();
  assert.deepEqual(markerState, [true, -1], 'public marker disposal state is unchanged');
  assert.equal(target.decoration.isDisposed, true);
  assert.equal(target.decoration.element.parent, null);
  assert.equal(harness.renderer._decorationElements.has(target.decoration), false);
  assert.equal(harness.renderer._visibleDecorations.has(target.decoration), false,
    'disposed marker must leave the persistent cleanup set');
  assert.deepEqual(removed, [target.decoration]);
  term.scrollToLine(80); harness.refresh();
  let visits = 0, snapshots = 0;
  const render = harness.renderer._renderDecoration.bind(harness.renderer);
  const list = term._core._decorationService._decorations;
  const values = list.values.bind(list);
  harness.renderer._renderDecoration = decoration => { visits++; return render(decoration); };
  list.values = () => { snapshots++; return values(); };
  harness.refresh(); harness.refresh();
  assert.equal(visits, 0, 'empty viewport must not keep visiting a disposed marker');
  assert.equal(snapshots, 0);
  assert.equal(harness.renderer._visibleDecorations.size, 0);
});

for (const pending of [false, true]) {
  test(`identity removal handles varied positions and pending inserts, pending=${pending}`, async context => {
    const { term, harness, decorate } = await fixture(context);
    // Same-line and distinct-line entries, deliberately registered out of order.
    const marks = [42, 40, 41, 40, 43, 40, 41].map(row => decorate(row));
    term.scrollToLine(40);
    if (!pending) harness.flush();
    const removed = [];
    term._core._decorationService.onDecorationRemoved(decoration => removed.push(decoration));
    for (const index of [3, 0, 6, 2, 5, 1, 4]) {
      marks[index].marker.dispose();
      marks[index].marker.dispose();
      const added = decorate(40 + index % 4);
      harness.refresh();
      assertLiveIndex(term, [...marks, added].map(mark => mark.decoration));
      assert.equal(harness.renderer._visibleDecorations.has(marks[index].decoration), false);
      for (const mark of marks.filter(mark => !mark.decoration.isDisposed)) {
        assert.equal(mark.decoration.element.style.display, 'block');
      }
      // Direct decoration disposal also uses the same index removal path.
      added.decoration.dispose(); added.marker.dispose();
    }
    assert.equal(new Set(removed).size, 14);
    assert.equal(removed.length, 14, 'each decoration emits exactly one removal');
    harness.flush();
    assert.equal(harness.renderer._visibleDecorations.size, 0);
    assertLiveIndex(term, []);
  });
}

test('a shared marker disposes every registration without hiding independent same-line marks', async context => {
  const { term, harness, decorate } = await fixture(context);
  const independent = [decorate(40), decorate(40)];
  const shared = decorate(40);
  const decorations = [shared.decoration,
    term.registerDecoration({ marker: shared.marker }),
    term.registerDecoration({ marker: shared.marker, layer: 'top' })];
  term.scrollToLine(40); harness.flush();
  const removed = [];
  term._core._decorationService.onDecorationRemoved(decoration => removed.push(decoration));
  shared.marker.dispose(); shared.marker.dispose();
  assert.equal(shared.marker.line, -1);
  assert.deepEqual(new Set(removed), new Set(decorations));
  assert.equal(removed.length, decorations.length);
  for (const decoration of decorations) {
    assert.equal(decoration.isDisposed, true);
    assert.equal(decoration.element.parent, null);
    assert.equal(harness.renderer._visibleDecorations.has(decoration), false);
  }
  harness.refresh();
  assertLiveIndex(term, independent.map(mark => mark.decoration));
  for (const { decoration } of independent) assert.equal(decoration.element.style.display, 'block');
});

test('scrollback trim deletes markers registered out of line order', async context => {
  const { term, harness, decorate } = await fixture(context, 12, 8);
  const marks = [5, 1, 3, 0, 6, 2, 4].map(row => decorate(row));
  term.scrollToTop(); harness.flush();
  const removed = [];
  term._core._decorationService.onDecorationRemoved(decoration => removed.push(decoration));
  await write(term, '\r\nnext\r\nnext\r\nnext\r\nnext');
  term.scrollToTop(); harness.refresh();
  assert.equal(removed.length, 4);
  assertLiveIndex(term, marks.map(mark => mark.decoration));
  for (const { marker, decoration } of marks) {
    assert.equal(harness.renderer._visibleDecorations.has(decoration), !marker.isDisposed);
    if (!marker.isDisposed) {
      assert.equal(decoration.element.style.display, 'block');
      assert.equal(decoration.element.style.top, `${marker.line * 18}px`);
    }
  }
});
