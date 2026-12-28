// Independent behavioral probes. Execute production methods against private
// in-memory transport/DOM adapters; never connect to a CLI, service or account.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { pathToFileURL } from 'node:url';

const read = name => fs.readFileSync(path.join(process.cwd(), name), 'utf8');
const load = name => import(pathToFileURL(path.join(process.cwd(), 'web/js', name)));
const model = await load('chat-model-model.js');
const receipts = await load('agent-chat-model.js');
const delivery = await load('delivery-model.js');
const drop = await load('drop-format.js');
const quote = await load('agent-chat-quote.js');
const clip = await load('clip-model.js');
const xfer = await load('xfer-format.js');
const chatSource = read('web/js/agent-chat.js').replace(/^import .*;\n/gm, '')
  .replace('export class AgentChat', 'class AgentChat').replace(/export function /g, 'function ')
  .replace("await import('./chat-model.js')", 'await globalThis.loadChatModel()');
const modelSource = read('web/js/chat-model.js').replace(/^import .*;\n/gm, '').replace('export async function', 'async function');
const apiSource = read('web/js/api.js');
const apiStart = apiSource.indexOf('export function createApi(hostClient) {');
const apiEnd = apiSource.indexOf('\n  };\n}', apiStart);
assert.ok(apiStart >= 0 && apiEnd > apiStart);
const apiFactory = apiSource.slice(apiStart, apiEnd + 7).replace('export function', 'function');
// Execute the production replacement and pane lookup, as the floating-terminal
// tests do. Keep the pre-existing-pane guard and all return values intact.
const terminalSource = read('web/js/terminals.js');
const swapStart = terminalSource.indexOf('export function swapTerminal(');
const swapEnd = terminalSource.indexOf('// The terminal is gone on the server:', swapStart);
assert.ok(swapStart >= 0 && swapEnd > swapStart);
const swapSource = terminalSource.slice(swapStart, swapEnd).replace('export function', 'function');
const termKeySource = terminalSource.match(/^const termKey = .*;$/m)?.[0];
const allPanesSource = terminalSource.match(/^export const allPanes = .*;$/m)?.[0];
assert.ok(termKeySource && allPanesSource);

function deferred() {
  let resolve, reject;
  const promise = new Promise((a, b) => { resolve = a; reject = b; });
  return { promise, resolve, reject };
}
function modelStateOf(agent) {
  return { run: agent.run, terminal: agent.terminal, id: agent.id, engine: agent.engine,
    profile: agent.profile, state: agent.state, usage: agent.usage || {},
    modelSelection: agent.modelSelection, defaultModel: agent.defaultModel, effort: agent.effort };
}
function element(selector = '', attrs, ...children) {
  if (attrs == null || typeof attrs !== 'object' || attrs.selector) { children.unshift(attrs); attrs = {}; }
  return { selector, attrs, children, dataset: attrs.dataset || {}, textContent: '', value: attrs.value || '', disabled: false,
    selectionStart: 0, selectionEnd: 0, isConnected: true, classList: { add() {}, remove() {}, toggle() {} }, listeners: new Map(),
    addEventListener(name, fn) { this.listeners.set(name, fn); }, contains() { return false; },
    setAttribute() {}, replaceChildren(...nodes) { this.children = nodes; },
    focus() {}, blur() {}, setSelectionRange(a, b) { this.selectionStart = a; this.selectionEnd = b; }, remove() {} };
}
const walk = node => node && typeof node === 'object' ? [node, ...(node.children || []).flatMap(walk)] : [];

