import test from 'node:test';
import assert from 'node:assert/strict';
import { El, all, settings, app, control, saved, settle, openPage, closePage, disk, writes, finish }
  from './support/settings-fixture.mjs';

// The real decorate/reset path needs only these selectors from the minimal DOM.
function installSelectors() {
  const query = El.prototype.querySelector, queries = El.prototype.querySelectorAll;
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
  return () => { El.prototype.querySelector = query; El.prototype.querySelectorAll = queries; };
}

for (const mode of ['normal', 'newer-focus', 'close', 'reopen']) {
  test(`reset focus lifecycle: ${mode}`, async () => {
    const restore = installSelectors();
    let host = null, outside = null;
    try {
      host = await openPage('resume', { planLimit: 5 });
      const reset = control(host, 'reset:continuePlanLimit');
      reset.focus();
      reset.click();
      assert.deepEqual(writes[0].body, { planLimit: 3 });
      if (mode === 'close' || mode === 'reopen') settings.closeSettings({ focus: false });
      if (mode === 'reopen') { settings.openSettings('resume'); await settle(); }
      if (mode !== 'normal') {
        outside = new El('textarea'); document.body.append(outside); outside.focus();
      }
      await finish(0);
      assert.equal(app.settings.continuePlanLimit, 3);
      assert.equal(saved().continuePlanLimit, 3);
      assert.equal(disk.self.planLimit, 3);
      const expected = mode === 'normal' ? control(host, 'continuePlanLimit') : outside;
      assert.ok(document.activeElement === expected, 'late reset completion must not steal a newer focus owner');
    } finally {
      outside?.remove();
      if (host) await closePage(host);
      restore();
    }
  });
}
