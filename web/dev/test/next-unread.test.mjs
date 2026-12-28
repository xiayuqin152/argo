// node --test web/dev/test/ — 「下一个做完未看的 Agent」 (Mod+Ctrl+U):
// the done-and-unseen slice of OR-026's attention queue, cycling across the
// current host's workspaces with the existing read semantics, feedback when
// nothing is unread, and a conflict-free shortcut.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { attentionQueue, nextInQueue, unreadQueue } from '../../js/attention.js';
import { pageRegistrations } from './support/page-commands.mjs';
import { canonicalSpec, findConflicts } from '../../js/shortcuts-model.js';

const NOW = Date.parse('2026-12-28T08:00:00Z');
const ago = (ms) => new Date(NOW - ms).toISOString();
const card = (run, ws, state, agoMs, extra = {}) => ({
  run, ws, terminal: 't-' + run, title: run, profile: 'claude', engine: 'claude',
  state, stateStartedAt: agoMs == null ? undefined : ago(agoMs), created: ago(60 * 60e3), ...extra,
});
const workspaces = [{ id: 'w1', name: 'W1' }, { id: 'w2', name: 'W2' }];

test('unreadQueue is the done-unseen slice of attentionQueue in the same order and read semantics', () => {
  const cards = new Map([
    ['w1', [
      card('unread-old', 'w1', 'done', 12 * 60e3, { unread: true }),
      card('waiting', 'w1', 'waiting', 1000, { unread: true }),
      card('error', 'w1', 'error', 2000),
      card('seen', 'w1', 'done', 60e3, { unread: false }),
    ]],
    ['w2', [
      card('unread-new', 'w2', 'done', 3 * 60e3, { unread: true }),
      card('expired', 'w2', 'done', 40 * 60e3, { unread: true }),
    ]],
  ]);
  const queue = attentionQueue(cards, workspaces, NOW, []);
  assert.deepEqual(queue.map((a) => a.run), ['waiting', 'error', 'unread-old', 'unread-new']);
  assert.deepEqual(unreadQueue(queue, NOW).map((a) => a.run), ['unread-old', 'unread-new'], 'longest waiting first, no expired/seen');
  // Waiting for 30 minutes or more is no longer the existing unread kind.
  assert.deepEqual(unreadQueue(queue, NOW + 30 * 60e3).map((a) => a.run), []);
});

test('cycling through done-unseen Agents uses the existing queue cursor rules', () => {
  const cards = new Map([
    ['w1', [card('A', 'w1', 'done', 10 * 60e3, { unread: true })]],
    ['w2', [card('B', 'w2', 'done', 5 * 60e3, { unread: true })]],
  ]);
  const queue = attentionQueue(cards, workspaces, NOW, []);
  const unread = unreadQueue(queue, NOW);
  assert.deepEqual(unread.map((a) => a.run), ['A', 'B']);
  assert.equal(nextInQueue(unread, { current: null, last: null }).run, 'A', 'first press starts at longest waiting');
  assert.equal(nextInQueue(unread, { current: 'A', last: 'A' }).run, 'B');
  assert.equal(nextInQueue(unread, { current: 'B', last: 'B' }).run, 'A', 'wraps back to A');
  assert.equal(nextInQueue(unread, { current: 'waiting-run', last: null }).run, 'A', 'a non-unread current row starts at the head');
  assert.equal(nextInQueue(unread, { current: null, last: 'A' }).run, 'B', 'cursor survives a lost current run');
  assert.equal(nextInQueue([], { current: 'A', last: 'A' }), null);
});

function commandApi({ cards = null, workspaces: ws = workspaces, withMissing = false } = {}) {
  const source = fs.readFileSync(new URL('../../js/main.js', import.meta.url), 'utf8');
  const start = source.indexOf('const EMPTY_UNREAD =');
  const end = source.indexOf('const cardOf =', start);
  assert.ok(start >= 0 && end > start, 'main.js 的下一个做完未看命令片段仍在');
  const snippet = source.slice(start, end);
  const app = {
    wsId: 'w1',
    workspaces: withMissing ? [...ws, { id: 'w3', hostID: 'host-a' }, { id: 'w-foreign', hostID: 'host-b' }] : ws,
    agentsByWs: new Map(cards || []),
  };
  const calls = [], jumps = [], refreshed = [];
  let current = null;
  const api = vm.runInNewContext(`${snippet}\n({ nextUnreadAgent, last: () => unreadLast });`, {
    app,
    beginNavigation: () => () => true,
    activeHostID: () => 'host-a',
    sameHostID: (a, b) => a === b,
    agents: { refreshWs: async (id) => { refreshed.push(id); if (id === 'w3') app.agentsByWs.set('w3', []); return true; } },
    sidebar: { agentTerminals: () => [] },
    unreadQueue,
    attentionQueue,
    nextInQueue,
    currentRun: () => current,
    jumpTo: async (target, opts) => { jumps.push({ target, opts }); if (target) current = target.terminal; return true; },
    toast: (...args) => calls.push(args),
    Date, Promise,
  });
  return { api, app, calls, jumps, refreshed, current: () => current };
}

