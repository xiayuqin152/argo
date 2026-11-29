// Recently-closed terminal list and split-slot helpers (docs/api.md v1.41).
import test from 'node:test';
import assert from 'node:assert/strict';
import { MAX_CLOSED, recordClosed, recordKey, normalizeClosed, placementOf, reinsert, leafKeys, raceOfRun, reopenIndex, groupClosed, rebuildTree, tidyPreselect, tidyNeedsConfirm, tidyRow, slotIndex } from '../../js/termclosed-model.js';

const shell = (over = {}) => ({ kind: 'shell', context: 'root:/w', cwd: '/w/sub', title: 'shell', tabId: 'tab-1', placement: null, closedAt: '2026-11-02T10:00:00Z', ...over });

test('a user close is prepended and deduplicated by identity', () => {
  const a = recordClosed([], shell({ title: 'a', cwd: '/w/a' }));
  assert.equal(a.length, 1);
  const b = recordClosed(a, shell({ title: 'b', cwd: '/w/b', closedAt: '2026-11-02T10:01:00Z' }));
  assert.deepEqual(b.map((x) => x.title), ['b', 'a']);
  // Closing the same shell again moves it to the front without a duplicate.
  const again = recordClosed(b, shell({ title: 'a', cwd: '/w/a', closedAt: '2026-11-02T10:02:00Z' }));
  assert.deepEqual(again.map((x) => x.title), ['a', 'b']);
  assert.equal(again[0].closedAt, '2026-11-02T10:02:00Z');
});

test('Agent identity is the native session, so a resume does not duplicate after title edits', () => {
  const one = { kind: 'agent', engine: 'claude', session: 's1', profile: 'CC', cwd: '/w', title: 'old' };
  const two = { ...one, title: 'renamed' };
  assert.equal(recordKey(one), recordKey(two));
  const list = recordClosed([one], two);
  assert.equal(list.length, 1);
  assert.equal(list[0].title, 'renamed');
});

test('the list is capped at 20, newest first', () => {
  let list = [];
  for (let i = 0; i < MAX_CLOSED + 5; i++) list = recordClosed(list, shell({ title: 't' + i, cwd: '/w/' + i }));
  assert.equal(list.length, MAX_CLOSED);
  assert.equal(list[0].title, 't' + (MAX_CLOSED + 4));
  assert.equal(list.at(-1).title, 't5');
});

test('batch unloads and malformed records never enter the list', () => {
  const before = [shell({ title: 'kept' })];
  for (const reason of ['batch', 'restore', 'workspace', '']) {
    assert.deepEqual(recordClosed(before, shell({ title: 'unloaded', cwd: '/w/x' }), { reason }), before);
  }
  assert.deepEqual(recordClosed(before, { kind: 'bogus', cwd: '/w' }), before);
  assert.deepEqual(recordClosed(before, { kind: 'shell', cwd: '' }), before);
  assert.deepEqual(recordClosed(before, null), before);
});

test('normalizeClosed drops junk and clamps a hostile placement', () => {
  assert.deepEqual(normalizeClosed(null), []);
  assert.deepEqual(normalizeClosed([null, { kind: 'shell' }, { kind: 'shell', cwd: '/w' }]).map((x) => x.cwd), ['/w']);
  const [r] = normalizeClosed([{ kind: 'shell', cwd: '/w', placement: { dir: 'x', r: 9, side: 'q', siblings: ['terminal:1', 3] } }]);
  assert.deepEqual(r.placement, { dir: 'h', r: 0.9, side: 'b', siblings: ['terminal:1'] });
  assert.equal(normalizeClosed([{ kind: 'shell', cwd: '/w', placement: { siblings: [] } }])[0].placement, null);
});