function fixture(engine = 'codex') {
  const requests = [], swaps = [], events = [], disposals = [], creations = [], toasts = [], values = new Map();
  const panes = new Map(), termCtx = new Map(), paneTypes = new Map();
  const restartEntered = deferred(), response = deferred(), catalog = deferred(), dialog = deferred();
  let host = 'host-A', picked = 'explicit-model', phase = 'normal', attempt = 0, modelStates = null;
  const storage = { getItem: key => values.get(key) || null, setItem: (key, value) => values.set(key, value) };
  const identity = { engine, run: 'run-A', session: 'native-A' };
  const agent = { run: 'run-A', engine, profile: 'Saved profile', state: 'done', usage: { model: 'observed-model' }, modelSelection: 'old-selection' };
  const app = { wsId: 'ws-A', terms: new Map(), agents: { bound: () => new Map([['run-A', agent]]) } };
  const terminals = vm.runInNewContext(`${termKeySource}\n${swapSource}\n${allPanesSource.replace('export const', 'const')}\n({swapTerminal, allPanes, termKey});`, {
    app, panes, termCtx, PANE_TYPES: paneTypes, spaces: new Map(), floating: null,
    activeHostID: () => host, tabOf: () => null, saveUiNow() {}, renderContext() {}, renderTabs() {},
    bus: { emit: (...args) => events.push(args) },
  });
  const hostClient = { hostID: host };
  const scope = { ...model, ...receipts, ...delivery, ...drop, ...quote, ...clip, ...xfer, FormData, clearTimeout, setTimeout, AbortController,
    newAttemptID: () => `attempt-${++attempt}`, LINK_WAIT_MS: 1,
    document: { querySelector: () => true, removeEventListener() {} }, window: { localStorage: storage, removeEventListener() {} },
    activeHostID: () => host, app, h: element, icon: () => element(), cancelAnimationFrame() {},
    visiblePane: () => true, bus: { emit: (...args) => events.push(args) }, toast: (...args) => toasts.push(args),
    enc: encodeURIComponent, ApiError: Error, SLOW_READ: {}, waitingSeenRead: (host, fn) => fn(),
    request: async (client, method, url, body) => {
      assert.equal(client, hostClient, 'actual createApi preserves its original host client');
      requests.push({ host: client.hostID, method, url, body });
      if (url === '/api/health') return { capabilities: ['agents.await-viewer'] };
      if (url === '/api/agents/run-A?images=0' && method === 'GET') return agent;
      if (url === '/api/agents/run-A/model-state' && method === 'GET') {
        const state = modelStates?.length ? modelStates.shift() : undefined;
        return { ...modelStateOf(agent), ...(state ? { state } : {}) };
      }
      if (url === '/api/agents/run-A/interrupt' && method === 'POST') return { ok: true };
      if (url.endsWith('/chat/models') && method === 'GET') {
        return phase === 'catalog' ? catalog.promise : {
          engine, managed: true, profile: agent.profile,
          current: { observed: agent.usage?.model || '', selection: agent.modelSelection || '' },
          canSwitchInPlace: engine === 'claude', canRestartFresh: false, candidates: [], profiles: [],
        };
      }
      if (url === '/api/model-tiers' && method === 'GET') return phase === 'catalog' ? catalog.promise : { tiers: [] };
      if (url === '/api/agents/run-A/model' && method === 'POST') { restartEntered.resolve(); return response.promise; }
      if (url === '/api/agents/run-A/restart' && method === 'POST') { restartEntered.resolve(); return response.promise; }
      throw Error('unexpected fixture request: ' + method + ' ' + url);
    },
    modal: async options => {
      if (phase === 'dialog') return dialog.promise;
      if (picked === null) return null;
      const input = walk(options.body).find(node => node.selector === 'input.text');
      if (input) input.value = picked;
      const primary = options.buttons.find(b => b.primary) || options.buttons[1];
      return primary.onClick();
    },
    allPanes: terminals.allPanes,
    adoptTerminal: () => { throw Error('a visible old pane must keep the swap guard'); },
    defaultSize: () => ({ cols: 88, rows: 24 }),
    swapTerminal: (old, info) => {
      const result = terminals.swapTerminal(old, info);
      swaps.push({ old, info, result });
      return result;
    },
  };
  vm.runInNewContext(`${apiFactory}\nglobalThis.api = createApi(fixtureHost);`, Object.assign(scope, { fixtureHost: hostClient }));
  vm.runInNewContext(`${modelSource}\nglobalThis.modelModule = {switchChatModel};`, scope);
  scope.loadChatModel = async () => scope.modelModule;
  vm.runInNewContext(`${chatSource}\nglobalThis.AgentChat = AgentChat;`, scope);
  function newChat(id) {
    const c = Object.create(scope.AgentChat.prototype);
    Object.assign(c, {
      p: { hostID: 'host-A', ws: 'ws-A', id, key: terminals.termKey(id), ctx: 'root:/fixture', agent: { run: 'run-A', engine }, info: { id, ws: 'ws-A' } },
      identity: { ...identity }, api: scope.api, pending: [], attachments: [], uploading: 0,
      input: Object.assign(element('textarea'), { value: 'initial draft', selectionStart: 3, disabled: false }),
      composer: element(), notice: element(), draftWarning: element(), modelBtn: element(), sendBtn: element(), attachBtn: element(),
      navigation: { updateReady() {}, dispose() {} }, seq: 0, toggle: element(), el: element(),
      observer: { disconnect() {} }, resizeObserver: { disconnect() {} },
      unbindIme() {}, unsub() {}, unsubApproval() {}, resizeInput() {},
      renderAttachments() { this.updateComposer(); }, focus() {},
    });
    c.p.chat = c;
    c.p.dispose = options => { disposals.push({ id, options }); c.dispose(); };
    return c;
  }
  const chat = newChat('old-terminal'), replacement = newChat('new-terminal');
  replacement.identity = null;
  replacement.setActive = function () { this.identity = { ...identity }; this.restoreDraft(); };
  const register = c => { panes.set(c.p.key, c.p); app.terms.set(c.p.id, c.p.info); termCtx.set(c.p.id, c.p.ctx); };
  register(chat);
  paneTypes.set('terminal', { create: leaf => { creations.push(leaf); assert.equal(leaf.id, replacement.p.id); return replacement.p; } });
  return { scope, toasts, newChat, chat, replacement, app, agent, requests, swaps, events, disposals, creations, panes, restartEntered, response, catalog, dialog, storage,
    setDelivery(fn) {
      scope.setChatDelivery(fn);
      Object.assign(chat, { receipts: element(), receiptStatus: element(), receiptPreview: element(), receiptCount: element(), receiptList: element(), bottom() {}, poll() {} });
      // Only reconcile nodes in memory; renderPending and its actual dismissal
      // action, send, and changeModel all execute the production methods.
      chat.syncNodes = (parent, items, make) => parent.replaceChildren(...items.map(make));
    },
    registerReplacement: () => register(replacement),
    restoreStoredDraft: id => { const c = newChat(id); c.restoreDraft(); return c; },
    host: name => { host = name; }, pick: value => { picked = value; }, phase: value => { phase = value; },
    modelStates: list => { modelStates = list; },
    context: () => chat.sessionContext(), run: () => chat.changeModel() };
}

