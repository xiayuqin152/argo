import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { sendQuestionReply } from '../../js/agent-reply.js';
import * as M from '../../js/delivery-model.js';
import { deliverEach, sendSummary } from '../../js/multisend-model.js';

const read = name => fs.readFileSync(new URL('../../js/'+name, import.meta.url), 'utf8');
const delivery = read('delivery.js'), api = read('api.js');
function part(source, start, end) {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `production section: ${start}`);
  return source.slice(a, b).replace(/^export /gm, '');
}
function deferred() { let resolve; const promise = new Promise(r => { resolve = r; }); return { promise, resolve }; }
const settle = async () => { for (let i=0; i<20; i++) await new Promise(setImmediate); };
const payloads = JSON.parse(fs.readFileSync(new URL('./fixtures/delivery-post-dispatch.json', import.meta.url), 'utf8'));
const evidence = name => structuredClone(payloads[name]);
const save = (name, value) => console.log(name, JSON.stringify(value));
class ApiError extends Error { constructor(status, message, data, request) { super(message); Object.assign(this, {status, data, request}); } }

// Complete production API request/readOnce/createApi + deliver + composer
// perform/renderLast/failed/checkSteer. DOM, pane lookup and transport are
// boundaries. Transport replies are actual ACA Go-handler artifacts.
function composerPage(ev) {
  const dom = createDOM(), {document} = dom;
  const nodes = Object.fromEntries(['last','lastTime','status','lastText','lastRef','lastQueue','lastWithdraw','lastRetry','lastCancel'].map(name => [name, document.createElement(name==='last' ? 'section' : name==='status' ? 'span' : name.startsWith('last') && /Queue|Withdraw|Retry|Cancel/.test(name) ? 'button' : 'span')]));
  for (const [name,node] of Object.entries(nodes)) if (name!=='last') nodes.last.append(node);
  document.body.append(nodes.last);
  const ta = document.createElement('textarea'); ta.value='synthetic receipt/cancellation question'; document.body.append(ta);
  const hostID='host-a', run=ev.after.run, ws='ws', id='receipt-review-terminal';
  const app={ui:{}, wsId:ws, terms:new Map([[id,{agent:{run}}]]), agents:new Map([[run,{run,terminal:id,queued:0,nativeHistory:0}]])};
  const pane={id,hostID,ws,agent:{run},info:{cwd:'/synthetic'}};
  const calls=[], notices=[], answered=[], gate=deferred(), link=deferred(); let first=true;
  const card = app.agents.get(run);
  const question = { kind: 'question', agent: 'private-agent', questionID: 'private-question', text: '哪一个？', options: ['A', 'B'], async: true };
  let linkPaused=ev.waitForLink || ev.requestError==='context canceled';
  const response=data=>({ok:true,status:200,headers:{get:()=>''},text:async()=>JSON.stringify(data)});
  const client={hostID, async fetch(path,init) {
    calls.push({method:init.method,path,attempt:init.headers?.['X-Loom-Attempt']||'',signal:!!init.signal,body:init.body});
    if(init.method==='GET') return response(ev.after);
    if(first) {
      first=false; await gate.promise;
      if ('replyReceipt' in ev) return response(ev.replyReceipt);
      if(ev.requestError==='context canceled') {
        assert.ok(init.signal?.aborted,'the real composer cancel signal aborted the in-flight POST');
        const e=new Error('synthetic caller/transport cancellation after write');e.name='AbortError';throw e;
      }
      throw new Error('synthetic connection ended after host deadline');
    }
    return response(ev.replay);
  }};
  const state={lastView:{at:1,text:ta.value},attempt:null};
  const context={...dom,...nodes,ta,state,app,M,sendQuestionReply,performance,Blob,FormData,Date,console,AbortController,AbortSignal,TextDecoder,setTimeout,clearTimeout,
    REQUEST_TIMEOUT_MS:15000,READ_IDLE_MS:30000,SLOW_READ:{timeoutMs:120000},
    keyHeaders:x=>x,linkState:()=> 'live',linkUnknown:()=>linkPaused,waitLinkLive:async()=>ev.waitForLink ? link.promise : true,
    ApiError,HostError:class extends Error {},noted:x=>x,isDiskCode:()=>false,
    bus:{emit(){}},fetchDown:false,updateConn(){},noteAnswer(){},clearAuthFailed(){},reportUnauthorized(){},pageHostID:()=>hostID,activeHostID:()=>hostID,
    waitingSeenRead:(_host,fn)=>fn(),enc:encodeURIComponent,URLSearchParams,
    hostID,run,ws,id,p:pane,paneOf:()=>pane,targetTerminal:()=>null,
    confirmHanded:async()=>{linkPaused=false;return true;},agentName:x=>x,setQueued(){},toast:x=>notices.push(x),toastError:(prefix,e)=>notices.push(prefix+e.message),errorLine:e=>e.message,
    setTime(){},writesPaused:()=>false,deliverEach,sendSummary,currentSendOwner:()=>true,
    LINK_WAIT_MS:20000,setBusy:busy=>{state.sending=busy;},finishCodeContext(){},finishPins(){},addons:[],settleOwnedDraft:()=>{ta.value='';return null;},draftOwner:{},drops:[],
    pinnedCodeContexts:()=>[],codeContextFor:()=>null,imagesOf:()=>[],questionAnswered(...args){answered.push(args);},newAttemptID:()=>'receipt-review-answer-attempt',hideList(){},
  };
  const ctx=vm.createContext(context);
  vm.runInContext([
    part(api,'function anySignal(', 'export const qs ='),
    part(api,'export const qs =','const enc ='),
    part(api,'export function createApi(', 'const bound ='),
    part(delivery,'export async function deliver(', '// Where a target Agent'),
    part(delivery,'  function showLast(', '  function waitForImages()'),
    part(delivery,'  let steerCheck =', '  const setBusy ='),
    part(delivery,'  async function perform(a) {','\n  // FT59-02:'),
    part(delivery,'  async function answer(card) {','  function retry() {'),
    part(delivery,'  function retry() {','  function insertText('),
    'globalThis.production={createApi,perform,answer,renderLast,checkSteer,retry};',
  ].join('\n'),ctx);
  const hostApi=ctx.production.createApi(client);ctx.apiFor=()=>hostApi;ctx.hostApi=hostApi;
  state.view={last:()=>ctx.production.renderLast()};
  const originalText=ta.value;
  const attempt={id:'receipt-review-attempt',at:1,draft:originalText,textFor:()=>originalText,submit:true,when:'now',images:[],pins:[],done:new Map(),targets:[{terminal:id,run}]};
  state.attempt=attempt;
  return {state,nodes,ta,calls,notices,gate,app,pane,answered,link,card,ctx,addons:context.addons,
    cancel(){state.attempt.wait?.abort();gate.resolve();},
    send:()=>ctx.production.perform(attempt),async retry(){ctx.production.retry();await settle();},
    answer:()=>ctx.production.answer(Object.assign(card, {state:'waiting',ask:question})),
    async refresh(){const q=await hostApi.queue(run);app.agents.set(run,{...app.agents.get(run),queued:q.pending,nativeHistory:q.nativeHistory});await ctx.production.checkSteer();return q;},
  };
}

