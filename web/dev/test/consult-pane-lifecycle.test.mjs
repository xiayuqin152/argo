import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { SourceTextModule, SyntheticModule } from 'node:vm';
import { teamFixture, deferred } from '../team-workspace-fixture.mjs';
import * as multisend from '../../js/multisend-model.js';
import * as answers from '../../js/agent-answer-model.js';
import * as markdown from '../../js/markdown-model.js';
import * as highlight from '../../js/highlight-model.js';
import { autonomyLabel } from '../../js/autonomy.js';
import { errorLine } from '../../js/error-model.js';
import { whenText } from '../../js/time-text.js';
import { textSize, TEXT_MAX, UNKNOWN_DELIVERY_MESSAGE } from '../../js/delivery-model.js';

const flush = async () => { for (let n = 0; n < 60; n++) await Promise.resolve(); };
const clone = value => JSON.parse(JSON.stringify(value));

// Reuse the inert DOM and production h/morph. Only host transport and unrelated
// user actions are replaced; the pane, answer correlation and Markdown run whole.
async function fixture(t, { hidden = false } = {}) {
  const f = await teamFixture({ members: [] });
  const { context, app, state, util } = f;
  const timers = new Map(), observers = new Set(), listeners = new Set(), calls = [];
  const projection = { morphs: 0, insertions: 0, removals: 0, replacements: 0 };
  let now = 0, timerId = 0, nodes = 0, parses = 0, definition;
  const epoch = Date.parse('2026-11-17T00:00:00Z');
  context.Date = class extends Date {
    constructor(...args) { super(...(args.length ? args : [epoch + now])); }
    static now() { return epoch + now; }
  };
  context.setTimeout = (fn, ms = 0) => {
    const id = ++timerId; timers.set(id, { fn, at: now + ms }); return id;
  };
  context.clearTimeout = id => timers.delete(id);
  context.IntersectionObserver = class {
    constructor(callback) { this.callback = callback; observers.add(this); }
    observe(el) { this.el = el; }
    disconnect() { observers.delete(this); }
  };
  for (const method of ['createElement', 'createElementNS']) {
    const original = context.document[method];
    context.document[method] = (...args) => { nodes++; return original(...args); };
  }
  const add = context.document.addEventListener, remove = context.document.removeEventListener;
  context.document.addEventListener = (type, fn) => { listeners.add(fn); add(type, fn); };
  context.document.removeEventListener = (type, fn) => { listeners.delete(fn); remove(type, fn); };
  const created = new Date(epoch).toISOString();
  let record = { id: 'consult-1', question: 'Compare two approaches', created, targets: [
    { run: 'a', name: 'A', engine: 'codex', autonomy: 'readonly', replies: [
      { id: 'reply-a', status: 'answered', prompt: 'prompt-a', answer: '# Existing answer\n\nEvidence.', created, updated: created },
    ] },
    { run: 'b', name: 'B', engine: 'codex', autonomy: 'readonly', replies: [
      { id: 'reply-b', status: 'waiting', prompt: 'prompt-b', created, updated: created },
    ] },
  ] };
  app.agents.set('a', { run: 'a', state: 'done' });
  app.agents.set('b', { run: 'b', state: 'working' });
  const answer = () => ({ turn: 1, turns: 1, final: false, text: '',
    prompt: { nativeId: 'prompt-b', text: '【只读会诊 consult-1/reply-b】' } });
  const api = {
    consults: async () => { calls.push('consults'); return { items: [clone(record)] }; },
    agentAnswer: async (run, pick) => { calls.push('answer'); return state.answer ? state.answer(run, pick) : answer(); },
    updateConsultReply: async (_ws, _id, run, reply, patch) => {
      calls.push('patch');
      if (state.patch) await state.patch(patch);
      Object.assign(record.targets.find(target => target.run === run).replies.find(r => r.id === reply), patch);
      return { item: clone(record) };
    },
  };
  const noop = () => {};
  const synthetic = values => new SyntheticModule(Object.keys(values), function () {
    for (const [key, value] of Object.entries(values)) this.setExport(key, value);
  }, { context });
  const modules = {
    './util.js': synthetic({ ...util, morph: (...args) => { projection.morphs++; return util.morph(...args); } }),
    './api.js': synthetic({ apiFor: () => api }),
    './state.js': synthetic({ app, focusRef: () => ({ hostID: state.hostID, wsID: app.wsId }),
      stillFocused: at => at.hostID === state.hostID && at.wsID === app.wsId }),
    './terminals.js': synthetic({ registerPaneType: (_kind, def) => { definition = def; }, addPane: noop,
      allPanes: () => [], revealPane: noop, notePaneFocus: noop, addPaneMenuItem: noop, focusTerminal: noop, closePane: noop }),
    './pane-close.js': synthetic({ createPaneCloseButton: () => util.h('button', 'Close') }),
    './delivery.js': synthetic({ deliver: () => { calls.push('deliver'); throw Error('unexpected delivery'); }, composerAddons: [], openQueue: noop }),
    './manual-agents.js': synthetic({ deliverableAgents: () => [] }),
    './multisend-model.js': synthetic(multisend),
    './agent-answer-model.js': synthetic(answers),
    './agent-name.js': synthetic({ displayName: String }),
    './autonomy.js': synthetic({ autonomyLabel }),
    './bridge.js': synthetic({ openExternal: noop }),
    './link-actions.js': synthetic({ openSystem: noop }),
    './clipboard.js': synthetic({ copyText: noop }),
    './time-text.js': synthetic({ whenText }),
    './error-model.js': synthetic({ errorLine }),
    './delivery-model.js': synthetic({ textSize, TEXT_MAX, UNKNOWN_DELIVERY_MESSAGE }),
    './code-context.js': synthetic({ preparePins: noop, prepareCodeContext: noop, pinnedCodeContexts: noop, codeContextFor: noop, finishCodeContext: noop }),
    './code-context-model.js': synthetic({ joinCodeContexts: noop }),
    './markdown-model.js': synthetic(markdown),
    './highlight-model.js': synthetic(highlight),
    './table-model.js': synthetic({ safeTSVCell: (v) => String(v ?? '') }),
    './chat-code-model.js': synthetic({
      isDiffLanguage: () => false,
      isMermaidLanguage: () => false,
      parseDiffLines: () => [],
      resolveTableColumnAlignments: () => [],
      isBoldSummaryRow: () => false,
    }),
    './chat-mermaid.js': synthetic({
      renderChatMermaidBlock: (t) => util.h('div.sv-mermaid', t),
      openCodeZoomModal: () => {},
    }),
    './chat-math.js': synthetic({
      renderMathBlockNode: (t) => util.h('div.sv-math-block', t),
      renderMathInlineNode: (t) => util.h('span.sv-math-inline', t),
      tryRenderFencedMathBlock: () => null,
    }),
    './page-key.js': synthetic({ mediaURL: (u) => u, retryImageWithMediaKey: () => {} }),
  };
  async function load(file) {
    const source = await readFile(new URL('../../js/' + file, import.meta.url), 'utf8');
    const module = new SourceTextModule(source, { context, identifier: file });
    await module.link(dep => { assert.ok(modules[dep], 'declared fixture dependency: ' + dep); return modules[dep]; });
    await module.evaluate();
    return module;
  }
  modules['./consult-model.js'] = await load('consult-model.js');
  const renderer = await load('file-markdown.js');
  modules['./file-markdown.js'] = synthetic({ renderFileMarkdown: (...args) => { parses++; return renderer.namespace.renderFileMarkdown(...args); } });
  await load('consult.js');
  const pane = definition.create({ id: app.wsId }, app.ui.ctx);
  pane.el.offsetParent = hidden ? null : {};
  // Count mutations to the retained pane, separately from building disposable
  // candidate nodes. The production morph still performs every reconciliation.
  for (const [method, metric] of [['insertBefore', 'insertions'], ['remove', 'removals'], ['replaceChildren', 'replacements']]) {
    const original = f.Element.prototype[method];
    f.Element.prototype[method] = function (...args) {
      if (pane.el.contains(this)) projection[metric]++;
      return original.apply(this, args);
    };
  }
  const clock = {
    async advance(ms) {
      await flush();
      const end = now + ms;
      for (let turns = 0; ; turns++) {
        const next = [...timers].filter(([, timer]) => timer.at <= end).sort((a, b) => a[1].at - b[1].at || a[0] - b[0])[0];
        if (!next) break;
        assert.ok(turns < 1000, 'bounded virtual-time work');
        const [id, timer] = next; now = timer.at; timers.delete(id); timer.fn(); await flush();
      }
      now = end;
    },
  };
  function visibility(mode, visible) {
    if (mode === 'page') {
      context.document.hidden = !visible;
      context.document.visibilityState = visible ? 'visible' : 'hidden';
      context.document.dispatchEvent({ type: 'visibilitychange' });
    } else {
      if (mode === 'detached') pane.el.isConnected = visible;
      else pane.el.offsetParent = visible ? {} : null;
      for (const observer of observers) observer.callback([{ target: pane.el, isIntersecting: visible }]);
    }
    pane.refit();
  }
  const counts = () => ({ reads: calls.filter(c => c === 'answer').length, nodes, parses, ...projection, timers: timers.size });
  t.after(async () => {
    pane.dispose(); await clock.advance(30000);
    assert.equal(timers.size, 0, 'all pane timers are reaped');
    assert.equal(listeners.size, 0, 'all pane page listeners are removed');
    assert.equal(observers.size, 0, 'all pane observers are disconnected');
    assert.equal(calls.filter(c => c === 'deliver').length, 0, 'reopening never resends');
  });
  await clock.advance(0);
  return { ...f, pane, clock, visibility, counts, calls, answer, record: () => record, observers, listeners };
}

