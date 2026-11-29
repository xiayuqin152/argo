// node --test web/dev/test/termsrch-selector.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import * as model from '../../js/termsrch-model.js';

const { pickBufferMatch, pickBufferMatchFrom } = model;

function candidates(contexts) {
  return contexts.map((lineText, i) => Object.freeze({
    lineText, range: Object.freeze([i * 3, i * 3 + 2]), payload: Object.freeze({ id: i }),
  }));
}

test('streaming selector is exported', () => {
  assert.equal(typeof pickBufferMatchFrom, 'function');
});

test('array and streaming selectors share context and ordinal choices', async (t) => {
  const cases = [
    ['context beats ordinal', ['panic first', 'panic second'], { occurrence: 1, text: 'panic first' }, 0],
    ['missing context uses ordinal', ['panic first', 'panic second'], { occurrence: 1, text: 'gone' }, 1],
    ['out of range falls back to first', ['panic first', 'panic second'], { occurrence: 9, text: 'gone' }, 0],
    ['empty input', [], {}, null],
    ['duplicate context at ordinal', ['FAIL x', 'FAIL x', 'FAIL x'], { occurrence: 2, text: 'FAIL x' }, 2],
    ['closest later context', ['hit', 'other', 'other', 'other', 'hit'], { occurrence: 3, text: 'hit' }, 4],
    ['closest earlier context', ['other', 'hit', 'other', 'other', 'other', 'hit'], { occurrence: 2, text: 'hit' }, 1],
    ['equal distance keeps earlier', ['hit', 'other', 'other', 'other', 'hit'], { occurrence: 2, text: 'hit' }, 0],
    ['context beyond ordinal still wins', ['other', 'other', 'hit'], { occurrence: 0, text: 'hit' }, 2],
    ['out of range still prefers nearest context', ['hit', 'other', 'hit'], { occurrence: 9, text: 'hit' }, 2],
    ['negative ordinal uses first context', ['other', 'hit', 'hit'], { occurrence: -2, text: 'hit' }, 1],
    ['fractional ordinal uses first context', ['other', 'hit', 'hit'], { occurrence: 2.5, text: 'hit' }, 1],
    ['string ordinal is invalid', ['first', 'second'], { occurrence: '1', text: 'gone' }, 0],
    ['NaN ordinal is invalid', ['first', 'second'], { occurrence: NaN }, 0],
    ['infinite ordinal is invalid', ['first', 'second'], { occurrence: Infinity }, 0],
    ['missing ordinal uses first context', ['other', 'hit', 'hit'], { text: 'hit' }, 1],
    ['empty text uses ordinal', ['first', 'second'], { occurrence: 1, text: '' }, 1],
    ['whitespace text uses ordinal', ['first', 'second'], { occurrence: 1, text: '\t\n\u3000' }, 1],
    ['invalid ordinal without context uses first', ['first', 'second'], { occurrence: -1 }, 0],
    ['null match uses first', ['first', 'second'], null, 0],
    ['undefined match uses first', ['first', 'second'], undefined, 0],
    ['negative zero is ordinal zero', ['first', 'second'], { occurrence: -0 }, 0],
    ['Unicode context trims input whitespace', ['other', '中😀e\u0301'], { occurrence: 0, text: '\u00a0\u3000中😀e\u0301\t' }, 1],
    ['context preserves internal whitespace', ['c中', 'c 中'], { occurrence: 0, text: ' c 中 ' }, 1],
    ['candidate context is not trimmed', [' hit ', 'hit'], { occurrence: 0, text: ' hit ' }, 1],
    ['Unicode context is compared exactly', ['é', 'e\u0301'], { occurrence: 0, text: 'e\u0301' }, 1],
    ['falsey numeric text is empty', ['0', 'other'], { occurrence: 1, text: 0 }, 1],
    ['string zero is a context', ['0', 'other'], { occurrence: 1, text: '0' }, 0],
  ];
  for (const [name, contexts, match, expectedIndex] of cases) {
    await t.test(name, () => {
      const list = candidates(contexts);
      const expected = expectedIndex === null ? null : list[expectedIndex];
      assert.equal(pickBufferMatch(list, match), expected);
      assert.equal(pickBufferMatchFrom(list.values(), match), expected);
    });
  }
});