test('cancel/deadline after definite host ACK stays unknown without POST replay',async t=>{
  for(const name of ['direct-success-cancel','direct-success-deadline']) await t.test(name,async()=>{
    const ev=evidence(name),p=composerPage(ev),pending=p.send();await settle();
    const initialKind='sending';
    assert.equal(p.state.lastView.kind,initialKind);assert.doesNotMatch(p.nodes.status.textContent,/已送达|已发送/);
    assert.equal(p.calls.filter(x=>x.method==='POST').length,1);
    // GET readback can finish before the POST transport reports its failure.
    const before=await p.refresh();assert.equal(before.items.length,0);assert.equal(p.state.lastView.kind,initialKind);
    const cancelVisible=!p.nodes.lastCancel.hidden;
    assert.equal(cancelVisible,false,'POST dispatch ends the promise that waiting can be cancelled without sending');
    if(name.endsWith('cancel'))p.cancel();else p.gate.resolve();
    await pending;
    const failedStatus=p.nodes.status.textContent,failedKind=p.state.lastView.kind,retainedDraft=p.ta.value||p.state.lastView.text;
    await p.refresh();const refreshedStatus=p.nodes.status.textContent;
    assert.equal(p.calls.filter(x=>x.method==='POST').length,1,'no automatic write retry');
    assert.equal(failedKind,'unknown');assert.match(failedStatus,/接收结果未知/);
    assert.equal(refreshedStatus,failedStatus,'empty readback is not a delivery receipt');
    assert.equal(retainedDraft,'synthetic receipt/cancellation question');
    assert.equal(p.ta.value,'','consumed unknown stays inspectable in the original intent, not staged as a new send');
    assert.equal(p.nodes.lastRetry.hidden,true);
    await p.retry();
    assert.equal(p.state.lastView.kind,'unknown');assert.match(p.nodes.status.textContent,/未知/);
    const posts=p.calls.filter(x=>x.method==='POST');assert.equal(posts.length,1,'even an old retry handler must not replay an unknown attempt');
    const observed={scenario:name,hostDurableDelivered:ev.replay.delivered,hostInputOps:ev.inputOps,cancelVisibleAfterLinkRecoveredAndPostStarted:cancelVisible,postSignal:posts[0].signal,failedKind,failedStatus,refreshedStatus,retainedDraft,retryKind:p.state.lastView.kind,retryStatus:p.nodes.status.textContent,postAttempts:posts.map(x=>x.attempt),autoWriteRetry:false};
    save('display-'+name,observed);console.log('DISPLAY_ACK',JSON.stringify(observed));
    assert.notEqual(failedKind,'failed','REGRESSION_FALSE_FAILURE: a lost receipt after durable delivery is displayed as definite sending failure');
  });
});

