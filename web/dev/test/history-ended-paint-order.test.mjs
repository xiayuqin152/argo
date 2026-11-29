import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync, existsSync } from 'node:fs';
import vm from 'node:vm';
import * as history from '../../js/agent-history-model.js';
import { vaultKey, vaultResumeTarget } from '../../js/session-vault-model.js';
import { snippetParts, matchRoleLabel } from '../../js/sessions-model.js';

const overlay = new URL('../../js/', import.meta.url);
const base = process.env.ARGO_HISTORY_BASE_JS ? new URL(process.env.ARGO_HISTORY_BASE_JS) : overlay;
const read = name => readFileSync(name === 'agent-history.js' && process.env.ARGO_HISTORY_PANEL_SOURCE
  ? new URL(process.env.ARGO_HISTORY_PANEL_SOURCE)
  : existsSync(new URL(name, overlay)) ? new URL(name, overlay) : new URL(name, base), 'utf8');
const settle = async () => { for (let i = 0; i < 12; i++) await Promise.resolve(); };
const page = (rows, extra = {}) => ({ sessions: rows, total: rows.length, nextOffset: 0, scan: { generation: 1, scanning: false }, ...extra });
const plain = value => JSON.parse(JSON.stringify(value));

// Reuse only R2's controlled DOM/API fixture, without importing or rerunning
// its five accepted tests. init -> menu/filter -> fetch -> paintRows is real.
const original = readFileSync(new URL('./history-ended-filter.test.mjs', import.meta.url), 'utf8');
const start = original.indexOf('function fixture() {');
const end = original.indexOf("\ntest('switching end filter", start);
assert.ok(start >= 0 && end > start);
const fixture = vm.runInNewContext('(' + original.slice(start, end).trim() + ')', {
  vm, read, history, vaultKey, vaultResumeTarget, snippetParts, matchRoleLabel, settle, page, AbortController,
});

const row = (id, project, ended, extra = {}) => ({
  engine: 'claude', id, project, projectName: project === 'p1' ? 'Alpha' : 'Beta',
  ws: project === 'p1' ? 'w1' : 'w2', wsName: `${project === 'p1' ? 'Alpha' : 'Beta'} / shared`,
  context: `root:/source/${project}`, source: `native:${extra.engine || 'claude'}:${id}`,
  title: id, profile: 'fixture', messages: 2, updated: ended, ended, endReason: 'exit', exitCode: 0, ...extra,
});
const interleaved = [
  row('newest-p2', 'p2', '2026-11-14T12:00:00Z', { created: '2026-11-14T10:00:00Z' }),
  row('middle-p1', 'p1', '2026-11-14T11:00:00Z', { created: '2026-11-14T12:00:00Z' }),
  row('oldest-p2', 'p2', '2026-11-14T10:00:00Z', { created: '2026-11-14T11:00:00Z' }),
];
const defaultRows = interleaved.map(({ ended, endReason, exitCode, ...s }) => s);
const domRows = f => Array.from(f.all(f.root, n => n.selector === 'div.ahp-row'));
const ids = f => domRows(f).map(n => n.dataset.session);
const domKey = s => `${s.engine}\0${s.id}`;
const keys = f => domRows(f).map(n => domKey({ engine: n.dataset.engine, id: n.dataset.session }));
const headers = f => Array.from(f.all(f.root, n => n.selector === 'button.ahp-group'));
async function allScope() {
  const f = fixture();
  await f.answer([]);
  f.find(n => n.selector === 'button.ahp-scope-btn' && n.textContent === '全部').onclick();
  await f.answer([]);
  assert.equal(f.reads.at(-1).query.ws, undefined);
  return f;
}

test('ended filter paints interleaved projects in global DOM order', async () => {
  for (const label of ['已结束', '正常退出（exit 0）']) {
    const f = await allScope();
    f.filter(label); await f.answer(interleaved);
    assert.deepEqual(ids(f), ['newest-p2', 'middle-p1', 'oldest-p2'], 'global-ended-dom-order');
    assert.equal(headers(f).length, 0, 'ended mode has no project containers or headers to reorder/hide rows');
    for (const [i, node] of domRows(f).entries()) {
      const location = f.all(node, n => n.selector === 'span.ahp-ws')[0];
      assert.equal(location.textContent, interleaved[i].wsName, 'retain source project/workspace in the existing row cell');
      assert.ok(node['aria-label'].includes(interleaved[i].wsName), 'source identity remains accessible');
      assert.equal(f.all(node, n => n.selector === 'div.ahp-row-meta')[0].children.length, 6, 'no extra metadata cells/rows');
    }
    assert.equal(f.emitted.some(([name]) => name === 'session-launch'), false);
  }
});

