import test from 'node:test';
import assert from 'node:assert/strict';

// Use real palette and host writes with inert DOM/storage/network adapters.
import { El, all, settings, app, control, saved, settle, openPage, closePage,
  disk, writes, finish, sw, number, holdNextRead, switchHost } from './support/settings-fixture.mjs';
const { hostState, sourceOf } = await import('../../js/host-settings.js');
const key = 'continuePlan', label = '计划没做完时自动续跑';

async function paletteCase(fn) {
  const host = await openPage('resume');
  const query = El.prototype.querySelector, queries = El.prototype.querySelectorAll;
  const before = new Set(all(document.body).filter((n) => n.classList.contains('toast')));
  const pending = [];
  try {
    El.prototype.querySelectorAll = function (selector) {
      if (selector === '.set-row') return all(this).filter((n) => n !== this && n.classList.contains('set-row'));
      if (selector === 'small') return all(this).filter((n) => n.tagName === 'SMALL');
      return queries.call(this, selector);
    };
    El.prototype.querySelector = function (selector) {
      if (selector === '.lbl') return all(this).find((n) => n.classList.contains('lbl')) || null;
      if (selector === '[role="switch"][data-key]') return all(this).find((n) => n.getAttribute('role') === 'switch' && n.dataset.key) || null;
      return query.call(this, selector);
    };
    const command = settings.settingCommands().find((c) => c.title.includes(label) && c.id.startsWith('setting:row:'));
    assert.ok(command, 'real production palette command');
    const run = () => { const p = command.run(); pending.push(p); return p; };
    const toasts = () => all(document.body).filter((n) => n.classList.contains('toast') && !before.has(n));
    const undo = () => toasts().flatMap(all).find((n) => n.classList.contains('toast-action') && n.textContent === '撤销');
    const snapshot = () => {
      const field = hostState().sources.get(sourceOf(key)).fields[key];
      return { value: app.settings[key], saved: saved()[key], disk: disk.self.plan,
        version: field.version, pending: field.pending,
        puts: writes.map((w) => ({ host: w.hostID, plan: w.body.plan, delivered: w.delivered })),
        toasts: toasts().map((n) => n.textContent) };
    };
    await fn({ host, run, toasts, undo, snapshot });
  } finally {
    El.prototype.querySelector = query;
    El.prototype.querySelectorAll = queries;
    await closePage(host);
    await Promise.allSettled(pending);
  }
}

test('same-host ABA: obsolete success must retire while an equal latest target is pending', async () => {
  await paletteCase(async ({ run, toasts, snapshot }) => {
    const first = run(); await settle();
    run(); await settle();
    run(); await settle();
    assert.equal(writes.length, 1);
    assert.equal(app.settings[key], true);
    await finish(0); await first;
    console.log('OBS stale-success-ABA', JSON.stringify(snapshot()));
    assert.ok(!toasts().some((n) => n.textContent.includes(`已打开「${label}」`)),
      'stale-success-ABA: obsolete completion must not announce success or offer undo over a pending newer intent');
  });
});

test('same-host ABA: an old undo must not replace a later equal pending target', async () => {
  await paletteCase(async ({ host, run, undo, snapshot }) => {
    const first = run(); await settle(); await finish(0); await first;
    const oldUndo = undo(); assert.ok(oldUndo);
    sw(host, key); sw(host, key); await settle();
    assert.equal(app.settings[key], true);
    console.log('OBS undo-ABA-before', JSON.stringify(snapshot()));
    oldUndo.click(); await settle();
    console.log('OBS undo-ABA-after', JSON.stringify(snapshot()));
    assert.equal(app.settings[key], true,
      'stale-undo-ABA: old undo must preserve the latest pending true intent');
  });
});

test('undo GET: a later edit must retire an undo already waiting for its reread', async () => {
  await paletteCase(async ({ host, run, undo, snapshot }) => {
    const first = run(); await settle(); await finish(0); await first;
    const oldUndo = undo(); assert.ok(oldUndo);
    const read = holdNextRead('continue');
    oldUndo.click(); await settle();
    assert.equal(read.used, true, 'undo is waiting inside the real readHost');
    sw(host, key); sw(host, key); await settle();
    console.log('OBS undo-reread-before', JSON.stringify(snapshot()));
    read.release(); await settle();
    console.log('OBS undo-reread-after', JSON.stringify(snapshot()));
    assert.equal(app.settings[key], true,
      'stale-undo-reread: completing an old undo GET must preserve a later pending intent');
  });
});

test('host A to B to A: prior-visit success and undo remain retired', async () => {
  await paletteCase(async ({ host, run, toasts, undo }) => {
    const first = run(); await settle();
    await switchHost(host, 'other'); await switchHost(host, 'self');
    await finish(0); await first;
    assert.equal(toasts().length, 0, 'old A success stays retired after returning to A');
    assert.equal(app.settings[key], true);
    const second = run(); await settle(); await finish(1); await second;
    const oldUndo = undo(); assert.ok(oldUndo);
    await switchHost(host, 'other'); await switchHost(host, 'self');
    oldUndo.click(); await settle();
    assert.equal(writes.length, 2, 'old A undo sends no PUT on a later A visit');
    assert.equal(app.settings[key], false);
    assert.equal(disk.other.plan, true);
  });
});

