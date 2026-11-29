import test from 'node:test';
import assert from 'node:assert/strict';
import {
  validateHerdrCoreVersion,
  formatHerdrCoreUptime,
  herdrCoreStatusView,
  herdrCoreUpdateSummary,
} from '../../js/herdr-core-model.js';

test('validateHerdrCoreVersion accepts empty, semver, and leading v; rejects invalid strings', () => {
  assert.deepEqual(validateHerdrCoreVersion(''), { ok: true, version: '' });
  assert.deepEqual(validateHerdrCoreVersion('   '), { ok: true, version: '' });
  assert.deepEqual(validateHerdrCoreVersion('0.1.22'), { ok: true, version: '0.1.22' });
  assert.deepEqual(validateHerdrCoreVersion('v0.2.0-rc.1'), { ok: true, version: '0.2.0-rc.1' });

  for (const bad of ['../etc', '0.1', 'latest', '0.1.22/foo', '0.1..2', 'not-a-semver']) {
    const res = validateHerdrCoreVersion(bad);
    assert.equal(res.ok, false, bad);
    assert.ok(res.error && res.error.length > 0, bad);
  }
});

test('formatHerdrCoreUptime formats seconds, minutes, hours, and days', () => {
  assert.equal(formatHerdrCoreUptime(0), '');
  assert.equal(formatHerdrCoreUptime(-10), '');
  assert.equal(formatHerdrCoreUptime(15000), '15 秒');
  assert.equal(formatHerdrCoreUptime(5 * 60 * 1000), '5 分钟');
  assert.equal(formatHerdrCoreUptime((2 * 60 + 15) * 60 * 1000), '2 小时 15 分');
  assert.equal(formatHerdrCoreUptime(26 * 3600 * 1000), '1 天 2 小时');
});

test('herdrCoreStatusView maps running, stopped, busy, error, and empty payloads safely', () => {
  const empty = herdrCoreStatusView(null);
  assert.equal(empty.state, 'unknown');
  assert.equal(empty.stateLabel, '未启动');
  assert.equal(empty.canUpdate, true);
  assert.doesNotMatch(empty.summaryLine, /\b(null|undefined)\b/);

  const running = herdrCoreStatusView({
    running: true,
    version: '0.1.22',
    pid: 12345,
    uptimeMs: 125000,
    live: 3,
    finished: 1,
    socket: '/run/user/1000/herdr-core/default.sock',
    owned: false,
    holders: [{ pid: 222, instance: 'a', current: true, terminals: 3 }],
    binaryPath: '/home/user/.local/bin/herdr-core',
    binaryVersion: '0.1.23',
    seedVersion: '0.1.22',
  });
  assert.equal(running.state, 'ok');
  assert.equal(running.stateLabel, '运行中');
  assert.match(running.summaryLine, /v0\.1\.22/);
  assert.match(running.summaryLine, /PID 12345/);
  assert.match(running.summaryLine, /3 个活跃终端/);
  assert.match(running.summaryLine, /1 个 holder/);
  assert.ok(running.metaRows.some((r) => r.label === 'Socket' && r.value.includes('default.sock')));
  assert.ok(running.metaRows.some((r) => r.label === '磁盘版本' && r.value.includes('0.1.23')));

  const busy = herdrCoreStatusView({ busy: true, error: 'herdr-core is busy' });
  assert.equal(busy.state, 'warn');
  assert.equal(busy.stateLabel, '繁忙');
  assert.equal(busy.canUpdate, false);

  const failed = herdrCoreStatusView({ running: false, error: 'socket permission denied' });
  assert.equal(failed.state, 'bad');
  assert.equal(failed.stateLabel, '异常');
  assert.equal(failed.error, 'socket permission denied');
});

test('herdrCoreUpdateSummary describes restarted and cold-install updates', () => {
  const hot = herdrCoreUpdateSummary({
    previousVersion: '0.1.21',
    version: '0.1.22',
    restarted: true,
    live: 4,
  });
  assert.match(hot, /v0\.1\.22/);
  assert.match(hot, /v0\.1\.21/);
  assert.match(hot, /热重启/);
  assert.match(hot, /4 个活跃终端/);

  const cold = herdrCoreUpdateSummary({ version: '0.1.22', restarted: false, live: 0 });
  assert.match(cold, /下次启动终端时生效/);
});
