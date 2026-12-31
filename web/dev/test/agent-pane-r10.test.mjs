// Focused regression tests for Slice 6 agents.js / agents-feed.js fixes:
// - BUG-8: setBadge updates on host switch, 304 responses, agent-seen, and optimistic clears
// - cross-2: agent-seen invalidates agentsEtags so failed POST /seen recovers without stale 304
// - cross-5: multi-workspace initial/reconnect feed open issues one unscoped GET /api/agents?members=summary
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import vm from 'node:vm';
import { prepareAgentMembers } from '../../js/agent-members-model.js';
import { attentionCounts } from '../../js/overview-model.js';

const agentsFile = new URL('../../js/agents.js', import.meta.url).pathname;
const agentsFeedFile = new URL('../../js/agents-feed.js', import.meta.url).pathname;
const utilFile = new URL('../../js/util.js', import.meta.url).pathname;
const hostFile = new URL('../../js/host-client.js', import.meta.url).pathname;
const agentstateFile = new URL('../../js/agentstate.js', import.meta.url).pathname;

const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(setImmediate); };

async function agentsFixture() {
  const [agentsSrc, feedSrc, utilSrc, hostSrc, stateModelSrc] = await Promise.all([
    fs.readFile(agentsFile, 'utf8'),
    fs.readFile(agentsFeedFile, 'utf8'),
    fs.readFile(utilFile, 'utf8'),
    fs.readFile(hostFile, 'utf8'),
    fs.readFile(agentstateFile, 'utf8'),
  ]);
  const allSources = [agentsSrc, feedSrc, utilSrc, stateModelSrc].join('\n');
  const A = 'host-a', B = 'host-b';
  const badges = [];
  const reads = [];
  const feeds = new Map();
  let agentResponder = async (_hostID, _wsID, _opts) => ({ notModified: false, etag: '', data: [] });

  const context = vm.createContext({
    console, AbortController,
    navigator: { platform: 'Linux', userAgent: 'Node' },
    window: { loomNative: { hostID: A }, addEventListener() {} },
    document: { visibilityState: 'visible', hidden: false, hasFocus: () => true, addEventListener() {} },
    setTimeout, clearTimeout, setInterval: () => 0, clearInterval() {},
  });
  const noop = () => {};
  const stateSource = `
    import { HostScopedMap, activeHostID } from './host-client.js';
    export const app = globalThis.__app = {
      workspaces: [{ id: 'w1' }, { id: 'w2' }, { id: 'w3' }], wsId: 'w1', settings: {},
      agentsByWs: new HostScopedMap(), agents: new HostScopedMap(), terms: new HostScopedMap(), ui: { follow: {} },
    };
    export const saveUiNow = () => {};
    export const saveSettings = () => {};
    export const hostFocused = (hostID) => hostID === activeHostID();
    export const stampHost = (list, hostID) => list.map((a) => ({ ...a, hostID }));
  `;
  const special = {
    './agent-members-model.js': { prepareAgentMembers },
    './overview-model.js': { attentionCounts },
    './bridge.js': {
      setBadge: (w, e) => badges.push({ waiting: w, error: e }),
      publishVisibleAgents: noop, publishNotifySettings: noop, queryNotifySettings: noop, agentNotice: noop,
    },
    './notify-bridge-model.js': {
      createVisibleReporter: () => noop,
      createNotifySettingsSync: () => ({ start: noop, changed: noop, reply: noop }),
    },
    './events.js': {
      subscribeFeed: (_src, _ws, _params, h) => {
        const key = h.client?.hostID || 'default';
        const sub = { h, open: () => h.onState?.('open') };
        feeds.set(key, sub);
        return sub;
      },
      unsubscribeFeed: (_src, sub) => {
        for (const [k, v] of feeds) if (v === sub) feeds.delete(k);
      },
    },
    './api.js': {
      apiFor: (hostID) => ({
        agents: (wsID, opts) => {
          reads.push({ hostID, wsID: wsID ?? null, etag: opts?.conditional?.etag ?? null });
          return agentResponder(hostID, wsID, opts);
        },
      }),
    },
    './terminals.js': { allPanes: () => [] },
    './seen-all.js': { keepUnread: (list) => list },
    './hosts.js': { catalogOf: () => ({ workspaces: context.__app.workspaces }) },
    './usage.js': { nextCacheChange: () => null, nextColdSend: () => null, nextPatrolChange: () => null, isStuck: () => false },
    './fuzzy.js': { fuzzy: noop },
  };
  function names(specifier) {
    const escaped = specifier.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    const out = new Set();
    for (const m of allSources.matchAll(new RegExp(`import\\s+\\{([^}]+)\\}\\s+from\\s+'${escaped}'`, 'g'))) {
      for (const name of m[1].split(',').map((n) => n.trim().split(/\s+as\s+/)[0]).filter(Boolean)) out.add(name);
    }
    return [...out];
  }
  const modules = new Map();
  async function load(specifier) {
    if (modules.has(specifier)) return modules.get(specifier);
    let mod;
    if (specifier === './agents.js') mod = new vm.SourceTextModule(agentsSrc, { context, identifier: agentsFile });
    else if (specifier === './agents-feed.js') mod = new vm.SourceTextModule(feedSrc, { context, identifier: agentsFeedFile });
    else if (specifier === './util.js') mod = new vm.SourceTextModule(utilSrc, { context, identifier: utilFile });
    else if (specifier === './host-client.js') mod = new vm.SourceTextModule(hostSrc, { context, identifier: hostFile });
    else if (specifier === './agentstate.js') mod = new vm.SourceTextModule(stateModelSrc, { context, identifier: agentstateFile });
    else if (specifier === './state.js') mod = new vm.SourceTextModule(stateSource, { context, identifier: 'state-double.js' });
    else {
      const exports = {};
      for (const name of names(specifier)) exports[name] = noop;
      Object.assign(exports, special[specifier] || {});
      mod = new vm.SyntheticModule(Object.keys(exports), function () {
        for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
      }, { context, identifier: specifier });
    }
    modules.set(specifier, mod);
    if (mod instanceof vm.SourceTextModule) await mod.link(load);
    return mod;
  }
  const agentsMod = await load('./agents.js');
  await agentsMod.evaluate();
  const host = modules.get('./host-client.js').namespace;
  const { bus } = modules.get('./util.js').namespace;
  host.setHostDirectory([{ id: A }, { id: B }]);
  return {
    A, B, app: context.__app, host, bus, agents: agentsMod.namespace, badges, reads, feeds,
    setResponder: (fn) => { agentResponder = fn; },
  };
}

