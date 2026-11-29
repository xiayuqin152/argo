import test from 'node:test';
import assert from 'node:assert/strict';
import { loadDecorationXterm, decorationHarness, write } from './support/xterm-decoration-harness.mjs';

const xterm = await loadDecorationXterm();

for (const history of [1000, 5000, 20000]) {
  test(`scroll queries visible decoration rows instead of ${history} history rows`, async t => {
    const term = new xterm.Terminal({ cols: 40, rows: 24, scrollback: history, allowProposedApi: true });
    const marks = [];
    let harness;
    t.after(() => { for (const mark of marks) mark.dispose(); harness?.dispose(); term.dispose(); });
    await write(term, Array.from({ length: history }, (_, index) => `line ${index}`).join('\r\n'));
    harness = decorationHarness(xterm.DecorationRenderer, term);
    for (let row = 0; row < history; row += 5) marks.push(harness.decorate(row));
    harness.flush();
    const renderer = harness.renderer;
    const render = renderer._renderDecoration.bind(renderer);
    const list = term._core._decorationService._decorations;
    const values = list.values.bind(list);
    let visits = 0, snapshots = 0;
    renderer._renderDecoration = decoration => { visits++; return render(decoration); };
    list.values = () => { snapshots++; return values(); };
    for (const row of [0, 10, history - 24, 20, 30, 0]) {
      visits = 0;
      term.scrollToLine(row);
      harness.refresh();
      assert.ok(visits <= 2 * term.rows, `history-wide decoration visit: ${visits} at history=${history}`);
      assert.equal(snapshots, 0, 'ordinary scroll must not copy the complete decoration list');
      for (const { marker, decoration } of marks) {
        const visible = marker.line >= term.buffer.active.viewportY && marker.line < term.buffer.active.viewportY + term.rows;
        assert.equal(decoration.element?.style.display === 'block', visible);
      }
    }
    console.log(JSON.stringify({ history, decorations: marks.length, lastFrameVisits: visits, snapshots }));
  });
}

test('disposed visible decorations leave the renderer viewport set immediately', async t => {
  const term = new xterm.Terminal({ cols: 40, rows: 24, allowProposedApi: true });
  const harness = decorationHarness(xterm.DecorationRenderer, term);
  t.after(() => { harness.dispose(); term.dispose(); });
  const mark = harness.decorate(0);
  harness.flush();
  assert.ok(harness.renderer._visibleDecorations?.has(mark.decoration));
  mark.dispose();
  assert.equal(harness.renderer._visibleDecorations.has(mark.decoration), false);
  harness.refresh();
  assert.equal(harness.screen.children[0].children.length, 0);
});

test('a decoration disposed by its render listener is not retained by the viewport set', t => {
  const term = new xterm.Terminal({ cols: 40, rows: 24, allowProposedApi: true });
  const harness = decorationHarness(xterm.DecorationRenderer, term);
  t.after(() => { harness.dispose(); term.dispose(); });
  const mark = harness.decorate(0);
  mark.decoration.onRender(() => mark.dispose());
  harness.flush();
  assert.equal(harness.renderer._visibleDecorations.size, 0);
  harness.refresh();
  assert.equal(harness.screen.children[0].children.length, 0);
});

test('scrollback trimming updates indexed rows and removes expired viewport decorations', async t => {
  const term = new xterm.Terminal({ cols: 40, rows: 4, scrollback: 8, allowProposedApi: true });
  let harness;
  const marks = [];
  t.after(() => { for (const mark of marks) mark.dispose(); harness?.dispose(); term.dispose(); });
  await write(term, Array.from({ length: 12 }, (_, index) => `line ${index}`).join('\r\n'));
  harness = decorationHarness(xterm.DecorationRenderer, term);
  marks.push(harness.decorate(0), harness.decorate(3));
  term.scrollToTop(); harness.flush();
  assert.equal(marks[1].decoration.element.style.top, '54px');
  await write(term, '\r\nnext');
  harness.refresh();
  assert.equal(marks[0].marker.isDisposed, true);
  assert.equal(harness.renderer._visibleDecorations.has(marks[0].decoration), false);
  assert.equal(marks[1].marker.line, 2);
  assert.equal(marks[1].decoration.element.style.top, '36px');
  assert.equal(marks[1].decoration.element.style.display, 'block');
});
