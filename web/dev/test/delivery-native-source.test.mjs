import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/delivery-model.js';

const source = fs.readFileSync(new URL('../../js/delivery.js', import.meta.url), 'utf8');
const openSource = source.slice(source.indexOf('export async function openQueue('), source.indexOf('\n// ---------- composer ----------')).replace('export ', '');
const tick = () => new Promise(resolve => setImmediate(resolve));
const deferred = () => { let resolve; const promise = new Promise(done => { resolve = done; }); return { promise, resolve }; };

// Exercise the production dialog without browser, real clipboard or devices.
class Element {
  constructor(selector, props, children) { this.selector = selector; this.props = props; Object.assign(this, props); this.replaceChildren(...children); }
  replaceChildren(...children) { this.children = children.filter(x => x != null); }
  contains(node) { return this === node || this.children.some(x => x instanceof Element && x.contains(node)); }
  get textContent() { return this.children.map(x => x instanceof Element ? x.textContent : String(x)).join(''); }
  set textContent(value) { this.replaceChildren(value); }
}
function h(selector, ...parts) {
  const props = parts[0] && typeof parts[0] === 'object' && !(parts[0] instanceof Element) ? parts.shift() : {};
  return new Element(selector, props, parts);
}
function find(node, predicate) {
  if (!(node instanceof Element)) return null;
  if (predicate(node)) return node;
  for (const child of node.children) { const found = find(child, predicate); if (found) return found; }
  return null;
}
const button = (node, text) => find(node, n => n.selector.startsWith('button') && n.textContent === text);
const oldTarget = { run: 'original-run', engine: 'codex', session: 'same-thread' };
const ref = { sourceRun: oldTarget.run, target: oldTarget, nativeHistory: 1 };
const text = 'synthetic original handoff\n' + '原文'.repeat(400);
const item = outcome => ({ id: 'original-item', target: oldTarget, text: 'synthetic original handoff…', submit: true,
  created: '2026-11-16T00:00:00Z', source: 'ios', ...(outcome === 'pty-unknown'
    ? { deliveryUnknown: 'original PTY warning preview…', truncatedFields: ['text', 'deliveryUnknown'] }
    : { native: { state: outcome, note: 'original status preview…' }, truncatedFields: ['text', 'native.note'] }) });
const sourceQueue = outcome => ({ run: oldTarget.run, ws: 'ws-one', identity: oldTarget, ended: true, hold: 'old run ended', items: [item(outcome),
  { id: 'other-session', target: { ...oldTarget, session: 'other-thread' }, text: 'private other session', native: { state: 'unknown' } },
  { id: 'other-pty-session', target: { ...oldTarget, session: 'other-thread' }, text: 'private other PTY session', deliveryUnknown: 'lost ACK' },
  { id: 'pending', target: oldTarget, text: 'private pending instruction', submit: true }], later: [{ id: 'later', text: 'private scheduled instruction' }],
  nativeSources: [{ sourceRun: 'unrelated-run', nativeHistory: 99 }], notice: 'old queue notice', pending: 2, nativeHistory: 2,
  laterError: 'private schedule error', pastedOut: { text: 'private old input', at: '2026-11-16T00:00:00Z' } });
const currentQueue = () => ({ run: 'restored-run', ws: 'ws-one', identity: { ...oldTarget, run: 'restored-run' }, items: [], later: [],
  pending: 0, nativeHistory: 1, nativeSources: [ref], hold: '' });
const fullItem = outcome => ({ run: oldTarget.run, ws: 'ws-one', identity: oldTarget, later: false,
  item: { ...item(outcome), text, ...(outcome === 'pty-unknown' ? { deliveryUnknown: 'original complete PTY warning' }
    : { native: { state: outcome, note: 'original complete status' } }), truncatedFields: undefined } });

