// node --test web/dev/test/ — compact-recall-model.js: FT36-01/FT48-03
// 「刚压缩过（第 N 次）· 回顾我的要求」.
import test from 'node:test';
import assert from 'node:assert/strict';
import { compactionsGrown, recallItems, chosenTexts, loadPins, setPin, recallHint, RECALL_MAX, PIN_RUNS } from '../../js/compact-recall-model.js';

test('compactionsGrown: a run whose Usage.Compactions grew, Claude and Codex alike; the first sight is a baseline', () => {
  const seen = new Map();
  const card = (run, n, engine = 'claude') => ({ run, engine, usage: n === null ? {} : { compactions: n } });
  assert.deepEqual(compactionsGrown(seen, [card('a', 3), card('b', 0, 'codex'), card('c', null)]), []); // opened after 3: nothing to say
  assert.deepEqual(compactionsGrown(seen, [card('a', 3), card('b', 1, 'codex')]), [{ run: 'b', n: 1 }]);
  assert.deepEqual(compactionsGrown(seen, [card('a', 5), card('b', 1, 'codex')]), [{ run: 'a', n: 5 }]); // two at once: one hint, the latest count
  assert.deepEqual(compactionsGrown(seen, [card('a', 2)]), []); // a resumed run counting again from fewer: not a compaction
  assert.deepEqual(compactionsGrown(seen, [card('a', 3)]), [{ run: 'a', n: 3 }]);
  assert.deepEqual(compactionsGrown(seen, null), []);
});

test('recallItems: own words newest first, ≤ 20, Argo\'s 「继续」 left out; a Leader uses its ledger open/doing; pins come checked', () => {
  const turns = [...Array(25)].map((_, i) => ({ nativeId: 'n' + i, text: `要求 ${i}`, at: `2026-11-06T0${Math.floor(i / 10)}:${String(i % 10).padStart(2, '0')}:00Z` }));
  turns.push({ nativeId: 'auto', text: '继续', by: 'argo' }, { nativeId: 'blank', text: '  ' });
  const pins = new Set(['turn:n24', 'turn:n3']);
  const items = recallItems({ turns, pins });
  assert.equal(items.length, RECALL_MAX);
  assert.deepEqual(items.slice(0, 2).map((i) => [i.key, i.checked]), [['turn:n24', true], ['turn:n23', false]]);
  assert.ok(!items.some((i) => i.key === 'turn:auto' || i.key === 'turn:blank'));
  assert.ok(!items.some((i) => i.key === 'turn:n3'), 'a pin older than the 20 shown is not shown');
  const ledger = { items: [
    { id: 'r1', summary: '只改 handler', text: '只改 handler 层，不要动 idl', status: 'doing', created: '2026-11-06T01:00:00Z' },
    { id: 'r2', summary: '已做完', status: 'done', created: '2026-11-06T02:00:00Z' },
    { id: 'r3', summary: '测试要精简', status: 'open', created: '2026-11-06T03:00:00Z' },
  ] };
  assert.deepEqual(recallItems({ turns, ledger, leader: true, pins: new Set(['ledger:r1']) }).map((i) => [i.key, i.text, i.checked]),
    [['ledger:r3', '测试要精简', false], ['ledger:r1', '只改 handler 层，不要动 idl', true]]);
  assert.equal(recallItems({ turns, ledger: null, leader: true }).length, RECALL_MAX, 'a Leader whose ledger cannot be read falls back to its own words');
});

test('chosenTexts: the ticked ones, oldest first (the order they were said)', () => {
  const items = [{ key: 'c', text: '三' }, { key: 'b', text: '二' }, { key: 'a', text: '一' }];
  assert.deepEqual(chosenTexts(items, new Set(['a', 'c'])), ['一', '三']);
  assert.deepEqual(chosenTexts(items, new Set()), []);
});

test('pins: per run, kept across loads, unpinned removed, oldest runs dropped past PIN_RUNS', () => {
  const store = new Map(); const storage = { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v) };
  const pins = loadPins(storage, 'k');
  setPin(pins, storage, 'k', 'run1', 'turn:a', true);
  setPin(pins, storage, 'k', 'run1', 'turn:b', true);
  setPin(pins, storage, 'k', 'run1', 'turn:a', false);
  assert.deepEqual([...loadPins(storage, 'k').get('run1')], ['turn:b']);
  for (let i = 0; i < PIN_RUNS + 3; i++) setPin(pins, storage, 'k', 'r' + i, 'turn:x', true);
  const back = loadPins(storage, 'k');
  assert.equal(back.size, PIN_RUNS);
  assert.ok(!back.has('run1') && back.has('r' + (PIN_RUNS + 2)));
  assert.equal(loadPins({ getItem: () => '{bad' }, 'k').size, 0);
  assert.equal(loadPins(storage, null).size, 0);
});

test('recallHint: one line for the pane head', () => {
  assert.equal(recallHint(3), '刚压缩过（第 3 次）· 回顾我的要求');
});
