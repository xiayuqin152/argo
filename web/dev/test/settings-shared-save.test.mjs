// The 18 scout scenarios, followed by same-field and host-lifecycle coverage.
// Network, storage and sockets are substituted; settings and API modules are real.
import test from 'node:test';
import assert from 'node:assert/strict';
import { El, all, settings, app, bus, control, number, sw, saved, settle, openPage, closePage, disk, writes, reads, finish, holdNextRead, switchHost, toastCount } from './support/settings-fixture.mjs';

test('continue: older switch response preserves the newer sibling limit', async () => {
  const host = await openPage('resume');
  try {
    sw(host, 'continuePlan'); number(host, 'continuePlanLimit', 5);
    assert.equal(writes.length, 1); assert.deepEqual(writes[0].body, { plan: true });
    await finish(0);
    assert.equal(app.settings.continuePlanLimit, 5, 'old switch acknowledgement cannot change sibling intent');
    assert.deepEqual(writes[1].body, { planLimit: 5 });
    await finish(1);
    assert.equal(saved().continuePlanLimit, 5); assert.equal(disk.self.planLimit, 5);
  } finally { await closePage(host); }
});

test('continue: earlier limit failure cannot change the newer switch or implicitly save its sibling', async () => {
  const host = await openPage('resume', { plan: true });
  try {
    number(host, 'continuePlanLimit', 5); sw(host, 'continuePlan');
    await finish(0, 500);
    assert.equal(app.settings.continuePlan, false);
    assert.deepEqual(writes[1].body, { plan: false });
    await finish(1);
    assert.equal(app.settings.continuePlanLimit, 3, 'only the failed field rolls back');
    assert.equal(disk.self.planLimit, 3); assert.equal(disk.self.plan, false);
  } finally { await closePage(host); }
});

test('continue: reverse backend processing is prevented and both fields persist', async () => {
  const host = await openPage('resume');
  try {
    sw(host, 'continuePlan'); number(host, 'continuePlanLimit', 5);
    assert.equal(writes[1], undefined, 'later PUT cannot reach backend first');
    await finish(0); await finish(1);
    assert.equal(disk.self.plan, true); assert.equal(disk.self.planLimit, 5);
  } finally { await closePage(host); }
});

test('checkpoint: auto response and metadata preserve newer keep intent', async () => {
  const host = await openPage('automation');
  try {
    sw(host, 'checkpointAuto'); number(host, 'checkpointKeep', 50);
    await finish(0);
    assert.equal(app.settings.checkpointKeep, 50); assert.equal(app.checkpointHintAnswered, true);
    assert.equal(control(host, 'checkpointKeep').getAttribute('value'), '50');
    await finish(1);
    assert.equal(saved().checkpointKeep, 50); assert.equal(disk.self.keep, 50);
  } finally { await closePage(host); }
});

test('checkpoint: newest source response cannot overwrite a sibling acknowledged earlier', async () => {
  const host = await openPage('automation');
  try {
    number(host, 'checkpointKeep', 50); sw(host, 'checkpointAuto');
    assert.equal(writes.length, 1);
    await finish(0);
    assert.equal(app.settings.checkpointAuto, true, 'keep reply also carries auto=false');
    await finish(1);
    assert.equal(disk.self.keep, 50); assert.equal(app.settings.checkpointKeep, 50);
    assert.equal(disk.self.auto, true); assert.equal(app.settings.checkpointAuto, true);
  } finally { await closePage(host); }
});

test('checkpoint: older auto failure never flips the newest successful auto choice', async () => {
  const host = await openPage('automation');
  try {
    sw(host, 'checkpointAuto'); number(host, 'checkpointKeep', 50); sw(host, 'checkpointAuto');
    const toasts = toastCount();
    await finish(0, 500);
    assert.equal(app.settings.checkpointAuto, false); assert.equal(toastCount(), toasts);
    await finish(1); await finish(2);
    assert.equal(app.settings.checkpointAuto, false); assert.equal(disk.self.auto, false); assert.equal(disk.self.keep, 50);
  } finally { await closePage(host); }
});

test('checkpoint: partial-body control keeps both independently changed fields', async () => {
  const host = await openPage('automation');
  try {
    sw(host, 'checkpointAuto'); number(host, 'checkpointKeep', 50);
    assert.deepEqual(writes[0].body, { auto: true }); await finish(0);
    assert.deepEqual(writes[1].body, { keep: 50 }); await finish(1);
    assert.equal(disk.self.auto, true); assert.equal(disk.self.keep, 50);
  } finally { await closePage(host); }
});

