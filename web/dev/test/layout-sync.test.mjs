// FT28-03 沿用另一台 Mac 的布局: what crosses, when it is offered, how it is
// applied, and how this Mac's copy reaches loomd.
import test from 'node:test';
import assert from 'node:assert/strict';
import { syncLayout, pickOffer, applySyncLayout, createLayoutPublisher } from '../../js/layout-sync-model.js';

const T = (id) => ({ k: 'terminal', id });
const B = (id) => ({ k: 'browser', id });
const S = (a, b, d = 'h') => ({ d, r: 0.5, a, b });
const tab = (id, tree) => ({ id, tree, focus: tree.k ? `${tree.k}:${tree.id}` : undefined });
const ui = (contexts, extra = {}) => ({ ctx: Object.keys(contexts)[0] || null, contexts, ...extra });
const ctx = (...tabs) => ({ tabs, active: tabs[0]?.id || null, lastRoot: '/w/a' });

test('only tabs, splits and terminal/Agent references cross; this Mac\'s panes and fields stay', () => {
  const local = ui({
    'root:/w/a': ctx(
      tab('t1', S(T('1'), S(B('b1'), { k: 'agent-session', id: 'r1@s', run: 'r1', view: 's', extra: 'x' }), 'v')),
      tab('t2', B('b2')), // browser only: nothing of it crosses
      tab('t3', S(T('1'), T('3'))), // terminal 1 is already in t1
      tab('t4', { k: 'phone', id: 'p' }),
    ),
    'root:/w/b': ctx(tab('x', { k: 'log', id: 'q' })),
  }, { sizes: { sidebar: 300 }, editorTabs: { tabs: [] }, browser: { b1: { url: 'https://example.com' } }, codeHidden: true });
  assert.deepEqual(syncLayout(local), {
    ctx: 'root:/w/a',
    contexts: { 'root:/w/a': { tabs: [{ id: 't1', tree: { d: 'v', r: 0.5, a: T('1'), b: { k: 'agent-session', id: 'r1@s', run: 'r1', view: 's' } }, focus: 'terminal:1' }], active: 't1' } },
  });
});

test('another device\'s copy is rebuilt through the whitelist (hostile shapes are dropped)', () => {
  const deep = (n) => (n ? S(deep(n - 1), T('d' + n)) : T('leaf'));
  const raw = {
    ctx: 'nope',
    contexts: {
      'root:/w/a': { tabs: [
        { id: 'ok', tree: { d: 'x', r: 7, a: T('1'), b: T('2') }, focus: 'terminal:9' },
        { id: 'bad\u0007id', tree: T('3') },
        { id: 'ctl', tree: T('4\n') },
        { id: 'deep', tree: deep(40) },
        { id: 'ok', tree: T('5') }, // duplicate tab id
        'not a tab',
      ], active: 'missing' },
      '__proto__': { tabs: [tab('p', T('6'))] },
    },
    sizes: { code: 9 },
  };
  const got = syncLayout(raw);
  const [ok, deepTab, ...rest] = got.contexts['root:/w/a'].tabs;
  assert.deepEqual(ok, { id: 'ok', tree: { d: 'h', r: 0.5, a: T('1'), b: T('2') }, focus: 'terminal:1' });
  const depth = (n) => (n.k ? 0 : 1 + Math.max(depth(n.a), depth(n.b)));
  assert.ok(deepTab.id === 'deep' && depth(deepTab.tree) <= 25, 'a too deep tree is cut, not followed');
  assert.deepEqual(rest, []);
  assert.equal(got.contexts['root:/w/a'].active, 'ok');
  assert.equal(got.ctx, null);
  assert.equal(Object.getPrototypeOf(got.contexts), Object.prototype);
  assert.equal(syncLayout('x'), null);
});