test('command walks unread Agents across workspaces, refreshes missing ones, and gives feedback when none remain', async () => {
  const realNow = Date.now();
  const recent = (ms) => new Date(realNow - ms).toISOString();
  const cards = new Map([
    ['w1', [card('A', 'w1', 'done', null, { unread: true, stateStartedAt: recent(10 * 60e3) }), card('W', 'w1', 'waiting', null, { unread: true, stateStartedAt: recent(1000) })]],
    ['w2', [card('B', 'w2', 'done', null, { unread: true, stateStartedAt: recent(5 * 60e3) })]],
    ['w-foreign', [card('F', 'w-foreign', 'done', null, { unread: true, stateStartedAt: recent(1) })]],
  ]);
  cards.get('w1').push(card('wrong-host', 'w1', 'done', null, {
    hostID: 'host-b', unread: true, stateStartedAt: recent(60 * 60e3),
  }));
  const h = commandApi({ cards, withMissing: true });
  assert.equal(await h.api.nextUnreadAgent(), true);
  assert.deepEqual(h.refreshed, ['w3'], 'only missing current-host workspaces refresh');
  assert.equal(h.jumps[0].target.run, 'A');
  assert.equal(h.jumps[0].opts.local, true);
  assert.equal(await h.api.nextUnreadAgent(), true);
  assert.equal(h.jumps[1].target.run, 'B');
  // B is now current; walking wraps back to A.
  assert.equal(await h.api.nextUnreadAgent(), true);
  assert.equal(h.jumps[2].target.run, 'A');
  // Reading A removes it from the queue without changing any new state shape.
  cards.get('w1')[0].unread = false;
  assert.equal(await h.api.nextUnreadAgent(), true);
  assert.equal(h.jumps[3].target.run, 'B');
  cards.get('w2')[0].unread = false;
  const before = h.jumps.length;
  assert.equal(await h.api.nextUnreadAgent(), true, 'nothing found still reports feedback');
  assert.equal(h.jumps.length, before, 'no jump when queue is empty');
  assert.deepEqual(h.calls.at(-1), ['没有做完未看的 Agent']);
  assert.equal(h.api.last(), null);
});

test('nextUnreadAgent keeps its Mod+Ctrl+U shortcut conflict-free and leaves nextAttention alone', () => {
  const regs = pageRegistrations();
  const ours = regs.filter((r) => r.id === 'nextUnreadAgent');
  assert.equal(ours.length, 1);
  assert.deepEqual(ours[0].specs, ['Mod+Ctrl+U']);
  const attention = regs.filter((r) => r.id === 'nextAttention');
  assert.equal(attention.length, 1);
  assert.deepEqual(attention[0].specs, ['Mod+Ctrl+J']);
  const commands = regs.map((r) => ({ id: r.id, defaultSpecs: r.specs }));
  for (const mac of [true, false]) {
    const conflicts = findConflicts(commands, new Map(), mac);
    for (const [key, ids] of conflicts) assert.ok(!ids.includes('nextUnreadAgent'), `${mac ? 'mac' : 'other'} conflict ${key}: ${ids.join(',')}`);
  }
  assert.equal(canonicalSpec('Mod+Ctrl+U', true), 'mod+ctrl+u');
  assert.equal(canonicalSpec('Mod+Ctrl+U', false), 'ctrl+alt+u');
  const swift = fs.readFileSync(new URL('../../../mac/Sources/LoomKit/CommandMenu.swift', import.meta.url), 'utf8');
  assert.ok(!/key:\s*"u"[^\n]*\.control/.test(swift), 'Mac menu has no conflicting ⌃⌘U');
});
