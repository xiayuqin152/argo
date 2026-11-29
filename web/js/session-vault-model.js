// Shared, bounded history query and identity helpers. No transcript body is
// retained by the list; a detail request loads only the selected session.
import { fullText } from './time-text.js';
export const VAULT_PAGE = 100;
export const vaultKey = (s) => `${s.engine}\u0000${s.id}${s.source ? '\u0000' + s.source : ''}`;
export function vaultQuery(filters, offset = 0) {
  return { engine: filters.engine || undefined,
    ...(filters.favorites ? { favorites: '1' } : {}), project: filters.project || undefined,
    ws: filters.ws || undefined, who: filters.who || undefined, ...(filters.task ? { task: filters.task } : {}),
    ...(filters.end ? { end: filters.end } : {}),
    hideEmpty: filters.hideEmpty ? '1' : '0', q: String(filters.q || '').trim(),
    body: filters.body ? '1' : '0', ...(Number(filters.older) ? { older: Number(filters.older) } : {}), limit: VAULT_PAGE, offset };
}
export function vaultCleanupQuery(filters) {
  const query = vaultQuery(filters);
  delete query.limit; delete query.offset;
  return query;
}
export function cleanupBatches(entries, selected, size = 25) {
  const chosen = entries.filter((entry) => selected.has(vaultKey(entry)));
  const batches = [];
  for (let i = 0; i < chosen.length; i += size) batches.push(chosen.slice(i, i + size).map((entry) => ({ engine: entry.engine, id: entry.id })));
  return batches;
}
export function vaultPageRows(incoming) {
  const seen = new Set();
  return [...(incoming || [])].filter((s) => {
    const key = vaultKey(s); if (seen.has(key)) return false; seen.add(key); return true;
  });
}
export function vaultResumeTarget(session, currentWS, newTab) {
  if (newTab) return { ws: currentWS, context: '', newTab: true };
  return session.ws ? { ws: session.ws, context: session.context, newTab: false } : null;
}
// staleVaultFilters names the project/workspace filters the response's option
// lists no longer contain (its last session was deleted, or its workspace is
// gone). The select then paints 「全部」 while the closure kept filtering by the
// old id, so the page shows an empty list and 「全部」 cannot trigger a change;
// load() clears these and reads again.
export function staleVaultFilters(filters, projects, workspaces) {
  const stale = [];
  if (filters.project && !(projects || []).some((p) => p?.id === filters.project)) stale.push('project');
  if (filters.ws && !(workspaces || []).some((w) => w?.id === filters.ws)) stale.push('ws');
  return stale;
}
export function vaultDetailFields(detail) {
  const s = detail;
  return [['首条提示', s.firstPrompt || '暂无提示'], ['最近提示', s.recentPrompt || '暂无提示'],
    ['创建时间', fullText(s.created) || '未知'],
    ['最近更新', fullText(s.updated) || '未知'],
    ['项目 / 工作区', [...new Set([s.projectName, s.wsName].filter(Boolean))].join(' / ') || '其他'],
    ['工作目录', s.cwd || '未知'], ['Session ID', s.id], ['日志路径', detail.logPath]];
}
