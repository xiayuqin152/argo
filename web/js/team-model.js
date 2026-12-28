// Team orchestration (docs/api.md v1.23), the parts without DOM: role table
// editing rules, labels for task states and reports, the send/again chain,
// and transcript text for xterm. node --test web/dev/test/team.test.mjs
import { statusText } from './status-words.js';
import { redactText } from './redact.js';

import { AUTONOMY_FIELD, validAutonomy } from './autonomy.js';

// Prioritize whole branches. Only roots compete with one another, so a
// descendant never leaves its real parent when two entries share a race.
export function teamOutlineComponents(rows, lifeById) {
  const priority = { waiting: 0, running: 1, starting: 2, queued: 3 };
  const components = [], races = new Map();
  let branch;
  for (const m of rows) {
    if (m.treeDepth === 1 || !branch) {
      const race = m.task?.race?.id;
      branch = race && races.get(race);
      if (!branch) {
        branch = { race, members: [], roots: 0, prio: 4 };
        if (race) races.set(race, branch);
        components.push(branch);
      }
      branch.roots++;
    }
    branch.members.push(m);
    branch.prio = Math.min(branch.prio, priority[lifeById.get(m.id)] ?? 4);
  }
  return components.sort((a, b) => a.prio - b.prio);
}

// UT-02: the automatic-continuation line of a task card, or ''.
export function autoLine(c) {
  if (c?.autoPending) return '本轮未完成，即将在同一会话自动续跑';
  if (c?.autoNext) return `已自动续跑 → ${c.autoNext}`;
  if (c?.autoError) return c.autoError;
  if (c?.autoRound) return `自动续跑第 ${c.autoRound}/${c.autoLimit} 次`;
  return '';
}
// D75: a restricted task that runs without its own systemd scope; loomd
// cannot tell its adopted processes from the user.
export const unisolated = (c) => !!c?.scopeError && c.autonomy !== 'full';
export const autonomyTitle = (c) => unisolated(c) ? `${AUTONOMY_FIELD}；未隔离：${c.scopeError}` : AUTONOMY_FIELD;
// The role settings' warning on a host without systemd user scopes.
export const isolationNote = (why) => `这台主机无法隔离受限任务（${why}）：后台运行或被 init 收养的进程按用户身份调用 Argo，上面「不能派出更高级别、不能操作浏览器或 Mac」的限制只对任务进程树内的调用有效。`;

// process states of a background task
const STATES = {
  queued: [statusText('queued'), 'idle'],
  starting: ['启动中', 'active'], running: [statusText('running'), 'active'], done: [statusText('done'), 'complete'],
  failed: ['失败', 'error'], cancelled: ['已取消', 'idle'], crashed: ['崩溃', 'error'],
};
export const stateLabel = (s) => STATES[s]?.[0] || s || '未知';
export const stateTone = (s) => STATES[s]?.[1] || 'idle';
export const stateEnded = (s) => ['done', 'failed', 'cancelled', 'crashed'].includes(s);

// What a task waits on, read like loomd's TaskAsk: a pending question, the
// round's blockers (the card folds both from its messages), else a blocked
// report's blockers or summary. '' when it waits on nothing.
export function taskAsk(t) {
  if (!t) return '';
  if (t.question) return t.question.question?.text || '';
  if (t.blockers?.length) return t.blockers.join('；');
  if (t.report?.status === 'blocked') return t.report.blockers?.length ? t.report.blockers.join('；') : (t.report.summary || '');
  return '';
}

// One lifecycle for a team member (a native child or a CLI task card), read
// by the Lead's LD ×N count. For CLI tasks, failed/cancelled and continued
// rounds never wait; only the latest round's ask, question or blockers can
// make a done/blocked member wait (loomd's TaskWaitsOnUser).
// running | starting | queued | waiting, or null for an ended member.
const hasEnded = (ended) => ended != null && ended !== '' && ended !== '0001-01-01T00:00:00Z' && Date.parse(ended) > 0;
export function memberLifecycle(member) {
  const task = member?.task;
  // Native waiting/pending members carry their last state time in ended;
  // only active members require a zero ended timestamp to count as running.
  if (task) {
    if (stateEnded(task.state)) {
      return task.state === 'done' && (!task.latest || task.latest === task.id) && task.outcome === 'blocked' && !task.autoPending && !task.autoNext && taskAsk(task) ? 'waiting' : null;
    }
    if (task.state === 'queued') return 'queued';
    if (task.state === 'starting') return 'starting';
    if (task.state === 'running' && !hasEnded(member.ended)) return member.ask || taskAsk(task) ? 'waiting' : 'running';
    return null;
  }
  if (member?.status === 'waiting') return 'waiting';
  if (member?.status === 'pending') return 'queued';
  if (member?.status === 'active' && !hasEnded(member.ended)) return member.ask ? 'waiting' : 'running';
  return null;
}

// the worker's own report status, shown apart from the process state
const OUTCOMES = {
  running: ['协作中', 'active'], reported_done: ['worker 汇报完成', 'ok'], partial: ['worker 部分完成', 'warn'],
  blocked: ['worker 受阻', 'bad'], unreported: ['缺少完整汇报', 'warn'], protocol_error: ['协议错误', 'bad'],
  unsupported: ['历史协议不支持', 'warn'], failed: ['执行失败', 'bad'], cancelled: ['已取消', 'idle'],
};
export function reportBadge(card) {
  if (!card?.outcome || card.outcome === 'running') return null;
  const [text, tone] = OUTCOMES[card.outcome] || [card.outcome, 'warn'];
  return { text, tone, title: card.protocolError || card.reportError || 'worker 自报；收件确认不代表审查或合并授权' };
}

