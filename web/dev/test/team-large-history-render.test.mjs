// Counts production rendering against the existing inert DOM; no browser or
// elapsed-time claims. Selector visits are this fixture's full subtree walks.
import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, settle } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const flush = async () => { await settle(); await settle(); };

function measure(f, p) {
  let current;
  for (const method of ['createElement', 'createElementNS', 'createTextNode']) {
    const original = f.context.document[method];
    f.context.document[method] = (...args) => {
      if (current) current[method === 'createTextNode' ? 'texts' : 'elements']++;
      return original(...args);
    };
  }
  const query = f.Element.prototype.querySelectorAll;
  f.Element.prototype.querySelectorAll = function (selector) {
    if (current) {
      const visits = f.walk(this).length - 1;
      current.selectorCalls++;
      current.selectorVisits += visits;
      const key = `${this.dataset.key || this.className || this.tagName} / ${selector}`;
      current.selectors[key] = (current.selectors[key] || 0) + visits;
    }
    return query.call(this, selector);
  };
  const attributes = Object.getOwnPropertyDescriptor(f.Element.prototype, 'attributes');
  Object.defineProperty(f.Element.prototype, 'attributes', { ...attributes, get() {
    if (current) current.attributePasses++;
    return attributes.get.call(this);
  } });
  const render = p.render;
  p.render = function (...args) { if (current) current.renders++; return render.apply(this, args); };
  return async action => {
    current = { renders: 0, elements: 0, texts: 0, selectorCalls: 0, selectorVisits: 0, attributePasses: 0, selectors: {} };
    try { await action(); return current; } finally { current = null; }
  };
}

for (const mode of ['board', 'list-folded', 'list-history', 'model-history']) {
  test(`20 active + 400 historical families: one status delta in ${mode}`, async t => {
    // sampleMembers adds a waiting example: remove it to keep exactly 420.
    const members = sampleMembers(20, 400).slice(0, 420);
    const f = await teamFixture({ members });
    const p = f.createPane({ teamLayout: mode === 'board' ? 'board' : 'list', memberId: members[0].id });
    t.after(() => p.dispose());
    await flush();
    p.teamHistoryOpen = mode.endsWith('history');
    p.teamViewMode = mode === 'model-history' ? 'model' : 'tree';
    p.renderSummary();
    const search = byKey(p, 'team-search'), content = byKey(p, 'member-content');
    const outline = byKey(p, 'team-outline'), selection = byKey(p, 'team-selection');
    search.focus(); outline.scrollTop = 123; selection.scrollTop = 234;
    const unchanged = byKey(p, 'member:' + members[3].id);
    const readCount = f.calls.length, count = measure(f, p);
    f.card.members = members.map((m, i) => i === 1 ? { ...m, task: { ...m.task, state: 'starting' } } : m);
    const delta = await count(() => { p.onAgents(new Set(['lead'])); clearTimeout(p.reloadTimer); });
    assert.equal(delta.renders, 1);
    assert.equal(f.calls.length, readCount, 'synchronous feed rendering makes no API reads');
    assert.match(byKey(p, 'member:' + members[1].id).textContent, /启动中/);
    assert.equal(byKey(p, 'member:' + members[3].id), unchanged);
    assert.equal(byKey(p, 'member-content'), content);
    assert.equal(byKey(p, 'team-outline'), outline); assert.equal(outline.scrollTop, 123);
    assert.equal(byKey(p, 'team-selection'), selection); assert.equal(selection.scrollTop, 234);
    assert.equal(f.context.document.activeElement, search);
    assert.match(p.body.querySelector('.team-heading').textContent, /19 运行中.*1 启动中/);
    assert.equal(p.body.querySelectorAll('.team-task, .team-worker-card').length,
      mode === 'board' ? 420 : mode === 'list-folded' ? 21 : 421);
    f.api.agent = async (_run, options) => ({ notModified: true, etag: 'lead', data: options.conditional.data });
    f.api.member = async () => ({ notModified: true, etag: 'member' });
    const unchangedRead = await count(async () => { await p.load(); await flush(); });
    assert.equal(unchangedRead.renders, 0);
    assert.equal(unchangedRead.elements, 0);
    t.diagnostic(JSON.stringify({ mode, delta, unchangedRead }));
    // A keyed input and a team workspace have no use for fallback focus or
    // standalone member-list searches. Bound full-walk work independently of
    // elapsed time; allow fixed overhead for the toolbar and selected detail.
    assert.ok(delta.selectorVisits < 7 * f.walk(p.body).length + 500,
      `single keyed-focus team delta repeats unnecessary full subtree walks: ${delta.selectorVisits}`);
  });
}

for (const identity of ['unkeyed', 'keyed', 'plan']) {
  test(`ordinary session still reconciles members and restores replaced ${identity} focus`, async t => {
    const members = sampleMembers(2, 0).slice(0, 2), f = await teamFixture({ members });
    f.card.leader = false;
    f.state.agent = async () => ({ ...f.detail(), leader: false });
    const dataset = identity === 'keyed' ? { key: 'fixture-focus' } : identity === 'plan' ? { planKey: 'fixture-plan' } : {};
    f.agents.drawerSections.push(() => f.util.h('textarea.fixture-focus', { dataset }));
    const p = f.createPane(); t.after(() => p.dispose()); await flush();
    const list = byKey(p, 'member-list'), row = byKey(p, 'member:' + members[0].id);
    const input = p.body.querySelector('.fixture-focus'); input.focus();
    p.detail = { ...p.detail, members: members.map((m, i) => i ? m : { ...m, name: 'updated worker' }) };
    p.render();
    const replacement = p.body.querySelector('.fixture-focus');
    assert.notEqual(replacement, input, 'this exercises focus restoration after replacement');
    assert.equal(f.context.document.activeElement, replacement);
    assert.equal(byKey(p, 'member-list'), list);
    assert.equal(byKey(p, 'member:' + members[0].id), row);
    assert.match(row.textContent, /updated worker/);
    f.dispatch(row, 'click'); await flush();
    assert.equal(p.selected, members[0].id);
    assert.equal(p.member.data.id, members[0].id);
  });
}
