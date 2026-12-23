import test from 'node:test';
import assert from 'node:assert/strict';
import { eventWorkspace, switchesWorkspace } from '../../js/uievents-model.js';

const known = ['a', 'b', 'c'];

test('a ui event with ws runs there; an unknown ws is an error', () => {
  assert.deepEqual(eventWorkspace({ ws: 'b' }, 'a', known), { ws: 'b' });
  assert.deepEqual(eventWorkspace({ ws: 'x' }, 'a', known), { error: '页面里没有这个工作区' });
  assert.deepEqual(eventWorkspace({ op: 'notify' }, 'a', known), { ws: 'a' });
});

test('candidates stay in the current workspace, else ask (BG3-01)', () => {
  for (const [ev, current, want] of [
    [{ candidates: ['a', 'b'] }, 'b', { ws: 'b' }],
    [{ candidates: ['a', 'b'] }, 'c', { ask: ['a', 'b'] }],
    [{ candidates: ['a', 'x'] }, 'c', { ws: 'a' }],
    [{ candidates: ['x', 'y'] }, 'c', { error: '页面里没有这些工作区' }],
  ]) assert.deepEqual(eventWorkspace(ev, current, known), want, JSON.stringify(ev));
});

test('only events that need their workspace on screen switch to it (BG481-01)', () => {
  // One row per uibus op (internal/uibus/EVENTS.md); the event is for b, the window shows a.
  for (const [ev, want] of [
    [{ op: 'open' }, true],
    [{ op: 'diff' }, true],
    [{ op: 'changed' }, true],
    [{ op: 'review.open' }, true],
    [{ op: 'preview' }, true],
    [{ op: 'notify' }, false],
    [{ op: 'terminal.new' }, false],
    [{ op: 'terminal.new', focus: false }, false],
    [{ op: 'terminal.new', focus: true }, true],
    [{ op: 'url' }, false],
    [{ op: 'review.replied' }, false],
  ]) assert.equal(switchesWorkspace(ev, 'b', 'a'), want, JSON.stringify(ev));
  assert.equal(switchesWorkspace({ op: 'open' }, 'a', 'a'), false, 'already shown');
});
