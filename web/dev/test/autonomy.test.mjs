// FT43-03: one permission-level table for every entry, matching loomd's list,
// and the per-entry 「上次选的」 record.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import * as A from '../../js/autonomy.js';

const ROOT = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', '..');

test('the page table is Argo\'s level list', () => {
  const go = fs.readFileSync(path.join(ROOT, 'internal/agent/model/autonomy.go'), 'utf8');
  const consts = Object.fromEntries([...go.matchAll(/(Autonomy\w+)\s*=\s*"([^"]+)"/g)].map((m) => [m[1], m[2]]));
  const levels = go.match(/AutonomyLevels = \[\]string\{([^}]*)\}/)[1].split(',').map((s) => consts[s.trim()]);
  assert.deepEqual(A.AUTONOMY.map((a) => a.id).sort(), [...levels].sort());
  assert.deepEqual(A.AUTONOMY.map((a) => a.label), ['完全自主', '改文件 + 跑命令', '只改文件', '只读']);
  assert.match(A.AUTONOMY.find((a) => a.id === 'workspace-shell').hint, /不提供子 Agent 工具.*关闭 multi_agent/);
});

test('labels: an empty level is the record\'s own default', () => {
  assert.equal(A.autonomyLabel(''), '完全自主');
  assert.equal(A.autonomyLabel(undefined, 'readonly'), '只读');
  assert.equal(A.autonomyLabel('workspace'), '只改文件');
  assert.equal(A.autonomyLabel('future-level'), 'future-level');
});

test('no other page module names the levels', () => {
  const dir = path.join(ROOT, 'web/js');
  // A second table (label/id entries) or an old name in any page text.
  const own = /label: '(完全自主|改文件 \+ 跑命令|只改文件|只读)'|完全权限|工作区写|id: '(readonly|workspace|workspace-shell|full)'/;
  const hits = fs.readdirSync(dir).filter((f) => f.endsWith('.js') && f !== 'autonomy.js')
    .filter((f) => own.test(fs.readFileSync(path.join(dir, f), 'utf8')));
  assert.deepEqual(hits, []);
});

test('the remembered pick only preselects valid levels', () => {
  const cases = [
    // [record, entry, fallback, expected]
    [null, 'race', 'full', { id: 'full', remembered: false }],
    [['readonly'], 'race', 'full', { id: 'full', remembered: false }],
    [{ race: 'root' }, 'race', 'full', { id: 'full', remembered: false }],
    [{ race: 'readonly' }, 'scheduled', 'readonly', { id: 'readonly', remembered: false }],
    [{ scheduled: 'workspace-shell' }, 'scheduled', 'readonly', { id: 'workspace-shell', remembered: true }],
  ];
  for (const [rec, entry, fallback, want] of cases) assert.deepEqual(A.initialAutonomy(rec, entry, fallback), want, JSON.stringify(rec));
  assert.deepEqual(A.rememberAutonomy({ race: 'full' }, 'scheduled', 'workspace'), { race: 'full', scheduled: 'workspace' });
  assert.deepEqual(A.rememberAutonomy('broken', 'race', 'readonly'), { race: 'readonly' });
  assert.deepEqual(A.rememberAutonomy({ race: 'full' }, 'race', 'bogus'), { race: 'full' }, 'an invalid level is never stored');
});