test('an offer needs a newer copy from another device with a live terminal and another arrangement, once', () => {
  const mine = ui({ 'root:/w/a': ctx(tab('t1', T('1'))) });
  const theirs = ui({ 'root:/w/a': ctx(tab('t1', S(T('1'), T('2'))), tab('t3', T('3'))) });
  const live = new Set(['1', '2', '3']);
  const base = { self: 'mac-b', since: 500, offered: '', live, ui: mine };
  const dev = (device, savedAt, layout = theirs) => ({ device, savedAt, layout });
  for (const [name, args, want] of [
    ['newer, different', { devices: [dev('mac-a', 900)] }, { device: 'mac-a', savedAt: 900, alive: 3, total: 3 }],
    ['newest other wins', { devices: [dev('mac-a', 900), dev('mac-c', 950)] }, { device: 'mac-c', savedAt: 950, alive: 3, total: 3 }],
    ['older than this Mac\'s local save', { devices: [dev('mac-a', 400)] }, null],
    ['own copy is the reference when present', { devices: [dev('mac-a', 900), dev('mac-b', 1000, mine)] }, null],
    ['own copy older than the other', { since: 5000, devices: [dev('mac-a', 900), dev('mac-b', 800, mine)] }, { device: 'mac-a', savedAt: 900, alive: 3, total: 3 }],
    ['already offered', { offered: 'mac-a@900', devices: [dev('mac-a', 900)] }, null],
    ['a later save of it is offered again', { offered: 'mac-a@900', devices: [dev('mac-a', 901)] }, { device: 'mac-a', savedAt: 901, alive: 3, total: 3 }],
    // An Agent leaf alone would differ from this Mac's layout; without a live terminal it is not offered.
    ['no terminal of it is alive', { live: new Set(['9']), devices: [dev('mac-a', 900, ui({ 'root:/w/a': ctx(tab('t1', S(T('1'), { k: 'agent-session', id: 'r@s' }))) }))] }, null],
    ['some are gone', { live: new Set(['1', '3']), devices: [dev('mac-a', 900)] }, { device: 'mac-a', savedAt: 900, alive: 2, total: 3 }],
    ['same arrangement once the gone ones are left out', { live: new Set(['1']), devices: [dev('mac-a', 900, ui({ 'root:/w/a': ctx(tab('t1', S(T('1'), T('9')))) }))] }, null],
    ['only focus differs', { devices: [dev('mac-a', 900, ui({ 'root:/w/a': { tabs: [{ id: 't1', tree: T('1'), focus: 'terminal:1' }], active: 't1' } }))] }, null],
  ]) {
    const got = pickOffer({ ...base, ...args });
    assert.deepEqual(got && { device: got.device, savedAt: got.savedAt, alive: got.alive, total: got.total }, want, name);
  }
});

test('applying uses the terminals alive at the click, keeps local panes and this Mac\'s fields', () => {
  const local = ui({
    'root:/w/a': ctx(tab('t1', S(T('1'), B('b1'))), tab('t9', T('9'))),
    'root:/w/b': ctx(tab('k', T('7'))),
  }, { sizes: { sidebar: 300 }, browser: { b1: { url: 'https://example.com' } } });
  const offer = syncLayout(ui({ 'root:/w/a': { tabs: [tab('t1', S(T('1'), T('2'))), tab('t3', T('3'))], active: 't3' } }));
  // Terminal 3 ended between the offer and the click.
  const { ui: out, skipped } = applySyncLayout(local, offer, new Set(['1', '2', '7', '9']));
  assert.equal(skipped, 1);
  assert.deepEqual(out.contexts['root:/w/a'].tabs.map((t) => [t.id, t.tree]), [
    ['t1', S(T('1'), T('2'))],
    ['t1-local', B('b1')], // the browser pane keeps its own tab
  ]);
  assert.equal(out.contexts['root:/w/a'].active, 't1');
  assert.equal(out.contexts['root:/w/a'].lastRoot, '/w/a');
  assert.deepEqual(out.contexts['root:/w/b'], local.contexts['root:/w/b']);
  assert.deepEqual([out.sizes, out.browser], [local.sizes, local.browser]);
});

function harness({ send = null } = {}) {
  const calls = [], timers = [];
  let fail = null, clock = 1000;
  const p = createLayoutPublisher({
    put: async (ws, savedAt, layout) => {
      assert.equal(typeof ws, 'string');
      assert.ok(Number.isInteger(savedAt) && savedAt > 0, `savedAt ${savedAt}`);
      assert.ok(layout && typeof layout.contexts === 'object', 'layout is a sync layout');
      calls.push({ ws, savedAt, tabs: Object.values(layout.contexts).flatMap((c) => c.tabs.map((t) => t.id)) });
      if (send) await send(calls.at(-1));
      if (fail) throw fail;
      return { stored: true };
    },
    now: () => clock,
    schedule: (fn, ms) => { timers.push({ fn, ms }); return timers.length; },
    cancel: (id) => { if (id) timers[id - 1].fn = null; },
  });
  const fire = async () => {
    const live = timers.filter((t) => t.fn);
    for (const t of live) { const fn = t.fn; t.fn = null; fn(); }
    await new Promise((r) => setImmediate(r));
    return live.map((t) => t.ms);
  };
  return { p, calls, fire, setFail: (e) => { fail = e; }, tick: (ms) => { clock += ms; } };
}
const L = (...ids) => syncLayout(ui({ 'root:/w/a': ctx(...ids.map((id) => tab(id, T(id)))) }));
const settled = () => new Promise(resolve => setImmediate(resolve));
function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}

