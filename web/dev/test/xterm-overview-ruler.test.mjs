import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { rulerFixture, write } from './support/xterm-ruler-harness.mjs';

test('product enables ruler for failed commands, not for a fresh terminal', () => {
  const term = new Terminal();
  try { assert.equal(term.options.overviewRuler.width, undefined); } finally { term.dispose(); }
  const blocks = fs.readFileSync(new URL('../../js/cmdblocks.js', import.meta.url), 'utf8');
  assert.match(blocks, /export const RULER = \{ width: 14 \}/);
  assert.match(blocks, /if \(failed && !this\.term\.options\.overviewRuler\?\.width\) this\.term\.options\.overviewRuler = RULER/);
});

test('stable 5000-row scrolling does not rebuild all ruler color zones', async t => {
  const fixture = await rulerFixture({ history: 5000, measureOptions: true });
  t.after(() => fixture.dispose());
  const snapshot = fixture.snapshot();
  const projections = fixture.renderer._rulerOptions;
  const records = projections.map(record => [record, record.options, record.options.overviewRulerOptions]);
  fixture.resetStats();
  for (const row of [0, 100, 2000, 3000, 4000, 0]) fixture.scroll(row);
  assert.equal(fixture.stats.zoneVisits, 0, `stable scrolling rebuilt ${fixture.stats.zoneVisits} decoration color zones`);
  assert.equal(fixture.stats.clears, 0);
  assert.equal(fixture.stats.rects, 0);
  assert.equal(fixture.stats.optionReads, fixture.marks.length * 6);
  assert.equal(fixture.stats.colorReads, fixture.marks.length * 6);
  assert.equal(fixture.stats.positionReads, fixture.marks.length * 6);
  assert.equal(fixture.stats.collectionReads, 0, 'stable scrolling must reuse its projection list');
  assert.equal(fixture.renderer._rulerOptions, projections);
  for (let i = 0; i < projections.length; i++) {
    assert.equal(projections[i], records[i][0]);
    assert.equal(projections[i].options, records[i][1]);
    assert.equal(projections[i].options.overviewRulerOptions, records[i][2]);
  }
  assert.equal(fixture.snapshot(), snapshot);
  assert.equal(fixture.term.buffer.active.viewportY, 0);
  console.log(JSON.stringify({ history: 5000, decorations: fixture.marks.length, scrolls: 6, ...fixture.stats }));
});

function assertFreshCanvas(fixture) {
  const actual = fixture.snapshot();
  fixture.renderer._queueRefresh(true, true);
  fixture.flush();
  assert.equal(actual, fixture.snapshot(), 'event-driven ruler must match an uncached full redraw');
}

test('mutable ruler options keep original object semantics and match full redraw', async t => {
  const cases = [
    ['mutable-color', fixture => { fixture.marks[3].decoration.options.overviewRulerOptions.color = '#00ff00'; }],
    ['mutable-position', fixture => { fixture.marks[3].decoration.options.overviewRulerOptions.position = 'left'; }],
    ['mutable-remove-ruler', fixture => { fixture.marks[3].decoration.options.overviewRulerOptions = undefined; }],
    ['mutable-add-ruler', fixture => {
      fixture.marks[3].decoration.options.overviewRulerOptions = undefined;
      fixture.renderer._queueRefresh(true, true); fixture.flush();
      fixture.marks[3].decoration.options.overviewRulerOptions = { color: '#00ff00', position: 'right' };
    }],
    ['delete-ruler-property', fixture => { delete fixture.marks[3].decoration.options.overviewRulerOptions; }],
    ['define-ruler-color', fixture => {
      Object.defineProperty(fixture.marks[3].decoration.options.overviewRulerOptions, 'color',
        { value: '#00ff00', writable: true, enumerable: true, configurable: false });
    }],
    ['retained-input-alias', fixture => {
      const nested = { color: '#ff0000', position: 'full' };
      const input = { marker: fixture.marks[3].marker, overviewRulerOptions: nested };
      const decoration = fixture.term.registerDecoration(input);
      assert.equal(decoration.options, input);
      assert.equal(decoration.options.overviewRulerOptions, nested);
      assert.deepEqual(Object.getOwnPropertyDescriptor(nested, 'color'),
        { value: '#ff0000', writable: true, enumerable: true, configurable: true });
      fixture.refresh();
      nested.color = '#00ff00';
    }],
    ['accessor-ruler-color', fixture => {
      let color = '#ff0000';
      const input = { marker: fixture.marks[3].marker,
        overviewRulerOptions: { get color() { return color; }, position: 'left' } };
      const descriptor = Object.getOwnPropertyDescriptor(input.overviewRulerOptions, 'color');
      const decoration = fixture.term.registerDecoration(input);
      assert.equal(decoration.options, input);
      fixture.refresh();
      assert.deepEqual(Object.getOwnPropertyDescriptor(input.overviewRulerOptions, 'color'), descriptor);
      color = '#00ff00';
    }],
  ];
  for (const [name, action] of cases) {
    await t.test(name, async t => {
      const fixture = await rulerFixture({ history: 100, scrollback: 80 });
      t.after(() => fixture.dispose());
      action(fixture);
      fixture.resetStats(); fixture.scroll(0);
      assert.equal(fixture.stats.clears, 1, 'mutation must request one repaint');
      assertFreshCanvas(fixture);
      fixture.resetStats(); fixture.scroll(10);
      assert.equal(fixture.stats.zoneVisits, 0, 'repainted projection must become stable');
      assert.equal(fixture.stats.clears, 0);
      assert.equal(fixture.stats.rects, 0);
    });
  }
});

