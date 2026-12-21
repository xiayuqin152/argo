import fs from 'node:fs';
import vm from 'node:vm';
import { pageEvents } from './events-harness.mjs';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { createImeGuard } from '../../js/ime.js';

export const flush = () => new Promise((resolve) => setImmediate(resolve));
export const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
export const pending = (id = 'ap-old', extra = {}) => ({ id, workspace: 'workspace', run: 'run-old', terminal: 'term-old', status: 'pending', summary: 'bounded fixture', details: 'POST /fixture', ...extra });

class Node {
  constructor(selector, attrs) {
    this.selector = selector; this.children = []; this.dataset = {}; this.listeners = new Map(); this.isConnected = true;
    this.textContent = ''; this.value = ''; this.hidden = false; this.disabled = false; Object.assign(this, attrs);
    this.classList = { add: (...names) => { this.selector += '.' + names.join('.'); }, toggle() {} };
  }
  append(...nodes) { this.children.push(...nodes); for (const node of nodes) if (node instanceof Node) node.parent = this; }
  prepend(...nodes) { this.children.unshift(...nodes); }
  after(node) { this.parent?.append(node); }
  replaceChildren(...nodes) { this.children = []; this.append(...nodes); }
  remove() { this.isConnected = false; }
  setAttribute(name, value) { this[name] = value; }
  addEventListener(name, fn) { this.listeners.set(name, fn); }
  removeEventListener(name) { this.listeners.delete(name); }
  querySelector(selector) { return all(this).find((node) => node.selector.includes(selector.replace(/^\./, ''))) || null; }
  click() { if (!this.disabled && !this.hidden) return this.onclick?.({ currentTarget: this }); }
}
const all = (node) => [node, ...node.children.flatMap((child) => child instanceof Node ? all(child) : [])];
export const find = (node, selector) => all(node).find((child) => child.selector.includes(selector));
export const button = (node, label) => all(node).find((child) => child.selector.startsWith('button') && child.children.includes(label));
const h = (selector, attrs, ...children) => {
  if (!attrs || typeof attrs !== 'object' || attrs instanceof Node) { children.unshift(attrs); attrs = {}; }
  const node = new Node(selector, attrs); node.append(...children.filter((child) => child != null)); return node;
};

// The production feed, ordering, decision code and card controls run together.
// Only network/DOM surfaces are private fixtures; no real approval is submitted.
export function approvalHarness(initial = []) {
  let items = initial, reads = 0, read = async () => ({ items }), active = { hostID: 'self' };
  let detail = async (id) => items.find((item) => item.id === id) || { ...pending(id), status: 'rejected' };
  let decide = async (id, approve) => ({ ...pending(id), status: approve ? 'executed' : 'rejected' });
  const toasts = [], emitted = [], posts = [], gets = [], errors = [], restores = [];
  const apiFor = (client) => ({
    agentApprovals: () => { reads++; return read(client); },
    agentApproval: (id) => { gets.push({ hostID: client.hostID, id }); return detail(id, client); },
    approveAgentRequest: (id) => { posts.push({ hostID: client.hostID, id, approve: true }); return decide(id, true, client); },
    rejectAgentRequest: (id) => { posts.push({ hostID: client.hostID, id, approve: false }); return decide(id, false, client); },
    restoreSession: async (id) => { restores.push({ hostID: client.hostID, id }); },
  });
  const page = pageEvents([{ file: 'agent-approvals.js', names: ['approvalSnapshotVersion', 'agentApprovalCard'] }], { globals: {
    h, apiFor, clientFor: (ref) => typeof ref === 'string' ? { hostID: ref } : ref, activeClient: () => active, activeHostID: () => active.hostID,
    toast(body, kind, options) {
      const card = h('div.toast', {}, body); card.body = body; card.options = options; card._restart = ms => { card.timeout = ms; }; toasts.push(card); return card;
    },
    toastError(prefix, error) { errors.push(prefix + error.message); },
  } });
  page.bus.on('agent-approval', (event) => emitted.push(event));
  const receipts = () => toasts.filter((card) => card.isConnected);
  return { page, toasts, emitted, posts, gets, errors, restores, receipts, pendingCards: () => receipts().filter((card) => card.body.dataset?.status === 'pending'),
    reads: () => reads, setItems(next) { items = next; }, setRead(next) { read = next; }, setDetail(next) { detail = next; }, setDecide(next) { decide = next; },
    setActive(next) { active = next; }, active: () => active, h,
    chat(extra = {}) { return makeChat(page, apiFor, () => active.hostID, extra); },
  };
}

function makeChat(page, apiFor, activeHostID, extra) {
  const source = fs.readFileSync(new URL('../../js/agent-chat.js', import.meta.url), 'utf8')
    .replace(/^import .*;\n/gm, '').replace('export class AgentChat', 'class AgentChat').replace('export function', 'function');
  const context = { h, ChatWindow, createImeGuard, apiFor: (hostID) => apiFor({ hostID }), activeHostID, visiblePane: () => true, bus: page.bus,
    agentApprovalCard: page.agentApprovalCard, approvalSnapshotVersion: page.approvalSnapshotVersion,
    window: { localStorage: { getItem: () => null }, addEventListener() {}, removeEventListener() {} },
    document: { querySelector: () => true, addEventListener() {}, removeEventListener() {}, hidden: false },
    icon: () => h('svg'), chatScope: () => 'fixture', isMac: false, bindImeGuard: () => () => {},
    ChatNavigation: class { constructor() { this.el = h('nav'); } reset() {} updateReady() {} },
    IntersectionObserver: class { observe() {} }, ResizeObserver: class { observe() {} },
    clearTimeout, setTimeout,
  };
  vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;`, context);
  const head = h('head', h('div.acts')), host = h('host'), el = h('pane', head, host);
  const chat = new context.AgentChat({ hostID: 'self', ws: 'workspace', id: 'term-old', key: 'pane',
    agent: { run: 'run-old', engine: 'claude' }, info: {}, el, head, host, markSeen() {}, ...extra });
  chat.active = chat.visible = true; chat.identity = { run: chat.p.agent?.run || '', session: 'native' };
  chat.saveDraft = () => {}; chat.updateComposer = () => {}; chat.renderQuestion = () => {}; chat.renderPending = () => {};
  chat.renderItems = () => {}; chat.schedulePoll = () => {};
  return chat;
}
