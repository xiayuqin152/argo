import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { questionFields } from '../../js/agent-reply.js';

const read = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const section = (source, start, end) => {
  const first = source.indexOf(start), last = source.indexOf(end, first);
  assert.ok(first >= 0 && last > first, start);
  return source.slice(first, last);
};

const browser = read('browser.js');
const terminals = read('terminals.js');

function makeClassList(initial = []) {
  const set = new Set(initial);
  return {
    add: (...names) => names.forEach((n) => set.add(n)),
    remove: (...names) => names.forEach((n) => set.delete(n)),
    contains: (n) => set.has(n),
    toggle(n, force) {
      const on = force === undefined ? !set.has(n) : !!force;
      if (on) set.add(n); else set.delete(n);
      return on;
    },
  };
}

function makeEl(tag = 'div', props = {}, ...kids) {
  const [, ...cls] = tag.split('.');
  const textInit = kids.filter((k) => typeof k === 'string').join('');
  const el = {
    tag,
    hidden: !!props.hidden,
    title: props.title || '',
    textContent: textInit,
    offsetHeight: 36,
    classList: makeClassList(cls),
    style: { setProperty: () => {}, removeProperty: () => {} },
    children: kids.filter((k) => k && typeof k === 'object'),
    listeners: new Map(),
    onclick: props.onclick || null,
    onpointerdown: props.onpointerdown || null,
    addEventListener(type, fn) { this.listeners.set(type, fn); },
    append(...nodes) { this.children.push(...nodes.filter((k) => k && typeof k === 'object')); },
    contains(target) { return target === this || this.children.some((c) => c?.contains?.(target)); },
    querySelector(sel) {
      if (sel === 'button') return this.children.find((c) => String(c?.tag).startsWith('button')) || null;
      return null;
    },
    focus() {},
  };
  return el;
}