// FT29-01: Argo's own check of a task — a header badge, or null while there
// is nothing to say (no check, the worker still working, or no done report).
const CHECKS = {
  checking: ['Argo 复核：运行中', 'active'], passed: ['Argo 复核：通过', 'ok'],
  failed: ['Argo 复核：失败', 'bad'], timeout: ['Argo 复核：超时', 'bad'], error: ['Argo 复核：出错', 'warn'],
  cancelled: ['Argo 复核：已取消', 'warn'], // BG192-01: waited for a slot and never ran
  // D76: a repository/role default this task's autonomy may not run itself
  unconfirmed: ['未复核（这一档不允许执行命令）', 'warn'],
};
const CHECK_SOURCES = { task: '派发时指定', repo: '仓库默认', role: '角色默认' };
export function checkBadge(card) {
  const c = card?.check;
  const v = CHECKS[c?.state];
  if (!v) return null;
  const facts = [c.command, c.exitCode != null ? `退出码 ${c.exitCode}` : '', CHECK_SOURCES[card.checkSource] || '', c.error || ''].filter(Boolean);
  // FT115-01: a check waiting for a slot or for the load.
  const text = c.state === 'checking' && c.queue ? `Argo 复核：排队中（${c.queue}）` : v[0];
  return { text, tone: v[1], title: facts.join(' · '), confirm: c.state === 'unconfirmed' };
}
// The worker reported done but Argo's check did not pass.
export const checkDisagrees = (card) => card?.outcome === 'reported_done' && ['failed', 'timeout'].includes(card?.check?.state);
// FT115-02: the last non-empty lines of a failed or timed-out check, shown
// on the card without opening the log; [] otherwise.
export const CHECK_FAIL_LINES = 5;
export const checkFailLines = (card) => (['failed', 'timeout'].includes(card?.check?.state)
  ? (card.check.tail || []).filter((l) => l.trim()).slice(-CHECK_FAIL_LINES) : []);
// 「让它按复核结果接着修」 continues the family's latest round only (an older
// round already has a successor).
export const canFixFromCheck = (card) => checkDisagrees(card) && (!card.latest || card.latest === card.id);

// FT29-02: what the execution's own process says about one verified command.
const FOUND = {
  ok: ['过程里找到 · 成功', 'ok'], failed: ['过程里找到 · 失败', 'bad'],
  missing: ['过程里没有这条命令', 'warn'], unknown: ['无法核对', 'dim'],
};
export function crosscheckNote(x) {
  const v = FOUND[x?.found];
  if (!v) return null;
  const text = x.found === 'failed' && x.exitCode != null ? `${v[0]}（退出码 ${x.exitCode}）` : v[0];
  const title = x.found === 'unknown' ? '经管道、在后台运行、没有结果，或这个 CLI 的过程里没有工具记录' : '按本轮过程里同一条 shell 命令（可带 cd 前缀或 nice/timeout 等前缀）的最后一次结果';
  return { text, tone: v[1], title };
}
export const mismatchText = (n) => (n > 0 ? `自报与过程不一致 ${n} 条` : '');

// FT29-04: guard regressions in the task's changes, as a header badge, or
// null when there are none. Each hit row reads `path:line  text`.
export function guardBadge(card) {
  const g = card?.guard;
  if (!g) return null;
  if (g.error) return { text: '没能检查改动', tone: 'warn', title: g.error };
  if (!g.summary) return null;
  if (!g.hits?.length) return { text: `累计工作树：${g.summary}`, tone: 'warn', title: g.summary };
  return { text: '累计工作树：待复核文本匹配', tone: 'warn', title: '任务工作树相对 base 的改动中有跳过测试、lint 忽略或删掉的测试，可能含先前、接管及前轮内容；有扫描预算，不是本轮专属或完整审查。点击查看，不改变任务结论' };
}
export function guardCounts(g) {
  if (!Array.isArray(g?.hits)) return '计数未提供';
  const shown = g.hits.length;
  const more = Number.isInteger(g.more) && g.more >= 0 ? g.more : null;
  const total = Number.isInteger(g.total) && g.total >= shown ? g.total : more === null ? null : shown + more;
  return total === null ? `已展示 ${shown} 条命中；总数及未展示数未提供`
    : `共 ${total} 条命中 · 已展示 ${shown} 条 · 未展示 ${more ?? total - shown} 条`;
}
export const guardRowText = (hit) => `${hit.path}${hit.line > 0 ? ':' + hit.line : ''}`;

// FT29-05: the card's latest mutation check (the task's check with every
// non-test change put back to the base), or null before the first.
const MUTATIONS = {
  red: ['变异验证：去掉修复后测试失败 ✓（测试有效）', 'ok'],
  green: ['变异验证：去掉修复后测试仍通过 ✗（可能是假绿）', 'bad'],
  timeout: ['变异验证：超时，没有结论', 'warn'],
  inconclusive: ['变异验证：没有结论', 'warn'], // BG496-01: the baseline failed or a signal ended the run
  error: ['变异验证：没能完成', 'warn'],
};
export function mutationLine(card) {
  const m = card?.mutation;
  if (!m) return null;
  if (m.state === 'running') {
    const text = m.started ? '变异验证：运行中' : `变异验证：排队中（${m.queue_message || '等重活名额'}）`;
    return { text, tone: 'active', title: m.command };
  }
  const v = MUTATIONS[m.state] || MUTATIONS.error;
  const facts = [m.command, m.exit_code != null ? `退出码 ${m.exit_code}` : '', m.reverted_total ? `恢复了 ${m.reverted_total} 个非测试文件` : '',
    m.tests?.length ? `保留测试文件 ${m.tests.length} 个` : '', m.slot_note || '', m.error || ''].filter(Boolean);
  const tail = m.tail?.length ? '\n' + m.tail.join('\n') : '';
  return { text: (m.state === 'error' || m.state === 'inconclusive') && m.error ? `${v[0]}：${m.error}` : v[0], tone: v[1], title: facts.join(' · ') + tail };
}
// The 「更多」 menu row: greyed out with the server's reason when it cannot run.
export function mutationItem(card) {
  const off = card?.mutationOff || '';
  return { label: '变异验证', disabled: !!off, sub: off, title: off || '在临时工作树里去掉非测试文件的改动，再跑这个任务的 check：失败说明测试有效' };
}