for (const mode of ['pane', 'page', 'detached']) test(`${mode}: retained hidden consult has no reads, parsing or DOM work`, async t => {
  const f = await fixture(t);
  await f.clock.advance(2000);
  assert.equal(f.counts().reads, 3, 'visible pending replies keep their one-second cadence');
  f.visibility(mode, false);
  const before = f.counts();
  for (let n = 0; n < 12; n++) { f.util.bus.emit('agents'); await f.clock.advance(0); }
  await f.clock.advance(30000);
  const after = f.counts(), delta = Object.fromEntries(['reads', 'parses', 'nodes'].map(k => [k, after[k] - before[k]]));
  t.diagnostic(JSON.stringify({ mode, events: 12, seconds: 30, ...delta, timers: after.timers }));
  assert.deepEqual(delta, { reads: 0, parses: 0, nodes: 0 });
  assert.equal(after.timers, 0);
  f.visibility(mode, true); f.pane.ensureOpen(); f.pane.refit();
  await f.clock.advance(0);
  assert.equal(f.counts().reads - after.reads, 1, 'reveal and layout notifications coalesce into one fresh read');
  await f.clock.advance(2000);
  assert.equal(f.counts().reads - after.reads, 3, 'visible cadence resumes');
});

test('a restored hidden consult defers projection and starts one collector on reveal', async t => {
  const f = await fixture(t, { hidden: true });
  await f.clock.advance(30000);
  assert.equal(f.calls.filter(c => c === 'consults').length, 1, 'the initial record read is retained');
  assert.equal(f.counts().reads, 0); assert.equal(f.counts().parses, 0); assert.equal(f.counts().timers, 0);
  f.visibility('pane', true); f.pane.ensureOpen();
  await f.clock.advance(0);
  assert.equal(f.counts().reads, 1);
  assert.match(f.pane.el.textContent, /Existing answer/);
});

