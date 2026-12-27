// 每日回顾 (docs/api.md v1.46): the command-palette overlay and the settings
// group under 通知外发. Read-only: the page renders GET /api/digest; it never
// derives states from prompts or outputs.
import { h, icon, bus, store, asset, ensureStylesheet } from './util.js';
import { whenText } from './time-text.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { storageSlot } from './host-storage.js';
import { hasCap, CAP } from './caps.js';
import { modal, toast, toastError, promptDialog } from './ui.js';
import { writeClipboard } from './clipboard.js';
import { register } from './commands.js';
import { formatTokens } from './usage.js';
import { statusText } from './status-words.js';
import { ledgerStatusLabel } from './ledger-model.js';
import { formatCost } from './usagestats-model.js';
import { showError } from './error-detail.js';
import { digestRange, pageZone, zoneList, dateIn } from './tz.js';
import { HINT_KEY, rowTarget, requirementTarget, markdownWithout, unfinishedCount, hintDue, markHint, lastHint, hintRange, recheckDue, rowName, notedRows, outgoing, effectCounts } from './digest-model.js';
import { NOTES_KEY, readNotes as readStored, noteList } from './self-notes-model.js';
import { answerable, openAnswer } from './agent-answer.js';
import { app } from './state.js';

const readNotes = (hostID = activeHostID()) => readStored(store, storageSlot(NOTES_KEY, hostID)); // FT44-04 notes (per-host user state)

const RANGES = [
  ['today', '今天'],
  ['yesterday', '昨天'],
  ['week', '最近 7 天'],
];

// loomd writes every instant in the user's zone, which setUserZone holds too.
const stamp = (iso) => whenText(iso) || '—';

function duration(sec) {
  if (!Number.isFinite(sec) || sec <= 0) return '不到 1 分钟';
  const min = Math.floor(sec / 60);
  if (min < 1) return '不到 1 分钟';
  if (min < 60) return `${min} 分钟`;
  const hr = Math.floor(min / 60), rest = min % 60;
  return rest ? `${hr} 小时 ${rest} 分钟` : `${hr} 小时`;
}

function count(n) { return Number.isFinite(n) ? String(n) : '—'; }

function stateTag(state) {
  // State words come from the shared table (FT112-01); 「看结果」「卡住」 are
  // the digest's own categories.
  if (state === 'waiting') return h('span.dg-tag.wait', statusText('waiting'));
  if (state === 'idle') return h('span.dg-tag.wait', '看结果');
  if (state === 'error') return h('span.dg-tag.bad', statusText('error'));
  if (state === 'stuck') return h('span.dg-tag.warn', '卡住');
  if (state === 'running') return h('span.dg-tag.run', statusText('running'));
  if (state === 'open') return h('span.dg-tag', statusText('idle'));
  return h('span.dg-tag.done', statusText('done'));
}

// WF-19: an Agent/task row opens what it describes; main.js owns the jump
// (digest-open). The dialog closes first so the target is visible.
let closeDialog = () => {};
let dialogHostID = '';
function linkRow(row, target, label, ...children) {
  if (!target) return h('li.dg-row', ...children);
  const hostID = dialogHostID || activeHostID();
  const open = () => { closeDialog(); bus.emit('digest-open', { ...target, hostID }); };
  return h('li.dg-row.dg-link', {
    role: 'button', tabindex: '0', title: target.kind === 'task' ? '打开这个任务的过程' : '打开这个 Agent 的终端或会话',
    'aria-label': label, onclick: open,
    onkeydown: (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); open(); } },
  }, ...children);
}

// FT142-03: 「看回答」 opens the run's 本轮回答 above the review; Esc goes
// back to the review for the next row. The row itself still jumps.
function answerButton(a) {
  if (a.kind !== 'agent' || !answerable({ run: a.id, engine: a.engine })) return null;
  const hostID = dialogHostID || activeHostID();
  const open = (e) => {
    e.stopPropagation();
    const agents = typeof app.agents?.bound === 'function' ? app.agents.bound(hostID) : app.agents;
    const terms = typeof app.terms?.bound === 'function' ? app.terms.bound(hostID) : app.terms;
    const card = agents?.get?.(a.id);
    const info = card?.terminal ? terms?.get?.(card.terminal) : null;
    void openAnswer({ hostID, crossWorkspace: true, run: a.id, ws: a.workspaceId || '', terminal: card?.terminal || '', ctx: info?.context || '' });
  };
  return h('button.btn.sm.dg-answer', { type: 'button', title: '查看本轮回答（回顾不关闭，Esc 回到回顾）', 'aria-label': `看「${rowName(a)}」的本轮回答`,
    onclick: open, onkeydown: (e) => e.stopPropagation() }, '看回答');
}

// The review's currency (usage.currency), for the per-row amounts.
let currency = 'USD';
// FT44-04: the user's own line, shown in full.
const noteEl = (text) => h('span.dg-note', { title: text }, icon('edit'), text);

