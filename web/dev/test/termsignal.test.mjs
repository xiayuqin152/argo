// node --test web/dev/test/ - R4-3: the page half of the plain terminal signal.
// The shell half decodes the same fixture in
// mac/Tests/LoomKitTests/AgentNotificationsTests.swift.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';

const fixture = JSON.parse(fs.readFileSync(new URL('../../../mac/Tests/LoomKitTests/Fixtures/terminal-signal.json', import.meta.url), 'utf8'));

// The page posts through window.webkit.messageHandlers.loom inside the shell.
const posts = [];
globalThis.window = { webkit: { messageHandlers: { loom: { postMessage: (m) => posts.push(m) } } } };
const { terminalSignal } = await import('../../js/bridge.js');
const { terminalSignalMessage } = await import('../../js/termsignal-model.js');

test('the page posts exactly the fixture message the shell decodes', () => {
  for (const c of fixture.cases) {
    posts.length = 0;
    terminalSignal({ ...terminalSignalMessage(c.input.terminal, c.input.unmanaged, c.input.cwd, c.input.notify), hostID: 'host-a' });
    // One window shows every host: the pane names its own host; the rest is
    // exactly the fixture the shell decodes.
    assert.equal(posts.length, 1, c.input.terminal);
    const { hostID, ...message } = posts[0];
    assert.equal(hostID, 'host-a', c.input.terminal);
    assert.deepEqual(message, c.message, c.input.terminal);
  }
});

test('states that are not a waiting question or a clean finish post nothing', () => {
  for (const c of fixture.silent) {
    assert.equal(terminalSignalMessage(c.terminal, c.unmanaged, c.cwd), null, c.terminal);
  }
  assert.equal(terminalSignalMessage('term-x', null, '/a'), null);
});

// UX-C01: what loomd derives from a CLI's OSC 7501 reports goes through the
// same message: blocked → 等你回答, done → 完成了, idle/working → nothing.
test('OSC 7501 derived states post the shell message like the other signals', async () => {
  const { answersProgramStatus, PROGRAM_STATUS_REPLY } = await import('../../js/termsignal-model.js');
  const u = (state, stateText) => ({ engine: 'claude', name: 'Claude Code', state, stateText, cwd: '/w/repo' });
  assert.equal(terminalSignalMessage('t1', u('waiting', '等你回答')).kind, 'waiting');
  assert.equal(terminalSignalMessage('t1', u('done', '已完成')).kind, 'done');
  assert.equal(terminalSignalMessage('t1', u('done', '空闲')), null);
  assert.equal(terminalSignalMessage('t1', u('working', '运行中')), null);

  // The probe answer: exactly OSC 7501 ; ? ST, for a live probe of a
  // terminal that is not a managed claude/codex.
  assert.equal(PROGRAM_STATUS_REPLY, '\x1b]7501;?\x1b\\');
  assert.equal(answersProgramStatus('?', { live: true, managed: false }), true);
  assert.equal(answersProgramStatus('?', { live: false, managed: false }), false, 'a probe in the replay is not answered');
  assert.equal(answersProgramStatus('?', { live: true, managed: true }), false, 'managed claude/codex are not asked');
  assert.equal(answersProgramStatus('state=working:app=claude-code', { live: true, managed: false }), false, 'a report is not a probe');
});

// cli_more 缺口 3: a question read from the bound transcript is the body's
// second line; a waiting signal without one keeps the old body.
test('a manual CLI question goes into the notification body', async () => {
  const { askText } = await import('../../js/manual-agents.js');
  const u = { engine: 'claude', name: 'Claude Code', state: 'waiting', stateText: '等你回答', cwd: '/w/repo', ask: { kind: 'question', text: '用哪个\n方案？', options: ['甲', '乙'] } };
  assert.equal(terminalSignalMessage('t1', u).body, 'repo · 手动启动\n用哪个 方案？');
  assert.equal(terminalSignalMessage('t1', { ...u, ask: null }).body, 'repo · 手动启动');
  assert.equal(terminalSignalMessage('t1', { ...u, ask: { text: 'x'.repeat(300) } }).body.split('\n')[1].length, 120);
  assert.equal(askText(u.ask), '问题：用哪个\n方案？\n选项：甲 / 乙\n在终端里回答');
  assert.equal(askText({ kind: 'permission', text: 'Bash: rm -rf build' }), '权限请求：Bash: rm -rf build\n在终端里回答');
  assert.equal(askText(null), '');
});

// EX1-06: a plain shell's long command reuses the D58 done signal (the shell
// owns the switch, the fixed id, visible suppression and withdrawal).
test('a long command in a plain terminal posts the done signal with its result', async () => {
  const { commandDoneMessage } = await import('../../js/termsignal-model.js');
  assert.deepEqual(commandDoneMessage('t1', { state: 'done', command: 'go test ./...', exit: 0, durationMs: 185000, cwd: '/w/api' }),
    { type: 'terminalSignal', kind: 'done', terminal: 't1', title: '命令完成：go test ./...', body: 'api · 用时 3 分 5 秒' });
  const m = commandDoneMessage('t1', { state: 'done', command: 'make\x1b[31m\nbuild', exit: 2, durationMs: 31000 }, '/w/repo');
  assert.equal(m.title, '命令失败（退出码 2）：make[31m build', 'control characters dropped, one line');
  assert.equal(m.body, 'repo · 用时 31.0 s');
  assert.equal(commandDoneMessage('t1', { state: 'done', exit: 0, durationMs: 31000, command: 'x'.repeat(200) }, '').title.length, 85, 'command clipped');
  assert.equal(commandDoneMessage('t1', { state: 'done', durationMs: 31000 }, '').title, '命令完成：（shell 未报告命令）');
});

// FT110-02: the directory a shell reports with OSC 7 (file://host/path,
// percent-encoded) is where 在此重新打开 starts the new one.
test('osc7Dir decodes the reported directory and refuses anything else', async () => {
  const { osc7Dir } = await import('../../js/termsignal-model.js');
  const cases = [
    ['file://host/home/u/repo', '/home/u/repo'],
    ['file://host/home/u/repo\x00\x00', '/home/u/repo'],
    ['file:///home/u/repo', '/home/u/repo'],
    ['file://h/tmp/a%20b/%5Bx%5D*%3F', '/tmp/a b/[x]*?'],
    ['file://h/tmp/%E4%BB%A3%E7%A0%81', '/tmp/代码'],
    ['file://h/tmp/代码', '/tmp/代码'],
    ['file://h/bad/%E4%BB', ''], // a multibyte character cut in half
    ['file://h', ''],
    ['http://h/x', ''],
    ['', ''],
  ];
  for (const [data, want] of cases) assert.equal(osc7Dir(data), want, data);
});