test('composer answers with a lost or invalid receipt stay unknown without retry',async t=>{
  for (const invalid of [false,true]) await t.test(invalid?'invalid receipt':'lost receipt',async()=>{
    const ev=evidence('direct-success-deadline');if(invalid)ev.replyReceipt={};
    const p=composerPage(ev),pending=p.answer();await settle();p.gate.resolve();await pending;
    assert.equal(p.state.lastView.kind,'unknown','CONTRACT_REPLY_UNKNOWN: dispatched answers cannot become retryable failures');
    assert.equal(p.nodes.lastRetry.hidden,true);assert.equal(p.nodes.lastWithdraw.hidden,true);
    assert.equal(p.state.lastView.text,'synthetic receipt/cancellation question');
    assert.equal(p.state.lastView.attempt,'receipt-review-answer-attempt');
    assert.equal(p.state.lastView.run,ev.after.run);assert.equal(p.state.lastView.hostID,'host-a');
    assert.equal(p.state.lastView.questionID,'private-question');
    assert.equal(p.ta.value,'');await p.retry();
    const writes=p.calls.filter(x=>x.method==='POST');assert.equal(writes.length,1);
    assert.equal(writes[0].attempt,'receipt-review-answer-attempt');assert.match(writes[0].path,/\/reply$/);
  });
});

