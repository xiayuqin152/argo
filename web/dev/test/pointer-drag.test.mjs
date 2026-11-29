// ST-01: a pointer drag ends on every way the pointer can go away, once.
import test from 'node:test';
import assert from 'node:assert/strict';

globalThis.window = new EventTarget();
const { trackPointer } = await import('../../js/pointer-drag.js');

function sash() {
  const el = new EventTarget();
  el.captured = [];
  el.setPointerCapture = (id) => el.captured.push(id);
  return el;
}
const ev = (type) => new Event(type);

for (const [name, fire] of [
  ['pointerup', (el) => el.dispatchEvent(ev('pointerup'))],
  ['pointercancel', (el) => el.dispatchEvent(ev('pointercancel'))],
  ['lostpointercapture', (el) => el.dispatchEvent(ev('lostpointercapture'))],
  ['window blur', () => window.dispatchEvent(ev('blur'))],
]) {
  test(`drag ends on ${name}, and only once`, () => {
    const el = sash();
    let moves = 0, ends = 0;
    trackPointer(el, { pointerId: 7 }, { move: () => moves++, end: () => ends++ });
    assert.deepEqual(el.captured, [7]);
    el.dispatchEvent(ev('pointermove'));
    assert.equal(moves, 1);
    fire(el);
    assert.equal(ends, 1);
    // pointerup is followed by lostpointercapture; a blur may come too.
    el.dispatchEvent(ev('pointerup'));
    el.dispatchEvent(ev('lostpointercapture'));
    window.dispatchEvent(ev('blur'));
    assert.equal(ends, 1, 'end ran again');
    el.dispatchEvent(ev('pointermove'));
    assert.equal(moves, 1, 'move listener left behind');
  });
}

test('a finished drag leaves no window listener for the next one', () => {
  const a = sash(), b = sash();
  let endsA = 0, endsB = 0;
  trackPointer(a, { pointerId: 1 }, { end: () => endsA++ });
  a.dispatchEvent(ev('pointerup'));
  trackPointer(b, { pointerId: 2 }, { end: () => endsB++ });
  window.dispatchEvent(ev('blur'));
  assert.deepEqual([endsA, endsB], [1, 1]);
});
