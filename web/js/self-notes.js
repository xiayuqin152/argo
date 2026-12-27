// FT44-04 「给自己留一句…」 on Agent rows (by run) and task rows (by workspace
// + task name): a mark at the row's end, the full text on hover, and the
// review's 「留给自己的话」 (digest.js). Stored in page user state per host
// (self-notes-model.js + host-storage.js); never sent to an Agent, never a
// notification. A note goes when its Agent's terminal or its task retires on
// its own host.
import { h, icon, bus, store } from './util.js';
import { activeHostID } from './host-client.js';
import { storageSlot } from './host-storage.js';
import { toast, promptDialog } from './ui.js';
import { app } from './state.js';
import { addAgentRowExtra, extendSidebar, renderSoon } from './sidebar.js';
import { NOTES_KEY, NOTE_MAX, readNotes as readStored, agentNote, taskNote, setAgentNote, setTaskNote, pruneAgents, pruneTasks } from './self-notes-model.js';

const currentHost = () => (typeof activeHostID === 'function' ? activeHostID() : 'self');
const slotOf = (hostID = currentHost()) => (typeof storageSlot === 'function' ? storageSlot(NOTES_KEY, hostID) : NOTES_KEY);

const cacheByKey = new Map(); // storageKey -> { raw, notes }
const invalidateNotes = (key = null) => {
  if (!key) cacheByKey.clear();
  else cacheByKey.delete(key);
};
const readNotes = (hostID = currentHost()) => {
  const key = slotOf(hostID);
  if (typeof localStorage !== 'undefined') {
    let raw;
    try { raw = localStorage.getItem(key); } catch { return readStored(store, key); }
    const hit = cacheByKey.get(key);
    if (hit && raw === hit.raw && hit.notes) return hit.notes;
    const notes = readStored(store, key);
    cacheByKey.set(key, { raw, notes });
    return notes;
  }
  return readStored(store, key);
};
if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
  window.addEventListener('storage', (e) => {
    if (!e || e.key === null) invalidateNotes();
    else if (e.key === NOTES_KEY || e.key.startsWith(NOTES_KEY + '.')) invalidateNotes(e.key);
  });
}
function save(next, done, hostID = currentHost()) {
  const key = slotOf(hostID);
  if (!store.set(key, next)) { toast('备注没有保存：页面存储不可写', 'err'); return false; }
  invalidateNotes(key);
  if (done) toast(done);
  bus.emit('self-notes', { hostID });
  renderSoon();
  return true;
}

async function edit(title, current, write, hostID = currentHost()) {
  const v = await promptDialog(title, { value: current?.text || '', label: '只给你自己看，不发给 Agent（留空删除）', placeholder: '例如：等 SCM 编完再跑压测', maxLength: NOTE_MAX });
  if (v === null) return;
  save(write(readNotes(hostID), v), v.trim() ? '已留言' : current ? '已删除留言' : '', hostID);
}

const mark = (text, name) => h('span.self-note', { title: text, 'aria-label': `${name}：给自己的留言：${text}` }, icon('edit'));

addAgentRowExtra((a) => {
  if (!a?.run) return null;
  const hostID = a.hostID || currentHost();
  const n = agentNote(readNotes(hostID), a.run);
  return n ? { node: mark(n.text, a.title || 'Agent'), label: '留言：' + n.text } : null;
}, { nav: true });

extendSidebar({
  agentMenu: (ws, item, title) => {
    const hostID = ws?.hostID || item?.hostID || currentHost();
    const n = agentNote(readNotes(hostID), item.run);
    return [{ label: n ? '改给自己的留言…' : '给自己留一句…', icon: 'edit', title: n?.text,
      onClick: () => edit(`给自己留一句 · ${title}`, n, (cur, v) => setAgentNote(cur, item.run, v, { title }), hostID) }];
  },
  menu: (ws, it) => {
    if (it.kind !== 'task' || it.retired) return [];
    const hostID = ws?.hostID || currentHost();
    const n = taskNote(readNotes(hostID), ws.id, it.name);
    return [{ label: n ? '改给自己的留言…' : '给自己留一句…', icon: 'edit', title: n?.text,
      onClick: () => edit(`给自己留一句 · 任务「${it.name}」`, n, (cur, v) => setTaskNote(cur, ws.id, it.name, v), hostID) }];
  },
  badge: (ws, it) => {
    const hostID = ws?.hostID || currentHost();
    const n = it.kind === 'task' ? taskNote(readNotes(hostID), ws.id, it.name) : null;
    return n ? { label: '留言：' + n.text, el: mark(n.text, it.name) } : null;
  },
});

// Retirement: the complete terminal listing for its own host, and each
// workspace record loomd returns (a task retired here, in another tab or by the CLI).
const prune = (next, hostID = currentHost()) => { if (next) save(next, '', hostID); };
bus.on('agent-terminals', (list, hostID = currentHost()) => prune(pruneAgents(readNotes(hostID), list), hostID));
bus.on('workspace-updated', ({ ws, hostID } = {}) => {
  const target = hostID || ws?.hostID || currentHost();
  prune(pruneTasks(readNotes(target), ws), target);
});
bus.on('workspace', () => {
  const hostID = currentHost();
  let notes = readNotes(hostID), changed = false;
  for (const ws of app.workspaces) { const next = pruneTasks(notes, ws); if (next) { notes = next; changed = true; } }
  if (changed) save(notes, '', hostID);
});
bus.on('hosts-removed', (ids) => {
  for (const id of ids || []) invalidateNotes(slotOf(id));
});
