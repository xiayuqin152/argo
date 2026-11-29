import test from 'node:test';
import assert from 'node:assert/strict';
import { loadDecorationXterm, decorationHarness, terminalFixture, write } from './support/xterm-decoration-harness.mjs';

const xterm = await loadDecorationXterm();

async function fixture(t, options) {
  const f = await terminalFixture(xterm, { logicalLines: 100, ...options });
  t.after(() => f.dispose());
  return f;
}

test('scrolling hides a historical decoration once, and reveals the same element with current geometry', async t => {
  const { term, harness, marks } = await fixture(t);
  const { decoration } = marks[0];
  assert.equal(decoration.element, undefined, 'unvisited history has no element');
  term.scrollToTop(); harness.refresh();
  const el = decoration.element;
  assert.equal(el.style.display, 'block');
  term.scrollToBottom(); harness.refresh();
  assert.equal(el.style.display, 'none');
  harness.resetStats();
  for (let i = 0; i < 100; i++) harness.refresh();
  assert.equal(harness.stats.hiddenWrites, 0, 'hidden history causes no redundant DOM writes');
  assert.equal(harness.stats.hiddenRenders, 0, 'hidden history causes no redundant caller paints');
  decoration.options.x = 2;
  harness.renderService.dimensions.css.cell = { width: 12, height: 20 };
  harness.renderService.onDimensionsChange.fire(); harness.flush();
  assert.equal(el.style.left, '24px', 'hidden horizontal position still follows dimension changes');
  assert.equal(el.style.display, 'none');
  term.scrollToTop(); harness.refresh();
  assert.equal(decoration.element, el, 'reveal retains the same decoration element');
  assert.equal(el.style.display, 'block');
  assert.equal(el.style.width, '12px');
  assert.equal(el.style.height, '20px');
  assert.equal(el.style.lineHeight, '20px');
  assert.equal(el.style.top, '0px');
});

test('visible decorations still notify on every render, including state changed by their caller', async t => {
  const { term, harness, marks } = await fixture(t);
  term.scrollToTop(); harness.refresh();
  const { decoration } = marks[0];
  let state = 'before', notifications = 0;
  const off = decoration.onRender(el => { el.title = state; notifications++; });
  t.after(() => off.dispose());
  harness.refresh();
  assert.equal(decoration.element.title, 'before');
  state = 'after';
  harness.refresh();
  assert.equal(decoration.element.title, 'after');
  assert.equal(notifications, 2);
});

test('alternate screen hide/reveal, buffer reflow and disposal preserve decoration identity and output', async t => {
  const { term, harness, marks, output } = await fixture(t, { cols: 40, long: true });
  term.scrollToTop(); harness.refresh();
  const { decoration, marker } = marks[0], el = decoration.element;
  await write(term, '\x1b[?1049h'); harness.refresh();
  assert.equal(el.style.display, 'none');
  await write(term, '\x1b[?1049l'); harness.refresh();
  assert.equal(el.style.display, 'block');
  term.resize(80, 24); harness.refresh();
  assert.equal(marker.isDisposed, false);
  assert.equal(decoration.element, el);
  term.scrollToLine(marker.line); harness.refresh();
  assert.equal(el.style.top, `${(marker.line - term.buffer.active.viewportY) * 18}px`);
  // Reconstruct logical lines from the real parser after reflow: no output
  // bytes or hard/soft line boundaries are changed by the rendering patch.
  const lines = [];
  for (let y = 0; y < term.buffer.active.length; y++) {
    const row = term.buffer.active.getLine(y), text = row.translateToString(true);
    if (row.isWrapped) lines[lines.length - 1] += text; else lines.push(text);
  }
  assert.equal(lines.join('\r\n'), output);
  term.scrollToBottom(); harness.refresh();
  const container = harness.screen.children[0];
  assert.ok(container.children.includes(el));
  marks[0].dispose();
  assert.equal(container.children.includes(el), false, 'a hidden element is removed when its marker is disposed');
  assert.equal(harness.renderer._decorationElements.has(decoration), false);
});

for (const long of [false, true]) for (const cols of [40, 80, 160]) {
  test(`5000 logical lines, ${cols} columns, long=${long}: scroll work follows visible decorations`, async t => {
    const f = await terminalFixture(xterm, { cols, long });
    t.after(() => f.dispose());
    const { term, harness, marks } = f, b = term.buffer.active;
    // First visit the entire retained history, then repeatedly read the top.
    for (let y = 0; y <= b.baseY; y += 20) { term.scrollToLine(y); harness.refresh(); }
    term.scrollToTop(); harness.refresh(); harness.resetStats();
    for (let i = 0; i < 100; i++) harness.refresh();
    assert.equal(harness.stats.hiddenWrites, 0);
    assert.equal(harness.stats.hiddenRenders, 0);
    assert.equal(harness.stats.renders, 500, 'only the five visible marks notify per refresh');
    assert.equal(marks.every(({ marker }) => !marker.isDisposed), true);
    assert.equal(b.getLine(b.length - 1).translateToString(true).endsWith('terminal output'), true);
  });
}