test('Agent reopen metadata keeps Leader, fork and race, and normalizes junk', () => {
  const rec = recordClosed([], { kind: 'agent', engine: 'claude', session: 's', profile: 'CC', cwd: '/w', title: 'a',
    leader: true, fork: 'parent-run', race: 'race-1102-120000' })[0];
  assert.equal(rec.leader, true);
  assert.equal(rec.fork, 'parent-run');
  assert.equal(rec.race, 'race-1102-120000');
  const [n] = normalizeClosed([{ kind: 'agent', engine: 'claude', session: 's', cwd: '/w', leader: 'yes', fork: 7, race: {} }]);
  assert.equal(n.leader, false);
  assert.equal(n.fork, '');
  assert.equal(n.race, '');
});

test('raceOfRun finds the same-task race through the lead card member task.run', () => {
  const cards = [
    { run: 'lead', members: [{ task: { id: 't1', run: 'member-a', race: { id: 'race-1', member: 'a' } } }] },
    { run: 'other', members: [{ task: { id: 't2', run: 'member-b', race: { id: 'race-2', member: 'b' } } }] },
    { run: 'native', members: [{ id: 'child', name: 'native' }] },
  ];
  assert.equal(raceOfRun(cards, 'member-a'), 'race-1');
  assert.equal(raceOfRun(cards, 'member-b'), 'race-2');
  assert.equal(raceOfRun(cards, 'lead'), '');
  assert.equal(raceOfRun(cards, ''), '');
  assert.equal(raceOfRun(null, 'member-a'), '');
  // Old loomd: task cards have no run, so the member is not guessed from its id.
  assert.equal(raceOfRun([{ members: [{ task: { id: 't1', race: { id: 'race-1' } } }] }], 'member-a'), '');
});

// {d, r, a, b}: h split with the shell on the right and agent on the left.
const split = { d: 'h', r: 0.4, a: { k: 'agent', id: 'a' }, b: { k: 'terminal', id: 's' } };

test('placementOf records the close slot and its sibling subtree', () => {
  assert.deepEqual(placementOf(split, 'terminal:s'), { dir: 'h', r: 0.4, side: 'b', siblings: ['agent:a'] });
  assert.deepEqual(placementOf(split, 'agent:a'), { dir: 'h', r: 0.4, side: 'a', siblings: ['terminal:s'] });
  // Nested: the slot is the split that directly held the pane.
  const nested = { d: 'v', r: 0.5, a: split, b: { k: 'terminal', id: 'z' } };
  assert.deepEqual(placementOf(nested, 'terminal:s'), { dir: 'h', r: 0.4, side: 'b', siblings: ['agent:a'] });
  // Alone in the tab: no slot, reopen as a new tab.
  assert.equal(placementOf({ k: 'terminal', id: 's' }, 'terminal:s'), null);
  assert.equal(placementOf(split, 'terminal:missing'), null);
});

test('reinsert restores the exact split, side and ratio', () => {
  const leaf = { k: 'terminal', id: 'new' };
  // After the close, removeLeaf collapsed the split to the sibling alone.
  const back = reinsert({ k: 'agent', id: 'a' }, placementOf(split, 'terminal:s'), leaf);
  assert.deepEqual(back, { d: 'h', r: 0.4, a: { k: 'agent', id: 'a' }, b: leaf });
  const left = reinsert({ k: 'terminal', id: 's' }, placementOf(split, 'agent:a'), { k: 'agent', id: 'new-a' });
  assert.deepEqual(left, { d: 'h', r: 0.4, a: { k: 'agent', id: 'new-a' }, b: { k: 'terminal', id: 's' } });
  const nested = { d: 'v', r: 0.5, a: split, b: { k: 'terminal', id: 'z' } };
  // Closing terminal:s collapses only the inner split; the outer v split stays.
  const remaining = { d: 'v', r: 0.5, a: { k: 'agent', id: 'a' }, b: { k: 'terminal', id: 'z' } };
  const deep = reinsert(remaining, placementOf(nested, 'terminal:s'), leaf);
  assert.deepEqual(deep.a, { d: 'h', r: 0.4, a: { k: 'agent', id: 'a' }, b: leaf });
  assert.deepEqual(deep.b, { k: 'terminal', id: 'z' });
});

