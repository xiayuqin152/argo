import assert from 'node:assert/strict';
export const historyPages = other => ({
 '/history':`<!doctype html><meta charset="utf-8"><title>操作记录</title><label>密码<input id="pw" type="password"></label><label>验证码<input id="otp" autocomplete="one-time-code"></label><label>卡号<select id="cc" autocomplete="cc-number"><option>411111</option></select></label><label>查询<input id="q"></label><label>同意<input id="check" type="checkbox"></label><iframe src="${other()}/history-frame"></iframe>`,
 '/history-frame':'<!doctype html><meta charset="utf-8"><button data-testid="save">保存</button><input aria-label="框内输入">',
});
export function historyCases(env) {
 const find=async q=>(await env.page.find(q)).matches[0].ref;
 const step=async(op,ref,args={})=>{const t=env.page.frames.route(ref);return env.page.frames.call(t,'historyStep',[op,{...args,ref},t.key]);};
 return [
 ['history: password, OTP and cc values never leave the content world',async()=>{
  await env.page.goto(env.A.origin+'/history');
  for(const [q,secret] of [[{label:'密码'},'password'],[{label:'验证码'},'otp'],[{label:'卡号'},'cc_number']]) {
   const ref=await find(q), op=secret==='cc_number'?'select':'fill';
   const r=await step(op,ref,{text:'do-not-record',value:'do-not-record'});
   assert.equal(r.secret,secret);assert.ok(!JSON.stringify(r).includes('do-not-record'));
  }
  await env.page.evaluate(`document.querySelector('#pw').type='text';document.querySelector('#otp').removeAttribute('autocomplete')`);
  for(const [q,secret] of [[{label:'密码'},'password'],[{label:'验证码'},'otp']])assert.equal((await step('fill',await find(q),{text:'changed-secret'})).secret,secret);
  assert.equal(await env.page.evaluate(`typeof __loomAgent+typeof __loomDemo`),'undefinedundefined');
 }],
 ['history: sensitive metadata survives changes before the first Agent write',async()=>{
  await env.page.goto(env.A.origin+'/history');
  const pw=await find({label:'密码'}),otp=await find({label:'验证码'});
  await env.page.evaluate(`document.querySelector('#pw').type='text';document.querySelector('#otp').removeAttribute('autocomplete')`);
  assert.equal((await step('fill',pw,{text:'hidden-before-first-command'})).secret,'password');
  assert.equal((await step('fill',otp,{text:'123456'})).secret,'otp');
 }],
 ['history: exact semantic frame target, checkbox and relative drag',async()=>{
  await env.page.goto(env.A.origin+'/history');await env.page.frames.waitFrames(1);
  const ref=await find({testId:'save'}), r=await step('click',ref);
  assert.equal(r.target.name,'保存');assert.equal(r.target.testId,'save');assert.deepEqual(r.target.framePath,[0]);
  const check=await step('click',await find({label:'同意'}));assert.equal(check.action,'check');assert.equal(check.checked,true);
  const drag=await step('drag',ref,{by:[20,30]});assert.deepEqual(drag.by,[20,30]);assert.equal(drag.target.name,'保存');
 }],
 ['history: focused cross-origin frame is identified without a ref',async()=>{
  await env.page.goto(env.A.origin+'/history');await env.page.frames.waitFrames(1);
  const ref=await find({label:'框内输入'}),at=await env.page.frames.actionPoint(ref,'fill');await env.page.click(at);
  const focus=await env.page.agent('historyFocus');assert.equal(focus.child,'0');
  const t=env.page.frames.route(ref),raw=await env.page.frames.call(t,'historyStep',['type',{text:'你好'},t.key]);
  assert.equal(raw.target.name,'框内输入');assert.deepEqual(raw.target.framePath,[0]);
 }],
 ['history: final input and script bodies use replay-safe facts',async()=>{
  await env.page.goto(env.A.origin+'/history');
  const ref=await find({label:'查询'});
  await env.page.evaluate(`document.querySelector('#q').value='existing'`);
  assert.equal((await step('type',ref,{text:' final'})).text,'existing final');
  const evalStep=await step('eval',ref,{script:'secret script'});
  assert.deepEqual(evalStep.args,{script:'{{script}}'});assert.ok(!JSON.stringify(evalStep).includes('secret script'));
 }],
 ];
}
