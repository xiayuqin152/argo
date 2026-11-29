import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import {createDOM} from './support/overlay-dom.mjs';
import * as T from '../../js/team-model.js';
import * as C from '../../js/consult-model.js';
import * as D from '../../js/delivery-model.js';
import {sendSummary} from '../../js/multisend-model.js';

const read = name => fs.readFileSync(new URL('../../js/' + name, import.meta.url), 'utf8');
function section(name, start, end) {
  const source = read(name), a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a);
  return source.slice(a, b).replace(/^export /gm, '');
}
const results = [
  ['unknown', {ok:true,unknown:true,delivered:false}, /未知/],
  ['pasted', {ok:true,pasted:true,delivered:false}, /已粘贴.*终端确认/],
  ['native accepted', {ok:true,native:{state:'accepted'},item:{native:{state:'accepted'}}}, /Codex 已接收/],
  ['native unknown', {ok:true,native:{state:'unknown'},item:{native:{state:'unknown'}}}, /接收结果未知/],
  ['queued', {ok:true,queued:true,queue:{state:'working',hold:'private busy'}}, /已排队/],
  ['delivered', {ok:true,delivered:true}, /已发送新版说明/],
];
const tick = () => new Promise(setImmediate);

function leadPage(deliver, stored = new Map(), options = {}) {
  const dom = createDOM(), headers = [], run = 'private-lead';
  let focused = true, reads = 0, sends = 0;
  const pane = {run,hostID:'private-host'}, detail = {leadPrompt:{current:'private-hash',started:'old-hash'}};
  const context = vm.createContext({...dom,T,sendSummary,teamHeaderExtras:headers,
    apiFor:hostID => ({runLeadPrompt:async run => {
      reads++;const hash=detail.leadPrompt.current;
      return options.readPrompt ? options.readPrompt({hostID,run,hash}) : {hash,text:'private prompt'};
    }}),
    sessionStorage:{getItem:key => stored.get(key) ?? null,setItem:(key,value) => stored.set(key,value)},
    focusRef:() => ({hostID:pane.hostID,wsID:'private-ws'}),
    stillFocused:scope => focused && scope.hostID === pane.hostID,
    toastError:() => assert.fail('no read error'),
    listen:(node,type,fn) => {node._on ??= {};node._on[type] = fn;},
    deliver:async options => {sends++;return deliver(options);},
  });
  vm.runInContext(section('util.js','export function h(','export const $ =') + '\n' +
    section('team.js','const LEAD_SENT =','// ---------- task cards ----------'),context);
  const render = () => {
    const node = headers[0](pane,detail);
    dom.document.body.replaceChildren(node);return node;
  };
  pane.render = render;
  const original = render(), click = () => original.querySelector('button')._on.click();
  return {stored,pane,click,render,text:() => dom.document.body.textContent,
    button:() => dom.document.body.querySelector('button'),
    get reads(){return reads;},get sends(){return sends;},leave(){focused = false;},
    select({run=pane.run,hostID=pane.hostID,hash=detail.leadPrompt.current}) {
      pane.run=run;pane.hostID=hostID;detail.leadPrompt.current=hash;return render();
    }};
}

for (const [name,result,pattern] of results) test(`lead prompt persists ${name} and consumes old callbacks`,async() => {
  const p = leadPage(async() => result);
  await p.click();p.render();
  assert.match(p.text(),pattern);assert.equal(p.button(),null);
  if (!result.delivered) assert.doesNotMatch(p.text(),/已发送新版说明/);
  await p.click();assert.equal(p.sends,1);assert.equal(p.reads,1);
  const reopened = leadPage(async() => assert.fail('consumed prompt cannot be sent again'),p.stored);
  assert.match(reopened.text(),pattern);assert.equal(reopened.button(),null);
  assert.equal(reopened.sends,0);
});

test('lead prompt notSent leaves an explicit retry available',async() => {
  const p = leadPage(async() => ({ok:false,notSent:true}));
  await p.click();assert.equal(p.button().disabled,false);assert.equal(p.stored.size,0);
  await p.click();assert.equal(p.sends,2);
});

