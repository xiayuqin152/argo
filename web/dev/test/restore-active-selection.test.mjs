import test from 'node:test';
import assert from 'node:assert/strict';
import { snapshotContexts, restoredLayout, mergeLayout, recovery, observeRecovery, applyRecovery } from '../../js/restore-model.js';

const terminal = id => ({ id: 'tab-' + id, tree: { k: 'terminal', id }, focus: 'terminal:' + id });
const split = (a, b) => ({ id: 'saved-split', tree: { d: 'h', r: .3, a: { k: 'terminal', id: a }, b: { k: 'terminal', id: b } }, focus: 'terminal:' + b });
const mappings = [{ from: 'a', id: 'A' }, { from: 'b', id: 'B' }, { from: 'c', id: 'C' }];
const pane = kind => ({ id: 'selected-pane', tree: { k: kind, id: 'lead@team', run: 'lead', memberId: 'task:failed' }, focus: kind + ':lead@team' });
const saved = (kind = 'agent-session') => ({ root: { tabs: [terminal('b'), split('a', 'c'), pane(kind)], active: 'selected-pane' } });
const discovered = (kind = 'agent-session') => ({ root: { tabs: [pane(kind), terminal('A'), terminal('B'), terminal('C')], active: 'selected-pane' } });
const restoredSplit = contexts => contexts.root.tabs.find(t => t.tree?.a?.id === 'A' && t.tree?.b?.id === 'C');

for (const kind of ['agent-session', 'browser']) test(`restored terminals preserve the still-present active ${kind} tab`, () => {
  const snapshot = saved(kind), current = discovered(kind), selected = current.root.tabs[0];
  mergeLayout(current, restoredLayout(snapshot, mappings));
  assert.equal(current.root.active, selected.id);
  assert.equal(current.root.tabs.find(t => t.id === selected.id), selected);
  assert.equal(selected.tree.memberId, 'task:failed');
  assert.equal(restoredSplit(current).tree.r, .3);
  assert.equal(restoredSplit(current).focus, 'terminal:C');
});

test('an originally active terminal split follows the mapped terminal identities', () => {
  const snapshot = saved(), current = discovered();
  snapshot.root.active = 'saved-split';
  mergeLayout(current, restoredLayout(snapshot, mappings));
  assert.equal(current.root.active, restoredSplit(current).id);
  assert.equal(restoredSplit(current).focus, 'terminal:C');
  assert.equal(restoredSplit(current).tree.r, .3);
});

test('an absent active tab is not resurrected and selection belongs to a surviving tab', () => {
  const current = discovered();
  current.root.tabs.shift(); current.root.active = 'tab-B';
  mergeLayout(current, restoredLayout(saved(), mappings));
  assert.ok(current.root.tabs.some(t => t.id === current.root.active));
  assert.ok(!current.root.tabs.some(t => t.id === 'selected-pane'));
  assert.equal(restoredSplit(current).tree.r, .3);
});

test('a terminal explicitly selected during recovery wins over the original non-terminal selection', () => {
  const current = discovered(), r = recovery(saved(), current, ['a', 'b', 'c']);
  current.root.active = 'tab-B';
  observeRecovery(r, current);
  applyRecovery(r, current, mappings);
  const selected = current.root.tabs.find(t => t.id === current.root.active);
  assert.equal(selected.focus, 'terminal:B');
  assert.equal(restoredSplit(current).tree.r, .3);
});

test('a new selected tab keeps its position and the existing split during recovery', () => {
  const current = { root: { tabs: [terminal('B'), split('A', 'C'), pane('agent-session')], active: 'selected-pane' } };
  const r = recovery(saved(), current, ['a', 'b', 'c']);
  const added = { id: 'new-browser', tree: { k: 'browser', id: 'new' }, focus: 'browser:new' };
  current.root.tabs.splice(1, 0, added); current.root.active = added.id;
  observeRecovery(r, current);
  const before = snapshotContexts(current);
  applyRecovery(r, current, mappings);
  assert.deepEqual(current, before);
});

test('closing the original selected tab preserves the new selection and existing split', () => {
  const current = { root: { tabs: [terminal('B'), split('A', 'C'), pane('agent-session')], active: 'selected-pane' } };
  const r = recovery(saved(), current, ['a', 'b', 'c']);
  current.root.tabs.pop(); current.root.active = 'tab-B';
  observeRecovery(r, current);
  applyRecovery(r, current, mappings);
  assert.equal(current.root.active, 'tab-B');
  assert.ok(!current.root.tabs.some(t => t.id === 'selected-pane'));
  assert.equal(restoredSplit(current).tree.r, .3);
});