async function syncHarness(t) {
  const previous = new Map(['fetch', 'window', 'document', 'localStorage'].map(name => [name, Object.getOwnPropertyDescriptor(globalThis, name)]));
  const data = new Map();
  const storage = { get length() { return data.size; }, key: i => [...data.keys()][i] ?? null,
    getItem: k => data.get(k) ?? null, setItem: (k, v) => data.set(k, String(v)), removeItem: k => data.delete(k) };
  globalThis.localStorage = storage;
  globalThis.window = { loomNative: { hostID: 'host-a' }, localStorage: storage, addEventListener() {} };
  globalThis.document = { addEventListener() {}, documentElement: { dataset: {} } };
  const host = await import('../../js/host-client.js');
  host.setPageHost('host-a');
  host.setHostDirectory([{ id: 'host-a', kind: 'local' }, { id: 'host-b', kind: 'remote' }]);
  host.setActiveHost('host-a');
  const sync = await import('../../js/layout-sync.js');
  t.after(() => {
    host.setActiveHost('host-a');
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(globalThis, name, descriptor);
      else delete globalThis[name];
    }
  });
  return { host, sync };
}

test('returning to the baseline cancels a change only before its PUT starts', async () => {
  const { p, calls, fire } = harness();
  p.baseline('w1', L('argo', 'preview'));
  p.saved('w1', L('preview', 'argo'));
  assert.equal(p.saved('w1', L('argo', 'preview')), false);
  assert.deepEqual(await fire(), []);
  assert.deepEqual(calls, []);
  assert.equal(p.pending('w1'), null);
});

test('returning to the baseline during a PUT keeps the final save after success or failure', async t => {
  for (const fails of [false, true]) await t.test(fails ? 'transient failure' : 'success', async () => {
    const reply = deferred();
    let first = true;
    const { p, calls, fire, tick } = harness({ send: () => {
      if (!first) return;
      first = false;
      return reply.promise;
    } });
    p.baseline('w1', L('argo', 'preview'));
    p.saved('w1', L('preview', 'argo'));
    await fire();
    tick(1);
    assert.equal(p.saved('w1', L('argo', 'preview')), true);
    await fire();
    assert.equal(calls.length, 1, 'no second PUT while the first is in flight');
    if (fails) reply.reject(Object.assign(new Error('temporary'), { status: 500 }));
    else reply.resolve();
    await settled();
    await fire();
    assert.deepEqual(calls.map(c => c.tabs), [['preview', 'argo'], ['argo', 'preview']]);
    assert.deepEqual(calls.map(c => c.savedAt), [1000, 1001]);
    assert.equal(p.pending('w1'), null);
    assert.equal(p.saved('w1', L('argo', 'preview')), false);
    assert.deepEqual(await fire(), []);
  });
});

test('A to B to C stays serial when C becomes due before B answers', async () => {
  const reply = deferred();
  const { p, calls, fire, tick } = harness({ send: () => calls.length === 1 ? reply.promise : undefined });
  p.baseline('w1', L('argo', 'preview', 'third'));
  p.saved('w1', L('preview', 'third', 'argo'));
  await fire();
  tick(1);
  p.saved('w1', L('third', 'argo', 'preview'));
  await fire();
  assert.equal(calls.length, 1);
  reply.resolve();
  await settled();
  await fire();
  assert.deepEqual(calls.map(c => c.tabs), [['preview', 'third', 'argo'], ['third', 'argo', 'preview']]);
  assert.equal(p.pending('w1'), null);
});

test('this Mac\'s copy: nothing before the open check, then changed arrangements only, debounced', async () => {
  const { p, calls, fire, tick } = harness();
  assert.equal(p.saved('w1', L('1')), false); // the reconcile save before the check
  p.baseline('w1', L('1'));
  assert.equal(p.saved('w1', L('1')), false); // same arrangement
  p.saved('w1', L('1', '2'));
  tick(5);
  p.saved('w1', L('1', '2', '3'));
  assert.deepEqual(await fire(), [2000]);
  assert.deepEqual(calls, [{ ws: 'w1', savedAt: 1005, tabs: ['1', '2', '3'] }]);
  assert.equal(p.pending('w1'), null);
  assert.equal(p.saved('w1', L('1', '2', '3')), false);
});

test('a clock rollback and two edits in one tick preserve device-local order', async () => {
  const { p, calls, fire, tick } = harness();
  p.baseline('a', L('1'), 8000);
  p.baseline('b', L('1'));
  p.saved('a', L('1', '2'));
  p.saved('b', L('1', '2'));
  await fire();
  tick(-200);
  p.saved('a', L('3'));
  await fire();
  p.saved('a', L('4'));
  await fire();
  assert.deepEqual(calls.map(c => [c.ws, c.savedAt]), [['a', 8001], ['b', 1000], ['a', 8002], ['a', 8003]]);
});

