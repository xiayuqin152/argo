import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { projectChat } from '../../js/agent-chat-tools-model.js';
import { annotateTurnChanges, toolEdits } from '../../js/agent-chat-changes.js';
import { chatDiffCounts } from '../../js/agent-chat-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';

const source = fs.readFileSync(new URL('../../js/agent-chat.js', import.meta.url), 'utf8');
const from = source.indexOf('  renderItems(replace) {'), to = source.indexOf('  renderTurn(', from);
const runFrom = source.indexOf('  renderRun(card) {'), runTo = source.indexOf('  async interrupt()', runFrom);
const resetFrom = source.indexOf('  resetWindow() {'), resetTo = source.indexOf('  invalidateSession(', resetFrom);
const turnStateFrom = source.indexOf('function processTurnRunning(card) {'), turnStateTo = source.indexOf('function foldTurnProcessRows', turnStateFrom);
assert.ok(from >= 0 && to > from && runFrom >= 0 && runTo > runFrom);
assert.ok(turnStateFrom >= 0 && turnStateTo > turnStateFrom);
function harness(project = projectChat) {
  let projections = 0, renders = 0, clears = 0;
  const Chat = vm.runInNewContext(`${source.slice(turnStateFrom, turnStateTo)}class Chat {${source.slice(from, to)}${source.slice(runFrom, runTo)}${source.slice(resetFrom, resetTo)}}; Chat`, {
    projectChat: (rows, previous) => { projections++; return project(rows, previous); }, chatElapsed: () => '1 秒',
  });
  const chat = new Chat();
  Object.assign(chat, { items: new Map(), windowPage: { clear() {} }, list: { replaceChildren: () => { clears++; } }, empty: {}, emptyTitle: {}, emptyText: {}, earlier: {}, next: {}, agentLabel: 'Claude', syncStopControl() {}, renderPerformance() {}, runStatus: {}, sendBtn: {}, runText: {}, syncNodes: () => { renders++; } });
  return { chat, stats: () => ({ projections, renders, clears }) };
}
const message = (id, text, role = 'assistant') => ({ id, type: 'message', role, text });

test('unchanged Chat polls retain the current message nodes and reuse their projection', () => {
  const { chat, stats } = harness();
  const row = message('a', 'A long code block\n' + 'body\n'.repeat(2000));
  chat.items.set(row.id, row);
  chat.renderItems(false);
  const projection = chat.projection();
  chat.items = new Map(chat.items);
  for (let i = 0; i < 20; i++) {
    chat.renderItems(false);
    assert.equal(chat.projection(), projection);
    chat.renderRun({ state: 'working' });
  }
  assert.deepEqual(stats(), { projections: 1, renders: 1, clears: 0 });
  assert.match(chat.runText.textContent, /正在回复/);
  chat.renderItems(true);
  assert.deepEqual(stats(), { projections: 1, renders: 1, clears: 0 });
});

test('native appends, revised same-id results, page changes and reset invalidate the projection', () => {
  const { chat, stats } = harness();
  const user = message('u', 'inspect', 'user'), call = { id: 't', type: 'tool', call: 't', name: 'Bash', text: '{"command":"make"}' };
  chat.items = new Map([[user.id, user], [call.id, call]]);
  chat.renderItems(false); chat.renderRun({ state: 'working' });
  assert.match(chat.runText.textContent, /运行 make/);
  const result = { id: 'r', type: 'result', call: 't', text: 'build completed' };
  chat.items.set(result.id, result);
  chat.renderItems(false);
  assert.equal(chat.projection().groups.at(-1).children[0].done, true);
  chat.items.set(result.id, { ...result, text: 'Exit code 2\nfailed', failed: true });
  chat.renderItems(false);
  assert.equal(chat.projection().groups.at(-1).children[0].failed, true);
  chat.items = new Map([['old', message('old', 'another page')]]);
  chat.renderItems(true);
  assert.equal(chat.projection().groups[0].children[0].text, 'another page');
  chat.resetWindow();
  chat.renderItems(false);
  assert.equal(chat.empty.hidden, false);
  assert.equal(chat.projection().lastUser, undefined, 'identity reset retains no user from the previous session');
  assert.deepEqual(stats(), { projections: 5, renders: 5, clears: 0 });
});