// A discovered terminal tab can disappear when its pane joins a saved split.
// Selection follows that pane, including when the saved split focused another.
for (const selected of ['A', 'C']) test(`closed original selection follows ${selected} into its final split and retains pane focus`, () => {
  const snapshot = saved(), current = discovered();
  current.root.tabs.shift(); current.root.active = 'tab-' + selected;
  snapshot.root.tabs[1].focus = selected === 'A' ? 'terminal:c' : 'terminal:a';
  const layout = restoredLayout(snapshot, mappings);
  mergeLayout(current, layout);
  assert.equal(current.root.active, restoredSplit(current).id);
  assert.equal(restoredSplit(current).focus, 'terminal:' + selected);
  assert.deepEqual(restoredSplit(current).tree, split('A', 'C').tree);
  assert.ok(!current.root.tabs.some(t => t.id === 'selected-pane'));
  const merged = snapshotContexts(current);
  assert.equal(mergeLayout(current, layout), 0, 'repeated mapping keeps one copy and the same selection');
  assert.deepEqual(current, merged);
  assert.deepEqual(current.root.tabs.map(t => t.id), ['tab-b', 'saved-split']);
});

test('current focused pane follows its owner even when its former container survives', () => {
  const browser = { k: 'browser', id: 'C' };
  const current = { root: { tabs: [
    { id: 'tab-C', tree: { d: 'v', r: .7, a: terminal('C').tree, b: browser }, focus: 'terminal:C' },
    terminal('A'), terminal('B'),
  ], active: 'tab-C' } };
  mergeLayout(current, restoredLayout(saved(), mappings));
  assert.equal(current.root.active, restoredSplit(current).id);
  assert.equal(restoredSplit(current).focus, 'terminal:C', 'typed key distinguishes terminal:C from browser:C');
  assert.deepEqual(current.root.tabs.find(t => t.id === 'tab-C').tree, browser);
});

for (const kind of ['agent-session', 'browser', 'file']) test(`surviving ${kind} selection is not confused with a generated terminal tab ID`, () => {
  const snapshot = saved(kind), kept = pane(kind);
  kept.id = 'tab-A'; snapshot.root.tabs[2].id = kept.id; snapshot.root.active = kept.id;
  const current = { root: { tabs: [kept, terminal('C'), terminal('B')], active: kept.id } };
  mergeLayout(current, restoredLayout(snapshot, mappings));
  assert.equal(current.root.active, kept.id);
  assert.equal(current.root.tabs.find(t => t.id === current.root.active), kept);
  assert.equal(restoredSplit(current).id, 'saved-split');
  assert.equal(restoredSplit(current).focus, 'terminal:C');
  assert.equal(new Set(current.root.tabs.map(t => t.id)).size, current.root.tabs.length);
});

test('a genuinely restored terminal selection follows its pane through an ID collision', () => {
  const snapshot = saved('browser'), kept = pane('browser');
  kept.id = 'tab-A'; snapshot.root.active = 'saved-split';
  const current = { root: { tabs: [kept, terminal('C'), terminal('B')], active: kept.id } };
  mergeLayout(current, restoredLayout(snapshot, mappings));
  assert.equal(current.root.active, 'saved-split');
  assert.equal(restoredSplit(current).focus, 'terminal:C');
  assert.equal(current.root.tabs.find(t => t.id === kept.id), kept);
});

test('a selected nonterminal pane in a mixed saved tab remains selected during terminal recovery', () => {
  const browser = { k: 'browser', id: 'kept' };
  const snapshot = { root: { tabs: [
    { id: 'mixed', tree: { d: 'v', r: .6, a: terminal('a').tree, b: browser }, focus: 'browser:kept' },
    split('b', 'c'),
  ], active: 'mixed' } };
  const kept = { id: 'mixed', tree: browser, focus: 'browser:kept' };
  const current = { root: { tabs: [kept, terminal('A'), terminal('B'), terminal('C')], active: 'mixed' } };
  mergeLayout(current, restoredLayout(snapshot, mappings));
  assert.equal(current.root.active, 'mixed');
  assert.equal(current.root.tabs.find(t => t.id === 'mixed'), kept);
  assert.deepEqual(current.root.tabs.find(t => t.id === 'saved-split').tree, split('B', 'C').tree);
});

test('an explicit selection of a split sibling overrides the old focus through repeated mappings', () => {
  const current = discovered(), r = recovery(saved(), current, ['a', 'b', 'c']);
  current.root.active = 'tab-A'; observeRecovery(r, current);
  applyRecovery(r, current, mappings);
  assert.equal(current.root.active, restoredSplit(current).id);
  assert.equal(restoredSplit(current).focus, 'terminal:A');
  const merged = snapshotContexts(current);
  assert.equal(applyRecovery(r, current, mappings), false);
  assert.deepEqual(current, merged);
  assert.deepEqual(current.root.tabs.filter(t => t.tree.k === 'terminal').map(t => t.tree.id), ['B']);
});
