// The sidebar's 「后台任务」 group (UT-01), the parts without DOM: which
// background tasks it lists, how they group by --team, and the words on a
// row. node --test web/dev/test/bgtasks.test.mjs
import { stateLabel, stateEnded, baseLine } from './team-model.js';
import { uiStatus, sinceOf } from './agentstate.js';
import { autonomyLabel } from './autonomy.js';
import { memberTasks, nativeMembers } from './agent-members-model.js';

// Ended tasks stay listed this long; running and queued ones always do.
export const RECENT_MS = 24 * 3600 * 1000;
export const VISIBLE_TASKS = 3;

const OUTCOME = {
  reported_done: '汇报完成', partial: '部分完成', blocked: '受阻', unreported: '缺少汇报',
  protocol_error: '协议错误', unsupported: '历史协议', failed: '失败', cancelled: '已取消',
};

// The task poll covers the current workspace, including CLI-only tasks. The
// agent feed is immediate and includes work done in a different checkout.
// Keep ended rows while merging so a stale poll cannot revive a finished run.
export function taskHeads(tasks, members) {
  const heads = new Map();
  const add = (t) => {
    const key = t.taskID || t.id;
    const old = heads.get(key);
    if (old) {
      if (old.id === t.id) {
        if (stateEnded(old.state) || !stateEnded(t.state)) return;
      } else if (Date.parse(old.created) >= Date.parse(t.created)) return;
    }
    heads.set(key, t);
  };
  for (const t of tasks) add(t);
  for (const t of members) add(t);
  return heads;
}

// The server trims old executions, not people. An untrimmed roster can
// still contain several rounds belonging to the same task.
export function teamSize(agent) {
  if (agent.memberRetention) return agent.memberRetention.total;
  if (!agent.members?.length) return 0;
  const native = nativeMembers(agent).length;
  if (native === agent.members.length) return native;
  return native + taskHeads([], memberTasks(agent)).size;
}

export function sidebarTasks(tasks, items, { filter = 'all', needle = '', now = Date.now() } = {}) {
  const owners = new Set();
  const fromMembers = [];
  for (const item of items) {
    if (!item.run) continue;
    owners.add(item.run);
    for (const t of memberTasks(item.agent)) fromMembers.push(t);
  }
  const heads = taskHeads(tasks, fromMembers);
  const byOwner = new Map();
  for (const t of heads.values()) {
    const attention = needsLead(t);
    if (stateEnded(t.state) && !t.autoPending && (!attention || now - Date.parse(t.finished || t.created) > RECENT_MS)) continue;
    if (filter === 'unseen' || filter === 'working' && attention || filter === 'attention' && !attention) continue;
    if (needle && ![t.name, t.id, t.team, t.cli].some((v) => v?.toLocaleLowerCase().includes(needle))) continue;
    const run = owners.has(t.run) ? t.run : '';
    if (!byOwner.has(run)) byOwner.set(run, []);
    byOwner.get(run).push(t);
  }
  for (const rows of byOwner.values()) rows.sort((a, b) =>
    Number(b.outcome === 'blocked') - Number(a.outcome === 'blocked') ||
    Number(needsLead(a)) - Number(needsLead(b)) || Date.parse(b.created) - Date.parse(a.created));
  return byOwner;
}

// A task the lead has to look at: a question/blocker, or an ended round that
// is not reported_done and will not continue by itself.
export function needsLead(t) {
  if (t.autoPending || t.autoNext) return false;
  if (t.outcome === 'blocked') return true;
  return stateEnded(t.state) && t.outcome !== 'reported_done' && t.outcome !== 'cancelled';
}

// FT20-05: tasks without a lead that ended their round waiting on the user
// (a question or blockers), newest first. They have nobody else to answer.
export function waitingTasks(tasks) {
  return (tasks || []).filter((t) => !t.run && t.ask && stateEnded(t.state) && t.outcome === 'blocked' && !t.autoPending && !t.autoNext)
    .sort((a, b) => Date.parse(b.finished || b.created) - Date.parse(a.finished || a.created));
}

// The status bar item for them: {text, title}, null when there are none.
export function waitingItem(tasks) {
  const list = waitingTasks(tasks);
  if (!list.length) return null;
  return {
    text: `${list.length} 个后台任务等你回答`,
    title: list.map((t) => `${t.name}：${t.ask}`).join('\n') + '\n点击打开最近一个的过程；答复：argo task answer <id>',
    first: list[0].id,
  };
}

// The short state text on a row.
export function rowState(t) {
  if (t.autoPending) return '即将自动续跑';
  if (t.autoNext) return '已自动续跑';
  if (t.state === 'queued') return t.blockedReason ? '依赖受阻' : '排队中';
  if (!stateEnded(t.state)) return t.autoRound ? `${stateLabel(t.state)} · 自动续跑 ${t.autoRound}/${t.autoLimit}` : stateLabel(t.state);
  return OUTCOME[t.outcome] || stateLabel(t.state);
}

