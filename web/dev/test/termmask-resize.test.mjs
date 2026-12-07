// Real parser/reflow, TermMask and production callbacks; DOM/frame/API seams only.
// Renderer properties are checked here; WK pixels and trusted clipboard are not.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { TermMask } from '../../js/termmask.js';
import { api } from '../../js/api.js';
import { loadDecorationXterm, decorationHarness } from './support/xterm-decoration-harness.mjs';

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const hooks = [
  'this.term.onResize(', 'term.onWriteParsed(() => { if (!this.syncing',
  'term.buffer.onBufferChange(() => { this.setNewOutput',
].map(start => {
  const matches = source.split('\n').filter(line => line.trimStart().startsWith(start));
  assert.equal(matches.length, 1, start);
  return matches[0];
});
const scrollStart = source.indexOf('    term.onScroll(() => {');
const scrollEnd = source.indexOf('    term.buffer.onBufferChange(', scrollStart);
assert.ok(scrollStart > 0 && scrollEnd > scrollStart);
hooks.push(source.slice(scrollStart, scrollEnd));
const secret = 'TOKEN=abcd1234';
const turn = () => new Promise(setImmediate);
const ranges = mask => [...mask.decos].map(d => [d.marker.line, d.options.x, d.options.width]);

async function fixture(t, options = {}) {
  const previousWindow = globalThis.window;
  globalThis.window = { loomNative: { presentation: true } };
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const setTimer = globalThis.setTimeout;
  t.mock.method(globalThis, 'setTimeout', (fn, ms = 1, ...args) => setTimer(fn, ms, ...args));
  const requests = [];
  t.mock.method(api, 'redactSpans', lines => new Promise((resolve, reject) => {
    requests.push({ lines, fail() { reject(new Error('redaction unavailable')); }, answer() { resolve({ spans: lines.map(line => {
      const start = line.indexOf(secret);
      return start < 0 ? [] : [[start + 6, start + secret.length]];
    }) }); } });
  }));
  const term = new Terminal({ cols: 40, rows: 4, scrollback: 8, allowProposedApi: true, ...options });
  const pane = { term, syncing: false, remoteResize: false, resizeCalls: 0,
    sendResize() { this.resizeCalls++; }, setNewOutput() {}, setTopNote() {} };
  const mask = pane.mask = new TermMask(pane);
  const frames = [];
  let frameId = 0;
  vm.runInNewContext('(function(){const term=this.term, scrolledUp=()=>false;\n' +
    hooks.join('\n') + '\n}).call(pane)', { pane,
    requestAnimationFrame(fn) { frames.push(fn); return ++frameId; } });
  const { DecorationRenderer } = await loadDecorationXterm();
  const render = decorationHarness(DecorationRenderer, term);
  // resize can queue renderer work before the Pane's status RAF. Preserve
  // that ordering so a late Pane callback cannot conceal a one-frame gap.
  const refresh = () => { render.flush(); render.refresh(); for (const fn of frames.splice(0)) fn(); };
  t.after(() => {
    frames.length = 0; mask.dispose(); render.dispose(); term.dispose();
    if (previousWindow === undefined) delete globalThis.window; else globalThis.window = previousWindow;
  });
  return { term, pane, mask, requests, render, refresh,
    async write(text) {
      const done = new Promise(resolve => term.write(text, resolve));
      t.mock.timers.tick(1); await done; refresh();
    },
    scan() { t.mock.timers.tick(120); return requests.at(-1); },
    async answer(request = requests.at(-1)) { request.answer(); await turn(); refresh(); },
    async fail(request = requests.at(-1)) { request.fail(); await turn(); refresh(); },
    valueCells() {
      const lines = mask.touched(term, 0).lines.filter(line => line.text.includes(secret));
      assert.ok(lines.length, 'the original credential remains in the actual buffer');
      return lines.flatMap(line => {
        const start = line.text.indexOf(secret) + 6;
        return line.at.slice(start, start + 8);
      });
    },
    assertCovered({ visible = false } = {}) {
      refresh();
      const covers = [...mask.decos].filter(d => !d.marker.isDisposed);
      const cells = this.valueCells().filter(c => !visible ||
        (c.y >= term.buffer.active.viewportY && c.y < term.buffer.active.viewportY + term.rows));
      assert.ok(cells.length);
      const uncovered = cells.filter(c => !covers.some(d => d.marker.line === c.y &&
        c.x >= d.options.x && c.x < d.options.x + d.options.width &&
        ((c.y < term.buffer.active.viewportY || c.y >= term.buffer.active.viewportY + term.rows) ||
          d.element?.style.display === 'block')));
      assert.deepEqual(uncovered, [], 'every retained credential value cell must be covered');
    },
  };
}

