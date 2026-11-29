// Pure model for external worktree discovery and visibility (2026-11-10).
// The dialog and node tests share these decisions; no DOM here. An external
// worktree is a linked checkout of a repository the Project does not contain,
// found under an explicitly added scan root. Everything is hidden until the
// user shows or adopts it one tree at a time.
export const STATE_HIDDEN = 'hidden';
export const STATE_SHOWN = 'shown';
export const STATE_ADOPTED = 'adopted';

export const isHidden = (e) => !e || e.state === STATE_HIDDEN;
export const isShown = (e) => e?.state === STATE_SHOWN;
export const isAdopted = (e) => e?.state === STATE_ADOPTED;

export function stateLabel(e) {
  if (!e) return '隐藏';
  if (e.missing) return '目录已失效';
  if (isAdopted(e)) return '已接管';
  if (isShown(e)) return '已显示';
  return '隐藏';
}

export function stateTone(e) {
  if (e?.missing) return 'warn';
  if (isAdopted(e)) return 'ok';
  if (isShown(e)) return '';
  return 'dim';
}

// The actions one entry offers. The action id is the API state verbatim
// (hidden/shown/adopted), so the page forwards it with no translation layer.
// Hiding (forgetting the record) is always available; a missing checkout can
// only be released, never adopted.
export function extActions(e) {
  if (!e) return [];
  if (e.missing) return [{ id: STATE_HIDDEN, label: '移除记录', danger: true }];
  if (isAdopted(e)) return [
    { id: STATE_SHOWN, label: '解除接管', title: '保持显示，但 Argo 可以再次删除它' },
    { id: STATE_HIDDEN, label: '隐藏', danger: false },
  ];
  if (isShown(e)) return [
    { id: STATE_ADOPTED, label: '接管', primary: true, title: '显示并禁止 Argo 删除（含任务清理）' },
    { id: STATE_HIDDEN, label: '隐藏' },
  ];
  return [
    { id: STATE_SHOWN, label: '显示' },
    { id: STATE_ADOPTED, label: '接管', primary: true, title: '显示并禁止 Argo 删除（含任务清理）' },
  ];
}

export function extCounts(list) {
  const out = { total: 0, hidden: 0, shown: 0, adopted: 0, missing: 0 };
  for (const e of list || []) {
    out.total++;
    // The buckets are mutually exclusive: a vanished checkout is reported as
    // missing regardless of the visibility it had before disappearing.
    if (e.missing) out.missing++;
    else if (isAdopted(e)) out.adopted++;
    else if (isShown(e)) out.shown++;
    else out.hidden++;
  }
  return out;
}

export function extSummary(list, roots) {
  const c = extCounts(list);
  const parts = [`发现 ${c.total} 个`];
  if (c.hidden) parts.push(`隐藏 ${c.hidden}`);
  if (c.shown) parts.push(`已显示 ${c.shown}`);
  if (c.adopted) parts.push(`已接管 ${c.adopted}`);
  if (c.missing) parts.push(`已失效 ${c.missing}`);
  const rootText = roots?.length ? ` · 扫描根 ${roots.length} 个` : ' · 还没有扫描根';
  return parts.join(' · ') + rootText;
}

// Text search over repository, path and branch, the same AND-of-terms rule
// the managed table uses.
export function searchExternal(list, q) {
  const terms = String(q || '').toLowerCase().split(/\s+/).filter(Boolean);
  if (!terms.length) return Array.isArray(list) ? list : [];
  return (list || []).filter((e) => {
    const hay = [e.repoName, e.repo, e.path, e.branch, e.scanRoot].filter(Boolean).join('\n').toLowerCase();
    return terms.every((t) => hay.includes(t));
  });
}

// A shown/adopted worktree becomes a view-only sidebar root; only those need
// to bypass the workspace focus filter (the user chose them explicitly).
export const visibleExternalPaths = (roots = []) => new Set(
  roots.filter((r) => r.external).map((r) => r.path),
);
