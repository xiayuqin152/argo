// Fixed production add-on, delivery and ownership functions; synthetic DOM/HTTP only.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as multi from '../../../js/multisend-model.js';
import * as delivery from '../../../js/delivery-model.js';
import { deliverableAgents, targetKey, keyTerminal } from '../../../js/manual-agents.js';
import { HostScopedMap } from '../../../js/host-client.js';
import { createDOM } from './overlay-dom.mjs';

const read = name => fs.readFileSync(new URL(`../../../js/${name}`, import.meta.url), 'utf8');
const multiSource = process.env.MULTISEND_OWNER_SOURCE ? fs.readFileSync(process.env.MULTISEND_OWNER_SOURCE, 'utf8') : read('multisend.js');
const deliverySource = read('delivery.js');
function section(source, start, end) {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `production section: ${start}`);
  return source.slice(a, b).replace(/^export /gm, '');
}
function deferred() { let resolve, reject; const promise = new Promise((r, j) => { resolve = r; reject = j; }); return { promise, resolve, reject }; }
const tick = () => new Promise(setImmediate);

export function createMultisendPage(opts = {}) {
  const dom = createDOM(), { document, window, Node, storage } = dom;
  document.head = document.createElement('head'); document.append(document.head);
  window.localStorage = storage;
  Node.prototype.insertBefore = function(node, before) {
    if (!before) return this.append(node);
    const i = this.childNodes.indexOf(before); assert.ok(i >= 0);
    node.remove(); this.childNodes.splice(i, 0, node); node.parentNode = this;
  };
  Node.prototype.after = function(node) {
    const parent = this.parentNode; if (!parent) return;
    const next = parent.childNodes[parent.childNodes.indexOf(this) + 1];
    parent.insertBefore(node, next);
  };
  Node.prototype.dispatchEvent = function(event) { dom.dispatch(this, event.type, event); return true; };
  function h(selector, ...parts) {
    const props = parts[0] && typeof parts[0] === 'object' && !(parts[0] instanceof Node) ? parts.shift() : {};
    const node = document.createElement(selector.split(/[.#]/)[0] || 'div');
    for (const match of selector.matchAll(/([.#])([\w-]+)/g)) {
      if (match[1] === '#') node.id = match[2]; else node.classList.add(match[2]);
    }
    for (const [key, value] of Object.entries(props)) {
      if (key.startsWith('on') && typeof value === 'function') node[key] = value;
      else if (key === 'dataset') Object.assign(node.dataset, value);
      else if (value != null && value !== false) node.setAttribute(key, value === true ? '' : value);
    }
    const append = value => {
      if (Array.isArray(value)) value.forEach(append);
      else if (value != null && value !== false) node.append(value);
    };
    parts.forEach(append); return node;
  }
  let host = 'host-a', picker;
  const identities = new Map(), notices = [], views = [], sends = [], queues = [], focusedTerms = [];
  const handlers = new Map(), posts = [], gates = [];
  const bus = {
    on(type, fn) { if (!handlers.has(type)) handlers.set(type, new Set()); handlers.get(type).add(fn); return () => handlers.get(type).delete(fn); },
    emit(type, ...args) { for (const fn of [...(handlers.get(type) || [])]) fn(...args); },
  };
  const app = { agents: new HostScopedMap(() => host), terms: new HostScopedMap(() => host), wsId: 'ws-a', ui: {} };
  const owners = new HostScopedMap(() => host), composers = new HostScopedMap(() => host), panes = new Map();
  const addons = [];
  const hostIdentity = () => identities.has(host) ? identities.get(host) : host;
  const context = {
    h, document, window, Node, Event, bus, app, hostIdentity, HostScopedMap,
    activeHostID: () => host, paneOf: (id, hostID = host) => panes.get(hostID + ':' + id),
    cliLabel: x => x || 'Codex', icon: () => '', asset: x => x,
    composerAddons: addons,
    openQueue: (run, qOpts) => queues.push({ run, opts: qOpts }),
    targetCwd: () => '/synthetic',
    focusTerminal: (term) => focusedTerms.push(term),
    messageCommands: opts.messageCommands || (() => []),
    loadMessageCommands: opts.loadMessageCommands || (async () => []),
    saveMessageSuggestion() {},
    stateLabel: () => '', M: multi, displayName: x => x, deliverableAgents, targetKey, keyTerminal,
    preview: delivery.preview, setTimeout, clearTimeout,
    contextMenu(_x, _y, items) {
      picker = { items, style: {}, getBoundingClientRect: () => ({ height: 20 }) }; return picker;
    },
  };
  vm.runInNewContext(multiSource.replace(/^import .*;\n/gm, ''), context);
  assert.equal(addons.length, 1);
  const lifetime = vm.runInNewContext(`${section(deliverySource, 'function imageOwner(', 'const imagesOf')}; ({imageOwner, currentImageOwner})`, { imageOwners: owners });
  vm.runInNewContext(section(deliverySource, "bus.on('terminal-disposed'", 'function composer('), {
    bus, imageOwners: owners, composers, toastError() {},
  });
  const apiFor = hostID => ({ enqueue: async (run, payload, options) => {
    posts.push({ hostID, run, payload, attempt: options.attempt });
    const gate = deferred(); gates.push(gate); return gate.promise;
  } });
  const deliver = vm.runInNewContext(`${section(deliverySource, 'export async function deliver(', '// Where a target Agent')}; deliver`, {
    M: delivery, app, apiFor, activeHostID: () => host,
    paneOf: (id, hostID = host) => panes.get(hostID + ':' + id), targetTerminal: () => null,
    confirmHanded: async () => true, setQueued() {}, agentName: x => x,
    toast() {}, toastError: (...args) => notices.push(args), focusTerminal() {}, errorLine: e => e.message,
  });
  function mount({ hostID = host, ws = 'ws-' + hostID, run, terminal, other = null, others = other ? [other] : [] }) {
    host = hostID; app.wsId = ws;
    const pane = { hostID, id: terminal, agent: { run, engine: 'codex' }, ws: app.wsId, info: { cwd: '/synthetic' } };
    panes.set(hostID + ':' + terminal, pane);
    app.agents.set(run, { run, terminal, profile: 'Codex' });
    app.terms.set(terminal, { alive: true, agent: { run } });
    for (const [i, key] of others.entries()) {
      app.agents.set(key, { run: key, terminal: terminal + '-other-' + i, profile: 'Codex' });
      app.terms.set(terminal + '-other-' + i, { alive: true, agent: { run: key } });
    }
    const root = h('div.dq-composer', h('div.dq-last', h('button.dq-last-hide'))), ta = h('textarea'); root.append(ta); document.body.append(root);
    const owner = lifetime.imageOwner(terminal, hostID);
    const state = vm.runInNewContext(`${section(deliverySource, '  let state = owner.composer;', '  const currentSendOwner =')}; state`, {
      owner, run, ws: pane.ws, draftKey: delivery.draftKey(hostIdentity()),
    });
    composers.bound(hostID).set(terminal, { unmask: () => { state.view = null; }, keepDraft: { cancel() {} }, saveClosedDraft() {}, el: root });
    const addon = addons[0]({ pane, run, ta, notice: h('p'), grow() {}, place: node => root.append(node), send: mode => sends.push(mode), refs: () => ({ drops: [], code: null }) });
    return {
      pane, root, ta, addon, owner, state,
      pick(key) { root.querySelector('.ms-to').onclick(); const row = picker.items.find(x => x.id === 'run:' + key); assert.ok(row, key); row.onClick(); },
    };
  }
  function performFor(mounted) {
    const { pane, owner, state, addon, ta } = mounted;
    const currentSendOwner = vm.runInNewContext(`${section(deliverySource, '  const currentSendOwner =', '\n  const cli =')}; currentSendOwner`, { currentImageOwner: lifetime.currentImageOwner, owner, state });
    const perform = vm.runInNewContext(`${section(deliverySource, '  async function perform(a) {', '\n  // FT59-02:')}; perform`, {
      showLast: view => views.push(view), writesPaused: () => false, deliverEach: multi.deliverEach, deliver,
      hostID: pane.hostID, ws: pane.ws, id: pane.id, run: pane.agent.run, app, currentSendOwner,
      paneOf: (id, hostID) => panes.get(hostID + ':' + id), LINK_WAIT_MS: 0,
      finishCodeContext() {}, finishPins() {}, addons: [addon], settleOwnedDraft: () => null,
      draftOwner: {}, ta, drops: [], agentName: x => x, sendSummary: multi.sendSummary,
      M: delivery, failed: message => views.push({ kind: 'failed', state: message }),
    });
    return { perform, currentSendOwner };
  }
  return { app, posts, storage, mount, performFor, notices, views, sends, queues, focusedTerms, document, bus,
    history: id => multi.loadHistory(storage, multi.historyKey(id)),
    setIdentity: (id, identity) => identities.set(id, identity),
    async waitForPosts(count) { for (let i = 0; i < 20 && posts.length !== count; i++) await tick(); assert.equal(posts.length, count); },
    accept(index, state = 'accepted') {
      const item = { id: 'native-' + index, text: posts[index].payload.text, native: { state, note: 'synthetic native note' } };
      gates[index].resolve({ delivered: false, item, queue: { items: [item], later: [] } });
    },
    refuse: index => gates[index].reject(Object.assign(new Error('synthetic refusal'), { notSent: true })),
    start(mounted, draft = 'synthetic draft') {
      const attempt = { id: 'synthetic-attempt', draft, textFor: () => draft, submit: true, when: 'auto', at: 1, images: [], pins: [], done: new Map(),
        targets: multi.sendTargets(mounted.addon.targets(), { run: mounted.pane.agent.run, terminal: mounted.pane.id }) };
      const { perform, currentSendOwner } = performFor(mounted);
      mounted.state.attempt = attempt;
      return { attempt, currentSendOwner, done: perform(attempt), retry: () => perform(attempt) };
    },
    switchHost(id, ws = 'ws-' + id) { host = id; app.wsId = ws; bus.emit('host'); },
    dispose(mounted, closed = false) { mounted.root.remove(); panes.delete(mounted.pane.hostID + ':' + mounted.pane.id); bus.emit('terminal-disposed', { hostID: mounted.pane.hostID, id: mounted.pane.id, closed }); },
  };
}