test('browser preview mini-window persists compact state across session switches and allows shrinking even when taken over', () => {
  let saves = 0;
  let releasedTakeovers = 0;
  const focusedKeys = [];
  const tabObj = { id: 't1', url: 'https://example.test/docs', owner: 'run:r1', takeover: false, agentWaiting: false, loading: false };
  const env = {
    h: makeEl,
    icon: (name) => ({ tag: 'svg', name }),
    globe: () => ({ tag: 'svg', name: 'globe' }),
    trackPointer: () => () => {},
    saveUiNow: () => { saves++; },
    scheduleFrames: () => {},
    notePaneFocus: (key) => focusedKeys.push(key),
    queueMicrotask: (fn) => fn(),
    nativeBrowser: () => {},
    activeHostID: () => 'host1',
    domainOf: () => 'example.test',
    app: { wsId: 'w1', settings: { browserPreview: true }, ui: { browser: {} } },
    assistance: new Map(),
    loadErrors: new Map(),
    recording: null,
    picking: null,
    activity: new Map(),
    M: { busyActivity: () => false, actionText: () => '' },
  };
  vm.createContext(env);
  const proto = vm.runInContext(`(class {
${section(browser, '  makePreview() {', '  canCloseEmpty() {')}
}).prototype`, env);

  const st = { tab: 't1', run: 'r1', terminal: 'term-a', autoBrowser: { hostID: 'host1', ws: 'w1', group: 'g1', session: 'w1/run/r1' }, compact: true };

  const mountPane = () => {
    const pane = Object.create(proto);
    pane.id = 'b1';
    pane.key = 'browser:b1';
    pane.ws = 'w1';
    pane.hostID = 'host1';
    pane.native = true;
    pane.disposed = false;
    pane.st = JSON.parse(JSON.stringify(st));
    pane.bar = makeEl('div.bw-bar');
    pane.connectionState = { hidden: true };
    pane.findUI = { state: { open: false } };
    pane.el = makeEl('div.pane.bw-pane');
    pane.cur = () => tabObj;
    pane.focus = () => {};
    pane.hidePane = () => {};
    pane.releaseTakeover = () => { releasedTakeovers++; tabObj.takeover = false; pane.renderPreview(pane.cur()); };
    pane.makePreview();
    pane.renderPreview(pane.cur());
    return pane;
  };

  // 1. Initial mount starts in compact mini-window mode.
  let pane = mountPane();
  assert.equal(pane.compact, true);
  assert.equal(pane.el.classList.contains('bw-previewing'), true);
  assert.equal(pane.previewTake.textContent, '接管');

  // 2. User expands and takes over: st.compact becomes false, autoBrowser cleared, takeover active.
  pane.expandPreview(true);
  tabObj.takeover = true;
  pane.renderPreview(pane.cur());
  assert.equal(pane.compact, false);
  assert.equal(pane.st.compact, false);
  assert.equal(pane.st.autoBrowser, undefined);
  assert.equal(pane.previewToggle.hidden, false, 'previewToggle ("缩至会话小窗") must remain visible even while taken over!');

  // 3. While taken over, user clicks "缩至会话小窗" (previewToggle): shrinks to mini-window and saves compact=true!
  const beforeSaves = saves;
  focusedKeys.length = 0;
  pane.previewToggle.onclick();
  assert.equal(pane.compact, true);
  assert.equal(pane.st.compact, true);
  assert.ok(saves > beforeSaves);
  assert.deepEqual(focusedKeys, ['terminal:term-a']);
  assert.equal(pane.el.classList.contains('bw-previewing'), true, 'taken-over browser must shrink to mini-window when requested');
  assert.equal(pane.previewAction.textContent, '已接管');
  assert.equal(pane.previewTake.textContent, '交还');

  // 4. Switch to another session (dispose) and switch back (remount while takeover is STILL true):
  //    MUST stay in mini-window mode!
  Object.assign(st, pane.st);
  pane = mountPane();
  assert.equal(pane.compact, true, 'remounting taken-over session browser must preserve compact=true');
  assert.equal(pane.el.classList.contains('bw-previewing'), true);
  assert.equal(pane.previewAction.textContent, '已接管');
  assert.equal(pane.previewTake.textContent, '交还');

  // 5. Clicking "交还" directly on the mini-window hands back to Agent while staying in mini-window mode!
  pane.previewTake.onclick();
  assert.equal(releasedTakeovers, 1);
  assert.equal(pane.compact, true);
  assert.equal(pane.el.classList.contains('bw-previewing'), true);
  assert.equal(pane.previewAction.textContent, '已打开');
  assert.equal(pane.previewTake.textContent, '接管');
});