for (const origin of ['local', 'remote', 'syncing']) {
  test(`${origin}: normal resize invalidates precise ranges synchronously and rescans current cells`, async t => {
    const f = await fixture(t);
    await f.write(' '.repeat(30) + secret + '\r\nsafe');
    await f.answer(f.scan());
    assert.deepEqual(ranges(f.mask), [[0, 36, 4], [1, 0, 4]]);
    const old = [...f.mask.decos], epoch = f.mask.epoch;
    f.pane.remoteResize = origin === 'remote'; f.pane.syncing = origin === 'syncing';
    let synchronous;
    const after = f.term.onResize(() => { synchronous = ranges(f.mask); });
    t.after(() => after.dispose());
    f.term.resize(80, 4);
    assert.equal(f.mask.epoch, epoch + 1);
    assert.deepEqual(synchronous, [[0, 0, 44]], 'the production callback rebuilds a coarse cover before returning');
    assert.ok(old.every(d => d.marker.isDisposed));
    assert.equal(f.pane.resizeCalls, origin === 'local' ? 1 : 0, 'remote/replay still never echoes a PTY resize');
    assert.equal(f.term.buffer.active.getLine(0).translateToString(true), ' '.repeat(30) + secret);
    f.assertCovered();
    const coarse = [...f.mask.decos], stableEpoch = f.mask.epoch;
    f.term.resize(80, 4);
    assert.equal(f.mask.epoch, stableEpoch, 'a repeated size is not a geometry change');
    assert.deepEqual([...f.mask.decos], coarse);
    await f.answer(f.scan());
    assert.deepEqual(ranges(f.mask), [[0, 36, 8]], 'the precise answer uses the new cell map');
    f.assertCovered();
    await f.write('\x1b[2J\x1b[H');
    assert.equal(f.mask.decos.size, 0); assert.equal(f.render.renderer._decorationElements.size, 0);
  });
}

test('ordinary overwrite keeps new coverage when an older safe reply arrives', async t => {
  const f = await fixture(t);
  await f.write('hello');
  const pending = f.scan(), epoch = f.mask.epoch;
  assert.ok(pending.lines.some(line => line.trimEnd() === 'hello'));
  assert.equal(f.mask.decos.size, 0, 'safe text needs no conservative cover');
  await f.write('\r' + secret);
  f.assertCovered();
  const before = ranges(f.mask);
  await f.answer(pending);
  console.log(JSON.stringify({ case: 'ordinary-overwrite', epochBefore: epoch, epochAfter: f.mask.epoch,
    text: f.term.buffer.active.getLine(0).translateToString(true), before, after: ranges(f.mask) }));
  assert.equal(f.mask.epoch, epoch, 'no geometry or buffer change fences this reply');
  assert.equal(f.term.buffer.active.getLine(0).translateToString(true), secret, 'the raw buffer is preserved');
  f.assertCovered();
  assert.ok(f.mask.done < f.term.buffer.active.length, 'changed content still needs a current fine answer');
  const current = f.scan();
  assert.notEqual(current, pending);
  assert.ok(current.lines.some(line => line.trimEnd() === secret));
  await f.answer(current);
  assert.deepEqual(ranges(f.mask), [[0, 6, 8]], 'only the current answer can narrow the new cover');
});

