import test from 'node:test';
import assert from 'node:assert/strict';
import { newTier, cleanTiers, tierSummary } from '../../js/model-tiers-model.js';

test('unknown profile defaults remain unknown until the user assesses them', () => {
  const t = newTier('Fixture');
  assert.match(tierSummary(t), /Fixture \/ CLI 默认（模型未知） · 未知 · 未知 · 未知/);
  t.model = 'gpt-6.1-sol'; t.rank = 2; t.quota = 'unlimited'; t.speed = 'medium';
  assert.match(tierSummary(t), /gpt-6.1-sol · 2 · 工程 · 不限量 · 中/);
});

test('saving only carries editable data, with the CLI name kept exact', () => {
  const t = { ...newTier('Exact Profile'), id: ' engineering ', model: ' gpt-6.1-sol ', strengths: ' coding ', rank: '2', available: true, engine: 'codex', problem: 'old' };
  const [saved] = cleanTiers([t]);
  assert.equal(saved.id, 'engineering'); assert.equal(saved.model, 'gpt-6.1-sol');
  assert.equal(saved.cli, 'Exact Profile'); assert.equal(saved.rank, 2);
  assert.equal(saved.strengths, 'coding');
  assert.equal('available' in saved || 'problem' in saved || 'engine' in saved, false);
  assert.equal(t.id, ' engineering ');
});