for (const hide of ['dismiss', 'receipt-limit']) test(`an in-flight send still blocks model switching after ${hide}`, async t => {
  const f = fixture('codex'), boundary = deferred(), submitted = [];
  f.setDelivery(async options => { submitted.push(options); return { ok: true, delivered: true }; });
  let reads = 0;
  f.chat.api.terminalChat = async () => ++reads === 1 ? boundary.promise : { identity: f.chat.identity };
  const original = f.chat.identity;
  const sending = f.chat.send();
  const pending = f.chat.pending[0];
  if (hide === 'dismiss') {
    const remove = walk(f.chat.receiptList).find(node => node.children?.includes('移除提示'));
    assert.ok(remove?.attrs.onclick, 'use the actual receipt dismissal action');
    remove.attrs.onclick();
  } else {
    for (let i = 0; i < receipts.CHAT_RECEIPT_LIMIT; i++) {
      f.chat.input.value = `later send ${i}`; f.chat.updateComposer();
      await f.chat.send();
    }
  }
  assert.equal(f.chat.pending.includes(pending), false, 'the outstanding send is no longer a visible receipt');
  assert.ok(f.chat.pending.every(it => it.status), 'all remaining receipts have settled');
  f.response.resolve({ terminal: { id: 'new-terminal' }, resumed: true });
  try { await f.run(); } finally { boundary.resolve({ identity: original }); await sending; }
  const posts = f.requests.filter(request => request.method === 'POST');
  t.diagnostic(JSON.stringify({ hide, restartsBeforeSendSettles: posts.length, lateSendFailure: pending.failed || null }));
  assert.equal(posts.length, 0, 'a hidden in-flight send must keep the original model until delivery settles');
  assert.equal(f.chat.disposed, undefined);
  assert.equal(pending.failed, undefined);
  assert.equal(submitted.at(-1).text, 'initial draft');
  assert.equal(submitted.at(-1).target, original);
  assert.equal(submitted.at(-1).hostID, 'host-A');
  assert.equal(submitted.at(-1).run, 'run-A');
  await f.run();
  assert.equal(f.requests.filter(request => request.method === 'POST').length, 1, 'settled sends release the model action');
});

test('canceling the model dialog then sending preserves the original submission identity', async () => {
  const f = fixture('codex'), submitted = [];
  f.setDelivery(async options => { submitted.push(options); return { ok: true, delivered: true }; });
  f.chat.api.terminalChat = async () => ({ identity: f.chat.identity });
  const original = f.chat.identity;
  f.phase('dialog');
  const choosing = f.run();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(f.chat.sendBtn.disabled, true);
  f.dialog.resolve(null); await choosing;
  assert.equal(f.chat.sendBtn.disabled, false);
  await f.chat.send();
  assert.equal(submitted.length, 1);
  assert.equal(submitted[0].target, original);
  assert.equal(submitted[0].run, 'run-A');
  assert.equal(submitted[0].hostID, 'host-A');
  assert.equal(submitted[0].text, 'initial draft');
  assert.equal(f.requests.some(request => request.method === 'POST'), false);
  assert.equal(f.agent.modelSelection, 'old-selection');
});

test('a disconnected delivery releases the model hold and retries the same owned attempt', async () => {
  const f = fixture('codex'), delivery = deferred(), entered = deferred(), submitted = [];
  f.setDelivery(async options => { submitted.push(options); entered.resolve(); return delivery.promise; });
  f.chat.api.terminalChat = async () => ({ identity: f.chat.identity });
  const sending = f.chat.send(); await entered.promise;
  walk(f.chat.receiptList).find(node => node.children?.includes('移除提示')).attrs.onclick();
  await f.run();
  assert.equal(f.requests.length, 0, 'the hold also covers the delivery response after the boundary read');
  delivery.reject(Error('fixture connection lost')); await sending;
  assert.equal(f.chat.input.value, 'initial draft');
  assert.equal(f.chat.sending.size, 0);
  f.pick(null); await f.run();
  assert.equal(f.requests.length, 2, 'recovered transport may open and cancel the picker');
  assert.equal(f.requests.some(request => request.method === 'POST'), false);
  f.setDelivery(async options => { submitted.push(options); return { ok: true, delivered: true }; });
  await f.chat.send();
  assert.equal(submitted.length, 2);
  assert.equal(submitted[1].attempt, submitted[0].attempt);
  assert.equal(submitted[1].target, submitted[0].target);
  assert.equal(submitted[1].hostID, submitted[0].hostID);
  assert.equal(f.chat.pending[0].failed, undefined);
});

test('a hidden old-session send cannot block or submit into the replacement session', async () => {
  const f = fixture('codex'), boundary = deferred(), submitted = [];
  f.setDelivery(async options => { submitted.push(options); return { ok: true, delivered: true }; });
  f.chat.api.terminalChat = () => boundary.promise;
  const original = f.chat.identity, sending = f.chat.send();
  const pending = f.chat.pending[0];
  walk(f.chat.receiptList).find(node => node.children?.includes('移除提示')).attrs.onclick();
  f.chat.identity = { ...original, session: 'native-B' };
  f.pick(null); await f.run();
  assert.equal(f.requests.length, 2, 'the new native session can open its own picker');
  boundary.resolve({ identity: original }); await sending;
  assert.equal(submitted.length, 0);
  assert.match(pending.failed, /当前会话已切换/);
  assert.equal(f.chat.identity.session, 'native-B');
  assert.equal(f.chat.sending.size, 0);
});

for (const entry of ['paste-image', 'drop-file', 'drop-path', 'remote-drag', 'selected-file']) test(`${entry} during model switch preserves text and refuses the attachment explicitly`, async () => {
  const f = fixture(), switching = f.run(); await f.restartEntered.promise;
  let uploads = 0, prevented = 0;
  f.chat.api.upload = f.chat.api.pasteImage = () => { uploads++; throw Error('must not upload'); };
  f.chat.bindAttachments();
  const file = Object.assign(new Blob(['fixture'], {type: entry === 'paste-image' ? 'image/png' : 'text/plain'}), {name:'fixture'});
  if (entry === 'paste-image') {
    f.chat.input.setRangeText = text => { f.chat.input.value += text; };
    f.chat.input.listeners.get('paste')({clipboardData:{files:[file],getData:()=>' pasted text'},preventDefault(){prevented++;},stopPropagation(){}});
    assert.equal(f.chat.input.value, 'initial draft pasted text');
  } else if (entry === 'selected-file') {
    await f.chat.addFiles([file]); // The file chooser's onchange uses this same guarded entry.
  } else {
    const types = entry === 'drop-file' ? ['Files'] : entry === 'remote-drag' ? ['application/x-loom-files+json'] : ['text/uri-list'];
    f.chat.composer.listeners.get('drop')({dataTransfer:{types,files:entry==='drop-file'?[file]:[],getData:()=> 'file:///fixture/file.txt'},preventDefault(){prevented++;},stopPropagation(){}});
    assert.equal(prevented,1);
  }
  assert.equal(uploads,0); assert.equal(f.chat.attachments.length,0); assert.equal(f.chat.uploading,0);
  assert.match(f.chat.notice.textContent,/尚未添加.*重新粘贴/);
  f.response.resolve({terminal:{id:'new-terminal'},resumed:true}); await switching;
  assert.match(f.replacement.notice.textContent,/尚未添加.*重新粘贴/);
});

