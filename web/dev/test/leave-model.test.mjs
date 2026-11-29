// FT23-01 「我先走了」 model: remembered choices, default targets, the result
// line, what counts as coming back, restoring after a reload.
// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { leavePrefs, defaultTargets, noteResult, isReturn, restoreLeave, leaveHost, leaveKey, LEAVE_NOTE, BACK_GRACE } from '../../js/leave-model.js';

test('choices default to on and come back as last saved; junk falls back field by field', () => {
  const fresh = { notify: true, awake: true, note: true, text: LEAVE_NOTE };
  assert.deepEqual(leavePrefs(null), fresh);
  assert.deepEqual(leavePrefs({ notify: false, awake: false, note: false, text: '  早上见  ' }), { notify: false, awake: false, note: false, text: '早上见' });
  assert.deepEqual(leavePrefs({ notify: 'no', awake: 0, note: null, text: '   ' }), fresh);
  assert.deepEqual(leavePrefs({ text: 'x'.repeat(5000) }).text, LEAVE_NOTE, 'an oversized note is not kept');
  assert.deepEqual(leavePrefs('garbage'), fresh);
});

test('the note goes to working Agents by default', () => {
  const cards = [
    { run: 'a', state: 'working' }, { run: 'b', state: 'waiting' }, { run: 'c', state: 'done' },
    { run: 'd', state: 'working' }, { run: 'e', state: 'error' }, { state: 'working' },
  ];
  assert.deepEqual(defaultTargets(cards), ['a', 'd']);
  assert.deepEqual(defaultTargets(undefined), []);
});

test('the result line counts queued notes and names the first failure', () => {
  assert.equal(noteResult([]), '');
  assert.equal(noteResult([{ ok: true }, { ok: true }]), '已给 2 个 Agent 排好交代，这一轮结束后发送');
  assert.equal(noteResult([{ ok: true }, { ok: false, error: 'Agent 不存在' }, { ok: false, error: '超时' }]),
    '已给 1 个 Agent 排好交代；2 个没排上：Agent 不存在');
  assert.equal(noteResult([{ ok: false }]), '交代没排上：排队失败');
});

test('only a key or a click after the grace counts as coming back', () => {
  const at = 1_000_000;
  for (const [type, dt, want] of [
    ['keydown', BACK_GRACE, true], ['pointerdown', BACK_GRACE + 1, true],
    ['keydown', BACK_GRACE - 1, false],   // the confirming click/Enter itself
    ['focus', 60_000, false],            // the window coming forward is not input
    ['wheel', 60_000, false],            // trackpad inertia
  ]) assert.equal(isReturn(at, at + dt, type), want, `${type} +${dt}`);
  assert.equal(isReturn(0, at, 'keydown'), false, 'not leaving');
});

test('a reload while away restores the departure; anything else is dropped', () => {
  const now = Date.parse('2026-11-06T08:00:00Z');
  const at = now - 7 * 3600_000;
  assert.deepEqual(restoreLeave({ at }, now), { at });
  for (const bad of [null, {}, { at: 'x' }, { at: now + 60_000 }, { at: 0 }, { at: now - 8 * 24 * 3600_000 }]) {
    assert.equal(restoreLeave(bad, now), null, JSON.stringify(bad));
  }
});

// BG41-01: the Mac shell gives a reused tunnel port (the same origin, so the
// same localStorage) to another host. A departure written for host A must not
// make host B's page leave; the shell's host id wins, the dev machine's name
// from /api/health is the fallback, and with neither nothing is kept.
test('the departure and the choices are kept per host', () => {
  assert.equal(leaveHost({ shell: 'h-1', server: 'devbox' }), 'h-1');
  assert.equal(leaveHost({ shell: undefined, server: 'devbox' }), 'devbox');
  for (const bad of [{}, { shell: '', server: '' }, { shell: 5, server: null }, { server: 'a\nb' }, { server: 'x'.repeat(201) }]) {
    assert.equal(leaveHost(bad), null, JSON.stringify(bad));
  }
  const storage = new Map();
  const now = Date.parse('2026-11-06T08:00:00Z');
  storage.set(leaveKey('loom.leave.active', 'host-a'), { at: now - 3600_000 });
  assert.deepEqual(restoreLeave(storage.get(leaveKey('loom.leave.active', 'host-a')), now), { at: now - 3600_000 }, 'A gets its departure back');
  assert.equal(restoreLeave(storage.get(leaveKey('loom.leave.active', 'host-b')), now), null, 'B on the same port does not leave');
  assert.notEqual(leaveKey('loom.leave.prefs', 'host-a'), leaveKey('loom.leave.prefs', 'host-b'));
  assert.equal(leaveKey('loom.leave.active', 'a:b'), 'loom.leave.active:a%3Ab', 'a host name cannot forge another key');
  assert.equal(leaveKey('loom.leave.active', null), null, 'unknown host: nothing is read or written');
});
