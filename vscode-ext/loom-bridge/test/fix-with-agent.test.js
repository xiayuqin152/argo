'use strict';
// FT12-01: quick fixes on Loom's parsed compile/test errors.
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fixWithAgent = require('../fix-with-agent');

function fake(diagnosticsOf) {
  const commands = {}, posted = [], picked = [];
  class CodeAction { constructor(title, kind) { this.title = title; this.kind = kind; } }
  const vscode = {
    CodeAction, CodeActionKind: { QuickFix: 'quickfix' },
    workspace: { asRelativePath: (uri) => uri.fsPath.replace('/repo/', '') },
    window: { showWarningMessage() {} },
    languages: { getDiagnostics: (uri) => diagnosticsOf(uri), registerCodeActionsProvider: () => ({ dispose() {} }) },
    commands: { registerCommand: (id, fn) => { commands[id] = fn; return { dispose() {} }; } },
  };
  return { vscode, commands, posted, picked };
}
const diag = (line, message, source = 'Argo') => ({ range: { start: { line: line - 1, character: 4 } }, message, source });
const uri = { fsPath: '/repo/a.go' };

test('Argo errors get 让 Agent 修, 查看命令 and, for several, 全部发给 Agent', () => {
  const errs = [diag(3, 'undefined: foo'), diag(9, 'missing return')];
  const f = fake(() => [...errs, diag(1, 'from gopls', 'go')]);
  const origin = { terminal: 't1', seq: 7, command: 'go build ./...' };
  const provider = fixWithAgent.register({ subscriptions: [] }, f.vscode, {
    diagnostics: { originOf: (file, line) => (file === '/repo/a.go' && line === 3 ? origin : null) },
    pickAgent: async () => null, post: () => true, showCommand() {},
  });
  const actions = provider.provideCodeActions({ uri }, null, { diagnostics: [errs[0], diag(1, 'from gopls', 'go')] });
  assert.deepEqual(actions.map((a) => a.title), ['让 Agent 修这个错误', '在终端里查看产生它的命令', '把这个文件的 2 个错误都发给 Agent']);
  assert.deepEqual(actions[1].command.arguments, ['t1', 7]);
  assert.deepEqual(provider.provideCodeActions({ uri }, null, { diagnostics: [diag(1, 'x', 'go')] }), [], 'other sources get nothing');
});

test('the command picks an existing Agent and pastes the errors with their command', async () => {
  const errs = [diag(3, 'undefined: foo'), diag(9, 'missing return')];
  const f = fake(() => errs);
  fixWithAgent.register({ subscriptions: [] }, f.vscode, {
    diagnostics: { originOf: () => ({ terminal: 't1', seq: 7, command: 'go build ./...' }) },
    pickAgent: async (purpose) => { f.picked.push(purpose); return { requestId: 'r1', run: 'run-1' }; },
    post: (m) => { f.posted.push(m); return true; }, showCommand() {},
  });
  assert.equal(await f.commands['loom.fixWithAgent'](uri, errs), true);
  assert.deepEqual(f.picked, ['diagnostics']);
  assert.deepEqual(f.posted, [{ type: 'agentText', requestId: 'r1', target: { requestId: 'r1', run: 'run-1' },
    text: '修复下面 2 个错误（来自命令 `go build ./...`）：\na.go:3:5: undefined: foo\na.go:9:5: missing return' }]);
});

test('no Agent picked: nothing is sent', async () => {
  const f = fake(() => [diag(3, 'x')]);
  fixWithAgent.register({ subscriptions: [] }, f.vscode, { diagnostics: null, pickAgent: async () => null, post: (m) => { f.posted.push(m); return true; }, showCommand() {} });
  assert.equal(await f.commands['loom.fixWithAgent'](uri), false);
  assert.deepEqual(f.posted, []);
});