test('clipping a leading assistant turn preserves its container while native messages survive', () => {
  const { chat } = harness();
  const rows = Array.from({ length: 301 }, (_, i) => message(`record:${i}`, `Block ${i}`));
  chat.items = new Map(rows.slice(0, 300).map(row => [row.id, row]));
  const turn = chat.projection().groups[0].id;
  chat.items = new Map(rows.slice(1).map(row => [row.id, row]));
  assert.equal(chat.projection().groups[0].id, turn);
  assert.equal(chat.projection().groups[0].children[0], rows[1]);
  chat.resetWindow();
  chat.items = new Map(rows.slice(1).map(row => [row.id, row]));
  assert.notEqual(chat.projection().groups[0].id, turn, 'a session reset does not retain the old container');
});

test('leading-turn reuse respects user boundaries and native children inside readonly runs', () => {
  const { chat } = harness();
  const a = message('a', 'previous answer'), u = message('u', 'next question', 'user');
  const reads = Array.from({ length: 3 }, (_, i) => ({ id: `read${i}`, type: 'tool', call: `read${i}`, name: 'Read', text: JSON.stringify({ file_path: `${i}.go` }) }));
  chat.items = new Map([a, u, ...reads].map(row => [row.id, row]));
  const groups = chat.projection().groups, turn = groups.at(-1).id;
  chat.items = new Map(reads.slice(1).map(row => [row.id, row]));
  assert.equal(chat.projection().groups[0].id, turn);
  assert.notEqual(turn, groups[0].id, 'the preceding user boundary separates assistant turns');
  const result = { id: 'result', type: 'result', call: reads[1].call, text: 'read failed', failed: true };
  chat.items.set(result.id, result);
  assert.equal(chat.projection().groups[0].children[0].children[0].failed, true);
  chat.items = new Map([[reads[2].id, reads[2]]]);
  assert.equal(chat.projection().groups[0].id, turn, 'a clipped readonly run may become one tool');
});

test('immutable transcript reuse keeps same-id updates and mutable receipts observable', () => {
  const start = source.indexOf('  syncNodes('), end = source.indexOf('  itemNode(', start);
  const Chat = vm.runInNewContext(`class Chat {${source.slice(start, end)}}; Chat`), chat = new Chat();
  const parent = { children: [], append(node) { this.children.push(node); } };
  const make = row => ({ dataset: {}, text: row.text || row.status, querySelectorAll: () => [],
    replaceWith(node) { parent.children.splice(parent.children.indexOf(this), 1, node); }, remove() { parent.children.splice(parent.children.indexOf(this), 1); } });
  const row = message('same', 'original native text');
  chat.syncNodes(parent, [row], make, null, true); const original = parent.children[0];
  chat.syncNodes(parent, [row], make, null, true); assert.equal(parent.children[0], original);
  chat.syncNodes(parent, [{ ...row, text: 'revised native text' }], make, null, true);
  assert.equal(parent.children[0].text, 'revised native text');
  const receipt = { id: 'receipt', status: 'sending' };
  chat.syncNodes(parent, [receipt], make); receipt.status = 'delivered'; chat.syncNodes(parent, [receipt], make);
  assert.equal(parent.children[0].text, 'delivered');
});

function measuredProjection() {
  const counts = { parses: 0, serializedChars: 0, built: 0, replaced: 0 };
  const json = { parse(text) { counts.parses++; return JSON.parse(text); }, stringify(value) {
    const text = JSON.stringify(value); counts.serializedChars += text.length; return text;
  } };
  const model = fs.readFileSync(new URL('../../js/agent-chat-tools-model.js', import.meta.url), 'utf8')
    .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const project = vm.runInNewContext(`${model}; projectChat`, { JSON: json, annotateTurnChanges, toolEdits, chatDiffCounts });
  const { chat } = harness(project);
  const a = source.indexOf('  syncNodes('), b = source.indexOf('  itemNode(', a);
  const Sync = vm.runInNewContext(`class Sync {${source.slice(a, b)}}; Sync`, { JSON: json }), sync = new Sync();
  const parent = { children: [], append(node) { this.children.push(node); } };
  const make = () => {
    counts.built++;
    return { dataset: {}, querySelectorAll: () => [], replaceWith(node) {
      counts.replaced++; parent.children.splice(parent.children.indexOf(this), 1, node);
    }, remove() { parent.children.splice(parent.children.indexOf(this), 1); } };
  };
  return { chat, counts, reset() { for (const key of Object.keys(counts)) counts[key] = 0; },
    project(rows) { chat.items = new Map(rows.map(row => [row.id, row])); return chat.projection(); },
    sync(items) { sync.syncNodes(parent, items, make, null, true); },
  };
}
const toolRows = n => Array.from({ length: n }, (_, i) => [
  message(`u${i}`, 'inspect', 'user'),
  { id: `t${i}`, call: `t${i}`, type: 'tool', name: 'Read', text: JSON.stringify({ file_path: `${i}.go` }) },
  { id: `r${i}`, call: `t${i}`, type: 'result', text: 'x'.repeat(65536) },
  message(`a${i}`, 'answer'), message(`b${i}`, 'more'),
]).flat();
const toolsOf = projection => projection.groups.flatMap(group => group.children || []).flatMap(child => child.kind === 'reads' ? child.children : [child]).filter(child => child.type === 'tool');