test('appended ended pages retain global order, sub-millisecond precision and engine ties in actual DOM', async () => {
  const f = await allScope();
  const rows = Array.from({ length: 99 }, (_, i) => row(`page-${i}`, i % 2 ? 'p1' : 'p2', new Date(Date.UTC(2026, 10, 14, 12, -i)).toISOString()));
  rows.push(row('z-sub-ms', 'p1', '2026-11-14T09:00:00.123456789Z'),
    row('a-sub-ms', 'p2', '2026-11-14T09:00:00.123456788Z'),
    row('a-sub-ms', 'p1', '2026-11-14T09:00:00.123456788Z', { engine: 'codex' }));
  f.filter('已结束');
  await f.answer(rows.slice(0, 100), { total: rows.length, nextOffset: 100 });
  assert.deepEqual(keys(f), rows.slice(0, 100).map(domKey));
  f.more();
  assert.equal(f.reads.at(-1).query.offset, 100);
  assert.equal(f.reads.at(-1).query.end, 'any');
  await f.answer(rows.slice(100), { offset: 100, total: rows.length });
  assert.deepEqual(keys(f), rows.map(domKey), 'cross-page-global-ended-dom-order');
  assert.equal(headers(f).length, 0);
  const selected = rows[100];
  assert.notEqual(selected.ws, f.app.wsId);
  f.all(domRows(f)[100], n => n['aria-label'] === '查看记录')[0].onclick({ stopPropagation() {} });
  const opened = f.emitted.filter(([name]) => name === 'session-open');
  assert.deepEqual(plain(opened), [['session-open', { hostID: 'a', session: selected, ws: selected.ws, ctx: selected.context, match: null, query: '' }]]);
  assert.equal(f.emitted.some(([name]) => name === 'session-launch'), false, 'filtering, paging and read-only viewing launch no terminal');
});

test('default project grouping, collapse and created order survive switching through ended mode', async () => {
  const f = await allScope();
  // Refresh through the real request path after the initial empty read.
  f.find(n => n['aria-label'] === '刷新会话历史').onclick();
  await f.answer(defaultRows);
  assert.deepEqual(ids(f), ['newest-p2', 'oldest-p2', 'middle-p1']);
  assert.deepEqual(headers(f).map(n => n.dataset.group), ['p2', 'p1']);
  f.context.CSS = { escape: value => value };
  f.find(n => n.selector === 'div.ahp-list').querySelector = () => null; // focus boundary only
  headers(f)[0].onclick();
  assert.deepEqual(ids(f), ['middle-p1']);
  f.filter('已结束'); await f.answer(interleaved);
  assert.deepEqual(ids(f), ['newest-p2', 'middle-p1', 'oldest-p2'], 'a collapsed default project cannot hide globally ordered results');
  assert.equal(headers(f).length, 0);
  f.filter('全部结束状态'); await f.answer(defaultRows);
  assert.equal(Object.hasOwn(f.reads.at(-1).query, 'end'), false);
  assert.deepEqual(ids(f), ['middle-p1']);
  assert.equal(headers(f)[0]['aria-expanded'], 'false', 'default collapse state is preserved');
  headers(f)[0].onclick();
  assert.deepEqual(ids(f), ['newest-p2', 'oldest-p2', 'middle-p1']);
  let menu;
  const originalMenu = f.context.contextMenu;
  f.context.contextMenu = (...args) => { menu = originalMenu(...args); return menu; };
  f.find(n => n.selector === 'button.ahp-sort').onclick();
  menu.items.find(item => item.label === '创建时间').onClick();
  assert.deepEqual(ids(f), ['middle-p1', 'oldest-p2', 'newest-p2']);
  assert.deepEqual(headers(f).map(n => n.dataset.group), ['p1', 'p2']);
  assert.equal(f.emitted.some(([name]) => name === 'session-launch'), false);
});