test('same-host ABA: latest failure still reports and rolls back to its confirmed predecessor', async () => {
  await paletteCase(async ({ host, run, toasts, snapshot }) => {
    run(); await settle(); run(); await settle(); const latest = run(); await settle();
    await finish(0); await finish(1); await finish(2, 500); await latest;
    console.log('OBS latest-failure-ABA', JSON.stringify(snapshot()));
    assert.equal(app.settings[key], false);
    assert.equal(saved()[key], false);
    assert.equal(disk.self.plan, false);
    assert.equal(control(host, key).getAttribute('aria-checked'), 'false');
    assert.ok(toasts().some((n) => n.textContent.includes(`没有保存「${label}」`)));
  });
});

test('normal undo: an unchanged confirmed operation still persists its previous value', async () => {
  await paletteCase(async ({ run, undo, toasts }) => {
    const first = run(); await settle(); await finish(0); await first;
    const action = undo(); assert.ok(action);
    action.click(); await settle();
    assert.deepEqual(writes[1].body, { plan: false });
    await finish(1);
    assert.equal(app.settings[key], false);
    assert.equal(saved()[key], false);
    assert.equal(disk.self.plan, false);
    assert.ok(toasts().some((n) => n.textContent.includes(`已关闭「${label}」`)));
  });
});

test('palette GET: a later same-field intent retires the waiting flip before it writes', async () => {
  await paletteCase(async ({ host, run, toasts }) => {
    const read = holdNextRead('continue');
    const first = run(); await settle();
    assert.equal(read.used, true);
    sw(host, key); sw(host, key); await settle();
    assert.equal(app.settings[key], false);
    read.release(); await first;
    assert.equal(app.settings[key], false, 'the waiting palette flip must not enqueue an obsolete true');
    assert.equal(writes.length, 1);
    await finish(0); await finish(1);
    assert.equal(writes.length, 2, 'only the two later control intents were queued');
    assert.equal(disk.self.plan, false);
    assert.equal(toasts().length, 0);
  });
});

test('undo completion: a later equal pending target retires the earlier undo success', async () => {
  await paletteCase(async ({ host, run, undo, toasts }) => {
    const first = run(); await settle(); await finish(0); await first;
    undo().click(); await settle();
    assert.deepEqual(writes[1].body, { plan: false });
    sw(host, key); sw(host, key); await settle();
    assert.equal(app.settings[key], false);
    await finish(1);
    assert.equal(app.settings[key], false);
    assert.ok(!toasts().some((n) => n.textContent.includes(`已关闭「${label}」`)), 'old undo acknowledgement stays retired');
    await finish(2); await finish(3);
    assert.equal(disk.self.plan, false);
  });
});

test('field ownership: a pending sibling edit does not retire the current plan success', async () => {
  await paletteCase(async ({ host, run, undo }) => {
    const first = run(); await settle();
    number(host, 'continuePlanLimit', 9);
    await finish(0); await first;
    assert.ok(undo(), 'the latest write to this field still offers its normal undo');
    assert.equal(app.settings.continuePlanLimit, 9);
    await finish(1);
    assert.equal(disk.self.plan, true);
    assert.equal(disk.self.planLimit, 9);
  });
});

test('latest undo failure: feedback and rollback retain the acknowledged value', async () => {
  await paletteCase(async ({ host, run, undo, toasts }) => {
    const first = run(); await settle(); await finish(0); await first;
    undo().click(); await settle();
    await finish(1, 500);
    assert.equal(app.settings[key], true);
    assert.equal(saved()[key], true);
    assert.equal(disk.self.plan, true);
    assert.equal(control(host, key).getAttribute('aria-checked'), 'true');
    assert.ok(toasts().some((n) => n.textContent.includes(`没有保存「${label}」`)));
  });
});

test('read failure and retry: unread control keeps its same-value acknowledgement without a PUT', async () => {
  await paletteCase(async ({ host, run, toasts }) => {
    const read = holdNextRead('continue');
    const first = run(); await settle(); read.release(500); await first;
    assert.equal(writes.length, 0);
    assert.ok(toasts().some((n) => n.textContent.includes(`还是没能读到「${label}」`)));
    assert.equal(control(host, key).getAttribute('aria-checked'), 'mixed');
    disk.self.plan = true;
    sw(host, key); await settle();
    assert.equal(writes.length, 0, 'reread found that the cached target was already saved');
    assert.equal(app.settings[key], true);
    assert.ok(toasts().some((n) => n.textContent.includes('在这台主机上已经是开')));
  });
});
