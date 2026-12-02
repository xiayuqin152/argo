// UX-15: agent-released socket event clears this.agent immediately, restores
// fallback shell title/pin/command, and guards observeTerminal against stale responses.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const start = source.indexOf('class TerminalPane {');
const end = source.indexOf("registerPaneType('terminal'", start);
assert.ok(start >= 0 && end > start);
const paneClassSource = source.slice(start, end);

function fixture({ pinned = true, title = 'Claude Code', command = ['claude'] } = {}) {
  const events = [];
  const clearedPrefs = [];
  let tabRenders = 0;
  let broadcastApplied = 0;
  let broadcastReconciled = 0;
  let updates = 0;
  let aborted = 0;
  let holdDropped = 0;
  let railDisposed = 0;
  let socketHandlers = null;

  const panes = new Map();
  const app = { wsId: 'ws-1', terms: new Map() };
  const fakeTab = { id: 'tab-1' };

  class FakeLiveSocket {
    constructor(_pathFn, opts) {
      socketHandlers = opts;
      this.open = true;
      this.generation = 1;
    }
    close() { this.open = false; }
  }

  class FakeAgentChat {
    static clearStoredPreference(p) { clearedPrefs.push({ hostID: p.hostID, ws: p.ws, id: p.id }); }
  }

  const sandbox = {
    LiveSocket: FakeLiveSocket,
    AgentChat: FakeAgentChat,
    clientFor: () => ({}),
    terminalIoPath: (id) => `/api/terminals/${id}/io`,
    termStat: () => ({ msgs: 0, bytes: 0 }),
    hostFocused: () => true,
    isFloating: () => false,
    floating: { paint() {} },
    app, panes,
    termCtx: { bound: () => new Map([['term-1', 'root:/repo']]) },
    unmanagedSignature: (u) => JSON.stringify(u || null),
    remoteSignature: (r) => JSON.stringify(r || null),
    renderTabs: () => { tabRenders++; },
    tabOf: () => fakeTab,
    applyBroadcast: () => { broadcastApplied++; },
    reconcileBroadcast: () => { broadcastReconciled++; },
    bus: { emit: (name, data) => events.push({ name, data }) },
  };
  const Pane = vm.runInNewContext(paneClassSource + '\nTerminalPane', sandbox);
  const p = Object.create(Pane.prototype);
  Object.assign(p, {
    id: 'term-1', hostID: 'host-a', ws: 'ws-1', key: 'terminal:term-1',
    released: false, term: {},
    info: { id: 'term-1', ws: 'ws-1', alive: true, pinned, title, command, agent: { run: 'run-1', engine: 'claude' } },
    refreshing: { abort() { aborted++; } },
    inputHold: { drop() { holdDropped++; } },
    rail: { dispose() { railDisposed++; } },
    label() { return this.info.title; },
    applySetupSummary() {},
    update() { updates++; },
  });
  panes.set(p.key, p);
  app.terms.set(p.id, p.info);
  p.connect();
  assert.ok(socketHandlers?.onText, 'connect registers onText handler');

  return {
    p, app, events, clearedPrefs,
    sendText: (msg) => socketHandlers.onText(msg),
    counts: () => ({ tabRenders, broadcastApplied, broadcastReconciled, updates, aborted, holdDropped, railDisposed }),
  };
}

test('UX-15: agent-released socket event clears agent, projected manifest pin, inputHold, rail, and notifies UI immediately', () => {
  const f = fixture({ pinned: true, title: 'Claude Code', command: ['claude'] });
  f.sendText({ type: 'agent-released', id: 'term-1', title: 'zsh', pinned: false, command: ['/bin/zsh', '-l'] });

  assert.equal(f.p.agentReleased, true);
  assert.equal(f.p.agent, null);
  assert.equal(f.p.info.agent, undefined);
  assert.equal(f.p.info.pinned, false, 'explicit pinned:false clears projected manifest pin');
  assert.equal(f.p.info.title, 'zsh');
  assert.deepEqual(f.p.info.command, ['/bin/zsh', '-l']);
  assert.equal(f.p.refreshing, null);
  assert.equal(f.p.rail, null);
  assert.equal(f.app.terms.get('term-1').agent, undefined);
  assert.deepEqual(f.clearedPrefs, [{ hostID: 'host-a', ws: 'ws-1', id: 'term-1' }]);
  assert.deepEqual(f.counts(), {
    tabRenders: 1, broadcastApplied: 1, broadcastReconciled: 1, updates: 1,
    aborted: 1, holdDropped: 1, railDisposed: 1,
  });
  assert.deepEqual(f.events, [{ name: 'terminals-changed', data: undefined }]);
});

test('UX-15: user-pinned PTY title stays pinned when agent-released carries pinned:true', () => {
  const f = fixture({ pinned: true, title: 'My Shell', command: ['claude'] });
  f.sendText({ type: 'agent-released', id: 'term-1', title: 'My Shell', pinned: true, command: ['/bin/zsh'] });
  assert.equal(f.p.info.pinned, true);
  assert.equal(f.p.info.title, 'My Shell');
  assert.deepEqual(f.p.info.command, ['/bin/zsh']);
});

test('UX-15: stale in-flight observeTerminal with t.agent is ignored after agent-released while newer plain/unmanaged snapshots apply', () => {
  const f = fixture();
  f.sendText({ type: 'agent-released', id: 'term-1', title: 'zsh', pinned: false, command: ['/bin/zsh'] });
  const beforeCounts = f.counts();

  // Stale in-flight /api/terminals response still carries old agent metadata -> must be ignored!
  f.p.observeTerminal({
    id: 'term-1', ws: 'ws-1', alive: true, pinned: true, title: 'Claude Code',
    agent: { run: 'run-1', engine: 'claude' },
  });
  assert.equal(f.p.info.agent, undefined, 'stale snapshot must not resurrect this.agent');
  assert.equal(f.p.info.title, 'zsh');
  assert.equal(f.p.info.pinned, false);
  assert.equal(f.counts().updates, beforeCounts.updates);

  // Newer observation without t.agent (e.g. user manually started codex in the fallback shell) applies normally.
  f.p.observeTerminal({
    id: 'term-1', ws: 'ws-1', alive: true, pinned: false, title: 'zsh',
    unmanaged: { engine: 'codex', name: 'codex' },
  });
  assert.equal(f.p.info.agent, undefined);
  assert.deepEqual(f.p.info.unmanaged, { engine: 'codex', name: 'codex' });
  assert.equal(f.counts().updates, beforeCounts.updates + 1);
});