async function fixture(outcome = 'unknown', { pending = false, changeView = () => {}, changeCurrent = () => {} } = {}) {
  const listeners = new Map(), calls = [], copies = [], counts = [], modals = [], read = deferred();
  let host = 'host-one', view = sourceQueue(outcome), full = fullItem(outcome);
  changeView(view);
  const current = currentQueue();
  changeCurrent(current);
  const app = { wsId: 'ws-one', agents: new Map() };
  const api = {
    queue: async run => { calls.push(['queue', run]); return structuredClone(run === 'restored-run' ? current : view); },
    queueItem: async (run, id) => { calls.push(['full', run, id]); return pending ? read.promise : structuredClone(full); },
    hideNativeQueued: async (run, id) => {
      calls.push(['hide', run, id]); view.items = view.items.filter(it => it.id !== id); return structuredClone(view);
    },
    withdrawQueued: async (run, id) => {
      calls.push(['remove', run, id]); view.items = view.items.filter(it => it.id !== id); return structuredClone(view);
    },
    sendQueued: () => assert.fail('source history was sent'), editQueued: () => assert.fail('source history was edited'),
    clearQueue: () => assert.fail('source queue was cleared'), flushQueue: () => assert.fail('source queue was flushed'),
  };
  const openQueue = vm.runInNewContext(`${openSource}; openQueue`, {
    M, h, app, dialog: null, activeHostID: () => host, AbortController, apiFor: () => api,
    modal: opts => {
      const closed = deferred(), ctl = { opts, body: opts.body, close: () => { opts.onDispose?.(); closed.resolve(); } };
      modals.push(ctl);
      opts.init({ box: { querySelectorAll: () => [] }, close: ctl.close });
      return closed.promise;
    },
    bus: { on: (name, fn) => {
      if (!listeners.has(name)) listeners.set(name, new Set());
      listeners.get(name).add(fn); return () => listeners.get(name).delete(fn);
    } },
    deferRender: () => false, setQueued: (...args) => counts.push(args), agentName: run => run,
    toast() {}, toastError() {}, confirmDialog: async () => true, errorView: e => e.message,
    copyLater: async (promise, body) => { copies.push(body(await promise)); },
  });
  const root = openQueue('restored-run');
  await tick();
  const first = modals[0];
  const open = () => { button(first.body, '查看原交接记录').props.onclick(); return tick(); };
  const emit = name => { for (const fn of listeners.get(name) || []) fn(); };
  return {
    calls, copies, counts, modals, app, first, open, row: () => find(modals.at(-1).body, n => n.selector === 'li.dq-item.dq-native'),
    changeCurrent: fn => fn(current),
    resolve: change => { const value = structuredClone(full); change?.(value); read.resolve(value); },
    switchHost: () => { host = 'other-host'; emit('host'); },
    refresh: async ({ mutate = false } = {}) => {
      if (mutate && view.items[0]) view.items[0].updated = '2026-11-16T00:01:00Z';
      emit('agents'); await tick();
    },
    close: async () => { for (const ctl of modals) ctl.close(); await root; await tick(); },
  };
}

test('restored queue badge links to original read-only full text, outcome and category-specific removal', async t => {
  for (const outcome of ['accepted', 'unknown', 'pty-unknown']) await t.test(outcome, async () => {
    const f = await fixture(outcome);
    try {
      assert.match(f.first.body.textContent, /续接前交接 1 条 · original-run/);
      assert.deepEqual(f.counts, [['restored-run', 0, 1, '']]);
      assert.equal(f.calls.some(x => x[0] === 'full'), false, 'link has no second body snapshot');
      await f.open();
      const modal = f.modals.at(-1), row = f.row();
      assert.match(modal.opts.title, /原交接记录 · original-run/);
      assert.deepEqual(Array.from(modal.opts.buttons, x => x.label), ['关闭']);
      assert.equal(button(row, '编辑'), null);
      assert.equal(button(row, '重试'), null);
      assert.equal(find(row, n => n.selector.includes('send-now')), null);
      assert.equal(/private|unrelated-run|续接并送达|马上送达/.test(modal.body.textContent), false);
      assert.match(row.textContent, outcome === 'accepted' ? /Codex 已接收/ : /接收结果未知/);
      if (outcome === 'pty-unknown') {
        assert.match(row.textContent, /终端接收结果未知/);
        assert.equal(row.textContent.includes('Codex'), false);
        assert.equal(fullItem(outcome).item.native, undefined);
      }
      const details = find(row, n => n.selector === 'details');
      details.open = true;
      await details.props.ontoggle();
      assert.equal(find(row, n => n.selector === 'pre.dq-text').textContent, text);
      assert.match(row.textContent, outcome === 'pty-unknown' ? /original complete PTY warning/ : /original complete status/);
      await button(row, '复制全文').props.onclick();
      assert.deepEqual(f.copies, [text]);
      assert.deepEqual(f.calls.filter(x => x[0] === 'full'), [['full', 'original-run', 'original-item'], ['full', 'original-run', 'original-item']]);
      await button(row, '移除 Argo 记录').props.onclick();
      const removal = outcome === 'pty-unknown' ? 'remove' : 'hide';
      assert.deepEqual(f.calls.filter(x => ['hide', 'remove'].includes(x[0])), [[removal, 'original-run', 'original-item']]);
      assert.match(modal.body.textContent, /原交接记录已移除/);
      assert.deepEqual(f.counts, [['restored-run', 0, 1, '']], 'source modal never rewrites current-card ownership/counts');
    } finally { await f.close(); }
  });
});