function agentRow(a, { answer = false, note = '' } = {}) {
  const bits = [];
  if (a.cli) bits.push(a.cli);
  if (a.kind === 'task') bits.push('外派');
  if (a.leader) bits.push('Lead');
  if (a.started) bits.push('用时 ' + duration(a.durationSec));
  if (a.hasPlan) bits.push(`计划 ${a.planDone}/${a.planTotal}`);
  bits.push(`改动 ${count(a.files)} 文件 / ${count(a.commits)} 提交`);
  // FT24-03: the run's own usage in the window.
  if (Number.isFinite(a.outputTokens)) bits.push(`输出 ${formatTokens(a.outputTokens) || '0'} token${Number.isFinite(a.cost) ? ' · 成本 ' + formatCost(a.cost, currency) : ''}`);
  if (a.reason) bits.push(a.reason);
  const name = rowName(a);
  return linkRow(a, rowTarget(a), `${name}：${a.statusText || ''}${note ? '，留言：' + note : ''} 打开`,
    stateTag(a.state),
    h('span.dg-title', { title: name }, name),
    h('span.dg-meta', bits.join(' · ')),
    note ? noteEl(note) : null,
    answer ? answerButton(a) : null);
}

// FT44-04 「留给自己的话」: every note, newest first, above the workspaces.
// An Agent row of the window shows here (with its note) instead of in its
// section; a task note names its workspace.
function notesSection(list, wsName) {
  if (!list.length) return null;
  const item = (n) => {
    if (n.kind === 'agent' && n.row) return agentRow(n.row, { note: n.text });
    if (n.kind === 'agent') {
      const name = n.title || 'Agent';
      return linkRow(n, rowTarget({ kind: 'agent', id: n.run }), `${name}，留言：${n.text} 打开`,
        h('span.dg-tag', 'Agent'), h('span.dg-title', { title: name }, name), h('span.dg-meta', '这段时间没有动静'), noteEl(n.text));
    }
    return h('li.dg-row', h('span.dg-tag', '任务'), h('span.dg-title', { title: n.name }, n.name), h('span.dg-meta', wsName(n.ws)), noteEl(n.text));
  };
  return h('section.dg-self-notes', h('h3', `留给自己的话（${list.length}）`), h('ul.dg-list', list.map(item)));
}

function section(title, list, opts) {
  if (!list.length) return null;
  return h('section.dg-section', h('h4', `${title}（${list.length}）`), h('ul.dg-list', list.map((a) => agentRow(a, opts))));
}

// FT148-01: read results of CLIs still open fold into one line.
function openFold(list) {
  if (!list.length) return null;
  return h('details.dg-open', h('summary', `另有 ${list.length} 个空闲 Agent`), h('ul.dg-list', list.map((a) => agentRow(a))));
}

// FT148-03: 「本地还有」 under the workspace heading.
function localLine(list) {
  const num = (n) => (Number.isFinite(n) ? String(n) : '—');
  const parts = (list || []).map((l) => {
    const bits = [];
    if (!Number.isFinite(l.uncommitted) || l.uncommitted > 0) bits.push(`${num(l.uncommitted)} 个未提交文件`);
    if (l.unpushed > 0) bits.push(`${l.unpushed} 个未推送提交`);
    return `${l.name} 仓库 ${bits.join('、')}`;
  });
  return parts.length ? h('p.dg-local', { title: (list || []).map((l) => l.path).join('\n') }, '本地还有：' + parts.join('；')) : null;
}

function raceRow(r) {
  const members = (r.members || []).map((m) => {
    const bits = [m.cli || '', m.state === 'done' ? statusText('done') : m.state === 'failed' ? statusText('error') : m.state];
    if (m.check && m.check !== 'none') bits.push(checkText(m.check));
    bits.push(`${count(m.files)} 文件/${count(m.commits)} 提交`);
    return `${m.winner ? '胜者 ' : ''}${m.name}（${bits.filter(Boolean).join('，')}）`;
  });
  return h('li.dg-row.dg-wide',
    h('span.dg-tag.race', '对比'),
    h('span.dg-title', { title: r.id }, r.id),
    h('span.dg-meta', (r.reason ? r.reason + (members.length ? '：' : '') : '') + members.join('；')));
}

function checkText(check) {
  return ({ passed: '检查通过', failed: '检查失败', timeout: '检查超时', error: '检查出错', skipped: '检查未运行', cancelled: '检查已取消', partial: '部分未运行', checking: '检查中', running: '检查中', waiting: '检查中' })[check] || check;
}

function scheduleRow(r) {
  const status = ({ done: '成功', failed: '失败', running: '进行中', skipped: '已跳过', missed: '已错过' })[r.status] || r.status;
  return h('li.dg-row',
    h('span.dg-tag' + (r.status === 'failed' || r.status === 'missed' ? '.bad' : ''), status),
    h('span.dg-title', { title: r.name }, r.name),
    h('span.dg-meta', [whenText(r.plan), r.reason || ''].filter(Boolean).join(' · ')));
}