test('cross-5: multi-workspace feed open uses one unscoped GET /api/agents?members=summary and partitions by ws', async () => {
  const f = await agentsFixture();
  f.setResponder(async (_hostID, wsID) => {
    assert.equal(wsID, undefined, 'bulk initial read omits ws param');
    return [
      { run: 'r1', ws: 'w1', state: 'waiting', unread: true, waitingIDs: ['q1'] },
      { run: 'r3', ws: 'w3', state: 'error', unread: true },
    ];
  });
  f.agents.syncWorkspaces();
  f.feeds.get(f.A).open();
  await flush();
  assert.equal(f.reads.length, 1, 'three workspaces trigger one unscoped GET instead of three');
  assert.equal(f.reads[0].wsID, null);
  assert.deepEqual(Array.from(f.app.agentsByWs.get('w1'), (a) => a.run), ['r1']);
  assert.deepEqual(Array.from(f.app.agentsByWs.get('w2')), [], 'workspaces without agents are initialized to []');
  assert.deepEqual(Array.from(f.app.agentsByWs.get('w3'), (a) => a.run), ['r3']);
  assert.deepEqual(f.badges.at(-1), { waiting: 1, error: 1 }, 'badge updates once after bulk partition');
});

test('BUG-8: setBadge updates immediately on host switch, 304 response, and optimistic agent-seen clear', async () => {
  const f = await agentsFixture();
  const waitingCard = { run: 'r1', ws: 'w1', state: 'waiting', unread: true, waitingIDs: ['q1'], attention: 5 };
  f.setResponder(async (hostID, wsID, opts) => {
    if (hostID === f.A && opts?.conditional?.etag === 'etag-a-w1') return { notModified: true, etag: 'etag-a-w1', data: null };
    return { notModified: false, etag: `etag-${hostID}-${wsID}`, data: hostID === f.A ? [structuredClone(waitingCard)] : [] };
  });
  await f.agents.refreshWs('w1', undefined, f.A);
  assert.deepEqual(f.badges.at(-1), { waiting: 1, error: 0 });

  // Switch to Host B which has 0 workspaces / empty cache -> badge must immediately reset to 0!
  f.host.setActiveHost(f.B);
  f.app.workspaces = [];
  f.bus.emit('host');
  assert.deepEqual(f.badges.at(-1), { waiting: 0, error: 0 }, 'host switch clears previous host badge immediately');

  // Switch back to Host A and trigger a 304 -> badge must immediately reflect Host A's cached waiting=1!
  f.host.setActiveHost(f.A);
  f.app.workspaces = [{ id: 'w1' }];
  f.badges.length = 0;
  await f.agents.refreshWs('w1', undefined, f.A);
  assert.deepEqual(f.badges.at(-1), { waiting: 1, error: 0 }, '304 refresh still syncs badge for focused host');

  // Optimistic markAgentSeen clears unread/waitingIDs in place and emits agent-seen -> badge updates without 200 refetch.
  const card = f.app.agentsByWs.get('w1')[0];
  card.unread = false;
  card.waitingIDs = [];
  f.badges.length = 0;
  f.bus.emit('agent-seen', { hostID: f.A, run: 'r1', waitingIDs: ['q1'] });
  assert.deepEqual(f.badges.at(-1), { waiting: 0, error: 0 }, 'agent-seen updates badge immediately');

  // cross-2: because agent-seen invalidated agentsEtags, a subsequent recovery GET after failed POST /seen
  // sends NO stale If-None-Match and restores unread/waiting from the server!
  f.reads.length = 0;
  await f.agents.refreshWs('w1', undefined, f.A);
  assert.equal(f.reads[0].etag, '', 'agent-seen invalidated agentsEtags so recovery GET omits stale If-None-Match');
  assert.equal(f.app.agentsByWs.get('w1')[0].unread, true, 'recovery GET restores server unread state');
  assert.deepEqual(f.badges.at(-1), { waiting: 1, error: 0 });
});