test('lead prompt retains the original consumed receipt after its view or owner changes',async() => {
  let resolve;
  const result = new Promise(done => {resolve = done;});
  const p = leadPage(() => result), sending = p.click();await tick();
  assert.equal(p.sends,1);
  await p.click();assert.equal(p.sends,1,'duplicate in-flight callback cannot send');
  p.pane.run = 'other-run';p.leave();
  resolve({ok:true,unknown:true});await sending;
  const reopened = leadPage(async() => assert.fail('original unknown cannot replay'),p.stored);
  assert.match(reopened.text(),/未知/);assert.equal(reopened.button(),null);
  assert.equal(p.stored.has('loom.leadPromptSent.other-run'),false);
});

function deferred() {
  let resolve, reject;
  const promise = new Promise((yes,no) => {resolve=yes;reject=no;});
  return {promise,resolve,reject};
}

for (const [name,result,pattern] of results) test(`rebuilt lead header shares the pending ${name} intent`,async() => {
  const gate=deferred(),p=leadPage(() => gate.promise),first=p.click();
  await tick();p.render();
  assert.equal(p.button().disabled,true);
  await p.button()._on.click();
  assert.equal(p.sends,1);assert.equal(p.reads,1);
  gate.resolve(result);await first;
  assert.match(p.text(),pattern);assert.equal(p.button(),null);
  await p.click();assert.equal(p.sends,1);
});

test('rebuilt lead header can retry only after its pending send is notSent',async() => {
  const gate=deferred();
  let sends=0;
  const p=leadPage(() => ++sends===1 ? gate.promise : {ok:true,delivered:true});
  const first=p.click();await tick();p.render();
  assert.equal(p.button().disabled,true);
  gate.resolve({ok:false,notSent:true});await first;
  assert.equal(p.button().disabled,false);assert.equal(p.stored.size,0);
  await p.button()._on.click();
  assert.equal(p.sends,2);assert.match(p.text(),/已发送新版说明/);
});

for (const outcome of ['resolved','rejected']) test(`rebuilt lead header releases a ${outcome} pre-dispatch read`,async() => {
  const gate=deferred();
  let reads=0;
  const p=leadPage(async() => ({ok:true,delivered:true}),new Map(),{
    readPrompt:({hash}) => ++reads===1 ? gate.promise : {hash,text:'private prompt'},
  });
  const first=p.click();p.render();
  assert.equal(p.button().disabled,true);
  await p.button()._on.click();assert.equal(p.reads,1);
  if (outcome==='resolved') gate.resolve({hash:'private-hash',text:'private prompt'});
  else gate.reject(new Error('private prompt read failure'));
  await first;
  assert.equal(p.sends,0);assert.equal(p.button().disabled,false);
  await p.button()._on.click();assert.equal(p.sends,1);assert.equal(p.reads,2);
});

for (const axis of ['hostID','run','hash']) {
  const original={hostID:'private-host',run:'private-lead',hash:'private-hash'};
  const next={...original,[axis]:'next-'+axis};
  for (const late of ['notSent','unknown']) test(`late lead ${late} keeps the newer ${axis} intent intact`,async() => {
    const oldGate=deferred(),newGate=deferred(),calls=[];
    const p=leadPage(options => {
      calls.push(options);return calls.length===1 ? oldGate.promise : newGate.promise;
    });
    const first=p.click();await tick();
    p.select(next);
    const second=p.button()._on.click();await tick();
    assert.equal(p.sends,2);
    assert.deepEqual(calls.map(({hostID,run}) => [hostID,run]),
      [[original.hostID,original.run],[next.hostID,next.run]]);
    if (late==='notSent') {
      oldGate.resolve({ok:false,notSent:true});await first;
      assert.equal(p.button().disabled,true);
      await p.button()._on.click();assert.equal(p.sends,2);
    }
    newGate.resolve({ok:true,native:{state:'accepted'},item:{native:{state:'accepted'}}});
    await second;
    const saved=p.stored.get('loom.leadPromptSent.'+next.run);
    if (late==='unknown') {oldGate.resolve({ok:true,unknown:true});await first;}
    assert.match(p.text(),/Codex 已接收/);assert.doesNotMatch(p.text(),/已发送新版说明/);
    assert.equal(p.button(),null);
    assert.equal(p.stored.get('loom.leadPromptSent.'+next.run),saved);
    p.select(original);
    if (late==='unknown') {
      assert.match(p.text(),/未知/);assert.equal(p.button(),null);
    } else assert.equal(p.button().disabled,false);
    assert.equal(p.sends,2);
  });
}