test('a stale PUT stays rejected, the next user edit can save after the server timestamp', async () => {
  const sent = [];
  const p = createLayoutPublisher({
    now: () => 130,
    put: async (id, at) => { sent.push(at); return { stored: false, savedAt: 520 }; },
  });
  p.baseline('a', L('a'));
  p.saved('a', L('b'));
  p.flush();
  await settled();
  assert.equal(p.pending('a'), null);
  assert.equal(p.saved('a', L('b')), false);
  p.saved('a', L('c'));
  p.flush();
  await settled();
  assert.deepEqual(sent, [130, 521]);
});

test('a failed send is retried with the same time and leaves nothing pending; a refusal stops it', async () => {
  const { p, calls, fire, setFail, tick } = harness();
  p.baseline('w1', L('1'));
  setFail(Object.assign(new Error('写入失败'), { status: 500 }));
  p.saved('w1', L('1', '2'));
  await fire();
  assert.equal(p.pending('w1')?.savedAt, 1000);
  setFail(null);
  tick(20000);
  assert.deepEqual(await fire(), [15000]);
  assert.deepEqual(calls.map((c) => c.savedAt), [1000, 1000]);
  assert.equal(p.pending('w1'), null);

  setFail(Object.assign(new Error('x'), { status: 404 }));
  p.saved('w1', L('1'));
  await fire();
  assert.deepEqual(await fire(), []); // no retry after 404
  setFail(null);
  assert.equal(p.saved('w1', L('5')), false);
});

test('an undone apply is not published, whether or not the apply was sent', async () => {
  const { p, calls, fire } = harness();
  p.baseline('w1', L('1'));
  p.saved('w1', L('2')); // the apply
  p.rebase('w1'); // undone before it was sent
  assert.equal(p.saved('w1', L('1')), false);
  assert.deepEqual(await fire(), []);
  assert.deepEqual(calls, []);
  p.saved('w1', L('3')); // a second apply, sent this time
  await fire();
  p.rebase('w1');
  assert.equal(p.saved('w1', L('1')), false, 'the undo\'s own save becomes the baseline');
  assert.deepEqual(await fire(), []);
  assert.deepEqual(calls.map((c) => c.tabs), [['3']]);
  p.saved('w1', L('1', '4')); // a real change afterwards is sent
  await fire();
  assert.equal(calls.length, 2);
});

test('a late PUT reply cannot replace the baseline established by undo', async t => {
  for (const replyBeforeSave of [false, true]) await t.test(replyBeforeSave ? 'reply before undo save' : 'reply after undo save', async () => {
    const reply = deferred();
    const { p, calls, fire } = harness({ send: () => calls.length === 1 ? reply.promise : undefined });
    p.baseline('w1', L('argo', 'preview'));
    p.saved('w1', L('preview', 'argo'));
    await fire();
    assert.equal(calls.length, 1, 'the apply PUT is in flight');
    p.rebase('w1');
    if (!replyBeforeSave) assert.equal(p.saved('w1', L('argo', 'preview')), false);
    reply.resolve();
    await settled();
    if (replyBeforeSave) assert.equal(p.saved('w1', L('argo', 'preview')), false);
    assert.equal(p.saved('w1', L('argo', 'preview')), false, 'an unchanged undo must stay the baseline after the old reply');
    await fire();
    assert.equal(calls.length, 1, 'switch/flush must not publish an undone apply');
    p.saved('w1', L('argo', 'preview', 'third'));
    await fire();
    assert.deepEqual(calls.map(c => c.tabs), [['preview', 'argo'], ['argo', 'preview', 'third']]);
  });
});

test('a genuine edit after undo stays queued behind the old PUT on success or transient failure', async t => {
  for (const fails of [false, true]) await t.test(fails ? 'transient failure' : 'success', async () => {
    const reply = deferred();
    const { p, calls, fire, tick } = harness({ send: () => calls.length === 1 ? reply.promise : undefined });
    p.baseline('w1', L('argo', 'preview'));
    p.saved('w1', L('preview', 'argo'));
    await fire();
    p.rebase('w1');
    assert.equal(p.saved('w1', L('argo', 'preview')), false);
    tick(1);
    p.saved('w1', L('argo', 'preview', 'third'));
    await fire();
    assert.equal(calls.length, 1, 'the new generation still waits for the in-flight PUT');
    if (fails) reply.reject(Object.assign(new Error('temporary'), { status: 500 }));
    else reply.resolve();
    await settled();
    await fire();
    assert.deepEqual(calls.map(c => c.tabs), [['preview', 'argo'], ['argo', 'preview', 'third']]);
    assert.deepEqual(calls.map(c => c.savedAt), [1000, 1001]);
    assert.equal(p.pending('w1'), null);
    assert.equal(p.saved('w1', L('argo', 'preview', 'third')), false);
    assert.deepEqual(await fire(), []);
  });
});

