import assert from 'node:assert/strict';
import vm from 'node:vm';
import fs from 'node:fs/promises';
import { prepareAgentMembers } from '../../js/agent-members-model.js';

const A = 'host-a';
const B = 'host-b';
const agentsFile = new URL('../../js/agents.js', import.meta.url).pathname;
const utilFile = new URL('../../js/util.js', import.meta.url).pathname;
const hostFile = new URL('../../js/host-client.js', import.meta.url).pathname;
// Sibling imports can link concurrently. Read first so both linkers see the
// same cached host module (including its mutable active host).
const hostSource = await fs.readFile(hostFile, 'utf8');
const agentsSource = await fs.readFile(agentsFile, 'utf8');
const utilSource = await fs.readFile(utilFile, 'utf8');
const allSources = agentsSource + '\n' + utilSource;
const timers = new Map();
const reads = [];
const paneRuns = [];
let now = 0, nextTimer = 1;

function advance(ms) {
  const target = now + ms;
  for (;;) {
    const due = [...timers.entries()].filter(([, timer]) => timer.at <= target).sort((a, b) => a[1].at - b[1].at || a[0] - b[0])[0];
    if (!due) break;
    const [id, timer] = due;
    timers.delete(id);
    now = timer.at;
    timer.fn();
  }
  now = target;
}
const context = vm.createContext({
  console, AbortController,
  navigator: { platform: 'Linux', userAgent: 'Node' },
  window: { loomNative: { hostID: A }, addEventListener() {} },
  document: { visibilityState: 'visible', hasFocus: () => true, addEventListener() {} },
  setTimeout(fn, ms = 0) { const id = nextTimer++; timers.set(id, { fn, at: now + Number(ms) }); return id; },
  clearTimeout(id) { timers.delete(id); },
  setInterval() { return 0; },
  clearInterval() {},
});
const noop = () => {};
const stateSource = `
  import { HostScopedMap, activeHostID } from './host-client.js';
  export const app = globalThis.__app = {
    workspaces: [{ id: 'w1' }, { id: 'w2' }], wsId: 'w1', settings: {},
    agentsByWs: new HostScopedMap(), agents: new HostScopedMap(), terms: new HostScopedMap(), ui: { follow: {} },
  };
  export const saveUiNow = () => {};
  export const saveSettings = () => {};
  export const hostFocused = (hostID) => hostID === activeHostID();
  export const stampHost = (list, hostID) => list.map((agent) => ({ ...agent, hostID }));
`;
const special = {
  './agent-members-model.js': { prepareAgentMembers },
  './api.js': {
    // The batching test does not exercise 304: every answer is a fresh 200
    // envelope with its own validator, so publication runs each window.
    apiFor: (hostID) => ({ agents: (wsID) => { reads.push({ hostID, wsID, at: now }); return Promise.resolve({ notModified: false, etag: `etag-${hostID}-${wsID}-${now}`, data: [{ run: `summary-${hostID}-${wsID}` }] }); } }),
  },
  './notify-bridge-model.js': {
    createVisibleReporter: () => noop,
    createNotifySettingsSync: () => ({ start: noop, changed: noop, reply: noop }),
  },
  './seen-all.js': { keepUnread: (list) => list },
  './hosts.js': { catalogOf: () => ({ workspaces: [{ id: 'w1' }, { id: 'w2' }] }) },
  './agentstate.js': {
    autoResumeNote: () => null,
    nextExpiry: () => null,
    nextFreshExpiry: () => null,
  },
  './usage.js': {
    nextCacheChange: () => null,
    nextColdSend: () => null,
    nextPatrolChange: () => null,
  },
  './overview-model.js': { attentionCounts: () => ({ waiting: 0, error: 0 }) },
  './fuzzy.js': { fuzzy: noop },
};
function names(specifier) {
  const escaped = specifier.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const out = new Set();
  for (const match of allSources.matchAll(new RegExp(`import\\s+\\{([^}]+)\\}\\s+from\\s+'${escaped}'`, 'g'))) {
    for (const name of match[1].split(',').map((s) => s.trim().split(/\s+as\s+/)[0]).filter(Boolean)) out.add(name);
  }
  return [...out];
}
const modules = new Map();
async function load(specifier) {
  if (modules.has(specifier)) return modules.get(specifier);
  let module;
  if (specifier === './agents.js') {
    module = new vm.SourceTextModule(agentsSource + "\nexport const observeInspector = p => { inspector = p; };", { context, identifier: agentsFile });
  } else if (specifier === './util.js') {
    module = new vm.SourceTextModule(utilSource, { context, identifier: utilFile });
  } else if (specifier === './host-client.js') {
    module = new vm.SourceTextModule(hostSource, { context, identifier: hostFile });
  } else if (specifier === './state.js') {
    module = new vm.SourceTextModule(stateSource, { context, identifier: 'state-test-double.js' });
  } else {
    const exports = {};
    for (const name of names(specifier)) exports[name] = noop;
    Object.assign(exports, special[specifier] || {});
    module = new vm.SyntheticModule(Object.keys(exports), function () {
      for (const [key, value] of Object.entries(exports)) this.setExport(key, value);
    }, { context, identifier: specifier });
  }
  modules.set(specifier, module);
  if (module instanceof vm.SourceTextModule) await module.link(load);
  return module;
}
const agents = await load('./agents.js');
await agents.evaluate();
agents.namespace.observeInspector({ onAgents: runs => paneRuns.push([...runs]) });
const host = modules.get('./host-client.js').namespace;
host.setHostDirectory([{ id: A }, { id: B }]);
const app = context.__app;
const queue = agents.namespace.queueAgentEvent;