test('array picker keeps its array-only and empty guards', () => {
  const unread = { get occurrence() { assert.fail('guard should run before reading match'); } };
  const unconsumed = { [Symbol.iterator]() { assert.fail('non-array should not be iterated'); } };
  for (const input of [null, undefined, {}, 'text', new Set(candidates(['hit'])), unconsumed, []]) {
    assert.equal(pickBufferMatch(input, unread), null);
  }
});

test('streaming selector returns null for an empty single-use generator', () => {
  let closed = false;
  function* empty() {
    try { return; } finally { closed = true; }
  }
  assert.equal(pickBufferMatchFrom(empty(), { text: 'hit', occurrence: 3 }), null);
  assert.equal(closed, true);
});

test('streaming selector preserves opaque records without cell coordinates or context', () => {
  const first = Object.freeze({ range: Object.freeze([0, 1]), payload: Symbol('first') });
  const second = Object.freeze({ range: Object.freeze([3, 7]), payload: Symbol('second') });
  assert.equal(pickBufferMatchFrom([first, second].values(), { occurrence: 1, text: 'missing' }), second);
  assert.equal(pickBufferMatchFrom([first, second].values(), { occurrence: 8 }), first);
});

test('streaming selector consumes once and closes after a determined target', async (t) => {
  const cases = [
    ['ordinal without context', ['first', 'second', 'third'], { occurrence: 1 }, 1, 2],
    ['invalid ordinal without context', ['first', 'second'], { occurrence: 0.5 }, 0, 1],
    ['context exactly at ordinal', ['hit', 'other', 'hit', 'hit'], { occurrence: 2, text: 'hit' }, 2, 3],
    ['first context with invalid ordinal', ['other', 'hit', 'hit'], { occurrence: -1, text: 'hit' }, 1, 2],
  ];
  for (const [name, contexts, match, targetIndex, maxPulls] of cases) {
    await t.test(name, () => {
      const list = candidates(contexts);
      let iteratorCalls = 0, pulled = 0, closed = false;
      const once = {
        [Symbol.iterator]() {
          assert.equal(++iteratorCalls, 1, 'input must not be restarted');
          return (function* () {
            try {
              for (const candidate of list) {
                assert.ok(++pulled <= maxPulls, 'must not pull after result is determined');
                yield candidate;
              }
            } finally { closed = true; }
          })();
        },
      };
      assert.equal(pickBufferMatchFrom(once, match), list[targetIndex]);
      assert.equal(pulled, maxPulls);
      assert.equal(iteratorCalls, 1);
      assert.equal(closed, true, 'early return closes producer');
    });
  }
});

test('streaming selector continues past fallback and earlier contexts', () => {
  const list = candidates(['hit', 'other', 'other', 'other', 'fallback', 'other', 'hit']);
  let pulled = 0;
  function* once() {
    for (const candidate of list) { pulled++; yield candidate; }
  }
  assert.equal(pickBufferMatchFrom(once(), { occurrence: 4, text: 'hit' }), list[6]);
  assert.equal(pulled, 7);
});

test('streaming selector propagates producer failure while a context could still win', () => {
  const failure = new Error('producer failed');
  function* broken() { yield { lineText: 'fallback' }; throw failure; }
  assert.throws(() => pickBufferMatchFrom(broken(), { occurrence: 0, text: 'hit' }), (err) => err === failure);
});

test('streaming selector scans a large finite generator and returns only its chosen record', () => {
  const count = 351603;
  const target = Object.freeze({ lineText: 'hit', range: Object.freeze([count - 1, count]), payload: Symbol('target') });
  let pulled = 0, closed = false;
  function* once() {
    try {
      for (let i = 0; i < count; i++) {
        pulled++;
        yield i === count - 1 ? target : { lineText: 'hit', range: [i, i + 1] };
      }
    } finally { closed = true; }
  }
  assert.equal(pickBufferMatchFrom(once(), { occurrence: count + 100, text: 'hit' }), target);
  assert.equal(pulled, count);
  assert.equal(closed, true);
});
