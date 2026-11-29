'use strict';

// Native image preview through a bounded, read-only virtual filesystem. Base64
// screenshots need no temporary files and no developer-machine write access.
function createImages(vscode, context) {
  const files = new Map();
  let seq = 0, size = 0;
  const changed = new vscode.EventEmitter();
  const missing = () => { throw vscode.FileSystemError.FileNotFound(); };
  const readonly = () => { throw vscode.FileSystemError.NoPermissions('只读图片'); };
  const fs = {
    onDidChangeFile: changed.event,
    watch: () => new vscode.Disposable(() => {}),
    stat: (uri) => { const b = files.get(uri.path); if (!b) return missing(); return { type: vscode.FileType.File, ctime: 0, mtime: 0, size: b.length }; },
    readFile: (uri) => files.get(uri.path) || missing(),
    readDirectory: missing, createDirectory: readonly, writeFile: readonly, delete: readonly, rename: readonly,
  };
  context.subscriptions.push(changed, vscode.workspace.registerFileSystemProvider('loom-image', fs, { isReadonly: true, isCaseSensitive: true }));
  return async (data) => {
    const m = /^data:image\/(png|jpeg|gif|webp);base64,([A-Za-z0-9+/]+={0,2})$/.exec(data || '');
    if (!m || data.length > 28 * 1024 * 1024) throw new Error('无效的图片');
    const b = Buffer.from(m[2], 'base64');
    while (files.size && size + b.length > 32 * 1024 * 1024) { const [key, old] = files.entries().next().value; files.delete(key); size -= old.length; }
    const path = `/Agent-${++seq}.${m[1] === 'jpeg' ? 'jpg' : m[1]}`;
    files.set(path, b); size += b.length;
    await vscode.commands.executeCommand('vscode.open', vscode.Uri.parse('loom-image:' + path), { preview: true });
    return { ok: true };
  };
}

async function openArtifact(vscode, uri, msg) {
  if (msg.markdown) { await vscode.commands.executeCommand('markdown.showPreview', uri); return true; }
  if (/\.(png|jpe?g|gif|webp|svg)$/i.test(msg.path)) {
    await vscode.commands.executeCommand('vscode.open', uri, { preview: !!msg.preview, preserveFocus: !!msg.preview });
    return true;
  }
  return false;
}
module.exports = { createImages, openArtifact };