test('reinsert refuses a stale slot instead of guessing one', () => {
  const leaf = { k: 'terminal', id: 'new' };
  assert.equal(reinsert({ k: 'terminal', id: 'other' }, placementOf(split, 'terminal:s'), leaf), null);
  assert.equal(reinsert(split, null, leaf), null);
  assert.equal(reinsert(null, { dir: 'h', r: 0.5, side: 'b', siblings: ['agent:a'] }, leaf), null);
  // A sibling subtree that changed since the close is not reused.
  assert.equal(reinsert({ k: 'terminal', id: 'agent:a' }, { dir: 'h', r: 0.5, side: 'b', siblings: ['agent:a', 'terminal:extra'] }, leaf), null);
});

test('leafKeys keeps every pane of a subtree', () => {
  assert.deepEqual(leafKeys(split), ['agent:a', 'terminal:s']);
  assert.deepEqual(leafKeys(null), []);
});

test('ST-11: a reopened tab goes back to its closed position, clamped; junk and old records go last', () => {
  const [rec] = normalizeClosed([shell({ tabIndex: 1 })]);
  const tabs = ['a', 'c'];
  tabs.splice(reopenIndex(rec, tabs.length), 0, 'b');
  assert.deepEqual(tabs, ['a', 'b', 'c']);
  assert.equal(reopenIndex(rec, 0), 0, 'fewer tabs now: clamped');
  for (const bad of [undefined, -1, 1.5, '2']) assert.equal(reopenIndex(normalizeClosed([shell({ tabIndex: bad })])[0], 3), 3, String(bad));
});

// ---------- FT46-01 batches ----------
const T = (id) => ({ k: 'terminal', id });
const slot = { tree: { d: 'h', r: 0.3, a: T('1'), b: { d: 'v', r: 0.5, a: T('2'), b: { k: 'browser', id: 'b' } } }, prev: ['tab-b', 'tab-a'] };
const member = (i, over = {}) => shell({ batch: 'B', why: 'others', slot, pane: 'terminal:' + i, ...over });

test('batch members are never replaced by the same identity; singles still dedupe', () => {
  // An older single of that identity gives way to the batch member.
  let list = recordClosed([], shell());
  list = recordClosed(list, member(1));
  // Two shells at the same cwd and title are two terminals to reopen.
  list = recordClosed(list, member(2));
  assert.deepEqual(list.map((r) => r.batch), ['B', 'B']);
  assert.notEqual(list[0].id, list[1].id);
  assert.deepEqual(list[0].slot, slot);
  // A later single close leaves the batch whole and dedupes only singles.
  list = recordClosed(recordClosed(list, shell()), shell());
  assert.deepEqual(list.map((r) => r.batch || ''), ['', 'B', 'B']);
});

test('a batch takes one of the 20 entries however many terminals it holds', () => {
  let list = [];
  for (let i = 0; i < MAX_CLOSED - 1; i++) list = recordClosed(list, shell({ title: 's' + i, cwd: '/w/' + i }));
  for (let i = 0; i < MAX_CLOSED + 5; i++) list = recordClosed(list, member(i, { cwd: '/w/b' + i }));
  assert.equal(list.length, MAX_CLOSED - 1 + MAX_CLOSED + 5);
  assert.equal(groupClosed(list).length, MAX_CLOSED);
  // One more single pushes out the oldest group, not part of the batch.
  list = recordClosed(list, shell({ title: 'new', cwd: '/w/new' }));
  assert.equal(groupClosed(list).length, MAX_CLOSED);
  assert.equal(list.filter((r) => r.batch === 'B').length, MAX_CLOSED + 5);
  assert.ok(!list.some((r) => r.title === 's0'));
  // A second, newer batch of 25 pushes groups out whole, never half a batch.
  for (let i = 0; i < 25; i++) list = recordClosed(list, member(i, { batch: 'C', cwd: '/w/c' + i }));
  assert.equal(groupClosed(list).length, MAX_CLOSED);
  assert.equal(list.filter((r) => r.batch === 'B').length, MAX_CLOSED + 5);
});