// the hint a failed task gets
export function failureHint(card) {
  if (!card) return '';
  if (card.state === 'failed' && card.gateway) return '网关问题，检查过程和已执行操作后决定续跑';
  if (card.state === 'crashed') return '进程没起来或中途消失，先检查过程和已执行操作';
  return '';
}

// Preserve the server's upstream classification beside its process summary.
// A gateway failure says nothing about quota; keep the original error in detail.
export function failureSummary(card) {
  const text = card?.errorSummary || card?.error || '';
  return card?.state === 'failed' && card.gateway && text ? `上游/网关错误：${text}` : text;
}
export function failureDetail(card) {
  const summary = redactText(failureSummary(card));
  const detail = redactText(card?.error || '');
  const first = detail.trim().split(/[\r\n；]/, 1)[0].trim();
  const characters = Array.from(first);
  const excerpt = characters.slice(0, 180).join('') + (characters.length > 180 ? '…' : '');
  const showExcerpt = card?.errorSummary && !card.protocolError && ['task_exit', 'task_failed'].includes(card.errorCode)
    && first && !/^exit status \d+$/.test(first) && !summary.includes(first);
  return { message: showExcerpt ? `${summary}：${excerpt}` : summary, detail };
}
// This offers an editable send request, not a prediction of session/profile
// availability. The server checks those and successor races on explicit submit.
export const canResumeAfterFailure = (c) => stateEnded(c?.state)
  && (['failed', 'crashed', 'cancelled'].includes(c.state) || ['protocol_error', 'unreported'].includes(c.outcome))
  && c.latest === c.id && !c.question && !c.autoPending && !c.autoNext && !c.next?.length && !c.retries?.length;

// Bulk recovery is intentionally narrower than the existing single-item offer.
// These are recorded facts, never an inference from an HTTP/quota error label.
export function bulkResumeReason(c) {
  if (!c || !['failed', 'crashed'].includes(c.state)) return '只支持失败或崩溃的原执行';
  if (!c.latest || c.latest !== c.id) return '不是可确认的最新执行';
  if (c.question || taskAsk(c)) return '等待主会话处理';
  if (!canResumeAfterFailure(c)) return '已有或正在等待后继执行';
  if (c.check?.state === 'checking' || c.mutation?.state === 'running') return '复核或变异验证仍在运行';
  if (c.race) return '竞速成员不参与批量续跑';
  if (!c.sessionID || !c.profile || !c.cli || !c.autonomy || !c.workdir) return '原会话、profile或执行身份记录不完整';
  if (!['claude', 'codex'].includes(c.engine)) return '原引擎不支持会话续跑';
  return '';
}

// A normal follow-up is an explicit message to this exact completed round.
// Recovery and failed-check repair keep their existing actions.
export function followupItem(c) {
  if (c?.state !== 'done' || c.outcome !== 'reported_done') return null;
  let off = '';
  if (!c.latest) off = '无法确认最新轮次';
  else if (c.latest !== c.id) off = '这是历史轮次，请查看最新执行';
  else if (c.question || taskAsk(c)) off = '等待主会话处理';
  else if (c.autoPending || c.autoNext || c.next?.length || c.retries?.length) off = '任务已有或正在等待后继执行';
  else if (c.check && !['none', 'passed'].includes(c.check.state)) off = ['checking', 'unconfirmed'].includes(c.check.state) ? '复核尚未结束' : '请先处理复核结果';
  return { label: '继续这项任务…', disabled: !!off, sub: off, title: off || '补充要求，在这个任务的原会话继续' };
}

// Provenance is the raw execution named by parentId, never its family's latest
// round, a display-tree substitute, a retry link or a guessed Lead.
export function taskParent(members, record) {
  const parentId = record?.parentId;
  if (parentId === null || parentId === undefined || String(parentId) === '' || String(parentId) === String(record.id)) return null;
  return (Array.isArray(members) ? members : []).find((member) => String(member.id) === String(parentId)) || null;
}

// chain links of a card: [{rel, id, text}]
export function chainLinks(card) {
  if (!card) return [];
  const out = [];
  if (card.prev) out.push({ rel: 'prev', id: card.prev, text: `返修自 ${card.prev}` });
  if (card.again) out.push({ rel: 'again', id: card.again, text: `重派自 ${card.again}` });
  for (const id of card.next || []) out.push({ rel: 'next', id, text: `→ 返修 ${id}` });
  for (const id of card.retries || []) out.push({ rel: 'retry', id, text: `→ 重派 ${id}` });
  return out;
}

// ---- task families (UT-03) ----
// A family is a start and every send/answer/--again round after it; the
// server marks each card with round, rounds and latest. The team shows one
// line per family: its latest round, at the place of its first round so a new
// round never moves the line. An expanded family lists its older rounds,
// newest first, right below it (marked history, one level deeper).
export const familyOf = (record) => record?.task ? (record.task.taskID || record.task.id) : null;
export const familyKey = (run, record) => `${run}:${familyOf(record)}`;