test('add/remove, trim, resize, theme, DPR and ruler options invalidate the canvas', async t => {
  const fixture = await rulerFixture({ history: 100, scrollback: 80 });
  t.after(() => fixture.dispose());
  for (const action of [
    () => fixture.add(7, '#0000ff'),
    () => fixture.marks[0].dispose(),
    async () => write(fixture.term, '\r\nnew\r\nnew\r\nnew\r\nnew\r\nnew'),
    () => fixture.term.resize(50, 24),
    () => { fixture.theme.colors.overviewRulerBorder.css = '#999999'; fixture.theme.onChangeColors.fire(); },
    () => { fixture.browser.dpr = 2; fixture.browser.onDprChange.fire(); },
    () => { fixture.term.options.overviewRuler = { width: 18, showTopBorder: true }; },
    () => { fixture.height(600); },
  ]) {
    fixture.resetStats();
    await action(); fixture.refresh();
    assert.ok(fixture.stats.clears > 0, 'invalidated canvas must repaint');
    assertFreshCanvas(fixture);
  }
});

test('redraw-only frame leaves ruler pixels intact and buffer reset/replacement rebinds invalidation', async t => {
  const fixture = await rulerFixture({ history: 100 });
  t.after(() => fixture.dispose());
  const original = fixture.snapshot();
  fixture.resetStats();
  fixture.render.onRender.fire(); fixture.flush();
  assert.equal(fixture.snapshot(), original);
  assert.equal(fixture.stats.clears, 0);
  fixture.term.reset(); fixture.refresh(); assertFreshCanvas(fixture);
  await write(fixture.term, 'after reset\r\n'.repeat(120));
  fixture.add(50); fixture.refresh(); assertFreshCanvas(fixture);
  await write(fixture.term, '\r\nmore\r\nmore');
  fixture.refresh(); assertFreshCanvas(fixture);
});

test('growing history and line insert/delete invalidate marker positions without a viewport move', async t => {
  const fixture = await rulerFixture({ history: 40, scrollback: 100 });
  t.after(() => fixture.dispose());
  for (const action of [
    async () => write(fixture.term, '\r\nnew'),
    () => { const buffer = fixture.term._core._bufferService.buffers.normal; buffer.lines.splice(5, 0, buffer.getBlankLine(buffer.getNullCell())); },
    () => fixture.term._core._bufferService.buffers.normal.lines.splice(5, 1),
    () => fixture.term.clear(),
  ]) {
    fixture.resetStats();
    await action(); fixture.refresh();
    assert.ok(fixture.stats.clears > 0);
    assertFreshCanvas(fixture);
  }
});

test('alternate buffer and deferred same-length reflow retain uncached ruler output', async t => {
  const fixture = await rulerFixture({ history: 1 });
  t.after(() => fixture.dispose());
  await write(fixture.term, 'x'.repeat(150));
  const mark = fixture.add(2, '#0000ff');
  fixture.refresh();
  fixture.term.resize(20, 24); fixture.refresh();
  const beforeLength = fixture.term.buffer.active.length, beforeRow = mark.marker.line;
  await write(fixture.term, '!\r\n'); fixture.refresh();
  assert.equal(fixture.term.buffer.active.length, beforeLength);
  assert.notEqual(mark.marker.line, beforeRow);
  assertFreshCanvas(fixture);
  for (const sequence of ['\x1b[?1049h', '\x1b[?1049l']) {
    await write(fixture.term, sequence); fixture.refresh();
    assert.equal(fixture.canvas.style.display, fixture.term.buffer.active.type === 'alternate' ? 'none' : 'block');
    assertFreshCanvas(fixture);
  }
});

test('disposing the ruler removes line and render event subscriptions', async t => {
  const fixture = await rulerFixture();
  t.after(() => fixture.dispose());
  fixture.renderer.dispose();
  assert.equal(fixture.renderer._rulerOptions.length, 0, 'disposed renderer must release decoration projections');
  const lines = fixture.term._core._bufferService.buffers.normal.lines;
  lines.onInsertEmitter.fire({ index: 2, amount: 1 });
  lines.onDeleteEmitter.fire({ index: 2, amount: 1 });
  lines.onTrimEmitter.fire(1);
  fixture.render.onRenderedViewportChange.fire(); fixture.render.onRender.fire();
  assert.equal(fixture.frames.size, 0);
});