for (const group of ['continue', 'checkpoint']) test(group + ': same-host reopen keeps the latest queued sibling', async () => {
  const host = await openPage('resume');
  const key = group === 'continue' ? 'continuePlanLimit' : 'checkpointKeep';
  try {
    sw(host, group === 'continue' ? 'continuePlan' : 'checkpointAuto'); number(host, key, 5);
    settings.closeSettings({ focus: false }); settings.openSettings('resume'); await settle();
    assert.equal(control(host, key).getAttribute('value'), '5');
    await finish(0); assert.equal(app.settings[key], 5); await finish(1);
    assert.equal(saved()[key], 5); assert.equal(disk.self[group === 'continue' ? 'planLimit' : 'keep'], 5);
  } finally { await closePage(host); }
});

for (const group of ['continue', 'checkpoint']) test(group + ': exiting A lets B load before A replies', async () => {
  const host = await openPage('resume');
  try {
    sw(host, group === 'continue' ? 'continuePlan' : 'checkpointAuto');
    await switchHost(host, 'other');
    assert.equal(app.settings.continuePlanLimit, 7); assert.equal(app.settings.checkpointKeep, 80);
    const before = saved(); let saves = 0;
    const off = bus.on('settings', () => { saves++; });
    try { await finish(0); assert.equal(saves, 0, 'A completion does not save or render B'); } finally { off(); }
    assert.deepEqual(saved(), before); assert.equal(disk.other.planLimit, 7); assert.equal(disk.other.keep, 80);
  } finally { await closePage(host); }
});

test('browser: the newest displayed choice is also the final persisted choice', async () => {
  const host = await openPage('browser');
  try {
    number(host, 'browserAgentTabLimit', 4); number(host, 'browserAgentTabLimit', 5);
    assert.equal(writes.length, 1); await finish(0);
    assert.equal(disk.self.agentTabLimit, 4); assert.equal(app.settings.browserAgentTabLimit, 5);
    await finish(1); assert.equal(disk.self.agentTabLimit, 5); assert.equal(app.settings.browserAgentTabLimit, 5);
  } finally { await closePage(host); }
});

for (const group of ['continue', 'checkpoint']) test('lifecycle: ' + group + ' clean reopen retains durable values', async () => {
  const host = await openPage('resume');
  const key = group === 'continue' ? 'continuePlanLimit' : 'checkpointKeep';
  try {
    sw(host, group === 'continue' ? 'continuePlan' : 'checkpointAuto'); number(host, key, 5);
    await finish(0); await finish(1);
    settings.closeSettings({ focus: false }); settings.openSettings('resume'); await settle();
    assert.equal(app.settings[key], 5); assert.equal(saved()[key], 5);
  } finally { await closePage(host); }
});

for (const group of ['continue', 'checkpoint']) test('lifecycle: ' + group + ' A failure neither suppresses B reads nor toasts in B', async () => {
  const host = await openPage('resume');
  try {
    sw(host, group === 'continue' ? 'continuePlan' : 'checkpointAuto');
    await switchHost(host, 'other');
    assert.ok(reads.some((r) => r.hostID === 'other' && r.group === group));
    const before = saved(), toasts = toastCount();
    await finish(0, 500);
    assert.deepEqual(saved(), before); assert.equal(toastCount(), toasts);
    assert.equal(app.settings.continuePlanLimit, 7); assert.equal(app.settings.checkpointKeep, 80);
  } finally { await closePage(host); }
});

test('lifecycle: a B switch never carries the unrelated A limit into its PUT', async () => {
  const host = await openPage('resume');
  try {
    sw(host, 'continuePlan'); await switchHost(host, 'other');
    sw(host, 'continuePlan');
    assert.equal(writes.length, 2, 'B may write while A is still pending');
    assert.equal(writes[1].hostID, 'other'); assert.deepEqual(writes[1].body, { plan: false });
    await finish(1); await finish(0);
    assert.equal(disk.other.planLimit, 7); assert.equal(app.settings.continuePlanLimit, 7);
  } finally { await closePage(host); }
});

