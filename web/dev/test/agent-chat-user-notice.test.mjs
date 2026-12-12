import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { projectChat, toolPresentation } from '../../js/agent-chat-tools-model.js';

const tool = (id, name, args, fields = {}) => ({
  id: `fc_${id}`, call: `call_${id}`, type: 'tool', role: 'assistant', name,
  text: typeof args === 'string' ? args : JSON.stringify(args), ...fields,
});
const result = (call, text, fields = {}) => ({ id: `result_${call}`, call, type: 'result', role: 'tool', text, ...fields });
const toolsOf = (projection) => projection.groups.flatMap((group) => group.children || [])
  .flatMap((child) => child.kind === 'reads' ? child.children : [child]).filter((child) => child.type === 'tool');

for (const name of ['send_message_to_user_async', 'functions.send_message_to_user_async']) {
  test(`${name} projects an exact user notice without leaking its body into the label`, () => {
    const message = '第一行：已收到\n第二行：请查看 **明细**';
    const call = tool('notice', name, { message, delivery: 'async' }, { offset: 42 });
    const pending = toolPresentation(call);
    assert.equal(pending.type, 'tool');
    assert.equal(pending.kind, 'user-notice');
    assert.equal(pending.message, message);
    assert.equal(pending.text, call.text);
    assert.equal(pending.id, call.id);
    assert.equal(pending.call, call.call);
    assert.equal(pending.offset, 42);
    assert.equal(pending.label, '发送消息');
    assert.equal(pending.done, false);
    assert.equal(pending.failed, false);
    assert.equal(pending.output, '');
    assert.doesNotMatch(pending.label, /send_message|第一行|第二行/);

    const closed = toolPresentation(call, result(call.call, '{"error":"closed"}'));
    assert.equal(closed.kind, 'user-notice');
    assert.equal(closed.message, message);
    assert.equal(closed.done, true);
    assert.equal(closed.failed, true);
    assert.equal(closed.output, 'closed');

    const rejected = toolPresentation(call, result(call.call, '{"accepted":false}'));
    assert.equal(rejected.done, true);
    assert.equal(rejected.failed, true);
    assert.equal(rejected.output, '{"accepted":false}');
    const accepted = toolPresentation(call, result(call.call, '{"accepted":true}'));
    assert.equal(accepted.failed, false);
    assert.equal(accepted.done, true);

    // The Go native-object projection can retain the original envelope in Text
    // while normalized Output is empty; accepted:false must not be lost there.
    const nativeRejected = toolPresentation(call, result(call.call, '{"accepted":false}', { output: '' }));
    assert.equal(nativeRejected.failed, true);
    assert.equal(nativeRejected.done, true);
    const nativeClosed = toolPresentation(call, result(call.call, '', { output: 'closed', failed: true }));
    assert.equal(nativeClosed.failed, true);
    assert.equal(nativeClosed.output, 'closed');
  });
}

test('malformed, blank, MCP, child-agent and question tools keep their existing models', () => {
  const body = '不应变成用户通知';
  const excluded = [
    tool('bad-json', 'send_message_to_user_async', '{'),
    tool('blank', 'send_message_to_user_async', { message: ' \n\t ' }),
    tool('non-string', 'send_message_to_user_async', { message: 7 }),
    tool('mcp', 'mcp__team__send_message_to_user_async', { message: body }),
    tool('mcp-ns', 'functions.mcp__team__send_message_to_user_async', { message: body }),
    tool('other-ns', 'team.send_message_to_user_async', { message: body }),
    tool('child', 'send_message', { message: body, target: 'worker' }),
  ];
  for (const call of excluded) {
    const view = toolPresentation(call, result(call.call, '{"accepted":false,"error":"closed"}'));
    assert.notEqual(view.kind, 'user-notice', call.name);
    assert.equal(view.message, undefined, call.name);
    const existingMcpFailure = /^(?:functions\.)?mcp(?:__|\.)/.test(call.name);
    assert.equal(view.failed, existingMcpFailure, `${call.name} must retain its existing result semantics`);
  }
  const question = tool('question', 'request_user_input_async', { questions: [{ title: '继续？', options: ['是', '否'] }] });
  assert.equal(toolPresentation(question).kind, 'question');
  const generic = toolPresentation(tool('generic', 'ExampleTool', { message: body }), result('call_generic', '{"accepted":false,"error":"closed"}'));
  assert.equal(generic.failed, false);
  assert.equal(generic.output, '{"accepted":false,"error":"closed"}');
});

