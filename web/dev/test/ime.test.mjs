// node --test web/dev/test/ — IME ownership across the
// compositionend → final Enter ordering (web/js/ime.js).
import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { isImeOwned, createImeGuard, bindImeGuard } from '../../js/ime.js';

function ev(init) {
  let prevented = false;
  return {
    key: '', keyCode: 0, shiftKey: false, altKey: false, ctrlKey: false, metaKey: false,
    ...init,
    preventDefault() { prevented = true; },
    get prevented() { return prevented; },
  };
}
function guard() {
  const frames = [];
  const g = createImeGuard({ schedule: (fn) => frames.push(fn) });
  return { g, frames, runFrame() { const f = frames.shift(); f?.(); } };
}

test('isImeOwned: isComposing or keyCode 229, nothing else', () => {
  assert.equal(isImeOwned({ isComposing: true }), true);
  assert.equal(isImeOwned({ keyCode: 229 }), true);
  assert.equal(isImeOwned({ isComposing: false, keyCode: 13 }), false);
  assert.equal(isImeOwned(null), false);
});

test('a composition-confirming Enter never submits; the following bare Enter is swallowed once', () => {
  const { g } = guard();
  g.start();
  const confirm = ev({ key: 'Enter', keyCode: 13, isComposing: true });
  assert.equal(g.ownsKeyDown(confirm), true);
  assert.equal(confirm.prevented, false, 'the IME keeps its own candidate-confirm default');
  assert.equal(g.ownsKeyDown(ev({ key: 'ArrowDown', isComposing: true })), true, 'candidate navigation stays with the IME');
  assert.equal(g.ownsKeyDown(ev({ key: 'Escape', isComposing: true })), true, 'Escape cancels the candidate, not the dialog');
  g.end();
  assert.equal(g.pending(), true);
  // WebKit: compositionend, final unmarked Enter, no isComposing.
  const redispatch = ev({ key: 'Enter', keyCode: 13 });
  assert.equal(g.ownsKeyDown(redispatch), true);
  assert.equal(redispatch.prevented, true, 'the redispatch is the one the app must stop');
  assert.equal(g.pending(), false, 'the carry is spent');
  // The user's next deliberate Enter submits.
  const deliberate = ev({ key: 'Enter', keyCode: 13 });
  assert.equal(g.ownsKeyDown(deliberate), false);
  assert.equal(deliberate.prevented, false);
});

test('both marked Enter shapes (13 and 229) arm the carry without cancelling the IME default', () => {
  for (const shape of [
    { key: 'Enter', keyCode: 13, isComposing: true },
    { key: 'Enter', keyCode: 229, isComposing: true },
    { key: 'Process', keyCode: 229, isComposing: true },
  ]) {
    const { g } = guard();
    g.start();
    const marked = ev(shape);
    assert.equal(g.ownsKeyDown(marked), true, `${shape.key}/${shape.keyCode}: the app ignores it`);
    assert.equal(marked.prevented, false, `${shape.key}/${shape.keyCode}: the IME default is kept`);
    assert.equal(g.pending(), true, `${shape.key}/${shape.keyCode}: the carry is armed`);
    g.end();
    const redispatch = ev({ key: 'Enter', keyCode: 13 });
    assert.equal(g.ownsKeyDown(redispatch), true);
    assert.equal(redispatch.prevented, true, `${shape.key}/${shape.keyCode}: the redispatch is stopped`);
    const next = ev({ key: 'Enter', keyCode: 13 });
    assert.equal(g.ownsKeyDown(next), false);
    assert.equal(next.prevented, false, `${shape.key}/${shape.keyCode}: a later Enter still sends`);
  }
});

test('a chorded Enter after a composition is the user submit aimed past the IME', () => {
  const { g } = guard();
  g.start();
  g.ownsKeyDown(ev({ key: 'Enter', keyCode: 13, isComposing: true, metaKey: true }));
  g.end();
  const chord = ev({ key: 'Enter', keyCode: 13, metaKey: true });
  assert.equal(g.ownsKeyDown(chord), false);
  assert.equal(chord.prevented, false);
  assert.equal(g.pending(), false, 'the carry is spent even when the chord passes');
  assert.equal(g.ownsKeyDown(ev({ key: 'Enter', keyCode: 13 })), false, 'the next Enter is not eaten');
});