test('appending text reuses unchanged large tool views without parsing or serializing their output', () => {
  const f = measuredProjection(), history = toolRows(200);
  const first = f.project(history.slice(-300)); f.sync(toolsOf(first)); f.reset();
  const next = f.project([...history, message('new', 'new')].slice(-300)); f.sync(toolsOf(next));
  console.log('chat append counts', JSON.stringify(f.counts));
  assert.deepEqual(f.counts, { parses: 0, serializedChars: 0, built: 0, replaced: 0 });
});

test('same-id tool and result replacements invalidate only their own tool view, including equal text', () => {
  for (const change of ['tool', 'result', 'equal result']) {
    const f = measuredProjection(), rows = toolRows(3), before = toolsOf(f.project(rows)); f.sync(before); f.reset();
    const at = change === 'tool' ? 6 : 7;
    rows[at] = { ...rows[at], ...(change === 'result' ? { text: 'revised result', failed: true } : {}) };
    const after = toolsOf(f.project(rows)); f.sync(after);
    assert.equal(f.counts.parses, 1, change); assert.equal(after[0], before[0]); assert.equal(after[2], before[2]);
    assert.notEqual(after[1], before[1], change);
    assert.equal(f.counts.replaced, change === 'result' ? 1 : 0, change);
    if (change === 'result') { assert.equal(after[1].output, 'revised result'); assert.equal(after[1].failed, true); }
  }
});

test('unchanged reads groups retain their reference and changed children never mutate an earlier projection', () => {
  const f = measuredProjection(), rows = toolRows(4).filter(row => row.type === 'tool' || row.type === 'result');
  const first = f.project(rows).groups[0].children[0]; f.sync([first]); f.reset();
  const next = f.project([...rows, message('new', 'answer')]).groups[0].children[0]; f.sync([next]);
  assert.ok(next === first, 'unchanged readonly children reuse their group'); assert.deepEqual(f.counts, { parses: 0, serializedChars: 0, built: 0, replaced: 0 });
  const original = [...first.children];
  rows[3] = { ...rows[3], text: 'changed result' };
  const revised = f.project(rows).groups[0].children[0];
  assert.notEqual(revised, first); assert.equal(revised.children[0], original[0]); assert.notEqual(revised.children[1], original[1]);
  assert.equal(revised.children[2], original[2]); assert.deepEqual([...first.children], original);
  const added = { id: 'extra', call: 'extra', type: 'tool', name: 'Read', text: '{"file_path":"extra.go"}' };
  const grown = f.project([...rows, added]).groups[0].children[0];
  assert.equal(grown.children.length, 5); assert.equal(revised.children.length, 4);
});

test('tool view reuse follows result pairing, window membership and session reset', () => {
  const f = measuredProjection(), rows = toolRows(2), calls = rows.filter(row => row.type === 'tool');
  const initial = toolsOf(f.project(calls));
  const results = rows.filter(row => row.type === 'result').reverse();
  const paired = toolsOf(f.project([...results, ...calls]));
  assert.equal(paired[0].output, 'x'.repeat(65536)); assert.equal(paired[1].done, true);
  assert.notEqual(paired[0], initial[0]); assert.notEqual(paired[1], initial[1]);
  const clipped = toolsOf(f.project([calls[1], results[0]])); assert.equal(clipped[0], paired[1]);
  assert.equal(f.chat.projected.tools.size, 1);
  const returned = toolsOf(f.project([...results, ...calls]));
  assert.notEqual(returned[0], paired[0], 'a tool outside the preceding window is not retained');
  assert.equal(returned[1], clipped[0]);
  assert.equal(f.chat.projected.tools.size, 2);
  f.chat.resetWindow();
  assert.notEqual(toolsOf(f.project([...results, ...calls]))[1], returned[1]);
});

