import test from 'node:test';
import assert from 'node:assert/strict';
import { loadDecorationXterm, decorationHarness, write } from './support/xterm-decoration-harness.mjs';

const xterm = await loadDecorationXterm();

async function fixture(context) {
  const term = new xterm.Terminal({ cols: 20, rows: 4, scrollback: 100, allowProposedApi: true });
  const marks = [];
  let harness;
  context.after(() => { for (const mark of marks) mark.dispose(); harness?.dispose(); term.dispose(); });
  await write(term, Array.from({ length: 100 }, (_, index) => `line ${index}`).join('\r\n'));
  harness = decorationHarness(xterm.DecorationRenderer, term);
  const decorate = (row, options) => {
    const mark = harness.decorate(row, options);
    marks.push(mark);
    return mark;
  };
  return { term, harness, marks, decorate };
}

test('dimension render tracks every displayed decoration after a callback scroll', async context => {
  const { term, harness, decorate } = await fixture(context);
  const first = decorate(0);
  const targets = [decorate(40), decorate(40, { x: 2 }), decorate(40, { layer: 'top' })];
  term.scrollToTop(); harness.flush();
  let once = true;
  first.decoration.onRender(() => {
    if (!once) return;
    once = false;
    term.scrollToLine(40);
  });
  harness.renderService.onDimensionsChange.fire(); harness.flush();
  assert.equal(term.buffer.active.viewportY, 40);
  for (const { decoration } of targets) {
    assert.equal(decoration.element.style.display, 'block');
    assert.equal(harness.renderer._visibleDecorations.has(decoration), true, 'displayed target must remain managed');
  }
  term.scrollToLine(80); harness.refresh();
  for (const { decoration } of [first, ...targets]) {
    assert.equal(decoration.element.style.display, 'none');
    assert.equal(harness.renderer._visibleDecorations.has(decoration), false);
  }
});

for (const dimension of [false, true]) {
  test(`callback mutations preserve stable rendering and disposal, dimension=${dimension}`, async context => {
    const { term, harness, decorate } = await fixture(context);
    const first = decorate(0);
    const removedBefore = decorate(1);
    const removedAfter = decorate(2);
    const last = decorate(3);
    term.scrollToTop(); harness.flush();
    let added, once = true, removedRenders = 0;
    removedBefore.decoration.onRender(() => removedRenders++);
    first.decoration.onRender(() => {
      if (!once) return;
      once = false;
      added = decorate(1);
      removedBefore.dispose();
      first.dispose();
    });
    last.decoration.onRender(() => removedAfter.dispose());
    if (dimension) harness.renderService.onDimensionsChange.fire();
    harness.refresh();
    assert.equal(removedRenders, 0);
    for (const { decoration } of [first, removedBefore, removedAfter]) {
      assert.equal(decoration.element.parent, null, 'disposed elements must not be recreated from a snapshot');
      assert.equal(harness.renderer._decorationElements.has(decoration), false);
      assert.equal(harness.renderer._visibleDecorations.has(decoration), false);
    }
    assert.equal(added.decoration.element, undefined, 'callback registration waits for its existing scheduled refresh');
    harness.flush();
    assert.equal(added.decoration.element.style.display, 'block');
    assert.equal(harness.renderer._visibleDecorations.has(added.decoration), true);
    term.scrollToLine(80); harness.refresh();
    assert.equal(added.decoration.element.style.display, 'none');
    assert.equal(last.decoration.element.style.display, 'none');
    assert.equal(harness.renderer._visibleDecorations.size, 0);
  });
}

