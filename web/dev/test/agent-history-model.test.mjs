// node --test web/dev/test/ — the right-sidebar Agent session history panel's
// pure core: scope → the Vault's own query, bounded paging, sorting,
// project grouping, host choices and the row's three lines.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  HISTORY_PAGE, historyScopeAvailability, historyScope, historyScopeFilters, historyQuery,
  mergeHistoryRows, sortHistoryRows, groupHistoryRows, historyCountText, historyTitle, historyPreview,
  historyRowMeta, historyHosts, historyEmpty,
} from '../../js/agent-history-model.js';
import { VAULT_PAGE } from '../../js/session-vault-model.js';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
const read = (rel) => fs.readFileSync(path.join(REPO, rel), 'utf8');

const rows = [
  { engine: 'claude', id: 'a', project: 'p1', projectName: 'Argo', title: 'A', updated: '2026-11-10T12:00:00Z', created: '2026-11-01T12:00:00Z' },
  { engine: 'codex', id: 'b', project: 'p2', projectName: 'Other', title: 'B', updated: '2026-11-11T12:00:00Z', created: '2026-11-09T12:00:00Z' },
  { engine: 'claude', id: 'c', project: 'p1', projectName: 'Argo', title: 'C', updated: '2026-11-09T12:00:00Z', created: '2026-11-11T12:00:00Z' },
];

test('the panel reuses the Vault page size and query, adding no request fields', () => {
  assert.equal(HISTORY_PAGE, VAULT_PAGE);
  assert.deepEqual(historyQuery({ q: ' 缓存 ', hideEmpty: true, body: false }, 100), {
    engine: undefined, project: undefined, ws: undefined, who: undefined, hideEmpty: '1', q: '缓存', body: '0', limit: VAULT_PAGE, offset: 100,
  });
});

test('工作区/项目 scope maps onto the existing ws/project filters and falls back to 全部 off its own host', () => {
  const own = historyScopeAvailability({ hostMatches: true, wsId: 'ws1', projectId: 'p1' });
  assert.deepEqual(own, { workspace: true, project: true });
  assert.equal(historyScope('workspace', own), 'workspace');
  assert.equal(historyScope('project', own), 'project');
  assert.deepEqual(historyScopeFilters('workspace', { wsId: 'ws1', projectId: 'p1' }), { ws: 'ws1', project: '' });
  assert.deepEqual(historyScopeFilters('project', { wsId: 'ws1', projectId: 'p1' }), { project: 'p1', ws: '' });
  assert.deepEqual(historyScopeFilters('all', { wsId: 'ws1', projectId: 'p1' }), { ws: '', project: '' });
  // Another host has this window's workspace nowhere: a ws filter would hide
  // every row, so the panel says 全部.
  const away = historyScopeAvailability({ hostMatches: false, wsId: 'ws1', projectId: 'p1' });
  assert.deepEqual(away, { workspace: false, project: false });
  assert.equal(historyScope('workspace', away), 'all');
  assert.equal(historyScope('project', historyScopeAvailability({ hostMatches: true, wsId: '', projectId: 'p1' })), 'all');
});

test('显示更多 appends across pages and a session that moved keeps its first place', () => {
  assert.deepEqual(mergeHistoryRows([], rows.slice(0, 2)), rows.slice(0, 2));
  assert.deepEqual(mergeHistoryRows(rows.slice(0, 2), [rows[1], rows[2]]), rows);
  const moved = { ...rows[0], updated: '2026-11-12T00:00:00Z' };
  assert.deepEqual(mergeHistoryRows(rows.slice(0, 2), [moved]), rows.slice(0, 2));
});

test('最后更新 and 创建时间 sort the loaded rows, newest first, stably', () => {
  assert.deepEqual(sortHistoryRows(rows, 'updated').map((s) => s.id), ['b', 'a', 'c']);
  assert.deepEqual(sortHistoryRows(rows, 'created').map((s) => s.id), ['c', 'b', 'a']);
  const same = { engine: 'claude', id: 'a2', title: 'A', updated: rows[0].updated, created: rows[0].created };
  const order = sortHistoryRows([rows[0], same], 'updated');
  assert.deepEqual(order.map((s) => s.id), ['a', 'a2'], 'equal times fall back to title then identity, never to arbitrary order');
  assert.deepEqual(rows.map((s) => s.id), ['a', 'b', 'c'], 'the input array is not mutated');
});

test('project grouping keeps first appearance and carries the project name and count', () => {
  const groups = groupHistoryRows(sortHistoryRows(rows, 'updated'));
  assert.deepEqual(groups.map((g) => [g.key, g.label, g.rows.map((s) => s.id)]), [
    ['p2', 'Other', ['b']], ['p1', 'Argo', ['a', 'c']],
  ]);
  assert.deepEqual(groupHistoryRows([]), []);
});

test('the count line reads shown vs total and says when the scan is still walking', () => {
  assert.equal(historyCountText({ shown: 12, total: 262 }), '已显示 12 条（共 262 条）');
  assert.equal(historyCountText({ shown: 0, total: 0, loading: true }), '读取会话…');
  assert.equal(historyCountText({ shown: 3, total: 3, scanning: true, scanned: 40, scanTotal: 90 }), '已显示 3 条（共 3 条） · 扫描中 40/90');
});