test('an in-flight answer can settle hidden without projection or another cycle', async t => {
  const f = await fixture(t), pending = deferred();
  f.state.answer = () => pending.promise;
  f.util.bus.emit('agents'); await f.clock.advance(0);
  f.visibility('pane', false);
  const before = f.counts();
  f.app.agents.set('b', { run: 'b', state: 'done' });
  pending.resolve({ ...f.answer(), final: true, text: '# Newly collected answer' });
  await flush(); await f.clock.advance(30000);
  const after = f.counts();
  t.diagnostic(JSON.stringify({ hiddenFlight: true, reads: after.reads - before.reads, parses: after.parses - before.parses, nodes: after.nodes - before.nodes, timers: after.timers }));
  assert.equal(f.record().targets[1].replies[0].status, 'answered', 'an already-started collection still persists its answer');
  assert.deepEqual(after, { ...before, timers: 0 });
  f.visibility('pane', true); f.pane.ensureOpen(); await f.clock.advance(0);
  assert.match(f.pane.el.textContent, /Newly collected answer/);
  assert.equal(f.counts().reads, after.reads, 'completed replies need no more polling');
});

test('repeated visible events share the in-flight collector; dispose retires its resources', async t => {
  const f = await fixture(t), pending = deferred();
  f.state.answer = () => pending.promise;
  f.util.bus.emit('agents'); await f.clock.advance(0);
  const before = f.counts();
  for (let n = 0; n < 12; n++) { f.util.bus.emit('agents'); f.pane.ensureOpen(); f.pane.refit(); await f.clock.advance(0); }
  assert.equal(f.counts().reads, before.reads, 'at most one collector reads at a time');
  f.pane.dispose();
  pending.resolve(f.answer()); await flush(); await f.clock.advance(30000);
  assert.deepEqual(f.counts(), { ...before, timers: 0 });
  f.util.bus.emit('agents'); f.visibility('page', false); f.visibility('page', true);
  await f.clock.advance(30000);
  assert.deepEqual(f.counts(), { ...before, timers: 0 });
});