test('lifecycle: pending A GET is retired and B starts its own fresh reads', async () => {
  const host = await openPage('resume');
  try {
    const hold = holdNextRead('continue');
    settings.closeSettings({ focus: false }); settings.openSettings('resume'); assert.ok(hold.release);
    await switchHost(host, 'other');
    assert.ok(reads.some((r) => r.hostID === 'other' && r.group === 'continue'));
    hold.release(); await settle();
    assert.equal(app.settings.continuePlanLimit, 7); assert.equal(app.settings.checkpointKeep, 80);
  } finally { await closePage(host); }
});

for (const [key, serverKey] of [['continuePlanLimit', 'planLimit'], ['checkpointKeep', 'keep']]) {
  for (const statuses of [[200, 200], [500, 200], [200, 500], [500, 500]]) test(`${key}: same-field queued outcomes ${statuses}`, async () => {
    const host = await openPage('resume');
    try {
      const initial = disk.self[serverKey];
      number(host, key, 4); number(host, key, 5);
      assert.equal(writes.length, 1); await finish(0, statuses[0]);
      assert.equal(app.settings[key], 5); assert.equal(control(host, key).getAttribute('value'), '5');
      await finish(1, statuses[1]);
      const expected = statuses[1] === 200 ? 5 : statuses[0] === 200 ? 4 : initial;
      assert.equal(disk.self[serverKey], expected); assert.equal(saved()[key], expected); assert.equal(app.settings[key], expected);
    } finally { await closePage(host); }
  });
}

test('browser: tools and limit share a queue and preserve whole-file backend updates', async () => {
  const host = await openPage('browser');
  try {
    sw(host, 'browserAgentTools'); number(host, 'browserAgentTabLimit', 5);
    assert.equal(writes.length, 1); assert.deepEqual(writes[0].body, { agentTools: false });
    await finish(0);
    assert.equal(app.settings.browserAgentTabLimit, 5);
    assert.equal(writes[1].snapshot.agentTools, false, 'second backend read sees first saved tools value');
    await finish(1);
    assert.equal(disk.self.agentTools, false); assert.equal(disk.self.agentTabLimit, 5);
    assert.equal(app.settings.browserAgentTools, false); assert.equal(app.settings.browserAgentTabLimit, 5);
  } finally { await closePage(host); }
});

test('continue: errors, plan and limit use partial bodies on the same resource', async () => {
  const host = await openPage('resume');
  try {
    sw(host, 'autoResume'); sw(host, 'continuePlan'); number(host, 'continuePlanLimit', 5);
    assert.equal(writes.length, 1); assert.deepEqual(writes[0].body, { errors: false });
    await finish(0); assert.deepEqual(writes[1].body, { plan: true });
    await finish(1); assert.deepEqual(writes[2].body, { planLimit: 5 });
    await finish(2);
    assert.equal(disk.self.errors, false); assert.equal(disk.self.plan, true); assert.equal(disk.self.planLimit, 5);
  } finally { await closePage(host); }
});

test('host queue: delayed A request remains bound to A while B writes independently', async () => {
  const host = await openPage('browser');
  try {
    number(host, 'browserAgentTabLimit', 4); number(host, 'browserAgentTabLimit', 5);
    await switchHost(host, 'other'); number(host, 'browserAgentTabLimit', 9);
    assert.equal(writes[1].hostID, 'other');
    await finish(0);
    assert.equal(writes[2].hostID, 'self', 'A second PUT captured apiFor(A) before it waited');
    assert.deepEqual(writes[2].body, { agentTabLimit: 5 });
    assert.equal(app.settings.browserAgentTabLimit, 9);
    await switchHost(host, 'self');
    assert.equal(app.settings.browserAgentTabLimit, 5, 'A→B→A restores A pending intent');
    await finish(1); assert.equal(app.settings.browserAgentTabLimit, 5, 'B completion is hidden while A is current');
    await finish(2); assert.equal(saved().browserAgentTabLimit, 5); assert.equal(disk.self.agentTabLimit, 5);
    await switchHost(host, 'other');
    assert.equal(app.settings.browserAgentTabLimit, 9); assert.equal(disk.other.agentTabLimit, 9);
  } finally { await closePage(host); }
});

test('host reads: A→B→A starts fresh A reads and discards its pre-exit snapshot', async () => {
  const host = await openPage('resume');
  try {
    const hold = holdNextRead('continue');
    settings.closeSettings({ focus: false }); settings.openSettings('resume'); assert.ok(hold.release);
    await switchHost(host, 'other'); disk.self.planLimit = 6;
    await switchHost(host, 'self');
    assert.equal(app.settings.continuePlanLimit, 3, 'A cached value stays while its retired GET finishes');
    const before = reads.filter((r) => r.group === 'continue' && r.hostID === 'self').length;
    hold.release(); await settle();
    assert.ok(reads.filter((r) => r.group === 'continue' && r.hostID === 'self').length > before, 'fresh GET follows the retired read');
    assert.equal(app.settings.continuePlanLimit, 6); assert.equal(saved().continuePlanLimit, 6);
  } finally { await closePage(host); }
});

