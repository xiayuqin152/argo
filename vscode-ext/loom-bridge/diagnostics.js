'use strict';

const fs = require('fs/promises');
const path = require('path');
const { parseOutput, checkCommand } = require('./diagnostic-parser');
const { PtydCommandSource } = require('./command-source');
const REALPATH_CONCURRENCY = 8;

function within(file, root) {
  const rel = path.relative(root, file);
  return rel === '' || (rel !== '..' && !rel.startsWith('../') && !path.isAbsolute(rel));
}

// Resolve even a not-yet-created file through its nearest existing parent.
async function realPath(file) {
  try { return await fs.realpath(file); }
  catch (error) {
    if (error.code !== 'ENOENT') throw error;
    // A dangling symlink has an unknown destination, so never append to it.
    try { await fs.lstat(file); throw new Error(`悬空符号链接：${file}`); }
    catch (e) { if (e.code !== 'ENOENT') throw e; }
    const parent = path.dirname(file);
    if (parent === file) throw error;
    return path.join(await realPath(parent), path.basename(file));
  }
}

class Diagnostics {
  constructor(vscode, { uriFor, log }, source) {
    this.vscode = vscode; this.uriFor = uriFor; this.log = log;
    this.collection = vscode.languages.createDiagnosticCollection('loom-commands');
    this.results = new Map(); this.revisions = new Map(); this.nextRev = 0; this.disposed = false;
    this.origins = new Map(); // terminal -> {seq, command} of the block its results came from (FT12-01)
    this.source = source;
    source?.start({ onOutput: (item) => this.accept(item).catch((e) => log(`命令诊断：${e.message}`)),
      onRemove: (id) => this.remove(id), onError: (e) => log(`命令块数据源：${e.message}`) });
  }
  async accept({ terminal, block, output, truncated }) {
    if (this.disposed || !path.isAbsolute(block.cwd || '')) return;
    const parsed = parseOutput(output, block.cwd, { exit: block.exit });
    if (!parsed.length && !checkCommand(block.command)) return;
    const revision = ++this.nextRev;
    this.revisions.set(terminal, revision);
    const items = [];
    if (parsed.length > 0) {
      const folders = this.vscode.workspace.workspaceFolders || [];
      const uniquePaths = [...new Set(parsed.map((item) => item.path))];
      const roots = await Promise.all(folders.map((f) => fs.realpath(f.uri.fsPath)));
      if (this.disposed || this.revisions.get(terminal) !== revision) return;
      const allowed = new Map();
      let idx = 0;
      const workers = Array.from({ length: Math.min(REALPATH_CONCURRENCY, uniquePaths.length) }, async () => {
        while (idx < uniquePaths.length) {
          if (this.disposed || this.revisions.get(terminal) !== revision) return;
          const p = uniquePaths[idx++];
          try { allowed.set(p, await realPath(p)); }
          catch (e) { this.log(`诊断路径 ${p}：${e.message}`); allowed.set(p, null); }
        }
      });
      await Promise.all(workers);
      if (this.disposed || this.revisions.get(terminal) !== revision) return;
      for (const item of parsed) {
        const real = allowed.get(item.path);
        if (real && roots.some((r) => within(real, r))) items.push(item);
      }
    }
    const hadPrev = (this.results.get(terminal)?.length || 0) > 0;
    if (truncated) this.log(`命令诊断：${terminal} #${block.seq} 的输出已超出 ptyd 的 1 MiB 窗口，解析保留部分`);
    this.results.set(terminal, items); this.origins.set(terminal, { seq: block.seq, command: block.command || '' });
    if (items.length > 0 || hadPrev) this.publish();
  }
  remove(id) {
    const had = (this.results.get(id)?.length || 0) > 0;
    this.revisions.delete(id);
    this.results.delete(id);
    this.origins.delete(id);
    if (had) this.publish();
  }
  // FT12-01: the terminal and command block a published error came from.
  originOf(file, line, message) {
    for (const [terminal, items] of this.results) {
      if (items.some((i) => i.path === file && i.line === line && i.message === message)) return { terminal, ...this.origins.get(terminal) };
    }
    return null;
  }
  clear() {
    let had = false;
    for (const items of this.results.values()) { if (items.length > 0) { had = true; break; } }
    this.revisions.clear();
    this.results.clear();
    this.origins.clear();
    if (had) this.publish();
    else this.collection.clear();
  }
  publish() {
    if (this.disposed) return;
    const byPath = new Map(), seen = new Set();
    for (const items of this.results.values()) for (const item of items) {
      const key = `${item.path}\0${item.line}\0${item.column}\0${item.severity}\0${item.code || ''}\0${item.message}`;
      if (seen.has(key)) continue; seen.add(key);
      const range = new this.vscode.Range(item.line - 1, item.column - 1, item.line - 1, item.column);
      const diagnostic = new this.vscode.Diagnostic(range, item.message,
        item.severity === 'warning' ? this.vscode.DiagnosticSeverity.Warning : this.vscode.DiagnosticSeverity.Error);
      diagnostic.source = 'Argo'; if (item.code) diagnostic.code = item.code;
      if (!byPath.has(item.path)) byPath.set(item.path, []);
      byPath.get(item.path).push(diagnostic);
    }
    this.collection.clear();
    this.collection.set([...byPath].map(([p, list]) => [this.uriFor(p), list]));
  }
  dispose() { this.disposed = true; this.source?.dispose(); this.collection.dispose(); }
}

function activate(context, vscode, deps) {
  const socketPath = process.env.LOOM_PTYD_SOCKET;
  if (!socketPath) return;
  // A shell can cd between roots after its creation. Observe its blocks and
  // scope diagnostics by their real paths instead of its initial directory.
  const source = new PtydCommandSource(socketPath);
  const diagnostics = new Diagnostics(vscode, deps, source);
  context.subscriptions.push(diagnostics, vscode.workspace.onDidChangeWorkspaceFolders(() => diagnostics.clear()));
  return diagnostics;
}

module.exports = { Diagnostics, activate, within, realPath };