function fixtureRows(name, first, last) {
  const path = new URL(`../../../internal/agent/providers/testdata/${name}`, import.meta.url);
  return fs.readFileSync(path, 'utf8').trim().split('\n').slice(first - 1, last).map(JSON.parse);
}
function commandExecution(item) {
  return {
    id: item.id, call: item.id, type: 'tool', role: 'assistant', name: 'exec_command',
    text: JSON.stringify({ cmd: item.parsed_cmd?.[0]?.cmd || item.command }),
    output: item.aggregated_output, failed: item.status === 'failed' || item.exit_code !== 0,
    ...(item.exit_code === null ? {} : { exit: item.exit_code }),
  };
}

// Native fixture lines 6-8: one function_call, its CommandExecution, and one
// function_call_output all use call_0 for the same `go test ./x` invocation.
const nativeExec = fixtureRows('codex-checks.jsonl', 6, 8);
const nativeCall = tool('fixture', 'exec_command', nativeExec[0].payload.arguments, { id: nativeExec[0].payload.id, call: nativeExec[0].payload.call_id });
const nativeCommand = commandExecution(nativeExec[1].payload.item);
const nativeResult = result(nativeExec[2].payload.call_id, nativeExec[2].payload.output, { id: nativeExec[2].payload.id });

test('one native Codex exec_command keeps the function-call identity and one paired result', () => {
  const page = projectChat([nativeCall, nativeCommand, nativeResult]);
  const views = toolsOf(page);
  assert.equal(views.length, 1);
  assert.equal(views[0].id, nativeCall.id);
  assert.equal(views[0].text, nativeCall.text);
  assert.equal(views[0].call, 'call_0');
  assert.equal(views[0].done, true);
  assert.equal(views[0].failed, true);
  assert.equal(views[0].exit, 1);
  assert.match(views[0].output, /go\.mod file not found/);
  assert.equal(page.orphans, 0);
});

test('late results, replay, cache reuse and a window missing the first record are safe', () => {
  const call = tool('late', 'exec_command', { cmd: 'go test ./x' });
  const command = { ...commandExecution({ id: call.call, aggregated_output: 'native failure', status: 'failed', exit_code: 1, parsed_cmd: [{ cmd: 'go test ./x' }] }), offset: 20 };
  const pending = projectChat([call]);
  assert.equal(toolsOf(pending)[0].done, false);
  const completed = projectChat([call, command], pending);
  const completedView = toolsOf(completed)[0];
  assert.equal(toolsOf(completed).length, 1);
  assert.equal(completedView.id, call.id);
  assert.equal(completedView.output, 'native failure');
  assert.equal(completedView.failed, true);
  assert.equal(completedView.exit, 1);
  const replay = projectChat([call, command], completed);
  assert.equal(toolsOf(replay)[0], completedView, 'unchanged replay must reuse the cached view');

  const returned = result(call.call, 'Process exited with code 1\nOutput:\nparsed failure', { images: [{ index: 0, type: 'png' }], offset: 30 });
  const withResult = projectChat([call, command, returned], replay);
  const returnedView = toolsOf(withResult)[0];
  assert.equal(toolsOf(withResult).length, 1);
  assert.equal(returnedView.output, 'parsed failure');
  assert.equal(returnedView.failed, true);
  assert.equal(returnedView.images[0].itemId, returned.id);
  assert.equal(returnedView.images[0].offset, 30);
  assert.notEqual(returnedView, completedView);
  const resultReplay = projectChat([call, command, returned], withResult);
  assert.equal(toolsOf(resultReplay)[0], returnedView);

  const missingHead = projectChat([command, returned], resultReplay);
  assert.equal(toolsOf(missingHead).length, 1, 'an unpaired CommandExecution stays visible');
  assert.equal(toolsOf(missingHead)[0].id, command.id);
  const withoutCommand = projectChat([call], missingHead);
  assert.equal(toolsOf(withoutCommand)[0].done, false, 'a clipped execution cannot leave stale state');
  const returnedToFull = projectChat([call, command], withoutCommand);
  assert.equal(toolsOf(returnedToFull)[0].output, 'native failure');
});

