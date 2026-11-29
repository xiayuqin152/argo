import { opOf } from './git-op-model.js';

// Applies GET /api/git/status to the per-root git map. A root whose status
// could not be read (r.error) keeps its last known branch/dirty/op values and
// gets the error attached; it is never shown as clean. Returns the errors
// that are new since the last answer, for one visible notice each.
export function applyGitStatus(map, list) {
  const fresh = [];
  for (const r of list) {
    const prev = map.get(r.root);
    if (r.error) {
      map.set(r.root, { ...(prev || {}), error: r.error, timedOut: !!r.timedOut });
      if (prev?.error !== r.error) fresh.push({ root: r.root, error: r.error, detail: r.detail || '', timedOut: !!r.timedOut });
    } else {
      // sparse only when the checkout is partial, so a full checkout's entry
      // keeps its old shape.
      const sparse = Array.isArray(r.sparse) ? r.sparse : [];
      map.set(r.root, { branch: r.branch, dirty: (r.files || []).length > 0, unpushed: Number(r.unpushed) || 0, op: opOf(r),
        ...(sparse.length ? { sparse } : {}) });
    }
  }
  return fresh;
}

export function gitErrorText({ root, error, timedOut }) {
  const name = String(root).split('/').filter(Boolean).pop() || root;
  return timedOut ? `Git 状态读取超时（${name}），显示的是上次结果` : `Git 状态读取失败（${name}）：${error}`;
}

// WF-18: the commits not yet pushed of one directory row, or summed over a
// task's repositories; null when there are none (no chip).
export function unpushedBadge(map, it) {
  const paths = it.kind === 'task' ? (it.children || []).map((c) => c.path) : [it.path];
  const n = paths.reduce((sum, p) => sum + (map.get(p)?.unpushed || 0), 0);
  if (!n) return null;
  const many = it.kind === 'task' && paths.filter((p) => map.get(p)?.unpushed).length > 1;
  return { n, text: `未推送 ${n}`, label: `${n} 个提交未推送${many ? '（多个仓库合计）' : ''}` };
}
