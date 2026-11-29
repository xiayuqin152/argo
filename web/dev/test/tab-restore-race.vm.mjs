import test from 'node:test';
import assert from 'node:assert/strict';
import { page, clone, ctx, leaf, tab, savedContexts, entries, mappings, expected, tick, offer, finish, beginRestore, assertRestored } from './support/tab-restore-fixture.mjs';

test('live tabs: durable order/selection and pending save stay scoped during a same-ID host move', async () => {
  const p = await page(); p.seed('beta','w1',{ [ctx]: { tabs:[tab('foreign')], active:'tab-foreign' } });
  p.open('alpha','w1'); p.accept(['a','b','c']);
  p.state.app.ui.contexts[ctx].tabs.reverse(); p.state.app.ui.contexts[ctx].active = 'tab-b'; p.state.saveUi();
  const want = clone(p.state.app.ui.contexts);
  p.open('beta','w1'); p.advance(250);
  assert.deepEqual(p.ui('alpha','w1').contexts, want);
  assert.equal(p.ui('beta','w1').contexts[ctx].tabs[0].tree.id, 'foreign');
});

test('prune before delayed offers: switching away/reload retains the only pre-prune snapshot', async () => {
  const p = await page(); p.seed('alpha','w2',{}); p.open('alpha','w1'); p.accept([]); p.open('alpha','w2');
  p.reply('list', entries(['a','b','c']), { host:'alpha', ws:'w1' }); await tick();
  assert.deepEqual(p.snapshot(), savedContexts(), 'pre-prune snapshot is durable even after the view left');
  p.open('alpha','w1'); const {done} = await beginRestore(p);
  await finish(p,done); p.accept(['A','B','C']); assertRestored(p);
});

test('same opening: an older empty refresh cannot clear a newer pending snapshot', async () => {
  const p = await page(); p.open('alpha','w1'); const old = p.pending.find(c=>c.method==='list'&&c.ws==='w1');
  const newer = p.restore.refresh(); await tick();
  const recent = p.pending.filter(c=>c.method==='list'&&c.ws==='w1').at(-1); recent.resolve(entries(['a','b','c'])); await newer;
  const snapshot = p.snapshot(); old.resolve(entries([])); await tick();
  assert.deepEqual(p.snapshot(),snapshot,'late empty answer must not delete the snapshot');
});

test('leave and return: the former opening cannot clear this opening snapshot', async () => {
  const p = await page(); p.seed('alpha','w2',{}); p.open('alpha','w1');
  const old = p.pending.find(c=>c.method==='list'&&c.ws==='w1'); p.accept([]); p.open('alpha','w2'); p.open('alpha','w1');
  const newer = p.pending.filter(c=>c.method==='list'&&c.ws==='w1').at(-1); newer.resolve(entries(['a','b','c'])); await tick();
  const snapshot = p.snapshot(); old.resolve(entries([])); await tick();
  assert.deepEqual(p.snapshot(),snapshot,'old opening reply must stay retired after ABA navigation');
});

for (const destination of [['alpha','w2'],['beta','w1']]) test(`restore result while on ${destination.join('/')}: persist original tabs to alpha/w1 only`, async () => {
  const p = await page(); p.seed(...destination,{[ctx]:{tabs:[tab('foreign')],active:'tab-foreign'}});
  p.open('alpha','w1'); p.accept([]); const {done} = await beginRestore(p);
  p.open(...destination); const before = p.ui(...destination);
  await finish(p,done);
  assertRestored(p); assert.deepEqual(p.ui(...destination),before,'destination layout must not change');
});

test('restore result after a return/list: reconcile does not duplicate or flatten the saved split', async () => {
  const p = await page(); p.seed('alpha','w2',{}); p.open('alpha','w1'); p.accept([]); const {done} = await beginRestore(p);
  p.open('alpha','w2'); p.open('alpha','w1'); p.accept(['A','B','C']);
  await finish(p,done); p.accept(['A','B','C']); assertRestored(p);
});

test('reconnect: capture current order and selected split before a successful empty terminal list', async () => {
  const p = await page(); p.open('alpha','w1'); p.accept(['a','b','c']); p.reply('list',entries([]),{ws:'w1'}); await tick();
  p.state.app.ui.contexts[ctx].tabs.reverse(); p.state.app.ui.contexts[ctx].active='tab-b'; p.state.saveUiNow();
  const before = clone(p.state.app.ui.contexts); p.accept([]); const fresh = p.restore.refresh(); await offer(p); await fresh;
  assert.deepEqual(p.snapshot(),before,'snapshot must reflect edits since opening, before destructive reconcile');
});

