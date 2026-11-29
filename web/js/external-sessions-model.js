import { statusText } from './status-words.js';
import { cacheChip, compareCacheExpiry, elapsed } from './usage.js';
import { clockText } from './time-text.js';
import { compactCommand } from './compact-model.js';

export const externalCompactCommand = (row) => {
  if (row.delivery !== 'tmux' || row.interrupted || !['done', 'idle'].includes(stateOf(row))) return '';
  // Claude transcripts do not report a window size. Keep manual compaction
  // available at its empty prompt without inventing a context percentage.
  if (!(row.usage?.window > 0)) return '/compact';
  return compactCommand({ engine: row.engine, state: stateOf(row), usage: row.usage });
};

export const stateOf = (row) => {
  if (row.endedError) return 'error';
  if (!row.live) return 'exited';
  if (row.status === 'waiting') return 'waiting';
  if (row.status === 'busy' || row.status === 'shell') return 'working';
  if (row.turnState === 'waiting') return 'waiting';
  if (row.turnState === 'done') return 'done';
  return row.status === 'idle' ? 'idle' : 'unknown';
};

export const stateLabel = (row) => row.endedError
  ? `${row.endedError}${row.endedAt ? '（' + clockText(row.endedAt) + '）' : ''}`
  : row.live && row.status === 'shell' ? '后台任务中' : statusText(stateOf(row));

export const activityAt = (row) => Math.max(0, ...['updated', 'statusAt', 'turnAt', 'replyAt', 'created'].map((k) => Date.parse(row[k] || '') || 0));

export function idleText(row, now = Date.now()) {
  const at = row.live ? activityAt(row) : Date.parse(row.endedAt || row.updated || '');
  if (!(at > 0)) return row.live ? '空闲时长未知' : '';
  const seconds = Math.max(0, Math.floor((now - at) / 60_000) * 60);
  return `${!row.live ? statusText('exited') + ' ' : stateOf(row) === 'working' ? '最近活动距今 ' : '空闲 '}${seconds < 60 ? '不到 1 分' : elapsed(seconds)}`;
}

// Adapt the external estimate to the shared pane-head cacheChip contract.
export function externalCacheAgent(row) {
  return row.engine === 'claude' ? { state: 'done', usage: { context: row.cacheTokens,
    cache: { expiresAt: row.cacheExpiresAt, inferredTTLSeconds: row.cacheTTLSeconds } } } : null;
}
export const externalCacheChip = (row, now = Date.now()) => cacheChip(externalCacheAgent(row), now);

export function compareExternal(a, b, now = Date.now()) {
  return Number(!!b.endedError) - Number(!!a.endedError)
    || compareCacheExpiry(a.engine === 'claude' ? a.cacheExpiresAt : '', b.engine === 'claude' ? b.cacheExpiresAt : '', now)
    || Number(b.live) - Number(a.live)
    || (activityAt(a) || Infinity) - (activityAt(b) || Infinity)
    || a.key.localeCompare(b.key);
}