test('refresh-time collection changes schedule one successor frame', async t => {
  for (const action of ['register', 'remove', 'resize']) {
    await t.test(action, async t => {
      const fixture = await rulerFixture({ history: 100, scrollback: 80 });
      t.after(() => fixture.dispose());
      const removed = fixture.marks[4].decoration;
      let effects = 0;
      const input = { marker: fixture.marks[3].marker, overviewRulerOptions: {
        get color() {
          if (!effects++) {
            if (action === 'register') fixture.add(8, '#00ff00');
            if (action === 'remove') removed.dispose();
            if (action === 'resize') fixture.term.resize(30, 30);
          }
          return '#112233';
        }, position: 'right',
      } };
      const observer = fixture.term.registerDecoration(input);
      assert.equal(observer.options, input);
      fixture.flush();
      assert.equal(fixture.frames.size, 1, 'mutation during paint must retain one successor');
      fixture.flush();
      assert.equal(fixture.frames.size, 0, 'successor must settle without an extra redraw loop');
      const live = [...fixture.term._core._decorationService.decorations];
      assert.equal(fixture.renderer._rulerOptions.length, live.length);
      if (action === 'remove') assert.ok(!fixture.renderer._rulerOptions.some(entry => entry.decoration === removed));
      assertFreshCanvas(fixture);
      fixture.resetStats();
      for (const row of [0, 10, 20]) fixture.scroll(row);
      assert.equal(fixture.stats.zoneVisits, 0);
      assert.equal(fixture.stats.clears, 0);
      assert.equal(fixture.stats.rects, 0);
      assertFreshCanvas(fixture);
    });
  }
});

test('dispose cancels pending refresh and stops in-progress projection publication', async t => {
  await t.test('pending frame cancellation and a callback already dequeued', async t => {
    const fixture = await rulerFixture();
    t.after(() => fixture.dispose());
    fixture.add(8, '#00ff00');
    const pending = [...fixture.frames.values()];
    assert.equal(pending.length, 1);
    fixture.renderer.dispose();
    assert.equal(fixture.frames.size, 0, 'dispose must cancel the scheduled rAF');
    fixture.resetStats();
    for (const callback of pending) callback();
    fixture.renderer._queueRefresh(true, true);
    assert.equal(fixture.renderer._animationFrame, undefined);
    assert.equal(fixture.renderer._rulerOptions.length, 0);
    assert.equal(fixture.frames.size, 0);
    assert.equal(fixture.stats.zoneVisits, 0);
    assert.equal(fixture.stats.clears, 0);
    assert.equal(fixture.stats.rects, 0);
  });
  for (const boundary of ['overviewRulerOptions', 'color', 'position']) {
    await t.test(`dispose in ${boundary} getter after queuing a successor`, async t => {
      const fixture = await rulerFixture();
      t.after(() => fixture.dispose());
      let armed = false;
      const stop = () => {
        if (armed) {
          armed = false;
          fixture.add(8, '#00ff00');
          fixture.renderer.dispose();
        }
      };
      const ruler = { color: '#112233', position: 'right' };
      const input = { marker: fixture.marks[3].marker, overviewRulerOptions: ruler };
      if (boundary === 'overviewRulerOptions') {
        Object.defineProperty(input, boundary, { get() { stop(); return ruler; } });
      } else {
        const value = ruler[boundary];
        Object.defineProperty(ruler, boundary, { get() { stop(); return value; } });
      }
      fixture.term.registerDecoration(input);
      armed = true;
      fixture.flush(); fixture.flush();
      assert.equal(fixture.renderer._rulerOptions.length, 0);
      assert.equal(fixture.renderer._animationFrame, undefined);
      assert.equal(fixture.frames.size, 0);
      fixture.resetStats();
      fixture.renderer._queueRefresh(true, true); fixture.flush();
      assert.equal(fixture.stats.clears, 0);
      assert.equal(fixture.stats.zoneVisits, 0);
    });
  }
});

test('refresh callback errors propagate and leave later invalidations runnable', async t => {
  const fixture = await rulerFixture();
  t.after(() => fixture.dispose());
  let fail = false;
  const input = { marker: fixture.marks[3].marker, overviewRulerOptions: {
    get color() {
      if (fail) throw new Error('ruler-refresh-boundary');
      return '#112233';
    }, position: 'right',
  } };
  fixture.term.registerDecoration(input);
  fixture.flush();
  fail = true;
  fixture.renderer._queueRefresh();
  assert.throws(() => fixture.flush(), /ruler-refresh-boundary/);
  assert.equal(fixture.renderer._animationFrame, undefined);
  fail = false;
  fixture.add(8, '#00ff00');
  fixture.flush();
  assertFreshCanvas(fixture);
  assert.equal(fixture.frames.size, 0);
});
