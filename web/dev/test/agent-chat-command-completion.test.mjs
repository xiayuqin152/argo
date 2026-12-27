import test from 'node:test';
import assert from 'node:assert/strict';
import { projectChat, toolPresentation } from '../../js/agent-chat-tools-model.js';

const call = (command = 'true') => ({
  id: 'fc_0', call: 'call_0', type: 'tool', name: 'exec_command', text: JSON.stringify({ cmd: command }),
});
// ChatRecord marks only real item_completed CommandExecution rows. Empty Output,
// false Failed and nil Exit still disappear under Go's json omitempty tags.
const execution = (command = 'true', fields = {}) => ({
  id: 'call_0', call: 'call_0', type: 'tool', name: 'exec_command', text: JSON.stringify({ cmd: command }), completed: true, ...fields,
});
const toolsOf = (page) => page.groups.flatMap((group) => group.children || []).filter((item) => item.type === 'tool');

test('completed Codex commands with omitted empty outcomes are done and paired', () => {
  const command = execution();
  assert.equal(toolPresentation(command).done, true, 'an independent completed command is not pending');
  const views = toolsOf(projectChat([call(), command]));
  assert.equal(views.length, 1, 'the completed native execution pairs with its function call');
  assert.equal(views[0].id, 'fc_0');
  assert.equal(views[0].done, true);
  assert.equal(views[0].completed, true);
  assert.equal(views[0].output, '');
  assert.equal(views[0].exit, null);
  assert.equal(views[0].failed, false);
});

test('failed Codex commands without an exit code are still done', () => {
  const command = execution('false', { failed: true });
  assert.equal(toolPresentation(command).done, true);
  const views = toolsOf(projectChat([call('false'), command]));
  assert.equal(views.length, 1);
  assert.equal(views[0].done, true);
  assert.equal(views[0].completed, true);
  assert.equal(views[0].failed, true);
  assert.equal(views[0].exit, null);
});

test('completion inference does not pair mismatched commands or code-mode scripts', () => {
  const mismatch = toolsOf(projectChat([call('echo expected'), execution('echo other', { output: 'other', exit: 1, failed: true })]));
  assert.equal(mismatch.length, 2);
  assert.equal(mismatch[0].done, false);
  assert.equal(mismatch[0].failed, false);
  assert.equal(mismatch[1].output, 'other');
  assert.equal(mismatch[1].failed, true);

  const script = { id: 'fc_script', call: 'call_script', type: 'tool', name: 'functions.exec', text: 'text(await tools.exec_command({cmd:"true"}))' };
  const nested = execution();
  const views = toolsOf(projectChat([script, nested]));
  assert.equal(views.length, 2);
  assert.equal(views[0].done, false);
  assert.equal(views[1].done, true);
});

test('pending exec_command calls with equal or missing IDs are not completions', () => {
  const pending = [
    { id: 'id', call: 'id', type: 'tool', name: 'exec_command', text: '{"cmd":"true"}' },
    { id: '', call: '', type: 'tool', name: 'exec_command', text: '{"cmd":"true"}' },
    { type: 'tool', name: 'exec_command', text: '{"cmd":"true"}' },
    { id: undefined, call: undefined, type: 'tool', name: 'exec_command', text: '{"cmd":"true"}' },
  ];
  for (const tool of pending) {
    assert.equal(toolPresentation(tool).done, false, `direct ${tool.id}`);
    const views = toolsOf(projectChat([tool]));
    assert.equal(views.length, 1);
    assert.equal(views[0].done, false, `projected ${tool.id}`);
    assert.equal(views[0].completed, undefined);
  }
});

test('FileChange uses explicit completion while pending apply_patch stays pending', () => {
  const change = {
    id: 'fc', call: 'fc', type: 'tool', name: '文件改动', completed: true,
    text: '{"x.go":{"type":"update","unified_diff":"@@ -1 +1 @@\\n-old\\n+new"}}',
    diff: '@@ -1 +1 @@\n-old\n+new',
  };
  for (const failed of [undefined, true]) {
    const view = toolPresentation({ ...change, ...(failed === undefined ? {} : { failed }) });
    assert.equal(view.done, true);
    assert.equal(view.failed, failed === true);
    assert.equal(view.diff, change.diff);
    assert.equal(view.output, '');
  }
  const pending = { id: 'toolu_0', call: 'toolu_0', type: 'tool', name: 'apply_patch', text: change.diff };
  assert.equal(toolPresentation(pending).done, false);
  assert.equal(toolPresentation({ ...change, completed: undefined, text: 'item_completed' }).done, false);
});