test('Shift+Enter is always a newline, during composition and after', () => {
  const { g } = guard();
  g.start();
  const composing = ev({ key: 'Enter', keyCode: 13, isComposing: true, shiftKey: true });
  assert.equal(g.ownsKeyDown(composing), true, 'the IME still owns the keydown');
  assert.equal(g.pending(), false, 'no carry is armed');
  assert.equal(composing.prevented, false, 'the newline default is kept');
  g.end();
  const after = ev({ key: 'Enter', keyCode: 13, shiftKey: true });
  assert.equal(g.ownsKeyDown(after), false);
  assert.equal(after.prevented, false);
});

test('Pinyin Process/229 on every key expires its carry a frame after a non-Enter keyup', () => {
  const { g, runFrame } = guard();
  g.start();
  assert.equal(g.ownsKeyDown(ev({ key: 'Process', keyCode: 229 })), true);
  assert.equal(g.pending(), true);
  g.end();
  g.onKeyUp(ev({ key: '1', keyCode: 49 }));
  assert.equal(g.pending(), true, 'still armed until the next frame');
  runFrame();
  assert.equal(g.pending(), false, 'a later deliberate Enter is not eaten');
});

test('a Process/229 keyup ends the gesture immediately', () => {
  const { g } = guard();
  g.start();
  g.ownsKeyDown(ev({ key: 'Process', keyCode: 229 }));
  g.end();
  g.onKeyUp(ev({ key: 'Process', keyCode: 229 }));
  assert.equal(g.pending(), false);
});

for (const code of ['Enter', 'NumpadEnter']) test(`an explicit ${code} Process/229 keyup keeps the carry until the final Enter or next frame`, () => {
  const redispatch = guard();
  redispatch.g.start();
  redispatch.g.ownsKeyDown(ev({ key: 'Process', code, keyCode: 229, isComposing: true }));
  redispatch.g.end();
  redispatch.g.onKeyUp(ev({ key: 'Process', code, keyCode: 229 }));
  assert.equal(redispatch.g.pending(), true, 'the final Enter may follow the Process keyup in the same frame');
  const finalEnter = ev({ key: 'Enter', code, keyCode: 13 });
  assert.equal(redispatch.g.ownsKeyDown(finalEnter), true, 'the final Enter must not submit');
  assert.equal(finalEnter.prevented, true);
  assert.equal(redispatch.g.pending(), false);

  const noRedispatch = guard();
  noRedispatch.g.start();
  noRedispatch.g.ownsKeyDown(ev({ key: 'Process', code, keyCode: 229, isComposing: true }));
  noRedispatch.g.end();
  noRedispatch.g.onKeyUp(ev({ key: 'Process', code, keyCode: 229 }));
  assert.equal(noRedispatch.g.pending(), true);
  noRedispatch.runFrame();
  assert.equal(noRedispatch.g.pending(), false, 'without a redispatch the next deliberate Enter is not eaten');
  assert.equal(noRedispatch.g.ownsKeyDown(ev({ key: 'Enter', code, keyCode: 13 })), false);
});

