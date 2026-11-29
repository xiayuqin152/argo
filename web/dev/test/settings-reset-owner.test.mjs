import test from 'node:test';
import assert from 'node:assert/strict';
import { El, all, settings, app, control, emit, saved, settle, openPage, closePage, disk, writes, finish, switchHost, toastCount }
  from './support/settings-fixture.mjs';

// Reuse the small DOM/transport fixture, adding document focus events and the
// browser's body fallback when a focused subtree is removed. The second mode
// retains the fixture's original detached activeElement as a control.
function installDOM() {
  const query = El.prototype.querySelector, queries = El.prototype.querySelectorAll, remove = El.prototype.removeChild, focus = El.prototype.focus;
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
  El.prototype.querySelectorAll = function (selector) {
    const nodes = all(this).filter((n) => n !== this);
    if (selector === '.set-row') return nodes.filter((n) => n.classList.contains('set-row'));
    if (selector === '.lbl') return nodes.filter((n) => n.classList.contains('lbl'));
    if (selector === 'small') return nodes.filter((n) => n.tagName === 'SMALL');
    if (selector === '[data-key]') return nodes.filter((n) => n.dataset.key);
    if (selector === '[data-key]:not(.set-reset)') return nodes.filter((n) => n.dataset.key && !n.classList.contains('set-reset'));
    if (selector === '.set-changed, .set-reset, .set-reset-slot, .set-read-err') {
      return nodes.filter((n) => ['set-changed', 'set-reset', 'set-reset-slot', 'set-read-err'].some((key) => n.classList.contains(key)));
    }
    return queries.call(this, selector);
  };
  El.prototype.querySelector = function (selector) { return this.querySelectorAll(selector)[0] || null; };
  El.prototype.removeChild = function (node) {
    const focused = node.contains?.(document.activeElement) && document.activeElement?.isConnected;
    const result = remove.call(this, node);
    if (focused && process.env.SETTINGS_KEEP_REMOVED_FOCUS !== '1') document.activeElement = document.body;
    return result;
  };
  const restore = () => {
    El.prototype.querySelector = query; El.prototype.querySelectorAll = queries; El.prototype.removeChild = remove; El.prototype.focus = focus;
    document.addEventListener = add; document.removeEventListener = drop;
    assert.equal(restore.focusListeners(), 0, 'reset focus listeners released');
  };
  restore.focusListeners = () => (listeners.get('focusin')?.size || 0) + (listeners.get('focusout')?.size || 0);
  return restore;
}

const activeKey = () => document.activeElement?.dataset?.key || document.activeElement?.tagName;
function clickReset(host) {
  const reset = control(host, 'reset:continuePlanLimit');
  reset.focus(); reset.click();
  assert.equal(writes.length, 1);
  assert.equal(writes[0].hostID, 'self');
  assert.deepEqual(writes[0].body, { planLimit: 3 });
}
function savedDefault() {
  assert.equal(disk.self.planLimit, 3);
  assert.equal(app.settings.continuePlanLimit, 3);
  assert.equal(saved().continuePlanLimit, 3);
}

for (const mode of ['normal', 'stable-new-focus', 'sibling-reset-focus']) {
  test(`reset same-page focus: ${mode}`, async (t) => {
    const restore = installDOM();
    let host;
    try {
      host = await openPage('resume', { planLimit: 5, errors: false });
      clickReset(host);
      if (mode !== 'normal') {
        // This is the browser focus commit after a keyboard move, not a fake
        // implementation of Tab's native traversal.
        control(host, mode === 'stable-new-focus' ? 'autoResume' : 'reset:autoResume').focus();
        assert.equal(document.activeElement.isConnected, true);
      }
      const before = activeKey();
      await finish(0);
      savedDefault();
      t.diagnostic(`focus before receipt=${before}; after receipt=${activeKey()}; writes=${writes.length}`);
      if (mode === 'normal') assert.equal(document.activeElement, control(host, 'continuePlanLimit'));
      else if (mode === 'stable-new-focus') assert.equal(document.activeElement, control(host, 'autoResume'));
      else assert.equal(document.activeElement, control(host, 'reset:autoResume'), 'late reset must preserve the newer sibling reset control through decoration');
      assert.equal(restore.focusListeners(), 0);
    } finally {
      if (host) await closePage(host);
      restore();
    }
  });
}

test('reset category keyboard keeps selected tab and completes save', async () => {
  const restore = installDOM();
  let host;
  try {
    host = await openPage('resume', { planLimit: 5 });
    clickReset(host);
    const nav = all(host).find((n) => n.classList.contains('settings-nav'));
    const tab = all(host).find((n) => n.dataset.cat === 'resume');
    tab.focus();
    const event = emit(nav, 'keydown', { key: 'ArrowDown' });
    assert.equal(event.defaultPrevented, true);
    const next = document.activeElement;
    assert.notEqual(next, tab);
    assert.equal(next.getAttribute('aria-selected'), 'true');
    await finish(0);
    savedDefault();
    assert.equal(document.activeElement, next);
  } finally { if (host) await closePage(host); restore(); }
});

