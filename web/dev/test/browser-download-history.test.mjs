// Restarted Agent download records: the subscribe snapshot carries them and
// the download bar renders them exactly like live ones.
import test from 'node:test';
import assert from 'node:assert/strict';
import { downloadSnapshot, downloadRows } from '../../js/browser-model.js';

test('a completed record that outlived a restart shows in the download bar', () => {
  const rows = downloadSnapshot([
    { id: 'seq:7', tab: 't1', run: 'r1', name: '报表.csv', state: 'completed', size: 18, path: '/state/loom/browser/downloads/w1/t1/报表.csv', at: '2026-11-11T09:00:00Z', agent: true },
  ]);
  assert.equal(rows.length, 1);
  assert.equal(rows[0].id, 'seq:7');
  const shown = downloadRows(rows.map((r) => ({ ...r, ws: 'w1' })), 'w1');
  assert.equal(shown.length, 1);
  assert.equal(shown[0].text, 'Agent 下载 报表.csv：已存到远程');
  assert.deepEqual(shown[0].actions.map((a) => a.action), ['clear']);
});

test('a download that was interrupted by the restart shows its reason', () => {
  const rows = downloadSnapshot([{ id: 'seq:8', name: 'late.csv', state: 'failed', error: 'Argo 重启时下载未完成', agent: true }]);
  assert.equal(rows.length, 1);
  const shown = downloadRows(rows.map((r) => ({ ...r, ws: 'w1' })), 'w1');
  assert.equal(shown[0].text, 'Agent 下载 late.csv：失败（Argo 重启时下载未完成）');
});

test('live rows keep the shell id so later download events update the same row', () => {
  const rows = downloadSnapshot([{ id: 'd9', name: 'live.csv', state: 'inProgress', receivedBytes: 3, totalBytes: 9, agent: true }]);
  assert.equal(rows[0].id, 'd9');
  assert.equal(rows[0].receivedBytes, 3);
});

test('malformed snapshot rows are skipped instead of rendering half records', () => {
  const rows = downloadSnapshot([
    null,
    { id: '', name: 'x', state: 'failed' },
    { id: 'seq:1', name: '', state: 'failed' },
    { id: 'seq:2', name: 'x', state: 'weird' },
    { id: 'seq:3', name: 'ok.csv', state: 'failed', error: '原因', extra: { secret: true } },
  ]);
  assert.deepEqual(rows, [{ id: 'seq:3', name: 'ok.csv', state: 'failed', agent: false, error: '原因' }]);
  assert.deepEqual(downloadSnapshot(null), []);
});
