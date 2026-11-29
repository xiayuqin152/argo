import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { vaultKey, cleanupBatches, vaultCleanupQuery } from '../../js/session-vault-model.js';

class TextNode { constructor(text) { this.textContent = String(text); } }
class FakeNode {
  constructor(sel) { this.sel = sel; this.attrs = {}; this.dataset = {}; this.children = []; this._text = ''; this.hidden = false; this.disabled = false; this.checked = false; this.indeterminate = false; }
  append(...kids) { this.children.push(...flat(kids)); }
  replaceChildren(...kids) { this._text = ''; this.children = flat(kids); }
  setAttribute(name, value) { this.attrs[name] = String(value); }
  get textContent() { return this._text + this.children.map((kid) => kid.textContent).join(''); }
  set textContent(value) { this._text = String(value); this.children = []; }
}
const flat = (kids) => kids.flat(Infinity).filter((kid) => kid !== null && kid !== undefined && kid !== false).map((kid) => kid instanceof FakeNode || kid instanceof TextNode ? kid : new TextNode(kid));
function h(sel, attrs, ...kids) {
  const node = new FakeNode(sel);
  if (attrs && (typeof attrs !== 'object' || attrs instanceof FakeNode || Array.isArray(attrs))) { kids.unshift(attrs); attrs = null; }
  for (const [key, value] of Object.entries(attrs || {})) {
    if (value === undefined || value === null || value === false) continue;
    if (key === 'dataset') Object.assign(node.dataset, value);
    else node.attrs[key] = value;
    if (key in node) node[key] = value;
  }
  node.append(...kids); return node;
}
const descendants = (node) => node.children.flatMap((kid) => kid instanceof FakeNode ? [kid, ...descendants(kid)] : []);
const rows = (node) => descendants(node).filter((kid) => kid.sel.startsWith('article') && kid.dataset.session);
const control = (node, label) => descendants(node).find((kid) => kid.attrs['aria-label'] === label);
const textNode = (node, text) => descendants(node).find((kid) => kid.textContent === text);
const plan = (count) => ({ plan: 'plan-a', generation: 7, entries: Array.from({ length: count }, (_, i) => ({ engine: 'claude', id: `s${String(i).padStart(3, '0')}`, path: `/private/sessions/s${i}.jsonl`, size: 1024 })) });

function harness(planValue, execute = () => ({ results: [] })) {
  const calls = [], modals = [], notices = [];
  const client = {
    createSessionCleanupPlan: async (query, signal) => {
      calls.push({ query, signal });
      return typeof planValue === 'function' ? planValue(query, signal) : planValue;
    },
    executeSessionCleanupPlan: async (id, body) => { calls.push({ id, body }); return execute(body.items); },
  };
  const source = fs.readFileSync(new URL('../../js/session-cleanup.js', import.meta.url), 'utf8').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sandbox = {
    h, apiFor: (host) => { calls.push({ host }); return client; },
    modal: async (options) => { modals.push(options); return null; },
    toast: (message) => notices.push(message), toastError: (...args) => notices.push(args),
    engineLabel: (engine) => engine, sizeText: (size) => `${size} B`,
    vaultKey, cleanupBatches, vaultCleanupQuery,
  };
  vm.runInNewContext(source + '\nthis.create = createSessionCleanupView; this.open = openSessionCleanup;', sandbox);
  return { client, calls, modals, notices, create: sandbox.create, open: sandbox.open };
}