test('a nested refresh cannot discard decorations displayed by the outer refresh', async context => {
  const { term, harness, decorate } = await fixture(context);
  const first = decorate(0), middle = decorate(40), last = decorate(80);
  term.scrollToTop(); harness.flush();
  let once = true;
  first.decoration.onRender(() => {
    if (!once) return;
    once = false;
    term.scrollToLine(80); harness.refresh();
    term.scrollToLine(40);
  });
  harness.renderService.onDimensionsChange.fire(); harness.flush();
  for (const { decoration } of [first, middle, last]) {
    if (decoration.element?.style.display === 'block') {
      assert.equal(harness.renderer._visibleDecorations.has(decoration), true);
    }
  }
  term.scrollToLine(90); harness.refresh();
  for (const { decoration } of [first, middle, last]) assert.equal(decoration.element?.style.display, 'none');
});

test('reentrant dimension cleanup survives alternate buffer, reflow and trim', async context => {
  const { term, harness, decorate } = await fixture(context);
  const first = decorate(0), target = decorate(40, { x: 2 });
  term.scrollToTop(); harness.flush();
  let once = true;
  first.decoration.onRender(() => {
    if (!once) return;
    once = false;
    term.scrollToLine(40);
  });
  harness.renderService.onDimensionsChange.fire(); harness.flush();
  const element = target.decoration.element;
  await write(term, '\x1b[?1049h'); harness.refresh();
  assert.equal(element.style.display, 'none');
  await write(term, '\x1b[?1049l'); harness.refresh();
  assert.equal(element.style.display, 'block');
  term.resize(10, 4); harness.refresh();
  term.scrollToLine(target.marker.line); harness.refresh();
  assert.equal(target.decoration.element, element);
  assert.equal(element.style.display, 'block');
  term.scrollToBottom(); harness.refresh();
  harness.renderService.dimensions.css.cell.width = 12;
  harness.renderService.onDimensionsChange.fire(); harness.flush();
  assert.equal(element.style.left, '24px');
  assert.equal(element.style.display, 'none');
  await write(term, '\r\n' + Array(110).fill('next').join('\r\n')); harness.refresh();
  assert.equal(target.marker.isDisposed, true);
  assert.equal(element.parent, null);
  assert.equal(harness.renderer._visibleDecorations.has(target.decoration), false);
});

test('renderer disposal during a callback prevents the remaining snapshot from recreating elements', async context => {
  const { term, harness, decorate } = await fixture(context);
  const first = decorate(0), next = decorate(1);
  term.scrollToTop(); harness.flush();
  first.decoration.onRender(() => harness.dispose());
  harness.renderService.onDimensionsChange.fire(); harness.flush();
  assert.equal(harness.screen.children.length, 0);
  assert.equal(harness.renderer._decorationElements.size, 0);
  assert.equal(harness.renderer._visibleDecorations.size, 0);
  assert.equal(next.decoration.isDisposed, false);
});

test('full refresh takes one snapshot and ordinary cleanup visits only managed or viewport decorations', async context => {
  const { term, harness, decorate } = await fixture(context);
  const marks = Array.from({ length: 100 }, (_, row) => decorate(row));
  term.scrollToTop(); harness.flush();
  const renderer = harness.renderer;
  const render = renderer._renderDecoration.bind(renderer);
  const list = term._core._decorationService._decorations;
  const values = list.values.bind(list);
  let snapshots = 0, visits = 0, once = true;
  renderer._renderDecoration = decoration => { visits++; return render(decoration); };
  list.values = () => { snapshots++; return values(); };
  marks[0].decoration.onRender(() => {
    if (!once) return;
    once = false;
    term.scrollToLine(40);
  });
  harness.renderService.onDimensionsChange.fire(); harness.flush();
  assert.equal(snapshots, 1);
  assert.equal(visits, marks.length);
  assert.equal(renderer._visibleDecorations.size, 5);
  visits = 0;
  term.scrollToLine(80); harness.refresh();
  assert.equal(snapshots, 1, 'ordinary scroll adds no history snapshot');
  assert.equal(visits, 9, 'five actually displayed elements plus four destination elements');
  for (const { marker, decoration } of marks) {
    assert.equal(decoration.element?.style.display === 'block', marker.line >= 80 && marker.line < 84);
  }
});
