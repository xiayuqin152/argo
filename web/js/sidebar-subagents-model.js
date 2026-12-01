// Pure projection model for Orca-style sidebar subagents and workflows.
// Zero DOM dependencies. Filters strictly to native subagents (!m.task) so
// CLI task history cards never inflate sidebar DOM.
import { nativeMembers } from './agent-members-model.js';
import { runningWorkflows, workflowLine, workflowStatusText } from './agent-insight-model.js';
import { statusText } from './status-words.js';

export const MAX_VISIBLE_SUBAGENTS = 5;
export const MAX_EXPANDED_DONE = 8;

const MIN = 60e3, HOUR = 3600e3, DAY = 86400e3;
const ZERO = (t) => !t || Number.isNaN(Date.parse(t)) || Date.parse(t) < Date.UTC(2000, 0, 1);

// Orca's formatShortTimeAgo: 「now」 under a minute, then 「5m」「3h」「2d」.
export function shortAgo(ms) {
  if (!(ms >= MIN)) return 'now';
  if (ms < HOUR) return `${Math.floor(ms / MIN)}m`;
  if (ms < DAY) return `${Math.floor(ms / HOUR)}h`;
  return `${Math.floor(ms / DAY)}d`;
}

const ENDED_STATUSES = new Set(['complete', 'done', 'error', 'failed', 'stopped', 'interrupted', 'exited']);
const isEndedStatus = (s) => ENDED_STATUSES.has(s);
const isWaitingMember = (m) => !!m && ZERO(m.ended) && (m.status === 'waiting' || (m.ask === true && !isEndedStatus(m.status)));
const isActiveMember = (m) => !!m && ZERO(m.ended) && (m.status === 'active' || m.status === 'working' || m.status === 'running');
const isLiveMember = (m) => isWaitingMember(m) || isActiveMember(m);
const isDoneMember = (m) => !!m && !isLiveMember(m) && (!ZERO(m.ended) || isEndedStatus(m.status));

function memberTone(m) {
  if (isWaitingMember(m)) return 'waiting';
  if (isActiveMember(m)) return 'working';
  if (m.status === 'error' || m.status === 'failed') return 'error';
  if (m.status === 'stopped' || m.status === 'interrupted') return 'interrupted';
  if (m.status === 'pending' || m.status === 'queued') return 'queued';
  return 'done';
}

function workflowTone(w) {
  if (w.status === 'running') return 'working';
  if (w.status === 'failed' || w.failed > 0) return 'error';
  if (w.status === 'killed' || w.status === 'stopped') return 'interrupted';
  return 'done';
}

function extractSource(input) {
  if (!input) return { workflows: [], members: [], managed: false, key: '' };
  if (input.agent) {
    return {
      workflows: Array.isArray(input.agent.workflows) ? input.agent.workflows.filter(Boolean) : [],
      members: nativeMembers(input.agent),
      managed: true,
      key: input.run || input.terminalId || input.key || '',
    };
  }
  return {
    workflows: Array.isArray(input.workflows) ? input.workflows.filter(Boolean) : [],
    members: nativeMembers(input),
    managed: Boolean(input.managed ?? input.run),
    key: input.run || input.terminalId || input.terminal || input.key || '',
  };
}

// Compact stable key for W8 sidebar caching. Strictly ignores unstable fields
// such as `updated`, usage counters, CLI task history (`m.task`), and completed
// subagents/workflows (which are not rendered in the sidebar).
export function subagentStableKey(workflows, members) {
  const activeWfs = runningWorkflows(Array.isArray(workflows) ? workflows.filter(Boolean) : []);
  const live = (Array.isArray(members) ? members.filter((m) => m && !m.task) : []).filter(isLiveMember);
  if (!activeWfs.length && !live.length) return '';
  return JSON.stringify([
    activeWfs.map((w) => [
      w.id || '', w.name || '', w.status || '', w.phase || 0,
      Array.isArray(w.phases) ? w.phases.length : 0,
      w.phase > 0 && Array.isArray(w.phases) ? (w.phases[w.phase - 1] || '') : '',
      w.agents || 0, w.done || 0, w.failed || 0,
      ZERO(w.started) ? '' : w.started,
    ]),
    live.map((m) => [
      m.id || '', m.name || '', m.role || '', m.status || '', m.state || '',
      m.parentId || '', typeof m.depth === 'number' ? m.depth : '',
      m.workflow || '', m.phase || '', m.activity || '', m.model || '',
      m.ask ? 1 : 0,
      ZERO(m.started) ? '' : m.started,
      ZERO(m.ended) ? '' : m.ended,
    ]),
  ]);
}

// Minute-granularity age signature for W8 caching of active workflow/subagent
// elapsed counters.
export function subagentAgeSig(input, expanded = false, now = Date.now()) {
  const { workflows, members } = extractSource(input);
  const activeWfs = runningWorkflows(workflows);
  const live = members.filter(isLiveMember);
  if (!activeWfs.length && !live.length) return null;
  const ages = [];
  for (const w of activeWfs) ages.push(ZERO(w.started) ? '' : shortAgo(now - Date.parse(w.started)));
  for (const m of live) ages.push(ZERO(m.started) ? '' : shortAgo(now - Date.parse(m.started)));
  return [expanded ? 1 : 0, ...ages];
}