for (const leave of ['host','workspace','dispose','native','run']) test(`successful restart hands off only the owner draft after ${leave}`, async () => {
  const f = fixture(), switching = f.run(); await f.restartEntered.promise;
  const identity = {...f.chat.identity};
  f.chat.input.value = 'original latest draft'; f.chat.input.selectionStart = 8;
  f.chat.attachments = [{label:'owned.txt',text:'original reference',title:'/fixture/owned.txt'}];
  f.chat.saveDraft();
  if (leave === 'host') f.host('host-B');
  if (leave === 'workspace') f.app.wsId = 'ws-B';
  if (leave === 'dispose') f.chat.dispose();
  if (leave === 'native' || leave === 'run') {
    f.chat.identity = {...identity, session:'other-native'};
    if (leave === 'run') { f.chat.p.agent.run = 'other-run'; f.chat.identity.run = 'other-run'; }
    f.chat.input.value = 'different owner draft'; f.chat.attachments = [];
    f.chat.saveDraft();
  }
  f.response.resolve({terminal:{id:'new-terminal'},resumed:true}); await switching;
  assert.equal(f.swaps.length,0);
  f.replacement.identity = identity; f.replacement.restoreDraft();
  assert.equal(f.replacement.input.value,'original latest draft');
  assert.equal(f.replacement.attachments[0].title,'/fixture/owned.txt');
  assert.equal(f.replacement.draftCaret,8);
  if (leave==='native'||leave==='run') assert.equal(f.chat.input.value,'different owner draft');
  // Another host/workspace/run/native session cannot consume this handoff.
  for (const foreign of ['host','workspace','run','native']) {
    const p = {...f.replacement.p}, id = f.replacement.identity;
    if(foreign==='host') f.replacement.p.hostID='host-B';
    if(foreign==='workspace') f.replacement.p.ws='ws-B';
    // Storage terminal IDs are unique per host; another run has a different terminal.
    if(foreign==='run') f.replacement.p.id='other-terminal';
    if(foreign==='native') f.replacement.identity={...identity,session:'other-native'};
    f.replacement.restoreDraft(); assert.equal(f.replacement.input.value,'');
    f.replacement.p=p; f.replacement.identity=id;
  }
});

for (const savedReplacement of [false, true]) test(`pre-existing pane returns false and preserves both drafts (${savedReplacement ? 'saved new draft' : 'no new draft'})`, async () => {
  const f = fixture(), switching = f.run(); await f.restartEntered.promise;
  f.chat.input.value = 'latest original scope draft'; f.chat.input.selectionStart = 7;
  f.chat.attachments = [{ label: 'old.txt', text: 'original reference' }]; f.chat.saveDraft();
  f.replacement.identity = { ...f.chat.identity };
  f.replacement.input.value = savedReplacement ? 'edited replacement' : '';
  f.replacement.input.selectionStart = 4;
  f.replacement.attachments = savedReplacement ? [{ label: 'new.txt', text: 'new reference' }] : [];
  f.replacement.saveDraft();
  const resumed = savedReplacement ? { session: 'native-A', text: 'pending resumed draft', refs: [], caret: 2 } : undefined;
  f.replacement.resumedDraft = resumed;
  f.registerReplacement(); // A terminal-list refresh mounted it while POST was pending.
  const replacementRefs = f.replacement.attachments;
  f.response.resolve({ terminal: { id: 'new-terminal' }, resumed: true }); await switching;
  assert.equal(f.swaps.length, 1); assert.equal(f.swaps[0].result, false, 'real swapTerminal pre-existing-pane guard');
  assert.equal(f.chat.disposed, undefined); assert.equal(f.disposals.length, 0); assert.equal(f.creations.length, 0);
  assert.equal(f.panes.get(f.chat.p.key), f.chat.p); assert.equal(f.panes.get(f.replacement.p.key), f.replacement.p);
  assert.equal(f.replacement.resumedDraft, resumed, 'guard stops before resumedDraft assignment/activation');
  assert.equal(f.replacement.input.value, savedReplacement ? 'edited replacement' : '');
  assert.equal(f.replacement.attachments, replacementRefs, 'existing pane refs are untouched');
  assert.equal(f.replacement.input.selectionStart, 4);
  assert.match(f.chat.notice.textContent, /CLI 已恢复.*重新打开/);
  const original = f.restoreStoredDraft('old-terminal');
  assert.equal(original.input.value, 'latest original scope draft');
  assert.equal(original.attachments[0].label, 'old.txt'); assert.equal(original.draftCaret, 7);
  const replacement = f.restoreStoredDraft('new-terminal');
  assert.equal(replacement.input.value, savedReplacement ? 'edited replacement' : 'latest original scope draft');
  assert.equal(replacement.attachments[0].label, savedReplacement ? 'new.txt' : 'old.txt');
  assert.equal(replacement.draftCaret, savedReplacement ? 4 : 7);
});

