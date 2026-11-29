// FT118-04: after /clear an Agent in a task no longer has the task brief it
// was started with (requirement, the other repos' worktrees). The session
// view says so once per /clear, with 「重新附上任务说明」: the same text as
// FT117-01's (taskBrief), editable before it is sent. The plan and 「说：…」
// lines already follow the new session (loomd reads its transcript).
import { h, icon, store } from './util.js';
import { app } from './state.js';
import { modal } from './ui.js';
import { sessionNotices } from './agents.js';
import { taskBrief, briefPrompt } from './taskflow-model.js';

const SEEN = 'loom.seen'; // one record of one-time notices, by key
const seenKey = (run, cleared) => `brief-cleared:${run}:${cleared}`;
const seen = (key) => { const s = store.get(SEEN, {}); return !!(s && typeof s === 'object' && s[key]); };
const markSeen = (key) => { const s = store.get(SEEN, {}); store.set(SEEN, { ...(s && typeof s === 'object' ? s : {}), [key]: true }); };

async function resend(a, text, done) {
  const field = h('textarea.text', { id: 'brief-text', rows: '10', spellcheck: 'false', 'aria-label': '任务说明' });
  field.value = text;
  const { deliver } = await import('./delivery.js');
  const sent = await modal({ title: '重新附上任务说明', center: true,
    body: [h('p.hint', '发给这个 Agent 的第一段说明，可以先改再发送。'), field],
    init: () => field.focus(),
    buttons: [
      { label: '取消', value: false },
      // Stays open when the delivery failed (deliver already said why).
      { label: '发送', primary: true, onClick: async () => (await deliver({ terminal: a.terminal, text: field.value, submit: true, source: 'task-brief' })).ok },
    ] });
  if (!sent) return;
  // A /clear while the dialog was open came before this text: it is covered.
  const now = app.agents.get(a.run)?.cleared;
  if (now) markSeen(seenKey(a.run, now));
  done();
}

sessionNotices.push((a, d) => {
  const cleared = d ? d.cleared : a.cleared;
  if (!cleared || !a.terminal) return null;
  const brief = taskBrief(app.ws, d?.cwd || a.cwd);
  const key = seenKey(a.run, cleared);
  if (!brief || seen(key)) return null;
  const el = h('div.dr-hookfail.dr-cleared', { role: 'status' },
    h('div.dr-hookfail-text', icon('warn'), h('b', '会话已清空，任务说明不在了')),
    h('div.dr-hookfail-hint', '这个 Agent 执行了 /clear：建任务时告诉它的需求和其他仓库的 worktree 已不在上下文里。'),
    h('div.dr-cleared-acts',
      h('button.btn.sm', { type: 'button', title: brief.sub, onclick: () => resend(a, briefPrompt(brief), close) }, icon('send'), '重新附上任务说明'),
      h('button.btn.sm', { type: 'button', onclick: () => close() }, '不用了')));
  function close() { markSeen(key); el.remove(); }
  return el;
});
