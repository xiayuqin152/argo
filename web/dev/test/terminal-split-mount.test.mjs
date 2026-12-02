import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { TermPool } from '../../js/termpool.js';
import { liveZoom } from '../../js/pane-zoom-model.js';
import { TerminalSwitchTimings } from '../../js/terminal-switch-timing.js';
import { createResizeGate } from '../../js/ptyresize.js';
import { trackPointer } from '../../js/pointer-drag.js';
import { splitEven } from '../../js/split-model.js';

const leaves = n => !n ? [] : n.k ? [n] : [...leaves(n.a),...leaves(n.b)];
const leafKeys = node => leaves(node).map(n => n.k + ':' + n.id);

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const section = (a, b) => {
  const start = source.indexOf(a), end = source.indexOf(b, start + a.length);
  assert.ok(start >= 0 && end > start, a);
  return source.slice(start, end).replace(/^export /gm, '');
};
const noop = () => {};
function fixture() {
  const dom = createDOM(), { document, Node } = dom;
  Object.defineProperty(Node.prototype,'parentElement',{get(){ return this.parentNode?.nodeType===1 ? this.parentNode : null; }});
  const frames = new Map(), counts = {}, trace = [], spaces = new Map();
  let frame = 0, currentHost = 'host-a';
  document.visibilityState = 'visible';
  const switchTimings = new TerminalSwitchTimings({ now: () => 0,
    frame: fn => { frames.set(++frame, fn); return frame; }, cancel: id => frames.delete(id) });
  const hostMaps = () => {
    const maps = new Map();
    return { bound(host = currentHost) { if (!maps.has(host)) maps.set(host, new Map()); return maps.get(host); },
      get(key) { return this.bound().get(key); }, set(key,value) { this.bound().set(key,value); return this; },
      values() { return this.bound().values(); }, clear() { this.bound().clear(); }, has(key) { return this.bound().has(key); } };
  };
  const panes = hostMaps(), contexts = hostMaps(), scopedSpaces = hostMaps();
  const bump = key => { counts[key] = (counts[key] || 0) + 1; };
  const append = Node.prototype.append;
  Node.prototype.append = function(...items) { for (const item of items) if (item?.dataset?.pane) bump('paneAppends'); return append.apply(this,items); };
  const h = (spec, ...args) => {
    const [tag,...classes] = spec.split('.'), el = document.createElement(tag);
    el.className = classes.join(' ');
    for (const arg of args) {
      if (arg?.nodeType) el.append(arg);
      else if (typeof arg === 'string') el.append(arg);
      else if (arg) for (const [key,value] of Object.entries(arg)) {
        if (key === 'style' || key === 'dataset') Object.assign(el[key],value);
        else if (key.startsWith('on')) el.addEventListener(key.slice(2),value);
        else el.setAttribute(key,value);
      }
    }
    return el;
  };
  const layout = { active: 'split', tabs: [] };
  const key = id => 'terminal:' + id;
  const env = {
    document, switchTimings, app: { wsId: 'workspace', settings: { termFont: 13, termFontFamily: '', termLineHeight: 1.2 } }, activeHostID: () => currentHost,
    panes, spaces: scopedSpaces, termCtx: contexts, poolKey: (id, host) => host + '/' + id,
    paneKey: n => n.k + ':' + n.id, termKey: key, leafKeys,
    T: () => layout, ctxUi: () => layout, cur: () => 'ctx',
    space(ctx) {
      const id = currentHost + '/' + ctx;
      if (!spaces.has(id)) { const el = h('div.ctx-space'); document.body.append(el); spaces.set(id,{el,tabEls:new Map()}); }
      const s = spaces.get(id); scopedSpaces.set(ctx,s); return s;
    },
    pendingSplits: new Map(), pendingNewTabs: new Map(), pendingNewTab: null,
    floating: null, isFloating: p => !!p && env.floating?.pane === p,
    zoomed: new Map(), liveZoom,
    renderTabHeaders() { bump('headers'); trace.push('headers'); }, dedupeHeads: noop,
    applyBroadcast: noop, syncPaneCloseButtons: noop, renderTabs: noop, bgPump: noop, saveUiNow: noop,
    splitDivider: () => h('div.pane-divider'), bindSplitDivider: noop,
    requestAnimationFrame(fn) { frames.set(++frame,fn); return frame; }, cancelAnimationFrame: id => frames.delete(id),
    sameLogicalFocusTarget: () => false, beginNavigation: () => () => true, h,
    bus: { emit(name) { trace.push(name); } },
    onFocus: key => trace.push('focused:' + key),
    bindTerminalIme: noop, closeTerminalSearch: noop, closeTermHints: noop, termFontSize: () => 13, fontFamilyFor: x => x || 'monospace',
    termBatch: { drop: noop }, WebglAddon: null,
    ResizeObserver: class { observe() {} },
    tabOf: (_ctx, pane) => layout.tabs.find(tab => leafKeys(tab.tree).includes(pane)),
  };
  env.pool = new TermPool({ release: p => p.release() });
  env.webglPool = new TermPool({ max:12, release:noop });
  const code = section('class TerminalPane {','\nregisterPaneType(')
    + section('function zoomKey(tab)', 'export const zoomedPane')
    + section('function noteTabSwitch(','// 「3 分钟前」')
    + section('function buildNode(tab,','function splitDivider(')
    + section('function activate(tabId)','// API/CLI session launches')
    + section('function clearWorkspaceView()','function renderWorkspaceNotice()')
    + '\n({TerminalPane,renderTab,activate,focusTerminal,clearWorkspaceView,retireHost,applyZoom})';
  const api = vm.runInNewContext(code,env);
  const make = id => {
    const p = Object.create(api.TerminalPane.prototype);
    Object.assign(p,{id,key:key(id),kind:'terminal',hostID:currentHost,ws:'workspace',info:{id},
      el:h('div.pane',{dataset:{pane:key(id)}}),opened:true,released:false,
      inputHold:{drop:noop},cancelGeometryInput:noop,cancelCwdObservation:noop,endPointerDrag:noop,
      setNewOutput:noop,setTopNote:noop,dropWebgl:noop,
      label:()=>id,
      flushOutbox() { trace.push('reveal:' + id); }, reattachWebgl:noop,
      refit() { trace.push('refit:' + id); },
      connect() { bump('socketCreate'); this.sock={close(){bump('socketClose');}}; },
      makeTerm() {
        bump('xtermCreate'); this.released=false;
        const input=h('textarea'); this.host.append(input);
        this.term={options:{fontSize:13,fontFamily:'monospace',lineHeight:1.2},textarea:input,element:input,buffer:{active:{type:'normal',viewportY:0,baseY:0}},
          open() { bump('xtermOpen'); this.element=input; this.textarea=input; },
          focus() { trace.push('focus:' + id); input.focus(); }, dispose(){bump('xtermDispose');}};
      },
    });
    p.host=h('div.xterm-host'); p.el.append(p.host);
    Object.defineProperty(p.host,'offsetWidth',{get:()=>p.host.offsetParent ? 800 : 0});
    p.newOut=h('div.new-output');p.topNote=h('div.top-note');
    p.makeTerm();p.connect();panes.set(p.key,p);contexts.set(id,'ctx');return p;
  };
  const a=make('a'), b=make('b');
  const tab={id:'split',focus:a.key,tree:{d:'h',r:.5,a:{k:'terminal',id:'a'},b:{k:'terminal',id:'b'}}};
  layout.tabs.push(tab);
  const flush = () => { for (let n=0;frames.size && n<8;n++) for (const [id,fn] of [...frames]) if(frames.delete(id))fn(); assert.equal(frames.size,0); };
  const render = () => { api.renderTab('ctx',tab);flush(); };
  const visit = p => { assert.equal(api.focusTerminal(p.id),true);flush(); };
  render();visit(a);
  return {api,env,dom,panes,spaces,layout,tab,a,b,h,make,render,visit,flush,trace,counts,
    reset() { for (const key of Object.keys(counts)) delete counts[key];trace.length=0; },
    view: () => env.space('ctx').tabEls.get(tab.id),
    host(id) {currentHost=id;},
  };
}

