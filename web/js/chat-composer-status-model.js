// Pure, Node-testable model for ChatUI composer status controls:
//   1. Context Usage Ring (consuming real card.usage without faking defaults)
//   2. English Effort badge & Blue/Purple tier classification across Claude & Codex
import { formatTokens, usagePercent } from './usage.js';

const ENGLISH_EFFORT_LABELS = {
  minimal: 'Minimal',
  low: 'Low',
  medium: 'Medium',
  high: 'High',
  xhigh: 'xhigh',
  max: 'Max',
  ultra: 'Ultra',
  auto: 'Auto',
};

const ULTRA_EFFORTS = new Set(['xhigh', 'max', 'ultra']);

export function resolveContextRingModel(usage) {
  if (!usage || typeof usage !== 'object') return null;
  const pct = usagePercent(usage);
  if (pct === null || !Number.isFinite(pct) || pct < 0) return null;
  const clamped = Math.max(0, Math.min(100, Math.round(pct)));
  const used = formatTokens(usage.context);
  const win = formatTokens(usage.window);
  const tone = clamped >= 90 ? 'danger' : clamped >= 75 ? 'warn' : 'normal';
  const detail = used && win ? `${used} / ${win} · 已用 ${clamped}%` : `上下文已用 ${clamped}%`;
  return {
    percent: clamped,
    usedText: used || '',
    windowText: win || '',
    tone,
    label: `${clamped}%`,
    title: `${detail}（点击查看用量详情）`,
    ariaLabel: `上下文用量 ${clamped}%，点击查看详情`,
  };
}

export function resolveEffortBadge(effort, engine = '') {
  const raw = String(effort || '').trim();
  if (!raw) return null;
  const norm = raw.toLowerCase();
  const label = ENGLISH_EFFORT_LABELS[norm] || raw;
  const tone = ULTRA_EFFORTS.has(norm) ? 'ultra' : norm === 'auto' ? 'neutral' : 'standard';
  const interactive = engine === 'claude';
  return {
    raw,
    norm,
    label,
    tone,
    interactive,
    title: interactive ? `当前推理强度 · ${label}（点击切换）` : `当前推理强度 · ${label}`,
    ariaLabel: `推理强度 · ${label}`,
  };
}

export function resolveStatusOwnerMode(panelMode, { activeCount = 0, floatingPane = false, focusReading = false } = {}) {
  if (!(activeCount > 0)) return 'none';
  if (floatingPane || focusReading) return 'dock';
  if (panelMode === 'delegates') return 'panel';
  if (panelMode && panelMode !== 'none') return 'float';
  return 'dock';
}