test('isPreviewing gates pane focus and focusActive only redirects paired previewing browsers', () => {
  const noted = [];
  const paneObj = {
    key: 'browser:b1',
    compact: true,
    previewBar: { offsetHeight: 36 },
    el: makeEl('div.pane.bw-pane.bw-previewing'),
    sendFrame: () => {},
    isPreviewing() {
      return !!this.compact && !!this.el?.classList?.contains('bw-previewing')
        && (!this.previewBar || this.previewBar.offsetHeight !== 0);
    },
  };
  const listenerCode = section(browser, "    this.el.addEventListener('focusin'", '    this.ro = new ResizeObserver');
  const listenerEnv = { notePaneFocus: (k) => noted.push(k) };
  vm.createContext(listenerEnv);
  vm.runInContext(`(function () {\n${listenerCode}\n})`, listenerEnv).call(paneObj);

  paneObj.el.listeners.get('mousedown')();
  paneObj.el.listeners.get('focusin')();
  assert.deepEqual(noted, [], 'active mini-window mousedown/focusin must not hijack tab.focus');

  // When rendered full-size (e.g. Terminal mode where previewBar.offsetHeight === 0), focus IS recorded.
  paneObj.previewBar.offsetHeight = 0;
  paneObj.el.listeners.get('mousedown')();
  assert.deepEqual(noted, ['browser:b1'], 'full-size browser pane records focus even if st.compact was true');

  // Verify focusActive routes stale tab.focus === "browser:b1" to paired "terminal:term-a" when previewing,
  // and does NOT redirect a detached browser tab.
  let focusedTarget = null;
  const onFocusCalls = [];
  const termPane = { id: 'term-a', key: 'terminal:term-a', kind: 'terminal', ctx: 'ctx', el: { isConnected: true }, chat: { active: true }, focus: () => { focusedTarget = 'terminal:term-a'; } };
  const compactBrowser = {
    id: 'b1', key: 'browser:b1', kind: 'browser', compact: true, started: true,
    st: { terminal: 'term-a' }, ctx: 'ctx', el: { isConnected: true },
    isPreviewing: () => true,
    focus: () => { focusedTarget = 'browser:b1'; },
  };
  const pairedTab = { id: 'tab-1', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 'term-a' }, b: { k: 'browser', id: 'b1' } }, focus: 'browser:b1' };
  const detachedBrowser = {
    id: 'b2', key: 'browser:b2', kind: 'browser', compact: true, started: true,
    st: { terminal: 'term-a', detached: true }, ctx: 'ctx', el: { isConnected: true },
    isPreviewing: () => false,
    focus: () => { focusedTarget = 'browser:b2'; },
  };
  const detachedTab = { id: 'tab-2', tree: { k: 'browser', id: 'b2' }, focus: 'browser:b2' };
  const panes = new Map([['terminal:term-a', termPane], ['browser:b1', compactBrowser], ['browser:b2', detachedBrowser]]);
  let activeId = 'tab-1';
  const termEnv = {
    pendingNewTab: null,
    cur: () => 'ctx',
    T: () => ({ active: activeId, tabs: [pairedTab, detachedTab] }),
    panes,
    termKey: (id) => `terminal:${id}`,
    leafKeys: (tree) => tree.k ? [`${tree.k}:${tree.id}`] : ['terminal:term-a', 'browser:b1'],
    onFocus: (k) => { onFocusCalls.push(k); pairedTab.focus = k; },
    focusNextFrame: (fn) => fn(),
  };
  vm.createContext(termEnv);
  const focusActive = vm.runInContext(`(${section(terminals, 'function focusActive(', 'export const focusCurrent =')})`, termEnv);
  focusActive();
  assert.equal(focusedTarget, 'terminal:term-a');
  assert.deepEqual(onFocusCalls, ['terminal:term-a']);

  activeId = 'tab-2';
  focusActive();
  assert.equal(focusedTarget, 'browser:b2', 'detached browser tab keeps its own focus');
});

