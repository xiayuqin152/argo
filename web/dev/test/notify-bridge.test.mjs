// node --test web/dev/test/ - the page half of the Agent notification bridge:
// the two switches the shell owns (R2-4, BH-NEXT-09) and the visible-runs
// report the shell evaluates against (BH-NEXT-02). The real page is covered by
// web/dev/e2e-notify-settings.mjs.
import test from 'node:test';
import assert from 'node:assert/strict';
import { createNotifySettingsSync, createVisibleReporter } from '../../js/notify-bridge-model.js';

function sync() {
  const sent = [];
  const applied = [];
  const s = createNotifySettingsSync({
    query: (n, d, a, r) => sent.push(['query', n, d, ...(a === true && r === true ? [] : [a, r])]),
    publish: (n, d, a, r) => sent.push(['publish', n, d, ...(a === true && r === true ? [] : [a, r])]),
    apply: (n, d, a, r) => applied.push([n, d, ...(a === true && r === true ? [] : [a, r])]),
  });
  return { s, sent, applied };
}

test('the boot query proposes the local pair and the shell reply is applied', () => {
  const { s, sent, applied } = sync();
  s.start({ notifyNeedsYou: true, notifyDone: true });
  assert.deepEqual(sent, [['query', true, true]]);
  s.reply(false, true);
  assert.deepEqual(applied, [[false, true]]);
  // Applying saves the settings, which reports the shell's own pair back:
  // nothing is sent.
  s.changed({ notifyNeedsYou: false, notifyDone: true });
  assert.deepEqual(sent, [['query', true, true]]);
  // A later toggle reaches the shell.
  s.changed({ notifyNeedsYou: false, notifyDone: false });
  assert.deepEqual(sent.at(-1), ['publish', false, false]);
});

test('saving an unrelated setting never sends the switches, before or after the reply', () => {
  const { s, sent } = sync();
  s.start({ notifyNeedsYou: true, notifyDone: true, theme: 'dark' });
  s.changed({ notifyNeedsYou: true, notifyDone: true, theme: 'light' });
  assert.deepEqual(sent, [['query', true, true]], 'R2-4: the shell value must not be overwritten by the local seed');
  s.reply(false, false);
  s.changed({ notifyNeedsYou: false, notifyDone: false, theme: 'dark' });
  assert.deepEqual(sent, [['query', true, true]]);
});

test('BH-NEXT-09: a toggle before the reply wins over the late reply', () => {
  const { s, sent, applied } = sync();
  s.start({ notifyNeedsYou: true, notifyDone: true });
  s.changed({ notifyNeedsYou: false, notifyDone: true });
  assert.deepEqual(sent.at(-1), ['publish', false, true]);
  // The shell answered the query with what it held before the toggle.
  s.reply(true, false);
  assert.deepEqual(applied, [], 'the late reply is dropped');
  // The page keeps tracking its own (toggled) pair.
  s.changed({ notifyNeedsYou: false, notifyDone: true });
  assert.equal(sent.length, 2);
});

test('FT79-01: the 「需要你时通知」 sub-switch travels with the pair', () => {
  const { s, sent, applied } = sync();
  s.start({ notifyNeedsYou: true, notifyDone: true, notifyAsking: false });
  assert.deepEqual(sent, [['query', true, true, false, true]]);
  s.reply(true, true, false);
  assert.deepEqual(applied, [[true, true, false, true]]);
  s.changed({ notifyNeedsYou: true, notifyDone: true, notifyAsking: true });
  assert.deepEqual(sent.at(-1), ['publish', true, true], 'a change of only the sub-switch is sent');
  s.reply(true, true); // an older shell without the sub-switch: on
  assert.deepEqual(applied.at(-1), [true, true]);
});

function reporter() {
  const sent = [];
  const timers = new Map();
  let id = 0;
  let current = { runs: [], terminals: [] };
  const publish = createVisibleReporter({
    lists: () => current,
    send: (runs, terminals) => sent.push([...runs, '|', ...terminals].join(' ')),
    setTimer: (fn) => { timers.set(++id, fn); return id; },
    clearTimer: (t) => timers.delete(t),
  });
  const fire = () => { const fns = [...timers.values()]; timers.clear(); for (const fn of fns) fn(); };
  return { publish, sent, fire, set: (runs, terminals = []) => { current = { runs, terminals }; } };
}