test('source errors with zero history stay reachable and preserve current notice; recovery clears the warning', async () => {
  const warning = '部分续接前交接记录暂不可读，请修复来源后刷新';
  const f = await fixture('accepted', { changeCurrent: v => {
    v.nativeSources = []; v.nativeHistory = 0; v.nativeSourcesError = warning; v.notice = 'current queue notice';
  } });
  try {
    assert.match(f.first.body.textContent, /current queue notice/);
    assert.equal(find(f.first.body, n => n.props.role === 'alert').textContent, warning);
    assert.equal(f.first.body.textContent.includes('没有排队的消息'), false);
    assert.deepEqual(f.counts, [['restored-run', 0, 0, warning]]);
    f.changeCurrent(v => { v.nativeSourcesError = ''; });
    await f.refresh();
    assert.equal(find(f.first.body, n => n.props.role === 'alert'), null);
    assert.deepEqual(f.counts.at(-1), ['restored-run', 0, 0, '']);
  } finally { await f.close(); }
});

test('a source warning does not remove readable source links', async () => {
  const f = await fixture('accepted', { changeCurrent: v => { v.nativeSourcesError = 'source unavailable'; } });
  try {
    assert.equal(find(f.first.body, n => n.props.role === 'alert').textContent, 'source unavailable');
    assert.ok(button(f.first.body, '查看原交接记录'));
    await f.open();
    assert.ok(f.row());
  } finally { await f.close(); }
});

test('source view excludes other targets, pending/scheduled items and recursive references', () => {
  for (const outcome of ['unknown', 'pty-unknown']) {
    const filtered = M.nativeSourceView(sourceQueue(outcome), ref, 'ws-one');
    assert.deepEqual(filtered.items.map(it => it.id), ['original-item']);
    assert.deepEqual(M.queueCounts(filtered, true), { pending: 0, history: 1 });
    assert.equal(filtered.pending, 0);
    assert.equal(filtered.nativeHistory, 1);
    assert.deepEqual(filtered.later, []);
    assert.deepEqual(filtered.nativeSources, []);
  }
  for (const change of [v => { v.run = 'other-run'; }, v => { v.ws = 'other-ws'; }, v => { v.identity = { ...oldTarget, run: 'other-run' }; }]) {
    const view = sourceQueue('unknown'); change(view);
    assert.equal(M.nativeSourceView(view, ref, 'ws-one'), null);
  }
  assert.equal(M.nativeSourceView(sourceQueue('unknown'), { ...ref, target: { ...oldTarget, run: 'other-run' } }, 'ws-one'), null);
});

test('source response with another workspace or run has no text or action row', async t => {
  for (const changeView of [v => { v.ws = 'other-ws'; }, v => { v.run = 'other-run'; }]) await t.test(String(changeView), async () => {
    const f = await fixture('unknown', { changeView });
    try {
      await f.open();
      assert.equal(f.row(), null);
      assert.match(f.modals.at(-1).body.textContent, /来源已变化/);
      assert.equal(f.calls.some(x => x[0] === 'full' || x[0] === 'hide'), false);
    } finally { await f.close(); }
  });
});

test('source full reads keep existing host/workspace/target/generation guards', async t => {
  for (const outcome of ['unknown', 'pty-unknown']) for (const name of ['host', 'workspace', 'refresh', 'target', 'run']) await t.test(`${outcome}/${name}`, async () => {
    const f = await fixture(outcome, { pending: true });
    try {
      await f.open();
      const row = f.row(), copying = button(row, '复制全文').props.onclick();
      let change;
      if (name === 'host') f.switchHost();
      if (name === 'workspace') f.app.wsId = 'other-ws';
      if (name === 'refresh') await f.refresh({ mutate: true });
      if (name === 'target') change = full => { full.item.target.session = 'other-thread'; };
      if (name === 'run') change = full => { full.run = 'restored-run'; };
      f.resolve(change);
      await copying;
      assert.deepEqual(f.copies, []);
      assert.equal(f.calls.some(x => x[0] === 'hide' || x[0] === 'remove'), false);
    } finally { await f.close(); }
  });
});