test('focusActive redirects compact paired browser with deferred offscreen render (_updateDirty) or deferRender before next frame', () => {
  let focusedTarget = null;
  let browserRetained = false;
  const onFocusCalls = [];
  const scheduledFrames = [];
  const termPane = {
    id: 'term-a', key: 'terminal:term-a', kind: 'terminal', ctx: 'ctx',
    el: { isConnected: true }, chat: { active: true },
    focus: () => { focusedTarget = 'terminal:term-a'; },
  };
  const deferredBrowser = {
    id: 'b1', key: 'browser:b1', kind: 'browser', compact: true, started: true, _updateDirty: true,
    st: { terminal: 'term-a', compact: true }, ctx: 'ctx', el: makeEl('div.pane.bw-pane'),
    isPreviewing() { return !!this.compact && this.el.classList.contains('bw-previewing'); },
    focus() {
      if (this._updateDirty) { this._updateDirty = false; this.el.classList.add('bw-previewing'); }
      if (this.isPreviewing()) { browserRetained = true; this.compact = false; this.st.compact = false; }
      focusedTarget = 'browser:b1';
    },
  };
  deferredBrowser.el.isConnected = true;
  const pairedTab = { id: 'tab-1', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 'term-a' }, b: { k: 'browser', id: 'b1' } }, focus: 'browser:b1' };
  const panes = new Map([['terminal:term-a', termPane], ['browser:b1', deferredBrowser]]);
  const app = { settings: { workspaceMode: 'session', browserPreview: true } };
  const termEnv = {
    app,
    pendingNewTab: null,
    cur: () => 'ctx',
    T: () => ({ active: 'tab-1', tabs: [pairedTab] }),
    panes,
    termKey: (id) => `terminal:${id}`,
    leafKeys: () => ['terminal:term-a', 'browser:b1'],
    onFocus: (k) => { onFocusCalls.push(k); pairedTab.focus = k; },
    focusNextFrame: (fn, opts) => { scheduledFrames.push({ fn, opts }); },
  };
  vm.createContext(termEnv);
  const focusActive = vm.runInContext(`(${section(terminals, 'function focusActive(', 'export const focusCurrent =')})`, termEnv);

  // Case 1: started: true, _updateDirty: true without .bw-previewing yet (offscreen reload/workspace switch).
  focusActive();
  assert.equal(scheduledFrames.length, 1);
  assert.equal(scheduledFrames[0].opts.valid(), true);
  scheduledFrames.pop().fn();
  assert.equal(focusedTarget, 'terminal:term-a', 'dirty offscreen compact browser must redirect focus to paired terminal');
  assert.equal(browserRetained, false, 'browser.focus() -> retain() must not run');
  assert.equal(deferredBrowser.compact, true);
  assert.deepEqual(onFocusCalls, ['terminal:term-a']);

  // Case 2: render deferred by press.js deferRender during a click (_updateDirty: false, no .bw-previewing yet
  // when focusActive runs, then deferred render adds .bw-previewing before the animation frame fires).
  focusedTarget = null;
  onFocusCalls.length = 0;
  pairedTab.focus = 'browser:b1';
  deferredBrowser._updateDirty = false;
  deferredBrowser.el.classList.remove('bw-previewing');
  focusActive();
  assert.equal(scheduledFrames.length, 1);
  assert.equal(pairedTab.focus, 'browser:b1', 'not yet previewing during click');
  // press.js microtask flushes render() before requestAnimationFrame fires:
  deferredBrowser.el.classList.add('bw-previewing');
  assert.equal(scheduledFrames[0].opts.valid(), true);
  scheduledFrames.pop().fn();
  assert.equal(focusedTarget, 'terminal:term-a', 'focusNextFrame callback re-checks preview pair and redirects to terminal');
  assert.equal(browserRetained, false);
  assert.equal(deferredBrowser.compact, true);
  assert.deepEqual(onFocusCalls, ['terminal:term-a']);

  // Case 3: Terminal workspaceMode must not redirect an unrendered dirty browser pane.
  focusedTarget = null;
  onFocusCalls.length = 0;
  pairedTab.focus = 'browser:b1';
  deferredBrowser._updateDirty = true;
  deferredBrowser.el.classList.remove('bw-previewing');
  app.settings.workspaceMode = 'terminal';
  focusActive();
  scheduledFrames.pop().fn();
  assert.equal(focusedTarget, 'browser:b1', 'terminal mode keeps browser focus when not previewing');
});

