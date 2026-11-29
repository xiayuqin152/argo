import test from 'node:test';
import assert from 'node:assert/strict';
import { demoDraft, demoMarkdown, variables } from '../../js/browser-demo.js';
const demo={version:1,url:'https://a.test/?token=***',steps:[{action:'fill',target:{testId:'pw',role:'textbox',name:'密码',css:'#pw',framePath:[0,1]},text:'{{password}}',secret:'password'},{action:'upload',target:{role:'button',name:'附件',css:'#file',framePath:[]},files:['report.csv'],paths:['{{file_1}}']},{action:'wait',target:{role:'status',name:'保存成功',css:'#ok',framePath:[]},state:'visible',optional:true}]};
test('demoMarkdown includes step commands, semantic frame paths and variables',()=>{
 const md=demoMarkdown(demo,"/private/path with space/a'b/demo.json");
 for(const s of ['frame [0,1]','testid="pw"','role=textbox','name="密码"','CSS="#pw"',"--from 2 --to 2",'--var password=','--var file_1=','只记录名称','保存成功','可选','--dry-run']) assert.ok(md.includes(s),s);
 assert.ok(md.includes("'\\''"),'shell quote');assert.deepEqual(variables(demo),['password','file_1']);
 assert.equal(demoDraft('/private/demo.md','/private/demo.json'),'@/private/demo.md @/private/demo.json 按这个演示做：');
});

test('FT127-01: review deletes steps and turns typed values into variables, never secrets', async () => {
  const { canVariable, editDemo, validVarName } = await import('../../js/browser-demo.js');
  const d = { version: 1, url: 'https://a.test/', steps: [
    { action: 'click', target: { name: '菜单' } },
    { action: 'fill', target: { name: '客户 ID' }, text: 'C-10086' },
    demo.steps[0],
    { action: 'select', target: { name: '地区' }, values: ['华东'] },
    { action: 'fill', target: { name: '已是变量' }, text: '{{who}}' },
  ] };
  assert.deepEqual(d.steps.map(canVariable), [false, true, false, true, false]);
  const out = editDemo(d, { deleted: new Set([0]), vars: new Map([[1, 'customer_id'], [2, 'nope'], [3, 'region'], [4, 'bad name']]) });
  assert.deepEqual(out.steps.map((s) => s.text ?? s.values?.[0] ?? s.action), ['{{customer_id}}', '{{password}}', '{{region}}', '{{who}}']);
  assert.deepEqual(variables(out), ['customer_id', 'password', 'region', 'who']);
  assert.equal(d.steps[1].text, 'C-10086', 'the recording itself is not changed');
  assert.deepEqual(['a', '_b2', '2x', 'a-b', ''].map(validVarName), [true, true, false, false, false]);
});

test('FT127-02: library names, ids and the replay command', async () => {
  const { defaultDemoName, newDemoId, replayCommand } = await import('../../js/browser-demo.js');
  const day = new Date(2026, 10, 6, 23, 59);
  assert.equal(defaultDemoName(' 结算 ', 'https://a.test/x', day), '结算 2026-11-06');
  assert.equal(defaultDemoName('', 'https://a.test:8443/x', day), 'a.test:8443 2026-11-06');
  assert.equal(defaultDemoName('', 'not a url', day), '演示 2026-11-06');
  assert.match(newDemoId(), /^d[0-9a-z]{12}$/);
  assert.equal(replayCommand("demo:客户's [*?]", ['password']), "argo browser replay 'demo:客户'\\''s [*?]' --var password='{{password}}'");
});
