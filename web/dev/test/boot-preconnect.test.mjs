// N2: the boot preconnects the io streams of the terminals the saved layout shows.
import test from 'node:test';
import assert from 'node:assert/strict';
import { visibleTerminalIds } from '../../js/boot-preconnect-model.js';

const tab = (id, tree) => ({ id, tree });

test('the active tab of the current context, every terminal leaf in split order', () => {
  const ui = { ctx: 'a', contexts: {
    a: { active: 't2', tabs: [tab('t1', { k: 'terminal', id: 'x' }),
      tab('t2', { d: 'h', a: { k: 'terminal', id: 'y' }, b: { d: 'v', a: { k: 'browser', id: 'b' }, b: { t: 'z' } } })] },
    b: { active: 't3', tabs: [tab('t3', { k: 'terminal', id: 'w' })] },
  } };
  assert.deepEqual(visibleTerminalIds(ui), ['y', 'z'], 'old {t:id} leaves count; other panes and contexts do not');
});

test('nothing to preconnect without a usable layout', () => {
  assert.deepEqual(visibleTerminalIds(null), []);
  assert.deepEqual(visibleTerminalIds({ ctx: null, contexts: {} }), []);
  assert.deepEqual(visibleTerminalIds({ ctx: 'a', contexts: { a: { active: 'gone', tabs: [tab('t1', { k: 'terminal', id: 'x' })] } } }), []);
  assert.deepEqual(visibleTerminalIds({ ctx: 'a', contexts: { a: { active: 't1', tabs: [tab('t1', { k: 'terminal', id: 'x' }), tab('t1', { k: 'terminal', id: 'x' })] } } }), ['x']);
  assert.deepEqual(visibleTerminalIds({ ctx: 'a', contexts: { a: { active: 't1', tabs: [tab('t1', { k: 'terminal', id: '' })] } } }), []);
});