export function groupFamilies(records, run, expanded) {
  const rounds = new Map();
  records.forEach((r, i) => {
    const fam = i > 0 ? familyOf(r) : null;
    if (fam) {
      const list = rounds.get(fam);
      if (list) list.push(r);
      else rounds.set(fam, [r]);
    }
  });
  const out = [];
  const placed = new Set();
  records.forEach((r, i) => {
    const fam = i > 0 ? familyOf(r) : null;
    if (!fam) { out.push(r); return; }
    if (placed.has(fam)) return;
    placed.add(fam);
    const list = rounds.get(fam);
    const latest = list.find((x) => x.task.id === x.task.latest) || list[list.length - 1];
    // The family id is the first execution id; a visible subset may start at any round.
    const first = list.find((x) => x.task.id === familyOf(x));
    const familyName = first?.name || '';
    out.push({ ...latest, familyName });
    if (!expanded?.has(familyKey(run, latest))) return;
    const older = list.filter((x) => x !== latest).sort((a, b) => (b.task.round || 0) - (a.task.round || 0));
    for (const old of older) {
      const history = { ...old, familyName, history: true, historyOf: latest.id };
      if (Number.isFinite(old.depth)) history.depth = old.depth + 1;
      out.push(history);
    }
  });
  return out;
}

// The task workspace reads member summaries. parentId is
// the native parent (the Lead's id for a direct child); display depth follows
// the visible parent chain. A legacy record without a resolvable parent is
// kept visible directly under the Lead and explicitly marked unrecorded; its
// prompt or name is never used to invent a parent.
export const teamRootKey = (run) => `${run}:lead`;
export const teamNodeKey = (run, id) => `${run}:member:${String(id)}`;

// Recorded hierarchy badge (reads ONLY verified depth/level, never display treeDepth).
export function levelBadge(record) {
  const raw = record?.depth ?? record?.level ?? record?.task?.level;
  if (!Number.isInteger(raw) || raw < 1 || raw > 3) return null;
  return { level: raw, text: `L${raw}`, title: `记录层级 L${raw}` };
}

function classifyRollupMember(m, out) {
  out.total++;
  const life = memberLifecycle(m);
  if (life === 'running') { out.running++; out.active++; return; }
  if (life === 'starting') { out.starting++; out.active++; return; }
  if (life === 'queued') { out.queued++; out.active++; return; }
  if (life === 'waiting') {
    out.waiting++;
    out.active++;
    if (!out.primaryBlockedId) out.primaryBlockedId = m.id;
    return;
  }
  const st = m?.task?.state || m?.status || '';
  if (st === 'failed' || st === 'crashed' || st === 'error' || m?.task?.outcome === 'failed' || m?.task?.outcome === 'protocol_error') {
    out.failed++;
    return;
  }
  if (st === 'cancelled') { out.cancelled++; return; }
  out.done++;
}

function addRollupCounts(dst, src) {
  dst.total += src.total;
  dst.active += src.active;
  dst.running += src.running;
  dst.starting += src.starting;
  dst.queued += src.queued;
  dst.waiting += src.waiting;
  dst.done += src.done;
  dst.failed += src.failed;
  dst.cancelled += src.cancelled;
  if (!dst.primaryBlockedId && src.primaryBlockedId) dst.primaryBlockedId = src.primaryBlockedId;
}

function emptyRollup() {
  return { total: 0, active: 0, running: 0, starting: 0, queued: 0, waiting: 0, done: 0, failed: 0, cancelled: 0, primaryBlockedId: null };
}

function formatRollupCost(usage) {
  if (!usage?.costKnown || typeof usage.cost !== 'number' || !Number.isFinite(usage.cost)) return '';
  const sym = (!usage.currency || usage.currency === 'USD') ? '$' : `${usage.currency} `;
  return usage.cost >= 1 ? `${sym}${usage.cost.toFixed(2)}` : `${sym}${usage.cost.toFixed(3).replace(/0$/, '')}`;
}

export function subtreeRollupBadge(rollup, subtreeUsage = null) {
  if (!rollup || rollup.total <= 0) return null;
  const parts = [];
  if (rollup.waiting > 0) parts.push(`${rollup.waiting} 待处理`);
  if (rollup.running + rollup.starting > 0) parts.push(`${rollup.running + rollup.starting} 运行`);
  if (rollup.queued > 0) parts.push(`${rollup.queued} 排队`);
  if (rollup.failed > 0) parts.push(`${rollup.failed} 失败`);
  if (!parts.length && rollup.done > 0) parts.push(`${rollup.done} 完成`);
  if (!parts.length && rollup.cancelled > 0) parts.push(`${rollup.cancelled} 取消`);
  const costText = formatRollupCost(subtreeUsage);
  const text = `子树 ${rollup.total}${parts.length ? ' · ' + parts.slice(0, 2).join(' · ') : ''}${costText ? ' · ' + costText : ''}`;
  let tone = 'idle';
  if (rollup.waiting > 0) tone = 'warn';
  else if (rollup.failed > 0) tone = 'bad';
  else if (rollup.active > 0) tone = 'active';
  else if (rollup.done > 0) tone = 'ok';
  const details = [
    `下级共 ${rollup.total} 项`,
    rollup.running ? `运行中 ${rollup.running}` : '',
    rollup.starting ? `启动中 ${rollup.starting}` : '',
    rollup.queued ? `排队中 ${rollup.queued}` : '',
    rollup.waiting ? `待答复/受阻 ${rollup.waiting}` : '',
    rollup.done ? `已完成 ${rollup.done}` : '',
    rollup.failed ? `失败 ${rollup.failed}` : '',
    rollup.cancelled ? `已取消 ${rollup.cancelled}` : '',
    subtreeUsage?.tokensKnown ? `子树累计 ${(subtreeUsage.tokensTotal || 0).toLocaleString()} tokens` : '',
    costText ? `子树开销 ${costText}` : '',
  ].filter(Boolean);
  return { text, tone, title: details.join(' · ') };
}

