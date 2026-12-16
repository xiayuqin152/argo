import { nativeMembers, memberTasks } from './agent-members-model.js';
import { taskHeads, rowTone } from './bgtasks-model.js';
import { memberLifecycle, stateEnded } from './team-model.js';

const titles = {
  waiting: '等待主会话', error: '执行失败', active: '进行中', starting: '启动中', queued: '排队中',
  sent: '已派发', stopped: '已停止', done: '已完成',
};

function nativeTone(member) {
  const state = memberLifecycle(member);
  if (state) return state === 'running' ? 'active' : state;
  if (['failed', 'error'].includes(member.status)) return 'error';
  if (['stopped', 'interrupted'].includes(member.status)) return 'stopped';
  return 'done';
}

// A follow-up shares its worker's ID. Only its latest dispatch may show
// current progress. The previous dispatch keeps its original receipt.
export function projectDelegations(calls, card, tasks, run) {
  if (!run || card?.run !== run) card = null;
  const last = new Map(), live = new Map();
  for (const call of calls) {
    const d = call.delegate;
    if (d.id) last.set(d.task ? d.id : 'native:' + d.id, call);
  }
  for (const m of nativeMembers(card)) {
    const call = last.get('native:' + m.id);
    if (!call) continue;
    live.set(call, { id: m.id, model: m.model || m.cli, started: m.started, tone: nativeTone(m), reply: m.activity });
  }
  if (run && calls.some(c => c.delegate.task)) {
    const heads = taskHeads(tasks.filter(t => t.run === run), memberTasks(card));
    for (const task of heads.values()) {
      const call = last.get('task:' + task.id);
      if (!call?.delegate.task) continue;
      const tone = taskTone(task);
      live.set(call, { id: 'task:' + task.id, task: task.id, title: task.name, model: task.model || task.cli, started: task.started || task.created,
        tone, reply: task.summary || task.errorSummary || task.queueMessage });
    }
  }
  return calls.map(tool => {
    const d = tool.delegate, match = live.get(tool);
    const tone = match?.tone || d.tone;
    return { ...d, tool, tone, state: titles[tone], id: match?.id || '', task: match?.task,
      started: match?.started, title: match?.title || d.title, model: match?.model || d.model, reply: d.reply || match?.reply || '' };
  });
}

function taskTone(task) {
  if (task.outcome === 'cancelled') return 'stopped';
  if (task.state === 'failed' || task.outcome === 'failed') return 'error';
  if (task.ask && !stateEnded(task.state)) return 'waiting';
  if (task.state === 'starting') return 'starting';
  return rowTone(task);
}

export const isOngoing = row => !!row.id && ['active', 'waiting', 'queued', 'starting'].includes(row.tone);

export function delegationProgress(rows) {
  let active = 0, done = 0, failed = 0, since = '';
  for (const row of rows) {
    if (row.tone === 'done') done++;
    else if (row.tone === 'error') failed++;
    else if (isOngoing(row)) {
      active++;
      if (Date.parse(row.started) > 0 && (!since || Date.parse(row.started) < Date.parse(since))) since = row.started;
    }
  }
  return { active, since, done, failed, total: rows.length };
}

export function sessionDelegates(card, tasks) {
  if (!card) return [];
  const rows = nativeMembers(card).map(m => ({
    id: 'native:' + m.id, title: m.name || '子代理', model: m.model || m.cli,
    tone: nativeTone(m), started: m.started, ended: m.ended,
    workflow: m.workflow, phase: m.phase,
  }));
  if (card.run) {
    const byId = new Map((card.members || []).filter(m => m.task).map(m => [m.task.id, m]));
    const heads = taskHeads(tasks.filter(task => task.run === card.run), memberTasks(card));
    for (const task of heads.values()) {
      const member = byId.get(task.id);
      rows.push({
        id: 'task:' + task.id, title: task.name || member?.name || 'Argo Task',
        model: task.model || member?.model || task.cli,
        tone: taskTone(task), started: task.started || member?.started || task.created, ended: task.finished || member?.ended,
        workflow: member?.workflow, phase: member?.phase,
      });
    }
  }
  for (const row of rows) row.state = titles[row.tone];
  return rows.sort((a, b) => Number(isOngoing(b)) - Number(isOngoing(a))
    || (Date.parse(b.started) || 0) - (Date.parse(a.started) || 0));
}
