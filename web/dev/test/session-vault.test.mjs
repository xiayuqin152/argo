import test from 'node:test';
import assert from 'node:assert/strict';
import { VAULT_PAGE, vaultQuery, vaultCleanupQuery, cleanupBatches, vaultKey, vaultPageRows, vaultResumeTarget, vaultDetailFields, staleVaultFilters } from '../../js/session-vault-model.js';
import { fileURL } from '../../js/images-model.js';
import { setPageHost, SELF_HOST } from '../../js/host-client.js';
import { setUserZone, userZone } from '../../js/time-text.js';

const hostID = '00000000-0000-0000-0000-000000000011';

test('vault query combines native engine, project, workspace, empties and bounded paging', () => {
  assert.deepEqual(vaultQuery({ engine: 'codex', project: 'project-b', ws: 'worktree-b', hideEmpty: true, q: ' 修复缓存 ', body: true }, 100), {
    engine: 'codex', project: 'project-b', ws: 'worktree-b', who: undefined, hideEmpty: '1', q: '修复缓存', body: '1', limit: VAULT_PAGE, offset: 100,
  });
  const other = vaultQuery({ project: 'other', hideEmpty: false });
  assert.equal(other.project, 'other'); assert.equal(other.hideEmpty, '0');
  assert.equal(other.ws, undefined); assert.equal(other.limit, 100);
  assert.equal(vaultQuery({ ws: 'worktree-b', task: 'feat' }).task, 'feat');
});

test('cleanup query drops paging and batches only exact selected identities', () => {
  const filters = { engine: 'claude', project: 'p', older: '30', hideEmpty: false, body: true, q: ' needle ' };
  assert.deepEqual(vaultCleanupQuery(filters), { engine: 'claude', project: 'p', hideEmpty: '0', q: 'needle', body: '1', older: 30, ws: undefined, who: undefined });
  const entries = Array.from({ length: 120 }, (_, i) => ({ engine: 'claude', id: `s${i}`, path: '/private/log' }));
  const selected = new Set(entries.map(vaultKey));
  const batches = cleanupBatches(entries, selected);
  assert.deepEqual(batches.map((batch) => batch.length), [25, 25, 25, 25, 20]);
  assert.equal(batches.flat().length, 120);
  assert.equal('path' in batches[0][0], false);
  selected.delete(vaultKey(entries[0])); selected.delete(vaultKey(entries[119]));
  const subset = cleanupBatches(entries, selected).flat();
  assert.equal(subset.length, 118);
  assert.equal(subset.some((entry) => entry.id === 's0' || entry.id === 's119'), false);
});


test('a new page replaces the old page and native identities include the engine', () => {
  const a = { engine: 'claude', id: 'shared' }, b = { engine: 'codex', id: 'shared' };
  assert.deepEqual(vaultPageRows([b, b]), [b]);
  assert.deepEqual(vaultPageRows([a, a, b]), [a, b]);
  assert.deepEqual(vaultPageRows(undefined), []);
});

test('new tab uses the current workspace; original worktree uses the recorded owner', () => {
  const s = { ws: 'source-wt', context: 'root:/source' };
  assert.deepEqual(vaultResumeTarget(s, 'current-wt', true), { ws: 'current-wt', context: '', newTab: true });
  assert.deepEqual(vaultResumeTarget(s, 'current-wt', false), { ws: 'source-wt', context: 'root:/source', newTab: false });
  assert.equal(vaultResumeTarget({ ws: '' }, 'current-wt', false), null);
  assert.equal(vaultResumeTarget({ ws: '' }, 'current-wt', true).ws, 'current-wt');
});

