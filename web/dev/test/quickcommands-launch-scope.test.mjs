import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/quickcommands-model.js';
import { extractVars } from '../../js/recipe-model.js';

// Production selection, newAgent and API request/preflight; only the catalog,
// final HTTP transport and pane/UI surface are in memory. No network or CLI.
globalThis.window = { addEventListener() {} };
globalThis.document = { addEventListener() {}, visibilityState: 'visible' };
globalThis.fetch = () => assert.fail('offline launch fixture cannot access a network');
const { createApi, ApiError } = await import('../../js/api.js');
const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
function section(file, start, end) {
  const source = read(file), a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `production section: ${start}`);
  return source.slice(a, b).replaceAll('export ', '');
}
function gate() {
  let enter, release;
  const entered = new Promise(resolve => { enter = resolve; });
  const promise = new Promise(resolve => { release = resolve; });
  return { entered, promise, enter, release };
}
const item = { id: 'launch-fixture', name: 'offline launch', kind: 'agent', cli: 'fixture-cli', prompt: '原始 prompt\n中文 "quote"', cwd: { kind: 'project' } };
function fixture({ healthWait = false, receiptWait = false, engine = 'codex', responseStatus = 200 } = {}) {
  let host = 'self';
  const app = { wsId: 'w1', ws: { id: 'w1', projectId: 'p1', path: '/fixture 原目录' },
    projects: [{ id: 'p1', path: '/fixture 原目录' }], ui: { ctx: 'root:/fixture 原目录' } };
  const profiles = gate(), health = gate(), receipt = gate();
  const requests = [], posts = [], tabs = [], events = [], errors = [], recent = [], pending = [];
  const listeners = new Map();
  const bus = {
    on(name, fn) { if (!listeners.has(name)) listeners.set(name, []); listeners.get(name).push(fn); },
    emit(name, value) { events.push({ name, value }); for (const fn of listeners.get(name) || []) fn(value); },
  };
  const api = createApi({ hostID: 'self', async fetch(path, init) {
    requests.push({ path, method: init.method });
    if (path === '/api/agents/profiles') {
      profiles.enter(); await profiles.promise;
      return new Response(JSON.stringify([{ name: 'fixture-cli', engine }]), { status: 200 });
    }
    if (path === '/api/health') {
      health.enter(); if (healthWait) await health.promise;
      return new Response(JSON.stringify({ capabilities: ['agents.await-viewer'] }), { status: 200 });
    }
    assert.equal(path, '/api/agents');
    assert.equal(init.method, 'POST');
    posts.push(JSON.parse(init.body));
    receipt.enter(); if (receiptWait) await receipt.promise;
    return new Response(JSON.stringify(responseStatus === 200 ? { id: 'created-agent' } : { code: 'fixture_refusal', error: 'fixture permission refusal' }), { status: responseStatus });
  } });
  const store = { get: (_key, fallback) => fallback, set: (key, value) => recent.push({ key, value }), reject() {} };
  const term = { focusedPane: () => null, setBlockRerun() {} };
  const context = vm.createContext({ app, bus, term, M, extractVars, ApiError,
    activeHostID: () => host, apiFor: hostID => { assert.equal(hostID, 'self'); return api; },
    cur: () => app.ui.ctx, defaultRoot: () => app.ws.path, cachedProfiles: () => null,
    refreshProfiles: hostID => { assert.equal(hostID, 'self'); return api.profiles(); },
    useCLI() {}, size: () => ({ cols: 120, rows: 40 }), store, SEEN: 'fixture-seen', showPermNote: () => false,
    addTab: (info, ctx) => { tabs.push({ info, ctx }); return info; },
    addTabColumn: (info, ctx, tab) => { tabs.push({ info, ctx, tab }); return info; },
    toastError: (...args) => errors.push(args), failureContext: value => value,
    toast: (...args) => errors.push(args), taskBrief: () => null, briefPrompt: (_brief, prompt) => prompt,
  });
  vm.runInContext([
    section('state.js', 'export const focusRef =', '// A workspace row'),
    section('quickcommands.js', 'let scopeGeneration =', 'export function invalidateQuickCommands'),
  ].join('\n'), context);
  term.newAgent = vm.runInContext(section('terminals.js', 'export async function newAgent(', '// v1.3: the new pane') + '\nnewAgent', context);
  const runQuickCommand = vm.runInContext([
    section('quickcommands.js', 'let recent = null;', '// FT32-04'),
    section('quickcommands.js', 'function focusedTerminal()', '// ---------- command palette entry ----------'),
    'runQuickCommand',
  ].join('\n'), context);
  const keep = promise => { pending.push(promise); return promise; };
  return { app, profiles, health, receipt, requests, posts, tabs, errors, recent,
    start: () => keep(runQuickCommand(item)),
    direct: options => keep(term.newAgent(item.cli, app.ws.path, options)),
    navigate(axis, back = false) {
      if (axis === 'host') host = back ? 'self' : 'host-b';
      else if (axis === 'workspace') app.wsId = back ? 'w1' : 'w2';
      else app.ui.ctx = back ? 'root:/fixture 原目录' : 'root:/other';
      bus.emit(axis);
    },
    async close() {
      profiles.release(); health.release(); receipt.release();
      await Promise.allSettled(pending);
      assert.equal(events.filter(e => e.name === 'agent-request' && e.value.active).length,
        events.filter(e => e.name === 'agent-request' && !e.value.active).length, 'launch placeholders reaped');
    },
  };
}