test('ordinary overwrite discards stale nonempty spans at another column', async t => {
  const f = await fixture(t);
  await f.write(secret); const pending = f.scan();
  await f.write('\rprefix ' + secret);
  f.assertCovered();
  await f.answer(pending); f.assertCovered();
  assert.ok(f.mask.done < f.term.buffer.active.length);
  await f.answer(f.scan());
  assert.deepEqual(ranges(f.mask), [[0, 13, 8]]);
  assert.equal(f.term.buffer.active.getLine(0).translateToString(true), 'prefix ' + secret);
});

test('ordinary overwrite uses current cells when the older fine request fails', async t => {
  const f = await fixture(t);
  await f.write('hello'); const pending = f.scan();
  await f.write('\r' + secret);
  await f.fail(pending); f.assertCovered();
  assert.ok(f.mask.retry); assert.equal(f.mask.done, 0);
  assert.deepEqual(ranges(f.mask), [[0, 0, 14]], 'failure protects the current value rather than the old five characters');
  await f.answer(f.scan());
  assert.equal(f.mask.retry, 0);
  assert.deepEqual(ranges(f.mask), [[0, 6, 8]]);
});

test('content invalidation retains covers after the output timer fired and hands off in one renderer pass', async t => {
  const f = await fixture(t);
  await f.write('hello'); f.term.resize(80, 4); const pending = f.scan();
  await f.write('\r' + secret);
  t.mock.timers.tick(120); // queued scan observes busy; there is no live timer guard now
  assert.equal(f.mask.timer, 0); assert.equal(f.mask.again, true);
  await f.answer(pending); f.assertCovered();
  assert.ok([...f.mask.decos].some(d => d.rough)); assert.ok(f.mask.timer);
  assert.equal(f.mask.done, 0);
  const current = f.scan();
  const passes = t.mock.method(f.render.renderer, '_doRefreshDecorations');
  current.answer(); await turn();
  f.render.flush(); // the next queued native renderer pass must already show fine covers
  assert.equal(passes.mock.callCount(), 1);
  assert.deepEqual([...f.mask.decos].map(d => [d.marker.line, d.options.x, d.options.width, d.element?.style.display]),
    [[0, 6, 8, 'block']]);
  assert.ok([...f.mask.decos].every(d => !d.rough));
  f.assertCovered();
});

test('surviving trim anchor still rejects overwritten logical content at shifted rows', async t => {
  const f = await fixture(t);
  await f.write('safe\r\n'.repeat(11) + 'hello');
  await f.answer(f.scan());
  await f.write('\rhello');
  const register = t.mock.method(f.term, 'registerMarker');
  const pending = f.scan(), anchor = register.mock.calls[0].result, before = anchor.line;
  const epoch = f.mask.epoch;
  await f.write('\r' + secret + '\r\nsafe\r\nsafe');
  assert.equal(anchor.isDisposed, false); assert.equal(anchor.line, before - 2);
  assert.equal(f.mask.epoch, epoch);
  f.assertCovered();
  await f.answer(pending); f.assertCovered();
  assert.ok(f.mask.done < f.term.buffer.active.length);
  await f.answer(f.scan());
  assert.deepEqual(ranges(f.mask), [[9, 6, 8]]);
  assert.equal(f.term.buffer.active.getLine(9).translateToString(true), secret);
});

test('surviving trim anchor accepts unchanged text and leaves appended rows pending', async t => {
  const f = await fixture(t);
  await f.write('safe\r\n'.repeat(11) + secret);
  await f.answer(f.scan());
  await f.write('\r' + secret); const pending = f.scan();
  await f.write('\r\nsafe');
  await f.answer(pending); f.assertCovered();
  assert.equal(f.mask.done, 11, 'the completed request end follows its anchor, not the old physical length');
  assert.ok([...f.mask.decos].every(d => !d.rough), 'matching content needs no new conservative cover');
  assert.deepEqual(ranges(f.mask), [[10, 6, 8]]);
  await f.answer(f.scan());
  assert.equal(f.mask.done, f.term.buffer.active.length);
});