// 每 100 ms 两个工作区各来一个事件，持续 30 秒；每次 200 ms 窗口应读一次。
for (let i = 0; i < 300; i++) {
  queue(A, 'w1', { run: `a${i}` });
  queue(A, 'w2', { run: `b${i}` });
  advance(100);
  // Each fake clock turn is a separate browser task: settle the completed
  // HTTP work before the next event turn, as the real event loop does.
  await new Promise((resolve) => setImmediate(resolve));
}
assert.equal(now, 30000);
assert.equal(reads.length, 300, '持续事件期间两个工作区都必须有界刷新');
for (const wsID of ['w1', 'w2']) {
  const times = reads.filter((read) => read.wsID === wsID).map((read) => read.at);
  assert.equal(times.length, 150);
  assert.equal(times[0], 200);
  assert.ok(times.every((at, i) => i === 0 || at - times[i - 1] === 200), `${wsID} 的刷新间隔不能超过 200 ms`);
}
await new Promise((resolve) => setImmediate(resolve));
assert.deepEqual(paneRuns[0], ['a0', 'a1'], '同一窗口的 run 合并后交给真实 refreshWs');

// 切到另一个 host/workspace 后，尾批仍按事件自己的 host 读取，不提前也不漏。
host.setActiveHost(B);
app.wsId = 'w2';
reads.length = 0;
paneRuns.length = 0;
queue(A, 'w1', { run: 'tail-a' });
queue(B, 'w2', { run: 'tail-b' });
advance(199);
assert.equal(reads.length, 0);
advance(1);
assert.deepEqual(reads.map(({ hostID, wsID, at }) => ({ hostID, wsID, at })), [
  { hostID: A, wsID: 'w1', at: 30200 },
  { hostID: B, wsID: 'w2', at: 30200 },
]);
await new Promise((resolve) => setImmediate(resolve));
assert.deepEqual(paneRuns, [['tail-b']], '只有当前 host/workspace 的 pane 接收尾批 run');
assert.equal(app.agentsByWs.bound(A).get('w1')[0].hostID, A);
assert.equal(app.agentsByWs.bound(B).get('w2')[0].hostID, B);
console.log('agent refresh bounded batching checks passed');
