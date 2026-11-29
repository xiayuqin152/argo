'use strict';

// FT12-01: compile and test errors Loom parsed from a terminal's command
// block (diagnostics.js, source "Loom") get quick fixes: hand this error, or
// every Loom error of the file, to an Agent the user picks (the text is
// pasted without Enter so they can add a sentence), and go back to the
// terminal and command block it came from.

const FIX = 'loom.fixWithAgent';
const SHOW = 'loom.showCommand';

function errorLine(vscode, uri, d) {
  const where = `${vscode.workspace.asRelativePath(uri, false)}:${d.range.start.line + 1}:${d.range.start.character + 1}`;
  return `${where}: ${d.message}`;
}

// The text handed to the Agent: what to do, the errors, where they came from.
function fixText(vscode, uri, diagnostics, origin) {
  const from = origin?.command ? `（来自命令 \`${origin.command}\`）` : '';
  const head = diagnostics.length > 1 ? `修复下面 ${diagnostics.length} 个错误${from}：` : `修复这个错误${from}：`;
  return [head, ...diagnostics.map((d) => errorLine(vscode, uri, d))].join('\n');
}

function register(context, vscode, { diagnostics, pickAgent, post, showCommand }) {
  const loomErrors = (uri) => vscode.languages.getDiagnostics(uri).filter((d) => d.source === 'Argo');
  const originOf = (uri, d) => diagnostics?.originOf(uri.fsPath, d.range.start.line + 1, d.message) || null;
  const provider = {
    provideCodeActions(doc, _range, ctx) {
      const own = (ctx.diagnostics || []).filter((d) => d.source === 'Argo');
      if (!own.length) return [];
      const out = [];
      for (const d of own) {
        const fix = new vscode.CodeAction('让 Agent 修这个错误', vscode.CodeActionKind.QuickFix);
        fix.diagnostics = [d];
        fix.command = { command: FIX, title: fix.title, arguments: [doc.uri, [d]] };
        out.push(fix);
        const origin = originOf(doc.uri, d);
        if (origin?.terminal && origin.seq) {
          const show = new vscode.CodeAction('在终端里查看产生它的命令', vscode.CodeActionKind.QuickFix);
          show.diagnostics = [d];
          show.command = { command: SHOW, title: show.title, arguments: [origin.terminal, origin.seq] };
          out.push(show);
        }
      }
      const all = loomErrors(doc.uri);
      if (all.length > 1) {
        const every = new vscode.CodeAction(`把这个文件的 ${all.length} 个错误都发给 Agent`, vscode.CodeActionKind.QuickFix);
        every.command = { command: FIX, title: every.title, arguments: [doc.uri, all] };
        out.push(every);
      }
      return out;
    },
  };
  context.subscriptions.push(
    vscode.languages.registerCodeActionsProvider({ scheme: 'file' }, provider, { providedCodeActionKinds: [vscode.CodeActionKind.QuickFix] }),
    vscode.commands.registerCommand(FIX, async (uri, list) => {
      const errors = Array.isArray(list) && list.length ? list : loomErrors(uri);
      if (!errors.length) return false;
      const target = await pickAgent('diagnostics');
      if (!target) return false;
      if (!post({ type: 'agentText', requestId: target.requestId, target, text: fixText(vscode, uri, errors, originOf(uri, errors[0])) })) {
        vscode.window.showWarningMessage('Argo：未连接到 Argo');
        return false;
      }
      return true;
    }),
    vscode.commands.registerCommand(SHOW, (terminal, seq) => showCommand(terminal, seq)),
  );
  return provider;
}

module.exports = { register, fixText };
