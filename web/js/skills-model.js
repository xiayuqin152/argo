// Explicit selections only: changing a filter never broadens discovery to
// another CLI, host or workspace directory.
export function skillSelection(scope, cli, ws, root, profile = '') {
  return { scope, cli: scope === 'builtin' ? '' : cli, ...(scope === 'workspace' ? { ws, root } : {}), ...(scope === 'global' && profile ? { profile } : {}) };
}
export function skillQuery(target, name = '') {
  return new URLSearchParams(Object.entries({ ...target, name }).filter(([, v]) => v !== '' && v !== undefined)).toString();
}
export function skillRootLabel(target) {
  const root = target.root || 'internal/argocli';
  return target.requestedRoot && target.requestedRoot !== root ? `${root}（选择路径：${target.requestedRoot}）` : root;
}
export function skillFilePath(skill) {
  const q = new URLSearchParams(skillQuery(skill.target || {}, skill.name || ''));
  q.set('file', skill.file);
  return `${skill.review ? `/api/skills/reviews/${encodeURIComponent(skill.review)}` : '/api/skills/show'}?${q}`;
}
export const runnableFiles = (p) => (p?.files || []).filter((f) => f.runnable);
export function skillVersion(p) { return p?.commit ? `git ${p.commit.slice(0, 12)} · ${p.version?.slice(0, 19)}` : p?.version?.slice(0, 23) || '无法读取'; }
export function skillHex(bytes) {
  const part = bytes.slice(0, 4096), rows = [];
  for (let i = 0; i < part.length; i += 16) rows.push(`${i.toString(16).padStart(8, '0')}  ${[...part.slice(i, i + 16)].map((b) => b.toString(16).padStart(2, '0')).join(' ')}`);
  return rows.join('\n');
}