test('a failed explicit model restart can be retried from Chat after the detail endpoint becomes 404', async () => {
  const f=fixture(), first=f.run(); await f.restartEntered.promise;
  f.response.reject(Error('old CLI ended; fixture launch unavailable')); await first;
  assert.equal(f.chat.failedModelSwitch.model,'explicit-model');
  let posts=0;
  const gone=async()=>{throw Object.assign(Error('no terminal'),{status:404});};
  f.chat.api.agentModelState=gone; f.chat.api.agent=gone;
  f.chat.api.restartAgent=async(run,body)=>{
    posts++; assert.equal(run,'run-A'); assert.equal(body.model,'explicit-model');
    assert.equal(body.target,f.chat.identity); assert.equal(body.force,false);
    return {terminal:{id:'new-terminal'},resumed:true};
  };
  await f.run();
  assert.equal(posts,1); assert.equal(f.swaps.length,1); assert.equal(f.chat.failedModelSwitch,null);
  assert.equal(f.replacement.input.value,'initial draft');
});

for (const boundary of ['no-prior-attempt','different-session','detail-error']) test(`Chat retry retains the detail failure for ${boundary}`, async () => {
  const f=fixture();
  if(boundary!=='no-prior-attempt') {
    const first=f.run(); await f.restartEntered.promise;
    f.response.reject(Error('fixture failed relaunch')); await first;
  }
  if(boundary==='different-session') f.chat.identity={...f.chat.identity,session:'other-native'};
  const fail=async()=>{throw Object.assign(Error('detail unavailable'),{status:boundary==='detail-error'?500:404});};
  f.chat.api.agentModelState=fail; f.chat.api.agent=fail;
  let posts=0; f.chat.api.restartAgent=async()=>{posts++; throw Error('must not post');};
  await f.run(); assert.equal(posts,0); assert.equal(f.swaps.length,0);
  assert.match(f.chat.notice.textContent,/detail unavailable/);
});

{
  test('real claude Chat action uses in-place switchModel contract with resume:false and preserves pane and draft', async () => {
    const f = fixture('claude'), switching = f.run();
    await f.restartEntered.promise;
    const post = f.requests.find(x => x.method === 'POST');
    assert.equal(post.url, '/api/agents/run-A/model');
    assert.equal(post.body.model, 'explicit-model');
    assert.equal(post.body.resume, false);
    assert.equal(post.body.target, f.chat.identity);
    f.chat.poll = () => {};
    f.response.resolve({ switched: true, model: 'explicit-model', message: 'Set model to explicit-model' }); await switching;
    assert.equal(f.swaps.length, 0, 'Claude in-place switch never swaps or disposes the pane');
    assert.equal(f.chat.disposed, undefined);
    assert.equal(f.chat.input.value, 'initial draft');
    assert.match(f.chat.notice.textContent, /已将模型切换为 explicit-model/);
    assert.equal(f.requests.filter(x => x.method === 'POST').length, 1);
  });

  test('real codex Chat action uses real pageLaunch contract and latest stored draft', async () => {
    const f = fixture('codex'), switching = f.run();
    await f.restartEntered.promise;
    const post = f.requests.find(x => x.method === 'POST');
    assert.equal(post.body.model, 'explicit-model');
    assert.equal(post.body.force, false); assert.equal(post.body.profile, undefined);
    assert.equal(post.body.awaitViewer, true, 'REAL_PAGE_API_AWAITS_VIEWER');
    assert.equal(post.body.target, f.chat.identity);
    f.chat.input.value = 'newest text during restart';
    f.chat.attachments = [{ label: 'latest.txt', title: '/fixture/latest.txt', text: 'fixture attachment' }];
    f.response.resolve({ terminal: { id: 'new-terminal' }, resumed: true }); await switching;
    assert.equal(f.replacement.input.value, 'newest text during restart');
    assert.equal(f.replacement.attachments[0].title, '/fixture/latest.txt');
    assert.equal(f.swaps.length, 1); assert.equal(f.chat.disposed, true);
    assert.equal(f.swaps[0].result, true, 'absent replacement takes the real successful swap branch');
    assert.equal(f.requests.filter(x => x.method === 'POST').length, 1, 'no hidden continue/send');
  });

  for (const status of ['working', 'waiting']) test(`${status} opens state-aware model dialog without auto-restarting`, async () => {
    const f = fixture('claude'); f.agent.state = status;
    Object.assign(f.agent, { terminal: 'old-terminal', id: 'native-A' });
    const seenButtons = [];
    f.scope.modal = async options => { seenButtons.push(Array.from(options.buttons, b => b.label)); return null; };
    await f.run();
    assert.equal(seenButtons.length, 1, `${status} opens the model dialog instead of silently refusing`);
    if (status === 'working') assert.deepEqual(seenButtons[0], ['取消', '打断并切换', '本轮结束后切换']);
    else assert.deepEqual(seenButtons[0], ['取消', '回答后切换']);
    assert.equal(f.requests.filter(x => x.method === 'POST').length, 0);
    assert.equal(f.swaps.length, 0);
  });
  test('cancel and invalid model retain draft without any POST', async () => {
    for (const picked of [null, '-bad-model', 'has whitespace']) {
      const f = fixture(); f.pick(picked); await f.run();
      assert.equal(f.requests.some(x => x.method === 'POST'), false);
      assert.equal(f.chat.input.value, 'initial draft'); assert.equal(f.chat.modelBtn.disabled, false);
    }
  });
  for (const boundary of ['catalog', 'dialog', 'restart']) for (const change of ['host', 'workspace', 'run', 'native', 'dispose']) {
    test(`real methods isolate stale ${boundary}/${change}`, async () => {
      const f = fixture(); f.phase(boundary);
      const promise = f.run();
      if (boundary === 'restart') await f.restartEntered.promise;
      else await new Promise(resolve => setImmediate(resolve));
      if (change === 'host') f.host('host-B');
      if (change === 'workspace') f.app.wsId = 'ws-B';
      if (change === 'run') f.chat.p.agent.run = 'run-B';
      if (change === 'native') f.chat.identity = { ...f.chat.identity, session: 'native-B' };
      if (change === 'dispose') f.chat.dispose();
      // Run changes invalidate their old UI state through the production method.
      if (change === 'run') { f.chat.identity = null; }
      const notice = f.chat.notice.textContent;
      f.catalog.resolve({ tiers: [] }); f.dialog.resolve('explicit-model');
      f.response.resolve({ terminal: { id: 'new-terminal' }, resumed: true });
      await promise;
      assert.equal(f.swaps.length, 0);
      assert.equal(f.chat.notice.textContent, notice);
      assert.equal(f.requests.filter(x => x.method === 'POST').length, boundary === 'restart' ? 1 : 0);
    });
  }
  test('rejected restart preserves newest text, refs and an explicit failure', async () => {
    const f = fixture(), promise = f.run(); await f.restartEntered.promise;
    f.chat.input.value = 'newest failure draft'; f.chat.attachments.push({ text: 'keep-ref' });
    f.response.reject(Error('fixture restart failure')); await promise;
    assert.equal(f.chat.input.value, 'newest failure draft'); assert.equal(f.chat.attachments[0].text, 'keep-ref');
    assert.equal(f.swaps.length, 0); assert.match(f.chat.notice.textContent, /fixture restart failure/);
    assert.equal(f.chat.modelBtn.disabled, false);
  });
}
{
  test('image uploads during restart are refused with an explicit retry notice', async () => {
    const f = fixture(), upload = deferred();
    f.chat.api.pasteImage = () => upload.promise;
    const switching = f.run(); await f.restartEntered.promise;
    assert.equal(f.chat.modelSwitching != null, true);
    const image = Object.assign(new Blob(['synthetic-image'], { type: 'image/png' }), { name: 'fixture.png' });
    const uploading = f.chat.addFiles([image]);
    assert.equal(f.chat.uploading, 0, 'no upload is accepted during model replacement');
    assert.match(f.chat.notice.textContent, /尚未添加.*重新粘贴/);
    f.response.resolve({ terminal: { id: 'new-terminal' }, resumed: true }); await switching;
    upload.resolve({ path: '/fixture/uploaded.png' }); await uploading;
    assert.equal(f.chat.disposed, true);
    assert.equal(f.replacement.attachments.length, 0);
    assert.match(f.replacement.notice.textContent, /尚未添加.*重新粘贴/);
  });
  test('returning after a workspace switch restores the original scoped draft and refs', async () => {
    const f = fixture(), switching = f.run(); await f.restartEntered.promise;
    f.chat.input.value = 'latest original workspace draft';
    f.chat.attachments = [{ label: 'original.txt', title: '/fixture/original.txt', text: 'original attachment' }];
    f.chat.saveDraft();
    f.app.wsId = 'ws-B';
    f.response.resolve({ terminal: { id: 'new-terminal' }, resumed: true }); await switching;
    assert.equal(f.swaps.length, 0, 'late response correctly leaves the other workspace alone');
    f.app.wsId = 'ws-A';
    // A successful later terminal-list read creates the new terminal Chat.
    // Its real restoreDraft uses the new terminal ID for the same native session.
    f.replacement.identity = { ...f.chat.identity };
    f.replacement.restoreDraft();
    assert.equal(f.replacement.input.value, 'latest original workspace draft');
    assert.equal(f.replacement.attachments[0].title, '/fixture/original.txt');
  });
}

