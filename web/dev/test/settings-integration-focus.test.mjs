import test from 'node:test';
import assert from 'node:assert/strict';
import { El, all, settings, app, control, saved, settle, openPage, closePage, disk, writes, finish, records, windowListeners }
  from './support/settings-fixture.mjs';

const key = 'continuePlan', label = '计划没做完时自动续跑';
function installSelectors() {
  const query = El.prototype.querySelector, queries = El.prototype.querySelectorAll, focus = El.prototype.focus, remove = El.prototype.removeChild;
  const add = document.addEventListener, drop = document.removeEventListener;
  const listeners = new Map();
  document.addEventListener = (type, fn) => {
    if (!listeners.has(type)) listeners.set(type, new Set());
    listeners.get(type).add(fn);
  };
  document.removeEventListener = (type, fn) => listeners.get(type)?.delete(fn);
  const dispatch = (type, target, relatedTarget) => {
    for (const fn of [...(listeners.get(type) || [])]) fn({ type, target, relatedTarget });
  };
  El.prototype.focus = function () {
    const previous = document.activeElement;
    if (previous === this) return;
    if (previous?.isConnected) dispatch('focusout', previous, this);
    focus.call(this);
    dispatch('focusin', this, previous);
  };
  El.prototype.removeChild = function (node) {
    const focused = node.contains?.(document.activeElement) && document.activeElement?.isConnected;
    const result = remove.call(this, node);
    if (focused && process.env.SETTINGS_KEEP_REMOVED_FOCUS !== '1') document.activeElement = document.body;
    return result;
  };
  El.prototype.querySelectorAll = function (selector) {
    const nodes = all(this).filter((n) => n !== this);
    if (selector === '.set-row') return nodes.filter((n) => n.classList.contains('set-row'));
    if (selector === '.lbl') return nodes.filter((n) => n.classList.contains('lbl'));
    if (selector === 'small') return nodes.filter((n) => n.tagName === 'SMALL');
    if (selector === '[data-key]') return nodes.filter((n) => n.dataset.key);
    if (selector === '[data-key]:not(.set-reset)') return nodes.filter((n) => n.dataset.key && !n.classList.contains('set-reset'));
    if (selector === '[role="switch"][data-key]') return nodes.filter((n) => n.getAttribute('role') === 'switch' && n.dataset.key);
    if (selector === '.set-changed, .set-reset, .set-reset-slot, .set-read-err') {
      return nodes.filter((n) => ['set-changed', 'set-reset', 'set-reset-slot', 'set-read-err'].some((name) => n.classList.contains(name)));
    }
    return queries.call(this, selector);
  };
  El.prototype.querySelector = function (selector) { return this.querySelectorAll(selector)[0] || null; };
  return () => {
    El.prototype.querySelector = query; El.prototype.querySelectorAll = queries;
    El.prototype.focus = focus; El.prototype.removeChild = remove;
    document.addEventListener = add; document.removeEventListener = drop;
    assert.equal((listeners.get('focusin')?.size || 0) + (listeners.get('focusout')?.size || 0), 0, 'reset focus listeners released');
  };
}
function paletteCommand() {
  const command = settings.settingCommands().find((c) => c.title.includes(label) && c.id.startsWith('setting:row:'));
  assert.ok(command, 'real production palette command');
  return command;
}
const toasts = () => all(document.body).filter((n) => n.classList.contains('toast'));
const undo = () => toasts().flatMap(all).find((n) => n.classList.contains('toast-action') && n.textContent === '撤销');
async function lifecycle(fn, overrides = {}) {
  const restore = installSelectors();
  let host = null, outside = null;
  const pending = [];
  try {
    host = await openPage('resume', overrides);
    const run = () => { const promise = paletteCommand().run(); pending.push(promise); return promise; };
    outside = new El('textarea'); document.body.append(outside);
    await fn({ host, run, outside });
  } finally {
    outside.remove();
    if (host) await closePage(host);
    await Promise.allSettled(pending);
    restore();
  }
}

test('integration: boolean reset consumes setSwitch results without changing normal focus restoration', async () => {
  await lifecycle(async ({ host }) => {
    const reset = control(host, 'reset:continuePlan'); reset.focus(); reset.click();
    assert.deepEqual(writes[0].body, { plan: false });
    await finish(0);
    assert.equal(app.settings[key], false);
    assert.equal(saved()[key], false);
    assert.equal(disk.self.plan, false);
    assert.ok(document.activeElement === control(host, key));
  }, { plan: true });
});

test('integration: reset followed by a new palette choice preserves the new form and allows normal undo', async () => {
  await lifecycle(async ({ host, run, outside }) => {
    const reset = control(host, 'reset:continuePlan'); reset.focus(); reset.click();
    settings.closeSettings({ focus: false }); settings.openSettings('resume'); await settle();
    const flip = run(); await settle();
    assert.equal(app.settings[key], true, 'new palette intent is pending behind reset');
    outside.focus();
    await finish(0);
    assert.equal(app.settings[key], true, 'old reset acknowledgement cannot replace the new choice');
    assert.ok(document.activeElement === outside, 'old reset cannot focus the reopened form');
    await finish(1); await flip;
    assert.ok(undo(), 'the latest palette operation still has its normal undo');
    outside.focus();
    undo().click(); await settle();
    assert.deepEqual(writes[2].body, { plan: false });
    await finish(2);
    assert.equal(app.settings[key], false);
    assert.equal(saved()[key], false);
    assert.equal(disk.self.plan, false);
  }, { plan: true });
});

