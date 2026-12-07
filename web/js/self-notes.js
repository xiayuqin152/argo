// FT44-04 「给自己留一句…」 on Agent rows (by run) and task rows (by workspace
// + task name): a mark at the row's end, the full text on hover, and the
// review's 「留给自己的话」 (digest.js). Stored in page user state
// (self-notes-model.js); never sent to an Agent, never a notification. A note
// goes when its Agent's terminal or its task retires.
import { h, icon, bus, store } from './util.js';
import { toast, promptDialog } from './ui.js';
import { app } from './state.js';
import { addAgentRowExtra, extendSidebar, renderSoon } from './sidebar.js';
import { NOTES_KEY, NOTE_MAX, readNotes as readStored, agentNote, taskNote, setAgentNote, setTaskNote, pruneAgents, pruneTasks } from './self-notes-model.js';

let cachedRaw = undefined;
let cachedNotes = null;
const invalidateNotes = () => { cachedRaw = undefined; cachedNotes = null; };
const readNotes = () => {
  if (typeof localStorage !== 'undefined') {
    let raw;
    try { raw = localStorage.getItem(NOTES_KEY); } catch { return readStored(store); }
    if (raw === cachedRaw && cachedNotes) return cachedNotes;
    const notes = readStored(store);
    cachedRaw = raw;
    cachedNotes = notes;
    return notes;
  }
  return readStored(store);
};
if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
  window.addEventListener('storage', (e) => {
    if (!e || e.key === null || e.key === NOTES_KEY) invalidateNotes();
  });
}
function save(next, done) {
  if (!store.set(NOTES_KEY, next)) { toast('备注没有保存：页面存储不可写', 'err'); return false; }
  invalidateNotes();
  if (done) toast(done);
  bus.emit('self-notes');
  renderSoon();
  return true;
}

async function edit(title, current, write) {
  const v = await promptDialog(title, { value: current?.text || '', label: '只给你自己看，不发给 Agent（留空删除）', placeholder: '例如：等 SCM 编完再跑压测', maxLength: NOTE_MAX });
  if (v === null) return;
  save(write(readNotes(), v), v.trim() ? '已留言' : current ? '已删除留言' : '');
}

const mark = (text, name) => h('span.self-note', { title: text, 'aria-label': `${name}：给自己的留言：${text}` }, icon('edit'));

addAgentRowExtra((a) => {
  if (!a?.run) return null;
  const n = agentNote(readNotes(), a.run);
  return n ? { node: mark(n.text, a.title || 'Agent'), label: '留言：' + n.text } : null;
}, { nav: true });

extendSidebar({
  agentMenu: (ws, item, title) => {
    const n = agentNote(readNotes(), item.run);
    return [{ label: n ? '改给自己的留言…' : '给自己留一句…', icon: 'edit', title: n?.text,
      onClick: () => edit(`给自己留一句 · ${title}`, n, (cur, v) => setAgentNote(cur, item.run, v, { title })) }];
  },
  menu: (ws, it) => {
    if (it.kind !== 'task' || it.retired) return [];
    const n = taskNote(readNotes(), ws.id, it.name);
    return [{ label: n ? '改给自己的留言…' : '给自己留一句…', icon: 'edit', title: n?.text,
      onClick: () => edit(`给自己留一句 · 任务「${it.name}」`, n, (cur, v) => setTaskNote(cur, ws.id, it.name, v)) }];
  },
  badge: (ws, it) => {
    const n = it.kind === 'task' ? taskNote(readNotes(), ws.id, it.name) : null;
    return n ? { label: '留言：' + n.text, el: mark(n.text, it.name) } : null;
  },
});

// Retirement: the complete terminal listing, and each workspace record loomd
// returns (a task retired here, in another tab or by the CLI).
const prune = (next) => { if (next) save(next); };
bus.on('agent-terminals', (list) => prune(pruneAgents(readNotes(), list)));
bus.on('workspace-updated', ({ ws } = {}) => prune(pruneTasks(readNotes(), ws)));
bus.on('workspace', () => {
  let notes = readNotes(), changed = false;
  for (const ws of app.workspaces) { const next = pruneTasks(notes, ws); if (next) { notes = next; changed = true; } }
  if (changed) save(notes);
});