test('BH-NEXT-02: a focus or visibility change is reported at once', () => {
  const r = reporter();
  r.set(['run-1'], ['t1']);
  r.publish(true);
  assert.deepEqual(r.sent, ['run-1 | t1'], 'no timer has to fire first');
  r.set([], []); // blur
  r.publish(true);
  assert.deepEqual(r.sent, ['run-1 | t1', '|']);
  // The settle check after it sends nothing new.
  r.fire();
  assert.equal(r.sent.length, 2);
});

test('a forced report repeats an unchanged set; ordinary triggers share one debounced report', () => {
  const r = reporter();
  r.set(['run-1']);
  r.publish(true);
  r.fire();
  r.publish(true);
  assert.equal(r.sent.length, 2, 'the shell may have cleared its copy');
  r.fire();
  r.set(['run-2']);
  r.publish();
  r.publish();
  assert.equal(r.sent.length, 2, 'debounced');
  r.fire();
  assert.deepEqual(r.sent.at(-1), 'run-2 |');
  r.publish();
  r.fire();
  assert.equal(r.sent.length, 3, 'unchanged lists are not resent');
});

test('the settle check catches a change that lands just after the forced report', () => {
  const r = reporter();
  r.set(['run-1']);
  r.publish(true);
  r.set([]);
  r.fire();
  assert.deepEqual(r.sent, ['run-1 |', '|']);
});

test('FT74-02: the 「完成时通知」 sub-switch travels too; an older shell keeps it on', () => {
  const { s, sent, applied } = sync();
  s.start({ notifyNeedsYou: true, notifyDone: true, notifyReply: false });
  assert.deepEqual(sent, [['query', true, true, true, false]]);
  s.reply(true, true, true, false);
  assert.deepEqual(applied, [[true, true, true, false]]);
  s.changed({ notifyNeedsYou: true, notifyDone: true, notifyReply: true });
  assert.deepEqual(sent.at(-1), ['publish', true, true]);
});

function fullSync() {
  const sent = [], applied = [];
  const s = createNotifySettingsSync({
    query: (...v) => sent.push(['query', ...v]),
    publish: (...v) => sent.push(['publish', ...v]),
    apply: (...v) => applied.push(v),
  });
  return { s, sent, applied };
}

test('notification sounds and volumes have independent defaults and travel with the switches', () => {
  const { s, sent, applied } = fullSync();
  s.start({ notifyNeedsYou: true, notifyDone: true });
  assert.deepEqual(sent, [['query', true, true, true, true, 'default', 100, 'none', 100]]);
  s.reply(true, true, true, true, 'hero', 65, 'ping', 35);
  assert.deepEqual(applied.at(-1), [true, true, true, true, 'hero', 65, 'ping', 35]);
  s.changed({ notifyNeedsYou: true, notifyDone: true, notifyNeedsYouSound: 'hero', notifyNeedsYouVolume: 65,
    notifyDoneSound: 'submarine', notifyDoneVolume: 20 });
  assert.deepEqual(sent.at(-1), ['publish', true, true, true, true, 'hero', 65, 'submarine', 20]);
  s.changed({ notifyNeedsYou: true, notifyDone: true, notifyNeedsYouSound: 'hero', notifyNeedsYouVolume: 65,
    notifyDoneSound: 'submarine', notifyDoneVolume: 20, theme: 'light' });
  assert.equal(sent.length, 2, 'an unrelated setting does not republish the sound preferences');
});

test('an old shell reply preserves sound choices; corrupt local values are never sent', () => {
  const { s, sent, applied } = fullSync();
  s.start({ notifyNeedsYou: true, notifyDone: true, notifyNeedsYouSound: 'hero', notifyNeedsYouVolume: 55,
    notifyDoneSound: 'pop', notifyDoneVolume: 25 });
  s.reply(false, true);
  assert.deepEqual(applied.at(-1), [false, true, true, true, 'hero', 55, 'pop', 25]);
  s.changed({ notifyNeedsYou: false, notifyDone: true, notifyNeedsYouSound: 'not-a-sound', notifyNeedsYouVolume: 101,
    notifyDoneSound: 'none', notifyDoneVolume: -5 });
  assert.deepEqual(sent.at(-1), ['publish', false, true, true, true, 'default', 100, 'none', 100]);
});
