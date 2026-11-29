// Test-only extension host probe. Copied to an isolated OpenVSCode install by
// e2e-preview.mjs; never embedded in loomd or installed for a user.
'use strict';
const vscode = require('vscode');
const net = require('net');
const path = require('path');

exports.activate = function (context) {
  const socket = net.createConnection(process.env.LOOM_TEST_SOCKET);
  context.subscriptions.push({ dispose: () => socket.destroy() });
  socket.setEncoding('utf8');
  let buffer = '';
  const uriFor = (p) => vscode.workspace.workspaceFolders[0].uri.with({ path: p });
  socket.on('connect', () => socket.write(JSON.stringify({ ready: true }) + '\n'));
  socket.on('error', () => {});
  socket.on('data', (chunk) => {
    buffer += chunk;
    let end;
    while ((end = buffer.indexOf('\n')) >= 0) {
      const request = JSON.parse(buffer.slice(0, end)); buffer = buffer.slice(end + 1);
      handle(request).then((result) => socket.write(JSON.stringify({ id: request.id, result }) + '\n'),
        (error) => socket.write(JSON.stringify({ id: request.id, error: (error && (error.stack || error.message)) || String(error) }) + '\n'));
    }
  });
  async function handle(r) {
    if (r.op === 'diagnostics') return vscode.languages.getDiagnostics().flatMap(([uri, items]) => items.map((d) => ({ path: uri.fsPath, message: d.message, severity: d.severity, line: d.range.start.line, column: d.range.start.character, source: d.source })));
    if (r.op === 'command') return await vscode.commands.executeCommand(r.command);
    if (r.op === 'export') return await vscode.commands.executeCommand('loom.markdown.exportPDF', uriFor(r.path));
    if (r.op === 'preview') { await vscode.commands.executeCommand('markdown.showPreview', uriFor(r.path)); return true; }
    if (r.op === 'update') { await vscode.workspace.fs.writeFile(uriFor(r.path), Buffer.from(r.content)); return true; }
    if (r.op === 'position') { const e = vscode.window.activeTextEditor; return e && { path: e.document.uri.fsPath, line: e.selection.start.line, column: e.selection.start.character, scheme: e.document.uri.scheme, text: e.document.lineAt(e.selection.start.line).text }; }
    if (r.op === 'pdf') {
      const extension = vscode.extensions.getExtension('loom.loom-bridge');
      const { renderPDF } = require(path.join(extension.extensionPath, 'markdown-pdf.js'));
      const { browserCall } = require(path.join(extension.extensionPath, 'loom-control.js'));
      const doc = await vscode.workspace.openTextDocument(uriFor(r.path));
      const html = await vscode.commands.executeCommand('markdown.api.render', doc.getText());
      const pdf = await renderPDF({ html, documentPath: r.path, roots: vscode.workspace.workspaceFolders.map((f) => f.uri.fsPath),
        ws: vscode.workspace.getConfiguration('loom').get('workspaceId'),
        call: (p) => browserCall(process.env.LOOM_CONTROL_SOCKET, p) });
      await vscode.workspace.fs.writeFile(uriFor(r.path + '.pdf'), pdf);
      return { bytes: pdf.length, header: pdf.subarray(0, 5).toString() };
    }
    throw new Error('Unknown probe operation: ' + r.op);
  }
};
