import { nativeMembers, memberTasks } from './agent-members-model.js';
import { memberModel } from './team-search-model.js';
import { taskHeads, rowTone } from './bgtasks-model.js';
import { memberLifecycle, stateEnded, taskAsk } from './team-model.js';
import { plainMarkdownExcerpt } from './markdown-model.js';

const cleanPreview = (s) => {
  if (!s) return '';
  return typeof plainMarkdownExcerpt === 'function' ? plainMarkdownExcerpt(s, 160) : String(s).replace(/\s+/g, ' ').trim();
};

const titles = {
  waiting: '等待主会话', error: '执行失败', active: '进行中', starting: '启动中', queued: '排队中',
  blocked: '受阻', sent: '已派发', stopped: '已停止', done: '已完成',
};

function nativeTone(member) {
  const state = memberLifecycle(member);
  if (state) return state === 'running' ? 'active' : state;
  if (['failed', 'error'].includes(member.status)) return 'error';
  if (['stopped', 'interrupted'].includes(member.status)) return 'stopped';
  return 'done';
}

const dispatchKey = ({ id, task }) => id && (task ? id : 'native:' + id);

// Group only inside one answer. Each dispatch keeps its original transcript
// ID for inspection, including when the same worker gets another instruction.
export function delegationThreads(calls) {
  const threads = new Map();
  for (const call of calls) {
    const key = dispatchKey(call.delegate) || call;
    let thread = threads.get(key);
    if (!thread) {
      thread = { id: call.id, children: [] };
      threads.set(key, thread);
    }
    thread.children.push(call);
  }
  return [...threads.values()];
}

// A follow-up shares its worker's ID. Only its latest dispatch may show
// current progress. The previous dispatch keeps its original receipt.
export function projectDelegations(calls, card, tasks, run) {
  if (!run || card?.run !== run) card = null;
  const last = new Map(), live = new Map();
  for (const call of calls) {
    const key = dispatchKey(call.delegate);
    if (key) last.set(key, call);
  }
  for (const m of nativeMembers(card)) {
    const call = last.get('native:' + m.id);
    if (!call) continue;
    const tone = nativeTone(m);
    live.set(call, { id: m.id, model: modelLabel(m), started: m.started, ended: m.ended || '', steps: m.steps || 0,
      phase: m.phase || '', tone, reply: m.activity, preview: tone === 'active' && cleanPreview(m.activity) || '' });
  }
  if (run && calls.some(c => c.delegate.task)) {
    const heads = taskHeads(tasks.filter(t => t.run === run), memberTasks(card));
    const byId = new Map((card?.members || []).filter(m => m.task).map(m => [m.task.id, m]));
    for (const task of heads.values()) {
      const call = last.get('task:' + task.id);
      if (!call?.delegate.task) continue;
      const member = byId.get(task.id);
      const tone = taskTone(task, member);
      live.set(call, { id: 'task:' + task.id, task: task.id, title: task.name, model: task.model || task.cli,
        started: task.started || task.created, ended: task.finished || member?.ended || '',
        steps: task.steps || member?.steps || 0, phase: task.phase || member?.phase || '',
        tone, preview: tone === 'active' && cleanPreview(task.progress) || '',
        reply: task.progress || task.summary || task.errorSummary || task.queueMessage });
    }
  }
  return calls.map(tool => {
    const d = tool.delegate, match = live.get(tool);
    const tone = match?.tone || d.tone;
    return { ...d, tool, tone, state: titles[tone], id: match?.id || '', task: match?.task,
      started: match?.started || d.started, ended: match?.ended || '', steps: match?.steps || 0,
      phase: match?.phase || d.role || '', title: match?.title || d.title, model: match?.model || d.model, preview: match?.preview,
      reply: tone === 'waiting' || tone === 'blocked' ? '' : d.reply || match?.reply || '' };
  });
}

function taskTone(task, member) {
  if (task.state === 'cancelled' || task.outcome === 'cancelled') return 'stopped';
  if (task.state === 'failed' || task.outcome === 'failed') return 'error';
  if (task.outcome === 'blocked' && stateEnded(task.state) && !task.autoPending && !task.autoNext) return 'blocked';
  if (!stateEnded(task.state) && (task.ask ?? taskAsk(member?.task))) return 'waiting';
  if (task.state === 'starting') return 'starting';
  return rowTone(task);
}

export const isOngoing = row => !!row.id && ['active', 'waiting', 'queued', 'starting'].includes(row.tone);

export function delegationProgress(rows) {
  let active = 0, done = 0, failed = 0, blocked = 0, stopped = 0, since = '';
  for (const row of rows) {
    if (row.tone === 'done') done++;
    else if (row.tone === 'error') failed++;
    else if (row.tone === 'blocked') blocked++;
    else if (row.tone === 'stopped') stopped++;
    else if (isOngoing(row)) {
      active++;
      if (Date.parse(row.started) > 0 && (!since || Date.parse(row.started) < Date.parse(since))) since = row.started;
    }
  }
  return { active, since, done, failed, blocked, stopped, total: rows.length };
}

