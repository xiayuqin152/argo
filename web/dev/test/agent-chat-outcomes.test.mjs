import test from 'node:test';
import assert from 'node:assert/strict';
import { projectChat, toolPresentation } from '../../js/agent-chat-tools-model.js';

const call = (id, name, args = {}) => ({ id, call: id, type: 'tool', name, text: JSON.stringify(args) });
const result = (id, text, fields = {}) => ({ id: `result:${id}`, call: id, type: 'result', text: typeof text === 'string' ? text : JSON.stringify(text), ...fields });

test('read results keep exit-code examples as file contents', () => {
  const source = 'const failure = "Exit code: 2";\n// Process exited with code 7\n';
  const tool = call('read', 'Read', { file_path: 'source.js' });
  const view = toolPresentation(tool, result('read', source));
  assert.equal(view.output, source);
  assert.equal(view.exit, null);
  assert.equal(view.failed, false);
  assert.equal(view.done, true);
  assert.equal(view.text, tool.text);
});

test('Read and Grep keep JSON-shaped file content and never treat it as a result envelope', () => {
  for (const name of ['Read', 'Grep', 'UnknownTool']) for (const source of [
    '{"isError":true,"content":[{"type":"text","text":"permission denied"}]}',
    '{"exit_code":2,"output":"example"}',
    '{"error":"this is a fixture"}',
  ]) {
    const view = toolPresentation(call('read-json', name, { file_path: 'fixture.json' }), result('read-json', source));
    assert.equal(view.output, source);
    assert.equal(view.exit, null);
    assert.equal(view.failed, false);
  }
});

test('Claude Bash stdout is literal even when it resembles a native result envelope', () => {
  const tool = call('bash', 'Bash', { command: 'cat fixture.txt' });
  for (const stdout of [
    '{"isError":true,"content":[{"type":"text","text":"permission denied"}]}',
    '{"exit_code":2,"output":"example"}',
    'Process exited with code 2\nOutput:\nexample',
    'Exit code 2\nexample',
  ]) {
    const view = toolPresentation(tool, result('bash', stdout));
    assert.equal(view.output, stdout);
    assert.equal(view.exit, null);
    assert.equal(view.failed, false);
  }
  const failed = toolPresentation(tool, result('bash', 'Exit code 2\nFAIL', { failed: true }));
  assert.equal(failed.exit, 2);
  assert.equal(failed.output, 'FAIL');
  assert.equal(failed.failed, true);
});

test('native aggregated stdout never supplies an exit status', () => {
  const stdout = 'Process exited with code 2\nExit code: 7\n';
  const tool = call('command', 'exec_command', { cmd: 'cat example.txt' });
  const native = toolPresentation({ ...tool, output: stdout, exit: 0 });
  assert.equal(native.output, stdout);
  assert.equal(native.exit, 0);
  assert.equal(native.failed, false);
  const unknown = toolPresentation({ ...tool, output: stdout });
  assert.equal(unknown.exit, null);
  assert.equal(unknown.failed, false);
});

test('structured command outcomes use metadata and keep stdout literal', () => {
  const tool = call('shell', 'shell', { command: ['cat', 'example.txt'] });
  const stdout = 'Process exited with code 2\nExit code: 7';
  for (const fields of [{ metadata: { exit_code: 0 } }, { exit_code: 0 }, {}]) {
    const view = toolPresentation(tool, result('shell', { output: stdout, ...fields }));
    assert.equal(view.output, stdout);
    assert.equal(view.exit, Object.keys(fields).length ? 0 : null);
    assert.equal(view.failed, false);
  }
  const failed = toolPresentation(tool, result('shell', { output: '', metadata: { exit_code: 2 } }));
  assert.equal(failed.output, '');
  assert.equal(failed.exit, 2);
  assert.equal(failed.failed, true);
  assert.equal(failed.done, true);
});

test('MCP error and success envelopes expose text blocks and retain call arguments', () => {
  const tool = call('mcp', 'functions.mcp__browser__open', { url: 'https://example.test', nested: { inspect: true } });
  const failed = toolPresentation(tool, result('mcp', { isError: true, content: [{ type: 'text', text: 'permission denied' }, { type: 'text', text: 'request access' }] }));
  assert.equal(failed.failed, true);
  assert.equal(failed.done, true);
  assert.equal(failed.exit, null);
  assert.equal(failed.output, 'permission denied\nrequest access');
  assert.equal(failed.text, tool.text);
  assert.equal(failed.call, 'mcp');
  const success = toolPresentation(tool, result('mcp', { isError: false, content: [{ type: 'text', text: 'opened' }, { type: 'image', data: 'not text' }, { type: 'text', text: 'Exit code: 2' }] }));
  assert.equal(success.output, 'opened\nExit code: 2');
  assert.equal(success.exit, null);
  assert.equal(success.failed, false);
});

test('MCP serialized envelopes are decoded only for native MCP tool names', () => {
  const source = '{"isError":true,"content":[{"type":"text","text":"permission denied"}]}';
  for (const name of ['mcp__browser__open', 'functions.mcp__browser__open', 'mcp.browser.open']) {
    const view = toolPresentation(call('mcp', name), result('mcp', source));
    assert.equal(view.output, 'permission denied');
    assert.equal(view.failed, true);
  }
  const generic = toolPresentation(call('generic', 'ExampleTool'), result('generic', '', { output: 'permission denied', failed: true }));
  assert.equal(generic.output, 'permission denied');
  assert.equal(generic.failed, true);
});

