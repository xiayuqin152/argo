import test from 'node:test';
import assert from 'node:assert/strict';
import { featurePage, flush } from './support/feature-harness.mjs';

const origin = { hostID: 'host', workspace: 'ws', run: 'run', task: 'alpha', terminal: 'term' };
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
const view = (p, source, explicit = false) => p.errorView({ message: '报告格式错误', detail: 'same-raw' }, '',
  explicit ? null : source, { compact: true, ...(explicit ? { copySource: source } : {}) });

for (const scenario of [
  { name: 'execution identity', next: { ...origin, task: 'beta' } },
  { name: 'navigation scope', next: { ...origin, hostID: 'other-host', workspace: 'other-ws' }, reject: true },
  { name: 'explicit protocol-error source without diagnostics', next: { ...origin, task: 'beta' }, explicit: true },
]) test(`copy source rejects old feedback after ${scenario.name} changes with identical text`, async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const p = await featurePage(), root = p.document.createElement('div'), pending = deferred();
  p.document.body.append(root); root.append(view(p, origin, scenario.explicit));
  const retained = root.querySelector('.err-copy');
  p.context.navigator.clipboard.writeText = text => {
    p.calls.clipboard.push(text);
    return p.calls.clipboard.length === 1 ? pending.promise : Promise.resolve();
  };
  const event = p.dispatch(retained, 'click'); event.currentTarget = null;
  p.util.morph(root, [view(p, scenario.next, scenario.explicit)]);
  assert.equal(root.querySelector('.err-copy'), retained);
  if (scenario.explicit) assert.equal(root.querySelector('.failure-diagnostics-open'), null);
  if (scenario.reject) pending.reject(new Error('old copy denied')); else pending.resolve();
  await flush();
  assert.equal(retained.textContent, '复制');
  assert.equal(retained._copyReset, null);
  assert.deepEqual(p.calls.clipboard, ['报告格式错误\n\nsame-raw']);
  retained.click(); await flush();
  assert.deepEqual(p.calls.clipboard, ['报告格式错误\n\nsame-raw', '报告格式错误\n\nsame-raw']);
  assert.equal(retained.textContent, '已复制');
  t.mock.timers.tick(1500);
  assert.equal(retained.textContent, '复制');
  assert.equal(retained._copyReset, null);
});

for (const reject of [false, true]) test(`copy source permits ${reject ? 'rejection' : 'success'} after an unchanged source redraw`, async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const p = await featurePage(), root = p.document.createElement('div'), pending = deferred();
  p.document.body.append(root); root.append(view(p, { ...origin, state: 'failed' }));
  const retained = root.querySelector('.err-copy');
  p.context.navigator.clipboard.writeText = text => { p.calls.clipboard.push(text); return pending.promise; };
  const event = p.dispatch(retained, 'click'); event.currentTarget = null;
  p.util.morph(root, [view(p, { terminal: 'term', task: 'alpha', run: 'run', workspace: 'ws', hostID: 'host', state: 'crashed' })]);
  assert.equal(root.querySelector('.err-copy'), retained);
  if (reject) pending.reject(new Error('current copy denied')); else pending.resolve();
  await flush();
  const expected = reject ? '复制失败，请手动选中' : '已复制';
  assert.equal(retained.textContent, expected);
  assert.deepEqual(p.calls.clipboard, ['报告格式错误\n\nsame-raw']);
  t.mock.timers.tick(1499); assert.equal(retained.textContent, expected);
  t.mock.timers.tick(1); assert.equal(retained.textContent, '复制');
  assert.equal(retained._copyReset, null);
});

test('copy source permits a pending explicit source after redraw without adding diagnostics', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const p = await featurePage(), root = p.document.createElement('div'), pending = deferred();
  p.document.body.append(root); root.append(view(p, origin, true));
  const retained = root.querySelector('.err-copy');
  p.context.navigator.clipboard.writeText = text => { p.calls.clipboard.push(text); return pending.promise; };
  retained.click();
  p.util.morph(root, [view(p, { ...origin }, true)]);
  pending.resolve(); await flush();
  assert.equal(root.querySelector('.err-copy'), retained);
  assert.equal(root.querySelector('.failure-diagnostics-open'), null);
  assert.equal(retained.textContent, '已复制');
  t.mock.timers.tick(1500);
  assert.equal(retained.textContent, '复制');
  assert.equal(retained._copyReset, null);
});

for (const completed of [false, true]) test(`copy source removal through morph blocks an old ${completed ? 'reset' : 'completion'} on another control`, async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const p = await featurePage(), root = p.document.createElement('div'), pending = deferred();
  p.document.body.append(root); root.append(view(p, origin, true));
  const retained = root.querySelector('.err-copy');
  p.context.navigator.clipboard.writeText = text => { p.calls.clipboard.push(text); return pending.promise; };
  retained.click();
  if (completed) { pending.resolve(); await flush(); }
  const actions = retained.parentNode;
  p.util.morph(actions, [p.util.h('button.btn.next', { type: 'button' }, '下一步')]);
  assert.equal(actions.querySelector('.next'), retained);
  if (!completed) { pending.resolve(); await flush(); }
  t.mock.timers.tick(1500);
  assert.equal(retained.textContent, '下一步');
  assert.equal(retained._copyReset, null);
  assert.deepEqual(p.calls.clipboard, ['报告格式错误\n\nsame-raw']);
});