// A CLI name can stand in when no model is known. Keep observed usage
// ahead of requested models, especially after a fallback.
function modelLabel(member, task) {
  const value = memberModel(member, task);
  return value === '模型未知' ? (task?.cli || member?.cli) : value;
}

// Only a server that resolved the requested session may include its earlier
// runs. Older servers use exact run IDs and may ignore unknown filters.
export function scopedTaskRows(page, run) {
  if (!run || (page.scopeRun && page.scopeRun !== run)) return [];
  return page.scopeRun === run ? page.rows : page.rows.filter(t => t.run === run);
}

export function taskRoundRows(history, tasks) {
  const live = new Map(tasks.map(t => [t.id, t]));
  return history.map(record => {
    const current = live.get(record.id);
    const task = current && current.run === record.run && !stateEnded(record.state) ? current : record;
    const tone = taskTone(task);
    return {
      id: 'task:' + record.id, title: `第 ${record.round} 轮`, model: modelLabel(null, task), tone, state: titles[tone],
      started: task.started || task.created, ended: task.finished,
      preview: tone === 'active' ? cleanPreview(task.progress) : tone === 'done' ? cleanPreview(task.summary) : '',
    };
  });
}

export function sessionDelegates(card, tasks, history = [], search = false) {
  if (!card) return [];
  const rows = nativeMembers(card).map(m => {
    const tone = nativeTone(m);
    return {
      id: 'native:' + m.id, title: m.name || '子代理', model: modelLabel(m),
      tone, started: m.started, ended: m.ended, steps: m.steps || 0, preview: tone === 'active' && cleanPreview(m.activity) || '',
      workflow: m.workflow, phase: m.phase,
    };
  });
  if (card.run) {
    const byId = new Map((card.members || []).filter(m => m.task).map(m => [m.task.id, m]));
    const live = tasks.filter(task => task.run === card.run);
    const members = memberTasks(card);
    const heads = taskHeads(live, history.length ? members.concat(history) : members);
    const past = history.length ? new Map(history.map(t => [t.id, t])) : null;
    // Search returns matching executions, including earlier rounds of a
    // family whose newest execution is already in the live feed.
    const matches = [];
    if (search && past) {
      for (const t of past.values()) if (heads.get(t.taskID || t.id)?.id !== t.id) matches.push(t);
    }
    for (const task of matches.length ? [...heads.values(), ...matches] : heads.values()) {
      const member = byId.get(task.id);
      const tone = taskTone(task, member);
      const record = past?.get(task.id);
      rows.push({
        ...(record?.rounds > 1 && { family: record.taskID, rounds: record.rounds, round: record.round }),
        id: 'task:' + task.id, task: task.id, title: task.name || member?.name || 'Argo Task',
        model: modelLabel(member, task), steps: task.steps || member?.steps || 0,
        tone, preview: tone === 'active' ? cleanPreview(task.progress) : search && tone === 'done' ? cleanPreview(record?.summary) : '', created: task.created,
        started: task.started || member?.started || task.created, ended: task.finished || member?.ended,
        workflow: member?.workflow || task.workflow, phase: member?.phase || task.phase,
      });
    }
  }
  for (const row of rows) row.state = titles[row.tone];
  return rows.sort((a, b) => Number(isOngoing(b)) - Number(isOngoing(a))
    || (Date.parse(b.started) || 0) - (Date.parse(a.started) || 0));
}

// The task list also contains dispatches made in scripts, without a
// recognizable tool call. Match by execution ID first. For the remaining
// rows, use successive user messages as the boundaries of visible turns.
// A live task outside that window belongs to the session, not the last turn.
export function delegateBatches(rows, linked, groups) {
  const batches = new Map();
  if (!rows.length) return batches;
  const turns = [];
  for (const group of groups) {
    if (group.kind === 'user') {
      // An undated prompt ends the previous reliable range. Do not reach
      // across it to attach queued work to an earlier conversation.
      const start = Date.parse(group.at);
      if (turns.length) turns.at(-1).end = start;
      turns.push({ start, end: Infinity, id: '' });
    }
    if (group.kind === 'assistant' && turns.length) turns.at(-1).id = group.id;
  }
  for (const row of rows) {
    if (linked.has(row.id)) continue;
    const at = Date.parse(row.created || row.started);
    const turn = at > 0 && turns.findLast(t => t.start > 0 && t.start <= at && at < t.end);
    const key = turn?.id || '';
    if (!key && !isOngoing(row)) continue;
    if (!batches.has(key)) batches.set(key, []);
    batches.get(key).push(row);
  }
  return batches;
}

export function delegateCoverage(coverage) {
  if (!coverage) return '';
  const { total, retained, omittedHistory } = coverage;
  return [total > retained && `任务摘要保留 ${retained}/${total} 项`,
    omittedHistory > 0 && `已省略 ${omittedHistory} 个历史轮次`].filter(Boolean).join('，');
}