test('composer answers retain a valid receipt and refuse a changed owner before dispatch',async()=>{
  const ev=evidence('direct-success-deadline');ev.replyReceipt={status:'sent',id:'private-question'};
  const p=composerPage(ev),pending=p.answer();await settle();p.gate.resolve();await pending;
  assert.equal(p.state.lastView.kind,'delivered');assert.equal(p.ta.value,'');
  assert.equal(p.calls.filter(x=>x.method==='POST').length,1);assert.equal(p.nodes.lastRetry.hidden,true);
  const stale=composerPage(ev);stale.pane.agent.run='other-run';await stale.answer();
  assert.equal(stale.calls.filter(x=>x.method==='POST').length,0);
  assert.equal(stale.state.lastView.kind,'failed');assert.equal(stale.nodes.lastRetry.hidden,true);
  await stale.retry();
  assert.equal(stale.calls.filter(x=>x.method==='POST').length,0, 'an interrupted answer cannot be retried as a fresh prompt');
  assert.equal(stale.ta.value,'synthetic receipt/cancellation question');
  assert.equal(stale.state.lastView.run,ev.after.run);assert.equal(stale.state.lastView.questionID,'private-question');
});

for (const change of ['host', 'workspace', 'terminal', 'run', 'question', 'mode', 'text', 'options', 'agent', 'followUp', 'terminalOnly', 'metadata']) {
  test('composer binds a delayed reply to its original question: ' + change, async () => {
    const ev = evidence('direct-success-deadline');
    ev.waitForLink = true;
    ev.replyReceipt = { status: 'sent', id: 'private-question', submittedID: 'review' };
    const p = composerPage(ev), pending = p.answer();
    await settle();
    assert.equal(p.calls.length, 0, 'the transport is waiting for the link');
    const { card } = p;
    if (change === 'host') p.ctx.activeHostID = () => 'other-host';
    if (change === 'workspace') p.app.wsId = 'other-ws';
    if (change === 'terminal') card.terminal = 'other-terminal';
    if (change === 'run') p.pane.agent.run = 'other-run';
    if (change === 'mode') card.state = 'working';
    if (change === 'question') card.ask.questionID = 'q2';
    if (change === 'text') card.ask.text = '新问题';
    if (change === 'options') card.ask.options.reverse();
    if (change === 'agent') card.ask.agent = 'other-agent';
    if (change === 'followUp') card.ask.followUp = true;
    if (change === 'terminalOnly') card.ask.terminalOnly = '请在终端回答';
    if (change === 'metadata') Object.assign(card.ask, { changedSince: 1, unread: false });
    p.link.resolve(true);
    p.gate.resolve();
    await pending;
    const valid = change === 'metadata';
    assert.equal(p.calls.filter(c => c.method === 'POST').length, valid ? 1 : 0);
    assert.equal(p.state.lastView.kind, valid ? 'delivered' : 'failed');
    assert.equal(p.ta.value, valid ? '' : 'synthetic receipt/cancellation question');
    assert.deepEqual(structuredClone(p.answered), valid ? [[ev.after.run, ev.replyReceipt, 'host-a']] : []);
  });
}