// The status dot tone (terminals.js statusEl states).
export function rowTone(t) {
  if (needsLead(t)) return t.outcome === 'blocked' ? 'waiting' : 'error';
  if (t.state === 'queued') return 'queued';
  if (!stateEnded(t.state) || t.autoPending) return 'active';
  return 'done';
}

// The row's tooltip and accessible description, one fact per line.
export function rowDetail(t) {
  return [
    t.name,
    t.team && '分组：' + t.team,
    `${t.cli}${t.role ? ' · ' + t.role : ''} · ${autonomyLabel(t.autonomy)}`,
    rowState(t),
    t.queueMessage && t.state === 'queued' ? '排队原因：' + t.queueMessage : '',
    t.blockedReason ? '受阻：' + t.blockedReason : '',
    t.autoRound ? `自动续跑第 ${t.autoRound}/${t.autoLimit} 次` : '',
    t.autoError || '',
    t.scopeError && t.autonomy !== 'full' ? '未隔离：' + t.scopeError : '',
    t.summary ? '汇报：' + t.summary : '',
    baseLine(t.worktree),
    t.error ? '错误：' + (t.errorSummary ? `${t.errorSummary}\n${t.error}` : t.error) : '',
    t.workdir,
    t.id,
  ].filter(Boolean).join('\n');
}

// FT89-01: the machine-wide task limits (GET /api/tasks capacity) as one
// line, 「cli-a 17/30 · cli-b 6/6」; CLIs without a limit are one count.
export function capacityText(cap) {
  if (!cap) return '';
  const parts = (cap.rows || []).map((r) => `${r.key} ${r.running}/${r.limit}`);
  if (!parts.length) return cap.active ? `${cap.active} 个运行中` : '';
  if (cap.other) parts.push(`其他 ${cap.other} 个运行中`);
  return parts.join(' · ');
}

// The lead must have sat at its prompt this long before a reminder shows.
export const FILL_IDLE_MS = 3 * 60 * 1000;
const AT_PROMPT = new Set(['done', 'interrupted', 'idle']);

// The 「提醒 LD 补满」 reminders for lead agent a: a 「保持满员」 CLI with free
// slots and nothing queued (nor held by the load), while a has been at its
// prompt for FILL_IDLE_MS with no message waiting for it. A dismissed
// reminder (by dismissKey) stays away until the running count changes.
// Nothing here sends anything.
export function fillReminders(cap, a, now, dismissed) {
  if (!cap || !a?.leader || cap.loadQueued || !AT_PROMPT.has(uiStatus(a)) || a.queued > 0) return [];
  const since = sinceOf(a) || Date.parse(a.created) || 0;
  if (!since || now - since < FILL_IDLE_MS) return [];
  const minutes = Math.floor((now - since) / 60000);
  return (cap.rows || []).filter((r) => r.keepFull && r.free > 0 && !r.queued).map((r) => ({
    key: r.key,
    free: r.free,
    dismissKey: `${a.run}:${r.key}:${r.running}`,
    text: `${r.key} 空了 ${r.free} 个名额 · ${minutes} 分钟`,
    message: fillMessage(cap.fillText, r),
  })).filter((x) => !dismissed.has(x.dismissKey));
}

const fillMessage = (tpl, r) => (tpl || '').replace(/\{(cli|running|limit|free)\}/g, (_, k) => String(k === 'cli' ? r.key : r[k]));

// ---------- FT176-01: the limits form behind 「cli-a 17/30」 ----------

// A share (0–1) as a whole percent of the CPUs (0.75 → '75', 0 → ''): the
// load gate, and the CPU/memory dispatch limits (FT20-02) that admission
// now enforces.
const sharePct = (v) => (v > 0 ? String(Math.round(v * 100)) : '');

// limitsForm is what the form opens with: one row per tasks.limits key
// (largest first, as the header lists them), the total, the load gate and
// the two dispatch limits.
export function limitsForm(cap) {
  return {
    rows: (cap?.rows || []).map((r) => ({ key: r.key, limit: String(r.limit) })),
    total: String(cap?.total ?? ''),
    load: sharePct(cap?.maxLoad || 0),
    cpu: sharePct(cap?.maxCPU || 0),
    mem: sharePct(cap?.maxMem || 0),
    upstream: cap?.upstream === true,
    upstreamErrors: String(cap?.upstreamErrors ?? 5),
    upstreamSessions: String(cap?.upstreamSessions ?? 3),
    upstreamHold: cap?.upstreamHold || '10m',
  };
}

// limitsBase is the values the form was opened on, for the server's 409.
export function limitsBase(cap) {
  const limits = {};
  for (const r of cap?.rows || []) limits[r.key] = r.limit;
  return { limit: cap?.total ?? 0, limits, maxLoad: cap?.maxLoad || 0, maxCPU: cap?.maxCPU || 0, maxMem: cap?.maxMem || 0,
    upstream: cap?.upstream === true, upstreamErrors: cap?.upstreamErrors ?? 5, upstreamSessions: cap?.upstreamSessions ?? 3, upstreamHold: cap?.upstreamHold || '10m' };
}

