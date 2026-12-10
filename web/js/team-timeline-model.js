// Pure data model for the Team Multi-Agent Concurrent Timeline (Gantt waterfall)
// and per-Agent vertical execution step timeline. Zero DOM access.
import { clockText } from './time-text.js';

const MIN_VALID_MS = Date.UTC(1971, 0, 1);
const MAX_STEP_SUMMARY = 220;

export const TEAM_LAYOUTS = Object.freeze(['timeline', 'board', 'list']);

export function normalizeTeamLayout(layout) {
  if (layout === 'list') return 'list';
  if (layout === 'board') return 'board';
  return 'timeline';
}

export function parseTimelineMs(value) {
  if (typeof value === 'number') return Number.isFinite(value) && value >= MIN_VALID_MS ? value : NaN;
  if (typeof value !== 'string' || !value) return NaN;
  const ms = Date.parse(value);
  return Number.isFinite(ms) && ms >= MIN_VALID_MS ? ms : NaN;
}

// Scans candidates in order and returns the first valid timestamp in ms,
// preventing Go zero time.Time strings ("0001-01-01T00:00:00Z") from
// short-circuiting || fallback chains.
export function firstTimelineMs(...values) {
  for (const value of values) {
    const ms = parseTimelineMs(value);
    if (Number.isFinite(ms)) return ms;
  }
  return NaN;
}

export function formatTimelineSpan(ms) {
  if (!Number.isFinite(ms) || ms < 0) return '';
  const totalSec = Math.round(ms / 1000);
  if (totalSec < 1) return '<1s';
  if (totalSec < 60) return `${totalSec}s`;
  const totalMin = Math.floor(totalSec / 60);
  const sec = totalSec % 60;
  if (totalMin < 60) return sec ? `${totalMin}m ${sec}s` : `${totalMin}m`;
  const hr = Math.floor(totalMin / 60);
  const min = totalMin % 60;
  return min ? `${hr}h ${min}m` : `${hr}h`;
}

export function formatTimelineTick(offsetMs) {
  if (!Number.isFinite(offsetMs) || offsetMs <= 0) return '0:00';
  const totalSec = Math.round(offsetMs / 1000);
  const hr = Math.floor(totalSec / 3600);
  const min = Math.floor((totalSec % 3600) / 60);
  const sec = totalSec % 60;
  const pad = (n) => String(n).padStart(2, '0');
  return hr > 0 ? `${hr}:${pad(min)}:${pad(sec)}` : `${min}:${pad(sec)}`;
}

// Extracts cumulative or context token counts from Go usageView
// ({ context, telemetry: { inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens } })
// as well as summary/test shapes ({ total, input, output, cacheRead, cacheWrite }).
export function usageTokenTotal(usage) {
  if (!usage || typeof usage !== 'object') return 0;
  const t = usage.telemetry;
  if (t && typeof t === 'object') {
    const sum = Number(t.inputTokens || 0) + Number(t.outputTokens || 0)
      + Number(t.cacheReadTokens || 0) + Number(t.cacheCreationTokens || 0);
    if (Number.isFinite(sum) && sum > 0) return sum;
  }
  const explicit = Number(usage.total || 0);
  if (Number.isFinite(explicit) && explicit > 0) return explicit;
  const legacy = Number(usage.input || 0) + Number(usage.output || 0)
    + Number(usage.cacheRead || 0) + Number(usage.cacheWrite || 0);
  if (Number.isFinite(legacy) && legacy > 0) return legacy;
  const ctx = Number(usage.context || 0);
  return Number.isFinite(ctx) && ctx > 0 ? ctx : 0;
}

export function formatCompactTokens(usage) {
  const total = typeof usage === 'number' ? usage : usageTokenTotal(usage);
  if (!Number.isFinite(total) || total <= 0) return '';
  if (total >= 1_000_000) return `${(total / 1_000_000).toFixed(total >= 10_000_000 ? 1 : 2)}M`;
  if (total >= 1_000) return `${Math.round(total / 1_000)}k`;
  return String(Math.round(total));
}

export function formatStepClock(at) {
  const ms = parseTimelineMs(at);
  if (!Number.isFinite(ms)) return '';
  return clockText(new Date(ms), { seconds: true });
}

function clipText(text, max = MAX_STEP_SUMMARY) {
  const clean = String(text || '').replace(/\s+/g, ' ').trim();
  if (clean.length <= max) return clean;
  return clean.slice(0, max - 1).trimEnd() + '…';
}