test('a CSS-only hide retires the scheduled callback without another read', async t => {
  const f = await fixture(t), before = f.counts();
  f.pane.el.offsetParent = null; // no observer, refit or page event
  await f.clock.advance(30000);
  assert.deepEqual(f.counts(), { ...before, timers: 0 });
  f.pane.el.offsetParent = {}; f.pane.ensureOpen();
  await f.clock.advance(0);
  assert.equal(f.counts().reads, before.reads + 1);
});

test('a failed read pauses hidden and retries once when the pane returns', async t => {
  const f = await fixture(t);
  f.state.answer = () => { throw Error('private offline failure'); };
  f.util.bus.emit('agents'); await f.clock.advance(0);
  const before = f.counts();
  f.visibility('page', false); await f.clock.advance(30000);
  assert.deepEqual(f.counts(), { ...before, timers: 0 });
  f.state.answer = null;
  f.visibility('page', true); f.pane.ensureOpen(); f.pane.refit(); await f.clock.advance(0);
  assert.equal(f.counts().reads, before.reads + 1);
  assert.equal(f.calls.filter(c => c === 'patch').length, 0, 'pausing does not accumulate failures or mark a reply failed');
  assert.match(f.pane.el.textContent, /等待回答/);
});

for (const complete of [true, false]) test(`after a long hide, ${complete ? 'a ready answer is collected' : 'an unanswered reply still times out'}`, async t => {
  const f = await fixture(t), before = f.counts().reads;
  f.visibility('pane', false);
  await f.clock.advance(11 * 60000);
  if (complete) {
    f.app.agents.set('b', { run: 'b', state: 'done' });
    f.state.answer = () => ({ ...f.answer(), final: true, text: '# Finished while hidden' });
  }
  f.visibility('pane', true); await f.clock.advance(0);
  assert.equal(f.record().targets[1].replies[0].status, complete ? 'answered' : 'timeout');
  assert.equal(f.counts().reads - before, 1, 'check the native answer once before deciding the saved reply timed out');
  assert.equal(f.counts().timers, 0);
});

