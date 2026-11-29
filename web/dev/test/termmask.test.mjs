// node --test web/dev/test/ — FT124-03: covering credentials in terminal text while presenting.
import test from 'node:test';
import assert from 'node:assert/strict';
import { logicalLines, coverRanges, presenting, MASK_BATCH } from '../../js/termmask-model.js';

// Rows as xterm cells: a wide character takes two columns (the second width 0).
const row = (s, wrapped = false) => {
  const cells = [];
  for (const ch of s) {
    const wide = /\p{Script=Han}/u.test(ch);
    cells.push({ chars: ch, width: wide ? 2 : 1 });
    if (wide) cells.push({ chars: '', width: 0 });
  }
  return { cells, wrapped };
};

test('logical lines join wrapped rows; every UTF-16 index knows its row and column', () => {
  const rows = [row('ok'), row('export TOKEN=ab'), row('cd12 中x', true), row('next')];
  const lines = logicalLines((y) => rows[y], 0, rows.length);
  assert.deepEqual(lines.map((l) => [l.y, l.text]), [[0, 'ok'], [1, 'export TOKEN=abcd12 中x'], [3, 'next']]);
  const l = lines[1];
  assert.deepEqual(l.at[13], { y: 1, x: 13, w: 1 }, 'a');
  assert.deepEqual(l.at[15], { y: 2, x: 0, w: 1 }, 'c, first cell of the wrapped row');
  assert.deepEqual(l.at[20], { y: 2, x: 5, w: 2 }, '中 is two columns');
  assert.deepEqual(l.at[21], { y: 2, x: 7, w: 1 });
  const emoji = logicalLines(() => ({ cells: [{ chars: '😀', width: 2 }, { chars: '', width: 0 }, { chars: 'k', width: 1 }], wrapped: false }), 0, 1)[0];
  assert.equal(emoji.text, '😀k');
  assert.deepEqual([emoji.at[0], emoji.at[1], emoji.at[2]], [{ y: 0, x: 0, w: 2 }, { y: 0, x: 0, w: 2 }, { y: 0, x: 2, w: 1 }], 'a surrogate pair is one cell');
});

test('a scan starting inside a wrapped line goes back to its first row', () => {
  const rows = [row('a'), row('TOKEN=ab'), row('cd', true), row('cd', true)];
  assert.deepEqual(logicalLines((y) => rows[y], 3, 4).map((l) => [l.y, l.text]), [[1, 'TOKEN=abcdcd']]);
});

test('cover ranges: one per row a span touches, in columns', () => {
  const rows = [row('export TOKEN=ab'), row('cd12 中x', true)];
  const [l] = logicalLines((y) => rows[y], 0, 2);
  assert.deepEqual(coverRanges(l, [[13, 19]]), [{ y: 0, x: 13, width: 2 }, { y: 1, x: 0, width: 4 }]);
  assert.deepEqual(coverRanges(l, [[20, 22]]), [{ y: 1, x: 5, width: 3 }], 'wide cell counted in full');
  assert.deepEqual(coverRanges(l, [[5, 5], [30, 40]]), [], 'empty and out-of-range spans');
});

test('presenting follows the Mac shell state (FT124-02 loomNative.presentation)', () => {
  assert.equal(presenting({}), false);
  assert.equal(presenting({ loomNative: { presentation: true } }), true);
  assert.equal(presenting({ loomNative: { presentation: 'yes' } }), false);
  assert.ok(MASK_BATCH > 0 && MASK_BATCH <= 2000, 'within Argo’s per-request limit');
});

// BG238-01: TermMask over a fake xterm; loomd's answer is a stub that can fail.
const { TermMask, maskField, RETRY_MS } = await import('../../js/termmask.js');
const { api } = await import('../../js/api.js');
const presentingNow = () => { globalThis.window = { loomNative: { presentation: true } }; };

function fakeTerm(texts, cols = 20) {
  const b = { length: texts.length, baseY: 0, viewportY: 0, cursorY: texts.length - 1, getNullCell: () => ({}) };
  // Public line wrappers are fresh; the native row identity survives edits.
  const rows = [];
  b.getLine = (y) => texts[y] == null ? null : { _line: rows[y] ||= {}, isWrapped: false, getCell: (x) => ({ getChars: () => texts[y][x] || '', getWidth: () => 1 }) };
  const t = { rows: texts.length, cols, buffer: { active: b }, decos: [] };
  t.registerMarker = (off) => ({ line: b.baseY + b.cursorY + off, isDisposed: false, dispose() { this.isDisposed = true; } });
  t.registerDecoration = ({ marker, x, width }) => {
    const d = { marker, x, width, gone: [], onRender() {}, onDispose(f) { d.gone.push(f); }, dispose() { t.decos.splice(t.decos.indexOf(d), 1); d.gone.forEach((f) => f()); } };
    t.decos.push(d);
    return d;
  };
  return t;
}
const shown = (t) => t.decos.map((d) => [d.marker.line, d.x, d.width]).sort((a, b) => a[0] - b[0]);
const flush = () => new Promise((r) => setImmediate(r));