// Retry regressions reuse the lifecycle scout's real picker and Toast actions.
const field = options => walk(options.body).find(node => node.selector === 'input.text');
const wanted = 'provider/explicit-new-model';
const tick = () => new Promise(setImmediate);

function owned(engine) {
  const f = fixture(engine);
  // The API supplies real launch/session fields (absent in the older helper).
  Object.assign(f.agent, { terminal: 'old-terminal', id: 'native-A' });
  return f;
}

async function retryScenario(engine, missingDetail) {
  const f = owned(engine), dialogs = [], posts = [], notes = [];
  const request = f.scope.request;
  f.scope.modal = async options => {
    const input = field(options);
    dialogs.push(input.value);
    notes.push(walk(options.body).flatMap(node => node.children || []).filter(child => typeof child === 'string').join(' '));
    if (dialogs.length === 1) {
      input.value = wanted;
      // For a readable detail, CLI starts a turn while the picker is open.
      // The 404 control instead models a relaunch failure after the old CLI ends.
      if (!missingDetail) f.agent.state = 'working';
    }
    return (options.buttons.find(b => b.primary) || options.buttons[1]).onClick(); // retry confirms its actual default
  };
  f.scope.request = async (client, method, url, body) => {
    if (method !== 'POST') return request(client, method, url, body);
    if (engine === 'claude') {
      assert.equal(url, '/api/agents/run-A/model');
      assert.equal(body.resume, false);
      posts.push({ model: body.model, target: body.target, resume: body.resume });
      if (posts.length === 1) throw Object.assign(Error('Agent 正在运行这一轮，请等结束后切换模型'), { status: 409 });
      return { switched: true, model: body.model, message: `Set model to ${body.model}` };
    }
    assert.equal(url, '/api/agents/run-A/restart');
    assert.equal(body.awaitViewer, true, 'retry still uses the real page launch API');
    posts.push({ model: body.model, target: body.target, force: body.force });
    if (posts.length === 1) throw missingDetail
      ? Object.assign(Error('old CLI ended; replacement launch failed'), { status: 500 })
      : Object.assign(Error('Agent 正在运行这一轮，请等结束后切换模型'), { status: 409 });
    return { terminal: { id: 'new-terminal' }, resumed: true };
  };
  f.chat.poll = () => {};
  await f.run();
  assert.equal(f.chat.failedModelSwitch.model, wanted);
  assert.equal(posts.length, 1);
  assert.equal(posts[0].model, wanted);
  if (engine === 'codex') assert.equal(posts[0].force, false);
  assert.equal(f.swaps.length, 0);
  assert.equal(f.chat.input.value, 'initial draft');
  assert.equal(f.chat.modelSwitching, null);
  const action = f.toasts.at(-1)?.[2]?.action;
  assert.equal(action?.label, '重试');
  assert.equal(f.chat.sameSession(f.chat.failedModelSwitch.context), true);
  f.agent.state = 'done';
  if (missingDetail) {
    const gone = async () => { throw Object.assign(Error('no terminal'), { status: 404 }); };
    f.chat.api.agentModelState = gone; f.chat.api.agent = gone;
  }
  await action.run(); // actual toast retry -> changeModel -> picker -> validation
  assert.equal(posts.length, 2);
  assert.equal(posts[1].target, posts[0].target);
  if (engine === 'codex') assert.equal(posts[1].force, false);
  assert.equal(posts[1].target.session, 'native-A');
  assert.equal(notes[1].includes('原 CLI 已结束'), missingDetail, 'only the 404 fallback describes an ended CLI');
  assert.equal(dialogs[1], wanted, 'retry dialog keeps the explicit failed choice');
  assert.equal(f.swaps.length, engine === 'codex' ? 1 : 0);
  assert.equal(engine === 'codex' ? f.replacement.input.value : f.chat.input.value, 'initial draft');
  return { dialogs, models: posts.map(p => p.model), engine, detail: missingDetail ? 404 : 200 };
}