test('the first copy of this Mac is sent with its last local save time; flush sends pending at once', async () => {
  const { p, calls, fire } = harness();
  p.baseline('w1', L('1'));
  p.seed('w1', L('1'), 700);
  await fire();
  assert.deepEqual(calls, [{ ws: 'w1', savedAt: 700, tabs: ['1'] }]);
  p.seed('w2', L('1'), 0); // never saved here: nothing to send
  p.saved('w1', L('1', '2'));
  p.flush();
  await new Promise((r) => setImmediate(r));
  assert.equal(calls.length, 2);
  assert.deepEqual(await fire(), []);
});

test('layout requests, offer dedupe and pending saves stay with their source host', async t => {
  const { host, sync } = await syncHarness(t), calls = [];
  let release;
  const delayed = new Promise((resolve) => { release = resolve; });
  let hold = true, failA = false;
  globalThis.fetch = async (url, init) => {
    calls.push({ url, method: init.method });
    if (failA && init.method === 'PUT' && url === '/api/workspaces/same-ws/layouts/host-a') return new Response('{}', { status: 404 });
    if (init.method === 'GET' && hold) { hold = false; await delayed; }
    const body = init.method === 'GET' ? { devices: [{ device: 'mac-other', savedAt: 900, layout: L('shared', 'other') }] } : { stored: true };
    return new Response(JSON.stringify(body), { status: 200, headers: { 'content-type': 'application/json' } });
  };
  const mine = () => ui({ 'root:/w/a': ctx(tab('shared', T('shared'))) });
  const args = { wsId: 'same-ws', since: 1, ui: mine, live: () => new Set(['shared', 'other']) };
  const first = sync.checkLayoutOffer({ ...args, hostID: 'host-a', isCurrent: () => host.activeHostID() === 'host-a' });
  host.setActiveHost('host-b');
  release();
  assert.equal(await first, null, 'a delayed A offer cannot read B layout or mark A offered');
  const b = await sync.checkLayoutOffer({ ...args, hostID: 'host-b', isCurrent: () => host.activeHostID() === 'host-b' });
  assert.equal(b?.device, 'mac-other', 'same workspace ID on B has its own offer check');
  host.setActiveHost('host-a');
  const a = await sync.checkLayoutOffer({ ...args, hostID: 'host-a', isCurrent: () => host.activeHostID() === 'host-a' });
  assert.equal(a?.device, 'mac-other', 'A retains its own offer despite B seeing the same device/version');
  host.setActiveHost('host-b');
  host.setActiveHost('host-a');
  const checks = calls.filter((c) => c.method === 'GET').length;
  assert.equal(await sync.checkLayoutOffer({ ...args, hostID: 'host-a', isCurrent: () => host.activeHostID() === 'host-a' }), null);
  assert.equal(calls.filter((c) => c.method === 'GET').length, checks, 'a completed check remains once per host/workspace session');
  await new Promise((resolve) => setTimeout(resolve, 20)); // finish each host's initial seed
  const beforeSave = calls.length;
  sync.layoutSaved('host-a', 'same-ws', ui({ 'root:/w/a': ctx(tab('changed', T('shared'))) }));
  host.setActiveHost('host-b');
  sync.flushLayoutSync();
  await new Promise((resolve) => setTimeout(resolve, 20));
  const puts = calls.slice(beforeSave).filter((c) => c.method === 'PUT').map((c) => c.url);
  assert.deepEqual(puts, ['/api/workspaces/same-ws/layouts/host-a'], 'A delayed save uses A even while B is active');
  assert.ok(calls.some((c) => c.method === 'GET' && c.url === '/api/hosts/host-b/workspaces/same-ws/layouts'));
  const beforeUndo = calls.length;
  sync.layoutSaved('host-a', 'same-ws', ui({ 'root:/w/a': ctx(tab('a-next', T('shared'))) }));
  sync.layoutSaved('host-b', 'same-ws', ui({ 'root:/w/a': ctx(tab('b-next', T('shared'))) }));
  sync.rebaseLayoutSync('host-a', 'same-ws');
  sync.flushLayoutSync();
  await new Promise((resolve) => setTimeout(resolve, 20));
  assert.deepEqual(calls.slice(beforeUndo).filter((c) => c.method === 'PUT').map((c) => c.url),
    ['/api/hosts/host-b/workspaces/same-ws/layouts/host-a'], 'undo on A cannot cancel B pending layout');
  sync.layoutSaved('host-a', 'same-ws', ui({ 'root:/w/a': ctx(tab('baseline', T('shared'))) }));
  failA = true;
  sync.layoutSaved('host-a', 'same-ws', ui({ 'root:/w/a': ctx(tab('fail', T('shared'))) }));
  sync.flushLayoutSync();
  await new Promise((resolve) => setTimeout(resolve, 20));
  const afterRefusal = calls.length;
  sync.layoutSaved('host-b', 'same-ws', ui({ 'root:/w/a': ctx(tab('b-again', T('shared'))) }));
  sync.flushLayoutSync();
  await new Promise((resolve) => setTimeout(resolve, 20));
  assert.deepEqual(calls.slice(afterRefusal).filter((c) => c.method === 'PUT').map((c) => c.url),
    ['/api/hosts/host-b/workspaces/same-ws/layouts/host-a'], 'A 404 cannot stop B publishing');
});