test('real focusTerminal retains the mounted split and updates only focus/header DOM', () => {
  const f=fixture(), root=f.view().children[0], socket=f.a.sock, term=f.a.term;
  const appends=[];
  f.reset();f.api.activate('split');f.flush();assert.equal(f.counts.paneAppends||0,0);
  for (const p of [f.b,f.a,f.b,f.a]) {
    f.reset();f.visit(p);
    assert.equal(f.counts.paneAppends||0,0,'unchanged cached split must not append its two existing panes again');
    assert.equal(f.view().children[0],root);
    assert.equal(p.el.classList.contains('focused'),true);
    assert.equal((p===f.a?f.b:f.a).el.classList.contains('focused'),false);
    assert.equal(f.dom.document.activeElement,p.host.querySelector('textarea'));
    assert.equal(f.counts.xtermCreate||0,0);assert.equal(f.counts.socketCreate||0,0);
    assert.equal(f.counts.headers,1);
    appends.push(f.counts.paneAppends||0);
  }
  assert.equal(f.a.term,term);assert.equal(f.a.sock,socket);
  assert.equal(f.env.pool.max,40);assert.equal(f.env.webglPool.max,12);
  console.log('SPLIT_DOM_COUNTERS '+JSON.stringify({focusAppends:appends,xtermCreates:f.counts.xtermCreate||0,socketCreates:f.counts.socketCreate||0}));
});