// FT24-01 需求: ledger items created or changed in the window, in the
// server's order (done, doing, open, declined, superseded). A requirement's
// status is the ledger's own word (ledger-model.js, shared with the team
// card), not an Agent state.
const REQ_TONE = { done: '.done', doing: '.run', open: '.warn' };
function requirementRow(q, multiRun) {
  const label = ledgerStatusLabel(q.status), tone = REQ_TONE[q.status] || '';
  const bits = [];
  if (multiRun) bits.push(q.lead || q.run);
  if (q.status === 'superseded' && q.supersededBy) bits.push(`由 #${q.supersededBy} 取代${q.reason ? '：' + q.reason : ''}`);
  else if (q.reason) bits.push('原因：' + q.reason);
  if (q.evidence) bits.push('证据：' + q.evidence);
  if (q.task) bits.push('任务 ' + q.task);
  return linkRow(q, requirementTarget(q), `需求 #${q.id}：${label}，打开完成它的任务`,
    h('span.dg-tag' + tone, label),
    h('span.dg-title', { title: q.summary }, `#${q.id} ${q.summary}`),
    h('span.dg-meta', bits.join(' · ')));
}
function requirementSection(list) {
  if (!list.length) return null;
  const multiRun = new Set(list.map((q) => q.run)).size > 1;
  return h('section.dg-section.dg-req', h('h4', `需求（${list.length}）`), h('ul.dg-list', list.map((q) => requirementRow(q, multiRun))));
}

// FT4-05 with WF-22 「提交与对外操作」: per Agent its commits and the
// commands that left the machine or cannot be undone, each opening the
// Agent. days: the window is longer than a day, so commands carry a date.
function outgoingSection(list, days) {
  if (!list.length) return null;
  const rows = [];
  for (const a of list) {
    const name = rowName(a), target = rowTarget(a);
    const bits = [];
    if (a.commits > 0) bits.push(`${a.commits} 个提交`);
    if ((a.effects || []).length) bits.push(effectCounts(a.effects));
    if (a.effectsCapped) bits.push('只记了最近 50 条');
    rows.push(linkRow(a, target, `${name}：${bits.join('，')}，打开`,
      h('span.dg-tag', a.kind === 'task' ? '外派' : 'Agent'),
      h('span.dg-title', { title: name }, name),
      h('span.dg-meta', bits.join(' · '))));
    for (const e of a.effects || []) {
      const when = whenText(e.at);
      const meta = [e.failed ? '失败' : '', e.member || '', e.command].filter(Boolean).join(' · ');
      rows.push(linkRow(e, target, `${name} ${when} ${e.what}${e.failed ? '（失败）' : ''}：${e.command}，打开这个 Agent`,
        h('span.dg-tag' + (e.kind === 'destructive' ? '.bad' : '.warn'), e.what),
        h('span.dg-title.dg-when', when),
        h('span.dg-meta', { title: e.command }, meta)));
      rows[rows.length - 1].classList.add('dg-effect');
    }
  }
  return h('section.dg-section.dg-outgoing', h('h4', `提交与对外操作（${list.length}）`), h('ul.dg-list', rows));
}

// noted: Agents listed under 「留给自己的话」 instead of their status group;
// their commands still show under 「提交与对外操作」.
function workspaceBlock(w, noted = new Set(), days = false) {
  const counts = [0, 0, 0, 0];
  for (const a of [...(w.agents || []), ...(w.tasks || [])]) {
    // The first count is answers and results alike, as the plain summary does.
    if (a.state === 'waiting' || a.state === 'idle') counts[0]++;
    else if (a.state === 'error' || a.state === 'stuck') counts[1]++;
    else if (a.state === 'running') counts[2]++;
    else if (a.state === 'done') counts[3]++;
  }
  const summaryBits = [];
  if (counts[0]) summaryBits.push(`等你处理 ${counts[0]}`);
  if (counts[1]) summaryBits.push(`出错/卡住 ${counts[1]}`);
  if (counts[2]) summaryBits.push(`${statusText('running')} ${counts[2]}`);
  if (counts[3]) summaryBits.push(`${statusText('done')} ${counts[3]}`);
  if ((w.requirements || []).length) summaryBits.push(`需求 ${w.requirements.length}`);
  const all = [...(w.agents || []).filter((a) => !noted.has(a.id)), ...(w.tasks || [])];
  const waiting = all.filter((a) => a.state === 'waiting');
  const idle = all.filter((a) => a.state === 'idle');
  const problems = all.filter((a) => a.state === 'error' || a.state === 'stuck');
  const running = all.filter((a) => a.state === 'running');
  const done = all.filter((a) => a.state === 'done');
  const open = all.filter((a) => a.state === 'open');
  const body = h('div.dg-ws-body',
    localLine(w.local),
    section('等你处理', waiting),
    section('等你看结果', idle, { answer: true }),
    section('出错/卡住', problems),
    section(statusText('running'), running),
    section(statusText('done'), done, { answer: true }),
    openFold(open),
    outgoingSection(outgoing(w), days),
    (w.races || []).length ? h('section.dg-section', h('h4', `同题比较（${w.races.length}）`), h('ul.dg-list', w.races.map(raceRow))) : null,
    (w.schedules || []).length ? h('section.dg-section', h('h4', `定时任务（${w.schedules.length}）`), h('ul.dg-list', w.schedules.map(scheduleRow))) : null,
    requirementSection(w.requirements || []),
  );
  const details = h('details.dg-ws', { open: '' },
    h('summary', h('span.dg-ws-name', w.name), h('span.dg-ws-counts', summaryBits.join(' · ') || '没有内容')),
    body);
  if (!waiting.length && !idle.length && !problems.length && !running.length && !done.length && !open.length && !(w.races || []).length && !(w.schedules || []).length && !(w.requirements || []).length && !(w.local || []).length) {
    body.append(h('p.dg-empty', (w.agents || []).some((a) => noted.has(a.id)) ? '这里的 Agent 列在上方「留给自己的话」。' : '这段时间没有内容。'));
  }
  return details;
}