test('same-ID hosts: a late all-workspace restore list stays in its source host map', async () => {
  const p = await page(); p.open('alpha','w1',{emit:false}); const old=p.restore.refreshPending();
  p.open('beta','w1',{emit:false}); const current=p.restore.refreshPending(); p.reply('list',entries([]),{host:'beta'}); await current;
  p.reply('list',entries(['a','b','c']),{host:'alpha'}); await old;
  assert.equal(p.state.app.restorePending.get('w1')?.n || 0,0,'alpha late response must not populate beta');
  p.hosts.setActiveHost('alpha'); assert.equal(p.state.app.restorePending.get('w1').n,3);
});

test('late dismiss continuation must not read a departed workspace on the new host', async () => {
  const p=await page(); p.open('alpha','w1'); await offer(p);
  const buttons=p.document.querySelectorAll('.restore-bar button'); const dismiss=buttons.find(b=>b.textContent==='忽略'); assert.ok(dismiss);
  const done=dismiss._on.click({}); await tick(); p.seed('beta','w2',{}); p.open('beta','w2');
  p.reply('dismiss',{}); await tick();
  for (const call of p.pending.filter(c=>c.method==='list')) call.resolve(entries([]));
  await tick(); await done;
  assert.equal(p.calls.some(c=>c.host==='beta'&&c.ws==='w1'),false,'no cross-host followup for the source workspace');
});


test('page reload while offers are delayed: a fresh restore module reads the durable pre-prune snapshot', async () => {
  const first = await page(); first.open('alpha','w1'); first.accept([]);
  const storage = Object.fromEntries(Array.from({ length:first.storage.length },(_,i)=>first.storage.key(i)).map(k=>[k,first.storage.getItem(k)]));
  const p = await page([], {storage}); p.open('alpha','w1'); p.accept([]);
  const {done} = await beginRestore(p); await finish(p,done); p.accept(['A','B','C']); assertRestored(p);
});

test('latest authoritative empty offers clear only their own snapshot; a failed read preserves it', async () => {
  const p=await page(); p.open('alpha','w1'); p.accept([]); await offer(p);
  const snapshot=p.snapshot(); const failed=p.restore.refresh();
  p.pending.filter(c=>c.method==='list'&&c.ws==='w1').at(-1).reject(new Error('offline')); await failed;
  assert.deepEqual(p.snapshot(),snapshot);
  p.util.store.set('loom.restore.beta.w1',savedContexts());
  const empty=p.restore.refresh(); p.pending.filter(c=>c.method==='list'&&c.ws==='w1').at(-1).resolve(entries([])); await empty;
  assert.equal(p.snapshot(),null); assert.deepEqual(p.snapshot('beta'),savedContexts());
  assert.equal(p.calls.some(c=>c.method==='run'),false,'no invented terminal recovery');
});

test('late restore cannot overwrite a source layout written by a newer schema', async () => {
  const p=await page(); p.seed('beta','w1',{}); p.open('alpha','w1'); p.accept([]); const {done}=await beginRestore(p);
  p.open('beta','w1'); const raw=JSON.stringify({editorState:9999,contexts:{private:'keep'}}); p.storage.setItem('loom.ws.alpha.w1',raw);
  await finish(p,done); assert.equal(p.storage.getItem('loom.ws.alpha.w1'),raw);
});

test('late restore/pending responses cannot recreate storage for a removed source host', async () => {
  const p=await page(); p.seed('beta','w1'); p.seed('alpha','w2',{}); p.open('beta','w1'); p.accept([]);
  const read=p.restore.refreshPending(); const {done}=await beginRestore(p); p.open('alpha','w2');
  p.hosts.setHostDirectory([{id:'alpha'}]); assert.equal(p.native.forgetHostStorage('beta'),true);
  await finish(p,done); await read;
  assert.equal(p.storage.getItem('loom.ws.beta.w1'),null); assert.equal(p.storage.getItem('loom.restore.beta.w1'),null);
});

test('background restore uses the original host native mirror and preserves the selected destination', async () => {
  const p=await page(undefined,{shell:true}); p.seed('beta','w1',{[ctx]:{tabs:[tab('foreign')],active:'tab-foreign'}});
  p.open('alpha','w1'); p.accept([]); const {done}=await beginRestore(p); p.open('beta','w1');
  const before=p.ui('beta','w1'); const start=p.posts.length; await finish(p,done);
  const layouts=p.posts.slice(start).filter(m=>m.type==='layoutSave'); assert.ok(layouts.length);
  assert.ok(layouts.every(m=>m.hostID==='alpha')); assertRestored(p); assert.deepEqual(p.ui('beta','w1'),before);
});