// Reuse the repository's complete production dialog/API/agents-feed fixture.
// Only extend the HTTP boundary to return the real Go unknown-resend refusal.
function queuePage(ev){
  const source=fs.readFileSync(new URL('./delivery-queue-refresh.test.mjs',import.meta.url),'utf8');
  let fixture=source.slice(0,source.indexOf("test('successful native hide")).replace(/^import .*;\n/gm,'').replace(/^const read = .*;\n/m,'');
  const old='    return clients.get(hostID);\n  }\n  const sandbox';
  assert.ok(fixture.includes(old));
  fixture=fixture.replace(old,`
    const client=clients.get(hostID);
    if(!client.reviewWrapped){
      client.reviewWrapped=true;const fetch=client.fetch;
      client.fetch=async(path,init)=>{
        if(init.method==='DELETE' && /\\/queue(?:\\?|$)/.test(path)){
          const run=decodeURIComponent(path.split('/')[3]),before=queue(hostID,run),body=JSON.parse(init.body);
          calls.push({hostID,method:init.method,path:queueRoute(path),body});
          setQueue(hostID,run,{...before,items:before.items.filter(x=>!body.ids.includes(x.id))});
          event(hostID,run);return response(queue(hostID,run));
        }
        if(init.method==='POST' && /\\/send(?:\\?|$)/.test(path)){
          calls.push({hostID,method:init.method,path:queueRoute(path),url:path});
          return response({error:'synthetic observed ACA guard: unknown input is never resent'}, ${ev.unknownSendStatus});
        }
        return fetch(path,init);
      };
    }
    return client;
  }
  const sandbox`);
  const confirmCheck='assert.match(text, /不会撤回/);';
  assert.ok(fixture.includes(confirmCheck));
  fixture=fixture.replace(confirmCheck,"assert.match(text, _title === '清空排队消息？' ? /不会送达/ : /不会撤回/);");
  const context={read,fs,vm,assert,createDOM,M,performance,Blob,FormData,Date,console,URLSearchParams,setImmediate,structuredClone,AbortController,AbortSignal};
  vm.runInNewContext(fixture+'\nglobalThis.fixture={page,settle};',context);
  return context.fixture.page();
}

test('unknown PTY readback cannot become Delivered or a repeat terminal write',async()=>{
  const ev=evidence('queued-unknown-cancel'),p=queuePage(ev),run=ev.after.run;
  p.setQueue('host-a',run,ev.initial);await p.boot();await p.open(run);
  p.hold();p.event('host-a',run);await settle();assert.equal(p.held.length,1);
  p.setQueue('host-a',run,ev.after);p.event('host-a',run);p.held[0].resolve();await settle();
  const row=p.current().querySelector('.dq-item');assert.ok(row);assert.doesNotMatch(row.textContent,/已送达/);
  const before=row.textContent,sendButtons=p.current().querySelectorAll('.dq-send-now').length;
  assert.equal(ev.inputOps,1);assert.equal(ev.enterOps,0);assert.equal(ev.unknownSendStatus,409);
  assert.equal(sendButtons,0,'REGRESSION_UNKNOWN_ACTION: current-run deliveryUnknown is rendered as a sendable ordinary queue row');
  assert.match(before,/终端接收结果未知/);assert.match(before,/移除 Argo 记录/);assert.doesNotMatch(before,/立即发送|编辑|撤回/);
  const flush=[...p.current().querySelectorAll('button')].find(x=>x.textContent==='全部立即发送');
  assert.equal(flush.disabled,true);await p.click('全部立即发送');await p.click('清空');
  assert.equal(p.calls.filter(x=>x.method!=='GET').length,0,'unknown cannot be flushed, cleared or resent');
  const reread=await p.readQueue(run);assert.equal(reread.items[0].id,ev.after.items[0].id);assert.deepEqual(JSON.parse(JSON.stringify(reread.items[0].target)),ev.after.items[0].target);
  const observed={readbackID:ev.after.items[0].id,unknown:!!ev.after.items[0].deliveryUnknown,hostInputOps:ev.inputOps,hostEnterOps:ev.enterOps,hostResendStatus:ev.unknownSendStatus,displayText:before,sendButtons,notice:p.notices,pending:p.app.agents.get(run).queued};
  p.confirm(true);await p.hide();
  assert.equal(p.current().querySelectorAll('.dq-item').length,0);
  const deletes=p.calls.filter(x=>x.method==='DELETE');assert.equal(deletes.length,1);
  assert.equal(deletes[0].path,`/api/agents/${run}/queue/${ev.after.items[0].id}`);
  assert.ok(p.notices.some(x=>/已移除 Argo 记录；没有再次发送/.test(x)));
  assert.equal(p.calls.filter(x=>x.method==='POST'||x.method==='PUT').length,0);
  save('display-unknown',observed);console.log('DISPLAY_UNKNOWN',JSON.stringify(observed));p.close();
});