for (const change of ['direction','ratio','nested','tree-instance','replacement','replacement-same-element','new-generation','container','child-container']) test('real render remounts necessary split change: '+change, () => {
  const f=fixture();let expected=2;
  if(change==='direction')f.tab.tree.d='v';
  if(change==='ratio')f.tab.tree.r=.7;
  if(change==='tree-instance')f.tab.tree=structuredClone(f.tab.tree);
  if(change==='nested'){ const c=f.make('c');f.tab.tree.b={d:'v',r:.5,a:f.tab.tree.b,b:{k:'terminal',id:c.id}};expected=3; }
  if(change==='replacement'){ const old=f.a;const fresh=f.make('a');assert.notEqual(fresh,old); }
  if(change==='replacement-same-element'){const fresh=f.make('a');fresh.el=f.a.el;fresh.host=f.a.host;}
  if(change==='new-generation'){
    const timing=f.env.switchTimings.begin(f.a), generation=f.a.mountGeneration||0;
    for(const phase of ['revealMs','outputFlushMs','outputParsedMs'])f.env.switchTimings.mark(timing,phase);
    f.env.switchTimings.afterGrid(timing,()=>true);
    f.a.release();
    assert.equal(f.a.mountGeneration,generation+1);
    assert.equal(f.env.switchTimings.read(f.a),null,'release also retires diagnostics');
    f.a.revive();
  }
  if(change==='container'){f.view().textContent='';}
  if(change==='child-container'){
    const root=f.view().children[0], [old,sash,b]=root.children, next=f.h('div.split-child');
    next.append(f.a.el);root.replaceChildren(next,sash,b);assert.notEqual(next,old);
  }
  f.reset();f.render();assert.equal(f.counts.paneAppends,expected);
  assert.equal(f.view().querySelectorAll('.pane').length,expected);
  f.reset();f.render();assert.equal(f.counts.paneAppends||0,0,'newly settled structure is retained');
});

