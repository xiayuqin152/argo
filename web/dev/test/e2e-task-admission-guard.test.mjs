// Static guard: an e2e script that runs a real loomd and starts background
// tasks, scheduled runs or races must write its private config.json through
// taskFixtureConfig (e2e-args.mjs).
//
// Task admission holds a new task while the host's sampled CPU is at 75% or
// memory at 50% (the tasks.maxCPU / tasks.maxMem defaults). The fixtures' tasks
// then queue on a busy development machine and the script fails with an empty
// taskId or a timeout that says nothing about admission. Scripts that test
// admission itself set their own tasks.maxCPU / tasks.maxMem; they are not in
// the list below because none of them start tasks through a real loomd.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { taskFixtureConfig } from '../e2e-args.mjs';

const DEV = path.dirname(path.dirname(fileURLToPath(import.meta.url)));

// How a script starts work that goes through admission: `loomd task
// start|race|send|again`, the scheduled-task API, or the race dialog.
const STARTS_TASKS = [
  /['"]task['"],\s*['"](?:start|race|send|again)['"]/,
  /\/api\/scheduled\/tasks/,
  /race-start-dialog/,
];

test('e2e scripts that start tasks on a real loomd use taskFixtureConfig', () => {
  const offenders = [];
  let covered = 0;
  for (const name of fs.readdirSync(DEV).sort()) {
    if (!/^e2e-.*\.mjs$/.test(name) || name === 'e2e-args.mjs') continue;
    const source = fs.readFileSync(path.join(DEV, name), 'utf8');
    if (!/\bloomdBinary\(/.test(source) || !STARTS_TASKS.some((re) => re.test(source))) continue;
    covered++;
    if (!/\btaskFixtureConfig\(/.test(source)) offenders.push(name);
  }
  assert.ok(covered >= 10, `the scan found only ${covered} scripts; the patterns no longer match how scripts start tasks`);
  assert.deepEqual(offenders, [],
    'these scripts start tasks on a real loomd but leave host CPU/memory admission at its defaults: ' + offenders.join(', '));
});

test('taskFixtureConfig sets the dispatch limits to 100% and keeps the rest', () => {
  const config = taskFixtureConfig({ gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Fake' }] });
  assert.deepEqual(config, { gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Fake' }], tasks: { maxCPU: 1, maxMem: 1 } });
  const merged = taskFixtureConfig({ tasks: { limits: { fakeclaude: 3 }, keepFull: ['fakeclaude'] } });
  assert.deepEqual(merged.tasks, { maxCPU: 1, maxMem: 1, limits: { fakeclaude: 3 }, keepFull: ['fakeclaude'] });
});

test('taskFixtureConfig leaves limits a script sets itself (admission tests)', () => {
  assert.deepEqual(taskFixtureConfig({ tasks: { maxCPU: 0.01 } }).tasks, { maxCPU: 0.01, maxMem: 1 });
  assert.deepEqual(taskFixtureConfig({ tasks: { maxCPU: 0.5, maxMem: 0.4 } }).tasks, { maxCPU: 0.5, maxMem: 0.4 });
});
