// Pure stacked-work projection for the sidebar. A parent may belong to another
// Project on the same host: the whole forest is built first, then each tree is
// rendered under its root workspace's Project. Task grouping is not an input.
export function workspaceLineage(workspaces) {
  const records = Array.isArray(workspaces) ? workspaces.filter((w) => w && typeof w.id === 'string' && w.id) : [];
  const byId = new Map(records.map((w) => [w.id, w]));
  const children = new Map(records.map((w) => [w.id, []]));
  const validParent = (w) => {
    const id = typeof w.parentId === 'string' ? w.parentId : '';
    return id && id !== w.id && byId.has(id) ? id : '';
  };
  for (const w of records) {
    const parent = validParent(w);
    if (parent) children.get(parent).push(w);
  }
  const out = [], visited = new Set();
  const visit = (root) => {
    const stack = [{ ws: root, depth: 0, ancestors: [], rootProjectId: root.projectId }];
    while (stack.length) {
      const current = stack.pop();
      const { ws, depth, ancestors, rootProjectId } = current;
      if (visited.has(ws.id)) continue;
      visited.add(ws.id);
      const childIds = (children.get(ws.id) || []).map((w) => w.id);
      out.push({ ws, id: ws.id, depth, rootProjectId, parentId: validParent(ws), childIds, hasChildren: childIds.length > 0, ancestorIds: ancestors });
      const next = children.get(ws.id) || [];
      for (let i = next.length - 1; i >= 0; i--) {
        stack.push({ ws: next[i], depth: depth + 1, ancestors: [...ancestors, ws.id], rootProjectId });
      }
    }
  };
  for (const w of records) if (!validParent(w)) visit(w);
  // Invalid hand-edited cycles cannot strand rows or make rendering recurse
  // forever. The Store rejects them; this is only a finite view of bad input.
  for (const w of records) if (!visited.has(w.id)) visit(w);
  return out;
}

// Collapsing a workspace hides its descendants as well as its Agent rows.
// Search passes forceOpen so a match is never hidden by saved collapse state.
export function visibleLineage(entries, collapsed, forceOpen = false) {
  if (forceOpen) return entries || [];
  return (entries || []).filter((entry) => !entry.ancestorIds.some((id) => collapsed?.has(id)));
}

export function lineageChildren(workspaces, id) {
  return (Array.isArray(workspaces) ? workspaces : []).filter((w) => w && w.id !== id && w.parentId === id);
}

// Selecting self or any descendant would make a cycle. All other existing
// workspaces are candidates, including those in another Project on this host.
export function parentCandidates(workspaces, id) {
  const records = Array.isArray(workspaces) ? workspaces.filter((w) => w && w.id) : [];
  const byId = new Map(records.map((w) => [w.id, w]));
  const children = new Map(records.map((w) => [w.id, []]));
  for (const w of records) {
    if (w.id !== w.parentId && byId.has(w.parentId)) children.get(w.parentId).push(w);
  }
  const descendants = new Set([id]), todo = [id];
  while (todo.length) {
    for (const child of children.get(todo.pop()) || []) {
      if (descendants.has(child.id)) continue;
      descendants.add(child.id);
      todo.push(child.id);
    }
  }
  return records.filter((w) => !descendants.has(w.id));
}