test('integration: a response render restores a newly focused sibling reset before the old callback', async () => {
  await lifecycle(async ({ host }) => {
    const reset = control(host, 'reset:continuePlanLimit'); reset.focus(); reset.click();
    const sibling = control(host, 'reset:autoResume'); sibling.focus();
    await finish(0);
    assert.equal(app.settings.continuePlanLimit, 3);
    assert.equal(saved().continuePlanLimit, 3);
    assert.equal(disk.self.planLimit, 3);
    assert.equal(document.activeElement?.dataset.key, 'reset:autoResume', 'the sibling logical focus owner survives decorate and the old reset callback');
  }, { planLimit: 5, errors: false });
});

test('integration: an older reset callback cannot preempt a newer reset focus owner', async () => {
  await lifecycle(async ({ host }) => {
    const first = control(host, 'reset:autoResume'); first.focus(); first.click();
    const second = control(host, 'reset:continuePlanLimit'); second.focus(); second.click();
    assert.equal(writes.length, 1, 'the newer reset waits on the same resource queue');
    await finish(0);
    assert.notEqual(document.activeElement?.dataset.key, 'autoResume', 'the earlier reset must not preempt the newer numeric reset');
    assert.equal(app.settings.continuePlanLimit, 3, 'newer reset intent remains pending');
    await finish(1);
    assert.ok(document.activeElement === control(host, 'continuePlanLimit'), 'the latest reset restores its own field');
  }, { errors: false, planLimit: 5 });
});

test('integration: an old undo cannot write or refocus a form after a newer reset', async () => {
  await lifecycle(async ({ host, run, outside }) => {
    const flip = run(); await settle(); await finish(0); await flip;
    const oldUndo = undo(); assert.ok(oldUndo);
    const reset = control(host, 'reset:continuePlan'); reset.focus(); reset.click();
    settings.closeSettings({ focus: false }); settings.openSettings('resume'); await settle();
    outside.focus();
    oldUndo.click(); await settle();
    assert.equal(writes.length, 2, 'old undo retires before another GET or PUT');
    assert.ok(toasts().some((n) => n.textContent.includes('之后又改过，没有撤销')));
    await finish(1);
    assert.equal(app.settings[key], false);
    assert.equal(saved()[key], false);
    assert.equal(disk.self.plan, false);
    assert.ok(document.activeElement === outside, 'old undo/reset callbacks cannot steal the new focus owner');
  });
});

for (const status of [200, 500]) {
  test(`integration: removed newer focus permanently retires queued reset on ${status}`, async (t) => {
    await lifecycle(async ({ host, outside }) => {
      const first = control(host, 'reset:autoResume'); first.focus(); first.click();
      const second = control(host, 'reset:continuePlanLimit'); second.focus(); second.click();
      assert.equal(writes.length, 1, 'both resets retain the same resource queue');
      assert.deepEqual(writes[0].body, { errors: true });
      outside.focus(); outside.remove();
      const expected = document.activeElement, beforeToasts = toasts().length;
      assert.equal(expected, process.env.SETTINGS_KEEP_REMOVED_FOCUS === '1' ? outside : document.body);
      await finish(0);
      assert.equal(writes.length, 2);
      assert.deepEqual(writes[1].body, { planLimit: 3 });
      assert.equal(document.activeElement, expected, 'older reset must not preempt the retired latest reset');
      await finish(1, status);
      const limit = status === 200 ? 3 : 5;
      assert.equal(disk.self.errors, true); assert.equal(disk.self.planLimit, limit);
      assert.equal(app.settings.autoResume, true); assert.equal(app.settings.continuePlanLimit, limit);
      assert.equal(saved().autoResume, true); assert.equal(saved().continuePlanLimit, limit);
      if (status === 500) assert.ok(toasts().length > beforeToasts, 'reset refusal still surfaces its error receipt');
      assert.ok(document.activeElement === expected, 'REVIEW_LATEST_RESET_RECLAIMED_REMOVED_FOCUS: fallback must not revive a reset after user focus moved away');
      t.diagnostic(`newerFocusRemoved=true; status=${status}; writes=${writes.length}; saved=true/${limit}; focus=${document.activeElement?.dataset.key || document.activeElement?.tagName}`);
    }, { errors: false, planLimit: 5 });
  });
}

for (const moved of [false, true]) {
  test(`integration: external scrollback paint preserves pending reset focus ownership, moved=${moved}`, async () => {
    await lifecycle(async ({ host, outside }) => {
      control(host, 'termScrollback:5000').click(); await settle();
      const beforePaint = control(host, 'termScrollback:20000');
      const reset = control(host, 'reset:continuePlan'); reset.focus(); reset.click();
      assert.deepEqual(writes[0].body, { plan: false });
      if (moved) outside.focus();
      const text = JSON.stringify({ ...saved(), termScrollback: 20000 });
      records.set('loom.settings', text);
      for (const listener of windowListeners.get('storage') || []) listener({ key: 'loom.settings', newValue: text });
      await settle();
      assert.equal(app.settings.termScrollback, 20000);
      const choice = control(host, 'termScrollback:20000');
      assert.notEqual(choice, beforePaint, 'the external change must repaint the controls');
      assert.equal(choice.getAttribute('aria-pressed'), 'true');
      if (moved) assert.equal(document.activeElement, outside, 'external paint preserves newer focus');
      await finish(0);
      assert.equal(app.settings.continuePlan, false);
      assert.equal(saved().continuePlan, false);
      assert.equal(disk.self.plan, false);
      assert.equal(document.activeElement, moved ? outside : control(host, 'continuePlan'));
    }, { plan: true });
  });
}