test('after a long hide, a failed native read keeps the timeout bound', async t => {
  const f = await fixture(t), before = f.counts().reads;
  f.visibility('pane', false); await f.clock.advance(11 * 60000);
  f.state.answer = () => { throw Error('private offline failure'); };
  f.visibility('pane', true); await f.clock.advance(0);
  assert.equal(f.record().targets[1].replies[0].status, 'timeout');
  assert.equal(f.counts().reads - before, 1);
  assert.equal(f.counts().timers, 0, 'an expired reply does not start another retry cycle');
});

test('an expired ready answer retries a failed save without writing timeout over it', async t => {
  const f = await fixture(t), patches = [];
  f.visibility('pane', false); await f.clock.advance(11 * 60000);
  f.app.agents.set('b', { run: 'b', state: 'done' });
  f.state.answer = () => ({ ...f.answer(), final: true, text: '# Finished while hidden' });
  f.state.patch = patch => { patches.push(patch.status); throw Error('private save failure'); };
  f.visibility('pane', true); await f.clock.advance(0);
  assert.deepEqual(patches, ['answered']);
  assert.equal(f.record().targets[1].replies[0].status, 'waiting');
  f.state.patch = null; await f.clock.advance(1000);
  assert.equal(f.record().targets[1].replies[0].status, 'answered');
  assert.equal(f.counts().timers, 0);
});

test('visible consult unchanged polls keep collecting without rebuilding the projection', async t => {
  const f = await fixture(t), before = f.counts();
  const record = f.pane.el.querySelector('.consult-record');
  await f.clock.advance(30000);
  const after = f.counts();
  const delta = Object.fromEntries(['reads', 'parses', 'nodes', 'morphs', 'insertions', 'removals', 'replacements'].map(k => [k, after[k] - before[k]]));
  t.diagnostic(JSON.stringify({ scenario: 'visible-unchanged', seconds: 30, ...delta, writes: f.calls.filter(c => c === 'patch').length, timers: after.timers }));
  assert.equal(delta.reads, 30, 'collection keeps the existing one-second cadence');
  assert.equal(f.calls.filter(c => c === 'patch').length, 0, 'identical waiting replies do not write');
  assert.equal(after.timers, 1);
  assert.equal(f.pane.el.querySelector('.consult-record'), record);
  assert.deepEqual(Object.fromEntries(Object.entries(delta).filter(([k]) => k !== 'reads')),
    { parses: 0, nodes: 0, morphs: 0, insertions: 0, removals: 0, replacements: 0 });
});

test('visible consult agent metadata changes still project before idle polling resumes', async t => {
  const f = await fixture(t);
  f.app.agents.set('b', { run: 'b', state: 'working', profile: 'Claude', terminal: 'term-b' });
  f.util.bus.emit('agents'); await f.clock.advance(0);
  const column = f.pane.el.querySelectorAll('.consult-column').find(el => el.dataset.run === 'b');
  assert.match(column.querySelector('.consult-agent').textContent, /Claude/);
  assert.match(column.textContent, /打开 Agent/);
  const before = f.counts();
  await f.clock.advance(2000);
  assert.equal(f.counts().reads - before.reads, 2);
  assert.equal(f.counts().parses, before.parses, 'later unchanged polls do not rebuild the updated view');
});

test('visible consult failed reads render an error and manual retry collects the answer', async t => {
  const f = await fixture(t);
  f.state.answer = () => { throw Error('visible native read unavailable'); };
  f.util.bus.emit('agents'); await f.clock.advance(2000);
  assert.equal(f.record().targets[1].replies[0].status, 'error');
  assert.match(f.pane.el.textContent, /读取回答失败：visible native read unavailable/);
  assert.equal(f.pane.el.querySelector('.consult-refresh').disabled, false);
  f.app.agents.set('b', { run: 'b', state: 'done' });
  f.state.answer = () => ({ ...f.answer(), final: true, text: '# Answer after manual retry' });
  await f.dispatch(f.pane.el.querySelector('.consult-retry-read'), 'click'); await f.clock.advance(0);
  assert.equal(f.record().targets[1].replies[0].status, 'answered');
  assert.match(f.pane.el.textContent, /Answer after manual retry/);
  assert.equal(f.pane.el.querySelector('.consult-refresh').disabled, false);
  assert.equal(f.counts().timers, 0);
});

