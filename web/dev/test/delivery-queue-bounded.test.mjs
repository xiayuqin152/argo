import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/delivery-model.js';

const source = fs.readFileSync(new URL('../../js/delivery.js', import.meta.url), 'utf8');
const openSource = source.slice(source.indexOf('export async function openQueue('), source.indexOf('\n// ---------- composer ----------')).replace('export ', '');
const tick = () => new Promise(resolve => setImmediate(resolve));
function deferred() {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return { promise, resolve };
}

// A DOM substitute for the production dialog. No browser or clipboard opens.
class Element {
  constructor(selector, props, children) {
    this.selector = selector; this.props = props; this.dataset = props.dataset || {};
    Object.assign(this, props); this.replaceChildren(...children);
  }
  replaceChildren(...children) {
    for (const child of this.children || []) if (child instanceof Element) child.parent = null;
    this.children = children.filter(x => x != null);
    for (const child of this.children) if (child instanceof Element) child.parent = this;
  }
  contains(node) { return this === node || this.children.some(x => x instanceof Element && x.contains(node)); }
  get textContent() { return this.children.map(x => x instanceof Element ? x.textContent : String(x)).join(''); }
  set textContent(value) { this.replaceChildren(value); }
  focus() { this.focused = true; }
}
function h(selector, ...parts) {
  const props = parts[0] && typeof parts[0] === 'object' && !(parts[0] instanceof Element) ? parts.shift() : {};
  return new Element(selector, props, parts);
}
function find(node, predicate) {
  if (!(node instanceof Element)) return null;
  if (predicate(node)) return node;
  for (const child of node.children) { const match = find(child, predicate); if (match) return match; }
  return null;
}
const button = (node, label) => find(node, n => n.selector.startsWith('button') && n.textContent === label);
const identity = { run: 'run-a', engine: 'codex', session: 'thread-a', pid: 0, start: '', started: '0001-01-01T00:00:00Z' };
const original = 'full original <literal>\n' + '完整原文'.repeat(200);
function previewItem(native = null) {
  return { id: 'item-a', text: 'full original…', source: 'ios', submit: true, created: '2026-11-16T00:00:00Z',
    target: { ...identity }, truncatedFields: ['text'], ...(native ? { native: { state: native, note: '状态预览…' } } : {}) };
}
function queueView(it, later = false) {
  return { run: identity.run, ws: 'ws-a', identity: { ...identity }, state: 'working', hold: '', items: later ? [] : [it], later: later ? [it] : [], bounded: true };
}
function fullView(it, later = false) {
  const item = structuredClone(it);
  delete item.truncatedFields;
  item.text = original;
  if (item.native) item.native.note = '完整状态说明';
  return { run: identity.run, ws: 'ws-a', identity: { ...identity }, state: 'working', ended: false, item, later };
}