// FT24-02 合入: per repository, what landed on its integration branch.
// Subjects start ticked; unticking one drops its line from the copy.
const MERGED_LABEL = (t) => t || '未分类';
function mergedBlock(list, unticked, reload, hostApi = apiFor(activeHostID())) {
  if (!list?.length) return null;
  const repoBlock = (m) => {
    const branchBtn = h('button.btn.sm.dg-branch', {
      type: 'button', title: '换成这个仓库的集成分支（例如 integrate/argo-next）；留空回到默认分支',
      onclick: async () => {
        const v = await promptDialog(`「${m.name}」的合入分支`, { value: m.custom ? m.branch : '', placeholder: m.branch || '默认分支', label: '分支（留空用默认分支）', code: true });
        if (v === null) return;
        try { await hostApi.setDigestBranch(m.repo, v.trim()); reload(); }
        catch (e) { toast('换分支失败：' + (e?.message || e), 'err'); }
      },
    }, m.branch ? `${m.branch}${m.custom ? '' : '（默认）'}` : '选择分支');
    const head = h('div.dg-merged-head', h('span.dg-ws-name', m.name), branchBtn,
      h('span.dg-ws-counts', m.error ? '' : (m.truncated ? `只取最近 ${m.total} 个提交` : `${m.total} 个提交`)));
    if (m.error) return h('section.dg-section', head, h('p.dg-empty.bad', '读取失败：' + m.error));
    if (!m.total) return h('section.dg-section', head, h('p.dg-empty', '这段时间没有合入。'));
    const counts = (m.groups || []).map((g) => `${MERGED_LABEL(g.type)} ${g.count}`).join(' · ');
    const groups = (m.groups || []).filter((g) => (g.items || []).length).map((g) => h('div.dg-merged-group',
      h('h4', g.items.length < g.count ? `${MERGED_LABEL(g.type)}（${g.count}，最近 ${g.items.length} 条）` : `${MERGED_LABEL(g.type)}（${g.count}）`),
      h('ul.dg-list', g.items.map((it) => {
        const cb = h('input', { type: 'checkbox', checked: unticked.has(it.line) ? undefined : 'checked',
          'aria-label': `复制时包含「${it.subject}」`,
          onchange: () => { if (cb.checked) unticked.delete(it.line); else unticked.add(it.line); } });
        return h('li.dg-row', h('label.dg-check', cb, it.scope ? h('span.dg-tag', it.scope) : null, h('span.dg-title', { title: it.subject }, it.subject)));
      }))));
    return h('section.dg-section', head, h('p.dg-meta', counts), ...groups);
  };
  return h('section.dg-merged', h('h3', '合入'), ...list.map(repoBlock));
}

function usageBlock(u) {
  if (!u) return null;
  // US-09: a review filtered to one workspace counts only its own usage.
  const title = u.scope === 'workspace' ? '用量（本工作区）' : '用量（整机）';
  if (!u.hasData) {
    return h('section.dg-usage', h('h3', title), h('p.dg-empty', 'Token — · 估算成本 — · 缓存命中率 —'));
  }
  const cost = Number.isFinite(u.cost) ? `${formatCost(u.cost, u.currency || 'USD')}${u.costPartial ? '（部分）' : ''}` : '—';
  const hit = Number.isFinite(u.cacheHitRatio) ? `${Math.round(u.cacheHitRatio * 100)}%` : '—';
  const rows = (list, title) => h('div.dg-usage-col', h('h4', title),
    (list || []).length
      ? h('ul.dg-list', list.slice(0, 5).map((r) => h('li.dg-row', h('span.dg-title', r.name),
        h('span.dg-meta', `Token ${formatTokens(r.total) || '0'}${Number.isFinite(r.cost) ? ' · ' + formatCost(r.cost, u.currency || 'USD') : ''}`))))
      : h('p.dg-empty', '—'));
  return h('section.dg-usage',
    h('h3', title),
    h('div.dg-metrics',
      h('span', `Token ${formatTokens(u.total) || '0'}`),
      h('span', `成本 ${cost}`),
      h('span', `缓存命中率 ${hit}`),
      h('span', `请求 ${u.requests || 0} 次`)),
    h('div.dg-usage-cols', rows(u.byCli, '按 CLI'), rows(u.byModel, '按模型')),
    topAgents(u));
}