// Matches both English tool names and native Go claudeToolActivity Chinese verbs
// without applying ASCII \b after CJK characters.
const TOOL_PATTERNS = [
  [/^(?:(?:WebFetch|WebSearch)\b|(?:读网页|搜索网页|网页)(?=\s|[:：]|$))/i, 'Web', 'read'],
  [/^(?:(?:Read)\b|(?:查看文件|读取|读)(?=\s|[:：]|$))/i, 'Read', 'read'],
  [/^(?:(?:MultiEdit|NotebookEdit|Edit)\b|(?:修改|编辑|改)(?=\s|[:：]|$))/i, 'Edit', 'edit'],
  [/^(?:(?:Write)\b|(?:新建文件|写入|写)(?=\s|[:：]|$))/i, 'Write', 'edit'],
  [/^(?:(?:Bash|Shell)\b|(?:执行|运行|跑)(?=\s|[:：]|$))/i, 'Bash', 'bash'],
  [/^(?:(?:Grep|Glob|Search)\b|(?:搜索|查找|搜|找)(?=\s|[:：]|$))/i, 'Search', 'read'],
  [/^(?:(?:Agent|Task|Workflow|子 Agent)\b|(?:派出|派发|使用技能)(?=\s|[:：]|$))/i, 'Agent', 'agent'],
  [/^(?:(?:Think)\b|(?:思考)(?=\s|[:：]|$))/i, '思考', 'think'],
];

export function classifyStep(text, { failed = false, role = '', type = 'steps', label = '' } = {}) {
  const clean = clipText(text);
  if (failed) return { badge: '失败', tone: 'error', summary: clean || '步骤失败' };
  if (type === 'message') {
    if (role === 'user') return { badge: label || '指令', tone: 'message', summary: clean || '收到指令' };
    if (role === 'error' || role === 'system') return { badge: label || (role === 'error' ? '错误' : '系统'), tone: role === 'error' ? 'error' : 'neutral', summary: clean || '系统消息' };
    return { badge: label || '回复', tone: 'done', summary: clean || '输出回复' };
  }
  for (const [re, badge, tone] of TOOL_PATTERNS) {
    if (re.test(clean)) {
      const rest = clean.replace(re, '').replace(/^[:：\s\-—]+/, '').trim();
      return { badge, tone, summary: rest || clean };
    }
  }
  const colonIdx = clean.indexOf(':');
  if (colonIdx > 0 && colonIdx <= 18 && /^[A-Za-z0-9_.-]+$/.test(clean.slice(0, colonIdx))) {
    return { badge: clean.slice(0, colonIdx), tone: 'neutral', summary: clean.slice(colonIdx + 1).trim() || clean };
  }
  return { badge: label || '步骤', tone: 'neutral', summary: clean || '操作' };
}

function isRunningLifecycle(status, life) {
  if (life !== undefined) return life === 'running' || life === 'starting';
  return status === 'working' || status === 'active' || status === 'running' || status === 'starting';
}

function barStateFromMember(m, life, state) {
  const tone = state?.tone || '';
  if (tone === 'waiting' || life === 'waiting') return 'waiting';
  if (tone === 'bad' || tone === 'error' || m?.status === 'error') return 'error';
  if (tone === 'warn') return 'warn';
  if (tone === 'complete' || m?.status === 'complete' || m?.status === 'done') return 'complete';
  if (life !== undefined) {
    if (life === 'running' || life === 'starting') return 'running';
    if (!life) return m?.status === 'error' ? 'error' : 'idle';
  }
  if (tone === 'running' || tone === 'starting' || m?.status === 'working' || m?.status === 'active') return 'running';
  return 'idle';
}

function recordIsRunning(rec) {
  if (!rec || typeof rec !== 'object') return false;
  if (Number.isFinite(parseTimelineMs(rec.ended))) return false;
  const ts = rec.task?.state;
  if (ts) return ts === 'running' || ts === 'starting';
  if (rec.ask && typeof rec.ask === 'object') return false;
  return rec.status === 'working' || rec.status === 'active' || rec.status === 'running' || rec.status === 'starting';
}

