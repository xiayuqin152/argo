'use strict';

// Only bounded snapshots cross the bridge. Clean whole files are references;
// dirty whole files must use the editor buffer, never the older disk contents.
const MAX_SNAPSHOT = 64 * 1024;
const fileLike = (doc) => doc && ['file', 'vscode-remote'].includes(doc.uri.scheme);

function describe(editor) {
  if (!fileLike(editor?.document)) return null;
  const doc = editor.document, sel = editor.selection;
  const ref = { path: doc.uri.fsPath, version: doc.version, dirty: !!doc.isDirty, language: doc.languageId, hasSelection: !sel.isEmpty };
  if (!sel.isEmpty) {
    ref.startLine = sel.start.line + 1;
    ref.endLine = sel.end.line + 1 - (sel.end.character === 0 && sel.end.line > sel.start.line ? 1 : 0);
    ref.selectionEndLine = sel.end.line + 1;
    ref.startCharacter = sel.start.character;
    ref.endCharacter = sel.end.character;
  }
  return ref;
}

function snapshot(vscode, request) {
  const editor = vscode.window.activeTextEditor;
  const doc = (vscode.workspace.textDocuments || []).find((d) => fileLike(d) && d.uri.fsPath === request.path);
  if (request.active && (!editor || editor.document !== doc)) throw new Error('当前编辑文件已变化，请重新选择');
  if (request.version > 0 && (!doc || doc.version !== request.version)) throw new Error('文件内容已变化，请重新选择');
  const ref = { path: request.path, mode: request.mode, version: doc?.version || 0, dirty: !!doc?.isDirty, language: doc?.languageId || '' };
  if (request.mode === 'selection') {
    if (!editor || editor.document !== doc || editor.selection.isEmpty) throw new Error('选区已清空，请重新选择');
    Object.assign(ref, describe(editor));
    // Positions are checked too: moving the selection does not change document.version.
    for (const key of ['startLine', 'endLine', 'selectionEndLine', 'startCharacter', 'endCharacter']) {
      if ((request[key] ?? 0) !== ref[key]) throw new Error('选区已变化，请重新选择');
    }
    ref.text = doc.getText(editor.selection);
  } else if (doc?.isDirty) {
    ref.text = doc.getText();
  }
  if (ref.text !== undefined) {
    if (Buffer.byteLength(ref.text, 'utf8') > MAX_SNAPSHOT) throw new Error(ref.mode === 'file' ? '未保存文件过大，请先保存再引用整个文件' : '选区过大，请缩小选区');
    if (ref.text.includes('\0')) throw new Error('二进制内容不能作为代码上下文');
  }
  return ref;
}

function editorStatus(vscode) {
  const docs = vscode.workspace.textDocuments || [];
  const tabs = (vscode.window.tabGroups?.all || []).flatMap(g => g.tabs);
  const dirtyDocs = docs.filter(d => d.isDirty && (fileLike(d) || d.uri.scheme === 'untitled')).length;
  const dirtyTabs = tabs.filter(t => t.isDirty).length;
  const dirtyFiles = new Map(), recentFiles = new Map();
  const add = (map, uri, tab, dirty) => {
    if (!uri || !fileLike({ uri }) || typeof uri.fsPath !== 'string' || !uri.fsPath.startsWith('/')) return;
    const old = map.get(uri.fsPath);
    const value = { path: uri.fsPath, label: typeof tab.label === 'string' ? tab.label : uri.fsPath.split('/').pop(), active: !!tab.isActive, dirty: !!dirty };
    map.set(uri.fsPath, old ? { ...value, label: old.label || value.label, active: old.active || value.active, dirty: old.dirty || value.dirty } : value);
  };
  for (const tab of tabs) {
    const input = tab.input || {};
    for (const uri of [input.uri, input.original, input.modified]) {
      add(recentFiles, uri, tab, tab.isDirty);
      if (tab.isDirty) add(dirtyFiles, uri, tab, true);
    }
  }
  for (const doc of docs) if (doc.isDirty) {
    add(dirtyFiles, doc.uri, { label: doc.fileName || doc.uri?.fsPath, isActive: vscode.window.activeTextEditor?.document === doc }, true);
  }
  const out = { dirty: Math.max(dirtyDocs, dirtyTabs) };
  if (dirtyFiles.size) out.dirtyFiles = [...dirtyFiles.values()].slice(0, 200);
  if (recentFiles.size) out.recentFiles = [...recentFiles.values()].slice(0, 200);
  return out;
}
async function closeEditors(vscode) {
  const closed = await vscode.window.tabGroups.close(vscode.window.tabGroups.all, true);
  const status = editorStatus(vscode);
  return { ...status, closed: closed === true && status.dirty === 0 };
}
module.exports = { MAX_SNAPSHOT, describe, snapshot, editorStatus, closeEditors };