for (const engine of ['claude', 'codex']) test(`model retry: ${engine} explicit retry with readable detail retains the attempted model`, { timeout: 5000 }, async t => {
  const result = await retryScenario(engine, false);
  t.diagnostic(JSON.stringify(result));
  assert.equal(result.models[1], wanted, 'retry must preserve the explicitly failed model choice');
});

test('model retry: 404 retry confirms the retained attempted model without retyping', { timeout: 5000 }, async t => {
  const result = await retryScenario('codex', true);
  t.diagnostic(JSON.stringify(result));
  assert.equal(result.dialogs[1], wanted);
  assert.equal(result.models[1], wanted);
});

test('model retry: streaming or waiting reached during catalog await opens state-aware controls without restarting', { timeout: 5000 }, async t => {
  for (const state of ['working', 'waiting']) {
    const f = owned('codex');
    f.phase('catalog');
    const detail = deferred();
    f.chat.api.agentModelState = () => detail.promise;
    const seenButtons = [];
    f.scope.modal = async options => { seenButtons.push(Array.from(options.buttons, b => b.label)); return null; };
    const choosing = f.run();
    await tick();
    f.agent.state = state;
    // A real HTTP response is a fresh value; do not mutate an already returned
    // object as a substitute for receiving the newer streaming state.
    detail.resolve({ ...modelStateOf(f.agent) });
    f.catalog.resolve({ engine: 'codex', managed: true, profile: f.agent.profile, current: {}, canSwitchInPlace: false, canRestartFresh: false, candidates: [], profiles: [] });
    await choosing;
    assert.equal(seenButtons.length, 1);
    if (state === 'working') assert.deepEqual(seenButtons[0], ['取消', '在终端打开 /model', '打断并重启切换']);
    else assert.deepEqual(seenButtons[0], ['取消', '切到终端操作']);
    assert.equal(f.requests.filter(r => r.method === 'POST').length, 0);
    assert.equal(f.chat.modelSwitching, null);
    assert.equal(f.chat.modelBtn.disabled, false);
    assert.equal(f.chat.input.value, 'initial draft');
    t.diagnostic(JSON.stringify({ state, seenButtons, restarts: 0 }));
  }
});

test('model retry: same-session Chat disposal and reopening restores the saved launch selection', { timeout: 5000 }, async t => {
  const f = owned('codex');
  f.pick(wanted);
  const switching = f.run();
  await f.restartEntered.promise;
  assert.equal(f.requests.find(r => r.method === 'POST').body.model, wanted);
  // Successful server relaunch persists the new profile choice; the detail
  // GET and new terminal now refer to that same native session and launch.
  Object.assign(f.agent, { terminal: 'new-terminal', modelSelection: wanted });
  f.response.resolve({ terminal: { id: 'new-terminal' }, resumed: true });
  await switching;
  assert.equal(f.chat.disposed, true);
  const selections = [];
  f.scope.modal = async options => { selections.push(field(options).value); return null; };
  f.replacement.renderModel(f.agent);
  assert.match(f.replacement.modelBtn.title, /启动选择 provider\/explicit-new-model/);
  await f.replacement.changeModel();
  f.replacement.dispose();
  const reopened = f.newChat('new-terminal');
  assert.equal(reopened.failedModelSwitch, undefined);
  reopened.renderModel(f.agent);
  await reopened.changeModel();
  assert.equal(reopened.identity.session, 'native-A');
  assert.equal(reopened.input.value, 'initial draft');
  assert.deepEqual(selections, [wanted, wanted]);
  assert.equal(f.requests.filter(r => r.method === 'POST').length, 1, 'reopening/canceling must not restart again');
  t.diagnostic(JSON.stringify({ selectedBeforeClose: selections[0], selectedAfterReopen: selections[1], native: reopened.identity.session, extraRestarts: 0 }));
  reopened.dispose();
});

async function failedChoice(f) {
  f.pick(wanted);
  const choosing = f.run();
  await f.restartEntered.promise;
  f.response.reject(Error('fixture restart unavailable'));
  await choosing;
  assert.equal(f.chat.failedModelSwitch.model, wanted);
  const action = f.toasts.at(-1)?.[2]?.action;
  assert.equal(action?.label, '重试');
  return action;
}