// The select paints 「全部项目」 when its value left the options, but the closure
// kept filtering by the old id: empty rows, and choosing 「全部」 again cannot
// fire a change. load() clears these values and reads once more.
test('a project/workspace filter that left the option lists is detected', () => {
  const projects = [{ id: 'p1', name: 'P' }], workspaces = [{ id: 'w1', name: 'W' }];
  assert.deepEqual(staleVaultFilters({ project: 'p1', ws: 'w1' }, projects, workspaces), []);
  assert.deepEqual(staleVaultFilters({ project: 'gone', ws: 'w1' }, projects, workspaces), ['project']);
  assert.deepEqual(staleVaultFilters({ project: 'p1', ws: 'gone' }, projects, workspaces), ['ws']);
  assert.deepEqual(staleVaultFilters({ project: 'p1', ws: 'gone' }, projects, []), ['ws']);
  assert.deepEqual(staleVaultFilters({ project: '', ws: '' }, [], []), []);
  assert.deepEqual(staleVaultFilters({ project: 'other' }, undefined, undefined), ['project']);
});

test('detail receipt shows both prompts, times, project, cwd and exact local log identity', () => {
  const d = { engine: 'claude', id: 'abc', firstPrompt: 'first', recentPrompt: 'recent', projectName: 'Argo', wsName: 'feature', cwd: '/repo/wt', logPath: '/home/.claude/projects/p/abc.jsonl', created: '2026-11-10T01:00:00Z', updated: '2026-11-10T02:00:00Z' };
  const fields = new Map(vaultDetailFields(d));
  assert.equal(fields.get('首条提示'), 'first'); assert.equal(fields.get('最近提示'), 'recent');
  assert.equal(fields.get('项目 / 工作区'), 'Argo / feature'); assert.equal(fields.get('日志路径'), d.logPath);
  assert.equal(fields.get('工作目录'), '/repo/wt'); assert.equal(fields.get('Session ID'), 'abc');
  assert.ok(fields.get('创建时间'));
  assert.equal(new Map(vaultDetailFields({ id: 'empty' })).get('首条提示'), '暂无提示');
});

test('log file tabs use the session identity endpoint and preserve host routing', () => {
  setPageHost(hostID);
  try {
    const u = new URL(fileURL({ ws: 'current', path: '/untrusted/override', hostID, session: 'sid-1', engine: 'codex' }, 'download'), 'http://localhost');
    assert.equal(u.pathname, '/api/sessions/sid-1/log');
    assert.equal(u.searchParams.get('engine'), 'codex');
    assert.equal(u.searchParams.has('path'), false);
    assert.equal(u.searchParams.has('ws'), false);
    const ordinary = new URL(fileURL({ ws: 'current', path: '/repo/source.go', hostID }, 'download'), 'http://localhost');
    assert.equal(ordinary.pathname, '/api/download'); assert.equal(ordinary.searchParams.get('path'), '/repo/source.go');
  } finally { setPageHost(SELF_HOST); }
});

// The receipt uses the same configured user zone as every other page time.
test('vault detail times use the shared user zone and handle absent or invalid stamps', () => {
  const before = userZone();
  const detail = { id: 'zone', created: '2026-11-10T01:00:00Z', updated: '2026-11-10T02:00:00Z' };
  try {
    setUserZone('Asia/Shanghai');
    let fields = new Map(vaultDetailFields(detail));
    assert.equal(fields.get('创建时间'), '2026-11-10 09:00:00');
    assert.equal(fields.get('最近更新'), '2026-11-10 10:00:00');
    setUserZone('America/New_York');
    fields = new Map(vaultDetailFields(detail));
    assert.equal(fields.get('创建时间'), '2026-11-09 20:00:00');
    assert.equal(fields.get('最近更新'), '2026-11-09 21:00:00');
    for (const stamp of ['', undefined, null, 'invalid']) {
      fields = new Map(vaultDetailFields({ id: 'unknown', created: stamp, updated: stamp }));
      assert.equal(fields.get('创建时间'), '未知');
      assert.equal(fields.get('最近更新'), '未知');
    }
  } finally { setUserZone(before); }
});
