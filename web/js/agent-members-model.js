import { groupFamilies, memberLifecycle, taskAsk } from './team-model.js';

// Only published, immutable member snapshots can share derived data. Cards
// themselves remain mutable: seen receipts, titles and waiting marks update
// them in place. A WeakMap adds no run/host registry or retired-snapshot roots.
const snapshots = new WeakMap();
let revision = 0;
function freeze(value) {
  if (!value || typeof value !== 'object') return value;
  for (const child of Object.values(value)) freeze(child);
  return Object.freeze(value);
}

// Called once when a workspace's authoritative agent list arrives, with that
// same host/workspace's previous list. Compare at publication, never on focus.
// Equality keeps the snapshot across identical responses; changed executions,
// nested questions and even non-rendered history get a new identity. The two
// transient JSON strings are not retained in the cache or sidebar group key.
export function prepareAgentMembers(list, previous = []) {
  const before = new Map(previous.map(a => [a.run, a]));
  for (const a of list) {
    if (!Array.isArray(a.members)) continue; // unknown is not an empty team
    const old = before.get(a.run)?.members;
    if (Array.isArray(old) && snapshots.has(old) && old.length === a.members.length
      && (old === a.members || JSON.stringify(old) === JSON.stringify(a.members))) a.members = old;
    if (snapshots.has(a.members)) continue;
    freeze(a.members);
    snapshots.set(a.members, {
      key: Object.freeze({ snapshot: ++revision }),
      native: Object.freeze(a.members.filter(m => !m?.task)), counts: null,
    });
  }
}

// Raw/mutable model inputs retain their existing semantics. Only the explicit
// publication boundary above certifies a snapshot; Object.isFrozen(array)
// alone would say nothing about mutable nested task/question records.
export const nativeMembers = (a) => snapshots.get(a?.members)?.native || (a?.members || []).filter(m => !m?.task);
export const memberSnapshotKey = (members) => snapshots.get(members)?.key || { value: members };

// The sidebar and the team count share the same latest execution per family.
// Keep only the compact task fields needed by navigation in the snapshot.
export function memberTasks(agent) {
  if (!agent?.members?.length) return [];
  const snapshot = snapshots.get(agent.members);
  if (snapshot?.tasks) return snapshot.tasks;
  const tasks = [];
  for (const member of agent.members) {
    const t = member.task;
    if (!t || t.latest && t.latest !== t.id || t.run && t.run !== agent.run) continue;
    tasks.push({ id: t.id, taskID: t.taskID, name: member.name, run: agent.run, cli: t.cli, model: t.model || member.model,
      depth: member.depth ?? null, parentTaskId: member.parentId ?? null,
      state: t.state, outcome: t.outcome, autoNext: t.autoNext, autoPending: t.autoPending,
      created: t.created || member.started, started: member.started, finished: member.ended, ask: taskAsk(t), progress: t.progress, summary: t.report?.summary });
  }
  if (snapshot) snapshot.tasks = tasks;
  return tasks;
}

export function workerCounts(agent) {
  if (!Array.isArray(agent?.members)) return null;
  const snapshot = snapshots.get(agent.members);
  if (snapshot?.counts) return snapshot.counts;
  const counts = { running: 0, starting: 0, queued: 0, waiting: 0 };
  const members = groupFamilies([agent, ...agent.members], agent.run).slice(1);
  for (const member of members) {
    const life = memberLifecycle(member);
    if (life) counts[life]++;
  }
  if (snapshot) snapshot.counts = Object.freeze(counts);
  return counts;
}