test('an initial layout check keeps edits, seeds missing copies, and leaves reconciliation unversioned', async t => {
  const { sync } = await syncHarness(t);
  for (const scenario of [
    { name: 'own-copy-edited', own: true, edited: true },
    { name: 'missing-copy-edited', own: false, edited: true },
    { name: 'own-copy-unchanged', own: true, edited: false },
    { name: 'missing-copy-unchanged', own: false, edited: false },
    { name: 'missing-copy-never-saved', own: false, edited: false, since: 0 },
    { name: 'failed-read-edited', own: true, edited: true, failed: true },
  ]) await t.test(scenario.name, async () => {
    const read = deferred(), calls = [], wsId = 'open-' + scenario.name;
    const local = ui({ 'root:/w/a': ctx(tab('argo', T('argo')), tab('preview', T('preview'))) }, { sizes: { sidebar: 300 } });
    const original = syncLayout(local), since = scenario.since ?? 700;
    globalThis.fetch = async (url, init) => {
      calls.push({ url, method: init.method, body: init.body && JSON.parse(init.body) });
      if (init.method === 'GET') {
        await read.promise;
        return new Response(JSON.stringify({ devices: scenario.own ? [{ device: 'host-a', savedAt: 700, layout: original }] : [] }), { status: scenario.failed ? 500 : 200 });
      }
      return new Response(JSON.stringify({ stored: true }));
    };
    const check = sync.checkLayoutOffer({ hostID: 'host-a', wsId, since, ui: () => local, live: () => new Set(['argo', 'preview']) });
    if (scenario.edited) local.contexts['root:/w/a'].tabs.reverse();
    else {
      local.contexts['root:/w/a'].active = 'preview';
      local.sizes.sidebar = 350;
    }
    sync.layoutSaved('host-a', wsId, local);
    read.resolve();
    await check;
    sync.flushLayoutSync();
    await settled();
    const puts = calls.filter(c => c.method === 'PUT');
    const wanted = scenario.edited || !scenario.own && since > 0 ? 1 : 0;
    assert.equal(puts.length, wanted);
    if (wanted) {
      assert.equal(puts[0].url, `/api/workspaces/${wsId}/layouts/host-a`);
      assert.deepEqual(puts[0].body.layout, syncLayout(local));
      if (scenario.edited) assert.ok(puts[0].body.savedAt > since, 'the edit gets a new version');
      else assert.equal(puts[0].body.savedAt, since, 'reconciliation seeds only the previous local version');
    }
    sync.layoutSaved('host-a', wsId, local);
    sync.flushLayoutSync();
    await settled();
    assert.equal(calls.filter(c => c.method === 'PUT').length, wanted, 'the save settled without a duplicate');
  });
});

test('a delayed initial check cannot read or publish a different host or workspace', async t => {
  const { host, sync } = await syncHarness(t);
  for (const scope of ['host', 'workspace']) await t.test(scope, async () => {
    host.setActiveHost('host-a');
    const read = deferred(), calls = [], wsId = 'late-' + scope;
    let currentWS = wsId, reads = 0;
    const local = L('argo', 'preview');
    globalThis.fetch = async (url, init) => {
      calls.push({ url, method: init.method });
      await read.promise;
      return new Response(JSON.stringify({ devices: [] }));
    };
    const check = sync.checkLayoutOffer({ hostID: 'host-a', wsId, since: 700, ui: () => {
      assert.equal(host.activeHostID(), 'host-a');
      assert.equal(currentWS, wsId);
      reads++;
      return local;
    }, live: () => new Set(['argo', 'preview']), isCurrent: () => host.activeHostID() === 'host-a' && currentWS === wsId });
    if (scope === 'host') host.setActiveHost('host-b');
    else currentWS = 'other-ws';
    read.resolve();
    assert.equal(await check, null);
    sync.flushLayoutSync();
    await settled();
    assert.equal(reads, 1, 'only the opening snapshot was read');
    assert.deepEqual(calls.map(c => c.method), ['GET']);
  });
});

