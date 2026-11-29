// Legacy group/member order is the existing user display order. Read it as a
// flat project list; collapsed groups never hide projects and no state is written.
export function orderedProjects(projects = [], groups = []) {
  const byID = new Map(projects.map((p) => [p.id, p]));
  const claimed = new Set(), seenGroups = new Set(), ordered = [];
  for (const group of groups || []) {
    if (!group || !group.id || seenGroups.has(group.id)) continue;
    seenGroups.add(group.id);
    for (const id of group.projectIds || []) {
      const project = byID.get(id);
      if (project && !claimed.has(id)) { claimed.add(id); ordered.push(project); }
    }
  }
  return [...ordered, ...projects.filter((p) => !claimed.has(p.id))];
}

// Workspace pins follow their saved order without stale or duplicate rows.
export function pinnedItems(workspaces = [], ids = []) {
  const byID = new Map(workspaces.map((w) => [w.id, w]));
  const seen = new Set(), out = [];
  for (const id of ids || []) {
    const ws = byID.get(id);
    if (ws && !seen.has(id)) { seen.add(id); out.push(ws); }
  }
  return out;
}

// One keyboard/menu move for pin ordering. Invalid and boundary moves return
// an equal copy, leaving the disabled state to the caller.
export function moveID(ids = [], id, delta) {
  const out = [...ids], from = out.indexOf(id), to = from + delta;
  if (from < 0 || to < 0 || to >= out.length) return out;
  [out[from], out[to]] = [out[to], out[from]];
  return out;
}