for (const status of [200, 500]) {
  test(`reset Escape close preserves ${status === 200 ? 'save' : 'error receipt'}`, async () => {
    const restore = installDOM();
    let host;
    try {
      host = await openPage('resume', { planLimit: 5 });
      clickReset(host);
      const shell = all(host).find((n) => n.classList.contains('settings-page'));
      const event = emit(shell, 'keydown', { key: 'Escape' });
      assert.equal(event.defaultPrevented, true);
      assert.equal(settings.settingsOpen(), false);
      const focus = document.activeElement, toasts = toastCount();
      await finish(0, status);
      assert.equal(document.activeElement, focus);
      if (status === 200) savedDefault();
      else {
        assert.equal(disk.self.planLimit, 5);
        assert.equal(app.settings.continuePlanLimit, 5);
        assert.equal(saved().continuePlanLimit, 5);
        assert.ok(toastCount() > toasts, 'closed page must still surface the active-host save refusal');
      }
    } finally { if (host) await closePage(host); restore(); }
  });
}

test('reset old-host completion preserves new-host focus and values', async () => {
  const restore = installDOM();
  let host;
  try {
    host = await openPage('resume', { planLimit: 5 });
    clickReset(host);
    await switchHost(host, 'other');
    const newer = control(host, 'autoResume');
    newer.focus();
    const cache = saved(), toasts = toastCount();
    await finish(0);
    assert.equal(disk.self.planLimit, 3);
    assert.equal(disk.other.planLimit, 7);
    assert.equal(app.settings.continuePlanLimit, 7);
    assert.deepEqual(saved(), cache);
    assert.equal(document.activeElement, newer);
    assert.equal(toastCount(), toasts);
  } finally { if (host) await closePage(host); restore(); }
});

test('reset never regains ownership after newer focus is removed', async () => {
  const restore = installDOM();
  let host, outside;
  try {
    host = await openPage('resume', { planLimit: 5 });
    clickReset(host);
    assert.equal(restore.focusListeners(), 2);
    outside = new El('textarea'); document.body.append(outside); outside.focus();
    assert.equal(restore.focusListeners(), 0, 'new focus retires ownership immediately');
    outside.remove();
    const expected = document.activeElement;
    await finish(0);
    savedDefault();
    assert.equal(document.activeElement, expected, 'body or detached-node fallback must not revive an old reset');
  } finally { outside?.remove(); if (host) await closePage(host); restore(); }
});

test('reset category away and back retires focus even without another focus event', async () => {
  const restore = installDOM();
  let host;
  try {
    host = await openPage('resume', { planLimit: 5 });
    clickReset(host);
    settings.openSettings('automation'); settings.openSettings('resume');
    assert.equal(restore.focusListeners(), 0);
    const expected = document.activeElement;
    await finish(0);
    savedDefault();
    assert.equal(document.activeElement, expected);
  } finally { if (host) await closePage(host); restore(); }
});

test('reset close and reopen keeps the new page focus and completes the old save', async () => {
  const restore = installDOM();
  let host;
  try {
    host = await openPage('resume', { planLimit: 5, errors: false });
    clickReset(host);
    settings.closeSettings({ focus: false });
    assert.equal(restore.focusListeners(), 0);
    settings.openSettings('resume'); await settle();
    const newer = control(host, 'reset:autoResume');
    newer.focus();
    await finish(0);
    savedDefault();
    assert.equal(document.activeElement, control(host, 'reset:autoResume'));
  } finally { if (host) await closePage(host); restore(); }
});

test('reset refusal on the current page retains rollback, toast and normal focus', async () => {
  const restore = installDOM();
  let host;
  try {
    host = await openPage('resume', { planLimit: 5 });
    clickReset(host);
    const toasts = toastCount();
    await finish(0, 500);
    assert.equal(disk.self.planLimit, 5);
    assert.equal(app.settings.continuePlanLimit, 5);
    assert.equal(saved().continuePlanLimit, 5);
    assert.ok(toastCount() > toasts);
    assert.equal(document.activeElement, control(host, 'continuePlanLimit'));
    assert.equal(restore.focusListeners(), 0);
  } finally { if (host) await closePage(host); restore(); }
});

test('two queued resets preserve the second focus owner and both saved fields', async () => {
  const restore = installDOM();
  let host;
  try {
    host = await openPage('resume', { planLimit: 5, errors: false });
    clickReset(host);
    const second = control(host, 'reset:autoResume');
    second.focus(); second.click();
    assert.equal(writes.length, 1, 'same-resource write stays queued');
    await finish(0);
    assert.equal(writes.length, 2);
    assert.deepEqual(writes[1].body, { errors: true });
    assert.equal(document.activeElement, control(host, 'autoResume'));
    await finish(1);
    savedDefault();
    assert.equal(disk.self.errors, true);
    assert.equal(app.settings.autoResume, true);
    assert.equal(saved().autoResume, true);
    assert.equal(document.activeElement, control(host, 'autoResume'));
    assert.equal(restore.focusListeners(), 0);
  } finally { if (host) await closePage(host); restore(); }
});

test('local reset preserves normal feedback without a host write or focus listeners', async () => {
  const restore = installDOM();
  let host;
  try {
    host = await openPage('terminal');
    const { DEFAULT_SETTINGS } = await import('../../js/state.js');
    const number = control(host, 'termFont');
    number.value = '24'; number.valueAsNumber = 24; emit(number, 'change');
    const reset = control(host, 'reset:termFont');
    reset.focus(); reset.click();
    assert.equal(app.settings.termFont, DEFAULT_SETTINGS.termFont);
    assert.equal(saved().termFont, DEFAULT_SETTINGS.termFont);
    assert.equal(document.activeElement, control(host, 'termFont'));
    assert.equal(writes.length, 0);
    assert.equal(restore.focusListeners(), 0);
  } finally { if (host) await closePage(host); restore(); }
});