export function subtreeRollup(members, parentId, { leadId = null } = {}) {
  const rows = teamTreeRows(members, '_rollup', { leadId });
  const target = String(parentId ?? '');
  let start = -1, baseDepth = 0;
  for (let i = 0; i < rows.length; i++) {
    if (String(rows[i].id) === target) {
      start = i;
      baseDepth = rows[i].treeDepth;
      break;
    }
  }
  const out = emptyRollup();
  if (start < 0) return out;
  for (let i = start + 1; i < rows.length; i++) {
    const r = rows[i];
    if (r.treeDepth <= baseDepth) break;
    if (!r.history) classifyRollupMember(r, out);
  }
  return out;
}

export function memberBreadcrumb(members, targetId, { leadId = null, leadName = '主 Agent' } = {}) {
  const list = Array.isArray(members) ? members : [];
  if (targetId === null || targetId === undefined || String(targetId) === '') return [];
  const byId = new Map(list.map((m) => [String(m.id), m]));
  const byTask = new Map(list.filter((m) => m?.task).map((m) => [String(m.task.id), m]));
  const findMember = (id) => {
    const key = String(id);
    if (byId.has(key)) return byId.get(key);
    const raw = key.startsWith('task:') ? key.slice(5) : key;
    if (byTask.has(raw)) return byTask.get(raw);
    return byId.get('task:' + raw) || null;
  };
  const target = findMember(targetId);
  if (!target) return [];
  if (target.lead === true || target.depth === 0 || (leadId !== null && leadId !== undefined && String(target.id) === String(leadId))) {
    return [];
  }
  const chain = [];
  const seen = new Set();
  let cur = target;
  let reachedLead = false;
  let unrecordedGap = false;
  let omittedAncestors = false;
  while (cur && !seen.has(String(cur.id))) {
    seen.add(String(cur.id));
    const badge = levelBadge(cur);
    chain.push({
      id: cur.id,
      name: cur.name || String(cur.id),
      level: badge?.level ?? null,
      levelText: badge?.text || '',
      isLead: false,
      isCurrent: cur === target,
      unknown: false,
    });
    const pid = cur.parentId;
    if (pid === null || pid === undefined || String(pid) === '') {
      unrecordedGap = true;
      break;
    }
    if (leadId !== null && leadId !== undefined && String(pid) === String(leadId)) {
      reachedLead = true;
      break;
    }
    const next = findMember(pid);
    if (!next || next === cur) {
      if (cur.depth === 1) {
        reachedLead = true;
      } else if (next !== cur) {
        const parentIdStr = String(pid).startsWith('task:') || !String(cur.id).startsWith('task:') ? String(pid) : 'task:' + String(pid);
        const parentLvl = Number.isInteger(cur.depth) && cur.depth > 1 ? cur.depth - 1 : null;
        chain.push({
          id: parentIdStr,
          name: String(pid).replace(/^task:/, ''),
          level: parentLvl,
          levelText: parentLvl ? `L${parentLvl}` : '',
          isLead: false,
          isCurrent: false,
          unknown: false,
        });
        if (parentLvl === 1) reachedLead = true;
        else omittedAncestors = true;
      } else {
        unrecordedGap = true;
      }
      break;
    }
    cur = next;
  }
  chain.reverse();
  const crumbs = [{
    id: leadId,
    name: leadName || '主 Agent',
    level: 0,
    levelText: 'L0',
    isLead: true,
    isCurrent: false,
    unknown: false,
  }];
  if (unrecordedGap && !reachedLead) {
    crumbs.push({ id: null, name: '上级未记录', level: null, levelText: '', isLead: false, isCurrent: false, unknown: true });
  } else if (omittedAncestors && !reachedLead) {
    crumbs.push({ id: null, name: '…', level: null, levelText: '', isLead: false, isCurrent: false, unknown: true });
  }
  crumbs.push(...chain);
  return crumbs;
}

export function cascadeStopTargets(members, rootId) {
  const list = Array.isArray(members) ? members : [];
  const byId = new Map(list.map((m) => [String(m.id), m]));
  const normalize = (id) => {
    const s = String(id ?? '');
    if (byId.has(s)) return s;
    if (byId.has('task:' + s)) return 'task:' + s;
    return s;
  };
  const rootKey = normalize(rootId);
  const root = byId.get(rootKey) || null;
  if (!root) return { root: null, descendants: [], all: [], activeCount: 0, totalDescendants: 0, hasActiveDescendants: false };
  const rootFam = familyOf(root);
  const familyIds = new Set([String(root.id)]);
  if (rootFam) {
    for (const m of list) {
      if (familyOf(m) === rootFam) familyIds.add(String(m.id));
    }
  }
  const visited = new Set(familyIds);
  const queue = [...familyIds];
  const descendants = [];
  while (queue.length) {
    const pid = queue.shift();
    for (const m of list) {
      const mid = String(m.id);
      if (visited.has(mid)) continue;
      const mp = m.parentId != null ? normalize(m.parentId) : '';
      if (mp === pid) {
        visited.add(mid);
        queue.push(mid);
        descendants.push(m);
      }
    }
  }
  const isStoppable = (m) => {
    const c = m?.task;
    if (!c) return memberLifecycle(m) !== null;
    return !stateEnded(c.state) || !!c.autoPending || c.check?.state === 'checking';
  };
  const activeDesc = descendants.filter(isStoppable);
  return {
    root,
    descendants: activeDesc,
    all: [root, ...activeDesc],
    activeCount: activeDesc.length,
    totalDescendants: descendants.length,
    hasActiveDescendants: activeDesc.length > 0,
  };
}