async function fixture({ native = null, later = false, pending = false } = {}) {
  const closed = deferred(), loaded = deferred(), listeners = new Map(), calls = [], copies = [], errors = [], toasts = [];
  let host = 'host-a', view = queueView(previewItem(native), later), buttons = [], failEdit = false, failQueue = false;
  const app = { wsId: 'ws-a', agents: new Map() };
  let readResult = fullView(later ? view.later[0] : view.items[0], later), body;
  const hostApi = {
    queue: async run => { calls.push(['queue', run]); if (failQueue) throw new Error('fixture read err'); return structuredClone(view); },
    queueItem: async (...args) => { calls.push(['read', ...args]); return pending ? loaded.promise : structuredClone(readResult); },
    editQueued: async (run, id, value) => {
      calls.push(['edit', run, id, structuredClone(value)]);
      if (failEdit) { failEdit = false; throw new Error('fixture edit refused'); }
      const item = view.items.find(x => x.id === id);
      if (item) {
        item.text = value.text; item.submit = value.submit; item.updated = '2026-11-16T00:05:00Z';
        readResult = fullView(item, false);
        readResult.item.text = value.text;
      }
      return structuredClone(view);
    },
    clearQueue: async (...args) => { calls.push(['clear', ...args]); view.items = []; return structuredClone(view); },
    hideNativeQueued: async (...args) => { calls.push(['hide', ...args]); return structuredClone(view); },
    sendQueued: async (...args) => { calls.push(['send', ...args]); return structuredClone(view); },
  };
  const openQueue = vm.runInNewContext(`${openSource}; openQueue`, {
    M, h, app, dialog: null, activeHostID: () => host, AbortController,
    apiFor: id => { assert.equal(id, 'host-a'); return hostApi; },
    modal: options => {
      body = options.body;
      buttons = options.buttons || [];
      options.init({ box: { querySelectorAll: () => [] }, close: () => closed.resolve() });
      return closed.promise;
    },
    bus: { on: (name, fn) => { listeners.set(name, fn); return () => listeners.delete(name); } },
    deferRender: () => false, setQueued() {}, agentName: () => 'Codex',
    toast: msg => toasts.push(msg), toastError: (label, e) => errors.push(label + e.message),
    confirmDialog: async () => true,
    copyLater: async (promise, text) => { const value = await promise; copies.push(text(value)); return value; },
    errorView: e => e.message, errorLine: e => e.message,
  });
  const done = openQueue('run-a');
  await tick();
  const row = () => find(body, n => n.selector.startsWith('li.dq-item'));
  return {
    app, calls, copies, errors, toasts, row, body,
    setView: fn => fn(view),
    failNextEdit: () => { failEdit = true; },
    failReads: v => { failQueue = v; },
    modalButton: label => buttons.find(b => b.label === label),
    setFull: value => { readResult = value; },
    full: () => structuredClone(readResult),
    resolve: value => loaded.resolve(value || structuredClone(readResult)),
    switchHost: () => { host = 'host-b'; listeners.get('host')?.(); },
    roundTripHost: () => { listeners.get('host')?.(); host = 'host-a'; },
    roundTripWorkspace: () => { listeners.get('workspace')?.(); app.wsId = 'ws-a'; },
    emitAgents: async payload => { listeners.get('agents')?.(payload); await tick(); },
    refresh: async ({ mutate = true } = {}) => {
      if (mutate) {
        const target = later ? view.later[0] : view.items[0];
        if (target) target.updated = '2026-11-16T00:01:00Z';
      }
      listeners.get('agents')?.(); await tick();
    },
    close: async () => { closed.resolve(); await done; },
  };
}

test('queue expand, copy and edit read full original text; save never uses the preview', async () => {
  const f = await fixture();
  try {
    assert.equal(f.calls.filter(x => x[0] === 'read').length, 0, 'no eager per-item polling');
    let row = f.row();
    assert.match(row.textContent, /预览，展开查看全文/);
    const details = find(row, n => n.selector === 'details');
    details.open = true;
    await details.props.ontoggle();
    assert.equal(find(row, n => n.selector === 'pre.dq-text').textContent, original);
    await button(row, '复制全文').props.onclick();
    assert.deepEqual(f.copies, [original]);
    await button(row, '编辑').props.onclick();
    const ta = find(row, n => n.selector === 'textarea.text.dq-edit');
    assert.equal(ta.value, original);
    ta.value += '\nuser edit';
    button(row, '保存').props.onclick();
    await tick();
    assert.deepEqual(f.calls.filter(x => x[0] === 'edit'), [['edit', 'run-a', 'item-a', { text: original + '\nuser edit', submit: true }]]);
    assert.equal(f.calls.filter(x => x[0] === 'read').length, 3);
    assert.equal(f.calls.some(x => x[0] === 'send'), false);
  } finally { await f.close(); }
});

test('scheduled and every native state can expand/copy full text while native controls remain read-only', async t => {
  for (const opts of [{ later: true }, ...['accepted', 'unknown', 'future-state'].map(native => ({ native }))]) {
    await t.test(JSON.stringify(opts), async () => {
      const f = await fixture(opts);
      try {
        const row = f.row(), details = find(row, n => n.selector === 'details');
        assert.equal(button(row, '编辑'), null);
        assert.equal(find(row, n => n.selector.includes('send-now')), null);
        details.open = true;
        await details.props.ontoggle();
        assert.equal(find(row, n => n.selector === 'pre.dq-text').textContent, original);
        await button(row, '复制全文').props.onclick();
        assert.deepEqual(f.copies, [original]);
        if (opts.native) {
          assert.equal(find(row, n => n.selector === 'p.dq-hold').textContent, '完整状态说明');
          await button(row, '移除 Argo 记录').props.onclick();
          assert.deepEqual(f.calls.filter(x => x[0] === 'hide'), [['hide', 'run-a', 'item-a']]);
        }
        assert.equal(f.calls.some(x => x[0] === 'send' || x[0] === 'edit'), false);
      } finally { await f.close(); }
    });
  }
});