test('the row shows the first Agent reply, then falls back to a prompt or directory, with CLI · messages · time · workspace', () => {
  const full = { title: 'Fix cache …', firstPrompt: 'Fix cache', recentPrompt: 'Now add a test', firstReply: 'I fixed the cache', cwd: '/repo/wt', profile: 'fake-cc', engine: 'claude', messages: 6, wsName: 'Argo / feat' };
  assert.equal(historyTitle(full), 'Fix cache …', 'the row uses the same resolved title as its Agent and Vault');
  assert.equal(historyTitle({ title: 'argo', firstPrompt: 'old prompt', nativeTitle: 'new native title' }), 'argo');
  assert.equal(historyTitle({ firstPrompt: 'first prompt' }), 'first prompt');
  assert.equal(historyTitle({ title: 'Auto title' }), 'Auto title', 'a session with no prompt falls back to the Vault title');
  assert.equal(historyTitle({}), '空会话');
  assert.equal(historyPreview(full), '智能体：I fixed the cache');
  assert.equal(historyPreview({ ...full, firstReply: '' }), '最近：Now add a test');
  assert.equal(historyPreview({ title: 'Fix cache', firstPrompt: 'Fix cache', cwd: '/a/b/c' }), '目录：…/b/c');
  assert.equal(historyPreview({ title: 'T', firstPrompt: 'T' }), '');
  assert.deepEqual(historyRowMeta(full), { cli: 'fake-cc', name: 'fake-cc', messages: 6, workspace: 'Argo / feat' });
  assert.deepEqual(historyRowMeta({ engine: 'codex', messages: 0 }), { cli: '', name: 'Codex', messages: 0, workspace: '其他' });
});

test('host choices put this window first, keep it even offline, and list only online others', () => {
  const list = [
    { id: 'self', name: '本服务器', kind: 'local', state: 'online' },
    { id: 'mac1', name: 'Mac', kind: 'remote', state: 'online' },
    { id: 'old', name: '旧机器', kind: 'remote', state: 'offline' },
  ];
  assert.deepEqual(historyHosts(list, 'self'), [
    { id: 'self', label: '本服务器' }, { id: 'mac1', label: '远程 · Mac' },
  ]);
  assert.deepEqual(historyHosts(list, 'mac1'), [
    { id: 'mac1', label: '远程 · Mac' }, { id: 'self', label: '本服务器' },
  ]);
  assert.deepEqual(historyHosts(list, 'gone'), [
    { id: 'gone', label: 'gone' }, { id: 'self', label: '本服务器' }, { id: 'mac1', label: '远程 · Mac' },
  ], 'a page host outside the directory is still selectable, and the other online hosts remain');
});

test('empty states distinguish first use, a miss, another host and a failed read', () => {
  assert.equal(historyEmpty({}).title, '还没有历史会话');
  assert.match(historyEmpty({}).hint, /空会话默认隐藏/);
  assert.doesNotMatch(historyEmpty({ hiddenEmpty: false }).hint, /默认隐藏/);
  assert.equal(historyEmpty({ q: 'NEEDLE' }).title, '没有找到「NEEDLE」');
  assert.match(historyEmpty({ q: 'NEEDLE', body: true }).hint, /更短/);
  assert.equal(historyEmpty({ error: '读取失败：离线' }).kind, 'error');
  assert.equal(historyEmpty({ loading: true }).kind, 'loading');
});

// The panel is wired where the user meets it: the sidebar, the tab switch and
// the full-page 「管理」 view. Source assertions keep the new entry points from
// drifting away from the modules that own them.
test('sidebar and palette open the panel; the full page stays one click away', () => {
  assert.match(read('web/js/sidebar.js'), /bus\.emit\('run', 'sessionLibrary'\)/);
  assert.match(read('web/js/sessions.js'), /export function openSessions\(options = \{\}\) \{\s*return openAgentHistory\(options\);/);
  assert.match(read('web/js/sessions.js'), /export function openSessionsPage\(options = \{\}\) \{\s*return openSessionVault\(options\);/);
  assert.match(read('web/js/main.js'), /agentHistory\.initAgentHistoryPanel\(historyPane\)/);
  assert.match(read('web/js/main.js'), /'files', 'right-tab-files'/);
  assert.match(read('web/js/main.js'), /'history', 'right-tab-history'/);
  assert.match(read('web/js/agent-history.js'), /在整页中管理/);
  assert.match(read('web/js/agent-history.js'), /run', 'sessionLibraryManage'/);
  const panel = read('web/js/agent-history.js');
  for (const call of ['sessionVault', 'sessionDetails', 'deleteSession', 'restoreSession', 'sessionLocation']) {
    assert.match(panel, new RegExp(`apiFor\\(host\\)\\.${call}\\(`), `${call} goes to the selected host's client`);
  }
  assert.match(panel, /hostDirectory\(\)\.list\(\)/, 'the host picker lists the connected hosts');
});
