// FT67-02: Agents with the same title in one workspace get the shortest
// suffix that tells them apart, tried in a fixed order: worktree, then CLI,
// then start time (HH:MM). Display only: the stored title never changes. The
// sidebar, the tabs, the Mac 「等你回答」 panel and the Mac notifications use this
// rule; LoomKit's AgentNameTags is the same function, and both are pinned by
// mac/Tests/LoomKitTests/Fixtures/name-tags.json. Pure module.
import { whenText } from './time-text.js';

const FIELDS = ['place', 'cli', 'time'];

// contextName is the worktree a terminal context names: a task's name, or
// the last directory of a root context ('root:/w/repos/loom/feat-a' → feat-a).
export function contextName(key) {
  const s = typeof key === 'string' ? key : '';
  if (s.startsWith('task:')) return s.slice(5);
  if (s.startsWith('root:')) return s.slice(5).replace(/\/+$/, '').split('/').pop() || '';
  return '';
}

// items: [{ key, group, title, place, cli, time }] where group is the
// workspace. Returns key → suffix for every item whose title is shared; an
// item with a unique (or empty) title has no entry. A field whose value is the
// same for the whole group says nothing and is skipped; fields are added in
// order until every member reads differently.
export function nameTags(items) {
  const groups = new Map();
  for (const it of items || []) {
    if (!it || !it.title) continue;
    const g = `${it.group || ''}\u0000${it.title}`;
    if (!groups.has(g)) groups.set(g, []);
    groups.get(g).push(it);
  }
  const out = new Map();
  for (const members of groups.values()) {
    if (members.length < 2) continue;
    const used = [];
    for (const f of FIELDS) {
      const values = new Set(members.map((m) => m[f] || ''));
      if (values.size < 2) continue;
      used.push(f);
      const read = new Set(members.map((m) => used.map((u) => m[u] || '').join('\u0000')));
      if (read.size === members.length) break;
    }
    for (const m of members) {
      const tag = used.map((u) => m[u] || '').filter(Boolean).join(' · ');
      if (tag) out.set(m.key, tag);
    }
  }
  return out;
}

// The start time a suffix shows: HH:MM, with the day when not today.
export const startClock = (iso) => whenText(iso);