// Input is already latest-only and filtered. A recorded model crosses CLI
// boundaries; without one, show the recorded profile/CLI without guessing its
// actual model. Engine alone cannot identify a custom profile.
export function teamModelGroups(rows, modelOf) {
  const groups = new Map();
  for (const row of rows) {
    const model = modelOf(row), unknown = model === '模型未知';
    // A background task's top-level cli is a kind label, and "task" can mean
    // its real CLI was unrecorded. Only non-task members use that fallback.
    const cli = row.task ? row.task.cli : row.cli;
    const profile = unknown ? [row.task?.profile, row.profile, cli]
      .find(value => typeof value === 'string' && value.trim())?.trim() : '';
    const key = !unknown ? 'model:' + model : profile ? 'profile:' + profile : 'model:unknown';
    const label = !unknown ? model.replace(/^gpt-/i, '') : profile ? `${profile}（默认模型）` : '未知模型';
    const title = !unknown ? '模型：' + model : profile ? `CLI/profile：${profile}；具体型号未提供` : '未知模型：未提供模型或CLI/profile';
    if (!groups.has(key)) groups.set(key, { key, model, label, title, members: [] });
    groups.get(key).members.push(row);
  }
  return [...groups.values()];
}

export function orderTeamRecords(records, run, { collapsed, expandedFamilies } = {}) {
  if (!records?.length) return records;
  return [records[0], ...teamTreeRows(records.slice(1), run, {
    leadId: records[0]?.id ?? null,
    collapsed: collapsed || new Set(),
    expandedFamilies: expandedFamilies || new Set(),
  })];
}

export function teamTreeRows(members, run, { leadId = null, collapsed = new Set(), expandedFamilies = new Set() } = {}) {
  if (collapsed.has(teamRootKey(run))) return [];
  const source = members || [];
  const grouped = groupFamilies([{ id: leadId ?? '' }, ...source], run, expandedFamilies).slice(1);
  const nodes = grouped.map((record) => ({ record, parent: null, children: [], known: false }));
  const repVisible = new Map(nodes.filter((n) => !n.record.history).map((n) => [String(n.record.id), n]));
  const byTask = new Map(source.filter((m) => m.task).map((m) => [String(m.task.id), m]));
  const canonical = new Map(source.map((m) => {
    const latest = m.task?.latest && byTask.get(String(m.task.latest));
    return [String(m.id), String(latest?.id ?? m.id)];
  }));
  const resolve = (id) => repVisible.get(canonical.get(String(id))) || repVisible.get(String(id));
  for (const node of nodes) {
    const m = node.record;
    if (m.historyOf !== undefined) {
      node.parent = repVisible.get(String(m.historyOf)) || null;
      node.known = !!node.parent;
      continue;
    }
    const hasParent = m.parentId !== undefined && m.parentId !== null && String(m.parentId) !== '';
    if (!hasParent) continue;
    if (leadId !== null && leadId !== undefined && String(m.parentId) === String(leadId)) {
      node.known = true; // a direct child of the Lead (the root is not a member row)
      continue;
    }
    const parent = resolve(m.parentId);
    if (parent && parent !== node) {
      node.parent = parent;
      node.known = true;
    } else if ((leadId === null || leadId === undefined) && m.depth === 1) {
      // Summary cards do not carry the Lead's own id. The server-derived depth
      // still proves that an explicit parentId names that Lead, not a prompt.
      node.known = true;
    }
  }
  const roots = [];
  for (const node of nodes) (node.known && node.parent ? node.parent.children : roots).push(node);
  const rollups = new Map();
  const computeRollup = (node, stack = new Set()) => {
    if (rollups.has(node)) return rollups.get(node);
    if (stack.has(node)) return emptyRollup();
    stack.add(node);
    const sub = emptyRollup();
    for (const child of node.children) {
      if (stack.has(child)) continue;
      if (!child.record.history) classifyRollupMember(child.record, sub);
      addRollupCounts(sub, computeRollup(child, stack));
    }
    stack.delete(node);
    rollups.set(node, sub);
    return sub;
  };
  for (const node of nodes) computeRollup(node);
  const out = [];
  const visited = new Set();
  const visit = (node, depth, shown = true, isLast = true, ancestorLast = []) => {
    if (visited.has(node)) return;
    visited.add(node);
    const m = node.record;
    const children = node.children.filter((child) => !visited.has(child));
    const delegatedChildren = children.filter((child) => !child.record.history);
    const key = teamNodeKey(run, m.id);
    const isCollapsed = collapsed.has(key);
    const rollup = !m.history ? rollups.get(node) : null;
    const badge = rollup && rollup.total > 0 ? subtreeRollupBadge(rollup, m.subtreeUsage) : null;
    if (shown) out.push({ ...m,
      key, treeDepth: depth,
      hasChildren: delegatedChildren.length > 0,
      collapsed: isCollapsed,
      isLastChild: isLast,
      ancestorLast,
      parentUnrecorded: !node.known,
      historyOpen: !m.history && m.task?.rounds > 1 && expandedFamilies.has(familyKey(run, m)),
      subtree: badge ? { ...rollup, ...badge } : null,
    });
    // Claim hidden descendants too, so the fallback cannot reopen a folded node.
    const visibleChildren = children.filter((child) => child.record.history || !isCollapsed);
    const lastVisibleChild = visibleChildren.length ? visibleChildren[visibleChildren.length - 1] : null;
    for (let i = 0; i < children.length; i++) {
      const child = children[i];
      const childShown = shown && (child.record.history || !isCollapsed);
      const childIsLast = childShown ? child === lastVisibleChild : i === children.length - 1;
      visit(child, depth + 1, childShown, childIsLast, [...ancestorLast, isLast]);
    }
  };
  for (let i = 0; i < roots.length; i++) visit(roots[i], 1, true, i === roots.length - 1, []);
  for (let node of nodes) {
    if (visited.has(node)) continue;
    // A rootless component has a parent cycle. Start inside that cycle even
    // when a descendant came first, keeping its confirmed parent relationship.
    const ancestors = new Set();
    while (node.parent && !ancestors.has(node)) { ancestors.add(node); node = node.parent; }
    node.known = false;
    visit(node, 1, true, true, []);
  }
  return out;
}