test('visible consult a failed answer save retries and restores the refresh action', async t => {
  const f = await fixture(t), patches = [];
  f.app.agents.set('b', { run: 'b', state: 'done' });
  f.state.answer = () => ({ ...f.answer(), final: true, text: '# Answer after save retry' });
  f.state.patch = patch => { patches.push(patch.status); throw Error('visible durable save unavailable'); };
  f.util.bus.emit('agents'); await f.clock.advance(0);
  assert.deepEqual(patches, ['answered']);
  assert.equal(f.record().targets[1].replies[0].status, 'waiting');
  assert.match(f.pane.el.textContent, /会诊记录保存失败：visible durable save unavailable/);
  assert.equal(f.pane.el.querySelector('.consult-refresh').disabled, false);
  f.state.patch = null; await f.clock.advance(1000);
  assert.equal(f.record().targets[1].replies[0].status, 'answered');
  assert.match(f.pane.el.textContent, /Answer after save retry/);
  assert.equal(f.pane.el.querySelector('.consult-refresh').disabled, false);
  assert.equal(f.counts().timers, 0);
});

test('visible consult form drafts and explicit record refresh remain interactive', async t => {
  const f = await fixture(t);
  await f.dispatch(f.pane.el.querySelector('.consult-new'), 'click');
  const input = f.pane.el.querySelector('.consult-question');
  input.value = 'Keep this draft'; await f.dispatch(input, 'input');
  const before = f.counts().reads;
  f.util.bus.emit('agents'); f.pane.ensureOpen(); f.pane.refit(); await f.clock.advance(3000);
  assert.equal(f.counts().reads, before, 'new form keeps collection paused');
  assert.equal(f.pane.el.querySelector('.consult-question').value, 'Keep this draft');
  f.record().question = 'Refreshed persisted question';
  await f.dispatch(f.pane.el.querySelector('.consult-refresh'), 'click'); await f.clock.advance(0);
  assert.equal(f.pane.el.querySelector('.consult-question').value, 'Keep this draft');
  f.pane.selectRecord('consult-1'); await f.clock.advance(0);
  assert.equal(f.pane.el.querySelector('.consult-question'), null);
  assert.match(f.pane.el.textContent, /Refreshed persisted question/);
  assert.equal(f.counts().reads, before + 1, 'selecting the record resumes one collector');
});