test('pending split insertion and removal still rebuild the actual placeholder tree', () => {
  const f=fixture(), pending={tab:f.tab,dir:'v',el:f.h('div.pane')};
  f.env.pendingSplits.set(f.a.key,[pending]);f.reset();f.render();
  assert.equal(f.counts.paneAppends,2);assert.equal(pending.el.isConnected,true);
  f.env.pendingSplits.delete(f.a.key);f.reset();f.render();
  assert.equal(f.counts.paneAppends,2);assert.equal(pending.el.isConnected,false);
  f.reset();f.visit(f.b);assert.equal(f.counts.paneAppends||0,0);
});

test('floating borrow/return remounts the slot while zoom keeps the same split', () => {
  const f=fixture(), float=f.h('div.float'), slot=f.h('div.floating-terminal-slot');
  f.dom.document.body.append(float);float.append(f.a.el);
  f.env.floating={pane:f.a,state:{ctx:'ctx'},slot:()=>slot,show:()=>true};
  f.reset();f.render();assert.equal(f.counts.paneAppends,1);assert.equal(slot.isConnected,true);assert.equal(f.a.el.parentNode,float);
  f.env.floating=null;f.reset();f.render();assert.equal(f.counts.paneAppends,2);assert.equal(slot.isConnected,false);
  const root=f.view().children[0];f.env.zoomed.set(f.tab.id,{key:f.a.key,leaves:leafKeys(f.tab.tree)});f.reset();f.render();
  assert.equal(f.counts.paneAppends||0,0);assert.equal(f.view().classList.contains('zoomed'),true);assert.equal(f.view().children[0],root);
  f.env.zoomed.clear();f.reset();f.render();assert.equal(f.counts.paneAppends||0,0);assert.equal(f.view().classList.contains('zoomed'),false);
});

for(const boundary of ['workspace','host']) test('real '+boundary+' retirement requires remount even with the same pane IDs', () => {
  const f=fixture(), original=f.a.el;
  if(boundary==='workspace')f.api.clearWorkspaceView();else f.api.retireHost('host-a');
  assert.equal(original.isConnected,false);
  if(boundary==='host'){f.host('host-b');f.make('a');f.make('b');}
  else {f.panes.set(f.a.key,f.a);f.panes.set(f.b.key,f.b);f.env.termCtx.set('a','ctx');f.env.termCtx.set('b','ctx');f.spaces.clear();}
  f.reset();f.render();assert.equal(f.counts.paneAppends,2);
  if(boundary==='host')assert.notEqual(f.panes.get(f.a.key).el,original);else assert.equal(f.panes.get(f.a.key).el,original);
  f.reset();f.render();assert.equal(f.counts.paneAppends||0,0);
});

test('reveal/refit/focus ordering keeps synchronous handoff and a newer modal keeps keyboard ownership', () => {
  const f=fixture();f.reset();f.visit(f.b);
  assert.deepEqual(f.trace,['headers','focus:b','focused:terminal:b','reveal:a','refit:a','reveal:b','refit:b','reveal:a','refit:a','reveal:b','refit:b','terminal-will-focus','reveal:b','focus:b','focused:terminal:b','refit:b']);
  const modal=f.h('input');f.dom.document.body.append(modal);
  f.reset();assert.equal(f.api.focusTerminal('a'),true);
  assert.equal(f.dom.document.activeElement,f.a.term.textarea);
  const handed=f.trace.filter(item=>item==='focus:a').length;
  assert.equal(handed,1);modal.focus();f.flush();
  assert.equal(f.dom.document.activeElement,modal);assert.equal(f.counts.paneAppends||0,0);
  assert.equal(f.trace.filter(item=>item==='focus:a').length,handed,'deferred focus does not steal the modal owner');
});

