// v1.40 plan chip model (web/js/agentplan-model.js): what loomd's plan means
// to the page. DOM behavior is covered by web/dev/e2e-agent-plan.mjs.
import test from 'node:test';
import assert from 'node:assert/strict';
import { planOf, planDone, currentStep, planHidden, chipText, chipLabel, stepMark } from '../../js/agentplan-model.js';

const plan = (statuses, extra = {}) => ({
  items: statuses.map((s, i) => ({ text: `step ${i + 1}`, status: s })),
  done: statuses.filter((s) => s === 'done').length, total: statuses.length, updated: '2026-11-02T10:00:00Z', ...extra,
});

test('planOf: a card without a usable plan has no chip', () => {
  assert.equal(planOf(null), null);
  assert.equal(planOf({}), null);
  assert.equal(planOf({ plan: null }), null);
  assert.equal(planOf({ plan: { items: [], done: 0, total: 0 } }), null);
  assert.equal(planOf({ plan: { items: 'x', done: 0, total: 1 } }), null);
  assert.equal(planOf({ plan: { items: [], done: '1', total: 2 } }), null);
  const p = plan(['done', 'pending']);
  assert.equal(planOf({ plan: p }), p);
});

test('chip text counts done over total', () => {
  assert.equal(chipText(plan(['done', 'in_progress', 'pending'])), '1/3');
  assert.equal(chipText(plan(['pending', 'pending', 'pending'])), '0/3');
});

test('done state: all steps done, nothing else', () => {
  assert.equal(planDone(plan(['done', 'done'])), true);
  assert.equal(planDone(plan(['done', 'in_progress'])), false);
  assert.equal(planDone(null), false);
  // total counts steps the popover cannot list
  assert.equal(planDone(plan(['done', 'done'], { total: 60 })), false);
});

test('current step is the first in_progress item', () => {
  assert.equal(currentStep(plan(['done', 'in_progress', 'in_progress', 'pending'])).text, 'step 2');
  assert.equal(currentStep(plan(['done', 'pending'])), null);
  assert.equal(currentStep(null), null);
});

test('steps beyond the 50 the server lists are counted, not drawn', () => {
  assert.equal(planHidden(plan(['done', 'pending'], { total: 60 })), 58);
  assert.equal(planHidden(plan(['done', 'pending'])), 0);
  assert.equal(planHidden(null), 0);
});

test('label names the progress and the current step', () => {
  assert.equal(chipLabel(plan(['done', 'in_progress'])), '计划 1/2，当前：step 2');
  assert.equal(chipLabel(plan(['done', 'pending'])), '计划 1/2');
  assert.equal(chipLabel(plan(['done', 'done'])), '计划 2/2，全部完成');
});

test('marks: done ✓, current ▸, pending none', () => {
  assert.equal(stepMark('done'), '✓');
  assert.equal(stepMark('in_progress'), '▸');
  assert.equal(stepMark('pending'), '');
  assert.equal(stepMark('weird'), '');
});