test('code mode, repeated commands, Claude tools and unreliable matches are never text-deduplicated', () => {
  const nativeCode = fixtureRows('codex-code-mode.jsonl', 6, 9);
  const script = tool('script', 'exec', nativeCode[0].payload.input, { id: nativeCode[0].payload.id, call: nativeCode[0].payload.call_id });
  const commands = [nativeCode[1], nativeCode[2]].map((record) => commandExecution(record.payload.item));
  const scriptResult = result(nativeCode[3].payload.call_id, nativeCode[3].payload.output.map((block) => block.text).join('\n'));
  const codeViews = toolsOf(projectChat([script, ...commands, scriptResult]));
  assert.equal(codeViews.length, 3, 'one script plus its two independent commands');
  assert.deepEqual(codeViews.map((view) => view.id), [script.id, commands[0].id, commands[1].id]);

  const first = tool('same-a', 'exec_command', { cmd: 'go test ./x' });
  const second = tool('same-b', 'exec_command', { cmd: 'go test ./x' });
  const execution = (call, cmd) => commandExecution({ id: call.call, aggregated_output: '', status: 'completed', exit_code: 0, parsed_cmd: [{ cmd }] });
  const repeated = toolsOf(projectChat([first, execution(first, 'go test ./x'), second, execution(second, 'go test ./x')]));
  assert.equal(repeated.length, 2);
  assert.deepEqual(repeated.map((view) => view.call), [first.call, second.call]);

  const claude = { id: 'claude', call: first.call, type: 'tool', name: 'Bash', text: first.text };
  const differentShapes = toolsOf(projectChat([first, claude, execution(first, 'go test ./x')]));
  assert.equal(differentShapes.length, 2, 'a same-text Claude tool is not a Codex function_call');
  assert.deepEqual(differentShapes.map((view) => view.id), [first.id, claude.id]);

  const mismatch = toolsOf(projectChat([first, execution(first, 'make lint')]));
  assert.equal(mismatch.length, 2, 'same call with different commands is not a reliable pair');
  const quoted = tool('quoted-space', 'exec_command', { cmd: "printf 'a  b'" });
  assert.equal(toolsOf(projectChat([quoted, execution(quoted, "printf 'a b'")])).length, 2, 'quoted whitespace remains significant');
  const namespacedMcp = { ...first, name: 'mcp__shell__exec_command' };
  assert.equal(toolsOf(projectChat([namespacedMcp, execution(first, 'go test ./x')])).length, 2);
  const independent = commandExecution({ id: 'exec-independent', aggregated_output: 'ok', status: 'completed', exit_code: 0, parsed_cmd: [{ cmd: 'pwd' }] });
  assert.equal(toolsOf(projectChat([independent])).length, 1);
});

test('paired command replay reuses its view without reparsing command arguments', () => {
  let parses = 0;
  const json = { parse(text) { parses++; return JSON.parse(text); }, stringify: JSON.stringify };
  const model = fs.readFileSync(new URL('../../js/agent-chat-tools-model.js', import.meta.url), 'utf8')
    .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const project = vm.runInNewContext(`${model}; projectChat`, { JSON: json });
  const call = tool('cached', 'exec_command', { cmd: 'go test ./x' });
  const command = commandExecution({ id: call.call, aggregated_output: 'ok', status: 'completed', exit_code: 0, parsed_cmd: [{ cmd: 'go test ./x' }] });
  const first = project([call, command]);
  parses = 0;
  const replay = project([call, command], first);
  assert.equal(parses, 0);
  assert.equal(toolsOf(replay)[0], toolsOf(first)[0]);
});

test('shell argv wrappers and structured failure state merge without replacing function-call fields', () => {
  const call = tool('shell', 'shell', { command: ['/bin/bash', '-lc', 'go test ./x'] }, { offset: 10, cwd: '/repo' });
  const command = commandExecution({ id: call.call, aggregated_output: 'FAIL', status: 'failed', exit_code: 2, parsed_cmd: [{ cmd: 'go test ./x' }] });
  const views = toolsOf(projectChat([call, command]));
  assert.equal(views.length, 1);
  assert.equal(views[0].id, call.id);
  assert.equal(views[0].name, 'shell');
  assert.equal(views[0].text, call.text);
  assert.equal(views[0].offset, 10);
  assert.equal(views[0].cwd, '/repo');
  assert.equal(views[0].output, 'FAIL');
  assert.equal(views[0].failed, true);
  assert.equal(views[0].exit, 2);
});