// FT24-03 「最多的 5 个 Agent」: final state, duration, tokens and amount; a
// row opens the Agent's terminal or session. 「其他」 sums the sessions Argo
// did not start, their cwds on hover.
// OR-004: Agent states use the shared words; 「卡住」「看结果」 are the digest's own categories.
const FINAL = { done: [statusText('done'), '.done'], error: [statusText('error'), '.bad'], stuck: ['卡住', '.warn'], waiting: [statusText('waiting'), '.wait'], idle: ['看结果', '.wait'], open: [statusText('idle'), ''], running: [statusText('running'), '.run'] };
function topAgents(u) {
  const list = u.byAgent || [];
  if (!list.length && !u.other) return null;
  const money = (r) => (Number.isFinite(r.cost) ? ' · ' + formatCost(r.cost, u.currency || 'USD') + (r.costPartial ? '（部分）' : '') : '');
  const row = (a) => {
    const [word, tone] = a.state === 'done' && a.closed ? ['被关', ''] : FINAL[a.state] || ['', ''];
    const name = rowName({ title: a.name, nameTag: a.nameTag });
    const meta = [a.durationSec > 0 ? '用时 ' + duration(a.durationSec) : '', `Token ${formatTokens(a.total) || '0'}${money(a)}`].filter(Boolean).join(' · ');
    return linkRow(a, rowTarget({ kind: 'agent', id: a.id, workspaceId: a.workspaceId, engine: a.engine, session: a.session }), `${name}：${word || '状态未知'}，${meta} 打开`,
      word ? h('span.dg-tag' + tone, word) : h('span.dg-tag', '—'), h('span.dg-title', { title: name }, name), h('span.dg-meta', meta));
  };
  const o = u.other;
  const other = o ? h('li.dg-row', { title: (o.dirs || []).map((d) => `${d.name}  ${formatTokens(d.total) || '0'}`).join('\n') },
    h('span.dg-tag', '其他'), h('span.dg-title', '不是 Argo 启动的会话'), h('span.dg-meta', `Token ${formatTokens(o.total) || '0'}${money(o)} · 按目录 ${(o.dirs || []).map((d) => d.name).join('、')}`)) : null;
  return h('div.dg-usage-agents', h('h4', '最多的 5 个 Agent'), h('ul.dg-list', list.map(row), other));
}

function todoBlock(todos) {
  return h('section.dg-todos', h('h3', '明天待办'),
    (todos || []).length
      ? h('ul.dg-list', todos.map((t) => linkRow(t, rowTarget(t), `${rowName(t)}：计划 ${t.planDone}/${t.planTotal} 打开`,
        h('span.dg-tag.run', '计划'),
        h('span.dg-title', { title: rowName(t) }, rowName(t)),
        h('span.dg-meta', `${t.workspace} · ${t.cli || '未知 CLI'} · 计划 ${t.planDone}/${t.planTotal}${t.reason ? ' · ' + t.reason : ''}`))))
      : h('p.dg-empty', '没有未完成的计划项。'));
}

async function copyMarkdown(markdown) {
  try {
    await (typeof writeClipboard === 'function' ? writeClipboard(markdown) : navigator.clipboard.writeText(markdown));
    toast('已复制回顾 Markdown');
  } catch (e) {
    toastError('复制失败：', e);
  }
}