test('BG238-01 argo failing: lines covered whole, nothing marked asked, asked again until it answers', async (t) => {
  presentingNow();
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const term = fakeTerm(['ok', 'TOKEN=abcd1234', '']);
  const m = new TermMask({ term });
  t.after(() => m.dispose()); // a failed assert must not leave a retry running
  const asks = [];
  let fail = true;
  t.mock.method(api, 'redactSpans', async (lines) => { asks.push(lines); if (fail) throw new Error('loomd'); return { spans: lines.map((l) => (l.startsWith('TOKEN=') ? [[6, 14]] : [])) }; });
  await m.scan();
  assert.deepEqual(asks.map((a) => a.map((l) => l.trimEnd())), [['ok', 'TOKEN=abcd1234', '']]);
  assert.deepEqual(shown(term), [[0, 0, 2], [1, 0, 14]], 'every non-empty line covered up to its last character');
  assert.equal(m.done, 0, 'the rows count as not asked about');
  t.mock.timers.tick(RETRY_MS[0]);
  await flush();
  assert.equal(asks.length, 2, 'asked again after the first wait');
  t.mock.timers.tick(RETRY_MS[0]);
  await flush();
  assert.equal(asks.length, 2, 'the second wait is longer');
  fail = false;
  t.mock.timers.tick(RETRY_MS[1] - RETRY_MS[0]);
  await flush();
  assert.equal(asks.length, 3);
  assert.deepEqual(shown(term), [[1, 6, 8]], 'only the credential stays covered');
  assert.equal(m.done, 3);
  t.mock.timers.tick(RETRY_MS.at(-1) * 2);
  await flush();
  assert.equal(asks.length, 3, 'no more retries once answered');
});

test('BG238-01 one request at a time: output during it is asked about after', async (t) => {
  presentingNow();
  const term = fakeTerm(['a', 'b']);
  const m = new TermMask({ term });
  t.after(() => m.dispose()); // a failed assert must not leave a retry running
  let release;
  const asks = [];
  t.mock.method(api, 'redactSpans', (lines) => { asks.push(lines); return asks.length === 1 ? new Promise((r) => { release = () => r({ spans: [[], []] }); }) : Promise.resolve({ spans: lines.map(() => []) }); });
  const first = m.scan();
  await m.scan();
  assert.equal(asks.length, 1, 'no second request while the first waits');
  t.mock.timers.enable({ apis: ['setTimeout'] });
  release();
  await first;
  t.mock.timers.tick(200);
  await flush();
  assert.equal(asks.length, 2, 'the output that came meanwhile is asked about');
});

test('BG238-01 a field whose check fails is shown as dots and checked again', async (t) => {
  presentingNow();
  t.mock.timers.enable({ apis: ['setTimeout'] });
  globalThis.MutationObserver ??= class { observe() {} disconnect() {} };
  const cls = new Set();
  const el = { value: 'sk-x', classList: { remove: (c) => cls.delete(c), toggle: (c, on) => (on ? cls.add(c) : cls.delete(c)) }, addEventListener() {}, removeEventListener() {} };
  let fail = true;
  const asks = [];
  t.mock.method(api, 'redactSpans', async (lines) => { asks.push(lines); if (fail) throw new Error('loomd'); return { spans: [[]] }; });
  const stop = maskField(el);
  t.after(stop);
  await flush();
  assert.ok(cls.has('mask-secret'), 'unknown → covered');
  fail = false;
  t.mock.timers.tick(RETRY_MS[0]);
  await flush();
  assert.equal(asks.length, 2);
  assert.ok(!cls.has('mask-secret'), 'argo answered: nothing to cover');
});

// BG270-01: new output is not drawn bare while loomd is asked.
test('BG270-01 new output: a credential line is covered whole at once, then just the credential', async (t) => {
  presentingNow();
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const texts = ['ok', 'ls'];
  const term = fakeTerm(texts);
  const m = new TermMask({ term });
  t.after(() => m.dispose()); // a failed assert must not leave a retry running
  const answers = [];
  t.mock.method(api, 'redactSpans', (lines) => new Promise((r) => answers.push(() => r({ spans: lines.map((l) => (l.startsWith('TOKEN=') ? [[6, 14]] : [])) }))));
  texts[1] = 'TOKEN=abcd1234';
  m.output();
  assert.deepEqual(shown(term), [[1, 0, 14]], 'covered before argo answers; the plain line is not');
  t.mock.timers.tick(200);
  answers.shift()();
  await flush();
  assert.deepEqual(shown(term), [[1, 6, 8]], "Argo's answer narrows it to the value");
  m.output();
  assert.deepEqual(shown(term), [[1, 6, 8]], 'the same text again: the answer stays');
});

test('BG270-01 a covered line that scrolled off before the answer is still asked about', async (t) => {
  presentingNow();
  const texts = ['a', 'b', 'c'];
  const term = fakeTerm(texts);
  const m = new TermMask({ term });
  t.after(() => m.dispose()); // a failed assert must not leave a retry running
  t.mock.method(api, 'redactSpans', async (lines) => ({ spans: lines.map((l) => (l.startsWith('TOKEN=') ? [[6, 14]] : [])) }));
  await m.scan();
  texts[1] = 'TOKEN=abcd1234'; // rewritten in place, above what was asked about
  m.output();
  assert.deepEqual(shown(term), [[1, 0, 14]]);
  texts.push('d', 'e', 'f');
  Object.assign(term.buffer.active, { length: 6, baseY: 3 }); // row 1 is above the screen now
  await m.scan();
  assert.deepEqual(shown(term), [[1, 6, 8]]);
});

test('BG270-01 starting the presentation covers the screen before argo answers', (t) => {
  presentingNow();
  t.mock.timers.enable({ apis: ['setTimeout'] });
  t.mock.method(api, 'redactSpans', () => new Promise(() => {}));
  const term = fakeTerm(['TOKEN=abcd1234', 'ok']);
  const m = new TermMask({ term });
  t.after(() => m.dispose()); // a failed assert must not leave a retry running
  m.restart();
  assert.deepEqual(shown(term), [[0, 0, 14]]);
});