test('late or mismatched full reads cannot expand, copy or edit another host/run/item', async t => {
  const changes = {
    host: f => f.switchHost(), hostRoundTrip: f => f.roundTripHost(), workspaceRoundTrip: f => f.roundTripWorkspace(), workspace: f => { f.app.wsId = 'ws-b'; }, close: f => f.close(), refresh: f => f.refresh(),
    run: (_f, full) => { full.run = 'run-b'; }, item: (_f, full) => { full.item.id = 'item-b'; },
    binding: (_f, full) => { full.identity.session = 'replacement-thread'; },
    target: (_f, full) => { full.item.target.session = 'replacement-thread'; },
    revision: (_f, full) => { full.item.updated = '2026-11-16T01:00:00Z'; },
    native: (_f, full) => { full.item.native = { state: 'accepted', note: 'now native' }; },
    pasted: (_f, full) => { full.item.pasted = { at: '2026-11-16T01:00:00Z' }; },
    unknown: (_f, full) => { full.item.deliveryUnknown = 'uncertain'; },
    later: (_f, full) => { full.later = true; },
    preview: (_f, full) => { full.item.truncatedFields = ['text']; },
  };
  for (const action of ['expand', 'copy', 'edit']) {
    for (const [name, change] of Object.entries(changes)) {
      await t.test(`${action}: ${name}`, async () => {
        const f = await fixture({ pending: true });
        try {
          const row = f.row();
          let promise;
          if (action === 'expand') {
            const details = find(row, n => n.selector === 'details');
            details.open = true;
            promise = details.props.ontoggle();
          } else promise = button(row, action === 'copy' ? '复制全文' : '编辑').props.onclick();
          const full = f.full();
          await change(f, full);
          f.resolve(full);
          await promise;
          assert.deepEqual(f.copies, []);
          assert.equal(find(row, n => n.selector === 'textarea.text.dq-edit'), null);
          assert.notEqual(find(row, n => n.selector === 'pre.dq-text')?.textContent, original);
          assert.equal(f.calls.some(x => x[0] === 'edit' || x[0] === 'send'), false);
        } finally { await f.close(); }
      });
    }
  }
});

test('every desktop queue/receipt call opts into previews; full item reads retain original route binding', () => {
  const apiSource = fs.readFileSync(new URL('../../js/api.js', import.meta.url), 'utf8');
  const table = apiSource.slice(apiSource.indexOf('  queue: (run,'), apiSource.indexOf('  complete: (ws, cwd, q)'));
  const calls = [];
  const api = vm.runInNewContext(`({${table}})`, { enc: encodeURIComponent, req: (...args) => { calls.push(args); return { delivered: true }; } });
  api.queue('run/a'); api.enqueue('run/a', { text: original }, { attempt: 'one-attempt' });
  api.reorderQueue('run/a', ['id']); api.clearQueue('run/a', ['id']); api.editQueued('run/a', 'id/b', { text: original });
  api.withdrawQueued('run/a', 'id/b'); api.sendQueued('run/a', 'id/b'); api.hideNativeQueued('run/a', 'id/b'); api.hideNativeAccepted('run/a', ['id/a', 'id/b']); api.flushQueue('run/a');
  for (const call of calls) assert.match(call[1], /^\/api\/agents\/run%2Fa\/queue.*\?bounded=1$/);
  const bulk = calls.find(c => c[0] === 'DELETE' && c[1] === '/api/agents/run%2Fa/queue/native?bounded=1');
  assert.ok(bulk, 'hideNativeAccepted uses DELETE /queue/native?bounded=1');
  assert.deepEqual(JSON.parse(JSON.stringify(bulk[2])), { ids: ['id/a', 'id/b'] });
  assert.equal(calls[1][3].attempt, 'one-attempt');
  api.queueItem('run/a', 'id/b');
  assert.equal(calls.at(-1)[0], 'GET');
  assert.equal(calls.at(-1)[1], '/api/agents/run%2Fa/queue/id%2Fb');
  const reads = new AbortController();
  api.queue('run/a', { signal: reads.signal });
  assert.equal(calls.at(-1)[3].signal, reads.signal);
  api.queueItem('run/a', 'id/b', { signal: reads.signal });
  assert.equal(calls.at(-1)[3].signal, reads.signal);
});