test('120-entry plan mounts one page but executes every selected item in batches of 25', async () => {
  const value = plan(120), done = [];
  const h = harness(value, (items) => ({ results: items.map((item) => ({ ...item, path: '/private/log', trash: `trash-${item.id}` })) }));
  const view = h.create(h.client, value, { onDone: () => done.push('refresh') });
  assert.equal(rows(view.node).length, 100);
  await control(view.node, '计划下一页').attrs.onclick();
  assert.equal(rows(view.node).length, 20);
  await control(view.node, '确认批量清理').attrs.onclick();
  const executions = h.calls.filter((call) => call.body);
  assert.deepEqual(executions.map((call) => call.body.items.length), [25, 25, 25, 25, 20]);
  assert.equal(executions.flatMap((call) => call.body.items).length, 120);
  assert.ok(executions.every((call) => call.body.generation === 7 && call.body.confirm === true));
  assert.equal(done.length, 1);
  assert.equal(textNode(view.node, '在回收站查看/撤销').hidden, false);
  assert.equal(control(view.node, '确认批量清理').disabled, true);
});

test('failed items stay selected for retry while successes leave the selection', async () => {
  const value = plan(3); let fail = true; const done = [];
  const h = harness(value, (items) => ({ results: items.map((item) => fail && item.id === 's001' ? { ...item, path: '/private/log', error: '仍在使用' } : { ...item, path: '/private/log', trash: `trash-${item.id}` }) }));
  const view = h.create(h.client, value, { onDone: () => done.push(1) });
  await control(view.node, '确认批量清理').attrs.onclick();
  const failedRow = rows(view.node).find((row) => row.dataset.session === 's001');
  assert.equal(descendants(failedRow).some((kid) => kid.attrs.role === 'alert' && kid.textContent === '仍在使用'), true);
  assert.equal(control(view.node, '确认批量清理').textContent, '重试选中的 1 个会话');
  fail = false;
  await control(view.node, '确认批量清理').attrs.onclick();
  assert.equal(done.length, 2);
  assert.equal(control(view.node, '确认批量清理').textContent, '已全部移入回收站');
});

test('select all after partial success retries only failures and preserves success badges', async () => {
  const value = plan(3); let first = true;
  const h = harness(value, (items) => ({ results: items.map((item) => first && item.id !== 's000' ? { ...item, error: '仍在使用' } : { ...item, trash: `trash-${item.id}` }) }));
  const view = h.create(h.client, value);
  await control(view.node, '确认批量清理').attrs.onclick();
  first = false;
  const successful = control(view.node, '选择 claude s000');
  assert.equal(successful.disabled, true);
  successful.attrs.onchange({ target: { checked: true } });
  control(view.node, '全选过滤结果').attrs.onchange({ target: { checked: true } });
  await control(view.node, '确认批量清理').attrs.onclick();
  const executions = h.calls.filter((call) => call.body);
  assert.deepEqual(executions[1].body.items.map((item) => item.id), ['s001', 's002']);
  const successRow = rows(view.node).find((row) => row.dataset.session === 's000');
  assert.equal(descendants(successRow).some((kid) => kid.sel === 'span.session-cleanup-done' && kid.textContent === '已移入回收站'), true);
  assert.equal(control(view.node, '确认批量清理').textContent, '已全部移入回收站');
});

test('a late failure cannot overwrite an earlier successful result', async () => {
  const value = plan(26); let batch = 0;
  const h = harness(value, (items) => {
    batch++;
    const results = items.map((item) => ({ ...item, trash: `trash-${item.id}` }));
    if (batch === 2) results.unshift({ engine: 'claude', id: 's000', error: '迟到的旧失败' });
    return { results };
  });
  const view = h.create(h.client, value);
  await control(view.node, '确认批量清理').attrs.onclick();
  const successRow = rows(view.node).find((row) => row.dataset.session === 's000');
  assert.equal(descendants(successRow).some((kid) => kid.sel === 'span.session-cleanup-done'), true);
  assert.equal(descendants(successRow).some((kid) => kid.textContent === '迟到的旧失败'), false);
  assert.equal(control(view.node, '确认批量清理').textContent, '已全部移入回收站');
});