test('transport failure on unknown direct receipt does not claim Delivered or auto retry',async()=>{
  const ev=evidence('direct-unknown-cancel'),p=composerPage(ev),pending=p.send();await settle();p.cancel();await pending;
  await p.refresh();assert.doesNotMatch(p.nodes.status.textContent,/已送达|^已发送/);
  assert.equal(p.calls.filter(x=>x.method==='POST').length,1);assert.equal(ev.inputOps,1);assert.equal(ev.enterOps,0);
  await p.retry();assert.notEqual(p.state.lastView.kind,'delivered');assert.equal(p.calls.filter(x=>x.method==='POST').length,1);
  save('display-direct-unknown',{kind:p.state.lastView.kind,status:p.nodes.status.textContent,hostInputOps:ev.inputOps,hostResendStatus:ev.unknownSendStatus});
});

test('old send/edit/withdraw callbacks cannot act after the same ID refreshes to unknown',async()=>{
  const ev=evidence('queued-unknown-cancel'),p=queuePage(ev),run=ev.after.run;
  p.setQueue('host-a',run,ev.initial);await p.boot();await p.open(run);
  try{
    const old=[...p.current().querySelector('.dq-item').querySelectorAll('button')].filter(x=>['立即发送','编辑','撤回'].includes(x.textContent));
    assert.equal(old.length,3);
    p.setQueue('host-a',run,ev.after);p.event('host-a',run);await settle();
    for(const button of old)await button._on.click();
    assert.equal(p.calls.filter(x=>x.method!=='GET').length,0);
    assert.match(p.current().querySelector('.dq-item').textContent,/终端接收结果未知/);
  }finally{p.close();}
});

test('mixed clear excludes immutable unknown IDs while flush and reorder remain blocked',async()=>{
  const ev=evidence('queued-unknown-cancel'),p=queuePage(ev),run=ev.after.run,unknown=ev.after.items[0];
  const mixed={...ev.after,items:[{id:'pending-a',text:'private pending a'},unknown,{id:'pending-b',text:'private pending b'}]};
  p.setQueue('host-a',run,mixed);await p.boot();await p.open(run);
  try{
    assert.match(M.clearQuestion(mixed),/这 2 条/);
    const flush=[...p.current().querySelectorAll('button')].find(x=>x.textContent==='全部立即发送');
    assert.equal(flush.disabled,true);
    assert.equal(p.current().querySelectorAll('button[aria-label="上移"]').length,0);
    assert.equal(p.current().querySelectorAll('button[aria-label="下移"]').length,0);
    await p.click('全部立即发送');assert.equal(p.calls.filter(x=>x.method==='POST').length,0);
    p.confirm(true);await p.click('清空');
    const writes=p.calls.filter(x=>x.method!=='GET');assert.equal(writes.length,1);assert.equal(writes[0].method,'DELETE');
    assert.deepEqual(JSON.parse(JSON.stringify(writes[0].body.ids)),['pending-a','pending-b']);
    const kept=await p.readQueue(run);assert.equal(kept.items.length,1);assert.equal(kept.items[0].id,unknown.id);
    assert.equal(kept.items[0].deliveryUnknown,unknown.deliveryUnknown);
    assert.deepEqual(JSON.parse(JSON.stringify(kept.items[0].target)),unknown.target);
  }finally{p.close();}
});

test('a clear confirmation for pending cannot remove the same ID after it becomes unknown',async()=>{
  const ev=evidence('queued-unknown-cancel'),p=queuePage(ev),run=ev.after.run;
  p.setQueue('host-a',run,ev.initial);await p.boot();await p.open(run);
  try{
    const confirm=p.holdConfirm(),clearing=p.click('清空');await settle();
    p.setQueue('host-a',run,ev.after);p.event('host-a',run);await settle();
    confirm.resolve(true);await clearing;
    assert.equal(p.calls.filter(x=>x.method!=='GET').length,0);
    assert.equal((await p.readQueue(run)).items[0].id,ev.itemID);
  }finally{p.close();}
});