test('host metadata: hidden checkpoint replies cannot overwrite B, and A resumes its own metadata', async () => {
  const host = await openPage('automation', { autoError: { message: 'A only failure' } });
  try {
    sw(host, 'checkpointAuto'); number(host, 'checkpointKeep', 50);
    await switchHost(host, 'other');
    assert.equal(app.settings.checkpointAutoError, ''); assert.equal(app.settings.checkpointKeep, 80);
    await finish(0); await finish(1);
    assert.equal(app.settings.checkpointAutoError, ''); assert.equal(app.settings.checkpointKeep, 80);
    await switchHost(host, 'self');
    assert.equal(app.settings.checkpointAutoError, 'A only failure'); assert.equal(app.settings.checkpointKeep, 50);
  } finally { await closePage(host); }
});

test('host read errors: A unread state is isolated from B and cleared by a successful A read', async () => {
  const host = await openPage('browser');
  try {
    const hold = holdNextRead('browser');
    settings.closeSettings({ focus: false }); settings.openSettings('browser'); hold.release(500); await settle();
    assert.equal(control(host, 'browserAgentTools').getAttribute('aria-checked'), 'mixed');
    await switchHost(host, 'other');
    assert.equal(control(host, 'browserAgentTools').getAttribute('aria-checked'), 'true');
    assert.equal(app.settings.browserAgentTabLimit, 8);
    await switchHost(host, 'self');
    assert.equal(control(host, 'browserAgentTools').getAttribute('aria-checked'), 'true');
  } finally { await closePage(host); }
});

test('read retry: API deduplication cannot reuse a pre-write snapshot for a later reread', async () => {
  const host = await openPage('browser');
  try {
    const failed = holdNextRead('browser');
    settings.closeSettings({ focus: false }); settings.openSettings('browser'); failed.release(500); await settle();
    const old = holdNextRead('browser');
    sw(host, 'browserAgentTools'); assert.ok(old.release, 'unread switch starts a controlled reread');
    number(host, 'browserAgentTabLimit', 4); await finish(0);
    sw(host, 'browserAgentTools');
    old.release(); await settle();
    for (const [i, w] of writes.entries()) if (!w.delivered) await finish(i);
    assert.equal(disk.self.agentTabLimit, 4); assert.equal(app.settings.browserAgentTabLimit, 4);
    assert.equal(saved().browserAgentTabLimit, 4);
  } finally { await closePage(host); }
});

test('host palette: returning within the throttle window still reads the current host afresh', async () => {
  const host = await openPage('resume');
  try {
    await switchHost(host, 'other', false);
    settings.settingCommands(); await settle(); assert.equal(app.settings.continuePlanLimit, 7);
    disk.self.planLimit = 6;
    await switchHost(host, 'self', false);
    settings.settingCommands(); await settle(); assert.equal(app.settings.continuePlanLimit, 6);
    assert.equal(saved().continuePlanLimit, 6);
  } finally { await closePage(host); }
});

test('host palette: an A undo action cannot save a B setting after navigation', async () => {
  const host = await openPage('resume');
  const query = El.prototype.querySelector, queries = El.prototype.querySelectorAll;
  try {
    // Only the selectors needed to index actual setting rows for the palette.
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
    const command = settings.settingCommands().find((c) => c.title.includes('计划没做完时自动续跑') && c.id.startsWith('setting:row:'));
    assert.ok(command, 'real settingCommands indexes the real plan switch');
    const running = command.run(); await settle();
    assert.deepEqual(writes[0].body, { plan: true });
    await finish(0); await running;
    const undo = all(document.body).find((n) => n.classList.contains('toast-action') && n.textContent === '撤销');
    assert.ok(undo, 'real palette action provides undo');
    await switchHost(host, 'other');
    undo.click(); await settle();
    assert.equal(writes.length, 1, 'old A action sends no B PUT');
    assert.equal(disk.other.plan, true); assert.equal(disk.other.planLimit, 7);
  } finally {
    El.prototype.querySelector = query; El.prototype.querySelectorAll = queries;
    await closePage(host);
  }
});