test('UX-19: active edit survives background refreshes, failed saves, read errors; cancel applies deferred view and clear warns', async () => {
  const f = await fixture();
  try {
    const row = f.row();
    await button(row, '编辑').props.onclick();
    const ta = find(row, n => n.selector === 'textarea.text.dq-edit');
    assert.ok(ta);
    ta.value = 'in-progress user edit';

    // Foreign host/ws agents events are ignored completely (0 extra GETs).
    const beforeForeign = f.calls.filter(x => x[0] === 'queue').length;
    await f.emitAgents({ hostID: 'other-host', wsID: 'ws-a' });
    await f.emitAgents({ hostID: 'host-a', wsID: 'other-ws' });
    assert.equal(f.calls.filter(x => x[0] === 'queue').length, beforeForeign);

    // Same-host refresh with mutated queue defers DOM replacement instead of destroying textarea.
    f.setView(v => { v.items.push({ id: 'item-b', text: 'added during edit', submit: true, target: { ...identity } }); });
    await f.emitAgents({ hostID: 'host-a', wsID: 'ws-a' });
    assert.equal(find(f.body, n => n.selector === 'textarea.text.dq-edit'), ta, 'textarea survives background queue change');
    assert.equal(ta.value, 'in-progress user edit');

    // Read error during active edit does NOT tear down the list.
    f.failReads(true);
    await f.emitAgents();
    assert.equal(find(f.body, n => n.selector === 'textarea.text.dq-edit'), ta, 'read error does not destroy active edit');
    f.failReads(false);

    // 清空 refuses and warns while deferredView is pending.
    await f.modalButton('清空').onClick();
    assert.equal(f.calls.some(x => x[0] === 'clear'), false);
    assert.ok(f.toasts.some(t => /编辑|未应用/.test(t)));

    // Failed editQueued preserves textarea and lets user retry 保存.
    f.failNextEdit();
    button(row, '保存').props.onclick();
    await tick();
    assert.equal(find(f.body, n => n.selector === 'textarea.text.dq-edit'), ta, 'failed save preserves textarea');
    button(row, '保存').props.onclick();
    await tick();
    assert.equal(f.calls.filter(x => x[0] === 'edit').length, 2, 'retry save works after failed save');
    assert.equal(find(f.body, n => n.selector === 'textarea.text.dq-edit'), null, 'successful save exits edit mode');

    // Test 取消 restores deferredView without extra network read.
    const row2 = f.row();
    await button(row2, '编辑').props.onclick();
    f.setView(v => { v.items.push({ id: 'item-c', text: 'deferred third item', submit: true, target: { ...identity } }); });
    await f.emitAgents();
    const getsBeforeCancel = f.calls.filter(x => x[0] === 'queue').length;
    button(row2, '取消').props.onclick();
    assert.equal(f.calls.filter(x => x[0] === 'queue').length, getsBeforeCancel, 'cancel applies deferredView locally');
    assert.match(f.body.textContent, /deferred third item/);
  } finally { await f.close(); }
});

test('a draft from the previous conversation stays readable and withdrawable but is never flushed', async () => {
  const f = await fixture();
  try {
    const full = f.full();
    full.item.parked = true;
    f.setFull(full);
    f.setView(v => { v.items[0].parked = true; v.hold = '消息仍归属原会话'; });
    await f.refresh({ mutate: false });
    const row = f.row();
    assert.match(row.textContent, /保留在原会话/);
    assert.ok(button(row, '撤回'));
    assert.equal(button(row, '编辑'), null);
    assert.equal(button(row, '立即发送'), null);
    await button(row, '复制全文').props.onclick();
    assert.deepEqual(f.copies, [original]);
    await f.modalButton('全部立即发送').onClick();
    assert.equal(f.calls.some(x => x[0] === 'send'), false);
    assert.deepEqual(f.errors, []);
    assert.equal(M.queuedActions({ parked: true, pasted: { at: 'now' } }).send, undefined);
    assert.equal(M.queuedActions({ parked: true }).send, '立即发送');
  } finally { await f.close(); }
});
