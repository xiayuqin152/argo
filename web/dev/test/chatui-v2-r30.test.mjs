import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import {
  CHAT_WORKING_ENTER_KEY, readWorkingEnterMode, writeWorkingEnterMode,
  isSlashCommandText, chatSlashMatches, resolveChatSendMode,
  reconcileChatReceipts, CHAT_DELIVERED_GRACE_MS,
  chatReceiptStatus, capChatReceipts, chatScope, nearChatBottom,
} from '../../js/agent-chat-model.js';
import { projectChat, formatCompactText, cleanCompactSummary } from '../../js/agent-chat-tools-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import * as deliveryModel from '../../js/delivery-model.js';
import * as ime from '../../js/ime.js';
import * as quote from '../../js/agent-chat-quote.js';
import * as drop from '../../js/drop-format.js';
import * as clip from '../../js/clip-model.js';
import * as xfer from '../../js/xfer-format.js';
import * as usage from '../../js/usage.js';
import * as chatModelModel from '../../js/chat-model-model.js';
import { questionFields, sendQuestionReply } from '../../js/agent-reply.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { messageQuote } from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';

const readJS = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const unmodule = (src) => src.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const flush = async (n = 6) => { for (let i = 0; i < n; i++) await new Promise((r) => setImmediate(r)); };

const CLAUDE_SLASH_TABLE = [
  { name: 'context', desc: '查看上下文占用' },
  { name: 'rename', aliases: ['name'], desc: '给当前会话改名' },
  { name: 'usage', aliases: ['cost', 'stats'], desc: '查看本会话的费用和额度用量', picker: true },
  { name: 'status', desc: '查看版本、模型、账号和连接状态', picker: true },
  { name: 'resume', aliases: ['continue'], desc: '续接之前的会话', picker: true },
  { name: 'effort', desc: '调整推理强度', picker: true },
  { name: 'model', desc: '选择模型', picker: true },
  { name: 'clear', aliases: ['reset', 'new'], desc: '清空上下文，开始新会话' },
  { name: 'compact', desc: '压缩上下文' },
  { name: 'exit', aliases: ['quit'], desc: '退出 Claude Code' },
];
const CODEX_SLASH_TABLE = [
  { name: 'new', desc: '开始新的对话' },
  { name: 'compact', desc: '压缩上下文' },
  { name: 'status', desc: '查看状态' },
  { name: 'permissions', desc: '选择权限模式', picker: true },
  { name: 'clear', desc: '清屏并开始新对话' },
  { name: 'model', desc: '选择模型和推理强度', picker: true },
  { name: 'resume', desc: '续接保存的会话', picker: true },
  { name: 'rename', desc: '重命名当前会话' },
];