test('reused readonly views keep user boundaries when read runs split and merge', () => {
  const f = measuredProjection(), rows = toolRows(3).filter(row => row.type === 'tool' || row.type === 'result');
  const first = f.project(rows).groups[0].children[0], user = message('boundary', 'new question', 'user');
  const split = f.project([...rows.slice(0, 4), user, ...rows.slice(4)]);
  assert.equal(split.groups.length, 3); assert.equal(split.groups[1].kind, 'user');
  assert.equal(split.groups[0].children[0].children.length, 2);
  assert.equal(split.groups[2].children[0], first.children[2]);
  const merged = f.project(rows).groups[0].children[0];
  assert.equal(merged.children.length, 3); assert.ok(merged !== first);
  assert.deepEqual([...merged.children], [...first.children]);
});

test('user-message projection caches unchanged references, invalidates same-id replacements, and evicts outside window or reset', () => {
  const f = measuredProjection();
  const usersOf = (projection) => projection.groups.filter((g) => g.kind === 'user');
  const u0 = message('u0', 'first prompt', 'user');
  const u1 = message('u1', 'second prompt', 'user');
  const u2 = message('u2', 'third prompt', 'user');
  const rows = [u0, message('a0', 'reply 0'), u1, message('a1', 'reply 1'), u2, message('a2', 'reply 2')];
  const first = f.project(rows);
  const firstUsers = usersOf(first);
  assert.equal(first.users.size, 3);
  f.sync(firstUsers);
  f.reset();

  // a) Appending a tail message reuses unchanged user-message references so syncNodes hits O(1) identity fast path.
  const appended = f.project([...rows, message('a3', 'streamed tail')]);
  const appendedUsers = usersOf(appended);
  assert.deepEqual(appendedUsers, firstUsers);
  for (let i = 0; i < firstUsers.length; i++) assert.equal(appendedUsers[i], firstUsers[i]);
  f.sync(appendedUsers);
  assert.deepEqual(f.counts, { parses: 0, serializedChars: 0, built: 0, replaced: 0 });

  // b) Replacing a user message with a new same-id object (revised or equal text) invalidates only that user entry.
  for (const revisedText of ['revised prompt', 'second prompt']) {
    const beforeProj = f.project(rows);
    const beforeUsers = usersOf(beforeProj);
    f.sync(beforeUsers);
    f.reset();
    const replacedRows = rows.map((r) => (r.id === 'u1' ? { ...r, text: revisedText } : r));
    const afterProj = f.project(replacedRows);
    const afterUsers = usersOf(afterProj);
    assert.equal(afterUsers[0], beforeUsers[0]);
    assert.notEqual(afterUsers[1], beforeUsers[1]);
    assert.equal(afterUsers[2], beforeUsers[2]);
    f.sync(afterUsers);
    assert.equal(f.counts.replaced, revisedText === 'revised prompt' ? 1 : 0);
  }

  // c) Clipping a user message out of the window evicts it from projected.users, and resetWindow() clears cached views.
  const baseProj = f.project(rows);
  const clippedProj = f.project(rows.slice(2));
  assert.equal(clippedProj.users.size, 2);
  assert.equal(clippedProj.users.has(u0), false);
  assert.equal(clippedProj.users.get(u1), baseProj.users.get(u1));
  assert.equal(clippedProj.users.get(u2), baseProj.users.get(u2));
  const returnedProj = f.project(rows);
  assert.notEqual(returnedProj.users.get(u0), baseProj.users.get(u0), 'evicted user message is not retained');
  assert.equal(returnedProj.users.get(u1), clippedProj.users.get(u1));
  f.chat.resetWindow();
  const afterReset = f.project(rows);
  assert.notEqual(afterReset.users.get(u1), returnedProj.users.get(u1), 'resetWindow discards cached user views');
});