test('explicit Process/229 keyup deferral preserves Shift, shortcuts, and non-Enter keys', () => {
  const shift = guard();
  shift.g.start();
  const shiftConfirm = ev({ key: 'Process', code: 'Enter', keyCode: 229, isComposing: true, shiftKey: true });
  assert.equal(shift.g.ownsKeyDown(shiftConfirm), true);
  assert.equal(shift.g.pending(), false, 'Shift+Enter never arms a carry');
  shift.g.end();
  shift.g.onKeyUp(ev({ key: 'Process', code: 'Enter', keyCode: 229, shiftKey: true }));
  const newline = ev({ key: 'Enter', code: 'Enter', keyCode: 13, shiftKey: true });
  assert.equal(shift.g.ownsKeyDown(newline), false);
  assert.equal(newline.prevented, false);

  const chord = guard();
  chord.g.start();
  chord.g.ownsKeyDown(ev({ key: 'Process', code: 'Enter', keyCode: 229, isComposing: true, ctrlKey: true }));
  chord.g.end();
  chord.g.onKeyUp(ev({ key: 'Process', code: 'Enter', keyCode: 229, ctrlKey: true }));
  assert.equal(chord.g.pending(), true);
  const shortcut = ev({ key: 'Enter', code: 'Enter', keyCode: 13, ctrlKey: true });
  assert.equal(chord.g.ownsKeyDown(shortcut), false, 'the user chord passes through');
  assert.equal(shortcut.prevented, false);
  assert.equal(chord.g.pending(), false);

  for (const code of ['Comma', 'Digit1', 'Space']) {
    const nonEnter = guard();
    nonEnter.g.start();
    nonEnter.g.ownsKeyDown(ev({ key: 'Process', code: 'Enter', keyCode: 229, isComposing: true }));
    nonEnter.g.end();
    nonEnter.g.onKeyUp(ev({ key: 'Process', code, keyCode: 229 }));
    assert.equal(nonEnter.g.pending(), false, `${code} keeps the original immediate release`);
    const enter = ev({ key: 'Enter', code: 'Enter', keyCode: 13 });
    assert.equal(nonEnter.g.ownsKeyDown(enter), false, `${code} must not make the next Enter get swallowed`);
    assert.equal(enter.prevented, false);
  }
});

test('plain typing and shortcuts are not IME-owned', () => {
  const { g } = guard();
  assert.equal(g.ownsKeyDown(ev({ key: 'a', keyCode: 65 })), false);
  assert.equal(g.ownsKeyDown(ev({ key: 'Enter', keyCode: 13, ctrlKey: true })), false);
  assert.equal(g.ownsKeyDown(ev({ key: 'Escape', keyCode: 27 })), false);
});

test('Tab during composition keeps focus in the input; Tab after it is normal navigation', () => {
  const { g } = guard();
  g.start();
  const tab = ev({ key: 'Tab', keyCode: 9, isComposing: true });
  assert.equal(g.ownsKeyDown(tab), true);
  assert.equal(tab.prevented, true, 'the IME composition must not be ended by focus movement');
  g.end();
  const after = ev({ key: 'Tab', keyCode: 9 });
  assert.equal(g.ownsKeyDown(after), false);
  assert.equal(after.prevented, false, 'normal Tab focus navigation is unchanged');
});

test('the carry is released on the frame after the confirming keyup', () => {
  const first = guard();
  first.g.start();
  first.g.ownsKeyDown(ev({ key: 'Enter', keyCode: 229, isComposing: true }));
  assert.equal(first.g.pending(), true);
  first.g.end();
  // The WebKit redispatch in the same gesture is still swallowed.
  assert.equal(first.g.ownsKeyDown(ev({ key: 'Enter', keyCode: 13 })), true);
  // A fresh gesture: the physical keyup schedules the one-frame release.
  const second = guard();
  second.g.start();
  second.g.ownsKeyDown(ev({ key: 'Enter', keyCode: 229, isComposing: true }));
  second.g.end();
  second.g.onKeyUp(ev({ key: 'Enter', keyCode: 13 }));
  assert.equal(second.g.pending(), true, 'the redispatch can still arrive before the frame');
  second.runFrame();
  assert.equal(second.g.pending(), false);
  const userEnter = ev({ key: 'Enter', keyCode: 13 });
  assert.equal(second.g.ownsKeyDown(userEnter), false, 'the real Enter on the next frame must act');
  assert.equal(userEnter.prevented, false);
});