function createChatFixture(t, { managed = true, engine = 'claude', isMac = true } = {}) {
  const dom = createDOM();
  const { document, window, Node } = dom;
  Node.prototype.insertBefore = function (node, before) {
    if (node === before) return node;
    node.remove();
    const at = before == null ? this.childNodes.length : this.childNodes.indexOf(before);
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node);
    node.parentNode = this;
    return node;
  };
  Node.prototype.replaceWith = function (node) { this.parentNode.insertBefore(node, this); this.remove(); };
  Node.prototype.after = function (node) { this.parentNode.insertBefore(node, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null); };
  Object.defineProperty(Node.prototype, 'ownerDocument', { get: () => document });
  Object.defineProperty(Node.prototype, 'childElementCount', { get: () => this.children.length });
  document.head = document.createElement('head'); document.prepend(document.head);
  document.getSelection = () => null;
  window.localStorage = dom.storage;

  const utilSrc = readJS('util.js');
  const slice = (text, from, to) => text.slice(text.indexOf(from), text.indexOf(to, text.indexOf(from)));
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'))
    + slice(utilSrc, 'function listen(', '\nconst OPAQUE')
    + unmodule(slice(utilSrc, 'export class Emitter', '\nexport const bus'));

  const delivered = [], replies = [], switchedModels = [], terminalModels = [], cancelDialogCalls = [], copied = [], toasts = [], historyOpens = [], usageOpens = [];
  let deliverResult = { ok: true, delivered: true };
  let cancelDialogResult = { sent: true };
  let pageData = { identity: { engine, session: 's-1', ...(managed ? { run: 'run-1' } : { pid: 101, start: '100', started: '2026-01-01T00:00:00Z' }) }, source: 'src-1', items: [], start: 0, end: 0, newer: false };
  const cards = new Map();
  if (managed) {
    cards.set('run-1', {
      run: 'run-1', terminal: 'pane-1', id: 's-1', engine, profile: engine === 'codex' ? 'Codex' : 'Claude Code',
      state: 'done', effort: 'high', cwd: '/repo/demo',
      usage: { model: engine === 'codex' ? 'gpt-5.4' : 'claude-sonnet-5-5', context: 40000, window: 200000, percent: 20, compactions: 1, cache: { hits: 8, misses: 2 } },
      modelSelection: engine === 'codex' ? 'gpt-5.4' : 'claude-sonnet-5-5',
    });
  }
  const api = {
    terminalChat: async (_id, q = {}) => (q.identity ? { identity: pageData.identity, end: pageData.end ?? 0 } : structuredClone(pageData)),
    agentApprovals: async () => ({ items: [] }),
    queue: async () => ({ run: 'run-1', items: [], later: [], sent: [] }),
    replyAgent: async (run, body, opts) => {
      replies.push({ run, body, opts });
      opts?.onDispatch?.();
      return { status: 'sent', id: body.questionID };
    },
    switchModel: async (run, model, opts) => {
      switchedModels.push({ run, model, opts });
      return { switched: true, model, message: `Set model to ${model}` };
    },
    terminalModel: async (id, body) => {
      terminalModels.push({ id, body });
      return { switched: true, model: body.model, message: `Set model to ${body.model}` };
    },
    cancelTerminalDialog: async (id, { target }) => {
      cancelDialogCalls.push({ id, target });
      return cancelDialogResult;
    },
  };

  class Observer {
    observe() {}
    disconnect() {}
  }

  const context = vm.createContext({
    ...dom, ...deliveryModel, ...ime, ...quote, ...drop, ...clip, ...xfer, ...usage, ...chatModelModel,
    CHAT_WORKING_ENTER_KEY, readWorkingEnterMode, writeWorkingEnterMode,
    isSlashCommandText, chatSlashMatches, resolveChatSendMode,
    reconcileChatReceipts, CHAT_DELIVERED_GRACE_MS, chatReceiptStatus, capChatReceipts, chatScope, nearChatBottom,
    projectChat, ChatWindow, askChoices, askLabels, questionFields, sendQuestionReply, messageQuote, MAX_CODE_CONTEXTS,
    slashTable: async (eng) => (eng === 'codex' ? CODEX_SLASH_TABLE : CLAUDE_SLASH_TABLE),
    chatElapsed: () => '12 秒', resolveToolFile: (_it, p) => ({ path: p, open: true }),
    chatToolNode: (it) => context.h('div.chat-tool', it.text || ''),
    renderMarkdown: (text) => [context.h('p', text)],
    isImage: () => false, fileURL: () => '', extractChatImagePaths: (t) => ({ paths: [], displayText: t }), chatImageURL: () => '',
    viewImage() {}, openLocalPath() {}, questionAnswered() {},
    copyText: (text, msg) => copied.push({ text, msg }),
    toast: (...args) => toasts.push(args),
    newAttemptID: () => `att-${Math.random().toString(36).slice(2, 8)}`,
    LINK_WAIT_MS: 1000,
    apiFor: () => api, approvalSnapshotVersion: () => 0, agentApprovalCard: () => context.h('div'),
    activeHostID: () => 'host-1', visiblePane: () => true, isMac, asset: (v) => v,
    app: { wsId: 'ws-1', home: '/home/dev', agents: { bound: () => cards } },
    IntersectionObserver: Observer, ResizeObserver: Observer,
    AbortController, FormData, URL, console, setTimeout, clearTimeout,
    requestAnimationFrame: (fn) => setTimeout(fn, 0), cancelAnimationFrame: (id) => clearTimeout(id),
    ChatNavigation: class { constructor() { this.el = context.h('div.nav'); this.panel = { hidden: true }; this.ime = ime.createImeGuard(); } reset() {} updateReady() {} pause() {} resume() {} dispose() {} open() {} },
    ChatRail: null,
  });
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter(); globalThis.icon = (n, cls='') => h('span', { class: cls ? 'i ' + cls : 'i', dataset: { icon: n } });`, context);
  const chatSrc = readJS('agent-chat.js')
    .replace(/^import .*;\n/gm, '')
    .replace('export class AgentChat', 'class AgentChat')
    .replace(/export function /g, 'function ')
    .replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
  vm.runInContext(`${chatSrc}\nglobalThis.AgentChat = AgentChat; globalThis.setChatDelivery = setChatDelivery;`, context);
  context.setChatDelivery(async (req) => {
    delivered.push(req);
    return typeof deliverResult === 'function' ? deliverResult(req) : deliverResult;
  });

  const pane = {
    hostID: 'host-1', ws: 'ws-1', id: 'pane-1', key: 'terminal:pane-1', ctx: 'root:/repo',
    agent: managed ? { run: 'run-1', engine } : null,
    info: {
      id: 'pane-1', cwd: '/repo/demo',
      unmanaged: managed ? null : { engine, state: 'done', effort: 'medium', usage: { model: 'claude-sonnet-5-5' }, session: { engine, id: 's-1', source: 'src-1', identity: pageData.identity } },
    },
    el: context.h('section.pane-term'), head: context.h('header', context.h('div.acts')), host: context.h('div'),
    markSeen() {}, flushOutbox() {}, ensureOpen() {}, refit() {}, focus() {},
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);
  const chat = new context.AgentChat(pane);
  chat.visible = true;
  chat.setActive(true, false);
  chat._loadHistoryModule = async () => ({ openAgentHistory: (opts) => historyOpens.push(opts) });
  chat._loadUsageModule = async () => ({ openUsagePanel: () => usageOpens.push(true) });
  t.after(() => { if (!chat.disposed) chat.dispose(); });
  return {
    dom, context, pane, chat, api, cards, delivered, replies, switchedModels, terminalModels,
    cancelDialogCalls, copied, toasts, historyOpens, usageOpens,
    setPage: (p) => { pageData = p; },
    setDeliverResult: (r) => { deliverResult = r; },
    setCancelDialogResult: (r) => { cancelDialogResult = r; },
  };
}

test('pure helpers: workingEnterMode storage, isSlashCommandText, chatSlashMatches pinning, resolveChatSendMode matrix', () => {
  const bag = new Map();
  const storage = { getItem: (k) => bag.get(k) ?? null, setItem: (k, v) => bag.set(k, String(v)) };
  assert.equal(readWorkingEnterMode(storage), 'cli');
  assert.equal(writeWorkingEnterMode(storage, 'queue'), 'queue');
  assert.equal(bag.get(CHAT_WORKING_ENTER_KEY), 'queue');
  assert.equal(readWorkingEnterMode(storage), 'queue');
  assert.equal(writeWorkingEnterMode(storage, 'bogus'), 'cli');
  assert.equal(readWorkingEnterMode(storage), 'cli');

  // isSlashCommandText matches single-line commands, rejects paths and multiline
  for (const ok of ['/compact', '/compact focus on auth', '/model claude-opus-5-5', '/my_skill:run arg1', '  /status  ']) {
    assert.equal(isSlashCommandText(ok), true, ok);
  }
  for (const bad of ['/tmp/foo', '/Users/a/b', '/etc/hosts', '/./run', '/../run', '/compact\nline2', 'hello /compact', '/', '/123', '']) {
    assert.equal(isSlashCommandText(bad), false, bad);
  }

  // chatSlashMatches pins top commands for Claude & Codex regardless of table order
  assert.deepEqual(chatSlashMatches(CLAUDE_SLASH_TABLE, '', 'claude').slice(0, 4).map((c) => c.name), ['compact', 'clear', 'model', 'effort']);
  assert.deepEqual(chatSlashMatches(CODEX_SLASH_TABLE, '', 'codex').slice(0, 4).map((c) => c.name), ['compact', 'clear', 'new', 'model']);
  assert.equal(chatSlashMatches(CLAUDE_SLASH_TABLE, 'cost', 'claude')[0]?.name, 'usage');
  assert.equal(chatSlashMatches(CLAUDE_SLASH_TABLE, 'cost', 'claude')[0]?.via, 'cost');

  // resolveChatSendMode Rule 1: Claude & Codex working + 'cli' + empty queue -> Enter steers, secondary is '排队'
  for (const eng of ['claude', 'codex']) {
    const r = resolveChatSendMode({ managed: true, engine: eng, card: { state: 'working' }, text: 'check tests', workingEnterMode: 'cli', isMac: true });
    assert.equal(r.enter, 'steer', eng);
    assert.equal(r.modEnter, 'queue');
    assert.equal(r.secondary.label, '排队');
    assert.equal(r.secondary.when, 'queue');
    assert.equal(r.interrupt.show, true);
    assert.equal(r.showEnterModeToggle, true);
    assert.equal(r.keyboardHint, 'Enter 发给 CLI · ⌘Enter 排队 · Shift+Enter 换行');
  }
  const winHint = resolveChatSendMode({ managed: true, engine: 'claude', card: { state: 'working' }, text: 'hi', workingEnterMode: 'cli', isMac: false });
  assert.equal(winHint.keyboardHint, 'Enter 发给 CLI · Ctrl+Enter 排队 · Shift+Enter 换行');

  // Rule 2: falls back to Enter -> 'auto' when queue mode, pending Argo queue, slash, or Codex approvals restricted
  const qMode = resolveChatSendMode({ managed: true, engine: 'claude', card: { state: 'working' }, text: 'hi', workingEnterMode: 'queue', isMac: true });
  assert.equal(qMode.enter, 'auto');
  assert.equal(qMode.secondary.label, '插话');
  assert.equal(qMode.secondary.disabled, false);

  const pendingQ = resolveChatSendMode({ managed: true, engine: 'claude', card: { state: 'working', queued: 1 }, text: 'hi', workingEnterMode: 'cli', isMac: true });
  assert.equal(pendingQ.enter, 'auto', 'FIFO preserved when Argo queue has pending items');
  assert.equal(pendingQ.secondary.label, '插话');
  assert.equal(pendingQ.secondary.disabled, false, 'user can still jump Argo queue with 插话');

  const slashWorking = resolveChatSendMode({ managed: true, engine: 'claude', card: { state: 'working' }, text: '/compact', workingEnterMode: 'cli', isMac: true });
  assert.equal(slashWorking.enter, 'auto', 'slash commands never steer');
  assert.equal(slashWorking.secondary.disabled, true);
  assert.equal(slashWorking.interrupt.disabled, true);

  const codexRestricted = resolveChatSendMode({ managed: true, engine: 'codex', card: { state: 'working', permission: 'ask' }, text: 'hi', workingEnterMode: 'cli', isMac: true });
  assert.equal(codexRestricted.enter, 'auto');
  assert.equal(codexRestricted.secondary.disabled, true);

  // Rule 3a: Waiting single-choice question -> Enter replies directly, secondary is '排队'
  const askCard = { state: 'waiting', ask: { kind: 'question', questionID: 'q1', text: 'Continue?', options: ['Yes', 'No'] } };
  const replyMode = resolveChatSendMode({ managed: true, engine: 'claude', card: askCard, text: 'Yes', isMac: true });
  assert.equal(replyMode.enter, 'reply');
  assert.equal(replyMode.canDirectReply, true);
  assert.equal(replyMode.secondary.label, '排队');
  assert.equal(replyMode.secondary.when, 'queue');
  assert.equal(replyMode.keyboardHint, 'Enter 回复此问题 · ⌘Enter 回答后排队 · Shift+Enter 换行');

  // Rule 3b: Waiting with attachments, slash, permission prompt, or terminalOnly -> never direct reply
  assert.equal(resolveChatSendMode({ managed: true, engine: 'claude', card: askCard, text: 'Yes', hasAttachments: true }).enter, 'auto');
  assert.equal(resolveChatSendMode({ managed: true, engine: 'claude', card: askCard, text: '/status' }).enter, 'auto');
  assert.equal(resolveChatSendMode({ managed: true, engine: 'claude', card: { state: 'waiting', ask: { kind: 'permission', questionID: 'p1' } }, text: 'Yes' }).enter, 'auto');
  assert.equal(resolveChatSendMode({ managed: true, engine: 'codex', card: { state: 'waiting', ask: { kind: 'question', questionID: 'q2', terminalOnly: '请在终端审批' } }, text: 'Yes' }).enter, 'auto');
});

test('reconcileChatReceipts Pass 0 clears slash receipts immediately on post-boundary events while preserving pre-boundary and idle-grace guards', () => {
  const id = { run: 'r1', engine: 'claude', session: 's1' };
  const mk = (extra) => ({ id: 'a1', text: '/compact', kind: 'delivered', status: '已投递', boundaryOffset: 200, deliveredAt: 1000, context: { identity: id, source: 'src1' }, ...extra });

  // Pre-boundary compact event must NOT clear.
  const pre = reconcileChatReceipts([mk()], [{ id: 'ev0', offset: 150, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' }], { identity: id, source: 'src1', now: 2000 });
  assert.equal(pre.changed, false);
  assert.equal(pre.remaining.length, 1);

  // One native event confirms only one send, including across a replayed page.
  const compactRows = [{ id: 'ev1', offset: 200, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文 · 压缩前 50000 tokens' }];
  const compactClaimed = new Map();
  const hitCompact = reconcileChatReceipts(
    [mk({ id: 'c1', text: '/compact' }), mk({ id: 'c2', text: '/compact focus on auth' })],
    compactRows,
    { identity: id, source: 'src1', claimed: compactClaimed, now: 2000 },
  );
  assert.equal(hitCompact.changed, true);
  assert.deepEqual(hitCompact.remaining.map((r) => r.id), ['c2']);
  const replayCompact = reconcileChatReceipts(hitCompact.remaining, compactRows, { identity: id, source: 'src1', claimed: compactClaimed, now: 2001 });
  assert.equal(replayCompact.changed, false);
  assert.deepEqual(replayCompact.remaining.map((r) => r.id), ['c2']);
  const lateCompact = reconcileChatReceipts(
    replayCompact.remaining,
    [...compactRows, { id: 'ev1b', offset: 210, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' }],
    { identity: id, source: 'src1', claimed: compactClaimed, now: 2002 },
  );
  assert.equal(lateCompact.remaining.length, 0);

  // Claude emits command + compact_boundary for one invocation; they are not two sends.
  const compactInvocationRows = [
    { id: 'ev1c', offset: 220, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'ev1d', offset: 230, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' },
  ];
  const invocationClaimed = new Map();
  const oneInvocation = reconcileChatReceipts(
    [mk({ id: 'ic1', text: '/compact' }), mk({ id: 'ic2', text: '/compact' })],
    compactInvocationRows,
    { identity: id, source: 'src1', claimed: invocationClaimed, now: 2000 },
  );
  assert.deepEqual(oneInvocation.remaining.map((r) => r.id), ['ic2']);
  const replayInvocation = reconcileChatReceipts(oneInvocation.remaining, compactInvocationRows, { identity: id, source: 'src1', claimed: invocationClaimed, now: 2001 });
  assert.deepEqual(replayInvocation.remaining.map((r) => r.id), ['ic2']);
  const secondInvocation = reconcileChatReceipts(
    replayInvocation.remaining,
    [
      ...compactInvocationRows,
      { id: 'ev1e', offset: 240, type: 'event', role: 'system', name: 'command', text: '/compact' },
      { id: 'ev1f', offset: 250, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' },
    ],
    { identity: id, source: 'src1', claimed: invocationClaimed, now: 2002 },
  );
  assert.equal(secondInvocation.remaining.length, 0);

  // The real projection also emits [compact, command, output]. Across split
  // polls and replay, only the manual boundary consumes one of two sends.
  const reverseRows = [
    { id: 'rcb1', offset: 260, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' },
    { id: 'rcmd1', offset: 270, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'rout1', offset: 280, type: 'event', role: 'system', name: 'command_output', text: 'Compacted' },
  ];
  const reverseClaimed = new Map();
  const reverseFirst = reconcileChatReceipts(
    [mk({ id: 'rc1', text: '/compact' }), mk({ id: 'rc2', text: '/compact' })],
    reverseRows.slice(0, 1),
    { identity: id, source: 'src1', claimed: reverseClaimed, now: 2000 },
  );
  assert.deepEqual(reverseFirst.remaining.map((r) => r.id), ['rc2']);
  const reverseLateCommand = reconcileChatReceipts(reverseFirst.remaining, reverseRows, { identity: id, source: 'src1', claimed: reverseClaimed, now: 2001 });
  assert.deepEqual(reverseLateCommand.remaining.map((r) => r.id), ['rc2']);
  const reverseReplay = reconcileChatReceipts(reverseLateCommand.remaining, reverseRows, { identity: id, source: 'src1', claimed: reverseClaimed, now: 2002 });
  assert.deepEqual(reverseReplay.remaining.map((r) => r.id), ['rc2']);
  const reverseSecond = reconcileChatReceipts(
    reverseReplay.remaining,
    [
      ...reverseRows,
      { id: 'rcb2', offset: 290, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' },
      { id: 'rcmd2', offset: 300, type: 'event', role: 'system', name: 'command', text: '/compact' },
      { id: 'rout2', offset: 310, type: 'event', role: 'system', name: 'command_output', text: 'Compacted' },
    ],
    { identity: id, source: 'src1', claimed: reverseClaimed, now: 2003 },
  );
  assert.equal(reverseSecond.remaining.length, 0, 'the second real compaction confirms the second send');

  // The forward direction likewise waits for its boundary, even across polls.
  const forwardRows = [
    { id: 'fcmd1', offset: 320, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'fcb1', offset: 330, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' },
    { id: 'fout1', offset: 340, type: 'event', role: 'system', name: 'command_output', text: 'Compacted' },
  ];
  const forwardClaimed = new Map();
  const forwardCommandOnly = reconcileChatReceipts(
    [mk({ id: 'fc1', text: '/compact' }), mk({ id: 'fc2', text: '/compact' })],
    forwardRows.slice(0, 1),
    { identity: id, source: 'src1', claimed: forwardClaimed, now: 2000 },
  );
  assert.deepEqual(forwardCommandOnly.remaining.map((r) => r.id), ['fc1', 'fc2']);
  const forwardBoundary = reconcileChatReceipts(forwardCommandOnly.remaining, forwardRows, { identity: id, source: 'src1', claimed: forwardClaimed, now: 2001 });
  assert.deepEqual(forwardBoundary.remaining.map((r) => r.id), ['fc2']);
  const forwardReplay = reconcileChatReceipts(forwardBoundary.remaining, forwardRows, { identity: id, source: 'src1', claimed: forwardClaimed, now: 2002 });
  assert.deepEqual(forwardReplay.remaining.map((r) => r.id), ['fc2']);

  // An automatic boundary neither confirms nor consumes the adjacent manual command.
  const autoRows = [
    { id: 'acb', offset: 350, type: 'event', role: 'system', name: 'compact', text: '已自动压缩上下文 · 压缩前 100000 tokens' },
    { id: 'acmd', offset: 360, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'aout', offset: 370, type: 'event', role: 'system', name: 'command_output', text: 'Compacted\nManual summary' },
  ];
  const autoClaimed = new Map();
  const autoOnly = reconcileChatReceipts(
    [mk({ id: 'ac1', text: '/compact' }), mk({ id: 'ac2', text: '/compact' })],
    autoRows,
    { identity: id, source: 'src1', claimed: autoClaimed, now: 2000 },
  );
  assert.deepEqual(autoOnly.remaining.map((r) => r.id), ['ac1', 'ac2']);
  const manualAfterAutoRows = [...autoRows, { id: 'amcb', offset: 380, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文 · 压缩前 200000 tokens' }];
  const manualAfterAuto = reconcileChatReceipts(autoOnly.remaining, manualAfterAutoRows, { identity: id, source: 'src1', claimed: autoClaimed, now: 2001 });
  assert.deepEqual(manualAfterAuto.remaining.map((r) => r.id), ['ac2']);
  const autoReplay = reconcileChatReceipts(manualAfterAuto.remaining, manualAfterAutoRows, { identity: id, source: 'src1', claimed: autoClaimed, now: 2002 });
  assert.deepEqual(autoReplay.remaining.map((r) => r.id), ['ac2']);

  // Matching command event clears only that command, not a different pending slash command.
  const cmdMatch = reconcileChatReceipts(
    [mk({ id: 's1', text: '/context' }), mk({ id: 's2', text: '/effort high' })],
    [{ id: 'ev2', offset: 250, type: 'event', role: 'system', name: 'command', text: '/context' }],
    { identity: id, source: 'src1', now: 2000 },
  );
  assert.equal(cmdMatch.changed, true);
  assert.deepEqual(cmdMatch.remaining.map((r) => r.id), ['s2']);

  // A command's output belongs to that invocation, not to a different pending command.
  const cmdWithOutput = reconcileChatReceipts(
    [mk({ id: 's1', text: '/context' }), mk({ id: 's2', text: '/effort high' })],
    [
      { id: 'ev2a', offset: 250, type: 'event', role: 'system', name: 'command', text: '/context' },
      { id: 'ev2b', offset: 260, type: 'event', role: 'system', name: 'command_output', text: 'Context: 42k / 200k' },
    ],
    { identity: id, source: 'src1', now: 2000 },
  );
  assert.equal(cmdWithOutput.changed, true);
  assert.deepEqual(cmdWithOutput.remaining.map((r) => r.id), ['s2']);

  // Bare output has no command/attempt identity, so it cannot confirm any send.
  const outMatch = reconcileChatReceipts(
    [mk({ id: 's2', text: '/effort high' })],
    [{ id: 'ev3', offset: 260, type: 'event', role: 'system', name: 'command_output', text: 'Set effort level to high' }],
    { identity: id, source: 'src1', now: 2000 },
  );
  assert.equal(outMatch.changed, false);
  assert.deepEqual(outMatch.remaining.map((r) => r.id), ['s2']);

  // Bare output has no command/attempt identity: never guess between two commands.
  const ambiguousOut = reconcileChatReceipts(
    [mk({ id: 'am1', text: '/model sonnet' }), mk({ id: 'am2', text: '/effort high' })],
    [{ id: 'ev4', offset: 270, type: 'event', role: 'system', name: 'command_output', text: 'Set effort level to high' }],
    { identity: id, source: 'src1', now: 2000 },
  );
  assert.equal(ambiguousOut.changed, false);
  assert.deepEqual(ambiguousOut.remaining.map((r) => r.id), ['am1', 'am2']);

  // Repeated command-specific confirmations remain one-to-one across incremental polls.
  const commandRows = [
    { id: 'ev5a', offset: 280, type: 'event', role: 'system', name: 'command', text: '/effort high' },
    { id: 'ev5b', offset: 290, type: 'event', role: 'system', name: 'command', text: '/effort high' },
  ];
  const commandClaimed = new Map();
  const firstCommand = reconcileChatReceipts(
    [mk({ id: 'o1', text: '/effort high' }), mk({ id: 'o2', text: '/effort high' })],
    commandRows.slice(0, 1),
    { identity: id, source: 'src1', claimed: commandClaimed, now: 2000 },
  );
  assert.deepEqual(firstCommand.remaining.map((r) => r.id), ['o2']);
  const secondCommand = reconcileChatReceipts(firstCommand.remaining, commandRows, { identity: id, source: 'src1', claimed: commandClaimed, now: 2001 });
  assert.equal(secondCommand.remaining.length, 0);

  // Empty rows still retains /compact until idle grace expires.
  const emptyWait = reconcileChatReceipts([mk()], [], { identity: id, source: 'src1', now: 2000, working: false });
  assert.equal(emptyWait.remaining.length, 1);
  const emptyGrace = reconcileChatReceipts([mk()], [], { identity: id, source: 'src1', now: 1000 + CHAT_DELIVERED_GRACE_MS, working: false });
  assert.equal(emptyGrace.remaining.length, 0);
});

test('projectChat projects event rows top-level, pairs adjacent command + command_output, and caches by row identity', () => {
  const a1 = { id: 'a1', offset: 10, type: 'message', role: 'assistant', text: 'before' };
  const compact = { id: 'ev-c', offset: 20, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' };
  const cmd = { id: 'ev-cmd', offset: 30, type: 'event', role: 'system', name: 'command', text: '/context', at: '2026-12-08T00:00:01Z' };
  const out = { id: 'ev-out', offset: 40, type: 'event', role: 'system', name: 'command_output', text: 'Context: 42k / 200k', failed: false, at: '2026-12-08T00:00:02Z' };
  const errOut = { id: 'ev-err', offset: 50, type: 'event', role: 'system', name: 'command_output', text: 'Unknown command', failed: true };
  const a2 = { id: 'a2', offset: 60, type: 'message', role: 'assistant', text: 'after' };

  // Poll 1: command without output yet -> standalone command event; flushes assistant turn a1.
  const p1 = projectChat([a1, compact, cmd]);
  assert.deepEqual(p1.groups.map((g) => g.kind), ['assistant', 'event', 'event']);
  assert.equal(p1.groups[1].name, 'compact');
  assert.equal(p1.groups[2].name, 'command');
  assert.equal(p1.groups[2].command, '/context');
  assert.equal(p1.groups[2].text, '');

  // Poll 2: command_output arrives -> pairs with cmd, reuses compact by identity, starts new assistant turn a2!
  const p2 = projectChat([a1, compact, cmd, out, errOut, a2], p1);
  assert.deepEqual(p2.groups.map((g) => g.kind), ['assistant', 'event', 'event', 'event', 'assistant']);
  assert.equal(p2.groups[1], p1.groups[1], 'unchanged compact event keeps O(1) reference identity');
  assert.notEqual(p2.groups[2], p1.groups[2], 'command group invalidates once paired with output');
  assert.equal(p2.groups[2].id, 'ev-cmd');
  assert.equal(p2.groups[2].command, '/context');
  assert.equal(p2.groups[2].text, 'Context: 42k / 200k');
  assert.deepEqual(p2.groups[2].mergedIds, ['ev-cmd', 'ev-out']);
  assert.equal(p2.groups[3].name, 'command_output');
  assert.equal(p2.groups[3].failed, true);

  // Poll 3: unchanged poll preserves paired event group reference identity.
  const p3 = projectChat([a1, compact, cmd, out, errOut, a2], p2);
  assert.equal(p3.groups[2], p2.groups[2]);
  assert.equal(p3.groups[3], p2.groups[3]);
});

test('AgentChat renders event rows (compact, short command, collapsible long stderr), compacting status, fresh empty & Codex /new unlock', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  // 1. Fresh empty page unlocks input immediately with zero waiting block.
  f.setPage({ identity: { run: 'run-1', engine: 'claude', session: 's-fresh' }, source: 'src-fresh', fresh: true, items: [], start: 0, end: 0, newer: false });
  await f.chat.load('latest');
  assert.equal(f.chat.waiting, false);
  assert.equal(f.chat.input.disabled, false);
  assert.equal(f.chat.empty.hidden, false);
  assert.match(f.chat.emptyTitle.textContent, /Claude/);

  // 2. Event rows render compact pill, short command pill, and collapsible <details> on multi-line stderr.
  const longStderr = 'line 1 error details\nline 2 stack trace\nline 3 more info';
  f.setPage({
    identity: f.chat.identity, source: 'src-fresh', start: 0, end: 100, newer: false,
    items: [
      { id: 'ev1', offset: 10, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文 · 压缩前 12000 tokens' },
      { id: 'ev2', offset: 20, type: 'event', role: 'system', name: 'command', text: '/effort high' },
      { id: 'ev3', offset: 30, type: 'event', role: 'system', name: 'command_output', text: 'Set effort level to high', failed: false },
      { id: 'ev4', offset: 40, type: 'event', role: 'system', name: 'command_output', text: longStderr, failed: true },
    ],
  });
  await f.chat.load('latest');
  const evNodes = f.chat.list.querySelectorAll('.chat-event');
  assert.equal(evNodes.length, 3);
  assert.equal(evNodes[0].dataset.event, 'compact');
  assert.match(evNodes[0].textContent, /已手动压缩上下文 · 压缩前 1\.2 万/);
  assert.equal(evNodes[0].querySelector('.chat-event-pill'), null, 'Option A compact divider uses minimalist hairline without pill');
  assert.ok(evNodes[0].querySelector('.chat-event-compact-row'));
  assert.equal(evNodes[1].dataset.event, 'command');
  assert.equal(evNodes[1].dataset.failed, 'false');
  assert.equal(evNodes[1].querySelector('details'), null, 'short 1-line command output stays compact');
  assert.match(evNodes[1].textContent, /\/effort high/);
  assert.equal(evNodes[2].dataset.event, 'command_output');
  assert.equal(evNodes[2].dataset.failed, 'true');
  assert.ok(evNodes[2].querySelector('details.chat-event-details'), 'multi-line output renders collapsible <details>');

  // 3. Compacting status shows 正在压缩上下文… without falling back to stateStartedAt, and shows elapsed only when compactingAt is set.
  f.chat.renderRun({ state: 'done', compacting: true, stateStartedAt: '2026-12-08T00:00:00Z', stateAt: '2026-12-08T00:00:00Z' });
  assert.equal(f.chat.runStatus.hidden, false);
  assert.equal(f.chat.runText.textContent, '正在压缩上下文…', 'never fall back to stateStartedAt/stateAt when compactingAt is absent');
  f.chat.renderRun({ state: 'done', compacting: true, compactingAt: new Date(Date.now() - 5000).toISOString(), stateStartedAt: '2026-12-08T00:00:00Z' });
  assert.match(f.chat.runText.textContent, /^正在压缩上下文… · 已用时 \d+ 秒$/);

  // 4. Identity change (after /clear) clears delivered slash receipt immediately without failing it.
  f.chat.input.value = '/clear';
  f.chat.updateComposer();
  await f.chat.send('auto');
  await flush();
  assert.equal(f.chat.pending.length, 1);
  assert.equal(f.chat.pending[0].text, '/clear');
  f.setPage({ identity: { run: 'run-1', engine: 'claude', session: 's-after-clear' }, source: 'src-fresh', fresh: true, items: [], start: 0, end: 0, newer: false });
  await f.chat.load('latest');
  assert.equal(f.chat.pending.length, 0, 'delivered /clear receipt cleared immediately on identity rotation');

  // 5. Unbound writable Codex (before first turn) keeps input enabled and sends WITHOUT target!
  const cx = createChatFixture(t, { managed: true, engine: 'codex' });
  cx.setPage({ waiting: '正在等待当前 CLI 的原生会话记录', writable: true, fresh: true, engine: 'codex', run: 'run-1', items: [] });
  await cx.chat.load('latest');
  assert.equal(cx.chat.identity ?? null, null);
  assert.deepEqual(JSON.parse(JSON.stringify(cx.chat.unboundWritable)), { engine: 'codex', run: 'run-1' });
  assert.equal(cx.chat.input.disabled, false);
  cx.chat.input.value = 'first codex message';
  cx.chat.updateComposer();
  assert.equal(cx.chat.sendBtn.disabled, false);
  await cx.chat.send();
  await flush();
  assert.equal(cx.delivered.length, 1);
  assert.equal(cx.delivered[0].target, undefined, 'unbound writable Codex sends without target');
  assert.equal(cx.delivered[0].run, 'run-1');

  // 6. Rollout binds with echoed first message (reconciles unbound receipt!), then Codex /new clears displayed list, shows cleared banner, clears receipt, keeps input enabled.
  cx.setPage({ identity: { run: 'run-1', engine: 'codex', session: 'cx-1' }, source: 'cx-src', items: [{ id: 'u1', offset: 0, type: 'message', role: 'user', text: 'first codex message' }], start: 0, end: 10, newer: false });
  await cx.chat.load('latest');
  assert.equal(cx.chat.pending.length, 0, 'first unbound Codex message reconciles automatically once rollout binds');
  assert.equal(cx.chat.list.children.length, 1);
  cx.chat.input.value = '/new';
  cx.chat.updateComposer();
  await cx.chat.send();
  await flush();
  assert.equal(cx.chat.pending.length, 0, 'Codex /new receipt cleared immediately');
  assert.equal(cx.chat.list.children.length, 0, 'displayed list cleared on Codex /new');
  assert.equal(cx.chat.clearedBar.hidden, false);
  assert.equal(cx.chat.input.disabled, false);
});

test('AgentChat slash menu, all 6 native Picker handlers (ZERO auto-switch to terminal), attachment guard, and never-steer guard', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  await f.chat.load('latest');
  let activeSwitches = 0;
  const origSetActive = f.chat.setActive.bind(f.chat);
  f.chat.setActive = (active, user) => {
    if (!active) activeSwitches++;
    return origSetActive(active, user);
  };
  let modelOpened = [];
  f.chat.changeModel = async (retry, opts) => { modelOpened.push({ retry, opts }); };

  // 1. Typing '/' opens slash menu with pinned order; '/tmp/foo' closes it; '/' button toggles it.
  f.chat.input.value = '/';
  f.chat.input.selectionStart = 1;
  f.dom.dispatch(f.chat.input, 'input');
  await flush();
  assert.equal(f.chat.slashMenu.hidden, false);
  assert.deepEqual(
    f.chat.slashMenu.querySelectorAll('.chat-slash-item').slice(0, 4).map((el) => el.dataset.command),
    ['compact', 'clear', 'model', 'effort'],
  );
  // ArrowDown moves selection, Tab fills '/clear ', Escape closes without touching draft.
  f.dom.dispatch(f.chat.input, 'keydown', { key: 'ArrowDown' });
  assert.equal(f.chat.slashIndex, 1);
  f.dom.dispatch(f.chat.input, 'keydown', { key: 'Tab' });
  assert.equal(f.chat.input.value, '/clear ');
  assert.equal(f.chat.slashMenu.hidden, true);
  // Filesystem path does not open slash menu.
  f.chat.input.value = '/tmp/foo';
  f.chat.input.selectionStart = 8;
  f.dom.dispatch(f.chat.input, 'input');
  await flush();
  assert.equal(f.chat.slashMenu.hidden, true);
  // Typing '/' opens slash menu without needing a toolbar button; Escape closes cleanly.
  assert.equal(f.chat.slashBtn, undefined);
  f.chat.input.value = '/';
  f.chat.input.selectionStart = 1;
  f.dom.dispatch(f.chat.input, 'input');
  await flush();
  assert.equal(f.chat.slashMenu.hidden, false);
  f.dom.dispatch(f.chat.input, 'keydown', { key: 'Escape' });
  assert.equal(f.chat.slashMenu.hidden, true);
  f.chat.input.value = '';

  // 2. Native handler 1: /model (no args) opens model picker; /model <id> (idle) switches in-place.
  f.chat.input.value = '/model';
  f.chat.updateComposer();
  await f.chat.send();
  assert.equal(modelOpened.length, 1);
  assert.equal(f.delivered.length, 0);
  assert.equal(f.chat.pending.length, 0);
  assert.equal(activeSwitches, 0);

  f.chat.input.value = '/model claude-opus-5-5';
  f.chat.updateComposer();
  await f.chat.send();
  assert.equal(f.switchedModels.length, 1);
  assert.equal(f.switchedModels[0].model, 'claude-opus-5-5');
  assert.equal(f.switchedModels[0].opts.resume, false);
  assert.equal(f.delivered.length, 0);
  assert.equal(activeSwitches, 0);

  // 3. Native handler 2: /effort (no args) opens inline effort popover with current effort marked; clicking option sends /effort max.
  f.chat.input.value = '/effort';
  f.chat.updateComposer();
  await f.chat.send();
  assert.equal(f.chat.effortPopover.hidden, false);
  assert.equal(f.delivered.length, 0);
  assert.equal(f.chat.effortPopover.querySelector('[data-effort="high"]').getAttribute('aria-current'), 'true');
  f.chat.effortPopover.querySelector('[data-effort="max"]').click();
  await flush();
  assert.equal(f.chat.effortPopover.hidden, true);
  assert.equal(f.delivered.at(-1).text, '/effort max');
  assert.equal(f.delivered.at(-1).when, 'auto');
  assert.equal(activeSwitches, 0);

  // 4. Native handler 3: /usage, /cost, /stats render inline usage card with 打开用量统计 button.
  const deliveredBeforeUsage = f.delivered.length;
  for (const cmd of ['/usage', '/cost', '/stats']) {
    f.chat.input.value = cmd;
    f.chat.updateComposer();
    await f.chat.send();
    const card = f.chat.inlineCardHost.querySelector('.chat-inline-card[data-card="usage"]');
    assert.ok(card, `${cmd} renders inline usage card`);
    assert.match(card.textContent, /claude-sonnet-5-5/);
  }
  f.chat.inlineCardHost.querySelector('.chat-inline-action').click();
  await flush();
  assert.equal(f.usageOpens.length, 1);
  assert.equal(f.delivered.length, deliveredBeforeUsage, '/usage never writes to PTY');
  assert.equal(activeSwitches, 0);

  // 5. Native handler 4: /status renders inline status card with effort, session copy, and compacting flag.
  f.cards.get('run-1').compacting = true;
  f.chat.input.value = '/status';
  f.chat.updateComposer();
  await f.chat.send();
  const statusCard = f.chat.inlineCardHost.querySelector('.chat-inline-card[data-card="status"]');
  assert.ok(statusCard);
  assert.match(statusCard.textContent, /high/);
  assert.match(statusCard.textContent, /正在压缩上下文/);
  statusCard.querySelector('.chat-inline-copy').click();
  assert.equal(f.copied.at(-1).text, 's-1');
  assert.equal(f.delivered.length, deliveredBeforeUsage);
  assert.equal(activeSwitches, 0);

  // 6. Native handler 5: /resume & /continue open native agent history filtered to engine.
  for (const cmd of ['/resume', '/continue']) {
    f.chat.input.value = cmd;
    f.chat.updateComposer();
    await f.chat.send();
  }
  assert.deepEqual(JSON.parse(JSON.stringify(f.historyOpens)), [{ engine: 'claude' }, { engine: 'claude' }]);
  assert.equal(f.delivered.length, deliveredBeforeUsage);
  assert.equal(activeSwitches, 0);

  // 7. Native handler 6: /permissions renders inline terminal-dialog card (ZERO auto-switch); 发 Esc 取消 calls cancelTerminalDialog; only explicit click switches!
  f.chat.input.value = '/permissions';
  f.chat.updateComposer();
  await f.chat.send();
  const dlgCard = f.chat.inlineCardHost.querySelector('.chat-inline-card[data-card="terminal-dialog"]');
  assert.ok(dlgCard);
  assert.equal(activeSwitches, 0, '/permissions MUST NEVER auto-switch to terminal');
  const btns = [...dlgCard.querySelectorAll('.chat-inline-action')];
  assert.deepEqual(btns.map((b) => b.textContent), ['切到终端操作', '发 Esc 取消']);
  btns[1].click();
  await flush();
  assert.equal(f.cancelDialogCalls.length, 1);
  assert.match(f.chat.notice.textContent, /已发送 Esc 取消终端对话框/);
  assert.equal(activeSwitches, 0);

  // Delivery refusal code === 'dialog' also shows inline card with zero auto-switch!
  f.setDeliverResult({ ok: false, notSent: true, code: 'dialog', error: '终端正显示确认框' });
  f.chat.input.value = 'hello';
  f.chat.updateComposer();
  await f.chat.send();
  await flush();
  assert.ok(f.chat.inlineCardHost.querySelector('.chat-inline-card[data-card="terminal-dialog"]'));
  assert.equal(activeSwitches, 0, 'dialog refusal MUST NEVER auto-switch to terminal');

  // 8. Attachment guard blocks slash command without clearing input or attachments.
  f.setDeliverResult({ ok: true, delivered: true });
  f.chat.attachments = [{ kind: 'file', label: 'a.txt', text: '文件引用：@/repo/a.txt' }];
  f.chat.input.value = '/compact';
  f.chat.updateComposer();
  const countBeforeGuard = f.delivered.length;
  await f.chat.send();
  assert.equal(f.delivered.length, countBeforeGuard);
  assert.equal(f.chat.input.value, '/compact', 'input preserved on attachment guard');
  assert.equal(f.chat.attachments.length, 1, 'attachments preserved on attachment guard');
  assert.match(f.chat.notice.textContent, /斜杠命令不能携带附件或引用/);

  // 9. Never-steer guard: while working in 'cli' mode, /compact sends when: 'auto' (never 'steer')!
  f.chat.attachments = [];
  f.cards.get('run-1').state = 'working';
  f.cards.get('run-1').compacting = false;
  f.chat.input.value = '/compact';
  f.chat.updateComposer();
  f.dom.dispatch(f.chat.input, 'keydown', { key: 'Enter' });
  await flush();
  assert.equal(f.delivered.at(-1).text, '/compact');
  assert.equal(f.delivered.at(-1).when, 'auto');
});

test('AgentChat waiting single-choice question replies directly on Enter via replyAgent and queues on Mod+Enter', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude', isMac: true });
  await f.chat.load('latest');
  f.cards.get('run-1').state = 'waiting';
  f.cards.get('run-1').ask = { kind: 'question', questionID: 'q-42', text: 'Apply patch?', options: ['Yes', 'No'] };
  f.chat.input.value = '  Yes  ';
  f.chat.updateComposer();
  f.chat.renderQuestion();
  assert.equal(f.chat.interjectBtn.textContent, '排队');
  assert.equal(f.chat.interjectBtn.dataset.when, 'queue');
  assert.match(f.chat.keyboardHint.textContent, /Enter 回复此问题/);

  // Bare Enter calls replyAgent with normalized option label and NEVER posts to /queue.
  f.dom.dispatch(f.chat.input, 'keydown', { key: 'Enter' });
  await flush();
  assert.equal(f.replies.length, 1);
  assert.equal(f.replies[0].run, 'run-1');
  assert.equal(f.replies[0].body.questionID, 'q-42');
  assert.equal(f.replies[0].body.text, 'Yes');
  assert.equal(f.delivered.length, 0, 'waiting direct reply never posts to /queue');
  assert.equal(f.chat.input.value, '');
  assert.equal(f.chat.answeredQuestion, 'q-42');

  // New waiting question + Mod+Enter queues instead of replying.
  f.cards.get('run-1').ask = { kind: 'question', questionID: 'q-43', text: 'Next?', options: ['A', 'B'] };
  f.chat.input.value = 'follow up after answer';
  f.chat.updateComposer();
  f.dom.dispatch(f.chat.input, 'keydown', { key: 'Enter', metaKey: true });
  await flush();
  assert.equal(f.replies.length, 1);
  assert.equal(f.delivered.length, 1);
  assert.equal(f.delivered[0].when, 'queue');
});

test('placeQuote routes to active Chat UI addQuoteChip (managed & unmanaged) and terminals.js unmanagedSignature tracks model/compacting/effort', async () => {
  // 1. Verify unmanagedSignature in terminals.js reacts to usage.model, compacting, and effort.
  const termSrc = readJS('terminals.js');
  const sigLine = termSrc.match(/^const unmanagedSignature = .*;$/m)?.[0];
  assert.ok(sigLine, 'unmanagedSignature exists in terminals.js');
  const unmanagedSignature = vm.runInNewContext(`${sigLine}\nunmanagedSignature;`);
  const base = { engine: 'claude', state: 'done', usage: { model: 'claude-sonnet-5-5' }, compacting: false, compactingAt: '', effort: 'medium' };
  assert.notEqual(unmanagedSignature(base), unmanagedSignature({ ...base, usage: { model: 'claude-opus-5-5' } }));
  assert.notEqual(unmanagedSignature(base), unmanagedSignature({ ...base, compacting: true }));
  assert.notEqual(unmanagedSignature({ ...base, compacting: true }), unmanagedSignature({ ...base, compacting: true, compactingAt: '2026-12-10T01:02:03Z' }));
  assert.notEqual(unmanagedSignature(base), unmanagedSignature({ ...base, effort: 'high' }));

  // 2. Verify placeQuote routes directly to pane.chat.addQuoteChip when pane.chat.active is true.
  const quoteSrc = readJS('quote-to.js').replace(/^import .*;\n/gm, '').replace(/export async function/g, 'async function').replace(/export function/g, 'function');
  const addedChips = [], legacyQuotes = [], toasts = [];
  const chatPane = {
    id: 'p1', agent: { run: 'r1' }, isAgentPane: true,
    chat: { active: true, addQuoteChip: (q) => { addedChips.push(q); return true; } },
    label: () => 'Claude',
  };
  const scope = {
    document: { addEventListener() {} },
    app: { agents: new Map(), ui: { ctx: 'c' }, wsId: 'w' },
    paneOf: (id) => (id === 'p1' ? chatPane : null),
    addQuote: (...args) => { legacyQuotes.push(args); return true; },
    grantPageTo() {},
    toast: (msg) => toasts.push(msg),
    displayName: () => 'Claude',
    targetKey: (x) => x.terminal,
    contextMenu() {}, contextTerminals: () => [], allPanes: () => [], quoteTargetOrder: () => [], workspaceTerminals: () => [],
  };
  vm.runInNewContext(`${quoteSrc}\nglobalThis.placeQuote = placeQuote;`, scope);
  const ok = await scope.placeQuote('p1', { kind: 'requirements', label: '回顾要求', text: '1. 保留现有接口' });
  assert.equal(ok, true);
  assert.equal(addedChips.length, 1);
  assert.equal(addedChips[0].text, '1. 保留现有接口');
  assert.equal(legacyQuotes.length, 0, 'hidden .dq-composer addQuote must not be used when Chat UI is active');
});

test('chat-model.js: local candidate source badges, compatible profile switch, 0-turn Codex fresh restart, and unmanaged Codex modal', async () => {
  const modelSrc = readJS('chat-model.js').replace(/^import .*;\n/gm, '').replace('export async function', 'async function');
  const walk = (n) => (n && typeof n === 'object' ? [n, ...(n.children || []).flatMap(walk)] : []);
  const h = (selector, attrs, ...children) => {
    if (!attrs || typeof attrs !== 'object' || attrs.selector) { children.unshift(attrs); attrs = {}; }
    return { selector, value: attrs.value || '', attrs, children, focus() {} };
  };

  // Case A: Local candidates render Chinese source badges (never paths) and compatible profile triggers profile restart.
  let restartArgs = null, modalOpts = null;
  const replacement = { notice: {}, setActive() {} };
  const chatA = {
    p: { hostID: 'h1', ws: 'w1', id: 't1', agent: { run: 'r1', engine: 'claude' }, info: {} },
    identity: { run: 'r1', engine: 'claude', session: 's1' },
    pending: [], attachments: [], input: { value: '', selectionStart: 0 }, notice: {}, modelBtn: { disabled: false },
    sameSession: () => true, saveDraft() {}, modelDraftOwner: (o) => o, handoffModelDraft: () => ({ session: 's1' }),
    api: {
      agent: async () => ({ run: 'r1', terminal: 't1', id: 's1', engine: 'claude', profile: 'Claude', state: 'done', usage: { model: 'claude-sonnet-5-5' } }),
      terminalChatModels: async () => ({
        engine: 'claude', managed: true, profile: 'Claude',
        current: { observed: 'claude-sonnet-5-5', selection: 'claude-sonnet-5-5', effort: 'high' },
        canSwitchInPlace: true, canRestartFresh: false,
        candidates: [{ id: 'claude-opus-5-5', sources: ['settings', 'project_settings', 'recent_local'] }],
        profiles: [{ name: 'Claude Alt', command: 'claude-alt', models: ['claude-opus-5-5'], current: false }],
      }),
      restartAgent: async (run, body) => { restartArgs = { run, body }; return { terminal: { id: 't2' } }; },
    },
  };
  let ctlCloseValue = null;
  const scopeA = {
    h, bus: { emit() {} }, activeHostID: () => 'h1',
    app: { wsId: 'w1', agents: { bound: () => new Map([['r1', { state: 'done' }]]) } },
    allPanes: () => [{ hostID: 'h1', id: 't1' }, { hostID: 'h1', id: 't2', chat: replacement }],
    adoptTerminal() {}, swapTerminal: () => true, defaultSize: () => ({ cols: 80, rows: 24 }),
    ...chatModelModel,
    modal: async (options) => {
      modalOpts = options;
      options.init?.({ box: { classList: { add() {} } }, close: (v) => { ctlCloseValue = v; } });
      const profileBtn = walk(options.body).find((n) => n.selector === 'button.btn.sm.chat-model-profile-btn');
      assert.ok(profileBtn, 'compatible profile button rendered');
      profileBtn.attrs.onclick();
      return ctlCloseValue;
    },
  };
  vm.runInNewContext(`${modelSrc}\nglobalThis.switchChatModel = switchChatModel;`, scopeA);
  await scopeA.switchChatModel(chatA, { hostID: 'h1', ws: 'w1', run: 'r1', identity: chatA.identity });
  const serializedBody = JSON.stringify(modalOpts.body);
  assert.match(serializedBody, /设置/);
  assert.match(serializedBody, /项目设置/);
  assert.match(serializedBody, /本地常用/);
  assert.equal(restartArgs.body.profile, 'Claude Alt');
  assert.equal(restartArgs.body.force, false);

  // Case B: 0-turn Codex (canRestartFresh: true, identity: null) restarts with fresh: true!
  let freshRestartBody = null;
  const chatB = {
    ...chatA,
    p: { hostID: 'h1', ws: 'w1', id: 't1', agent: { run: 'r1', engine: 'codex' }, info: {} },
    identity: null,
    unboundWritable: { engine: 'codex', run: 'r1' },
    api: {
      agent: async () => ({ run: 'r1', terminal: 't1', id: '', engine: 'codex', profile: 'Codex', state: 'done' }),
      terminalChatModels: async () => ({
        engine: 'codex', managed: true, profile: 'Codex',
        current: { observed: '', selection: '', effort: '' },
        canSwitchInPlace: false, canRestartFresh: true,
        candidates: [{ id: 'gpt-5.4', sources: ['codex_config'] }],
        profiles: [],
      }),
      restartAgent: async (_run, body) => { freshRestartBody = body; return { terminal: { id: 't2' } }; },
    },
  };
  scopeA.modal = async (options) => {
    const input = walk(options.body).find((n) => n.selector === 'input.text');
    input.value = 'gpt-5.4';
    return options.buttons.find((b) => b.primary).onClick();
  };
  await scopeA.switchChatModel(chatB, { hostID: 'h1', ws: 'w1', run: 'r1', identity: null });
  assert.equal(freshRestartBody.model, 'gpt-5.4');
  assert.equal(freshRestartBody.fresh, true);
  assert.equal(freshRestartBody.target, undefined);
  assert.equal(freshRestartBody.force, false);

  // Case C: Unmanaged Codex opens informational modal with candidates and explicit '在终端打开 /model' button (cancel never switches to terminal).
  let setActiveCalls = 0;
  const chatC = {
    ...chatA,
    p: { hostID: 'h1', ws: 'w1', id: 't1', agent: null, info: { unmanaged: { engine: 'codex', state: 'done' } } },
    identity: { engine: 'codex', session: 'cx-u' },
    setActive: () => { setActiveCalls++; },
    api: {
      terminalChatModels: async () => ({
        engine: 'codex', managed: false, profile: 'Codex',
        current: { observed: 'gpt-5.4', selection: '', effort: '' },
        canSwitchInPlace: false, canRestartFresh: false,
        candidates: [{ id: 'gpt-5.4', sources: ['observed', 'codex_config'] }],
        profiles: [],
      }),
    },
  };
  let seenLabels = [];
  scopeA.modal = async (options) => { seenLabels = Array.from(options.buttons, (b) => b.label); return null; };
  await scopeA.switchChatModel(chatC, { hostID: 'h1', ws: 'w1', run: '', identity: chatC.identity });
  assert.deepEqual(seenLabels, ['取消', '在终端打开 /model']);
  assert.equal(setActiveCalls, 0);

  // Case D: Compatible profile switch buttons stay disabled while working or waiting (never hit 409 busy).
  let profileBtnDisabled = false;
  const chatD = {
    ...chatA,
    api: {
      ...chatA.api,
      agent: async () => ({ run: 'r1', terminal: 't1', id: 's1', engine: 'claude', profile: 'Claude', state: 'working', usage: { model: 'claude-sonnet-5-5' } }),
    },
  };
  scopeA.modal = async (options) => {
    const btn = walk(options.body).find((n) => n.selector === 'button.btn.sm.chat-model-profile-btn');
    profileBtnDisabled = !!btn?.attrs?.disabled;
    return null;
  };
  await scopeA.switchChatModel(chatD, { hostID: 'h1', ws: 'w1', run: 'r1', identity: chatD.identity });
  assert.equal(profileBtnDisabled, true, 'profile switch buttons disabled while working');

  // Case E: Unbound unmanaged Claude (canSwitchInPlace: false / identity: null) opens read-only picker and never POSTs /model.
  let unboundLabels = [];
  let unboundBodyText = '';
  let termModelPosts = 0;
  const chatE = {
    ...chatC,
    identity: null,
    p: { hostID: 'h1', ws: 'w1', id: 't1', agent: null, info: { unmanaged: { engine: 'claude', state: 'done' } } },
    api: {
      terminalChatModels: async () => ({
        engine: 'claude', managed: false, profile: 'Claude Code',
        current: { observed: '', selection: '', effort: '' },
        canSwitchInPlace: false, canRestartFresh: false,
        candidates: [{ id: 'claude-sonnet-5-5', sources: ['settings'] }],
        profiles: [],
      }),
      terminalModel: async () => { termModelPosts++; return { switched: true }; },
    },
  };
  scopeA.modal = async (options) => {
    unboundLabels = Array.from(options.buttons, (b) => b.label);
    unboundBodyText = JSON.stringify(options.body);
    return null;
  };
  await scopeA.switchChatModel(chatE, { hostID: 'h1', ws: 'w1', run: '', identity: null });
  assert.deepEqual(unboundLabels, ['取消', '在终端打开 /model']);
  assert.match(unboundBodyText, /手动启动 Claude/);
  assert.equal(termModelPosts, 0);
});

test('r30 review regressions: unbound draft handoff/carry, queued Codex /new guard, non-slash draft preservation, unknownQuestion guard, mixed-case slash receipt', async (t) => {
  // 1. 0-turn Codex fresh restart restores resumedDraft ('unbound') on applyWaitingPage,
  //    and typing while unbound is carried (not wiped) when first rollout binds.
  const cx = createChatFixture(t, { managed: true, engine: 'codex' });
  cx.chat.resumedDraft = { text: 'handed-off fresh draft', refs: [], caret: 5, session: 'unbound' };
  cx.setPage({ waiting: '正在等待当前 CLI 的原生会话记录', writable: true, fresh: true, engine: 'codex', run: 'run-1', items: [] });
  await cx.chat.load('latest');
  assert.equal(cx.chat.input.value, 'handed-off fresh draft', 'fresh Codex restart restores handed-off draft');
  cx.chat.input.value = 'follow-up typed before rollout binds';
  cx.setPage({ identity: { run: 'run-1', engine: 'codex', session: 'cx-bound-1' }, source: 'cx-src', items: [{ id: 'u1', offset: 0, type: 'message', role: 'user', text: 'first' }], start: 0, end: 10, newer: false });
  await cx.chat.load('latest');
  assert.equal(cx.chat.input.value, 'follow-up typed before rollout binds', 'unbound draft survives first rollout bind');

  // 2. Queued /new on working Codex does NOT wipe displayed messages until actually delivered or page.cleared arrives.
  cx.cards.get('run-1').state = 'working';
  cx.setDeliverResult({ ok: true, delivered: false, queued: true });
  cx.chat.input.value = '/new';
  cx.chat.updateComposer();
  await cx.chat.send();
  await flush();
  assert.equal(cx.chat.list.children.length, 1, 'queued /new keeps existing messages visible until executed');
  assert.equal(cx.chat.clearedBar.hidden, true);
  // Once queued /new drains and server reports page.cleared: true, list clears and drained slash receipt clears.
  cx.chat.pending[0].queueDelivered = true;
  cx.setPage({ identity: cx.chat.identity, source: 'cx-src', fresh: true, cleared: true, items: [], start: 0, end: 0, newer: false });
  await cx.chat.load('latest');
  assert.equal(cx.chat.list.children.length, 0);
  assert.equal(cx.chat.clearedBar.hidden, false);
  assert.equal(cx.chat.pending.length, 0, 'drained queued /new receipt clears on page.cleared');

  // 3. Opening slash menu -> native /status preserves existing non-slash composer draft!
  const cl = createChatFixture(t, { managed: true, engine: 'claude' });
  await cl.chat.load('latest');
  cl.chat.input.value = 'my unsent multi-line prompt';
  await cl.chat.openSlashMenu('');
  await flush();
  const statusItem = cl.chat.slashMenu.querySelector('[data-command="status"]');
  assert.ok(statusItem);
  statusItem.click();
  await flush();
  assert.equal(cl.chat.input.value, 'my unsent multi-line prompt', 'native /status from menu preserves non-slash draft');
  assert.ok(cl.chat.inlineCardHost.querySelector('.chat-inline-card[data-card="status"]'));

  // 4. Waiting question unknownQuestion prevents duplicate Enter /reply and pendingQuestionReply disables sendBtn.
  cl.cards.get('run-1').state = 'waiting';
  cl.cards.get('run-1').ask = { kind: 'question', questionID: 'q-unk', text: 'Proceed?', options: ['Yes', 'No'] };
  cl.chat.unknownQuestion = 'q-unk';
  cl.chat.input.value = 'Yes';
  cl.chat.updateComposer();
  assert.equal(cl.chat.currentSendDecision().enter, 'auto', 'unknownQuestion must not allow duplicate direct reply');
  cl.chat.pendingQuestionReply = true;
  cl.chat.updateComposer();
  assert.equal(cl.chat.sendBtn.disabled, true, 'pendingQuestionReply disables sendBtn while replyAgent is in flight');
  cl.chat.pendingQuestionReply = false;

  // 5. Case-insensitive slash receipt clearing on post-boundary event.
  const id = { run: 'r1', engine: 'claude', session: 's1' };
  const mixed = reconcileChatReceipts(
    [{ id: 'm1', text: '/COMPACT', kind: 'delivered', status: '已投递', boundaryOffset: 100, deliveredAt: 1000, context: { identity: id, source: 'src1' } }],
    [{ id: 'ev1', offset: 120, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' }],
    { identity: id, source: 'src1', now: 2000 },
  );
  assert.equal(mixed.changed, true);
  assert.equal(mixed.remaining.length, 0);

  // 6. Codex /new -> first follow-up message rebinds from cleared S1 to new rollout S2 at offset 0 and reconciles cleanly (never stuck!).
  const cx2 = createChatFixture(t, { managed: true, engine: 'codex' });
  const idS1 = { run: 'run-1', engine: 'codex', session: 'S1' };
  const idS2 = { run: 'run-1', engine: 'codex', session: 'S2' };
  cx2.setPage({ identity: idS1, source: 'cx-s1', items: [{ id: 'old-1', offset: 0, type: 'message', role: 'assistant', text: 'old turn' }], start: 0, end: 500, newer: false });
  await cx2.chat.load('latest');
  // Queued /new on working Codex -> server tail poll returns cleared:true, end:0 (even before applyQueueView sets queueDelivered!).
  cx2.cards.get('run-1').state = 'working';
  cx2.setDeliverResult({ ok: true, delivered: false, queued: true, item: { id: 'q-new-2' } });
  cx2.chat.input.value = '/new';
  cx2.chat.updateComposer();
  await cx2.chat.send();
  await flush();
  assert.equal(cx2.chat.pending.length, 1);
  cx2.setPage({ identity: idS1, source: 'cx-s1', fresh: true, cleared: true, items: [], start: 0, end: 0, newer: false });
  await cx2.chat.load('tail');
  assert.equal(cx2.chat.pending.length, 0, 'queued /new receipt clears on cleared tail page even before queue poll');
  assert.equal(cx2.chat.clearedSession, 'S1');
  assert.equal(cx2.chat.end, 0);
  // User sends first follow-up message while S1 is cleared; ?identity=1 returns cleared:true, end:0.
  cx2.cards.get('run-1').state = 'done';
  cx2.setPage({ identity: idS1, source: 'cx-s1', fresh: true, cleared: true, items: [], start: 0, end: 0, newer: false, alive: true });
  cx2.setDeliverResult({ ok: true, delivered: true, queued: false });
  cx2.chat.input.value = 'first message in new thread';
  cx2.chat.updateComposer();
  await cx2.chat.send();
  await flush();
  assert.equal(cx2.chat.pending.length, 1);
  assert.equal(cx2.chat.pending[0].clearedFromSession, 'S1');
  assert.equal(cx2.chat.pending[0].boundaryOffset, 0);
  // Codex creates new rollout S2 at offset 0 echoing the message -> identity rotates S1->S2, receipt rebinds and clears!
  cx2.setPage({
    identity: idS2,
    source: 'cx-s2',
    items: [{ id: 'u-s2', offset: 0, type: 'message', role: 'user', text: 'first message in new thread' }],
    start: 0,
    end: 80,
    newer: false,
  });
  await cx2.chat.load('tail');
  assert.equal(cx2.chat.identity.session, 'S2');
  assert.equal(cx2.chat.pending.length, 0, 'post-clear follow-up receipt rebinds to S2 and reconciles instead of sticking forever');
});

test('Image #14: compact boundary folds adjacent /compact command/output, formats tokens, strips ctrl+o boilerplate, toggles summary, and never swallows failed /compact', async (t) => {
  // 1. Token count formatting
  assert.equal(formatCompactText('已手动压缩上下文 · 压缩前 687359 tokens'), '已手动压缩上下文 · 压缩前 68.7 万');
  assert.equal(formatCompactText('已自动压缩上下文 · 压缩前 100000 tokens'), '已自动压缩上下文 · 压缩前 10 万');
  assert.equal(formatCompactText('已手动压缩上下文 · 压缩前 68.7 万'), '已手动压缩上下文 · 压缩前 68.7 万');
  assert.equal(formatCompactText('已手动压缩上下文 · 压缩前 8500 tokens'), '已手动压缩上下文 · 压缩前 8500 tokens');

  // 2. Boilerplate stripping
  assert.equal(cleanCompactSummary('Compacted (ctrl+o to see full summary)'), '');
  assert.equal(cleanCompactSummary('Compacted\n(ctrl+o to see full summary)'), '');
  assert.equal(cleanCompactSummary('Compacted (ctrl+o to see full summary)\n\n已完成分支清理。\n待确认是否提交 MR。'), '已完成分支清理。\n待确认是否提交 MR。');

  // 3. [compact, /compact command, /compact output] with boilerplate only -> single quiet compact divider with all mergedIds
  const p1 = projectChat([
    { id: 'cb1', offset: 10, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文 · 压缩前 687359 tokens' },
    { id: 'cmd1', offset: 20, type: 'event', role: 'system', name: 'command', text: '/COMPACT' },
    { id: 'out1', offset: 30, type: 'event', role: 'system', name: 'command_output', text: 'Compacted (ctrl+o to see full summary)', failed: false },
  ]);
  assert.equal(p1.groups.length, 1);
  assert.equal(p1.groups[0].name, 'compact');
  assert.equal(p1.groups[0].id, 'cb1');
  assert.equal(p1.groups[0].text, '已手动压缩上下文 · 压缩前 68.7 万');
  assert.equal(p1.groups[0].summary, undefined);
  assert.deepEqual(p1.groups[0].mergedIds, ['cb1', 'cmd1', 'out1']);

  // 4. [compact, /compact output] with meaningful summary -> folded with summary preserved
  const p2 = projectChat([
    { id: 'cb2', offset: 10, type: 'event', role: 'system', name: 'compact', text: '已自动压缩上下文 · 压缩前 100000 tokens' },
    { id: 'out2', offset: 20, type: 'event', role: 'system', name: 'command_output', text: 'Compacted (ctrl+o to see full summary)\n保留了关键重构上下文。', failed: false },
  ]);
  assert.equal(p2.groups.length, 1);
  assert.equal(p2.groups[0].text, '已自动压缩上下文 · 压缩前 10 万');
  assert.equal(p2.groups[0].summary, '保留了关键重构上下文。');
  assert.deepEqual(p2.groups[0].mergedIds, ['cb2', 'out2']);

  // 5. [/compact command, compact, /compact output] -> folded into single compact event with summary
  const p3 = projectChat([
    { id: 'cmd3', offset: 10, type: 'event', role: 'system', name: 'command', text: '/compact focus on tests' },
    { id: 'cb3', offset: 20, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文 · 压缩前 687359 tokens' },
    { id: 'out3', offset: 30, type: 'event', role: 'system', name: 'command_output', text: 'Compacted\n聚焦测试状态。', failed: false },
  ]);
  assert.equal(p3.groups.length, 1);
  assert.equal(p3.groups[0].id, 'cb3');
  assert.equal(p3.groups[0].summary, '聚焦测试状态。');
  assert.deepEqual(p3.groups[0].mergedIds, ['cmd3', 'cb3', 'out3']);

  // 6. Failed /compact output is NEVER swallowed (both standalone and after compact)
  const pFailStandalone = projectChat([
    { id: 'cmdF1', offset: 10, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'outF1', offset: 20, type: 'event', role: 'system', name: 'command_output', text: 'Error: failed to compact', failed: true },
  ]);
  assert.equal(pFailStandalone.groups.length, 1);
  assert.equal(pFailStandalone.groups[0].name, 'command');
  assert.equal(pFailStandalone.groups[0].failed, true);

  const pFailAfterCompact = projectChat([
    { id: 'cbF', offset: 10, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' },
    { id: 'cmdF2', offset: 20, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'outF2', offset: 30, type: 'event', role: 'system', name: 'command_output', text: 'Compacted failed: timeout', failed: true },
  ]);
  assert.equal(pFailAfterCompact.groups.length, 2);
  assert.equal(pFailAfterCompact.groups[0].name, 'compact');
  assert.equal(pFailAfterCompact.groups[1].name, 'command');
  assert.equal(pFailAfterCompact.groups[1].failed, true);

  // 7. DOM rendering: quiet hairline without summary, interactive disclosure toggle when summary exists
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  f.setPage({
    identity: { run: 'run-1', engine: 'claude', session: 's-cmp' },
    source: 'src-cmp',
    start: 0,
    end: 100,
    newer: false,
    items: [
      { id: 'cb-quiet', offset: 10, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文 · 压缩前 687359 tokens' },
      { id: 'cmd-quiet', offset: 20, type: 'event', role: 'system', name: 'command', text: '/compact' },
      { id: 'out-quiet', offset: 30, type: 'event', role: 'system', name: 'command_output', text: 'Compacted (ctrl+o to see full summary)', failed: false },
      { id: 'cb-sum', offset: 40, type: 'event', role: 'system', name: 'compact', text: '已自动压缩上下文 · 压缩前 100000 tokens' },
      { id: 'out-sum', offset: 50, type: 'event', role: 'system', name: 'command_output', text: 'Compacted (ctrl+o to see full summary)\n已完成分支清理并补全单测。', failed: false },
    ],
  });
  await f.chat.load('latest');
  const events = f.chat.list.querySelectorAll('.chat-event');
  assert.equal(events.length, 2, 'redundant /compact boxes folded away');

  // Quiet compact divider
  const quiet = events[0];
  assert.equal(quiet.getAttribute('role'), 'separator');
  assert.equal(quiet.querySelector('.chat-event-pill'), null);
  assert.equal(quiet.querySelector('.chat-event-summary-toggle'), null);
  assert.equal(quiet.querySelector('.chat-event-summary'), null);
  assert.equal(quiet.querySelector('.chat-event-compact-label')?.textContent, '已手动压缩上下文 · 压缩前 68.7 万');
  assert.deepEqual(quiet._chatIds, ['cb-quiet', 'cmd-quiet', 'out-quiet']);

  // Compact divider with summary toggle
  const withSum = events[1];
  assert.equal(withSum.getAttribute('role'), 'group');
  assert.equal(withSum.querySelector('.chat-event-pill'), null);
  assert.equal(withSum.querySelector('.chat-event-compact-label')?.textContent, '已自动压缩上下文 · 压缩前 10 万');
  const toggle = withSum.querySelector('.chat-event-summary-toggle');
  const summaryBox = withSum.querySelector('.chat-event-summary');
  assert.ok(toggle && summaryBox);
  assert.equal(toggle.getAttribute('aria-expanded'), 'false');
  assert.equal(toggle.textContent, '查看摘要 ▸');
  assert.equal(summaryBox.hidden, true);
  assert.match(summaryBox.textContent, /已完成分支清理并补全单测/);
  toggle.click();
  assert.equal(toggle.getAttribute('aria-expanded'), 'true');
  assert.equal(toggle.textContent, '收起摘要 ▾');
  assert.equal(summaryBox.hidden, false);
  toggle.click();
  assert.equal(toggle.getAttribute('aria-expanded'), 'false');
  assert.equal(toggle.textContent, '查看摘要 ▸');
  assert.equal(summaryBox.hidden, true);
});

test('F12/F13/F14/F15: compact folding rejects unrelated /model|/effort outputs, isolates consecutive compactions, cleans split-window boilerplate, and fixes compact icon specificity', () => {
  // F12: unrelated non-failed command_output (e.g. /model, /effort, 'Compacted 5 files') is NEVER swallowed into compact summary.
  const f12A = projectChat([
    { id: 'cb1', offset: 10, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文 · 压缩前 120000 tokens' },
    { id: 'cmd1', offset: 20, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'outModel', offset: 30, type: 'event', role: 'system', name: 'command_output', text: 'Set model to claude-opus-4-6 for this session only', failed: false },
  ]);
  assert.equal(f12A.groups.length, 2, 'F12: [compact, /compact, /model output] leaves /model output standalone');
  assert.equal(f12A.groups[0].name, 'compact');
  assert.equal(f12A.groups[0].summary, undefined);
  assert.equal(f12A.groups[1].name, 'command_output');
  assert.match(f12A.groups[1].text, /Set model to claude-opus-4-6/);

  const f12B = projectChat([
    { id: 'cmd2', offset: 10, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'cb2', offset: 20, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' },
    { id: 'outEffort', offset: 30, type: 'event', role: 'system', name: 'command_output', text: 'Effort level set to max.', failed: false },
  ]);
  assert.equal(f12B.groups.length, 2, 'F12: [/compact, compact, /effort output] leaves /effort output standalone');
  assert.equal(f12B.groups[0].name, 'compact');
  assert.equal(f12B.groups[0].summary, undefined);
  assert.equal(f12B.groups[1].name, 'command_output');
  assert.equal(f12B.groups[1].text, 'Effort level set to max.');

  const f12C = projectChat([
    { id: 'cmd3', offset: 10, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'outFiles', offset: 20, type: 'event', role: 'system', name: 'command_output', text: 'Compacted 5 files', failed: false },
    { id: 'cb3', offset: 30, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' },
  ]);
  assert.equal(f12C.groups.length, 2, 'F12/F14: non-Claude "Compacted 5 files" output is not treated as compaction summary');
  assert.equal(f12C.groups[0].name, 'command');
  assert.equal(f12C.groups[0].text, 'Compacted 5 files');
  assert.equal(f12C.groups[1].name, 'compact');

  // F13: auto-compaction does not steal a subsequent manual /compact command/summary, and consecutive manual compactions stay isolated.
  const f13A = projectChat([
    { id: 'cbAuto', offset: 10, type: 'event', role: 'system', name: 'compact', text: '已自动压缩上下文 · 压缩前 100000 tokens' },
    { id: 'cmdManual', offset: 20, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'outManual', offset: 30, type: 'event', role: 'system', name: 'command_output', text: 'Compacted\nManual summary', failed: false },
    { id: 'cbManual', offset: 40, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文 · 压缩前 200000 tokens' },
  ]);
  assert.equal(f13A.groups.length, 2);
  assert.equal(f13A.groups[0].id, 'cbAuto');
  assert.equal(f13A.groups[0].summary, undefined, 'F13: auto-compaction must not steal manual /compact summary');
  assert.deepEqual(f13A.groups[0].mergedIds, ['cbAuto']);
  assert.equal(f13A.groups[1].id, 'cbManual');
  assert.equal(f13A.groups[1].summary, 'Manual summary');
  assert.deepEqual(f13A.groups[1].mergedIds, ['cmdManual', 'outManual', 'cbManual']);

  const f13B = projectChat([
    { id: 'cbFirst', offset: 10, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' },
    { id: 'cmdSecond', offset: 20, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'cbSecond', offset: 30, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' },
    { id: 'outSecond', offset: 40, type: 'event', role: 'system', name: 'command_output', text: 'Compacted\nSecond summary', failed: false },
  ]);
  assert.equal(f13B.groups.length, 2);
  assert.deepEqual(f13B.groups[0].mergedIds, ['cbFirst'], 'F13: first compact must not steal second /compact command');
  assert.equal(f13B.groups[1].id, 'cbSecond');
  assert.equal(f13B.groups[1].summary, 'Second summary');
  assert.deepEqual(f13B.groups[1].mergedIds, ['cmdSecond', 'cbSecond', 'outSecond']);

  // F14: page or sliding-window split past compact_boundary cleans ctrl+o boilerplate cleanly.
  const f14Pair = projectChat([
    { id: 'cmdSplit', offset: 20, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'outSplit', offset: 30, type: 'event', role: 'system', name: 'command_output', text: 'Compacted (ctrl+o to see full summary)', failed: false },
  ]);
  assert.equal(f14Pair.groups.length, 1);
  assert.equal(f14Pair.groups[0].name, 'compact');
  assert.equal(f14Pair.groups[0].text, '已手动压缩上下文');
  assert.equal(f14Pair.groups[0].summary, undefined);

  const f14OrphanQuiet = projectChat([
    { id: 'outOrphan1', offset: 30, type: 'event', role: 'system', name: 'command_output', text: 'Compacted (ctrl+o to see full summary)', failed: false },
  ]);
  assert.equal(f14OrphanQuiet.groups.length, 1);
  assert.equal(f14OrphanQuiet.groups[0].name, 'compact');
  assert.equal(f14OrphanQuiet.groups[0].text, '已压缩上下文');
  assert.equal(f14OrphanQuiet.groups[0].summary, undefined);

  const f14OrphanSum = projectChat([
    { id: 'outOrphan2', offset: 30, type: 'event', role: 'system', name: 'command_output', text: 'Compacted (ctrl+o to see full summary)\n已保留核心上下文。', failed: false },
  ]);
  assert.equal(f14OrphanSum.groups.length, 1);
  assert.equal(f14OrphanSum.groups[0].name, 'compact');
  assert.equal(f14OrphanSum.groups[0].summary, '已保留核心上下文。');

  // ChatWindow 300-item sliding-window trim past compact_boundary never leaks ctrl+o pill.
  const win = new ChatWindow();
  const initial = [
    { id: 'cbHead', offset: 1, type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文' },
    { id: 'cmdHead', offset: 2, type: 'event', role: 'system', name: 'command', text: '/compact' },
    { id: 'outHead', offset: 3, type: 'event', role: 'system', name: 'command_output', text: 'Compacted (ctrl+o to see full summary)', failed: false },
    ...Array.from({ length: 297 }, (_, idx) => ({ id: `m${idx}`, offset: idx + 10, type: 'message', role: 'assistant', text: `msg ${idx}` })),
  ];
  win.read({ items: initial, start: 0, end: 400, newer: false }, 'latest');
  win.read({ items: [{ id: 'mTail', offset: 401, type: 'message', role: 'assistant', text: 'new tail' }], start: 400, end: 410, newer: false }, 'tail');
  assert.equal(win.visible[0].id, 'cmdHead', 'compact_boundary evicted by 300-item window');
  const trimmedProj = projectChat(win.visible);
  assert.equal(trimmedProj.groups[0].name, 'compact', 'F14: split head still projects as clean compact divider');
  assert.equal(trimmedProj.groups[0].summary, undefined);

  // F15: compact icon selector in agent-chat.css beats app.css svg.i specificity.
  const css = fs.readFileSync(new URL('../../css/agent-chat.css', import.meta.url), 'utf8');
  assert.match(css, /svg\.i\.chat-event-compact-ico\s*\{[^}]*width:\s*13px;\s*height:\s*13px;/);
});

test('F11: compacting/working elapsed timer ticks every 1000ms even when scrolled up or in history, stops on hide/idle/dispose, and shortens armed 5000ms idle poll', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  await flush();
  const fakeTimers = new Map();
  let nextTimerId = 1;
  let elapsedSec = 0;
  f.context.setTimeout = (fn, ms) => {
    const id = nextTimerId++;
    fakeTimers.set(id, { fn, ms });
    return id;
  };
  f.context.clearTimeout = (id) => { fakeTimers.delete(id); };
  f.context.chatElapsed = () => `${elapsedSec} 秒`;

  // 1. Idle state arms a 5000ms poll timer.
  f.cards.get('run-1').state = 'done';
  f.cards.get('run-1').compacting = false;
  f.chat.identity = { run: 'run-1', engine: 'claude', session: 's-1' };
  f.chat.schedulePoll();
  assert.equal(f.chat.pollDelay, 5000);

  // 2. Idle -> compacting via bus.emit('agents') while scrolled up in history mode:
  // shortens armed 5000ms idle poll to 1200ms AND starts a 1000ms run-tick timer!
  f.chat.stuck = false;
  f.chat.mode = 'history';
  f.cards.get('run-1').compacting = true;
  f.cards.get('run-1').compactingAt = '2026-12-10T00:00:00Z';
  f.context.bus.emit('agents', { hostID: 'host-1', wsID: 'ws-1' });
  assert.equal(f.chat.pollDelay, 1200, 'F11: armed 5000ms idle poll immediately shortened to 1200ms on compacting');
  assert.equal(f.chat.runText.textContent, '正在压缩上下文… · 已用时 0 秒');
  assert.ok(f.chat.runTickTimer != null && fakeTimers.has(f.chat.runTickTimer), 'F11: 1000ms run-tick timer armed');
  assert.equal(fakeTimers.get(f.chat.runTickTimer).ms, 1000);

  // Fire the 1000ms tick while still scrolled up / in history mode -> counter advances and re-arms!
  elapsedSec = 1;
  const tickId = f.chat.runTickTimer;
  const tickEntry = fakeTimers.get(tickId);
  fakeTimers.delete(tickId);
  tickEntry.fn();
  assert.equal(f.chat.runText.textContent, '正在压缩上下文… · 已用时 1 秒');
  assert.ok(f.chat.runTickTimer != null && fakeTimers.has(f.chat.runTickTimer), 'F11: run-tick self-reschedules while compacting');

  // 3. Clearing compacting stops the run-tick timer immediately.
  f.cards.get('run-1').compacting = false;
  f.cards.get('run-1').compactingAt = '';
  f.chat.renderRun(f.cards.get('run-1'));
  assert.equal(f.chat.runTickTimer, null);

  // 4. Working state arms run-tick; setActive(false) and dispose() stop it cleanly.
  f.cards.get('run-1').state = 'working';
  f.cards.get('run-1').stateStartedAt = '2026-12-10T00:00:00Z';
  f.chat.renderRun(f.cards.get('run-1'));
  assert.ok(f.chat.runTickTimer != null);
  f.chat.setActive(false);
  assert.equal(f.chat.runTickTimer, null, 'F11: setActive(false) stops run-tick timer');
  f.chat.setActive(true);
  f.chat.renderRun(f.cards.get('run-1'));
  assert.ok(f.chat.runTickTimer != null);
  f.chat.dispose();
  assert.equal(f.chat.runTickTimer, null, 'F11: dispose() stops run-tick timer');
});

test('Bug 08: Codex compaction sequence coalesces twin bare compact events into one quiet divider, preserves separate compactions, and keeps user-requested handoff prose', async (t) => {
  // 1. Full Bug 08 replay: user -> progress -> tool -> twin bare compact events (+11ms/+17ms) -> tool -> new progress,
  // plus negative control where user explicitly asks for a handoff document with identical headings.
  const handoffDoc = '## Handoff Summary\n### Completed\n- Verified tests\n### Next Steps\n- Ship patch\nVISIBLE_USER_HANDOFF';
  const rows = [
    { id: 'u1', offset: 10, type: 'message', role: 'user', text: 'Refactor module alpha', at: '2026-12-08T03:00:01.000Z' },
    { id: 'a1', offset: 20, type: 'message', role: 'assistant', text: 'Checking tests first.', at: '2026-12-08T03:00:02.000Z' },
    { id: 'fc1', call: 'c1', offset: 30, type: 'tool', role: 'assistant', name: 'exec_command', text: '{"cmd":"go test ./..."}', at: '2026-12-08T03:00:03.000Z' },
    { id: 'cmp-a', offset: 40, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文', at: '2026-12-08T03:00:04.011Z' },
    { id: 'res1', call: 'c1', offset: 45, type: 'result', role: 'tool', text: 'ok', at: '2026-12-08T03:00:04.014Z' },
    { id: 'cmp-b', offset: 50, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文', at: '2026-12-08T03:00:04.017Z' },
    { id: 'fc2', call: 'c2', offset: 60, type: 'tool', role: 'assistant', name: 'exec_command', text: '{"cmd":"go vet ./..."}', at: '2026-12-08T03:00:05.000Z' },
    { id: 'res2', call: 'c2', offset: 65, type: 'result', role: 'tool', text: 'ok', at: '2026-12-08T03:00:05.100Z' },
    { id: 'a2', offset: 70, type: 'message', role: 'assistant', text: 'Continuing after compaction.', at: '2026-12-08T03:00:06.000Z' },
    { id: 'u2', offset: 80, type: 'message', role: 'user', text: 'Write a handoff document', at: '2026-12-08T03:00:10.000Z' },
    { id: 'a3', offset: 90, type: 'message', role: 'assistant', text: handoffDoc, at: '2026-12-08T03:00:11.000Z' },
  ];
  const proj = projectChat(rows);
  const compactGroups = proj.groups.filter((g) => g.kind === 'event' && g.name === 'compact');
  assert.equal(compactGroups.length, 1, 'twin Codex compact events coalesce into one divider');
  assert.equal(compactGroups[0].text, '已压缩上下文');
  assert.deepEqual(compactGroups[0].mergedIds, ['cmp-a', 'cmp-b']);

  // Replay cache reuse for coalesced compact event.
  const proj2 = projectChat(rows, proj);
  const compactGroups2 = proj2.groups.filter((g) => g.kind === 'event' && g.name === 'compact');
  assert.equal(compactGroups2[0], compactGroups[0], 'unchanged coalesced compact event reuses cached view');

  // Negative control: user-requested handoff document renders intact as assistant prose.
  const assistantTexts = proj.groups
    .filter((g) => g.kind === 'assistant')
    .flatMap((g) => g.children)
    .filter((c) => c.type === 'message')
    .map((c) => c.text);
  assert.ok(assistantTexts.some((txt) => txt.includes('VISIBLE_USER_HANDOFF')), 'negative-control handoff document stays visible');

  // 2. Separate bare compact events > 5000ms apart stay distinct; failed or triggered/preTokens compact events never coalesce.
  const farApart = projectChat([
    { id: 'c1', offset: 1, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文', at: '2026-12-08T03:00:00.000Z' },
    { id: 'c2', offset: 2, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文', at: '2026-12-08T03:00:06.000Z' },
  ]);
  assert.equal(farApart.groups.length, 2, 'bare compact events > 5000ms apart stay separate');

  const noTimestamps = projectChat([
    { id: 'nt1', offset: 1, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文' },
    { id: 'nt2', offset: 2, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文' },
  ]);
  assert.equal(noTimestamps.groups.length, 1, 'bare compact events without timestamps coalesce');
  assert.deepEqual(noTimestamps.groups[0].mergedIds, ['nt1', 'nt2']);

  const failedBare = projectChat([
    { id: 'fb1', offset: 1, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文', at: '2026-12-08T03:00:00.000Z' },
    { id: 'fb2', offset: 2, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文', failed: true, at: '2026-12-08T03:00:00.010Z' },
  ]);
  assert.equal(failedBare.groups.length, 2, 'failed compact event must not coalesce');

  const distinctTriggers = projectChat([
    { id: 'dt1', offset: 1, type: 'event', role: 'system', name: 'compact', text: '已自动压缩上下文 · 压缩前 10 万', at: '2026-12-08T03:00:00.000Z' },
    { id: 'dt2', offset: 2, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文', at: '2026-12-08T03:00:00.010Z' },
  ]);
  assert.equal(distinctTriggers.groups.length, 2, 'distinct trigger/preTokens compact events must not coalesce');

  // 3. DOM rendering verifies a single quiet hairline separator and intact negative-control prose.
  const f = createChatFixture(t, { managed: true, engine: 'codex' });
  f.setPage({
    identity: { run: 'run-1', engine: 'codex', session: 's-codex-8' },
    source: 'src-codex-8',
    start: 0,
    end: 100,
    newer: false,
    items: rows,
  });
  await f.chat.load('latest');
  const domEvents = f.chat.list.querySelectorAll('.chat-event');
  assert.equal(domEvents.length, 1, 'DOM renders exactly one compact divider');
  assert.equal(domEvents[0].getAttribute('role'), 'separator');
  assert.equal(domEvents[0].querySelector('.chat-event-compact-label')?.textContent, '已压缩上下文');
  assert.deepEqual(domEvents[0]._chatIds, ['cmp-a', 'cmp-b']);
  const messages = [...f.chat.list.querySelectorAll('.chat-message')].map((el) => el.textContent);
  assert.ok(messages.some((txt) => txt.includes('VISIBLE_USER_HANDOFF')), 'DOM keeps user-requested handoff prose');

  // 4. Paired Codex CommandExecution interleaving between twin bare compact events is skipped by nextNonResult (coalesces),
  // whereas an unpaired CommandExecution stays visible and keeps the compact events separate.
  const interleavedPaired = [
    { id: 'fc1', call: 'c1', offset: 10, type: 'tool', role: 'assistant', name: 'exec_command', text: '{"cmd":"go test ./..."}', at: '2026-12-08T03:00:03.000Z' },
    { id: 'cmp-a', offset: 20, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文', at: '2026-12-08T03:00:04.011Z' },
    { id: 'c1', call: 'c1', offset: 22, type: 'tool', role: 'assistant', name: 'exec_command', text: '{"cmd":"go test ./..."}', completed: true, exit: 0, output: 'ok', at: '2026-12-08T03:00:04.013Z' },
    { id: 'res1', call: 'c1', offset: 25, type: 'result', role: 'tool', text: 'ok', at: '2026-12-08T03:00:04.014Z' },
    { id: 'cmp-b', offset: 30, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文', at: '2026-12-08T03:00:04.017Z' },
  ];
  const pairedProj = projectChat(interleavedPaired);
  const pairedCompacts = pairedProj.groups.filter((g) => g.kind === 'event' && g.name === 'compact');
  assert.equal(pairedCompacts.length, 1, 'paired CommandExecution interleaving does not split twin bare compact events');
  assert.deepEqual(pairedCompacts[0].mergedIds, ['cmp-a', 'cmp-b']);
  const pairedProj2 = projectChat(interleavedPaired, pairedProj);
  assert.equal(pairedProj2.groups.filter((g) => g.kind === 'event' && g.name === 'compact')[0], pairedCompacts[0]);

  const interleavedUnpaired = [
    { id: 'cmp-a', offset: 20, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文', at: '2026-12-08T03:00:04.011Z' },
    { id: 'orphan-c', call: 'orphan-c', offset: 22, type: 'tool', role: 'assistant', name: 'exec_command', text: '{"cmd":"echo hi"}', completed: true, exit: 0, output: 'hi', at: '2026-12-08T03:00:04.013Z' },
    { id: 'cmp-b', offset: 30, type: 'event', role: 'system', name: 'compact', text: '已压缩上下文', at: '2026-12-08T03:00:04.017Z' },
  ];
  const unpairedProj = projectChat(interleavedUnpaired);
  const unpairedCompacts = unpairedProj.groups.filter((g) => g.kind === 'event' && g.name === 'compact');
  assert.equal(unpairedCompacts.length, 2, 'unpaired CommandExecution stays visible and keeps compact events separate');
  assert.equal(unpairedProj.groups.filter((g) => g.kind === 'assistant').length, 1);

  // Paired CommandExecution interleaving between same-offset user blocks also stays transparent to user-block merge.
  const userMergeProj = projectChat([
    { id: 'fc-u', call: 'cu', offset: 5, type: 'tool', role: 'assistant', name: 'exec_command', text: '{"cmd":"ls"}' },
    { id: 'u-part1', offset: 50, type: 'message', role: 'user', text: 'part 1' },
    { id: 'cu', call: 'cu', offset: 50, type: 'tool', role: 'assistant', name: 'exec_command', text: '{"cmd":"ls"}', completed: true, exit: 0 },
    { id: 'u-part2', offset: 50, type: 'message', role: 'user', text: 'part 2' },
  ]);
  const mergedUsers = userMergeProj.groups.filter((g) => g.kind === 'user');
  assert.equal(mergedUsers.length, 1, 'paired CommandExecution does not split same-offset user blocks');
  assert.deepEqual(mergedUsers[0].mergedIds, ['u-part1', 'u-part2']);
});

test('Codex async questions offer options and free text in ChatUI without a terminal switch', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'codex', isMac: true });
  await f.chat.load('latest');
  const card = f.cards.get('run-1');
  card.state = 'waiting';
  card.ask = { kind: 'question', questionID: 'q-panel', async: true, text: '现在切换吗？', options: ['立即切换并验证', '继续等待空闲'] };
  f.chat.renderQuestion();
  const buttons = f.chat.cards.querySelectorAll('[data-ask-role="opt"]');
  assert.equal(buttons.length, 2);
  assert.ok(f.chat.cards.querySelector('[data-ask-role="input"]'));
  assert.equal(f.chat.cards.querySelector('[data-ask-role="term"]'), null);
  assert.equal(f.chat.cards.querySelector('[data-ask-role="esc"]'), null);
  buttons[1].click();
  buttons[1].click();
  await flush();
  assert.equal(f.replies.length, 1);
  assert.equal(f.replies[0].body.questionID, 'q-panel');
  assert.equal(f.replies[0].body.text, '继续等待空闲');
  assert.equal(f.delivered.length, 0);
  card.ask = { kind: 'question', questionID: 'q-after', async: true, text: '还有补充吗？', options: [] };
  f.chat.renderQuestion();
  f.chat.cards.querySelector('[data-ask-role="input"]').value = '添加回归测试';
  card.ask = { ...card.ask, async: false, followUp: true };
  f.chat.renderQuestion();
  assert.match(f.chat.cards.textContent, /作为新消息发送/);
  assert.equal(f.chat.cards.querySelector('[data-ask-role="term"]'), null);
  const input = f.chat.cards.querySelector('[data-ask-role="input"]');
  assert.equal(input.value, '添加回归测试');
  f.chat.cards.querySelector('[data-ask-role="reply"]').click();
  await flush();
  assert.equal(f.replies[1].body.followUp, true);
  assert.equal(f.replies[1].body.questionID, 'q-after');
  assert.equal(f.replies[1].body.text, '添加回归测试');
});

async function waitingChat(t, engine = 'codex') {
  const f = createChatFixture(t, { engine });
  await f.chat.load('latest');
  const card = f.cards.get('run-1');
  card.state = 'waiting';
  card.ask = { kind: 'question', questionID: 'q1', text: '选哪个？', options: ['A', 'B'], async: engine === 'codex', unread: true };
  f.chat.renderQuestion();
  f.chat.input.value = 'A';
  f.chat.updateComposer();
  const receipt = Promise.withResolvers();
  f.api.replyAgent = (run, body, opts) => {
    f.replies.push({ run, body, opts });
    opts.onDispatch();
    return receipt.promise;
  };
  const role = name => f.chat.cards.querySelector('[data-ask-role="' + name + '"]');
  return { ...f, card, receipt, role };
}

test('Codex option buttons keep leading and repeated spaces and the full wrapped label', async t => {
  const { chat, card, role, receipt, replies } = await waitingChat(t);
  const label = '  保留  草稿 ' + 'a'.repeat(201);
  card.ask = { ...card.ask, options: [label, 'B'] };
  chat.renderQuestion();
  assert.equal(role('opt').textContent, label);
  role('opt').click();
  assert.equal(replies[0].body.text, label);
  receipt.resolve({ status: 'sent', id: card.ask.questionID });
  await flush();
});

for (const engine of ['claude', 'codex']) test(engine + ' metadata refresh keeps the live answer input, selection and IME', async t => {
  const { chat, card, role, dom, replies } = await waitingChat(t, engine);
  const input = role('input');
  input.focus();
  input.value = '正在输入';
  input.setSelectionRange(1, 3);
  dom.dispatch(input, 'compositionstart');
  card.ask = { ...card.ask, unread: false, changedSince: 1 };
  chat.renderQuestion();
  assert.ok(role('input') === input, 'refresh replaced the input node');
  assert.ok(dom.document.activeElement === input);
  assert.equal(input.value, '正在输入');
  assert.deepEqual([input.selectionStart, input.selectionEnd], [1, 3]);
  dom.dispatch(input, 'keydown', { key: 'Enter' });
  assert.equal(replies.length, 0);
  card.ask = { ...card.ask, questionID: 'q2' };
  chat.renderQuestion();
  assert.equal(role('input').value, '', 'an identical next question starts fresh');
});

for (const first of ['composer', 'card']) test('question controls share one pending reply starting from ' + first, async t => {
  const { chat, card, role, receipt, replies, delivered } = await waitingChat(t);
  if (first === 'card') role('opt').click();
  else void chat.send();
  card.ask = { ...card.ask, unread: false, changedSince: 2 };
  chat.renderQuestion();
  role('opt').click();
  void chat.send();
  assert.equal(replies.length, 1, 'a refresh and a second entry point cannot send again');
  assert.equal(delivered.length, 0);
  assert.equal(role('reply').disabled, true);
  assert.equal(role('input').readOnly, true);
  receipt.reject(new Error('link dropped after dispatch'));
  await flush();
  assert.equal(chat.unknownQuestion, 'q1');
  assert.equal(role('opt'), null);
  assert.equal(chat.input.value, 'A');
});

for (const change of ['options', 'followUp', 'metadata']) test('revalidate the answer after reconnect: ' + change, async t => {
  const { chat, card, api, role, replies, receipt } = await waitingChat(t);
  api.replyAgent = async (run, body, opts) => {
    await receipt.promise;
    opts.onDispatch();
    replies.push({ run, body });
    return { status: 'sent', id: body.questionID };
  };
  role('input').value = '我自己填';
  role('reply').click();
  const update = change === 'followUp' ? { async: false, followUp: true }
    : change === 'options' ? { options: ['C', 'D'] } : { unread: false, changedSince: 2 };
  card.ask = { ...card.ask, ...update };
  chat.renderQuestion();
  receipt.resolve();
  await flush();
  if (change !== 'metadata') {
    assert.equal(replies.length, 0, 'the user must see changed choices or a new delivery mode first');
    assert.match(chat.notice.textContent, /未发送/);
    assert.equal(role('input').value, '我自己填');
    assert.equal(role('reply').disabled, false);
    role('reply').click();
    await flush();
  }
  assert.equal(replies.length, 1);
  assert.equal(!!replies[0].body.followUp, change === 'followUp');
  assert.equal(replies[0].body.text, '我自己填');
  assert.equal(chat.answeredQuestion, 'q1');
});

test('a new session owns its reply lock even when an earlier attempt finishes', async t => {
  const { chat, role, receipt, api, setPage } = await waitingChat(t);
  const old = chat.send();
  setPage({ identity: { run: 'run-1', engine: 'codex', session: 's-2' }, source: 'src-2', fresh: true, items: [], start: 0, end: 0, newer: false });
  await chat.load('latest');
  chat.renderQuestion();
  const later = Promise.withResolvers();
  api.replyAgent = (_run, _body, opts) => { opts.onDispatch(); return later.promise; };
  role('opt').click();
  receipt.resolve({ status: 'sent', id: 'q1' });
  await old;
  assert.equal(role('opt').disabled, true);
  assert.ok(!chat.answeredQuestion);
  later.reject(Object.assign(new Error('try again'), { notSent: true, status: 409 }));
  await flush();
  assert.equal(role('opt').disabled, false);
  assert.ok(!chat.unknownQuestion);
});

test('Claude review visible before the last reply receipt cannot be submitted again', async t => {
  const { chat, card, role, receipt } = await waitingChat(t, 'claude');
  role('opt').click();
  card.ask = { ...card.ask, questionID: 'review', text: '确认提交？', options: ['提交答案'], questions: 2 };
  chat.renderQuestion();
  receipt.resolve({ status: 'sent', id: 'q1', submittedID: 'review' });
  await flush();
  assert.equal(chat.answeredReviewID, 'review');
  assert.equal(role('opt'), null);
  assert.match(role('status').textContent, /已回答/);
});

for (const change of ['edited', 'retyped', 'next', 'next-edited']) test('direct answer receipt owns only its original draft: ' + change, async t => {
  const { chat, card, dom, receipt, role } = await waitingChat(t);
  const sending = chat.send();
  if (change.startsWith('next')) {
    card.ask = { ...card.ask, questionID: 'q2' };
    chat.renderQuestion();
    role('input').value = '另一个答案';
    chat.notice.textContent = '第二题';
  }
  if (change !== 'next') {
    chat.input.value = '新的草稿';
    dom.dispatch(chat.input, 'input');
    if (change === 'retyped') {
      chat.input.value = 'A';
      dom.dispatch(chat.input, 'input');
    }
  }
  receipt.resolve({ status: 'sent', id: 'q1' });
  await sending;
  assert.equal(chat.input.value, change === 'next' ? '' : change === 'retyped' ? 'A' : '新的草稿');
  if (change.startsWith('next')) {
    assert.equal(role('input').value, '另一个答案');
    assert.equal(chat.notice.textContent, '第二题');
    assert.equal(role('opt').disabled, false);
  }
});

for (const engine of ['claude', 'codex']) test(engine + ' changing options keep the live IME and bind Enter to the visible question', async t => {
  const { chat, card, role, dom, replies, receipt } = await waitingChat(t, engine);
  const input = role('input'), oldOption = role('opt');
  input.focus();
  input.value = '正在输入';
  input.setSelectionRange(1, 3);
  dom.dispatch(input, 'compositionstart');
  card.ask = { ...card.ask, options: ['C', 'D'], optionNotes: ['最新说明', ''], count: 2 };
  chat.renderQuestion();
  assert.ok(input === role('input'), 'do not detach an in-progress composition when the same question updates');
  assert.ok(input === dom.document.activeElement);
  assert.deepEqual([input.selectionStart, input.selectionEnd], [1, 3]);
  assert.equal(role('opt').textContent, 'C');
  oldOption.click();
  dom.dispatch(input, 'keydown', { key: 'Enter' });
  assert.equal(replies.length, 0, 'neither a stale button nor the IME confirmation can answer');
  dom.dispatch(input, 'compositionend');
  dom.dispatch(input, 'keydown', { key: 'Enter' });
  assert.equal(replies.length, 0, 'the WebKit Enter redispatch still belongs to the IME');
  input.value = '中文回答';
  dom.dispatch(input, 'keydown', { key: 'Enter' });
  assert.equal(replies.length, 1);
  assert.equal(replies[0].body.text, '中文回答');
  receipt.resolve({ status: 'sent', id: 'q1' });
  await flush();
  assert.equal(chat.answeredQuestion, 'q1');
});

test('a redrawn confirmation-only step cannot inherit the free-answer field', async t => {
  const { chat, card, role, dom, replies } = await waitingChat(t, 'claude');
  const old = role('input');
  old.value = '还没发送';
  old.focus();
  card.ask = { ...card.ask, options: ['提交答案'] };
  chat.renderQuestion();
  assert.equal(role('input') === old, true, 'a normal option with this name still allows custom text');
  card.ask = { ...card.ask, count: 2, index: 1, questionID: 'batch#2' };
  chat.renderQuestion();
  assert.equal(role('input'), null);
  dom.dispatch(old, 'keydown', { key: 'Enter' });
  assert.equal(replies.length, 0);
});

test('a preview step takes the visible choice without offering text the CLI will refuse', async t => {
  const { chat, card, role, replies, receipt } = await waitingChat(t, 'claude');
  card.ask = { ...card.ask, preview: true, optionPreviews: ['+example', ''] };
  chat.renderQuestion();
  assert.equal(role('input') === null, true);
  role('opt').click();
  assert.equal(replies.length, 1);
  assert.equal(replies[0].body.text, 'A');
  receipt.resolve({ status: 'sent', id: card.ask.questionID });
  await flush();
});
