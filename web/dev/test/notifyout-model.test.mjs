// node --test web/dev/test/ - FT14-01: what the target editor asks loomd to preview.
import test from 'node:test';
import fs from 'node:fs';
import assert from 'node:assert/strict';
import { previewEvents, previewRequest, createLatest, DIGEST, EVENTS, defaultEvents, outboxStatusLabel, outboxTone, outboxCounts } from '../../js/notifyout-model.js';

test('the preview offers the chosen events and the daily review', () => {
  assert.deepEqual(previewEvents(['agent.question', 'task.done']), ['agent.question', 'task.done', DIGEST]);
  assert.deepEqual(previewEvents([]), [DIGEST]);
});

test('signing is previewed for a Lark target that has or gets a secret; the secret is never sent', () => {
  const base = { kind: 'lark', includeBody: true, event: 'task.done' };
  for (const [form, signed] of [
    [{ secretTyped: 'k' }, true],
    [{ hasSecret: true }, true],
    [{ hasSecret: true, clearSecret: true }, false],
    [{}, false],
    [{ kind: 'json', secretTyped: 'k' }, false],
  ]) {
    const req = previewRequest({ ...base, ...form });
    assert.equal(req.signed, signed, JSON.stringify(form));
    assert.deepEqual(Object.keys(req).sort(), ['event', 'includeBody', 'kind', 'signed']);
  }
});

test('only the newest preview answer is shown', () => {
  const latest = createLatest();
  const a = latest.next();
  const b = latest.next();
  assert.equal(latest.current(a), false);
  assert.equal(latest.current(b), true);
});

// EX1-09: the page offers exactly loomd's selectable events in its order;
// a new target starts with all of them except agent.done.
test('the event list is argo AllEvents and agent.done starts unchecked', () => {
  const go = fs.readFileSync(new URL('../../../internal/notify/model.go', import.meta.url), 'utf8');
  const consts = Object.fromEntries([...go.matchAll(/^\s*(Event\w+)\s*=\s*"([^"]+)"/gm)].map((m) => [m[1], m[2]]));
  const all = go.match(/var AllEvents = \[\]string\{([^}]*)\}/)[1].split(',').map((s) => consts[s.trim()]);
  assert.deepEqual(EVENTS.map((e) => e[0]), all);
  assert.deepEqual(defaultEvents(), all.filter((e) => e !== 'agent.done'));
  assert.ok(EVENTS.every(([, label]) => label));
});

// feat/notify-outbox: the status line and the history rows share one table.
test('delivery states have labels, tones and a compact status line', () => {
  assert.equal(outboxStatusLabel('pending'), '待投递');
  assert.equal(outboxStatusLabel('sent'), '已送达');
  assert.equal(outboxStatusLabel('failed'), '发送失败');
  assert.equal(outboxStatusLabel('expired'), '已过期');
  assert.equal(outboxStatusLabel('future'), 'future');
  assert.equal(outboxTone('sent'), 'ok');
  assert.equal(outboxTone('failed'), 'bad');
  assert.equal(outboxCounts({ queued: 2, failed: 1 }), '待投递 2 · 发送失败 1');
  assert.equal(outboxCounts({ queued: 0, failed: 3 }), '发送失败 3');
  assert.equal(outboxCounts({ queued: 1 }), '待投递 1');
  assert.equal(outboxCounts({}), '');
  assert.equal(outboxCounts(undefined), '');
});
