// D69 + review WF-4 + BG1-21: the session view offers remote answers only when
// the server says /reply would take them. FT76-02: each option carries its note.
import test from 'node:test';
import assert from 'node:assert/strict';
import { askChoices, askLabels } from '../../js/ask-model.js';

test('options carry their notes; a terminal-only question shows its reason instead', () => {
  assert.deepEqual(askChoices({ kind: 'question', options: ['重试', '降级'], optionNotes: ['再请求一次', ''] }),
    { options: [{ label: '重试', note: '再请求一次' }, { label: '降级', note: '' }], note: '', step: '' });
  assert.deepEqual(askChoices({ kind: 'question', options: ['是'] }).options, [{ label: '是', note: '' }], 'no notes from an older Argo');
  const reason = '这个 Codex 会话没有关闭审批，审批框不会显示在 loom 里，按键可能落到审批框上：请在终端里回答';
  assert.deepEqual(askChoices({ kind: 'question', options: ['是'], terminalOnly: reason }), { options: [], note: reason, step: '' });
  assert.deepEqual(askChoices(null), { options: [], note: '', step: '' });
  assert.deepEqual(askChoices({ kind: 'question' }), { options: [], note: '', step: '' });
});

test('FT76-04: a request with several questions names the one shown', () => {
  assert.equal(askChoices({ kind: 'question', options: ['a'], index: 1, count: 3 }).step, '第 2/3 题');
  assert.equal(askChoices({ kind: 'question', options: ['a'] }).step, '', 'one question has no step');
  assert.equal(askChoices({ kind: 'question', options: ['a'], count: 3, terminalOnly: '从这一题起请在终端里回答' }).step, '第 1/3 题', 'the step stays beside a terminal-only note');
});

// FT76-01: a plan approval is a permission (approved in the terminal only)
// whose plan can be read; an ordinary permission has nothing to read.
test('a plan approval offers 查看计划, never an approval key', () => {
  const plan = askChoices({ kind: 'permission', text: '批准计划：修复登录超时', plan: 'toolu_p1', options: ['Yes'] });
  assert.deepEqual(plan, { options: [], note: '计划只在终端里批准；可以先在这里看看计划', plan: 'toolu_p1', step: '' });
  assert.equal(askChoices({ kind: 'permission', text: '运行 go test' }).plan, undefined);
  // The server marks every permission terminalOnly (BG1-21); a plan approval still offers its plan.
  assert.equal(askChoices({ kind: 'permission', plan: 'toolu_p1', terminalOnly: '这是权限请求，不接受远程回答：请在终端里批准或拒绝' }).plan, 'toolu_p1');
  assert.equal(askChoices({ kind: 'question', plan: 'x', options: ['A'] }).plan, undefined, 'only a permission is a plan approval');
});

// FT62-02: a permission request is approved, not answered.
test('a permission request is titled 等你批准 and sends you to the terminal to approve', () => {
  assert.deepEqual(askLabels({ kind: 'permission', text: '运行 go test' }), { title: '等你批准', go: '去终端批准' });
  assert.deepEqual(askLabels({ kind: 'permission', plan: 'toolu_p1' }), { title: '等你批准', go: '去终端批准' });
  assert.deepEqual(askLabels({ kind: 'question', terminalOnly: '请在终端里回答' }), { title: '等你回答', go: '去终端回答' });
});

test('only preview and review steps require an option, independent of translated labels', () => {
  const normal = { kind: 'question', questionID: 'id#1', count: 2, index: 1, options: ['提交答案'] };
  assert.equal(!!askChoices(normal).optionsOnly, false);
  assert.equal(askChoices({ ...normal, questionID: 'id#2', options: ['Submit'] }).optionsOnly, true);
  assert.equal(askChoices({ kind: 'question', questionID: 'q', preview: true, options: ['A', 'B'] }).optionsOnly, true);
  assert.equal(!!askChoices({ ...normal, terminalOnly: '终端' }).optionsOnly, false);
});