test('groupClosed folds a batch into one entry at its newest position', () => {
  const list = normalizeClosed([member(1, { id: 'm1' }), shell({ id: 's', title: 'x', cwd: '/w/x' }), member(2, { id: 'm2' })]);
  const g = groupClosed(list);
  assert.deepEqual(g.map((x) => [x.batch, x.why, x.recs.map((r) => r.id)]), [['B', 'others', ['m1', 'm2']], ['', '', ['s']]]);
});

test('normalizeClosed keeps batch fields only on batch records and sanitizes the slot tree', () => {
  const [plain, b] = normalizeClosed([
    shell({ why: 'tidy', slot: slot }),
    member(1, { slot: { prev: ['tab-a', 3, ''], tree: { d: 'q', r: 7, a: T('1'), b: { k: 'terminal' } } } }),
  ]);
  assert.equal('batch' in plain || 'why' in plain || 'slot' in plain, false);
  // The malformed leaf drops and its split collapses; junk tab ids drop.
  assert.deepEqual(b.slot, { tree: T('1'), prev: ['tab-a'] });
  assert.equal(normalizeClosed([member(1, { slot: { tree: 'junk' } })])[0].slot, null);
});

test('rebuildTree restores the recorded splits with the leaves that came back', () => {
  const back = rebuildTree(slot.tree, new Map([['terminal:1', T('n1')], ['terminal:2', T('n2')]]));
  // The browser pane was not recorded: its split collapses to the terminal.
  assert.deepEqual(back, { d: 'h', r: 0.3, a: T('n1'), b: T('n2') });
  assert.deepEqual(rebuildTree(slot.tree, new Map([['terminal:2', T('n2')]])), T('n2'));
  assert.equal(rebuildTree(slot.tree, new Map()), null);
  // FT110-01: three equal columns with one member not back leave two equal ones.
  const three = { d: 'h', r: 2 / 3, a: { d: 'h', r: 0.5, a: T('1'), b: T('2') }, b: T('3') };
  assert.deepEqual(rebuildTree(three, new Map([['terminal:1', T('n1')], ['terminal:3', T('n3')]])), { d: 'h', r: 0.5, a: T('n1'), b: T('n3') });
  assert.equal(rebuildTree(null, new Map()), null);
});

test('slotIndex puts a reopened tab after its nearest predecessor that is open now', () => {
  // Closed: [a, b, c, d] → kept b; c was after b, a; d after c, b, a.
  assert.equal(slotIndex(['b'], ['b', 'a']), 1);
  assert.equal(slotIndex(['b', 'c'], ['c', 'b', 'a']), 2);
  // a is not back yet (its reopen failed): c still goes right after b.
  assert.equal(slotIndex(['x', 'b', 'y'], ['b', 'a']), 2);
  // Nothing before it is open: first.
  assert.equal(slotIndex(['k'], ['a']), 0);
  assert.equal(slotIndex(['k'], []), 0);
});

// ---------- FT15-02 收拾这个上下文 ----------
test('tidyPreselect picks only finished-and-seen Agents and shells at their prompt', () => {
  const prompt = new Map([[1, { b: { state: 'done' } }]]);
  const running = new Map([[1, { b: { state: 'done' } }], [2, { b: { state: 'running' } }]]);
  const cases = [
    [{ alive: true, agent: true, status: 'done' }, true],
    [{ alive: true, agent: true, status: 'done', unread: true }, false],
    [{ alive: true, agent: true, status: 'done', background: 2 }, false], // BG364-01: closing ends them
    ...['working', 'waiting', 'error', 'interrupted', 'idle', 'unknown'].map((status) => [{ alive: true, agent: true, status }, false]),
    [{ alive: true, recs: prompt }, true],
    [{ alive: true, recs: running }, false],
    [{ alive: true, recs: new Map() }, false], // no shell integration: cannot tell
    [{ alive: true, cli: true, recs: prompt }, false],
    [{ alive: false, recs: prompt }, false],
  ];
  for (const [input, want] of cases) assert.equal(tidyPreselect(input), want, JSON.stringify({ ...input, recs: input.recs && [...input.recs] }));
});

