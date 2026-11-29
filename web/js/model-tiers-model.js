// The editable table carries no runtime/availability fields back to storage.
export const RANKS = [[0, '未知'], [1, '1 · 强'], [2, '2 · 工程'], [3, '3 · 快速']];
export const QUOTAS = [['unknown', '未知'], ['limited', '有额度'], ['unlimited', '不限量']];
export const SPEEDS = [['unknown', '未知'], ['fast', '快'], ['medium', '中'], ['slow', '慢']];
export const UNDO_MS = 15000;
export const tierLabel = (choices, value) => choices.find(([v]) => v === value)?.[1] || '未知';
export function cleanTiers(rows) {
  return rows.map((r) => ({
    id: r.id.trim(), cli: r.cli, model: r.model.trim(), rank: Number(r.rank), quota: r.quota, speed: r.speed,
    strengths: r.strengths.trim(), weaknesses: r.weaknesses.trim(), suitable: r.suitable.trim(),
  }));
}
export function tierSummary(t) {
  return `${t.cli} / ${t.model || 'CLI 默认（模型未知）'} · ${tierLabel(RANKS, Number(t.rank))} · ${tierLabel(QUOTAS, t.quota)} · ${tierLabel(SPEEDS, t.speed)}`;
}
export const newTier = (cli = '') => ({ id: '', cli, model: '', rank: 0, quota: 'unknown', speed: 'unknown', strengths: '', weaknesses: '', suitable: '' });