test('model retry: a fresh choice supersedes the failure and retires its old Toast', { timeout: 5000 }, async () => {
  const f = owned('codex'), oldAction = await failedChoice(f);
  const fresh = 'provider/newer-choice', defaults = [];
  f.scope.modal = async options => {
    const input = field(options);
    defaults.push(input.value);
    if (defaults.length === 1) input.value = fresh; // new model-button action
    return (options.buttons.find(b => b.primary) || options.buttons[1]).onClick(); // subsequent retry confirms unchanged
  };
  await f.run();
  assert.equal(defaults[0], 'old-selection', 'a fresh action uses the current launch, not the prior failure');
  const latest = f.chat.failedModelSwitch, requests = f.requests.length;
  assert.equal(latest.model, fresh);
  await oldAction.run();
  assert.equal(f.requests.length, requests, 'superseded Toast performs no network request');
  assert.equal(f.chat.failedModelSwitch, latest);
  await f.toasts.at(-1)[2].action.run();
  assert.deepEqual(defaults, ['old-selection', fresh]);
  assert.deepEqual(f.requests.filter(r => r.method === 'POST').map(r => r.body.model), [wanted, fresh, fresh]);
  assert.equal(f.chat.input.value, 'initial draft');
  assert.equal(f.swaps.length, 0);
});

test('model retry: detail from another launch never prefills the old failure', { timeout: 5000 }, async () => {
  for (const changed of [{ run: 'other-run' }, { engine: 'claude' }, { terminal: 'other-terminal' }]) {
    const f = owned('codex'), action = await failedChoice(f);
    f.chat.api.agentModelState = async () => ({ ...modelStateOf(f.agent), ...changed });
    const defaults = [];
    f.scope.modal = async options => { defaults.push(field(options).value); return null; };
    await action.run();
    assert.deepEqual(defaults, [''], 'a different launch has no owned default');
    assert.equal(f.requests.filter(r => r.method === 'POST').length, 1);
    assert.equal(f.chat.failedModelSwitch.model, wanted);
    assert.equal(f.chat.input.value, 'initial draft');
  }
});

test('model retry: session or same-ID source rebind retires an in-flight retry', { timeout: 5000 }, async () => {
  for (const rebind of ['session', 'source']) {
    const f = owned('codex'), action = await failedChoice(f);
    f.chat.source = 'source-A';
    f.phase('catalog');
    let dialogs = 0;
    f.scope.modal = async () => { dialogs++; return wanted; };
    const retrying = action.run();
    await tick();
    // poll() supplies a new identity object and resets actions on either a
    // native session change or a source change with otherwise identical ID.
    f.chat.identity = { ...f.chat.identity, session: rebind === 'session' ? 'native-B' : 'native-A' };
    f.chat.source = 'source-B';
    Object.assign(f.chat, { stopBtn: element(), jump: element(), approvals: element() });
    f.chat.resetSessionActions();
    f.catalog.resolve({ engine: 'codex', managed: true, profile: f.agent.profile, current: {}, canSwitchInPlace: false, canRestartFresh: false, candidates: [], profiles: [] });
    await retrying;
    assert.equal(dialogs, 0);
    assert.equal(f.chat.failedModelSwitch, null);
    assert.equal(f.chat.modelSwitching, null);
    const requests = f.requests.length;
    await action.run();
    assert.equal(f.requests.length, requests, 'old retry cannot resurrect after the rebind');
    f.agent.modelSelection = 'current-owner-model';
    f.scope.modal = async options => {
      assert.equal(field(options).value, 'current-owner-model');
      return (options.buttons.find(b => b.primary) || options.buttons[1]).onClick();
    };
    await f.run();
    const posts = f.requests.filter(r => r.method === 'POST');
    assert.deepEqual(posts.map(r => r.body.model), [wanted, 'current-owner-model']);
    assert.equal(posts[1].body.target, f.chat.identity);
    assert.equal(f.chat.input.value, 'initial draft');
    assert.equal(f.swaps.length, 0);
  }
});

test('long-session model open and interrupt wait use only the lightweight model-state route', { timeout: 5000 }, async t => {
  const f = owned('claude');
  f.modelStates(['working', 'working', 'done']);
  f.agent.state = 'done'; // stale bound card must not decide the dialog or idle wait
  f.scope.modal = async options => {
    const input = field(options);
    input.value = 'claude-next';
    const interrupt = options.buttons.find(b => b.label === '打断并切换');
    assert.ok(interrupt, 'working Claude offers interrupt-and-switch');
    return interrupt.onClick();
  };
  const switching = f.run();
  const deadline = Date.now() + 3000;
  while (!f.requests.some(r => r.method === 'POST' && r.url === '/api/agents/run-A/model')) {
    assert.ok(Date.now() < deadline, 'model switch never posted after the interrupt wait');
    await new Promise(resolve => setTimeout(resolve, 5));
  }
  const gets = f.requests.filter(r => r.method === 'GET');
  const stateGets = gets.filter(r => r.url === '/api/agents/run-A/model-state');
  assert.equal(stateGets.length, 3, 'one open read plus two idle polls');
  assert.equal(gets.some(r => r.url.split('?')[0] === '/api/agents/run-A'), false, 'full detail with process/images is never fetched');
  assert.ok(gets.some(r => r.url.endsWith('/chat/models')));
  const posts = f.requests.filter(r => r.method === 'POST');
  assert.deepEqual(posts.map(r => r.url), ['/api/agents/run-A/interrupt', '/api/agents/run-A/model']);
  assert.equal(posts[1].body.resume, false);
  f.response.resolve({ switched: true, model: 'claude-next', message: 'Set model to claude-next' });
  await switching;
  assert.match(f.chat.notice.textContent, /已将模型切换为 claude-next/);
  assert.equal(f.swaps.length, 0);
  t.diagnostic(JSON.stringify({ gets: gets.map(r => r.url), posts: posts.map(r => r.url) }));
});
