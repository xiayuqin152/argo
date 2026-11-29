import test from 'node:test';
import assert from 'node:assert/strict';
import { El, all, settings, app, control, saved, settle, openPage, closePage, disk, writes, finish }
  from './support/settings-fixture.mjs';

// Real palette command -> real host write queue -> controlled PUT responses.
test('host palette: an earlier success cannot announce the old value over a newer pending flip', async () => {
  const host = await openPage('resume');
  const query = El.prototype.querySelector, queries = El.prototype.querySelectorAll;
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
    const command = settings.settingCommands().find((c) => c.title.includes('计划没做完时自动续跑') && c.id.startsWith('setting:row:'));
    assert.ok(command, 'real settingCommands indexes the real plan switch');

    const first = command.run();
    await settle();
    assert.deepEqual(writes[0].body, { plan: true });
    const second = command.run();
    await settle();
    assert.equal(app.settings.continuePlan, false, 'newest intent is closed while the first PUT is pending');
    assert.equal(writes.length, 1, 'second PUT waits behind the first');

    await finish(0);
    await first;
    assert.equal(app.settings.continuePlan, false, 'first acknowledgement preserves the newer pending intent');
    const premature = all(document.body).filter((n) => n.classList.contains('toast')).map((n) => n.textContent);
    assert.ok(!premature.some((text) => text.includes('已打开「计划没做完时自动续跑」')),
      'the earlier target must not be announced as saved over the newer pending choice: ' + premature.join(' | '));

    await finish(1, 500);
    await second;
    assert.equal(app.settings.continuePlan, true, 'latest failure rolls back to the acknowledged predecessor');
    assert.equal(saved().continuePlan, true);
    assert.equal(disk.self.plan, true);
    const feedback = all(document.body).filter((n) => n.classList.contains('toast')).map((n) => n.textContent);
    assert.ok(!feedback.some((text) => text.includes('已打开「计划没做完时自动续跑」')), 'stale success stays retired');
    assert.ok(feedback.some((text) => text.includes('没有保存「计划没做完时自动续跑」')), 'latest failure still reaches the user');
    assert.equal(control(host, 'continuePlan').getAttribute('aria-checked'), 'true');
  } finally {
    El.prototype.querySelector = query; El.prototype.querySelectorAll = queries;
    await closePage(host);
  }
});
