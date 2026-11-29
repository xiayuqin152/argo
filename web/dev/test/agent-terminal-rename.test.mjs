import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { fixture, installClock, tick } from './support/agents-combination-review-fixture.mjs';

const terminalSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const agentSource = fs.readFileSync(new URL('../../js/agents.js', import.meta.url), 'utf8');
const start = terminalSource.indexOf('async function commitRename(p,');
const end = terminalSource.indexOf('\nfunction rename(p)', start);
assert.ok(start >= 0 && end > start, 'real terminal commitRename source is isolated');
// The parent revision has no callback registration. Keeping that snippet empty
// lets the same behavior assertions reproduce its direct API/cache writes.
const hook = terminalSource.match(/^let agentRename = null;\nexport const setAgentRename = .*$/m)?.[0] || '';
const registration = agentSource.match(/^setAgentRename\(.*$/m)?.[0] || '';
const request = (f, index = 0) => f.requests.filter(r => r.type === 'rename')[index];

function terminalEntry(f, next, { refocus = false, agent = true, summary = f.p.agent } = {}) {
  const c = f.context, paints = [], focuses = [], plainCalls = [];
  const p = {
    id: 'terminal', kind: 'terminal', key: 'terminal:terminal', hostID: 'host', ws: 'workspace',
    info: { title: 'shell title', remote: 'previous remote', remoteEnded: true, agent: agent ? { ...summary } : null },
    get agent() { return this.info.agent || null; },
    update() { paints.push('pane'); },
  };
  // Run TerminalPane.card as well: terminal.info.agent is a detached summary,
  // while the shared feed may already have published a newer card.
  const card = terminalSource.match(/^  card\(\) \{.*$/m)?.[0];
  assert.ok(card);
  const editor = { id: p.id, key: p.key, pane: p, original: agent ? f.p.agent.title : p.info.title, value: next, saving: false, error: null };
  Object.assign(c, {
    tabsEl: null, renderTabs: () => paints.push('tabs'), focusTabEl: (...args) => focuses.push(args), tabIdOf: pane => pane.id,
    renaming: editor,
  });
  if (!agent) {
    c.app.terms = new Map([[p.id, p.info]]);
    Object.assign(c, { panes: new Map([[p.key, p]]), termKey: id => `terminal:${id}`, floating: null, isFloating: () => false });
  }
  if (!agent) c.apiFor = hostID => ({
    renameTerminal: async (id, title) => { plainCalls.push({ hostID, id, title }); return { title, pinned: !!title, remote: undefined, remoteEnded: undefined }; },
  });
  vm.runInNewContext([
    hook.replace(/^export /gm, ''), registration,
    `globalThis.terminalCard = (class { ${card} }).prototype.card;`,
    terminalSource.slice(terminalSource.indexOf('export function applyTerminalTitle('), terminalSource.indexOf('\n}', terminalSource.indexOf('export function applyTerminalTitle(')) + 2).replace(/^export /, ''),
    terminalSource.slice(start, end),
    'globalThis.runTerminalRename = commitRename;',
  ].join('\n'), c);
  p.card = c.terminalCard;
  const pending = c.runTerminalRename(p, { refocus });
  return { p, pending, editor, paints, focuses, plainCalls };
}

async function dialogEntry(f, next, body = false) {
  const pending = body ? f.renameFromPane() : f.context.renameAgentDialog(f.p.agent);
  await tick(); f.prompt.resolve(next); await tick();
  return { pending };
}

test('a newer sidebar clear wins over an older main-terminal rename', async () => {
  const f = installClock(fixture()); f.render();
  const first = terminalEntry(f, 'older terminal title');
  const { pending: second } = await dialogEntry(f, '');
  request(f, 1).resolve({ title: 'old title' }); await second;
  const publications = f.publications.length;
  request(f).resolve({ title: 'older terminal title' }); await first.pending;
  assert.equal(f.p.agent.title, 'old title');
  assert.equal(f.publications.length, publications, 'the obsolete receipt publishes no cache change');
});

test('a newer main-terminal clear wins over an older pane-body rename', async () => {
  const f = installClock(fixture()); f.render();
  const { pending: first } = await dialogEntry(f, 'older body title', true);
  const second = terminalEntry(f, '');
  request(f, 1).resolve({ title: 'old title' }); await second.pending;
  const publications = f.publications.length;
  request(f).resolve({ title: 'older body title' }); await first;
  assert.equal(f.p.agent.title, 'old title');
  assert.equal(f.publications.length, publications); assert.equal(f.notices.length, 0);
});

for (const change of ['host', 'workspace']) test(`main-terminal receipt updates its original cache after ${change} navigation`, async () => {
  const f = installClock(fixture()); f.render();
  const original = f.p.agent, first = terminalEntry(f, 'original-scope title', { refocus: true });
  if (change === 'host') f.setHost('host-two');
  f.context.app.wsId = 'workspace-two';
  const other = { ...original, hostID: change === 'host' ? 'host-two' : 'host', ws: 'workspace-two', title: 'other scope title' };
  f.putCard(other);
  f.context.renaming = null; // renderTabs retires the old editor on navigation
  assert.equal(request(f).hostID, 'host');
  request(f).resolve({ title: 'original-scope title' }); await first.pending;
  assert.equal(other.title, 'other scope title'); assert.equal(original.title, 'original-scope title');
  assert.equal(f.context.app.agentsByWs.bound('host').get('workspace')[0], original);
  assert.equal(f.p.agent, other); assert.equal(first.paints.length, 0); assert.equal(first.focuses.length, 0);
  assert.deepEqual(f.publications.map(([event]) => event), ['agents-host']);
});

for (const state of ['refreshed', 'newer manual title', 'removed']) test(`main-terminal rename respects the ${state} card from the real feed`, async () => {
  const f = installClock(fixture()); f.render();
  const original = f.p.agent, first = terminalEntry(f, 'new title');
  const reading = f.refresh('workspace', new Set(['run']));
  f.requests.find(r => r.type === 'agents').resolve(state === 'removed' ? [] : [{
    ...original, activity: 'fresh activity', title: state === 'newer manual title' ? 'newer title' : original.title,
  }]);
  await reading;
  const current = f.context.app.agents.get('run'), publications = f.publications.length;
  request(f).resolve({ title: 'new title' }); await first.pending;
  assert.equal(original.title, 'old title'); assert.equal(first.p.agent.title, 'old title');
  if (state === 'removed') {
    assert.equal(current, undefined); assert.equal(f.p.agent, null);
    assert.equal(f.context.app.agentsByWs.bound('host').get('workspace').length, 0);
  } else {
    assert.equal(f.p.agent, current); assert.equal(current.activity, 'fresh activity');
    assert.equal(current.title, state === 'refreshed' ? 'new title' : 'newer title');
  }
  assert.equal(f.publications.length - publications, state === 'refreshed' ? 1 : 0);
});

test('main-terminal rename captures its visible current card when info.agent is stale and unscoped', async () => {
  const f = installClock(fixture()); f.render();
  const current = { ...f.p.agent, title: 'current title', activity: 'fresh activity' };
  f.putCard(current);
  const first = terminalEntry(f, 'next title', { summary: { run: 'run', title: 'detached title' } });
  assert.equal(request(f).hostID, 'host'); assert.equal(request(f).run, 'run');
  request(f).resolve({ title: 'next title' }); await first.pending;
  assert.equal(current.title, 'next title'); assert.equal(current.activity, 'fresh activity');
  assert.equal(first.p.agent.title, 'detached title'); assert.equal(first.p.card(), current);
});

test('main-terminal receipt never follows an info.agent run replacement', async () => {
  const f = installClock(fixture()); f.render();
  const original = f.p.agent, first = terminalEntry(f, 'original title');
  const other = { ...original, run: 'run-two', title: 'other title' };
  f.context.app.agents.set(other.run, other);
  f.context.app.agentsByWs.bound('host').set('workspace', [original, other]);
  first.p.info.agent = other;
  request(f).resolve({ title: 'original title' }); await first.pending;
  assert.equal(original.title, 'original title'); assert.equal(other.title, 'other title');
  assert.equal(first.p.agent, other);
});

test('ordinary terminal rename retains its API, resolved title, current metadata and explicit focus owner', async () => {
  const f = installClock(fixture()); f.render();
  const owner = f.document.activeElement, first = terminalEntry(f, '  shell next  ', { agent: false, refocus: true });
  assert.equal(await first.pending, true);
  assert.deepEqual(first.plainCalls, [{ hostID: 'host', id: 'terminal', title: 'shell next' }]);
  assert.equal(first.p.info.title, 'shell next'); assert.equal(first.p.info.pinned, true);
  assert.equal(first.p.info.remote, 'previous remote'); assert.equal(first.p.info.remoteEnded, true);
  assert.deepEqual(first.paints, ['pane', 'tabs', 'tabs']);
  assert.equal(first.focuses.length, 1); assert.equal(first.focuses[0][1], owner);
  assert.equal(f.p.agent.title, 'old title'); assert.equal(f.context.renaming, null);
  assert.deepEqual(f.publications.map(([event]) => event), ['terminal-title']);
});

test('a failed main-terminal Agent rename keeps the editor draft and retry state', async () => {
  const f = installClock(fixture()); f.render();
  const first = terminalEntry(f, 'retry draft', { refocus: true });
  assert.equal(first.editor.saving, true);
  request(f).reject(Error('controlled refusal'));
  assert.equal(await first.pending, false);
  assert.equal(f.context.renaming, first.editor); assert.equal(first.editor.value, 'retry draft');
  assert.equal(first.editor.original, 'old title'); assert.equal(first.editor.error, 'controlled refusal');
  assert.equal(first.editor.saving, false); assert.equal(first.editor.focusPending, true);
  assert.equal(f.p.agent.title, 'old title'); assert.equal(f.publications.length, 0);
  assert.equal(first.focuses.length, 0); assert.equal(f.notices[0][0], '重命名失败：');
});