test('a newer opening of the same scope owns the delayed check and final save', async t => {
  const { sync } = await syncHarness(t);
  const read = deferred(), calls = [], wsId = 'reopened-layout';
  let generation = 1, local = L('argo', 'preview', 'third');
  globalThis.fetch = async (url, init) => {
    calls.push({ url, method: init.method, body: init.body && JSON.parse(init.body) });
    if (init.method === 'GET') {
      await read.promise;
      return new Response(JSON.stringify({ devices: [{ device: 'host-a', savedAt: 700, layout: L('argo', 'preview', 'third') }] }));
    }
    return new Response(JSON.stringify({ stored: true }));
  };
  const check = opening => sync.checkLayoutOffer({ hostID: 'host-a', wsId, since: 700,
    ui: () => { assert.equal(generation, opening); return local; },
    live: () => new Set(['argo', 'preview', 'third']), isCurrent: () => generation === opening });
  const old = check(1);
  generation = 2;
  local = L('preview', 'third', 'argo');
  const current = check(2);
  local = L('third', 'argo', 'preview');
  sync.layoutSaved('host-a', wsId, local);
  read.resolve();
  assert.equal(await old, null);
  await current;
  sync.flushLayoutSync();
  await settled();
  const puts = calls.filter(c => c.method === 'PUT');
  assert.equal(puts.length, 1);
  assert.equal(puts[0].url, `/api/workspaces/${wsId}/layouts/host-a`);
  assert.deepEqual(puts[0].body.layout, local);
  sync.layoutSaved('host-a', wsId, local);
  sync.flushLayoutSync();
  await settled();
  assert.equal(calls.filter(c => c.method === 'PUT').length, 1);
});

test('saves that finish in reverse order after a scope switch keep their source layouts', async t => {
  const { host, sync } = await syncHarness(t), calls = [], remote = new Map();
  const replies = [deferred(), deferred()];
  globalThis.fetch = async (url, init) => {
    if (init.method === 'GET') return new Response(JSON.stringify({ devices: [{ device: 'host-a', savedAt: 700 }] }));
    const call = { url, body: JSON.parse(init.body) }, index = calls.push(call) - 1;
    await replies[index].promise;
    remote.set(url, call.body.layout);
    return new Response(JSON.stringify({ stored: true }));
  };
  const open = (hostID, wsId, layout) => sync.checkLayoutOffer({ hostID, wsId, since: 700,
    ui: () => layout, live: () => new Set(['argo', 'preview', 'third']) });
  await open('host-a', 'async-a', L('argo', 'preview'));
  const a = L('preview', 'argo');
  sync.layoutSaved('host-a', 'async-a', a);
  sync.flushLayoutSync();
  await settled();
  host.setActiveHost('host-b');
  await open('host-b', 'async-b', L('preview', 'third'));
  const b = L('third', 'preview');
  sync.layoutSaved('host-b', 'async-b', b);
  sync.flushLayoutSync();
  await settled();
  assert.deepEqual(calls.map(c => c.url), ['/api/workspaces/async-a/layouts/host-a', '/api/hosts/host-b/workspaces/async-b/layouts/host-a']);
  replies[1].resolve();
  await settled();
  assert.deepEqual(remote.get(calls[1].url), b);
  assert.equal(remote.has(calls[0].url), false);
  replies[0].resolve();
  await settled();
  assert.deepEqual(remote.get(calls[0].url), a);
  assert.deepEqual(remote.get(calls[1].url), b);
  sync.layoutSaved('host-a', 'async-a', a);
  sync.layoutSaved('host-b', 'async-b', b);
  sync.flushLayoutSync();
  await settled();
  assert.equal(calls.length, 2, 'both final saves settled');
});

