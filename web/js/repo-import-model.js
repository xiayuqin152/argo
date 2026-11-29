// Host/path changes invalidate discoveries and selections together. Discovery
// grants no membership: only explicitly checked paths enter an import request.
export class RepoSelection {
  constructor() { this.reset(); }
  reset() { this.generation = (this.generation || 0) + 1; this.items = new Map(); this.checked = new Set(); return this.generation; }
  add(generation, repo) {
    if (generation !== this.generation || !repo || typeof repo.path !== 'string' || !repo.path.startsWith('/')) return false;
    if (this.items.has(repo.path)) return false;
    this.items.set(repo.path, { path: repo.path, name: String(repo.name || repo.path) }); return true;
  }
  check(path, on) { if (!this.items.has(path)) return; if (on) this.checked.add(path); else this.checked.delete(path); }
  paths() { return [...this.items.keys()].filter((path) => this.checked.has(path)); }
}

// The parser is shared by clone and scan; no response fragment is interpreted
// before its complete JSON line arrives (UTF-8 may span transport chunks).
export async function readRepoStream(reader, onEvent) {
  const decoder = new TextDecoder();
  let pending = '', result, finished = false;
  const line = (raw) => {
    if (!raw.trim()) return;
    const event = JSON.parse(raw);
    if (event.type === 'error') throw new Error(event.message || '仓库操作失败');
    if (event.type === 'result') { result = event.result || { path: event.path }; finished = true; }
    onEvent?.(event);
  };
  try {
    for (;;) {
      const { value, done } = await reader.read();
      pending += done ? decoder.decode() : decoder.decode(value, { stream: true });
      if (pending.length > 4 * 1024 * 1024) throw new Error('仓库响应过大');
      let end;
      while ((end = pending.indexOf('\n')) >= 0) { line(pending.slice(0, end)); pending = pending.slice(end + 1); }
      if (done) break;
    }
    line(pending);
    if (!finished) throw new Error('仓库操作的连接提前结束，请检查目录后重试');
    return result;
  } finally { await reader.cancel().catch(() => {}); reader.releaseLock(); }
}

export function repoScanSummary(result) {
  const reason = { limit: '已到仓库数量上限', timeout: '已到时间上限', cancelled: '已取消', directories: '已到目录数量上限', entries: '部分目录条目达到上限' }[result.stopped];
  return `发现 ${result.repositories.length} 个仓库，检查 ${result.visited} 个目录${reason ? `；${reason}` : ''}${result.warnings.length ? `；跳过 ${result.warnings.length} 个不可读或超时目录` : ''}。请勾选要导入的仓库。`;
}