test('leaving the field cancels a pending carry', () => {
  const { g } = guard();
  g.start();
  g.ownsKeyDown(ev({ key: 'Enter', keyCode: 229, isComposing: true }));
  assert.equal(g.pending(), true);
  g.reset(); // blur path in bindImeGuard
  const userEnter = ev({ key: 'Enter', keyCode: 13 });
  assert.equal(g.ownsKeyDown(userEnter), false);
  assert.equal(userEnter.prevented, false);
});

test('a new composition drops any stale carry from the previous one', () => {
  const { g } = guard();
  g.start();
  g.ownsKeyDown(ev({ key: 'Enter', keyCode: 229, isComposing: true }));
  assert.equal(g.pending(), true);
  g.end();
  g.start();
  assert.equal(g.pending(), false);
});

test('bindImeGuard cancels the carry when focus leaves the field', () => {
  const { g } = guard();
  const handlers = new Map();
  const el = {
    addEventListener: (name, fn) => handlers.set(name, fn),
    removeEventListener: (name) => handlers.delete(name),
  };
  bindImeGuard(el, g);
  handlers.get('compositionstart')();
  g.ownsKeyDown(ev({ key: 'Enter', keyCode: 229, isComposing: true }));
  assert.equal(g.pending(), true);
  handlers.get('focusout')();
  assert.equal(g.pending(), false);
  const userEnter = ev({ key: 'Enter', keyCode: 13 });
  assert.equal(g.ownsKeyDown(userEnter), false);
  assert.equal(userEnter.prevented, false);
});

test('reset drops a composition and its carry', () => {
  const { g } = guard();
  g.start();
  g.ownsKeyDown(ev({ key: 'Enter', keyCode: 13, isComposing: true }));
  g.reset();
  assert.equal(g.composing, false);
  assert.equal(g.pending(), false);
  assert.equal(g.ownsKeyDown(ev({ key: 'Enter', keyCode: 13 })), false);
});

test('Quick Open respects the modal IME guard across real event propagation', () => {
  execFileSync(process.execPath, ['--experimental-vm-modules', fileURLToPath(new URL('./quick-open-ime.vm.mjs', import.meta.url))], { timeout: 10000, stdio: 'pipe' });
});

test('UX-05: non-Enter Process/229 keys (Space/Digit1/punctuation) do not arm pending Enter', () => {
  for (const code of ['Space', 'Digit1', 'Comma', 'Period']) {
    const { g } = guard();
    g.start();
    assert.equal(g.ownsKeyDown(ev({ key: 'Process', code, keyCode: 229, isComposing: true })), true);
    assert.equal(g.pending(), false, `${code} must not arm Enter carry`);
    g.end();
    const enter = ev({ key: 'Enter', code: 'Enter', keyCode: 13 });
    assert.equal(g.ownsKeyDown(enter), false, `immediate Enter after ${code} commit must submit`);
    assert.equal(enter.prevented, false);
  }
});

test('UX-05: non-composing Process/229 punctuation does not arm carry while Enter/229 and composing Enter/NumpadEnter still do', () => {
  const { g: direct } = guard();
  assert.equal(direct.ownsKeyDown(ev({ key: 'Process', code: 'Comma', keyCode: 229, isComposing: false })), true);
  assert.equal(direct.pending(), false);
  assert.equal(direct.ownsKeyDown(ev({ key: 'Enter', code: 'Enter', keyCode: 13 })), false);

  for (const code of ['Enter', 'NumpadEnter', undefined]) {
    const { g } = guard();
    g.start();
    assert.equal(g.ownsKeyDown(ev({ key: 'Process', code, keyCode: 229, isComposing: true })), true);
    assert.equal(g.pending(), true, `composing Process/229 with code=${code} arms carry`);
    g.end();
    const redispatch = ev({ key: 'Enter', code: 'Enter', keyCode: 13 });
    assert.equal(g.ownsKeyDown(redispatch), true);
    assert.equal(redispatch.prevented, true);
  }

  const { g: late } = guard();
  assert.equal(late.ownsKeyDown(ev({ key: 'Enter', code: 'Enter', keyCode: 229, isComposing: false })), true);
  assert.equal(late.pending(), true, 'late Safari Enter/229 still arms carry');
});