test('transcript syncNodes uses zero JSON.stringify via sameTranscriptValue and guards container kind transitions', () => {
  const f = measuredProjection();
  const rows = toolRows(3);
  const first = toolsOf(f.project(rows));
  f.sync(first);
  assert.equal(f.counts.serializedChars, 0, 'initial transcript sync never calls JSON.stringify');
  f.reset();

  // Deep-cloned identical objects skip DOM replacement with zero JSON.stringify.
  const cloned = structuredClone(first);
  f.sync(cloned);
  assert.deepEqual(f.counts, { parses: 0, serializedChars: 0, built: 0, replaced: 0 });

  // Single modified item replaces only itself with zero JSON.stringify.
  const revised = structuredClone(first);
  revised[1].output = 'updated output';
  f.sync(revised);
  assert.equal(f.counts.serializedChars, 0);
  assert.equal(f.counts.replaced, 1);

  // Container fast-path requires matching kind so same-id kind transitions rebuild cleanly.
  const a = source.indexOf('  syncNodes('), b = source.indexOf('  itemNode(', a);
  const Sync = vm.runInNewContext(`class Sync {${source.slice(a, b)}}; Sync`), sync = new Sync();
  const parent = { children: [], append(node) { this.children.push(node); } };
  let built = 0;
  const make = (item) => ({ dataset: {}, kind: item.kind, built: ++built, querySelectorAll: () => [],
    replaceWith(node) { parent.children.splice(parent.children.indexOf(this), 1, node); },
    remove() { parent.children.splice(parent.children.indexOf(this), 1); } });
  const single = { id: 'r1', kind: 'read', type: 'tool', label: '读 a.js' };
  const grouped = { id: 'r1', kind: 'reads', children: [single, { id: 'r2', kind: 'read', type: 'tool', label: '读 b.js' }] };
  const update = (node, it) => (node.kind === 'reads' && it.kind === 'reads' ? true : false);
  sync.syncNodes(parent, [single], make, update, true);
  assert.equal(parent.children[0].kind, 'read');
  sync.syncNodes(parent, [grouped], make, update, true);
  assert.equal(parent.children[0].kind, 'reads');
  assert.equal(built, 2);
  // Same kind + same children references hits fast-path without calling update/make.
  sync.syncNodes(parent, [{ id: 'r1', kind: 'reads', children: [...grouped.children] }], make, () => { throw Error('should hit fast-path'); }, true);
  assert.equal(built, 2);
  // Shrinking back from reads group to single tool rebuilds cleanly.
  sync.syncNodes(parent, [single], make, update, true);
  assert.equal(parent.children[0].kind, 'read');
  assert.equal(built, 3);
  // Undefined vs omitted property equivalence matches JSON.stringify semantics.
  assert.equal(sync.sameTranscriptValue({ id: 'x', a: 1, b: undefined }, { id: 'x', a: 1 }), true);
  assert.equal(sync.sameTranscriptValue({ id: 'x', a: [1, { k: 'v' }] }, { id: 'x', a: [1, { k: 'v' }] }), true);
  assert.equal(sync.sameTranscriptValue({ id: 'x', a: [1, { k: 'v' }] }, { id: 'x', a: [1, { k: 'w' }] }), false);
});

test('ChatWindow incremental read tracks byId/base across empty tails, in-place updates, and eviction', () => {
  const w = new ChatWindow();
  const makeItems = (n, offset = 0, prefix = 'm') => Array.from({ length: n }, (_, i) => ({ id: `${prefix}:${i}`, offset, text: `${prefix}:${i}` }));
  assert.equal(w.read({ items: makeItems(300, 0), start: 0, end: 100, newer: false }, 'latest'), true);
  const beforeItems = w.items;
  // Empty tail returns false and keeps existing items array untouched.
  assert.equal(w.read({ items: [], start: 100, end: 120, newer: false }, 'tail'), false);
  assert.equal(w.items, beforeItems);
  assert.equal(w.end, 120);
  // Tail eviction shifts base and deletes evicted keys from byId while preserving surviving lookups.
  assert.equal(w.read({ items: makeItems(5, 100, 'n'), start: 100, end: 200, newer: false }, 'tail'), true);
  assert.equal(w.read({ items: makeItems(300, 200, 'p'), start: 200, end: 300, newer: false }, 'tail'), true);
  assert.equal(w.start, 200);
  assert.equal(w.byId.has('m:0'), false);
  assert.equal(w.byId.has('p:0'), true);
  assert.ok(w.base > 0);
  // Updating an existing surviving item after base shifted updates in place without duplicating.
  const updated = { id: 'p:10', offset: 200, text: 'revised-p10' };
  assert.equal(w.read({ items: [updated], start: 300, end: 310, newer: false }, 'tail'), true);
  assert.equal(w.items.length, 300);
  assert.equal(w.items[10], updated);
  assert.equal(w.byId.get('p:10') - w.base, 10);
});
