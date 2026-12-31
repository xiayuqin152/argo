// Review-only adapter: reuse R's minimal DOM, then run the frozen combination's
// real refresh, API read dedupe, member selection, rename and reply functions.
// No browser, server, real configuration or network requests are used.
import fs from 'node:fs';
import vm from 'node:vm';
import assert from 'node:assert/strict';
import { sendQuestionReply } from '../../../js/agent-reply.js';
import { UNKNOWN_DELIVERY_MESSAGE } from '../../../js/delivery-model.js';
import { askChoices, askLabels } from '../../../js/ask-model.js';
import { createImeGuard, bindImeGuard } from '../../../js/ime.js';
import { FOCUSABLE, captureFocusTarget, findFocusTarget } from '../../../js/focus.js';
import { HOST_UNKNOWN, HostScopedMap, workspaceKey } from '../../../js/host-client.js';
import { saidParts } from '../../../js/agent-insight-model.js';
import { prepareAgentMembers } from '../../../js/agent-members-model.js';

const fixtureURL = new URL('../agents-reply-draft.test.mjs', import.meta.url);
const tests = fs.readFileSync(fixtureURL, 'utf8');
const prelude = tests.slice(0, tests.indexOf('\ntest('))
  .replace(/^import .*;\n/gm, '').replaceAll('import.meta.url', 'fixtureURL');
const adapter = { fs, vm, assert, URL, fixtureURL, askChoices, askLabels, sendQuestionReply, UNKNOWN_DELIVERY_MESSAGE, createImeGuard, bindImeGuard, FOCUSABLE, captureFocusTarget, findFocusTarget, saidParts, queueMicrotask, console, AbortController };
vm.runInNewContext(prelude + '\nglobalThis.makeFixture = fixture;', adapter);
const source = fs.readFileSync(new URL('../../../js/agents.js', import.meta.url), 'utf8');
const util = fs.readFileSync(new URL('../../../js/util.js', import.meta.url), 'utf8');
const api = fs.readFileSync(new URL('../../../js/api.js', import.meta.url), 'utf8');
const take = (from, start, end) => {
  const a = from.indexOf(start), b = from.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `${start}..${end}`);
  return from.slice(a, b).replace(/^export /gm, '');
};
export const tick = () => new Promise(setImmediate);
export const enter = (input, init = {}) => input.dispatch('keydown', { key: 'Enter', keyCode: 13, ...init });