const posInt = (s) => (/^\s*\d+\s*$/.test(String(s)) && +s >= 1 ? +s : null);

// shareEdit checks one percent field against base: {value} or {error}. An
// untouched field keeps base's exact value (0.725 shows as 73 and must not
// be saved as 0.73), the same rule as the load gate.
function shareEdit(label, raw, base) {
  const s = String(raw ?? '').trim();
  if (s === sharePct(base)) return { value: base };
  if (!/^\d+(\.\d+)?$/.test(s)) return { error: `${label}要填 1–100 的数字（百分比）` };
  const v = +s / 100;
  if (!(v > 0 && v <= 1)) return { error: `${label}要在 1–100% 之间` };
  return { value: v };
}

// limitsEdit checks the filled form against base: {next} or {error}. A row
// with an empty name and no number is a blank 「添加」 row and is dropped.
export function limitsEdit(base, form) {
  const limits = {};
  const seen = new Map();
  for (const r of form.rows) {
    const key = String(r.key || '').trim();
    const raw = String(r.limit ?? '').trim();
    if (!key && !raw) continue;
    if (!key) return { error: '有一行没有填 CLI 或引擎的名字' };
    const n = posInt(raw);
    if (n == null) return { error: `${key} 的上限要填正整数` };
    if (seen.has(key.toLowerCase())) return { error: `${key} 与 ${seen.get(key.toLowerCase())} 重复` };
    seen.set(key.toLowerCase(), key);
    limits[key] = n;
  }
  const limit = posInt(form.total);
  if (limit == null) return { error: '全局上限要填正整数' };
  const load = String(form.load ?? '').trim();
  let maxLoad;
  if (load === sharePct(base.maxLoad)) maxLoad = base.maxLoad;
  else if (load === '' || load === '0') maxLoad = 0;
  else if (/^\d+(\.\d+)?$/.test(load)) maxLoad = +load / 100;
  else return { error: '负载门槛要填数字（百分比），留空表示不检查负载' };
  const cpu = shareEdit('CPU 派活上限', form.cpu, base.maxCPU);
  if (cpu.error) return cpu;
  const mem = shareEdit('内存派活上限', form.mem, base.maxMem);
  if (mem.error) return mem;
  const upstreamErrors = posInt(form.upstreamErrors);
  const upstreamSessions = posInt(form.upstreamSessions);
  if (upstreamErrors == null || upstreamSessions == null) return { error: '上游错误次数和会话数都要填正整数' };
  const upstreamHold = String(form.upstreamHold ?? '').trim();
  if (!upstreamHold) return { error: '上游暂缓时间要填时长，例如 10m' };
  return { next: { limit, limits, maxLoad, maxCPU: cpu.value, maxMem: mem.value,
    upstream: form.upstream === true, upstreamErrors, upstreamSessions, upstreamHold } };
}

// limitsLiveText is the form's live line: this host's current CPU and memory
// against the values currently typed, and how many queued tasks wait for
// which admission reason. It reads the form, not the saved config, so the
// user sees what saving would do.
export function limitsLiveText(form, usage, cap) {
  const pctText = (v) => (Number.isFinite(v) ? `${v.toFixed(1)}%` : '—');
  const over = (v, raw) => {
    const t = +raw;
    return Number.isFinite(v) && Number.isFinite(t) && t > 0 && v >= t;
  };
  const parts = [];
  if (usage) {
    const cpu = usage.cpu, mem = usage.mem;
    parts.push(`这台机器现在 CPU ${pctText(cpu)}${over(cpu, form.cpu) ? '（超过上限，新任务排队）' : ''}`,
      `内存 ${pctText(mem)}${over(mem, form.mem) ? '（超过上限，新任务排队）' : ''}`);
  }
  const q = cap?.queuedByReason || {};
  const waits = [
    q.cpu ? `${q.cpu} 个任务在等 CPU 降下来` : '',
    q.mem ? `${q.mem} 个任务在等内存降下来` : '',
    q.sample ? `${q.sample} 个任务在等采样恢复` : '',
    q.upstream ? `${q.upstream} 个任务因上游异常排队` : '',
  ].filter(Boolean);
  if (waits.length) parts.push(waits.join('，'));
  return parts.join('；');
}

// The toast after a save.
export function limitsSavedText(changes) {
  return changes?.length ? '已保存后台任务名额：' + changes.join('；') : '名额没有变化';
}

// 「告诉 LD」: one fixed-format sentence, so the lead can retire its own
// script for the same limits.
export function limitsLdText(changes) {
  return `【Argo 名额变更】config.json 的 tasks 已改：${changes.join('；')}。Argo 队列下一次准入起按新值（已在运行的任务不受影响）。如果你自己的脚本也管这些上限、负载门槛或 CPU/内存派活上限，请停用它，以 Argo 为准。`;
}