// BG219-01: a row the user checked by hand that is not safe to put away
// (a working Agent, a running command, a shell that cannot tell, a CLI)
// needs the same 「结束并关闭」 question as closing its tab; a preselectable
// row or an exited terminal does not.
test('tidyNeedsConfirm: live rows outside the preselection ask first', () => {
  const prompt = new Map([[1, { b: { state: 'done' } }]]);
  const running = new Map([[1, { b: { state: 'running' } }]]);
  const cases = [
    [{ alive: true, agent: true, status: 'working' }, true],
    [{ alive: true, agent: true, status: 'waiting' }, true],
    [{ alive: true, agent: true, status: 'done', unread: true }, true],
    [{ alive: true, agent: true, status: 'done' }, false],
    [{ alive: true, agent: true, status: 'done', background: 1 }, true],
    [{ alive: true, recs: running }, true],
    [{ alive: true, recs: new Map() }, true], // fish: no blocks (D70 still asks)
    [{ alive: true, cli: true, recs: prompt }, true],
    [{ alive: true, recs: prompt }, false],
    [{ alive: false, agent: true, status: 'working' }, false],
  ];
  for (const [input, want] of cases) assert.equal(tidyNeedsConfirm(input), want, JSON.stringify({ ...input, recs: input.recs && [...input.recs] }));
});

// BG364-01: the row says what the Agent left running, and a background
// command that starts between opening the list and 关闭 changes the row's
// text (openTidy leaves a changed row open) and makes it ask.
test('tidyRow: background commands show on the row and unpick it, also when they start after the list opened', () => {
  const at = (background) => tidyRow({ alive: true, agent: true, status: 'done', label: '已完成', background });
  const open = at(0);
  assert.deepEqual(open, { pick: true, text: '已完成', ask: false });
  const later = at(2);
  assert.deepEqual(later, { pick: false, text: '已完成 · 后台 2 个命令', ask: true });
  assert.notEqual(later.text, open.text);
  assert.equal(tidyRow({ alive: true, agent: true, status: 'done', label: '已完成', background: 1, unread: true }).text, '已完成 · 后台 1 个命令 · 有未读结果');
  // Other rows keep their words.
  const cases = [
    [{ alive: false, agent: true, status: 'done', label: '已完成', background: 1 }, '已退出'],
    [{ alive: true, cli: true }, '手动启动的 CLI'],
    [{ alive: true, recs: new Map([[1, { b: { state: 'done' } }]]) }, '停在提示符'],
    [{ alive: true, recs: new Map([[1, { b: { state: 'running' } }]]) }, '运行中'],
    [{ alive: true, recs: new Map() }, '无法判断是否空闲'],
  ];
  for (const [input, want] of cases) assert.equal(tidyRow(input).text, want);
});

// Only a strict user pin survives the close/storage boundary. Legacy records
// and automatic labels keep their prior, unpinned restore behavior.
test('closed pinned metadata survives storage and normalizes legacy or invalid pins', () => {
  for (const pinned of [true, false, undefined, 'true', 1]) {
    const [rec] = recordClosed([], shell({ pinned }));
    assert.equal(rec.pinned, pinned === true);
    const [loaded] = normalizeClosed(JSON.parse(JSON.stringify([rec])));
    assert.equal(loaded.pinned, pinned === true);
  }
  const [legacy, invalid] = normalizeClosed([shell(), shell({ pinned: 'true' })]);
  assert.equal(legacy.pinned, false);
  assert.equal(invalid.pinned, false);
});