function orderTree(list) {
  if (!list.length) return [];
  const byId = new Map();
  for (const m of list) if (m.id) byId.set(m.id, m);
  const childrenOf = new Map();
  const roots = [];
  for (const m of list) {
    if (m.parentId && m.parentId !== m.id && byId.has(m.parentId)) {
      const kids = childrenOf.get(m.parentId);
      if (kids) kids.push(m); else childrenOf.set(m.parentId, [m]);
    } else {
      roots.push(m);
    }
  }
  const out = [];
  const visited = new Set();
  const visit = (m, indent) => {
    if (visited.has(m)) return;
    visited.add(m);
    out.push({ member: m, indent: Math.min(3, Math.max(0, indent)) });
    for (const child of childrenOf.get(m.id) || []) visit(child, indent + 1);
  };
  for (const m of roots) {
    const baseIndent = typeof m.depth === 'number' && m.depth > 1 ? m.depth - 1 : 0;
    visit(m, baseIndent);
  }
  for (const m of list) if (!visited.has(m)) visit(m, 0);
  return out;
}

function workflowPhaseProgress(w) {
  const totalPhases = Array.isArray(w.phases) ? w.phases.length : 0;
  const phasePart = w.phase > 0 && totalPhases > 0 ? `阶段 ${w.phase}/${totalPhases}` : '';
  const countPart = w.agents > 0 ? `${w.done || 0}/${w.agents}` : '';
  return [phasePart, countPart].filter(Boolean).join(' · ');
}

function workflowDescriptor(w, now) {
  const status = workflowTone(w);
  const name = w.name || '工作流';
  const progress = workflowPhaseProgress(w);
  const elapsed = w.status === 'running' && !ZERO(w.started) ? shortAgo(now - Date.parse(w.started)) : '';
  const meta = [progress, elapsed].filter(Boolean).join(' · ');
  const line = workflowLine(w);
  const title = line.title || [name, workflowStatusText(w), meta].filter(Boolean).join(' · ');
  return {
    kind: 'workflow',
    id: w.id || '',
    label: name,
    description: '',
    status,
    phase: w.phase > 0 && Array.isArray(w.phases) ? (w.phases[w.phase - 1] || '') : '',
    progress,
    elapsed,
    meta,
    indent: 0,
    title,
    ariaLabel: [`工作流 ${name}`, workflowStatusText(w), meta].filter(Boolean).join('，'),
  };
}

function subagentDescriptor(m, { indent = 0, workflowId = '', now }) {
  const status = memberTone(m);
  const label = m.name || m.role || m.id || '子 Agent';
  const description = typeof m.activity === 'string' ? m.activity.trim() : '';
  let elapsed = '';
  if (isLiveMember(m)) {
    if (!ZERO(m.started)) elapsed = shortAgo(now - Date.parse(m.started));
  } else if (!ZERO(m.started) && !ZERO(m.ended)) {
    elapsed = shortAgo(Math.max(0, Date.parse(m.ended) - Date.parse(m.started)));
  }
  const phase = typeof m.phase === 'string' ? m.phase : '';
  const meta = [phase, elapsed].filter(Boolean).join(' · ');
  const statusWord = statusText(status);
  const title = [label, description, statusWord, phase, m.model || '', elapsed].filter(Boolean).join(' · ');
  return {
    kind: 'subagent',
    id: m.id || '',
    workflowId,
    label,
    description,
    status,
    phase,
    elapsed,
    meta,
    indent,
    title,
    ariaLabel: [label, statusWord, description, meta].filter(Boolean).join('，'),
  };
}

// Project a managed or unmanaged sidebar row's workflows and native subagents
// into a bounded Orca-style render model. Returns null when nothing to display.
export function projectSubagents(input, { now = Date.now(), expanded = false } = {}) {
  const { workflows, members, managed, key } = extractSource(input);
  if (!workflows.length && !members.length) return null;

  const activeWfs = runningWorkflows(workflows);
  const liveMembers = members.filter(isLiveMember);

  if (activeWfs.length > 0 || liveMembers.length > 0) {
    const items = [];
    const activeWfIds = new Set(activeWfs.map((w) => w.id).filter(Boolean));
    let shown = 0;
    let hidden = 0;

    for (const w of activeWfs) {
      items.push(workflowDescriptor(w, now));
      const wfMembers = orderTree(liveMembers.filter((m) => m.workflow && m.workflow === w.id));
      for (const { member, indent } of wfMembers) {
        if (shown < MAX_VISIBLE_SUBAGENTS) {
          items.push(subagentDescriptor(member, { indent, workflowId: w.id || '', now }));
          shown++;
        } else {
          hidden++;
        }
      }
    }

    const standalone = orderTree(liveMembers.filter((m) => !m.workflow || !activeWfIds.has(m.workflow)));
    for (const { member, indent } of standalone) {
      if (shown < MAX_VISIBLE_SUBAGENTS) {
        items.push(subagentDescriptor(member, { indent, workflowId: '', now }));
        shown++;
      } else {
        hidden++;
      }
    }

    if (hidden > 0) {
      items.push({
        kind: 'overflow',
        count: hidden,
        label: `+${hidden} 更多运行中`,
        status: 'working',
        meta: '',
        indent: 0,
        title: `还有 ${hidden} 个子 Agent 运行中`,
        ariaLabel: `还有 ${hidden} 个子 Agent 运行中`,
      });
    }

    return {
      key,
      managed,
      mode: 'active',
      expanded: false,
      summary: null,
      items,
      activeCount: liveMembers.length,
      workflowCount: activeWfs.length,
      hiddenCount: hidden,
    };
  }

  // Only show nested subagents/workflows while at least one is actively
  // running. Completed-only history stays out of the sidebar to keep it clean.
  return null;
}