// Extracts a rich chronological step timeline from memberDetail.process (both
// steps and messages, handling Go model.Entry PascalCase fields) or Lead steps.
export function extractMemberTimelineSteps(rec, { maxSteps = 40, now = Date.now() } = {}) {
  if (!rec || typeof rec !== 'object') return [];
  const raw = [];
  const process = Array.isArray(rec.process) ? rec.process : [];
  for (const item of process) {
    if (!item || typeof item !== 'object') continue;
    if (item.type === 'steps' && Array.isArray(item.steps)) {
      for (const s of item.steps) {
        if (!s || typeof s !== 'object') continue;
        const text = s.Text || s.text || s.Kind || s.kind || '';
        const atMs = firstTimelineMs(s.Time, s.time, s.at, item.at);
        const failed = !!(s.failed || s.Failed);
        const cls = classifyStep(text, { failed, type: 'steps' });
        raw.push({ atMs, failed, badge: cls.badge, tone: cls.tone, summary: cls.summary, live: false, count: 1 });
      }
    } else if (item.type === 'message') {
      const text = item.text || item.Text || '';
      if (!String(text).trim()) continue;
      const atMs = firstTimelineMs(item.at, item.Time);
      const role = item.role || '';
      const cls = classifyStep(text, { role, label: item.label || '', type: 'message' });
      raw.push({ atMs, failed: role === 'error', badge: cls.badge, tone: cls.tone, summary: cls.summary, live: false, count: 1 });
    }
  }
  // Fallback for Lead views that only carry grouped recent steps (newest-first).
  if (!raw.length && Array.isArray(rec.steps) && rec.steps.length) {
    for (let i = rec.steps.length - 1; i >= 0; i--) {
      const s = rec.steps[i];
      if (!s) continue;
      const text = s.text || s.Text || '';
      const atMs = firstTimelineMs(s.at, s.Time);
      const failed = s.mark === 'fail';
      const cls = classifyStep(text, { failed, type: 'steps' });
      raw.push({ atMs, failed, badge: cls.badge, tone: cls.tone, summary: cls.summary, live: false, count: s.count || 1 });
    }
  }

  // Collapse identical consecutive tool steps while preserving the first valid
  // start timestamp and advancing endMs monotonically.
  const merged = [];
  for (const step of raw) {
    const prev = merged.at(-1);
    if (prev && !prev.live && prev.badge === step.badge && prev.summary === step.summary && prev.failed === step.failed) {
      prev.count += step.count || 1;
      if (Number.isFinite(step.atMs)) {
        if (!Number.isFinite(prev.atMs)) prev.atMs = step.atMs;
        prev.endMs = Number.isFinite(prev.endMs) ? Math.max(prev.endMs, step.atMs) : step.atMs;
      }
      continue;
    }
    merged.push({ ...step, endMs: step.atMs });
  }

  const trimmed = merged.length > maxSteps ? merged.slice(-maxSteps) : merged;
  const out = trimmed.map((step, i) => {
    const next = trimmed[i + 1];
    let durMs = NaN;
    if (Number.isFinite(step.atMs) && Number.isFinite(step.endMs) && step.endMs > step.atMs) durMs = step.endMs - step.atMs;
    else if (Number.isFinite(step.atMs) && next && Number.isFinite(next.atMs) && next.atMs >= step.atMs) durMs = next.atMs - step.atMs;
    return {
      id: `step-${i}`,
      timeText: formatStepClock(step.atMs),
      atMs: step.atMs,
      durationText: Number.isFinite(durMs) && durMs >= 1000 ? formatTimelineSpan(durMs) : '',
      badge: step.badge,
      tone: step.tone,
      summary: step.summary,
      count: step.count > 1 ? step.count : 0,
      failed: step.failed,
      live: false,
    };
  });

  // Append a live tail node only when the agent/member is truly running/starting.
  if (recordIsRunning(rec)) {
    const busyTool = rec.busy?.tool || '';
    const liveMs = firstTimelineMs(rec.busy?.since, rec.seen);
    const elapsed = Number.isFinite(liveMs) && now >= liveMs ? formatTimelineSpan(now - liveMs) : '';
    const summary = clipText(rec.compacting ? '正在压缩上下文…'
      : rec.task?.progress || rec.activity || rec.now || (busyTool ? `正在执行 ${busyTool}…` : '正在执行中…'));
    out.push({
      id: 'step-live',
      timeText: formatStepClock(liveMs) || 'now',
      atMs: liveMs,
      durationText: elapsed ? `进行中 · ${elapsed}` : '进行中',
      badge: busyTool || (rec.task?.state === 'starting' ? '启动中' : '运行中'),
      tone: 'live',
      summary,
      count: 0,
      failed: false,
      live: true,
    });
  }
  return out;
}