test('mapped leaves are unique while unrelated terminal/browser panes and context fields survive', async () => {
  const p=await page(); const contexts={ [ctx]:{ tabs:[{id:'tab-A',tree:{d:'v',r:.7,a:leaf('A'),b:{k:'browser',id:'keep'}},focus:'browser:keep'},tab('C'),tab('unrelated')],active:'tab-unrelated',lastRoot:'/repo',editor:{open:true}}, other:{tabs:[tab('other')],active:'tab-other'} };
  const extra=clone(contexts.other), modelLayout=clone(expected());
  assert.ok(p.model.mergeLayout(contexts,modelLayout)>0); const first=clone(contexts);
  assert.equal(p.model.mergeLayout(contexts,modelLayout),0,'repeated completion is idempotent'); assert.deepEqual(clone(contexts),first);
  const leaves=n=>!n?[]:n.k?[n.k+':'+n.id]:[...leaves(n.a),...leaves(n.b)];
  const all=contexts[ctx].tabs.flatMap(t=>leaves(t.tree));
  assert.equal(all.length,5); assert.equal(new Set(all).size,5); for(const key of ['terminal:A','terminal:B','terminal:C','terminal:unrelated','browser:keep']) assert.ok(all.includes(key));
  assert.deepEqual(clone(contexts[ctx].tabs.find(t=>t.id===contexts[ctx].active).tree),expected()[ctx].tabs[1].tree,'the restored split owns the active tab after an id collision');
  assert.deepEqual(contexts.other,extra); assert.deepEqual(contexts[ctx].editor,{open:true}); assert.equal(contexts[ctx].lastRoot,'/repo');
  assert.equal(new Set(contexts[ctx].tabs.map(t=>t.id)).size,contexts[ctx].tabs.length);
});


test('current-workspace restore flushes the old debounce before publishing the new layout timestamp', async () => {
  const p=await page(); p.open('alpha','w1'); p.accept([]); const {done}=await beginRestore(p);
  p.state.saveUi(); p.setTime(2000); await finish(p,done); p.advance(250);
  assert.equal(p.util.store.get('loom.layout.savedAt.alpha.w1',0),2000); assertRestored(p);
});

test('reconnect with offers first: the latest intact layout supersedes the opening snapshot before prune', async () => {
  const p=await page(); p.open('alpha','w1'); p.accept(['a','b','c']); p.reply('list',entries([]),{ws:'w1'}); await tick();
  p.state.app.ui.contexts[ctx].tabs.reverse(); p.state.app.ui.contexts[ctx].active='tab-b'; p.state.saveUiNow();
  const before=clone(p.state.app.ui.contexts); const fresh=p.restore.refresh(); await offer(p); await fresh; p.accept([]);
  assert.deepEqual(p.snapshot(),before,'pre-prune capture must supersede an offer snapshot taken before the last layout edits');
});

test('a later prune retains earlier missing leaves in the same durable recovery snapshot', async () => {
  const p=await page(); p.open('alpha','w1'); p.accept(['b']); await offer(p);
  p.accept(['b','d']); p.accept(['d']);
  const snapshot=p.snapshot();
  assert.deepEqual(snapshot[ctx].tabs.slice(0,2),savedContexts()[ctx].tabs,'prior missing split survives another prune');
  assert.equal(snapshot[ctx].tabs[2].tree.id,'d','the later intact tab is retained too');
});

const recoveryKeys = n => !n ? [] : n.k ? [`${n.k}:${n.id}`] : [...recoveryKeys(n.a), ...recoveryKeys(n.b)];
const storageOf = p => Object.fromEntries(Array.from({ length: p.storage.length }, (_, i) => p.storage.key(i)).map(k => [k, p.storage.getItem(k)]));
const liveShape = c => clone({ order: c.tabs.map(t => t.id), active: c.active });
function assertLiveShape(actual, expected, message) {
  assert.deepEqual(actual.tabs.filter(t => expected.order.includes(t.id)).map(t => t.id), expected.order, message + ': live tab order');
  assert.equal(actual.active, expected.active, message + ': selected tab');
}
const emptyLists = async p => { for (const call of p.pending.filter(c => c.method === 'list')) call.resolve(entries([])); await tick(); };