test('deselection submits only the exact remaining engine and id pairs', async () => {
  const value = plan(3);
  const h = harness(value, (items) => ({ results: items.map((item) => ({ ...item, trash: `trash-${item.id}` })) }));
  const view = h.create(h.client, value);
  control(view.node, '选择 claude s001').attrs.onchange({ target: { checked: false } });
  await control(view.node, '确认批量清理').attrs.onclick();
  const items = h.calls.find((call) => call.body).body.items;
  assert.deepEqual(items.map((item) => item.id), ['s000', 's002']);
  assert.match(view.node.textContent, /已选择 0 \/ 3 个会话/);
  assert.match(view.node.textContent, /已移入 2 个/);
  assert.equal(control(view.node, '确认批量清理').textContent, '已移入 2 个，剩余 1 个');
});


test('whole-request error is announced and leaves the trash review action available', async () => {
  const value = plan(1);
  const h = harness(value, () => { throw new Error('connection lost'); });
  const view = h.create(h.client, value);
  await control(view.node, '确认批量清理').attrs.onclick();
  assert.match(view.node.textContent, /批量清理中断：connection lost/);
  assert.equal(descendants(view.node).some((kid) => kid.attrs.role === 'alert'), true);
  assert.equal(textNode(view.node, '在回收站查看/撤销').hidden, false);
});

test('plan generation uses the captured host and filter snapshot without page bounds', async () => {
  const h = harness(plan(1), () => ({ results: [] }));
  await h.open('host-a', { engine: 'claude', older: '30', q: ' needle ', body: true, hideEmpty: false });
  assert.equal(h.calls[0].host, 'host-a');
  assert.deepEqual({ ...h.calls[1].query }, { engine: 'claude', project: undefined, older: 30, q: 'needle', body: '1', hideEmpty: '0', ws: undefined, who: undefined });
  assert.equal(h.modals[0].title, '批量清理计划');
});

test('a deferred plan still opens while its opener remains current', async () => {
  let resolve;
  const h = harness(() => new Promise((r) => { resolve = r; }));
  const ctl = new AbortController();
  const opening = h.open('host-a', {}, { signal: ctl.signal, isCurrent: () => true });
  resolve(plan(1));
  await opening;
  assert.equal(h.modals.length, 1);
  assert.equal(h.calls[1].signal, ctl.signal);
});

test('late plans stay silent after opener abort or focus staleness', async () => {
  for (const mode of ['abort', 'stale']) {
    let resolve;
    const h = harness(() => new Promise((r) => { resolve = r; }));
    const ctl = new AbortController();
    let current = true;
    const opening = h.open('host-a', {}, { signal: ctl.signal, isCurrent: () => current });
    if (mode === 'abort') ctl.abort(); else current = false;
    resolve(mode === 'abort' ? plan(1) : plan(0));
    await opening;
    assert.equal(h.modals.length, 0, mode);
    assert.deepEqual(h.notices, [], mode);
    assert.equal(h.calls.filter((call) => call.body).length, 0, mode);
  }
});

test('an aborted older plan cannot open after a newer request completes', async () => {
  const pending = new Map();
  const h = harness((query) => new Promise((resolve) => { pending.set(query.q, resolve); }));
  const oldCtl = new AbortController(), newCtl = new AbortController();
  const oldOpen = h.open('host-a', { q: 'old' }, { signal: oldCtl.signal, isCurrent: () => true });
  const newOpen = h.open('host-a', { q: 'new' }, { signal: newCtl.signal, isCurrent: () => true });
  oldCtl.abort();
  pending.get('new')(plan(1));
  await newOpen;
  pending.get('old')(plan(1));
  await oldOpen;
  assert.equal(h.modals.length, 1);
  assert.deepEqual(h.notices, []);
});

test('execution stops before the next batch when the opener is no longer current', async () => {
  let current = true, executions = 0;
  const h = harness(plan(26), (items) => {
    executions++; current = false;
    return { results: items.map((item) => ({ ...item, trash: `trash-${item.id}` })) };
  });
  const view = h.create(h.client, plan(26), { isCurrent: () => current });
  await view.run();
  assert.equal(executions, 1);
});