for (const phase of ['pending','consumed']) test(`lead fetched version blocks the same payload from another detail while ${phase}`,async() => {
  const gate=deferred();
  const p=leadPage(() => gate.promise,new Map(),{
    readPrompt:() => ({hash:'fetched-hash',text:'private fetched prompt'}),
  });
  const first=p.click();await tick();
  assert.equal(p.sends,1);
  if (phase==='consumed') {gate.resolve({ok:true,unknown:true});await first;}
  p.select({hash:'another-detail-hash'});
  await p.button()._on.click();
  assert.equal(p.reads,2);assert.equal(p.sends,1,'same actual payload must not be sent again');
  if (phase==='pending') {gate.resolve({ok:true,unknown:true});await first;}
  p.select({hash:'fetched-hash'});
  assert.match(p.text(),/未知/);assert.equal(p.button(),null);
  await p.click();assert.equal(p.sends,1);
});

test('lead fetched version releases only a notSent attempt for explicit retry',async() => {
  const gate=deferred();
  let sends=0;
  const p=leadPage(() => ++sends===1 ? gate.promise : {ok:true,delivered:true},new Map(),{
    readPrompt:() => ({hash:'fetched-hash',text:'private fetched prompt'}),
  });
  const first=p.click();await tick();p.select({hash:'fetched-hash'});
  assert.equal(p.button().disabled,true);
  gate.resolve({ok:false,notSent:true});await first;
  assert.equal(p.button().disabled,false);assert.equal(p.stored.size,0);
  await p.button()._on.click();
  assert.equal(p.sends,2);assert.match(p.text(),/已发送新版说明/);
});

test('lead fetched unknown consumes its actual version while a genuinely new payload can send',async() => {
  const p=leadPage(async() => ({ok:true,unknown:true}),new Map(),{
    readPrompt:({hash}) => ({hash:hash==='private-hash'?'fetched-hash':hash,text:'private versioned prompt'}),
  });
  await p.click();
  p.select({hash:'fetched-hash'});
  assert.match(p.text(),/未知/);assert.equal(p.button(),null);
  p.select({hash:'new-payload-hash'});
  await p.button()._on.click();
  assert.equal(p.sends,2);assert.match(p.text(),/未知/);assert.equal(p.button(),null);
});

function followupPage(result) {
  const run = 'private-consult', followDrafts = new Map([[run,'private followup']]), notices = [];
  const record = {id:'private-record',targets:[{run,name:'Private Lead',replies:[{id:'private-reply'}]}]};
  let sends = 0, saves = 0;
  const context = vm.createContext({M:C,sendSummary,followDrafts,
    textSize:D.textSize,TEXT_MAX:D.TEXT_MAX,at:{wsID:'private-ws'},
    current:() => record,agentOf:() => ({run,autonomy:'readonly'}),
    hostApi:{addConsultReply:async() => {saves++;return {item:record};}},
    apply(){},render(){},schedulePoll(){},say:text => notices.push(text),errorLine:e => e.message,
    deliverOne:async() => {sends++;return result;},
  });
  vm.runInContext('let busy=false,confirm=null,followRun="";\n' +
    section('consult.js','  async function startFollowup(','  async function retryRead(') + '\nglobalThis.send=startFollowup;',context);
  return {followDrafts,notices,run,send:() => context.send(run,true),get sends(){return sends;},get saves(){return saves;}};
}

for (const [name,result,leadPattern] of results) test(`consult followup keeps ${name} in its final summary`,async() => {
  const p = followupPage(result);await p.send();
  const text = p.notices.at(-1), pattern = result.delivered ? /已追问 Private Lead/ : leadPattern;
  assert.match(text,pattern);
  if (!result.delivered) assert.doesNotMatch(text,/已追问/);
  assert.equal(p.followDrafts.has(p.run),false);
  await p.send();assert.equal(p.sends,1);assert.equal(p.saves,1);
});

for (const [name,result,pattern] of results.filter(([name]) => name === 'unknown' || name === 'pasted' || name === 'native accepted')) {
  test(`consult ${name} cannot hide a result persistence failure with a success sentence`,async() => {
    const p = followupPage({...result,recordError:'private metadata failure'});await p.send();
    assert.match(p.notices.at(-1),pattern);assert.match(p.notices.at(-1),/投递结果保存失败：private metadata failure/);
    assert.doesNotMatch(p.notices.at(-1),/已追问/);assert.equal(p.followDrafts.has(p.run),false);
    await p.send();assert.equal(p.sends,1);
  });
}