test('undo then switch preserves local/native identities without republishing after a late HTTP reply', async t => {
  const { host, sync } = await syncHarness(t), calls = [], posts = [], remote = new Map();
  const reply = deferred(), wsId = 'undo-switch', ctxId = 'root:/w/a';
  const urlA = `/api/workspaces/${wsId}/layouts/host-a`;
  const urlB = `/api/hosts/host-b/workspaces/${wsId}/layouts/host-a`;
  window.webkit = { messageHandlers: { loom: { postMessage: m => posts.push(structuredClone(m)) } } };
  window.loom = { shell: { caps: ['layout.patch'] } };
  globalThis.fetch = async (url, init) => {
    if (init.method === 'GET') return new Response(JSON.stringify({ devices: [{ device: 'host-a', savedAt: 700 }] }));
    const body = JSON.parse(init.body);
    calls.push({ url, body });
    if (url === urlA && calls.length === 1) await reply.promise;
    remote.set(url, body.layout);
    return new Response(JSON.stringify({ stored: true, savedAt: body.savedAt }));
  };
  const state = await import('../../js/state.js?layout-undo-switch');
  const { hydrateNativeLayout } = await import('../../js/native-layout.js');
  const { makeNativeLayout } = await import('../../js/layout-model.js');
  const { LAYOUT_WS, storageSlot } = await import('../../js/host-storage.js');
  const original = ui({ [ctxId]: ctx(tab('pair', S(T('shared'), { k: 'agent-session', id: 'shared', run: 'run-a', view: 'view-a' })), tab('local', B('browser-a'))) });
  const applied = ui({ [ctxId]: ctx(tab('pair', S({ k: 'agent-session', id: 'shared', run: 'run-a', view: 'view-a' }, T('shared'), 'v'))) });
  const b = ui({ [ctxId]: ctx(tab('pair', S(T('shared'), { k: 'agent-session', id: 'shared', run: 'run-b', view: 'view-b' }, 'v'))) });
  for (const layout of [original, applied, b]) layout.contexts[ctxId].tabs[0].focus = 'terminal:shared';
  const open = () => sync.checkLayoutOffer({ hostID: host.activeHostID(), wsId, since: 700,
    ui: () => state.app.ui, live: () => new Set(['shared']) });
  const local = h => JSON.parse(localStorage.getItem(storageSlot(LAYOUT_WS, h, wsId)));
  const native = h => posts.filter(m => m.type === 'layoutSave' && m.hostID === h).at(-1).snapshot.workspaces[wsId].ui;
  state.app.wsId = wsId;
  state.app.ui = structuredClone(original);
  assert.equal(state.saveUiNow(), true);
  await open();
  state.app.ui = applySyncLayout(state.app.ui, syncLayout(applied), new Set(['shared'])).ui;
  state.saveUi();
  assert.equal(window.__loomFlushLayout('apply'), true);
  await settled();
  assert.equal(calls.length, 1);
  assert.deepEqual(calls[0].body.layout, syncLayout(applied));

  sync.rebaseLayoutSync('host-a', wsId);
  state.app.ui = structuredClone(original);
  assert.equal(state.saveUiNow(), true);
  host.setActiveHost('host-b');
  state.app.ui = structuredClone(b);
  assert.equal(state.saveUiNow(), true);
  await open();
  state.app.ui.contexts[ctxId].tabs[0].tree.r = 0.7;
  const editedB = structuredClone(state.app.ui);
  assert.equal(window.__loomFlushLayout('host-b'), true);
  await settled();
  assert.deepEqual(calls.map(c => c.url), [urlA, urlB]);
  assert.deepEqual(remote.get(urlB), syncLayout(editedB));
  reply.resolve();
  await settled();
  assert.deepEqual(state.app.ui, editedB, 'the A reply does not change the focused B layout');
  for (const [h, expected] of [['host-a', original], ['host-b', editedB]]) {
    assert.deepEqual(local(h).contexts, expected.contexts, h + ' local host/ws/leaf identity');
    assert.deepEqual(native(h).contexts, expected.contexts, h + ' native message host/ws/leaf identity');
  }

  window.loomNative.hostLayouts = { 'host-a': makeNativeLayout({ hostID: 'host-a', savedAt: 1,
    workspaces: { [wsId]: { savedAt: 1, ui: applied } } }) };
  assert.deepEqual(hydrateNativeLayout(), { applied: 0, skipped: 1 });
  host.setActiveHost('host-a');
  state.app.ui = state.loadUi(wsId);
  assert.deepEqual(state.app.ui.contexts, original.contexts, 'an older native restore cannot replace the undo');
  assert.equal(window.__loomFlushLayout('return-a'), true);
  await settled();
  assert.equal(calls.length, 2, 'returning to A must not republish the undone layout after its late reply');
  assert.deepEqual(remote.get(urlA), syncLayout(applied), 'the already sent apply stays remote until a genuine edit');
  assert.deepEqual(local('host-b').contexts, editedB.contexts);

  state.app.ui.contexts[ctxId].tabs[0].tree.r = 0.6;
  assert.equal(window.__loomFlushLayout('new-edit'), true);
  await settled();
  assert.equal(calls.length, 3, 'a genuine edit still publishes');
  assert.equal(calls[2].url, urlA);
  assert.deepEqual(remote.get(urlA), syncLayout(state.app.ui));
});