function downloadMarkdown(markdown, from) {
  // The window starts at midnight in the user's zone and loomd writes it in
  // that zone, so its date part names the day (toISOString would give the
  // UTC day, the previous one east of Greenwich).
  const name = `argo-digest-${(from || '').slice(0, 10) || new Date().toISOString().slice(0, 10)}.md`;
  const blob = new Blob([markdown], { type: 'text/markdown;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const a = h('a', { href: url, download: name });
  // native-overlay-exempt: empty download link, clicked and removed synchronously.
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
  toast('已下载 ' + name);
}

// openDigest is the command-palette entry 「每日回顾…」; the 「昨天没做完」
// hint opens it on 「昨天」.
// custom ({from, to, label}, FT148-02) is the hint's own window, shown as a
// fourth toolbar entry.
export function openDigest({ range = 'today', custom = null, hostID = activeHostID() } = {}) {
  ensureStylesheet('digest', asset('/css/digest.css'));
  const hostApi = apiFor(hostID);
  dialogHostID = hostID;
  let closed = false;
  let selected = range === 'custom' && custom ? 'custom' : RANGES.some(([id]) => id === range) ? range : 'today';
  let markdown = '';
  let report = null;
  // Unticked 合入 lines, per opened range; reloading the same range keeps them.
  let unticked = new Set();
  const copyText = () => markdownWithout(markdown, [...unticked]);
  let loadSeq = 0;
  let cachedZone = '';
  const body = h('div.dg-body');
  const status = h('div.dg-status', '正在读取…');
  const toolbar = h('div.dg-toolbar');
  for (const [id, label] of RANGES) {
    toolbar.append(h('button.dg-range' + (id === selected ? '.on' : ''), {
      type: 'button', 'data-range': id,
      onclick: () => pick(id),
    }, label));
  }
  if (custom) {
    const span = custom.from === custom.to ? custom.from.slice(5) : `${custom.from.slice(5)} – ${custom.to.slice(5)}`;
    toolbar.append(h('button.dg-range' + (selected === 'custom' ? '.on' : ''), { type: 'button', 'data-range': 'custom', onclick: () => pick('custom') }, `${custom.label} · ${span}`));
  }
  const copy = h('button.btn.sm', { type: 'button', disabled: true, onclick: () => markdown && copyMarkdown(copyText()) }, icon('copy'), '复制为 Markdown');
  const download = h('button.btn.sm', { type: 'button', disabled: true, onclick: () => markdown && downloadMarkdown(copyText(), report?.from) }, icon('files'), '下载 .md');
  const actions = h('div.dg-actions', copy, download);

  function pick(id) { selected = id; unticked = new Set(); paintRanges(); load(); }

  function paintRanges() {
    for (const b of toolbar.querySelectorAll('.dg-range')) b.classList.toggle('on', b.dataset.range === selected);
  }

  async function load() {
    const seq = ++loadSeq;
    // Export belongs to this read, including when a reload or range fails.
    markdown = '';
    report = null;
    copy.disabled = download.disabled = true;
    status.textContent = '正在读取…';
    body.textContent = '';
    try {
      // Days start in the user's zone (US-07), which Settings may pin to
      // another zone than this browser's.
      let from, to;
      if (selected === 'custom') {
        ({ from, to } = custom);
      } else {
        if (!cachedZone) {
          const tz = (await hostApi.timezone()).timezone;
          if (seq !== loadSeq || closed || activeHostID() !== hostID) return;
          cachedZone = tz || '';
        }
        ({ from, to } = digestRange(selected, cachedZone));
      }
      const data = await hostApi.digest(from, to);
      if (seq !== loadSeq || closed || activeHostID() !== hostID) return; // a newer range/reload owns the dialog
      report = data;
      markdown = data.markdown || '';
      status.textContent = `${stamp(data.from)} – ${stamp(data.to)} · ${data.timezone || ''} · 状态为此刻的状态`;
      render(data);
      copy.disabled = download.disabled = !markdown;
    } catch (e) {
      if (seq !== loadSeq || closed || activeHostID() !== hostID) return;
      showError(status, e, '读取失败：');
      body.append(h('button.btn.sm', { type: 'button', onclick: load }, '重试'));
    }
  }

  function render(data) {
    body.textContent = '';
    const workspaces = data.workspaces || [];
    const merged = (data.merged || []).some((m) => m.total > 0);
    currency = data.usage?.currency || 'USD';
    const noted = notedRows(data, readNotes(hostID));
    if (!workspaces.length && !merged && !noted.length) {
      // FT32-05: an empty 今天 (the day has not started) offers the earlier ranges.
      body.append(h('div.dg-empty-state', h('p.dg-empty', '这段时间没有需要回顾的内容。'),
        selected === 'today' ? h('div.dg-empty-acts',
          h('button.btn.sm', { type: 'button', onclick: () => pick('yesterday') }, '看昨天'),
          h('button.btn.sm', { type: 'button', onclick: () => pick('week') }, '看近 7 天')) : null));
    }
    const names = new Map([...app.workspaces.map((w) => [w.id, w.name]), ...workspaces.map((w) => [w.id, w.name])]);
    const notesEl = notesSection(noted, (id) => names.get(id) || id);
    if (notesEl) body.append(notesEl);
    const inNotes = new Set(noted.filter((n) => n.row).map((n) => n.run));
    // A window longer than a day dates each command (Markdown does the same).
    const days = Date.parse(data.to) - Date.parse(data.from) > 86400000;
    for (const w of workspaces) body.append(workspaceBlock(w, inNotes, days));
    const mergedEl = mergedBlock(data.merged, unticked, load, hostApi);
    if (mergedEl) body.append(mergedEl);
    body.append(usageBlock(data.usage));
    body.append(todoBlock(data.todos));
    if ((data.notes || []).length) {
      body.append(h('section.dg-notes', h('h3', '提示'), h('ul', data.notes.map((n) => h('li', n)))));
    }
    if ((data.warnings || []).length) {
      body.append(h('details.dg-warnings', h('summary', `数据提示（${data.warnings.length}）`), h('ul', data.warnings.map((n) => h('li', n)))));
    }
  }

  modal({
    title: '每日回顾',
    body: h('div.dg-wrap', { dataset: { draft: 'off' } }, h('div.dg-head', toolbar, actions), status, body),
    buttons: [{ label: '关闭', value: null }],
    init: (ctl) => { ctl.box.classList.add('dg-dialog'); closeDialog = () => ctl.close(null); },
    onDispose: () => { closed = true; loadSeq++; },
  });
  load();
  return true;
}

// ---------- WF-19 「昨天 N 项没做完」 ----------
// Once per day of the user's zone (US-07, the review's own 「今天」), after the
// page is up and idle, one read of yesterday's review. N > 0 shows a dismissible status-bar entry (no panel, no toast
// stack); a click opens the review on 「昨天」. Either way today is marked.
// FT148-02: the window runs from the day the hint last ran (「周五以来」 on a
// Monday) and the check runs again on the first present report of a new day,
// so a page left open overnight still gets it.
const hints = new Map(); // hostID -> { count, from, to, label, notes }
const checkedByHost = new Map(); // hostID -> { zone, day }
const checkingHosts = new Map(); // hostID -> Promise
let bootChecked = false;
export function checkDigestHint({ now = new Date(), storage } = {}) {
  bootChecked = true;
  const hostID = activeHostID();
  if (checkingHosts.has(hostID)) return checkingHosts.get(hostID);
  const run = (async () => {
    const hostApi = apiFor(hostID);
    const key = storageSlot(HINT_KEY, hostID);
    let zone, report;
    try { zone = (await hostApi.timezone()).timezone; }
    catch { return null; } // not marked: the next page opened today tries again
    if (activeHostID() !== hostID) return null;
    const day = dateIn(zone, now);
    const due = hintDue(day, storage, key);
    const range = due ? hintRange(lastHint(storage, key), day) : null;
    if (!due || !range) {
      // The clock's own day: a test's injected now must not look like a new day.
      checkedByHost.set(hostID, { zone, day: dateIn(zone) });
      return null;
    }
    try { report = await hostApi.digest(range.from, range.to); }
    catch { return null; }
    if (activeHostID() !== hostID) return null;
    checkedByHost.set(hostID, { zone, day: dateIn(zone) });
    markHint(day, storage, key);
    const notes = readNotes(hostID);
    const n = unfinishedCount(report, notes);
    // FT44-04: the user's own notes show on the hint's hover, newest first.
    if (n > 0) hints.set(hostID, { count: n, ...range, notes: noteList(notes).map((x) => `${x.kind === 'task' ? x.name : x.title || 'Agent'}：${x.text}`) });
    else hints.delete(hostID);
    bus.emit('digest-hint');
    return n;
  })();
  checkingHosts.set(hostID, run);
  return run.finally(() => {
    if (checkingHosts.get(hostID) === run) checkingHosts.delete(hostID);
  });
}
// The boot check (5 s after ready) does the first one.
export function recheckDigestHint(now = new Date()) {
  if (!bootChecked) return null;
  const checked = checkedByHost.get(activeHostID());
  return recheckDue(checked, now) ? checkDigestHint({ now }) : null;
}
export function dismissDigestHint(hostID = activeHostID()) { hints.delete(hostID); bus.emit('digest-hint'); }
export function digestHintItem() {
  const hostID = activeHostID();
  const hint = hints.get(hostID) || null;
  if (!hint) return null;
  ensureStylesheet('digest', asset('/css/digest.css'));
  const text = `${hint.label} ${hint.count} 项没做完`;
  const custom = { from: hint.from, to: hint.to, label: hint.label };
  return h('span.sb-item.dg-hint', { dataset: { key: 'digest-hint' } },
    h('button.dg-hint-open', { type: 'button', title: [`打开每日回顾（${hint.label}）`, ...hint.notes].join('\n'), 'aria-label': `${text}，打开这段时间的回顾`,
      onclick: () => { dismissDigestHint(hostID); openDigest({ range: 'custom', custom, hostID }); } }, icon('clock'), `${text} · 看回顾`),
    h('button.dg-hint-close', { type: 'button', title: '关闭提示（今天不再出现）', 'aria-label': '关闭「昨天没做完」提示', onclick: () => dismissDigestHint(hostID) }, icon('x')));
}
bus.on('host', () => bus.emit('digest-hint'));

register('dailyDigest', {
  title: '每日回顾…', run: () => openDigest(), icon: 'clock', category: '视图',
});

let activeDigestSync = null;
let digestSettingsBound = false;
const syncDigestOnShow = () => { activeDigestSync?.(); };
function panelVisible(el) {
  if (!el?.isConnected) return false;
  for (let p = el; p; p = p.parentElement) if (p.hidden) return false;
  return true;
}

// digestSettings is the settings group under 通知外发.
export function digestSettings() {
  ensureStylesheet('digest', asset('/css/digest.css'));
  const hostID = activeHostID(), hostApi = apiFor(hostID);
  const current = () => group.isConnected && activeHostID() === hostID;
  const enabled = h('input', { type: 'checkbox' });
  const time = h('input.text', { type: 'text', inputmode: 'numeric', value: '19:00', placeholder: '19:00', maxlength: '5', 'aria-label': '发送时间（按所选时区）', spellcheck: 'false' });
  const onlyContent = h('input', { type: 'checkbox' });
  // FT148-04: weekends off; days follow the review's zone.
  const days = h('select.text', { 'aria-label': '发送日' }, h('option', { value: 'daily' }, '每天'), h('option', { value: 'weekdays' }, '仅工作日'));
  // 时区: follow this page's zone (the Mac's) or pin one. It also decides
  // where usage statistics start a day.
  const here = pageZone();
  const zone = h('select.text', { 'aria-label': '时区', disabled: true },
    h('option', { value: '' }, `跟随本地（${here || '未知'}）`),
    zoneList().map((z) => h('option', { value: z }, z)));
  const zoneNote = h('span.dg-kind');
  function renderZone(info) {
    zone.value = info.manual || '';
    // Following this page needs no note; another page's zone or the host's does.
    zoneNote.textContent = info.source === 'manual' || info.timezone === here ? '' : info.source === 'page' ? `当前 ${info.timezone}` : `当前 ${info.timezone}（远程）`;
  }
  const targetsBox = h('div.dg-targets', h('span.dg-empty', '正在读取…'));
  const status = h('div.dg-last');
  const err = h('div.error-text', { role: 'alert' });
  const save = h('button.btn.sm', { type: 'button', disabled: true }, '保存');
  let targetList = [];
  let loaded = false, loading = false, saving = false, savingZone = false, dirty = false, loadSeq = 0;
  const syncControls = () => {
    save.disabled = !loaded || loading || saving;
    zone.disabled = !loaded || loading || savingZone;
  };
  zone.addEventListener('change', async () => {
    if (!loaded || loading || savingZone) return;
    const chosenZone = zone.value;
    savingZone = true;
    syncControls();
    err.textContent = '';
    try {
      const info = await hostApi.setTimezone(chosenZone);
      if (!current()) return;
      renderZone(info);
      toast(chosenZone ? `时区已设为 ${chosenZone}` : '时区跟随本地');
      load();
    } catch (e) {
      if (current()) showError(err, e, '保存时区失败：');
    } finally {
      savingZone = false;
      if (group.isConnected) syncControls();
    }
  });

  async function load() {
    const seq = ++loadSeq;
    loading = true;
    dirty = false;
    err.textContent = '';
    syncControls();
    if (!loaded) {
      targetsBox.replaceChildren(h('span.dg-empty', '正在读取…'));
    }
    try {
      const [s, n, z] = await Promise.all([hostApi.digestSettings(), hostApi.notifyTargets(), hostApi.timezone()]);
      if (seq !== loadSeq || !current()) return;
      loaded = true;
      renderZone(z);
      enabled.checked = !!s.enabled;
      time.value = s.time || '19:00';
      onlyContent.checked = s.onlyWhenContent !== false;
      days.value = s.days === 'weekdays' ? 'weekdays' : 'daily';
      targetList = n?.targets || [];
      renderTargets(s.targets || []);
      renderStatus(s);
      err.textContent = '';
    } catch (e) {
      if (seq !== loadSeq || !current()) return;
      showError(err, e, '读取每日回顾设置失败：');
      if (!loaded) {
        targetsBox.replaceChildren(h('button.btn.sm.dg-retry', { type: 'button', onclick: () => load() }, '重试'));
      }
    } finally {
      if (seq === loadSeq) {
        loading = false;
        if (group.isConnected) syncControls();
      }
    }
  }

  function renderTargets(chosen) {
    const set = new Set(chosen);
    targetsBox.textContent = '';
    if (!targetList.length) {
      targetsBox.append(h('span.dg-empty', '先在「通知外发」里新建一个目标。'));
      return;
    }
    for (const t of targetList) {
      const cb = h('input', { type: 'checkbox', value: t.id, checked: set.has(t.id) ? 'checked' : undefined });
      targetsBox.append(h('label.dg-check', cb, h('span', t.name), h('span.dg-kind', t.kind === 'lark' ? '飞书' : 'Webhook')));
    }
  }

  function renderStatus(s) {
    const bits = [];
    if (s.lastSentAt) bits.push(`上次发送 ${stamp(s.lastSentAt)} · ${s.lastOk ? '成功' : '失败：' + (s.lastError || '未知原因')}`);
    else bits.push('上次发送：尚未发送');
    if (s.lastSkipped === 'empty') bits.push('最近一次因没有内容跳过');
    if (s.nextPlan) bits.push(`下次 ${stamp(s.nextPlan)}`);
    if ((s.missed || []).length) bits.push(`错过 ${s.missed.length} 次（Argo 未运行）`);
    status.textContent = bits.join(' · ');
    status.classList.toggle('bad', !!s.lastSentAt && !s.lastOk);
  }

  save.addEventListener('click', async () => {
    if (!loaded || loading || saving) return;
    saving = true;
    syncControls();
    err.textContent = '';
    const targets = [...targetsBox.querySelectorAll('input[type=checkbox]')].filter((c) => c.checked).map((c) => c.value);
    try {
      const s = await hostApi.updateDigestSettings({ enabled: enabled.checked, time: time.value, targets, onlyWhenContent: onlyContent.checked, days: days.value });
      if (!current()) return;
      renderStatus(s);
      toast('已保存每日回顾设置');
    } catch (e) {
      if (current()) showError(err, e, '保存失败：');
    } finally {
      saving = false;
      if (group.isConnected) syncControls();
    }
  });

  const group = h('div.dg-settings',
    h('div.dg-settings-head',
      h('div', h('h3', '每日回顾'),
        h('p.settings-desc', '每天固定时间把当天的回顾发到已选的通知目标。Argo 不在线时错过就跳过，并在下次回顾里注明。时间按所选时区；时区也决定用量统计从几点算新的一天。')),
      save),
    h('div.dg-settings-row',
      h('label.dg-check', enabled, '启用'),
      h('label.dg-check', time, '发送时间'),
      h('label.dg-check', zone, '时区'), zoneNote,
      h('label.dg-check', days, '发送日'),
      h('label.dg-check', onlyContent, '只在有内容时发送')),
    h('div.dg-field', h('label', '发送到'), h('div', targetsBox,
      h('p.hint', '勾了「附带摘要」的目标收到完整回顾，包含当天所有 Agent 的标题；没勾的只收到计数。'))),
    status, err);
  function sync() {
    if (!panelVisible(group)) return;
    if ((!loaded && !loading) || dirty) load();
  }
  // The target list lives in the same 通知 category. After 通知外发 creates,
  // edits or deletes a target, this group must re-read it immediately instead
  // of showing the list captured when the settings page opened.
  group.addEventListener('digest-refresh', () => {
    if (!panelVisible(group)) {
      if (loaded) dirty = true;
      return;
    }
    dirty = false;
    load();
  });
  activeDigestSync = sync;
  if (!digestSettingsBound) {
    digestSettingsBound = true;
    bus.on('settings-visibility', syncDigestOnShow);
    bus.on('settings-category', syncDigestOnShow);
  }
  sync();
  return group;
}