const SUMMARY_CODE_POINTS = 240;
// Bound compact text without expanding the whole summary or splitting a surrogate pair.
function clipSummary(text) {
  let out = '', count = 0;
  for (const ch of text) {
    if (count === SUMMARY_CODE_POINTS) return out + '…';
    out += ch; count++;
  }
  return out;
}

// UT-13: the one line a team member shows in the list, the most urgent
// thing first; the full card opens on click. preflight is the member's
// merge-preflight lines (board-model preflightLines). {text, tone}.
export function compactLine(c, preflight = []) {
  if (!c) return { text: '', tone: '' };
  if (c.question) return { text: '等待主会话处理', tone: '' };
  if (c.blockers?.length) return { text: '阻塞：' + c.blockers.join('；'), tone: 'warn' };
  if (c.blockedReason) return { text: '依赖阻塞：' + c.blockedReason, tone: 'warn' };
  // The summary for people when loomd has one; the raw text is in the detail.
  if (c.error && (c.state === 'failed' || c.state === 'crashed')) return { text: failureSummary(c), tone: 'bad' };
  if (c.protocolError) return { text: c.protocolError, tone: 'bad' };
  if (c.queueMessage && c.state === 'queued') return { text: '排队：' + c.queueMessage, tone: '' };
  const auto = autoLine(c);
  if (auto) return { text: auto, tone: '' };
  const bad = preflight.find((l) => l.tone !== 'ok');
  if (bad) return { text: bad.text, tone: bad.tone };
  if (c.progress && !stateEnded(c.state)) return { text: '进展：' + c.progress, tone: '' };
  if (c.report?.summary) return { text: 'worker 汇报：' + clipSummary(c.report.summary), tone: '' };
  if (stateEnded(c.state) && c.state !== 'cancelled') return { text: failureHint(c) || c.reportError || '', tone: 'warn' };
  return { text: '', tone: '' };
}

// 「第 N 轮」 for a family with more than one round, else ''.
export const roundText = (c) => (c?.rounds > 1 ? `第 ${c.round} 轮` : '');

// a report's changed path, absolute against the task's directory
export function changedPath(path, workdir) {
  if (!path || path.startsWith('/') || !workdir) return path;
  const base = workdir.replace(/\/+$/, '');
  const parts = [];
  for (const seg of `${base}/${path}`.split('/')) {
    if (seg === '' || seg === '.') continue;
    if (seg === '..') parts.pop(); else parts.push(seg);
  }
  return '/' + parts.join('/');
}