// Builds the Gantt waterfall timeline data model for the Team workspace pane.
export function buildTeamTimeline({
  run = '',
  name = 'Lead',
  detail = null,
  agent = null,
  rows = [],
  detailsMap = new Map(),
  lifeById = new Map(),
  stateOf = () => ({ text: '', tone: '' }),
  modelOf = () => '',
  ownerOf = () => 'Agent',
  now = Date.now(),
} = {}) {
  const workflows = (Array.isArray(detail?.workflows) && detail.workflows.length ? detail.workflows : agent?.workflows) || [];
  const wfById = new Map();
  const wfByName = new Map();
  const nameCounts = new Map();
  for (const w of workflows) {
    const nm = String(w?.name || '').trim();
    if (nm) nameCounts.set(nm, (nameCounts.get(nm) || 0) + 1);
  }
  const wfMetaList = workflows.map((w, idx) => {
    const id = String(w?.id || '').trim();
    const nm = String(w?.name || '').trim();
    const keyId = id || `#${idx}`;
    const dup = nm && (nameCounts.get(nm) || 0) > 1;
    const displayTitle = dup && id ? `${nm} (${id.slice(-6)})` : (nm || id || 'Workflow');
    const meta = { keyId, id, name: nm, displayTitle, phases: Array.isArray(w?.phases) ? w.phases : [], started: w?.started, status: w?.status };
    if (id) wfById.set(id, meta);
    if (nm && !dup) wfByName.set(nm, meta);
    return meta;
  });

  let minStart = Infinity;
  let maxEnd = -Infinity;
  let anyLive = false;
  let totalTokens = 0;
  let totalChanges = 0;
  let doneCount = 0;
  let failedCount = 0;

  const noteRange = (s, e, live) => {
    if (Number.isFinite(s)) {
      minStart = Math.min(minStart, s);
      maxEnd = Math.max(maxEnd, s);
    }
    if (Number.isFinite(e)) maxEnd = Math.max(maxEnd, e);
    if (live) {
      anyLive = true;
      if (Number.isFinite(now)) maxEnd = Math.max(maxEnd, now);
    }
  };

  const leadStart = firstTimelineMs(detail?.started, detail?.created, agent?.created);
  const leadEnded = firstTimelineMs(detail?.ended);
  const leadStatus = detail?.status ?? agent?.status ?? '';
  const leadState = agent?.state || detail?.state || '';
  const leadTerminal = leadStatus === 'complete' || leadStatus === 'error' || leadStatus === 'stopped'
    || Boolean(detail?.endReason || agent?.endReason) || detail?.exitCode != null || agent?.exitCode != null;
  const leadHasRunningChild = rows.some((m) => isRunningLifecycle(m.status, lifeById.has(m.id) ? lifeById.get(m.id) : undefined));
  const leadHasRunningWorkflow = wfMetaList.some((w) => w.status === 'running');
  const leadStatusActive = leadStatus === 'active' || leadStatus === 'working';
  const leadOwnActive = !Number.isFinite(leadEnded) && (leadState === 'working' || (leadStatusActive && leadState !== 'done' && leadState !== 'error'));
  const leadLive = !leadTerminal && (leadOwnActive || leadState === 'working' || leadHasRunningChild || leadHasRunningWorkflow);
  const leadEnd = leadLive ? now : (Number.isFinite(leadEnded) ? leadEnded : firstTimelineMs(detail?.updated, agent?.updated));
  noteRange(leadStart, leadEnd, leadLive);
  for (const w of wfMetaList) noteRange(parseTimelineMs(w.started), NaN, w.status === 'running');

  const prepared = rows.map((m) => {
    const det = detailsMap.get(String(m.id)) || null;
    const hasLife = lifeById.has(m.id);
    const life = hasLife ? lifeById.get(m.id) : undefined;
    const state = stateOf(m);
    const barState = barStateFromMember(m, life, state);
    const live = barState === 'running';
    const startMs = firstTimelineMs(m.started, det?.started, m.task?.started);
    const endedMs = firstTimelineMs(m.ended, det?.ended, m.task?.ended);
    const openSpan = (live && (!Number.isFinite(endedMs) || life === 'starting')) || (barState === 'waiting' && !Number.isFinite(endedMs));
    const endMs = openSpan ? now : endedMs;
    noteRange(startMs, endMs, openSpan);

    const usageObj = det?.usage || m.usage || null;
    const tok = usageTokenTotal(usageObj);
    if (tok > 0) totalTokens += tok;
    const changesCount = typeof det?.changes === 'number' ? det.changes : (Array.isArray(det?.changes) ? det.changes.length : (typeof m.changes === 'number' ? m.changes : 0));
    if (changesCount > 0) totalChanges += changesCount;
    if (barState === 'complete') doneCount++;
    else if (barState === 'error') failedCount++;

    const activityText = m.task?.progress || det?.now || m.activity || det?.said?.text || '';
    const clampedEnd = Number.isFinite(startMs) && Number.isFinite(endMs) ? Math.max(startMs, endMs) : endMs;
    const durationMs = Number.isFinite(startMs) && Number.isFinite(clampedEnd) ? (clampedEnd - startMs) : NaN;
    const wfKey = String(m.workflow || det?.workflow || '').trim();
    const phaseKey = String(m.phase || det?.phase || '').trim();

    return {
      m,
      id: m.id,
      label: m.name || '未命名任务',
      model: modelOf(m),
      owner: ownerOf(m),
      state,
      barState,
      live,
      openSpan,
      startMs,
      endMs: clampedEnd,
      durationMs,
      durationText: formatTimelineSpan(durationMs),
      activityText: clipText(activityText, 120),
      changesCount,
      tokensText: formatCompactTokens(tok),
      wfKey,
      phaseKey,
      treeDepth: m.treeDepth || m.depth || 1,
    };
  });

  // Include Lead usage/changes when members have none to reflect overall team effort.
  const leadTok = usageTokenTotal(detail?.usage || agent?.usage);
  if (totalTokens === 0 && leadTok > 0) totalTokens = leadTok;
  if (totalChanges === 0 && Array.isArray(detail?.changes)) totalChanges = detail.changes.length;

  const hasRange = Number.isFinite(minStart) && Number.isFinite(maxEnd) && maxEnd >= minStart;
  const spanMs = hasRange ? Math.max(maxEnd - minStart, 1000) : 0;

  const projectBar = (startMs, endMs, live) => {
    if (!hasRange || !Number.isFinite(startMs)) {
      return { hasTime: false, leftPct: 0, widthPct: 100 };
    }
    const clampedStart = Math.max(minStart, Math.min(startMs, maxEnd));
    const effectiveEnd = Number.isFinite(endMs) ? Math.max(clampedStart, Math.min(endMs, maxEnd)) : (live ? maxEnd : clampedStart);
    const leftPct = Math.max(0, Math.min(97, ((clampedStart - minStart) / spanMs) * 100));
    const rawWidth = ((effectiveEnd - clampedStart) / spanMs) * 100;
    const widthPct = Math.max(3, Math.min(100 - leftPct, rawWidth));
    return { hasTime: true, leftPct: Number(leftPct.toFixed(2)), widthPct: Number(widthPct.toFixed(2)) };
  };

  const leadGeom = projectBar(leadStart, leadEnd, leadLive);
  const leadDurMs = Number.isFinite(leadStart) && Number.isFinite(leadEnd) ? Math.max(0, leadEnd - leadStart) : NaN;
  const leadBar = {
    label: name || 'Lead',
    ...leadGeom,
    live: leadLive,
    durationText: formatTimelineSpan(leadDurMs),
    stateText: leadLive ? '编排中' : 'Lead',
    stateTone: leadLive ? 'running' : 'lead',
  };

  // Group items by Workflow/Phase if any workflow or member workflow/phase exists.
  const hasWorkflowGrouping = prepared.some((it) => it.wfKey || it.phaseKey) || wfMetaList.length > 0;
  const groups = [];
  if (hasWorkflowGrouping) {
    const bucketMap = new Map();
    const bucketOrder = [];
    const ensureBucket = (key, title) => {
      if (!bucketMap.has(key)) {
        const b = { key, title, items: [] };
        bucketMap.set(key, b);
        bucketOrder.push(b);
      }
      return bucketMap.get(key);
    };
    for (const w of wfMetaList) {
      for (const ph of w.phases) {
        ensureBucket(`wf:${w.keyId}:p:${ph}`, `${w.displayTitle} · ${ph}`);
      }
    }
    for (const it of prepared) {
      const geom = projectBar(it.startMs, it.endMs, it.openSpan);
      const item = { ...it, ...geom };
      if (it.wfKey || it.phaseKey) {
        const wf = wfById.get(it.wfKey) || wfByName.get(it.wfKey);
        const wfId = wf ? wf.keyId : (it.wfKey ? `raw:${it.wfKey}` : 'unassigned-wf');
        const wfTitle = wf ? wf.displayTitle : (it.wfKey || 'Workflow');
        const bKey = it.phaseKey ? `wf:${wfId}:p:${it.phaseKey}` : `wf:${wfId}:default`;
        const bTitle = it.wfKey && it.phaseKey ? `${wfTitle} · ${it.phaseKey}` : (it.phaseKey || wfTitle);
        ensureBucket(bKey, bTitle).items.push(item);
      } else {
        ensureBucket('standalone', '直属子 Agent / 团队任务').items.push(item);
      }
    }
    for (const b of bucketOrder) {
      if (!b.items.length) continue;
      b.items.sort((a, z) => (Number.isFinite(a.startMs) ? a.startMs : Infinity) - (Number.isFinite(z.startMs) ? z.startMs : Infinity));
      let gStart = Infinity, gEnd = -Infinity, gLive = false, gDone = 0, gRun = 0;
      for (const it of b.items) {
        if (Number.isFinite(it.startMs)) {
          gStart = Math.min(gStart, it.startMs);
          gEnd = Math.max(gEnd, it.startMs);
        }
        if (Number.isFinite(it.endMs)) gEnd = Math.max(gEnd, it.endMs);
        if (it.live) gRun++;
        if (it.openSpan) gLive = true;
        if (it.barState === 'complete') gDone++;
      }
      const rangeText = hasRange && Number.isFinite(gStart)
        ? `${formatTimelineTick(Math.max(0, gStart - minStart))} – ${gLive ? '进行中' : formatTimelineTick(Math.max(0, gEnd - minStart))}`
        : '';
      const meta = [`${gDone}/${b.items.length} 完成`, gRun ? `${gRun} 运行中` : '', rangeText].filter(Boolean).join(' · ');
      groups.push({ key: b.key, title: b.title, meta, doneCount: gDone, totalCount: b.items.length, runningCount: gRun, items: b.items });
    }
  } else {
    const activeItems = [];
    const endedItems = [];
    for (const it of prepared) {
      const geom = projectBar(it.startMs, it.endMs, it.openSpan);
      const item = { ...it, ...geom };
      if (it.live || it.barState === 'waiting' || it.barState === 'error' || it.barState === 'warn') activeItems.push(item);
      else endedItems.push(item);
    }
    const sortByStart = (a, z) => (Number.isFinite(a.startMs) ? a.startMs : Infinity) - (Number.isFinite(z.startMs) ? z.startMs : Infinity);
    activeItems.sort(sortByStart);
    endedItems.sort(sortByStart);
    if (activeItems.length) {
      groups.push({
        key: 'active',
        title: '进行中与需关注',
        meta: `${activeItems.length} 项`,
        doneCount: 0,
        totalCount: activeItems.length,
        runningCount: activeItems.filter((x) => x.live).length,
        items: activeItems,
      });
    }
    if (endedItems.length) {
      groups.push({
        key: 'ended',
        title: '已完成与历史',
        meta: `${endedItems.length} 项`,
        doneCount: endedItems.filter((x) => x.barState === 'complete').length,
        totalCount: endedItems.length,
        runningCount: 0,
        items: endedItems,
      });
    }
  }

  const ticks = [];
  if (hasRange) {
    const steps = 4;
    for (let i = 0; i <= steps; i++) {
      const pct = (i / steps) * 100;
      const isLast = i === steps;
      ticks.push({ pct, label: isLast && anyLive ? 'now' : formatTimelineTick((spanMs * i) / steps), live: isLast && anyLive });
    }
  }

  return {
    run,
    range: { startMs: minStart, endMs: maxEnd, spanMs, hasRange, hasLive: anyLive, ticks },
    leadBar,
    groups,
    stats: {
      totalTokensText: formatCompactTokens(totalTokens),
      totalChanges,
      totalSpanText: hasRange ? formatTimelineSpan(spanMs) : '',
      doneCount,
      failedCount,
    },
  };
}