export function fixture() {
  const f = adapter.makeFixture(), c = f.context, { p } = f;
  let host = 'host';
  const requests = [], publications = [], leafWrites = [], headerUpdates = [], listeners = new Map();
  const getScope = () => ({ hostID: host, wsID: c.app.wsId });
  class ScopedMap extends HostScopedMap {
    constructor(reader, entries, byHost) { super(reader ?? (() => host), entries, byHost); }
  }
  Object.assign(c.app, {
    agents: new ScopedMap(), agentsByWs: new ScopedMap(), terms: new ScopedMap(),
    settings: {}, workspaces: [{ id: 'workspace' }, { id: 'workspace-two' }], ui: { follow: {} },
  });
  const server = {
    detail: { id: 'lead', status: 'working', members: [{ id: 'member', name: '成员' }], tasks: [], changes: [] },
    holdDetail: false, holdArtifacts: false, holdMember: false,
  };
  const originalReply = c.api.replyAgent;
  const request = (hostID, type, run, id, fallback) => c.dedupeRead(JSON.stringify([hostID, type, run, id]), () => {
    if (fallback !== undefined) {
      requests.push({ hostID, type, run, id });
      return Promise.resolve(structuredClone(fallback));
    }
    return new Promise((resolve, reject) => requests.push({ hostID, type, run, id, resolve, reject }));
  });
  const agentReadSeqs = new Map();
  const scopedApi = hostID => ({
    // Conditional envelope contract; these tests always answer a fresh 200.
    agents: wsID => request(hostID, 'agents', wsID).then((data) => {
      const seq = (agentReadSeqs.get(hostID) || 0) + 1;
      agentReadSeqs.set(hostID, seq);
      return { notModified: false, etag: `etag-${hostID}-${wsID}-${seq}`, data };
    }),
    agent: async (run, options) => {
      const data = await request(hostID, 'detail', run, c.app.wsId, server.holdDetail ? undefined : server.detail);
      return options?.conditional ? { notModified: false, etag: '', data } : data;
    },
    artifacts: (wsID, run) => request(hostID, 'artifacts', run, wsID, server.holdArtifacts ? undefined : []),
    member: async (run, id, options) => {
      const data = await request(hostID, 'member', run, id, server.holdMember ? undefined : { id, name: '成员', changes: [] });
      return options?.conditional ? { notModified: false, etag: '', data } : data;
    },
    replyAgent: (...args) => { f.routes.push(hostID); return originalReply(...args); },
    renameAgent: (run, title, native) => new Promise((resolve, reject) => requests.push({ type: 'rename', hostID, run, title, native, resolve, reject })),
  });
  const prompt = {};
  c.api = {
    member: (...args) => scopedApi(host).member(...args),
    renameAgent: (...args) => scopedApi(host).renameAgent(...args),
    replyAgent: (...args) => scopedApi(host).replyAgent(...args),
  };
  Object.assign(c, {
    AbortController, prepareAgentMembers,
    HostScopedMap: ScopedMap, workspaceKey, HOST_UNKNOWN, activeHostID: () => host, hostFocused: id => id === host,
    apiFor: scopedApi, catalogOf: () => ({ workspaces: c.app.workspaces }),
    keepUnread: rows => rows, stampHost: (rows, id) => rows.map(row => ({ ...row, hostID: id })),
    noteAutoResume() {}, confirmAgents() {}, autoLimitNotified: { bound: () => new Map() },
    updateBadge() {}, scheduleExpiry() {}, loadFollowDetail() {}, follow() {},
    get inspector() { return p.disposed ? null : p; },
    savePaneLeaf: (key, fields) => leafWrites.push({ key, ...fields }),
    memberOrder: [], memberGroups: [], memberResults: [], drawerSections: [],
    memberResumeCard: () => null, usagePercent: () => null, usageMetrics: () => ({}), isStuck: () => false,
    usageText: () => '', cliLogo: () => null, durationNode: () => null, sessionName: pane => pane.agent?.title || 'Agent',
    shortPath: String, commitsList: () => null, effectsSection: () => null, sameFileSection: () => null,
    contextOfRun: () => 'root:/repo', agentContext: () => 'root:/repo',
    slashTable: async () => [], promptDialog: (...args) => new Promise(resolve => { Object.assign(prompt, { args, resolve }); }),
    bus: {
      on: (event, fn) => { if (!listeners.has(event)) listeners.set(event, []); listeners.get(event).push(fn); },
      emit: (event, payload) => {
        f.events.push([event, payload]); publications.push([event, payload]);
        for (const fn of listeners.get(event) || []) fn(payload);
      },
    },
  });
  c.window.loomNative = { hostID: host };
  vm.runInNewContext([
    take(api, 'const inflightReads', '// One GET attempt'),
    util.match(/^export const soon =.*$/m)[0].replace('export ', ''),
    take(source, 'const pendingRuns', 'async function loadFollowDetail'),
    take(source, 'function leadRecord', 'class SessionInfo'),
    take(source, 'function recordMeta', 'function renderSessionView'),
    take(source, 'export async function renameAgentDialog', 'function renderMemberView'),
    "bus.on('agents-changed', () => app.wsId && refreshWs(app.wsId));",
    'globalThis.dedupeRead = dedupeRead; globalThis.refreshWs = refreshWs; globalThis.queueAgentEvent = queueAgentEvent;',
    'globalThis.renameFromPane = renameAgentFromPane;',
  ].join('\n'), c);
  p.kind = 'agent-session'; p.key = 'agent-session:run@team'; p.related = new Set();
  p.updateHeader = function () { headerUpdates.push({ card: this.agent, disposed: this.disposed }); };
  const putCard = (card, hostID = host, wsID = c.app.wsId) => {
    c.app.agentsByWs.bound(hostID).set(wsID, card ? [card] : []);
    if (hostID === host && wsID === c.app.wsId) {
      c.app.agents = new ScopedMap(undefined, card ? [[card.run, card]] : []);
      p.agent = card;
    }
  };
  const render = (...args) => {
    const view = f.render(...args);
    Object.assign(p.agent, { hostID: host, ws: c.app.wsId, title: p.agent.title || 'old title' });
    putCard(p.agent);
    return view;
  };
  return { ...f, render, requests, publications, server, prompt, leafWrites, headerUpdates,
    putCard, getScope, refresh: (...args) => c.refreshWs(...args), queue: (...args) => c.queueAgentEvent(...args),
    renameFromPane: () => c.renameFromPane(p),
    setHost: id => { host = id; f.setHost(id); },
  };
}

// The R fixture intentionally keeps its timer map private. Capture a separate
// deterministic scheduler before building review fixtures through installClock.
export function installClock(f) {
  const timers = new Map(); let id = 0;
  f.context.setTimeout = (fn, ms = 0) => { const key = ++id; timers.set(key, { fn, ms }); return key; };
  f.context.clearTimeout = key => timers.delete(key);
  f.advance = ms => {
    for (const [key, timer] of [...timers]) if (timer.ms <= ms) { timers.delete(key); timer.fn(); }
  };
  f.timers = timers;
  return f;
}