for (const [axis, aba] of [['context', false], ['context', true], ['host', true], ['workspace', true]]) {
  test(`cold profiles: ${axis}${aba ? ' ABA' : ' navigation'} cancels the original selection before createAgent`, { timeout: 3000 }, async () => {
    const f = fixture();
    try {
      const pending = f.start();
      await f.profiles.entered;
      f.navigate(axis); if (aba) f.navigate(axis, true);
      f.profiles.release();
      assert.equal(await pending, false);
      assert.equal(f.posts.length, 0);
      assert.equal(f.tabs.length, 0);
      assert.equal(f.recent.length, 0);
      assert.equal(f.errors.length, 0);
    } finally { await f.close(); }
  });
}

test('cold profiles: current selection creates exactly once with its original prompt/cwd/context', { timeout: 3000 }, async () => {
  const f = fixture();
  try {
    const pending = f.start();
    await f.profiles.entered;
    f.profiles.release();
    assert.equal(await pending, true);
    assert.deepEqual(f.posts, [{ ws: 'w1', cwd: '/fixture 原目录', profile: item.cli, context: 'root:/fixture 原目录',
      leader: false, afterSetup: true, cols: 120, rows: 40, prompt: item.prompt, awaitViewer: true }]);
    assert.equal(f.tabs.length, 1);
    assert.equal(f.recent.length, 1);
    assert.equal(f.errors.length, 0);
  } finally { await f.close(); }
});

test('launch dispatch: context ABA during the Codex health preflight sends zero POSTs', { timeout: 3000 }, async () => {
  const f = fixture({ healthWait: true });
  try {
    const pending = f.start();
    await f.profiles.entered; f.profiles.release();
    await f.health.entered;
    f.navigate('context'); f.navigate('context', true);
    f.health.release();
    assert.equal(await pending, false);
    assert.equal(f.posts.length, 0);
    assert.equal(f.recent.length, 0);
    assert.equal(f.errors.length, 0);
  } finally { await f.close(); }
});

test('launch dispatch: a successful POST stays consumed after same-workspace context navigation', { timeout: 3000 }, async () => {
  const f = fixture({ receiptWait: true });
  try {
    const pending = f.start();
    await f.profiles.entered; f.profiles.release();
    await f.receipt.entered;
    f.navigate('context'); f.receipt.release();
    assert.equal(await pending, true);
    assert.equal(f.posts.length, 1);
    assert.equal(f.tabs[0].ctx, 'root:/fixture 原目录');
    assert.equal(f.recent.length, 1);
  } finally { await f.close(); }
});

test('shared newAgent: explicit task context and launch options remain independent of the visible context', { timeout: 3000 }, async () => {
  const f = fixture({ engine: 'claude' });
  try {
    const options = { ctx: 'task:fixture', prompt: item.prompt, leader: true, autonomy: 'read',
      budget: { tokens: 1234 }, codexContext: { windowTokens: 8000 }, tab: 'task-tab' };
    const pending = f.direct(options);
    await f.profiles.entered;
    f.navigate('context'); f.profiles.release();
    assert.equal((await pending).id, 'created-agent');
    assert.deepEqual(f.posts, [{ ws: 'w1', cwd: '/fixture 原目录', profile: item.cli, context: options.ctx,
      leader: true, afterSetup: true, cols: 120, rows: 40, autonomy: 'read', budget: options.budget,
      prompt: item.prompt, codexContext: options.codexContext, awaitViewer: false }]);
    assert.equal(f.tabs[0].tab, 'task-tab');
    assert.equal(f.requests.some(r => r.path === '/api/health'), false);
  } finally { await f.close(); }
});

test('shared newAgent: a current permission refusal retains its error path', { timeout: 3000 }, async () => {
  const f = fixture({ responseStatus: 403 });
  try {
    const pending = f.start();
    await f.profiles.entered; f.profiles.release();
    assert.equal(await pending, false);
    assert.equal(f.posts.length, 1);
    assert.equal(f.errors.length, 1);
    assert.equal(f.errors[0][1].status, 403);
    assert.equal(f.errors[0][1].body.code, 'fixture_refusal');
    assert.equal(f.recent.length, 0);
  } finally { await f.close(); }
});
