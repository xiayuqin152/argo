'use strict';

const fs = require('fs');
const path = require('path');

// Only bounded snapshots cross the bridge. Clean whole files are references;
// dirty whole files must use the editor buffer, never the older disk contents.
const MAX_SNAPSHOT = 64 * 1024;
const fileLike = (doc) => !!(doc?.uri && ['file', 'vscode-remote'].includes(doc.uri.scheme));

function withinRoot(real, root) {
  return root === path.sep || real === root || real.startsWith(root + path.sep);
}

// Match internal/vscode/bridge.go:resolveExisting: resolve symlinks on the
// longest existing ancestor, rejecting dangling symlinks and non-ENOENT errors.
function resolveExisting(target) {
  let cur = target;
  const rest = [];
  while (true) {
    try {
      const real = fs.realpathSync(cur);
      return rest.length ? path.join(real, ...rest.reverse()) : real;
    } catch (err) {
      if (err.code !== 'ENOENT') return null;
    }
    try {
      fs.lstatSync(cur);
      return null; // dangling symlink: target is unknown
    } catch (err) {
      if (err.code !== 'ENOENT') return null;
    }
    const parent = path.dirname(cur);
    if (parent === cur) return null;
    rest.push(path.basename(cur));
    cur = parent;
  }
}

function resolveWorkspaceRoots(folders) {
  const roots = [];
  const seen = new Set();
  for (const folder of folders || []) {
    if (!fileLike(folder)) continue;
    const fsPath = folder.uri.fsPath;
    if (typeof fsPath !== 'string' || !path.isAbsolute(fsPath) || fsPath.includes('\0')) continue;
    try {
      const real = fs.realpathSync(path.resolve(fsPath));
      if (!seen.has(real)) {
        seen.add(real);
        roots.push(real);
      }
    } catch {
      // Skip unreadable or non-existent roots, matching internal/vscode/bridge.go:insideRoots.
    }
  }
  return roots;
}

function normalizeLabel(label, fsPath) {
  const raw = (typeof label === 'string' ? label : path.basename(fsPath)).replace(/\0/g, '');
  if (Buffer.byteLength(raw, 'utf8') <= 300) return raw;
  let out = '';
  for (const ch of raw) {
    if (Buffer.byteLength(out + ch, 'utf8') > 300) break;
    out += ch;
  }
  return out;
}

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
  const dirtyDocs = docs.filter(d => d.isDirty && (fileLike(d) || d.uri?.scheme === 'untitled')).length;
  const dirtyTabs = tabs.filter(t => t.isDirty).length;
  const dirtyFiles = new Map(), recentFiles = new Map();
  // Real VS Code always defines workspace.workspaceFolders (even when undefined
  // for an empty window, which fails closed with zero roots); only minimal
  // unit-test stubs omit the property entirely.
  const filterByWorkspace = 'workspaceFolders' in vscode.workspace;
  const roots = filterByWorkspace ? resolveWorkspaceRoots(vscode.workspace.workspaceFolders) : null;
  const resolved = filterByWorkspace ? new Map() : null;
  const inWorkspace = (fsPath) => {
    if (!filterByWorkspace) return true;
    if (!roots.length) return false;
    let real;
    if (resolved.has(fsPath)) {
      real = resolved.get(fsPath);
    } else {
      real = resolveExisting(path.resolve(fsPath));
      resolved.set(fsPath, real);
    }
    return !!real && roots.some((root) => withinRoot(real, root));
  };
  const add = (map, uri, tab, dirty) => {
    if (!uri || !fileLike({ uri }) || typeof uri.fsPath !== 'string' || !path.isAbsolute(uri.fsPath) || uri.fsPath.includes('\0')) return;
    if (!inWorkspace(uri.fsPath)) return;
    const old = map.get(uri.fsPath);
    const value = { path: uri.fsPath, label: normalizeLabel(tab.label, uri.fsPath), active: !!tab.isActive, dirty: !!dirty };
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