test('unchanged consult answers skip renderFileMarkdown across agent updates, follow-up toggle, sibling settlement, and follow-up promotion', async t => {
  const f = await fixture(t);
  // Initial render parsed column A's existing answer once.
  assert.equal(f.counts().parses, 1);
  const colA = () => f.pane.el.querySelectorAll('.consult-column').find(el => el.dataset.run === 'a');
  const colB = () => f.pane.el.querySelectorAll('.consult-column').find(el => el.dataset.run === 'b');
  const answerAEl = colA().querySelector('.consult-answer');
  const markdownAEl = colA().querySelector('.consult-markdown');

  // 1. bus.emit('agents') with metadata change re-renders without re-parsing column A.
  f.app.agents.set('a', { run: 'a', state: 'done', profile: 'Claude', terminal: 'term-a' });
  f.util.bus.emit('agents'); await f.clock.advance(0);
  assert.equal(f.counts().parses, 1, 'agent metadata update incurs 0 extra parses for unchanged answer');
  assert.equal(colA().querySelector('.consult-answer'), answerAEl);
  assert.equal(colA().querySelector('.consult-markdown'), markdownAEl);

  // 2. Opening and closing the follow-up form on column A incurs 0 extra parses.
  await f.dispatch(colA().querySelector('.consult-follow'), 'click');
  assert.ok(colA().querySelector('.consult-follow-input'), 'follow-up form opens');
  assert.equal(f.counts().parses, 1, 'opening follow-up form incurs 0 extra parses');
  await f.dispatch(colA().querySelector('.consult-follow'), 'click');
  assert.equal(colA().querySelector('.consult-follow-input'), null, 'follow-up form closes');
  assert.equal(f.counts().parses, 1, 'closing follow-up form incurs 0 extra parses');

  // 3. Column B error -> manual retry (waiting) -> settlement (answered) updates B in place
  //    while leaving unchanged column A at 0 extra parses throughout.
  f.state.answer = () => { throw Error('read fail'); };
  f.util.bus.emit('agents'); await f.clock.advance(2000);
  assert.equal(f.counts().parses, 1, 'sibling error transition incurs 0 extra parses');
  assert.match(colB().querySelector('.consult-error').textContent, /读取回答失败：read fail/);
  assert.equal(colA().querySelector('.consult-markdown'), markdownAEl);

  f.state.answer = null;
  await f.dispatch(colB().querySelector('.consult-retry-read'), 'click'); await f.clock.advance(0);
  assert.equal(f.counts().parses, 1, 'sibling waiting transition incurs 0 extra parses');
  assert.match(colB().querySelector('.consult-waiting').textContent, /等待回答/);
  assert.equal(colA().querySelector('.consult-markdown'), markdownAEl);

  f.app.agents.set('b', { run: 'b', state: 'done' });
  f.state.answer = () => ({ ...f.answer(), final: true, text: '# Sibling B answer\n\nDetails.' });
  f.util.bus.emit('agents'); await f.clock.advance(0);
  assert.equal(f.counts().parses, 2, 'sibling settlement parses only the newly answered column');
  assert.match(colB().textContent, /Sibling B answer/);
  assert.equal(colA().querySelector('.consult-markdown'), markdownAEl);

  // 4. Follow-up promotion moves A's original reply into .consult-previous and renders both accurately.
  const created = f.record().created;
  f.state.answer = () => ({ turn: 1, turns: 1, final: false, text: '',
    prompt: { nativeId: 'prompt-a-2', text: '【只读会诊 consult-1/reply-a-2】' } });
  f.record().targets[0].replies.push({
    id: 'reply-a-2', question: '请展开依据', status: 'waiting', prompt: 'prompt-a-2', created, updated: created,
  });
  await f.dispatch(f.pane.el.querySelector('.consult-refresh'), 'click'); await f.clock.advance(0);
  const prevBox = colA().querySelector('.consult-previous');
  assert.ok(prevBox, 'previous reply is promoted into .consult-previous');
  assert.match(prevBox.textContent, /第 1 次回答/);
  assert.match(prevBox.textContent, /Existing answer/);
  assert.match(colA().textContent, /最新回答/);
  assert.match(colA().textContent, /等待回答/);
  assert.match(colB().textContent, /Sibling B answer/);
  const parsesAfterPromo = f.counts().parses;

  // 5. Subsequent re-render keeps both .consult-previous and column B memoized (0 extra parses),
  //    and settling A's follow-up parses only the new follow-up reply (+1 parse).
  f.app.agents.set('a', { run: 'a', state: 'working', profile: 'Claude', terminal: 'term-a' });
  f.util.bus.emit('agents'); await f.clock.advance(0);
  assert.equal(f.counts().parses, parsesAfterPromo, 'memoized answers in .consult-previous and sibling columns incur 0 extra parses');

  f.app.agents.set('a', { run: 'a', state: 'done', profile: 'Claude', terminal: 'term-a' });
  f.state.answer = () => ({ turn: 2, turns: 2, final: true, text: '# Follow-up answer',
    prompt: { nativeId: 'prompt-a-2', text: '【只读会诊 consult-1/reply-a-2】' } });
  f.util.bus.emit('agents'); await f.clock.advance(0);
  assert.equal(f.counts().parses, parsesAfterPromo + 1, 'settling follow-up parses only the new reply');
  assert.match(colA().textContent, /Follow-up answer/);
  assert.match(colA().querySelector('.consult-previous').textContent, /Existing answer/);
});
