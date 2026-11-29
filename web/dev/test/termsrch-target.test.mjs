import test from 'node:test';
import assert from 'node:assert/strict';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';
import { SearchAddon } from '../../js/termsrch-addon.js';
import { SearchWorkerClient, SearchCancelled } from '../../js/termsrch-client.js';
import { snapshotBuffer, mapBufferMatches, makeMatcher, pickBufferMatch } from '../../js/termsrch-model.js';
import { NodeSearchWorker } from '../termsrch-worker-node.mjs';
import { stubSelection } from '../termsrch-selection-stub.mjs';

const theme = { matchBackground: '#ff0', activeMatchBackground: '#f00' };
const options = { decorations: theme };
const write = (term, text) => new Promise(resolve => {
  const off = term.onWriteParsed(() => { off.dispose(); resolve(); }); term.write(text);
});
async function fixture(t, input, settings = {}) {
  const term = new Terminal({ allowProposedApi: true, cols: 12, rows: 6, scrollback: 5000, ...settings });
  term.loadAddon(new Unicode11Addon()); term.unicode.activeVersion = '11'; stubSelection(term);
  const workers = [], factory = () => { const w = new NodeSearchWorker(); workers.push(w); return w; };
  const client = new SearchWorkerClient({ workerFactory: factory });
  t.after(async () => {
    client.dispose(); term.dispose(); await Promise.all(workers.map(w => w.exited));
    assert.ok(workers.every(w => w.terminated && Number.isInteger(w.exitCode)));
  });
  await write(term, input);
  return { term, client, workers, factory };
}
function request(snapshot, query, extra = {}, hint) {
  return { kind: 'buffer', text: snapshot.text, lineStarts: snapshot.lines.map(line => line.start),
    modelURL: '/js/termsrch-model.js?v=test-content-hash', query, ...extra, hint };
}
const shape = hit => hit && [hit.row, hit.x, hit.size, hit.lineText];

test('worker target uses the shared context/ordinal selector and preserves full-map results', async t => {
  const hints = [undefined, {}, { occurrence: -1 }, { occurrence: 0 }, { occurrence: 1 }, { occurrence: 2 },
    { occurrence: 3 }, { occurrence: 99 }, { occurrence: 1.5 }, { text: 'missing', occurrence: 1 },
    { text: 'a xx', occurrence: 1 }, { text: 'a xx', occurrence: 3 },
    { text: '\u3000 a xx\t', occurrence: 4 }, { text: 'a zz', occurrence: 0 }];
  const cases = [
    ['repeated contexts and later better context', 'a xx\r\na yy\r\na xx\r\na zz\r\na xx', 12, [['a', {}]]],
    ['wide filler', 'abc中Z', 4, [['c中', {}], ['中', {}]]],
    ['actual last-column space', 'abc 中Z', 4, [['c 中', {}], [' ', {}]]],
    ['Unicode partial endpoints', 'A😀中e\u0301Z', 12, [['\ud83d', { regex: true }], ['\ude00', { regex: true }], ['\u0301', {}], ['😀中e\u0301', {}]]],
    ['newlines and positive-only ordinals', 'one\r\n\r\ntwo', 12, [['\\n', { regex: true }], ['one\\s+two', { regex: true }], ['two|(?=o)', { regex: true }], ['(?:)', { regex: true }], ['', {}]]],
    ['fold expansion', 'aİa', 12, [['a', {}], ['a', { caseSensitive: true }], ['a+', { regex: true }], ['İ', {}], ['\u0307', {}]]],
    ['Unicode context trimming', '  aa\u3000\r\naa\r\n', 12, [['a', {}], ['a+', { regex: true }]]],
    ['long soft wrap', 'x'.repeat(4000) + 'needle', 80, [['needle', {}]]],
  ];
  for (const [name, input, cols, queries] of cases) await t.test(name, async t => {
    const f = await fixture(t, input, { cols });
    const snapshot = snapshotBuffer(f.term);
    for (const [query, opts] of queries) {
      const full = mapBufferMatches(snapshot, makeMatcher(query, opts)(snapshot.text));
      for (const hint of hints) {
        const expected = pickBufferMatch(full, hint);
        const result = await f.client.run(request(snapshot, query, opts, hint));
        assert.deepEqual(Object.keys(result), ['range']);
        const mapped = mapBufferMatches(snapshot, result.range ? [result.range] : []);
        assert.equal(mapped.length, expected ? 1 : 0);
        assert.deepEqual(shape(mapped[0] || null), shape(expected), JSON.stringify({ name, query, hint }));
        assert.equal(f.workers.at(-1).replyRangeCount, expected ? 1 : 0);
      }
    }
  });
});

