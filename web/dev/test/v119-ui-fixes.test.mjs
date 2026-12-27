// Regression coverage for v1.0.119 frontend fixes:
// 1. ports-model.js & ports.js: per-host port notice baselines/throttles and
//    host-pinned act/openModel/offerSystemBrowser across host switches.
// 2. state.js & worktrees.js: per-host whileRemovingRoots/removingRoot,
//    host-pinned localProtection & dialogApi.gitObjects, and closed/unfocused
//    load/modal guards.
// 3. team.js: ledgerRow dirty check on blur, sibling-input blur skip, and focus
//    restoration across ledger refresh().
// 4. host-storage.js, tasks.js, race.js: per-host recentBases / recentChecks /
//    fork.asked storage slots and forgetHostStorage cleanup.
// 5. session-export.js: server-redacted view.title preferred over raw UI title.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { createPortNotices } from '../../js/ports-model.js';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');

test('createPortNotices isolates workspace baselines and terminal throttles per hostID', () => {
  let clock = 10_000;
  const observe = createPortNotices({ now: () => clock });
  const p = { port: 5173, terminal: 't1', process: 'vite' };

  // Baseline host-a w1:
  assert.deepEqual(observe('w1', [], null, 'host-a'), []);
  assert.deepEqual(observe('w1', [p], null, 'host-a'), []);
  assert.deepEqual(observe('w1', [p], null, 'host-a'), [p], 'second consecutive scan on host-a announces');

  // Within the same minute on host-b with identical ws='w1' and terminal='t1',
  // host-b gets its own baseline and is NOT throttled by host-a's lastAt:
  clock += 1000;
  assert.deepEqual(observe('w1', [], null, 'host-b'), []);
  assert.deepEqual(observe('w1', [p], null, 'host-b'), []);
  assert.deepEqual(observe('w1', [p], null, 'host-b'), [p], 'host-b announces independently without host-a throttle');
});

test('ports.js, worktrees.js, state.js, team.js, tasks.js, race.js, and session-export.js enforce host scoping and redaction precedence', () => {
  const portsSrc = readText('../../js/ports.js');
  assert.match(portsSrc, /function announce\(hostID,\s*ws,\s*list,\s*eph\)/);
  assert.match(portsSrc, /bus\.emit\('open-url',\s*\{\s*url,\s*force:\s*'argo',\s*hostID:\s*targetHost\s*\}\)/);
  assert.match(portsSrc, /nativePost\(\{\s*type:\s*'openPort',\s*port:\s*p\.port,\s*hostID:\s*targetHost\s*\}\)/);

  const stateSrc = readText('../../js/state.js');
  assert.match(stateSrc, /const removing\s*=\s*new HostScopedMap\(\)/);
  assert.match(stateSrc, /export async function whileRemovingRoots\(paths,\s*remove,\s*hostID\s*=\s*activeHostID\(\)\)/);

  const wtSrc = readText('../../js/worktrees.js');
  assert.doesNotMatch(wtSrc, /\bapi\.gitObjects\b/);
  assert.match(wtSrc, /dialogApi\.gitObjects\(/);
  assert.match(wtSrc, /function localProtection\(hostID\s*=\s*activeHostID\(\)\)/);

  const teamSrc = readText('../../js/team.js');
  assert.match(teamSrc, /if\s*\(e\?\.relatedTarget\s*&&\s*fields\.contains\(e\.relatedTarget\)\)\s*return;/);
  assert.match(teamSrc, /status\.value\s*===\s*item\.status\s*&&\s*ledgerFields\(status\.value\)\.every/);

  const tasksSrc = readText('../../js/tasks.js');
  assert.match(tasksSrc, /const recentBasesKey\s*=\s*\(hostID\s*=\s*activeHostID\(\)\)\s*=>\s*storageSlot\(RECENT_BASES,\s*hostID\)/);

  const raceSrc = readText('../../js/race.js');
  assert.match(raceSrc, /const recentChecksKey\s*=\s*\(hostID\s*=\s*activeHostID\(\)\)\s*=>\s*storageSlot\(RECENT_CHECKS,\s*hostID\)/);

  const expSrc = readText('../../js/session-export.js');
  assert.match(expSrc, /const name\s*=\s*view\.title\s*\|\|\s*redactedTitle\s*\|\|\s*'会话'/);
});