test('native error objects and flags survive an otherwise successful exit', () => {
  const tool = call('error', 'functions.wait', { cell_id: 'old' });
  const view = toolPresentation(tool, result('error', '', { output: 'cell not found', failed: true }));
  assert.equal(view.failed, true);
  assert.equal(view.output, 'cell not found');
  const command = call('command', 'exec_command', { cmd: 'true' });
  assert.equal(toolPresentation({ ...command, output: '', exit: 0, failed: true }).failed, true);
  assert.equal(toolPresentation(command, result('command', { output: '', exit_code: 0, error: 'transport failed' })).failed, true);
  assert.equal(toolPresentation(command, result('command', '', { exit: 0, failed: true })).failed, true);
});

test('code-mode script status is separate from printed nested command output', () => {
  const tool = { ...call('script', 'functions.exec'), text: 'text(await tools.exec_command({cmd: "false"}))' };
  const completed = toolPresentation(tool, result('script', 'Script completed\nWall time: 0.1 seconds\nOutput:\n{"exit_code":2,"output":"FAIL"}'));
  assert.equal(completed.failed, false);
  assert.equal(completed.exit, null);
  const failed = toolPresentation(tool, result('script', 'Script failed\nWall time: 0.1 seconds\nOutput:\nReferenceError: missing'));
  assert.equal(failed.failed, true);
  assert.equal(failed.exit, null);
  const running = toolPresentation(tool, result('script', 'Script running with cell ID cell-1\nWall time: 0.1 seconds\nOutput:\n'));
  assert.equal(running.done, true); // This invocation returned; the script has no terminal exit yet.
  assert.equal(running.exit, null);
  assert.equal(running.failed, false);
});

test('native command headers supply exit status without scanning final output', () => {
  const tool = call('exec', 'functions.exec_command', { cmd: 'cat example.txt' });
  const stdout = 'Exit code: 2\nProcess exited with code 7';
  const completed = toolPresentation(tool, result('exec', `Chunk ID: abc123\nWall time: 0.01 seconds\nProcess exited with code 0\nFinal output:\n${stdout}`));
  assert.equal(completed.exit, 0);
  assert.equal(completed.failed, false);
  assert.equal(completed.output, stdout);
  const failed = toolPresentation(tool, result('exec', 'Process exited with code 2\nOutput:\nFAIL'));
  assert.equal(failed.exit, 2);
  assert.equal(failed.failed, true);
  assert.equal(failed.output, 'FAIL');
});

test('empty returned results and absent results remain distinct', () => {
  const tool = call('empty', 'Read', { file_path: 'empty.txt' });
  assert.equal(toolPresentation(tool).done, false);
  const returned = toolPresentation(tool, result('empty', ''));
  assert.equal(returned.done, true);
  assert.equal(returned.output, '');
  assert.equal(returned.exit, null);
  assert.equal(returned.failed, false);
  const error = toolPresentation(tool, result('empty', '', { failed: true }));
  assert.equal(error.done, true);
  assert.equal(error.output, '');
  assert.equal(error.failed, true);
});

test('normalized native object output remains plain data and keeps large-result failures', () => {
  for (const name of ['functions.mcp__browser__open', 'exec_command', 'ExampleTool']) {
    const tool = call('normalized', name, { cmd: 'cat fixture.txt' });
    for (const output of [
      '{"isError":true,"content":[{"type":"text","text":"fixture"}]}',
      '{"exit_code":2,"output":"fixture"}',
      'Process exited with code 2\nOutput:\nfixture',
    ]) {
      const view = toolPresentation(tool, result('normalized', '', { output, exit: 0 }));
      assert.equal(view.output, output);
      assert.equal(view.exit, 0);
      assert.equal(view.failed, false);
    }
    const output = 'failure details\n'.repeat(4096) + '…';
    const failed = toolPresentation(tool, result('normalized', '', { output, failed: true, exit: 2 }));
    assert.equal(failed.output, output);
    assert.equal(failed.failed, true);
    assert.equal(failed.exit, 2);
    assert.equal(failed.done, true);
  }
});

test('structured result envelopes stay paired with their native call IDs', () => {
  const first = call('a', 'functions.mcp__browser__open', { url: 'https://example.test' });
  const second = call('b', 'exec_command', { cmd: 'pwd' });
  const page = projectChat([first, second, result('b', { output: '/repo', exit_code: 0 }), result('a', { isError: true, content: [{ type: 'text', text: 'denied' }] })]);
  const views = page.groups[0].children;
  assert.equal(views.length, 2);
  assert.equal(views[0].call, 'a');
  assert.equal(views[0].text, first.text);
  assert.equal(views[0].failed, true);
  assert.equal(views[0].output, 'denied');
  assert.equal(views[1].call, 'b');
  assert.equal(views[1].failed, false);
  assert.equal(views[1].exit, 0);
  assert.equal(views[1].output, '/repo');
  assert.equal(page.orphans, 0);
});