test('target tie/fallback and case-fold bounds have hand-selected coordinates', async t => {
  const f = await fixture(t, 'a xx\r\na yy\r\na xx\r\na zz\r\na xx');
  const snapshot = snapshotBuffer(f.term);
  for (const [hint, row] of [[{ text: 'a xx', occurrence: 1 }, 0], [{ text: 'a xx', occurrence: 3 }, 2],
    [{ text: 'a zz', occurrence: 0 }, 3], [{ text: 'absent', occurrence: 4 }, 4], [{ occurrence: 99 }, 0]]) {
    const { range } = await f.client.run(request(snapshot, 'a', {}, hint));
    assert.equal(mapBufferMatches(snapshot, [range])[0].row, row);
  }
  const g = await fixture(t, 'aİa');
  const folded = snapshotBuffer(g.term);
  // The old literal matcher reports a folded index beyond the original
  // first line; mapping consumes the newline there. Use a one-line terminal
  // below to exercise a genuinely out-of-bounds final match and fallback.
  const single = await fixture(t, 'aİa', { rows: 1 });
  const one = snapshotBuffer(single.term);
  assert.equal(one.text, 'aİa');
  const { range } = await single.client.run(request(one, 'a', {}, { occurrence: 1 }));
  assert.deepEqual(range, [0, 1]);
  const second = await single.client.run(request(one, 'a', { caseSensitive: true }, { occurrence: 1 }));
  assert.deepEqual(second.range, [2, 3]);
  const foldedTarget = await g.client.run(request(folded, 'a', {}, { occurrence: 1 }));
  assert.deepEqual(shape(mapBufferMatches(folded, foldedTarget.range ? [foldedTarget.range] : [])[0]),
    shape(pickBufferMatch(mapBufferMatches(folded, makeMatcher('a')(folded.text)), { occurrence: 1 })));
});

test('invalid regex and timeout release the reader and restore full manual recovery', async t => {
  for (const failure of ['invalid', 'timeout']) await t.test(failure, async t => {
    const f = await fixture(t, 'hit\r\n'.repeat(5023) + 'a'.repeat(32) + '!', { cols: 80, rows: 24 });
    const clear = f.term.clear, reset = f.term.reset;
    const addon = new SearchAddon({ workerFactory: f.factory }); f.term.loadAddon(addon);
    await addon.findNext('hit', options);
    const retired = addon.reader;
    if (failure === 'timeout') addon.client.deadline = 300;
    await assert.rejects(addon.findNext(failure === 'invalid' ? '[' : '^(a+)+$', { ...options, regex: true }), failure === 'invalid' ? /regular expression/i : /超时/);
    assert.equal(addon.reader, null); assert.equal(addon.lastRead, null); assert.equal(addon.desired, null);
    assert.equal(addon.client.worker, null); assert.equal(addon.refreshTimer, null);
    assert.equal(retired.rows.size, 0); assert.equal(retired.ops.length, 0); assert.equal(retired.dirty.size, 0);
    assert.equal(f.term.clear, clear); assert.equal(f.term.reset, reset);
    for (let batch = 1; batch <= 32; batch++) {
      await write(f.term, '\r\nbackground\r\n'.repeat(16));
      if ([8, 16, 32].includes(batch)) {
        assert.equal(retired.ops.length, 0); assert.equal(addon.reader, null); assert.equal(f.workers.length, 1);
      }
    }
    addon.client.deadline = 2000;
    assert.equal(await addon.findNext('hit', options), true);
    assert.notEqual(addon.reader, retired);
    assert.equal(f.workers.at(-1).requests.at(-1).fullRows, 5024);
    assert.equal(f.workers.at(-1).requests.at(-1).patchRows, 0);
  });
});

test('an old error cannot release the reader or queue of a newer query', async () => {
  const term = new Terminal({ allowProposedApi: true, cols: 12, rows: 3 }); stubSelection(term);
  await write(term, 'hit');
  const worker = { postMessage(data) { this.request = data; }, terminate() {} };
  const addon = new SearchAddon({ workerFactory: () => worker }); term.loadAddon(addon);
  const result = { matches: [{ term: 'hit', row: 0, col: 0, size: 3 }], selected: { term: 'hit', row: 0, col: 0, size: 3 } };
  try {
    const old = addon.findNext('[', { ...options, regex: true }), rejected = assert.rejects(old, SearchCancelled);
    worker.onmessage({ data: { id: worker.request.id, error: 'invalid regular expression' } });
    const fresh = addon.findNext('hit', options), reader = addon.reader;
    await rejected; assert.equal(addon.reader, reader); assert.ok(addon.client.pending);
    worker.onmessage({ data: { id: worker.request.id, result } });
    assert.equal(await fresh, true); assert.equal(term.getSelection(), 'hit'); assert.equal(addon.reader, reader);
  } finally { term.dispose(); }
});

test('workspace regex deadline really terminates and permits a safe target afterwards', async t => {
  const f = await fixture(t, 'a'.repeat(32) + '!', { rows: 1, cols: 40 });
  const snapshot = snapshotBuffer(f.term);
  await f.client.run(request(snapshot, 'a'));
  f.client.deadline = 300;
  let beats = 0; const timer = setInterval(() => beats++, 10);
  try { await assert.rejects(f.client.run(request(snapshot, '^(a+)+$', { regex: true })), /超时/); }
  finally { clearInterval(timer); }
  assert.ok(beats >= 5); assert.equal(f.workers[0].terminated, true); await f.workers[0].exited;
  f.client.deadline = 2000;
  assert.deepEqual(await f.client.run(request(snapshot, '!')), { range: [32, 33] });
});