test('UX-26: divider drag and Arrow resize update _splitMount.r without remounting and flush resizeGate on cancel/lostpointercapture/blur', (t) => {
  const f = fixture();
  const winListeners = new Map();
  const win = {
    addEventListener(type, fn) { (winListeners.get(type) || winListeners.set(type, new Set()).get(type)).add(fn); },
    removeEventListener(type, fn) { winListeners.get(type)?.delete(fn); },
    dispatch(type) { for (const fn of [...(winListeners.get(type) || [])]) fn(); },
  };
  const prevWin = globalThis.window;
  globalThis.window = win;
  t.after(() => { if (prevWin === undefined) delete globalThis.window; else globalThis.window = prevWin; });
  let dragEnds = 0;
  const realGate = createResizeGate({ isDragging: () => f.dom.document.body.classList.contains('dragging') });
  const resizeGate = {
    allow: (p) => realGate.allow(p),
    dragEnded() { dragEnds++; realGate.dragEnded(); },
  };
  const dividerCode = section('function splitDivider(', 'function renderEmpty(');
  const env2 = {
    h: f.h, document: f.dom.document, window: win, trackPointer, resizeGate,
    saveUi: noop, saveUiNow: noop, equalizeTab: noop,
  };
  const { splitDivider, bindSplitDivider, dragSash } = vm.runInNewContext(`${dividerCode}\n({ splitDivider, bindSplitDivider, dragSash })`, env2);
  f.env.splitDivider = splitDivider;
  f.env.bindSplitDivider = bindSplitDivider;
  // Force one rebuild so real splitDivider + bindSplitDivider wire the split.
  f.view().textContent = '';
  f.reset();
  f.render();
  assert.equal(f.counts.paneAppends, 2);
  const box = f.view().children[0];
  const sash = box.children[1];
  sash.setPointerCapture = noop;
  box.getBoundingClientRect = () => ({ left: 0, top: 0, width: 1000, height: 500 });

  // 1. Keyboard Arrow resize updates _splitMount.r and keeps mount intact on render().
  f.dom.dispatch(sash, 'keydown', { key: 'ArrowRight' });
  assert.equal(f.tab.tree.r, 0.53);
  assert.equal(box._splitMount.r, 0.53);
  f.reset();
  f.render();
  assert.equal(f.counts.paneAppends || 0, 0, 'Arrow resize must not tear down split on next render');
  assert.equal(f.view().children[0], box);

  // 2. Pointer drag + pointercancel / lostpointercapture / blur each clear body.dragging and flush resizeGate.
  for (const ending of ['pointerup', 'pointercancel', 'lostpointercapture', 'blur']) {
    let flushed = 0;
    const heldPane = { refit() { flushed++; } };
    f.dom.dispatch(sash, 'pointerdown', { pointerId: 1, clientX: 500, clientY: 100 });
    assert.equal(f.dom.document.body.classList.contains('dragging'), true);
    assert.equal(resizeGate.allow(heldPane), false, 'resize held while dragging');
    f.dom.dispatch(sash, 'pointermove', { pointerId: 1, clientX: 650, clientY: 100 });
    assert.equal(f.tab.tree.r, 0.65);
    assert.equal(box._splitMount.r, 0.65);
    const beforeEnds = dragEnds;
    if (ending === 'blur') win.dispatch('blur');
    else f.dom.dispatch(sash, ending, { pointerId: 1 });
    assert.equal(f.dom.document.body.classList.contains('dragging'), false, `${ending} clears body.dragging`);
    assert.equal(dragEnds, beforeEnds + 1, `${ending} invokes resizeGate.dragEnded()`);
    assert.equal(flushed, 1, `${ending} flushes held PTY resize`);
    f.reset();
    f.render();
    assert.equal(f.counts.paneAppends || 0, 0, `drag ending with ${ending} keeps split mounted on next render`);
  }
});

