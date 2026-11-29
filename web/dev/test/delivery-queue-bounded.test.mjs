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
  const closed = deferred(), loaded = deferred(), listeners = new Map(), calls = [], copies = [], errors = [];
  let host = 'host-a', view = queueView(previewItem(native), later);
  const app = { wsId: 'ws-a', agents: new Map() };
  let readResult = fullView(later ? view.later[0] : view.items[0], later), body;
  const hostApi = {
    queue: async run => { calls.push(['queue', run]); return structuredClone(view); },
    queueItem: async (...args) => { calls.push(['read', ...args]); return pending ? loaded.promise : structuredClone(readResult); },
    editQueued: async (run, id, value) => { calls.push(['edit', run, id, structuredClone(value)]); return structuredClone(view); },
    hideNativeQueued: async (...args) => { calls.push(['hide', ...args]); return structuredClone(view); },
    sendQueued: async (...args) => { calls.push(['send', ...args]); return structuredClone(view); },
  };
  const openQueue = vm.runInNewContext(`${openSource}; openQueue`, {
    M, h, app, dialog: null, activeHostID: () => host, AbortController,
    apiFor: id => { assert.equal(id, 'host-a'); return hostApi; },
    modal: options => {
      body = options.body;
      options.init({ box: { querySelectorAll: () => [] }, close: () => closed.resolve() });
      return closed.promise;
    },
    bus: { on: (name, fn) => { listeners.set(name, fn); return () => listeners.delete(name); } },
    deferRender: () => false, setQueued() {}, agentName: () => 'Codex',
    toast() {}, toastError: (label, e) => errors.push(label + e.message),
    confirmDialog: async () => true,
    copyLater: async (promise, text) => { const value = await promise; copies.push(text(value)); return value; },
    errorView: e => e.message,
  });
  const done = openQueue('run-a');
  await tick();
  const row = () => find(body, n => n.selector.startsWith('li.dq-item'));
  return {
    app, calls, copies, errors, row, body,
    setFull: value => { readResult = value; },
    full: () => structuredClone(readResult),
    resolve: value => loaded.resolve(value || structuredClone(readResult)),
    switchHost: () => { host = 'host-b'; listeners.get('host')?.(); },
    roundTripHost: () => { listeners.get('host')?.(); host = 'host-a'; },
    roundTripWorkspace: () => { listeners.get('workspace')?.(); app.wsId = 'ws-a'; },
    refresh: async () => { listeners.get('agents')?.(); await tick(); },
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
  api.withdrawQueued('run/a', 'id/b'); api.sendQueued('run/a', 'id/b'); api.hideNativeQueued('run/a', 'id/b'); api.flushQueue('run/a');
  for (const call of calls) assert.match(call[1], /^\/api\/agents\/run%2Fa\/queue.*\?bounded=1$/);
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