test('repeated reflows discard late replies without replacing current coarse covers', async t => {
  const f = await fixture(t);
  await f.write(' '.repeat(30) + secret + '\r\nsafe');
  const before = f.scan();
  f.term.resize(80, 4); const middle = f.scan(); f.assertCovered();
  f.term.resize(30, 4); const current = f.scan(); f.assertCovered();
  assert.equal(f.requests.length, 3);
  const coarse = [...f.mask.decos];
  await f.answer(before); await f.answer(middle);
  assert.deepEqual([...f.mask.decos], coarse, 'old mappings cannot remove current covers');
  assert.equal(f.mask.done, 0); f.assertCovered();
  await f.answer(current); f.assertCovered();
  assert.ok([...f.mask.decos].every(d => !d.rough));
});

test('buffer switches and resize fence late normal/alternate replies', async t => {
  const f = await fixture(t);
  await f.write(secret + '\r\nsafe'); const normal = f.scan();
  await f.write('\x1b[?1049h\x1b[H' + secret); const alternate = f.scan();
  f.pane.remoteResize = true;
  f.term.resize(80, 4); const resized = f.scan(); f.assertCovered();
  assert.ok([...f.mask.decos].every(d => d.options.buffer === 'alternate'));
  await f.answer(normal); await f.answer(alternate); f.assertCovered();
  await f.write('\x1b[?1049l'); const restored = f.scan();
  const coarse = [...f.mask.decos];
  await f.answer(resized);
  assert.deepEqual([...f.mask.decos], coarse, 'an alternate answer cannot touch the restored normal buffer');
  await f.answer(restored); f.assertCovered();
  assert.ok([...f.mask.decos].every(d => d.options.buffer === 'normal' && !d.rough));
  assert.equal(f.pane.resizeCalls, 0);
});

test('N trim preserves scrollback-bottom anchor to narrow surviving rows; DPR only updates pixels', async t => {
  const f = await fixture(t);
  await f.write('ok\r\n'.repeat(10) + secret + '\r\nsafe');
  await f.answer(f.scan());
  f.term.resize(80, 4); const pending = f.scan();
  const epoch = f.mask.epoch, coarse = [...f.mask.decos], before = coarse[0].marker.line;
  f.term.options.scrollback = 20;
  f.term.options.scrollback = 4;
  assert.equal(f.pane.resizeCalls, 1, 'N changes do not produce fake resize events');
  assert.equal(f.mask.epoch, epoch); assert.ok(coarse[0].marker.line < before);
  f.assertCovered();
  await f.answer(pending);
  assert.ok([...f.mask.decos].every(d => !d.rough), 'surviving rows narrow directly from the shifted reply');
  assert.deepEqual(ranges(f.mask), [[6, 6, 8]]);
  f.assertCovered();
  const precise = [...f.mask.decos], asks = f.requests.length;
  f.render.renderService.dimensions.css.cell = { width: 12, height: 20 };
  f.render.renderService.onDimensionsChange.fire();
  f.render.renderer._coreBrowserService.onDprChange.fire(); f.refresh();
  assert.equal(f.mask.epoch, epoch); assert.equal(f.requests.length, asks);
  assert.deepEqual([...f.mask.decos], precise);
  assert.equal(precise[0].element.style.width, '96px');
  assert.equal(precise[0].element.style.height, '20px');
});

test('resize protects the current history viewport without synchronously scanning all scrollback', async t => {
  const f = await fixture(t, { scrollback: 100 });
  await f.write(' '.repeat(30) + secret + '\r\n' + 'safe\r\n'.repeat(60));
  await f.answer(f.scan());
  f.term.scrollToTop(); f.refresh();
  assert.equal(f.term.buffer.active.viewportY, 0);
  const getLine = t.mock.method(f.term.buffer.active, 'getLine');
  const asks = f.requests.length;
  f.term.resize(80, 4);
  assert.ok(getLine.mock.callCount() < 30, 'synchronous rebuild reads only the viewport and its wrapped boundary');
  assert.equal(f.requests.length, asks, 'the full scan is deferred');
  f.assertCovered();
  await f.answer(f.scan()); f.assertCovered();
});