// Role names: 1~32 characters, no spaces, quotes, slashes or $, not -x;
// unique ignoring case. Mirrors providers.ValidateRoles; returns the first
// problem as {index, field, message} or null.
const BAD_NAME = /[\s/\\"'`$]/;
export function roleProblem(roles, known = null) {
  const seen = new Set();
  for (let i = 0; i < roles.length; i++) {
    const r = roles[i];
    const name = (r.name || '').trim();
    if (!name || [...name].length > 32 || BAD_NAME.test(name) || name.startsWith('-')) return { index: i, field: 'name', message: `第 ${i + 1} 个角色名不合法（1~32 个字符，不含空格、引号、斜杠，不以 - 开头）` };
    const key = name.toLowerCase();
    if (seen.has(key)) return { index: i, field: 'name', message: `角色名 ${name} 重复` };
    seen.add(key);
    if (!r.cli) return { index: i, field: 'cli', message: `角色 ${name} 需要选一个 CLI` };
    if (known && !known.has(r.cli)) return { index: i, field: 'cli', message: `角色 ${name} 的 CLI ${r.cli} 不在 CLI 列表里` };
    if (/[\r\n]/.test(r.desc || '') || [...(r.desc || '')].length > 200) return { index: i, field: 'desc', message: `角色 ${name} 的描述需为一行、最多 200 字` };
    if (!validAutonomy(r.autonomy)) return { index: i, field: 'autonomy', message: `角色 ${name} 的权限级别不合法` };
    if (/[\r\n]/.test(r.check || '') || [...(r.check || '')].length > 500) return { index: i, field: 'check', message: `角色 ${name} 的复核命令需为一行、最多 500 字` };
  }
  return null;
}
// FT46-03: how long 「恢复默认」 can be undone; the page keeps the replaced
// table in memory only, so closing settings ends the window.
export const RESET_UNDO_MS = 15000;
// What 「撤销」 writes back after a reset: the custom table it replaced, or
// null when there was nothing custom to lose.
export const resetUndo = (roles, custom) => (custom && roles?.length ? cleanRoles(roles) : null);

// priority (FT109-01) is not edited here; it is kept so a save does not drop it.
export const cleanRoles = (roles) => roles.map((r) => ({ name: (r.name || '').trim(), cli: r.cli || '', desc: (r.desc || '').trim(), autonomy: r.autonomy || 'full', check: (r.check || '').trim(), ...(r.priority ? { priority: r.priority } : {}) }));

// Keep response metadata in the draft only. Reading never changes a role's
// configured CLI; cleanRoles strips metadata before an explicit save.
export function editRoles(roles) {
  return roles.map((r) => ({ ...cleanRoles([r])[0],
    profile: r.profile || '', available: r.available, suggest: r.suggest || [],
  }));
}

export function adoptRoleSuggestions(roles) {
  return roles.map((r) => {
    if (r.available !== false) return r;
    const suggestion = r.suggest?.find((s) => !s.problem);
    return suggestion ? { ...r, cli: suggestion.cli, profile: suggestion.cli, available: true } : r;
  });
}

// Writing and reviewing on the same CLI defeats cross-review: a warning,
// not an error.
export function sameCliWarning(roles) {
  const by = (n) => roles.find((r) => r.name === n);
  const coder = by('coder'), reviewer = by('reviewer');
  if (coder && reviewer && coder.cli && coder.cli === reviewer.cli) return `coder 和 reviewer 用的是同一个 CLI（${coder.cli}），写代码和审代码最好不是同一个模型`;
  return '';
}

// CLIs a role can use: Claude- and Codex-engine profiles, grouped.
export function roleClis(profiles) {
  const list = (profiles || []).filter((p) => !p.hidden && (p.engine === 'claude' || p.engine === 'codex'));
  return [
    { label: 'Claude 系', items: list.filter((p) => p.engine === 'claude') },
    { label: 'Codex 系', items: list.filter((p) => p.engine === 'codex') },
  ].filter((g) => g.items.length);
}

// transcript text → xterm (CRLF line ends)
export const termText = (text) => (text || '').replace(/\r?\n/g, '\r\n');

// One line for a CLI connectivity check (POST /api/agents/ping): whether the
// CLI itself did not start, the credentials were refused, the model service
// is down, or it answered; how long it took; and the CLI's own words.
const PING_KIND = {
  start: 'CLI 没有起来', auth: '鉴权失败', upstream: '上游不可用', timeout: '没有回复', failed: '模型服务拒绝了请求',
};
export function pingText(r) {
  if (!r) return '';
  const s = `${(r.ms / 1000).toFixed(1)} 秒`;
  if (r.ok) return `✓ ${s} → ${r.reply}`;
  return `✗ ${s} ${PING_KIND[r.kind] || '失败'}${r.status ? `（HTTP ${r.status}）` : ''}${r.error ? `：${r.error}` : ''}`;
}

// FT150-02: Leaders still running (an ended launch has its exit record).
export const liveLeaders = (agents) => [...(agents || [])].filter((a) => a?.leader && a.exitCode == null && !a.endReason);
export const rolesNotice = (n) => `${n} 个主 Agent 还在用旧的角色表`;
export const rolesMessage = (table) => '团队角色表已更新，以下面这份为准（之前的作废）：\n' + table;
export const leadPromptMessage = (text) => 'Argo 的主 Agent 提示词已更新（你这个会话启动时用的是旧版，续接不会换成新版）。以下面的新版为准：\n\n' + text;
// FT136-03: the 「复核」 cell of 任务进度 for one worktree, from the newest
// task run in it (GET /api/tasks lists newest first). Not passing, or not run
// for lack of permission, is still to do. null: no task ran here, or the
// newest one has no check.
const PROGRESS_CHECK = {
  passed: ['复核通过', 'ok', ''], failed: ['复核失败', 'bad', '复核'], timeout: ['复核超时', 'bad', '复核'], error: ['复核出错', 'bad', '复核'],
  unconfirmed: ['未复核（这一档不允许执行命令）', 'warn', '复核'], checking: ['复核中', 'warn', ''], waiting: ['待复核', 'none', ''], skipped: ['复核未跑', 'none', ''],
  cancelled: ['复核已取消', 'warn', '复核'], // BG192-01: not run, so not verified
};
export function progressCheckCell(tasks, root) {
  const t = (tasks || []).find((x) => x.workdir === root || x.workdir?.startsWith(root + '/'));
  const v = t?.check && PROGRESS_CHECK[t.check.state];
  if (!v) return null;
  const title = [`任务 ${t.id}${t.name ? `「${t.name}」` : ''}`, t.check.exitCode != null ? `退出码 ${t.check.exitCode}` : '', '点击查看过程'].filter(Boolean).join(' · ');
  return { key: 'check', text: v[0], tone: v[1], need: v[2], title, task: t.id };
}

// FT30-03: a worktree task's distance from its base's current local tip
// (`worktree.distance` of GET /api/tasks and the team card). '' when the task
// has none (it works on its base, or its worktree was removed).
export function baseLine(w, { compact = false } = {}) {
  const d = w?.distance;
  if (!d) return '';
  const pinned = (w.baseCommit && w.base === w.baseCommit) || /^(?:[a-f0-9]{40}|[a-f0-9]{64})$/i.test(w.base);
  const base = pinned ? `提交 ${w.base.slice(0, 8)}` : w.base;
  if (d.error) return compact ? '分支比较失败' : `无法与 ${base} 比较：${d.error}`;
  const parts = [];
  if (d.behind > 0) parts.push(`落后 ${pinned && compact ? '' : base + ' '}${d.behind}`);
  else if (!compact) parts.push(pinned ? `基于${base}` : `已包含 ${base} 最新`);
  if (d.ahead > 0) parts.push(`领先 ${d.ahead}`);
  return parts.join(' · ');
}

// What 「让 Lead 同步到最新 base」 queues for the task's Lead: the Lead
// continues the task with loomd task send; Argo never moves the branch.
export function syncText(c) {
  const w = c.worktree;
  return `后台任务 ${c.id} 的分支 ${w.branch} 落后 ${w.base} ${w.distance.behind} 个提交。请用 argo task send ${c.id} 让它把分支 rebase 到 ${w.base} 最新，解决冲突后重跑检查并汇报。`;
}

// FT150-01: the 备用模型 field as the user typed it, ASCII or full-width
// commas; the server checks each name.
export const fallbackList = (text) => (text || '').split(/[,，]/).map((s) => s.trim()).filter(Boolean);
