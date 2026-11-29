import test from 'node:test';
import assert from 'node:assert/strict';
import { stateOf, stateLabel, idleText, externalCacheAgent, externalCacheChip, compareExternal } from '../../js/external-sessions-model.js';
import { nextCacheChange, compareCacheExpiry } from '../../js/usage.js';
import { attentionQueue } from '../../js/attention.js';

const now = Date.parse('2026-11-12T10:00:00Z');
const at = (ms) => new Date(now + ms).toISOString();
const row = (key, props) => ({ key, id: key, engine: 'claude', live: true, updated: at(-60_000), ...props });

test('external cache uses the shared chip, persists expired size and omits Codex', () => {
  const warm = row('a', { cacheExpiresAt: at(120_001), cacheTTLSeconds: 3600, cacheTokens: 412_000 });
  const chip = externalCacheChip(warm, now);
  assert.equal(chip.text, '缓存 3 分');
  assert.match(chip.title, /1 小时（有 1h 写入）/);
  assert.match(chip.title, /估算/);
  assert.equal(nextCacheChange([externalCacheAgent(warm)], now), now + 1);
  const cold = row('b', { cacheExpiresAt: at(-60 * 60_000), cacheTTLSeconds: 300, cacheTokens: 412_000 });
  assert.equal(externalCacheChip(cold, now).text, '缓存已过期，下一问会重读约 41.2万');
  assert.match(externalCacheChip(cold, now).title, /5 分钟（无 1h 写入）/);
  assert.equal(nextCacheChange([externalCacheAgent(cold)], now), null, 'expired notice has no repeated refresh timer');
  assert.equal(externalCacheChip(row('c', { engine: 'codex', cacheExpiresAt: at(1000), cacheTTLSeconds: 300 }), now), null);
  assert.equal(externalCacheChip(row('d', {}), now), null);
  assert.equal(externalCacheChip(row('e', { cacheExpiresAt: 'invalid' }), now), null);
});

test('registry busy and shell never become done and idle age tracks latest evidence', () => {
  for (const status of ['busy', 'shell']) {
    const r = row(status, { status, turnState: 'done' });
    assert.equal(stateOf(r), 'working');
    assert.equal(stateLabel(r), status === 'shell' ? '后台任务中' : '运行中');
    assert.equal(idleText(r, now), '最近活动距今 1 分');
  }
  assert.equal(idleText(row('idle', { updated: at(-125 * 60_000) }), now), '空闲 2 小时 5 分');
  assert.equal(idleText(row('status', { updated: at(-125 * 60_000), statusAt: at(-2 * 60_000) }), now), '空闲 2 分');
  assert.equal(idleText(row('future', { updated: at(60_000) }), now), '空闲 不到 1 分');
});

test('external ordering prioritizes actionable caches then oldest idle, without truncating', () => {
  const items = [row('unknown', {}), row('expired', { cacheExpiresAt: at(-60_000), updated: at(-120_000) }),
    row('later', { cacheExpiresAt: at(120_000) }), row('soon', { cacheExpiresAt: at(30_000) }),
    row('error', { live: false, endedError: '503' })];
  assert.deepEqual(items.sort((a, b) => compareExternal(a, b, now)).map((r) => r.key), ['error', 'soon', 'later', 'expired', 'unknown']);
  assert.equal(compareCacheExpiry(at(-60_000), '', now), 0);
  const many = Array.from({ length: 59 }, (_, i) => row(String(i), { updated: at(-i * 60_000) }));
  assert.equal(many.sort((a, b) => compareExternal(a, b, now)).length, 59);
  assert.equal(many[0].key, '58');
});

test('attention preserves urgency and orders same-priority waits by warm cache expiry', () => {
  const agents = [
    { run: 'old', terminal: 't1', state: 'waiting', stateStartedAt: at(-3_600_000) },
    { run: 'soon', terminal: 't2', state: 'waiting', stateStartedAt: at(-60_000), cacheExpiresAt: at(30_000) },
    { run: 'later', terminal: 't3', state: 'waiting', stateStartedAt: at(-120_000), usage: { cache: { expiresAt: at(120_000) } } },
  ];
  assert.deepEqual(attentionQueue(new Map([['w', agents]]), [{ id: 'w' }], now).map((a) => a.run), ['soon', 'later', 'old']);
});