test('durable F2 snapshot keeps latest edits and pending leaves across prune and reload', async () => {
  const p = await page(); p.open('alpha', 'w1'); p.accept(['a', 'b', 'c']);
  p.reply('list', entries([]), { ws: 'w1' }); await tick();
  const current = p.state.app.ui.contexts[ctx];
  current.tabs.reverse(); current.active = 'tab-b'; p.state.saveUiNow();
  const expected = clone({ order: current.tabs.map(t => t.id), active: current.active });
  assert.deepEqual(expected, { order: ['split', 'tab-b'], active: 'tab-b' });
  const fresh = p.restore.refresh(); await offer(p); await fresh; p.accept([]);
  const durable = p.snapshot();
  assert.ok(durable, 'recovery snapshot is durable before reload');
  assert.deepEqual(liveShape(durable[ctx]), expected, 'the persisted snapshot owns the latest edits');
  assert.deepEqual(new Set(durable[ctx].tabs.flatMap(t => recoveryKeys(t.tree))),
    new Set(['terminal:a', 'terminal:b', 'terminal:c']), 'all unrecovered leaves survive');
  assert.equal(durable[ctx].tabs.find(t => t.id === 'split').tree.r, .3);
  const q = await page([], { storage: storageOf(p) }); q.open('alpha', 'w1');
  await offer(q); q.accept([]); const done = q.clickRestore(); await tick(); await finish(q, done);
  const restored = q.ui('alpha', 'w1').contexts[ctx];
  assert.deepEqual(liveShape(restored), expected, 'order and selection survive reload');
  assert.deepEqual(new Set(restored.tabs.flatMap(t => recoveryKeys(t.tree))),
    new Set(['terminal:A', 'terminal:B', 'terminal:C']), 'restore maps every leaf exactly once');
  assert.equal(restored.tabs.find(t => t.id === 'split').tree.r, .3);
  assert.equal(q.snapshot(), null, 'completed recovery retires its durable snapshot');
});

test('two reloads retain projected live order, active and every pending leaf before full restore', async () => {
  const p = await page(); p.open('alpha', 'w1'); p.accept(['a', 'b', 'c']);
  p.reply('list', entries([]), { ws: 'w1' }); await tick();
  const first = p.state.app.ui.contexts[ctx]; first.tabs.reverse(); first.active = 'tab-b'; p.state.saveUiNow();
  const refresh = p.restore.refresh(); await offer(p); await refresh; p.accept([]);
  const q = await page([], { storage: storageOf(p) }); q.open('alpha', 'w1'); await offer(q); q.accept([]);
  const partial = q.clickRestore(); await tick();
  q.reply('run', { restored: [{ from: 'a', id: 'A' }], failed: [{ from: 'b', error: 'temporary' }, { from: 'c', error: 'temporary' }] }); await tick();
  q.reply('list', entries(['b', 'c']), { ws: 'w1' }); await tick(); await partial;
  q.accept(['A']); q.accept(['A', 'x']);
  const live = q.state.app.ui.contexts[ctx];
  assert.ok(live.tabs.length >= 2, 'partial restore and a new live terminal provide a real second edit');
  live.tabs.reverse(); live.active = live.tabs[0].id;
  live.lastRoot = '/repo'; live.editor = { open: true }; q.state.saveUiNow();
  const expected = liveShape(live);
  const second = q.restore.refresh(); q.reply('list', entries(['A', 'b', 'c', 'x']), { ws: 'w1' }); await tick(); await second; q.accept([]);
  const durable = q.snapshot();
  assert.deepEqual(new Set(durable[ctx].tabs.flatMap(t => recoveryKeys(t.tree))),
    new Set(['terminal:A', 'terminal:b', 'terminal:c', 'terminal:x']), 'restored, pending and new leaves all survive');
  assertLiveShape(durable[ctx], expected, 'second reload starts from the latest durable edit');
  assert.equal(durable[ctx].tabs.find(t => t.id === 'split').tree.r, .3);
  assert.equal(durable[ctx].lastRoot, '/repo'); assert.deepEqual(durable[ctx].editor, { open: true });
  const r = await page([], { storage: storageOf(q) }); r.open('alpha', 'w1');
  r.reply('list', entries(['A', 'b', 'c', 'x']), { ws: 'w1' }); await tick(); r.accept([]);
  const done = r.clickRestore(); await tick();
  r.reply('run', { restored: [{ from: 'A', id: 'A2' }, { from: 'b', id: 'B' }, { from: 'c', id: 'C' }, { from: 'x', id: 'X' }] }); await tick();
  await emptyLists(r); await done;
  const restored = r.ui('alpha', 'w1').contexts[ctx];
  assertLiveShape(restored, expected, 'second reload does not roll back order or selection');
  assert.deepEqual(new Set(restored.tabs.flatMap(t => recoveryKeys(t.tree))),
    new Set(['terminal:A2', 'terminal:B', 'terminal:C', 'terminal:X']), 'later recovery maps all four leaves exactly once');
  assert.equal(restored.lastRoot, '/repo'); assert.deepEqual(restored.editor, { open: true });
  assert.equal(r.snapshot(), null);
});