test('UX-26: nested in-place split keeps ancestor _splitMount and outer divider live and syncs close buttons', async (t) => {
  const f = fixture();
  f.dom.Node.prototype.replaceWith = function (...items) {
    const parent = this.parentNode;
    if (!parent) return;
    const at = parent.childNodes.indexOf(this);
    if (at < 0) return;
    this.parentNode = null;
    for (const item of items) { if (item.parentNode) item.remove(); item.parentNode = parent; }
    parent.childNodes.splice(at, 1, ...items);
  };
  const win = { addEventListener: noop, removeEventListener: noop };
  const prevWin = globalThis.window;
  globalThis.window = win;
  t.after(() => { if (prevWin === undefined) delete globalThis.window; else globalThis.window = prevWin; });
  const closeSynced = [];
  const dividerCode = section('function splitDivider(', 'function renderEmpty(');
  const { splitDivider, bindSplitDivider } = vm.runInNewContext(`${dividerCode}\n({ splitDivider, bindSplitDivider })`, {
    h: f.h, document: f.dom.document, window: win, trackPointer, resizeGate: { dragEnded: noop },
    saveUi: noop, saveUiNow: noop, equalizeTab: noop,
  });
  f.env.splitDivider = splitDivider;
  f.env.bindSplitDivider = bindSplitDivider;
  f.view().textContent = '';
  f.render();
  const outerBox = f.view().children[0];
  const outerSash = outerBox.children[1];
  const origRootNode = f.tab.tree;

  // Prepare real split() running in-place on pane 'b' vertically ([A | B] -> [A | (B / C)]).
  const c = f.make('c');
  f.panes.bound().delete(c.key); // split() creates and registers it
  const replaceLeaf = (n, key, repl) => (n.k ? (f.env.paneKey(n) === key ? repl : n) : { ...n, a: replaceLeaf(n.a, key, repl), b: replaceLeaf(n.b, key, repl) });
  const splitEnv = {
    ...f.env,
    leaves, splitEven, replaceLeaf,
    app: { ...f.env.app, terms: new Map([['a', f.a.info], ['b', f.b.info]]), ui: { ctx: 'ctx', contexts: { ctx: f.layout } } },
    focusRef: () => ({ hostID: 'host-a', wsID: 'workspace' }),
    stillFocused: () => true,
    exitPaneZoom: noop, defaultRoot: () => '/repo', withHost: (x) => x,
    focusNextFrame: (fn) => fn(),
    PANE_TYPES: new Map([['terminal', { create: () => c }]]),
    apiFor: () => ({ createTerminalIO: async () => ({ info: { id: 'c', ws: 'workspace', cwd: '/repo', alive: true }, handoff: { close: noop } }) }),
    renderTab: f.api.renderTab, activate: f.api.activate, focusTerminal: f.api.focusTerminal,
    syncPaneCloseButtons: (views) => closeSynced.push([...views]),
    toastError: (_m, e) => { throw e; },
  };
  const splitFn = vm.runInNewContext(section('async function split(key,', '// FT110-01 均分窗格') + '\nsplit', splitEnv);
  const ok = await splitFn(f.b.key, 'v');
  assert.equal(ok, true);
  const rootAfterSplit = f.view().children[0];
  const outerSashAfterSplit = rootAfterSplit.children[1];
  assert.equal(f.tab.tree, origRootNode, 'replaceLeafInPlace keeps ancestor tree node identity');
  assert.equal(rootAfterSplit._splitMount.node, f.tab.tree, 'outer _splitMount.node stays bound to live root');
  assert.equal(closeSynced.length, 1, 'in-place split syncs close buttons on the view');
  assert.equal(c.el._paneMount.pane, c);
  assert.equal(c.el._paneMount.generation, c.mountGeneration);

  // Next renderTab must NOT remount any pane (0 paneAppends) and outer divider still works!
  f.reset();
  f.render();
  assert.equal(f.counts.paneAppends || 0, 0, 'in-place nested split must not remount on next renderTab');
  assert.equal(f.view().children[0], rootAfterSplit);
  f.dom.dispatch(outerSashAfterSplit, 'keydown', { key: 'ArrowLeft' });
  assert.equal(f.tab.tree.r, 0.47, 'outer divider remains bound to live tree node');
  assert.equal(rootAfterSplit._splitMount.r, 0.47);
  f.reset();
  f.render();
  assert.equal(f.counts.paneAppends || 0, 0);
});