test('a later local summary error or context change cannot downgrade or replay the original unknown',async()=>{
  const p=composerPage(evidence('direct-success-deadline'));
  p.addons.push({sent(){throw Error('private summary persistence failure');}});
  const pending=p.send();await settle();p.gate.resolve();await pending;
  assert.equal(p.state.lastView.kind,'unknown');assert.equal(p.nodes.lastRetry.hidden,true);
  const original=p.state.attempt,targets=JSON.stringify(original.targets);
  p.pane.agent.run='other-run';p.app.wsId='other-workspace';await p.retry();
  assert.equal(p.calls.filter(x=>x.method==='POST').length,1);
  assert.equal(original.id,'receipt-review-attempt');assert.equal(JSON.stringify(original.targets),targets);
  assert.equal(original.draft,'synthetic receipt/cancellation question');
});

test('UX-20: frozen unknown queue shows 查看终端 + 已核对移除未知记录并继续 (never bogus 去回答) and unblocks pending', async () => {
  const ev = evidence('queued-unknown-cancel'), p = queuePage(ev), run = ev.after.run, unknown = ev.after.items[0];
  const mixed = { ...ev.after, state: 'done', hold: '有接收结果未知的记录', items: [unknown, { id: 'pending-next', text: 'pending after unknown', submit: true }] };
  p.setQueue('host-a', run, mixed); await p.boot(); await p.open(run);
  try {
    assert.equal(p.current().querySelector('.dq-answer'), null, 'non-waiting unknown queue must not show bogus 去回答');
    assert.ok(p.current().querySelector('.dq-inspect-term'), 'non-waiting unknown queue offers 查看终端');
    const clearUnknown = p.current().querySelector('.dq-clear-unknown');
    assert.ok(clearUnknown, 'unknown + pending offers in-banner 已核对，移除未知记录并继续');
    assert.equal(clearUnknown.textContent, '已核对，移除未知记录并继续');
    // Native/unknown single-row confirm copy clarifies unblocking remaining items.
    const rowRemoveBtn = [...p.current().querySelectorAll('.dq-native button')].find(b => b.textContent === '移除 Argo 记录');
    assert.match(rowRemoveBtn.getAttribute('title') || rowRemoveBtn.title || '', /移除后其余排队消息可继续发送/);

    // Simultaneous waiting + unknown: shows BOTH 去回答 AND 已核对，移除未知记录并继续 (not 查看终端).
    p.setQueue('host-a', run, { ...mixed, state: 'waiting' }); p.event('host-a', run); await settle();
    assert.ok(p.current().querySelector('.dq-answer'), 'waiting + unknown keeps 去回答');
    assert.equal(p.current().querySelector('.dq-inspect-term'), null, 'waiting hides 查看终端');
    assert.ok(p.current().querySelector('.dq-clear-unknown'), 'waiting + unknown keeps 已核对，移除未知记录并继续');

    // Back to done + unknown, confirm in-banner recovery removes ONLY unknown and unblocks pending.
    p.setQueue('host-a', run, mixed); p.event('host-a', run); await settle();
    p.confirm(true);
    await p.current().querySelector('.dq-clear-unknown')._on.click();
    await settle();
    const deletes = p.calls.filter(x => x.method === 'DELETE');
    assert.equal(deletes.length, 1);
    assert.equal(deletes[0].path, `/api/agents/${run}/queue/${unknown.id}`);
    const after = await p.readQueue(run);
    assert.deepEqual(Array.from(after.items, x => x.id), ['pending-next'], 'remaining pending message preserved');
    const flush = [...p.current().querySelectorAll('button')].find(x => x.textContent === '全部立即发送');
    assert.equal(flush.disabled, false, 'remaining pending message is unblocked after removing unknown record');
  } finally { p.close(); }
});