test('scrolling to other history while a resize answer is pending covers that window before render', async t => {
  const f = await fixture(t, { scrollback: 100 });
  await f.write(' '.repeat(30) + secret + '\r\n' + 'safe\r\n'.repeat(30) + secret + '\r\n' + 'safe\r\n'.repeat(30));
  await f.answer(f.scan());
  f.term.scrollToTop(); f.refresh();
  f.term.resize(80, 4); const pending = f.scan();
  f.assertCovered({ visible: true });
  const other = f.valueCells().at(-1).y;
  assert.ok(other > f.term.rows);
  const asks = f.requests.length;
  const rough = t.mock.method(f.mask, 'rough');
  f.term.scrollToLine(other);
  assert.equal(rough.mock.callCount(), 1, 'the new viewport is protected synchronously');
  f.term.options.scrollback = 101; f.term.options.scrollback = 100;
  assert.equal(rough.mock.callCount(), 3, 'same-window notifications recheck cells that trim or recycling can replace');
  f.assertCovered({ visible: true });
  assert.equal(rough.mock.callCount(), 3, 'the already queued renderer sees the coarse cover without a later Pane RAF');
  assert.equal(f.requests.length, asks, 'scrolling does not start another full scan');
  await f.answer(pending); f.assertCovered();
});

test('N trim replaces a top history window at the same viewportY while a resize answer waits', async t => {
  const f = await fixture(t, { scrollback: 100 });
  await f.write(' '.repeat(30) + secret + '\r\n' + 'safe\r\n'.repeat(30) + secret + '\r\n' + 'safe\r\n'.repeat(5));
  await f.answer(f.scan());
  f.term.scrollToTop(); f.refresh();
  f.term.resize(80, 4); const pending = f.scan();
  const epoch = f.mask.epoch;
  assert.equal(f.term.buffer.active.viewportY, 0);
  f.term.options.scrollback = 4;
  assert.equal(f.term.buffer.active.viewportY, 0, 'trim clamps the replacement window to the same Y');
  assert.equal(f.mask.epoch, epoch); assert.equal(f.pane.resizeCalls, 1);
  f.assertCovered({ visible: true });
  await f.answer(pending);
  assert.ok([...f.mask.decos].every(d => !d.rough), 'surviving replacement rows narrow directly from the shifted reply');
  assert.deepEqual(ranges(f.mask), [[1, 6, 8]]);
  f.assertCovered({ visible: true });
});

test('full scrollback trim (scrollback = 0) disposes scrollback-bottom anchor, preserves replacement covers, and rescans after SCAN_DELAY', async t => {
  const f = await fixture(t, { scrollback: 100 });
  await f.write(' '.repeat(30) + secret + '\r\n' + 'safe\r\n'.repeat(30) + secret + '\r\n' + 'safe');
  await f.answer(f.scan());
  f.term.scrollToTop(); f.refresh();
  f.term.resize(80, 4); const pending = f.scan();
  const epoch = f.mask.epoch;
  f.term.options.scrollback = 0;
  assert.equal(f.mask.epoch, epoch);
  f.assertCovered({ visible: true });
  const coarse = [...f.mask.decos];
  const asksBefore = f.requests.length;
  await f.answer(pending);
  assert.deepEqual([...f.mask.decos], coarse, 'a disposed anchor cannot apply an old reply');
  assert.equal(f.mask.done, 0);
  t.mock.timers.tick(10);
  assert.equal(f.requests.length, asksBefore, 'disposed anchor backs off to SCAN_DELAY instead of 0ms livelock');
  await f.answer(f.scan());
  assert.ok([...f.mask.decos].every(d => !d.rough));
  f.assertCovered({ visible: true });
});