test('unmanaged plain-text endsAsking hides redundant 等你回答/去终端回答 card and enables visible/acceptable reply suggestion', async () => {
  const agentChatSrc = read('agent-chat.js');
  const env = {
    h: makeEl,
    questionFields,
    askLabels: (ask) => ask?.kind === 'permission' ? { title: '等你批准', go: '去终端批准' } : { title: '等你回答', go: '去终端回答' },
    askChoices: (ask) => ({ options: (ask?.options || []).map((label) => ({ label, note: '' })), note: '', step: '' }),
    UNKNOWN_DELIVERY_MESSAGE: '接收结果未知',
    AbortController,
  };
  vm.createContext(env);
  const proto = vm.runInContext(`(class {
${section(agentChatSrc, '  isPlainTextAsk(', '  async resumeErroredRun(')}
${section(agentChatSrc, '  hasPendingApproval() {', '  supportsTerminalSuggestion() {')}
${section(agentChatSrc, '  syncGhostSuggestionProbe(', '  dispose(')}
}).prototype`, env);

  let suggestionProbes = 0;
  let currentCard = null;
  let selectionRange = null;
  const chat = Object.create(proto);
  chat.p = { id: 'term-u1', hostID: 'host1', ws: 'w1' };
  chat.identity = { engine: 'claude', id: 'sess-1' };
  chat.identityKey = 'claude:sess-1';
  chat.active = true;
  chat.visible = true;
  chat.disposed = false;
  chat.ghostUnsupported = false;
  chat.sending = new Set();
  chat.attachments = [];
  chat.windowPage = { items: [{ type: 'message', role: 'assistant', text: '是否按方案 A 推进？' }] };
  chat.end = 42;
  chat.basePlaceholder = '描述目标，或输入 / 使用命令…';
  chat.input = {
    value: '',
    placeholder: chat.basePlaceholder,
    setSelectionRange(start, end) { selectionRange = [start, end]; },
  };
  chat.ghostTextEl = makeEl('span.chat-ghost-text');
  chat.ghostBadgeEl = makeEl('button.chat-ghost-badge');
  chat.ghostOverlay = makeEl('div.chat-ghost', { hidden: true }, chat.ghostTextEl, chat.ghostBadgeEl);
  chat.cards = {
    children: [],
    replaceChildren(...nodes) { this.children = nodes; },
    append(...nodes) { this.children.push(...nodes); },
  };
  chat.runStatus = { hidden: true };
  chat.syncRun = () => {};
  chat.canRender = () => true;
  chat.currentCard = () => currentCard;
  chat.renderModel = () => {};
  chat.renderRun = () => {};
  chat.updateDeliveryControls = (card) => {
    chat.syncGhostSuggestionProbe(card);
    chat.syncGhostOverlay(card);
  };
  chat.isDead = () => false;
  chat.syncScreenDialogProbe = () => {};
  chat.currentEngine = () => 'claude';
  chat.supportsTerminalSuggestion = () => true;
  chat.isComposerReady = () => true;
  chat.sessionContext = () => ({ id: 'ctx' });
  chat.sameSession = () => true;
  chat.editDraft = () => {};
  chat.syncDraftPresence = () => {};
  chat.resizeInput = () => {};
  chat.updateComposer = () => { chat.syncGhostOverlay(); };
  chat.saveDraft = () => {};
  chat.focus = () => {};
  chat.optionTone = () => '';
  chat.appendScreenDialogButtons = (block, menu, _canEsc, go) => { block.append(makeEl('button.btn.sm', {}, menu.options[0]), makeEl('button.btn.sm', {}, go)); };
  chat.api = {
    answerTerminalDialog: async () => ({ sent: true }),
    terminalSuggestion: async () => { suggestionProbes++; return { suggestion: '按方案 A 推进', source: 'model' }; },
  };

  // 1. Plain-text endsAsking (both new plainText:true and legacy remote without questionID/options):
  //    must NOT render div.chat-question ("等你回答 / 去终端回答"), must probe terminalSuggestion,
  //    must render visible ghost overlay, and must allow accepting and dismissing the suggestion!
  const plainTextAsks = [
    { kind: 'question', text: '是否按方案 A 推进？', plainText: true },
    { kind: 'question', text: '是否按方案 A 推进？' },
  ];
  for (let i = 0; i < plainTextAsks.length; i++) {
    const ask = plainTextAsks[i];
    currentCard = { state: 'waiting', stateAt: 't-' + JSON.stringify(ask), ask };
    chat.screenDialog = null;
    chat.askKey = null;
    chat.input.value = '';
    chat.input.placeholder = chat.basePlaceholder;
    selectionRange = null;
    chat.cancelGhostProbe({ clearState: true });
    chat.syncGhostOverlay();
    chat.renderQuestion();
    assert.equal(chat.cards.children.length, 0, 'plain-text endsAsking must not render redundant 等你回答/去终端回答 card');
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(chat.ghostSuggestion, '按方案 A 推进', 'plain-text endsAsking must still trigger recommended reply probe');
    assert.equal(chat.isGhostVisible(), true, 'isGhostVisible must return true for plain-text endsAsking');
    assert.equal(chat.ghostOverlay.hidden, false, 'ghostOverlay must become visible for plain-text endsAsking');
    assert.equal(chat.ghostTextEl.textContent, '按方案 A 推进', 'ghostTextEl must display the suggestion text');
    assert.match(chat.ghostBadgeEl.title, /按方案 A 推进/);
    assert.equal(chat.input.placeholder, '', 'native placeholder clears while ghost overlay is visible');

    if (i === 0) {
      assert.equal(chat.acceptGhostSuggestion(), true, 'acceptGhostSuggestion must succeed when ghost is visible on plain-text waiting card');
      assert.equal(chat.input.value, '按方案 A 推进');
      assert.deepEqual(selectionRange, ['按方案 A 推进'.length, '按方案 A 推进'.length]);
      assert.equal(chat.isGhostVisible(), false);
      assert.equal(chat.ghostOverlay.hidden, true);
      assert.equal(chat.ghostTextEl.textContent, '');
      assert.equal(chat.acceptGhostSuggestion(), false, 'consumed ghost suggestion cannot be accepted twice');
    } else {
      assert.equal(chat.dismissGhostSuggestion(), true, 'dismissGhostSuggestion must succeed when ghost is visible on plain-text waiting card');
      assert.equal(chat.input.value, '');
      assert.equal(chat.ghostSuggestion, '');
      assert.equal(chat.isGhostVisible(), false);
      assert.equal(chat.ghostOverlay.hidden, true);
      assert.equal(chat.ghostTextEl.textContent, '');
      assert.equal(chat.input.placeholder, chat.basePlaceholder);
      assert.equal(chat.dismissGhostSuggestion(), false);
    }
  }
  assert.equal(suggestionProbes, 2);

  // 2. Real AskUserQuestion tool dialog (with questionID / options) STILL renders div.chat-question
  //    and keeps ghost overlay hidden/rejected!
  chat.input.value = '';
  currentCard = {
    state: 'waiting',
    stateAt: 't-real-q',
    ask: { questionID: 'call:toolu_1', kind: 'question', text: '请选择部署环境？', options: ['测试环境', '预发环境'], plainText: false },
  };
  chat.askKey = null;
  chat.renderQuestion();
  assert.equal(chat.cards.children.length, 1, 'structured AskUserQuestion still renders chat-question card');
  chat.ghostStintKey = 'stint-real-q';
  chat.ghostSuggestion = '不应显示的建议';
  chat.ghostConsumedKey = '';
  chat.syncGhostOverlay();
  assert.equal(chat.isGhostVisible(), false, 'isGhostVisible must stay false for structured AskUserQuestion');
  assert.equal(chat.ghostOverlay.hidden, true);
  assert.equal(chat.ghostTextEl.textContent, '');
  assert.equal(chat.acceptGhostSuggestion(), false);
  assert.equal(chat.dismissGhostSuggestion(), false);

  // 3. Real terminal screenDialog STILL renders clickable confirmation buttons even if ask was plainText,
  //    and keeps ghost overlay hidden/rejected!
  currentCard = { state: 'waiting', stateAt: 't-screen', ask: { kind: 'question', text: 'Switch model?', plainText: true } };
  chat.screenDialog = { prompt: 'Switch model?', options: ['Yes', 'No'], fingerprint: 'fp1' };
  chat.askKey = null;
  chat.renderQuestion();
  assert.equal(chat.cards.children.length, 1, 'real terminal screenDialog still renders interactive card');
  chat.ghostStintKey = 'stint-screen';
  chat.ghostSuggestion = '不应显示的建议';
  chat.ghostConsumedKey = '';
  chat.syncGhostOverlay();
  assert.equal(chat.isGhostVisible(), false, 'isGhostVisible must stay false when screenDialog is open');
  assert.equal(chat.ghostOverlay.hidden, true);
  assert.equal(chat.ghostTextEl.textContent, '');
  assert.equal(chat.acceptGhostSuggestion(), false);
  assert.equal(chat.dismissGhostSuggestion(), false);
});

