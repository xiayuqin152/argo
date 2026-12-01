// Pending Agent launches (FT72-01/02). An Agent asked for in a worktree whose
// initialisation has not succeeded is kept by loomd (GET /api/launches); its
// placeholder tab 「等初始化 · CLI」 shows the elapsed time, the current
// command and the last log lines, with 取消启动 / 跳过初始化直接启动, and
// a failure in place with 重试初始化 (no modal). When loomd starts the
// Agent its terminal replaces the placeholder in the same slot
// (terminals.launchStarted). The placeholder is rendered from loomd's record,
// so it is back after a reload, in another window, or after loomd restarts.
import { h, bus, basename, cliLogo, debounce } from './util.js';
import { api, ApiError } from './api.js';
import { app } from './state.js';
import { registerPaneType, addPane, addPaneColumn, closePane, notePaneFocus, revealPane, launchStarted, dropLaunch, watchSetup, statusEl, workspaceStatus, leafKeysOf } from './terminals.js';
import { createPaneCloseButton } from './pane-close.js';
import { contextExists, contextOf } from './contexts.js';
import { toast } from './ui.js';
import { logLines, launchPhase, waitStart, clockText, planLaunches } from './launches-model.js';

const records = new Map(); // id -> launch view (every workspace this page read)
const shown = new Map();   // id -> LaunchPane
// FT72-03: the launches of one task share a batch ({task}); its failed
// initialisations get one summary toast, replaced (not stacked) as more fail.
const batchOf = new Map(); // launch id -> batch
function noteSetupFailed(id) {
  const b = batchOf.get(id);
  if (!b) return;
  b.failed ||= [];
  if (b.failed.includes(id)) return;
  b.failed.push(id);
  b.toast?.remove();
  b.toast = toast(`任务 ${b.task}：${b.failed.length} 个仓库初始化失败`, 'err', {
    action: { label: '查看', run: () => { const first = b.failed.find((x) => shown.has(x)); if (first) revealPane('launch:' + first, { focus: true }); } },
  });
}

const PHASE_TEXT = {
  waiting: '工作树初始化中，完成后自动启动 Agent',
  launching: '正在启动 Agent…',
  'setup-failed': '工作树初始化失败，Agent 没有启动',
  'setup-unknown': '读不了工作树初始化状态，Agent 没有启动',
  'launch-failed': '初始化已完成，但 Agent 没有启动',
};

class LaunchPane {
  constructor(leaf, ctx) {
    this.kind = 'launch';
    this.id = leaf.id;
    this.key = 'launch:' + leaf.id;
    this.ctx = ctx;
    this.leaf = leaf;
    this.info = { cwd: records.get(leaf.id)?.cwd || leaf.cwd || '' };
    this.phase = null;
    this.busy = false;
    this.timer = 0;
    this.unwatch = null;
    this.logoEl = h('span.launch-logo');
    this.nameEl = h('span.nm');
    this.dirEl = h('span.dir');
    this.body = h('div.launch-body');
    this.el = h('div.pane.launch-pane', { dataset: { pane: this.key, launch: this.id }, tabindex: '-1' },
      h('div.pane-head', this.logoEl, this.nameEl, this.dirEl, createPaneCloseButton(() => this.cancel())),
      this.body);
    this.el.addEventListener('focusin', () => notePaneFocus(this.key));
    this.el.addEventListener('mousedown', () => notePaneFocus(this.key));
    shown.set(this.id, this);
    this.render();
  }
  view() { return records.get(this.id) || { id: this.id, state: 'waiting', profile: this.leaf.cli, created: this.leaf.created, cwd: this.leaf.cwd }; }
  cli() { const v = this.view(); return v.profile || this.leaf.cli || 'Agent'; }
  label() { return `等初始化 · ${this.cli()}`; }
  logo() { const v = this.view(); return cliLogo(v.command || this.leaf.command || v.profile || '', v.engine || this.leaf.engine || ''); }
  status() { return this.phase === 'setup-failed' || this.phase === 'setup-unknown' || this.phase === 'launch-failed' ? 'error' : 'working'; }
  update() { this.render(); }
  refit() {}
  ensureOpen() {}
  focus() { this.el.focus({ preventScroll: true }); notePaneFocus(this.key); }
  // Closing the tab or pane is 「取消启动」 (BG98-01): the same request as
  // the button, and the tab stays when loomd refuses (e.g. 409 while the
  // Agent is being started — it will take this slot).
  beforeClose() { return this.gone ? true : this.requestCancel(); }
  dispose() {
    clearInterval(this.timer);
    this.timer = 0;
    this.unwatch?.();
    this.unwatch = null;
    if (shown.get(this.id) === this) shown.delete(this.id);
    this.el.remove();
  }

  render() {
    const v = this.view();
    this.info.cwd = v.cwd || this.info.cwd;
    this.nameEl.textContent = this.label();
    this.logoEl.replaceChildren(this.logo());
    this.dirEl.textContent = v.worktree ? basename(v.worktree) : '';
    const phase = launchPhase(v);
    if (phase !== this.phase) {
      this.build(phase);
      if (phase === 'setup-failed') noteSetupFailed(this.id);
    }
    this.fill(v);
    this.watch(v);
  }
  // One structure per phase; fill() only changes text, so a focused button
  // keeps its focus while the log and the clock move.
  build(phase) {
    const hadFocus = this.body.contains(document.activeElement);
    this.phase = phase;
    this.stateEl = h('div.launch-state', statusEl(this.status()), h('span', PHASE_TEXT[phase] || ''));
    this.clockEl = h('span.launch-clock', { 'aria-hidden': 'true' });
    this.cmdEl = h('code');
    this.factsEl = h('div.launch-facts');
    this.logEl = h('pre.wt-log', { role: 'log', 'aria-label': '初始化日志（最后 8 行）' });
    this.promptEl = h('div.hint.launch-prompt');
    this.errEl = h('div.error-text', { role: 'alert' });
    const btn = (label, onclick, primary = false) => h('button.btn.sm' + (primary ? '.primary' : ''), { type: 'button', onclick }, label);
    const acts = {
      waiting: [btn('跳过初始化直接启动', () => this.act('skip')), btn('取消启动', () => this.cancel())],
      launching: [],
      'setup-failed': [btn('重试初始化', () => this.act('retry'), true), btn('跳过并启动', () => this.act('skip')), btn('取消启动', () => this.cancel())],
      'setup-unknown': [btn('重新检查', () => this.act('retry'), true), btn('跳过并启动', () => this.act('skip')), btn('取消启动', () => this.cancel())],
      'launch-failed': [btn('重试启动', () => this.act('retry'), true), btn('取消启动', () => this.cancel())],
    }[phase] || [];
    this.buttons = acts;
    // Native replaceChildren turns null into the text "null"; h() skips it.
    this.body.replaceChildren(...[
      h('div.launch-head', this.stateEl, phase === 'waiting' ? h('span.launch-elapsed', '已用 ', this.clockEl) : null),
      phase === 'setup-unknown' ? null : h('div.launch-cmd', h('span.k', phase === 'setup-failed' ? '失败命令' : '当前命令'), this.cmdEl),
      this.factsEl, this.logEl, this.promptEl, this.errEl,
      acts.length ? h('div.launch-acts', ...acts) : null,
    ].filter(Boolean));
    if (hadFocus) (acts[0] || this.el).focus({ preventScroll: true });
    clearInterval(this.timer);
    this.timer = 0;
    if (phase === 'waiting') this.timer = setInterval(() => {
      if (!document.hidden && this.el.isConnected && this.el.offsetParent !== null) this.tick(); // hidden page or tab: no periodic work until shown
    }, 1000);
  }
  fill(v) {
    const st = v.setup || {};
    this.tick();
    this.cmdEl.textContent = st.command || (this.phase === 'waiting' ? '准备中…' : '—');
    const facts = [];
    if (this.phase === 'setup-failed') {
      const code = st.exitCode !== undefined && st.exitCode !== null ? `退出码 ${st.exitCode}` : '';
      if (code && !(st.error || '').includes(code)) facts.push(h('span', code));
      if (st.error) facts.push(h('span.error-text', st.error));
    }
    if (this.phase === 'setup-unknown' && st.error) facts.push(h('span.error-text', st.error));
    if (this.phase === 'launch-failed' && v.error) facts.push(h('span.error-text', v.error));
    if (st.portRange) facts.push(h('span.hint', `端口段 ${st.portRange}`));
    this.factsEl.replaceChildren(...facts);
    this.factsEl.hidden = !facts.length;
    const log = logLines(st.logTail);
    if (this.logEl.textContent !== log) this.logEl.textContent = log;
    this.logEl.hidden = !log;
    const first = (v.prompt || '').split('\n')[0];
    this.promptEl.textContent = v.prompt ? `启动后发送需求：${first.length > 60 ? first.slice(0, 60) + '…' : first}${v.prompt.includes('\n') ? '（多行）' : ''}` : '';
    this.promptEl.hidden = !v.prompt;
    for (const b of this.buttons) b.disabled = this.busy;
  }
  tick() {
    if (this.phase !== 'waiting' || !this.clockEl) return;
    const t0 = waitStart(this.view());
    this.clockEl.textContent = t0 ? clockText(Date.now() - t0) : '';
  }
  // While waiting, the shared worktree poller (terminals.js) brings the
  // command and log; it stops itself at a terminal state.
  watch(v) {
    const want = this.phase === 'waiting' && v.worktree ? v.worktree : '';
    if (want === this.watching) return;
    this.unwatch?.();
    this.unwatch = null;
    this.watching = want;
    if (!want) return;
    this.unwatch = watchSetup(want, (st) => {
      const cur = records.get(this.id);
      if (!cur || this.phase !== 'waiting') return;
      records.set(this.id, { ...cur, setup: st });
      this.fill(records.get(this.id));
      // loomd turns the record into blocked (or starts the Agent) itself and
      // says so on the agents socket; read it at once instead of waiting.
      if (st.state !== 'pending' && st.state !== 'running') refreshSoon(cur.ws);
    });
  }

  async act(kind) {
    if (this.busy) return;
    this.busy = true;
    this.errEl.textContent = '';
    this.fill(this.view());
    try {
      if (kind === 'skip') {
        const info = await api.skipLaunch(this.id);
        records.delete(this.id);
        launchStarted(this.id, info);
        return;
      }
      const v = await api.retryLaunch(this.id);
      records.set(this.id, v);
    } catch (e) {
      if (e instanceof ApiError && e.status === 404) { this.gone = true; records.delete(this.id); dropLaunch(this.id); return; }
      this.errEl.textContent = (kind === 'skip' ? '启动失败：' : '重试失败：') + e.message;
    } finally {
      this.busy = false;
    }
    if (this.el.isConnected || records.has(this.id)) this.render();
  }
  // Every 取消启动 (buttons, pane ✕, tab ✕) is one path: closePane →
  // beforeClose → requestCancel.
  cancel() { return closePane(this.key, { ask: false }); }
  // true when the launch no longer exists (cancelled now, or gone already).
  async requestCancel() {
    if (this.busy) return false;
    this.busy = true;
    this.errEl.textContent = '';
    this.fill(this.view());
    try { await api.cancelLaunch(this.id); }
    catch (e) {
      if (!(e instanceof ApiError && e.status === 404)) {
        this.busy = false;
        const msg = e instanceof ApiError && e.body?.code === 'launch_launching'
          ? '没有取消：Agent 正在启动，启动后会出现在这个标签里'
          : '取消失败：' + e.message;
        this.errEl.textContent = msg;
        this.fill(this.view());
        // The tab's ✕ may have been clicked while this pane is not on screen.
        toast(msg, 'err');
        return false;
      }
    }
    this.busy = false;
    this.gone = true;
    records.delete(this.id);
    return true;
  }
}
registerPaneType('launch', { create: (leaf, ctx) => new LaunchPane(leaf, ctx) });

// The layout's placeholder leaves of the current workspace.
function shownIds() {
  const ids = new Set();
  for (const c of Object.values(app.ui.contexts || {})) for (const tab of c.tabs || []) {
    for (const k of leafKeysOf(tab)) if (k.startsWith('launch:')) ids.add(k.slice(7));
  }
  return ids;
}

function contextFor(v, ctx) {
  if (ctx && contextExists(app.ws, ctx)) return ctx;
  if (v.context && contextExists(app.ws, v.context)) return v.context;
  return contextOf(app.ws, v.cwd) || app.ui.ctx;
}

// tab: join that tab as a column (WF-01, a task's later repos) instead of
// opening a new one; the focus then stays where it is, like the Agent's.
function place(v, ctx, focus, tab = '') {
  const c = contextFor(v, ctx);
  if (!c) return null;
  const leaf = { k: 'launch', id: v.id, cli: v.profile, command: v.command, engine: v.engine, cwd: v.cwd, created: v.created };
  return (tab && addPaneColumn(leaf, c, tab)) || addPane(leaf, { ctx: c, focus: focus && !tab });
}

export async function refreshLaunches(ws = app.wsId) {
  if (!ws) return;
  let list;
  try { list = await api.launches(ws); } catch { return; } // keep what is shown
  if (!Array.isArray(list)) return;
  for (const v of list) records.set(v.id, v);
  if (ws !== app.wsId || workspaceStatus() !== 'ready') return;
  const plan = planLaunches(list, shownIds());
  // A record whose own request is still waiting for its reply is placed by
  // that reply (with its tab and focus), not here.
  plan.add = plan.add.filter((v) => !requesting.has(v.cwd));
  // The Agent may already have a pane (its terminal came in a list read
  // first): the placeholder then just goes.
  for (const v of plan.start) if (!launchStarted(v.id, v.terminal)) { records.delete(v.id); dropLaunch(v.id); }
  for (const id of plan.drop) { records.delete(id); dropLaunch(id); }
  for (const v of plan.add) place(v, null, false);
  for (const v of list) if (v.state !== 'started') shown.get(v.id)?.render();
}
const requesting = new Map(); // cwd -> this page's createAgent requests in flight
bus.on('agent-request', ({ cwd, active }) => {
  const n = (requesting.get(cwd) || 0) + (active ? 1 : -1);
  if (n > 0) requesting.set(cwd, n); else requesting.delete(cwd);
});
const pending = new Set();
const flush = debounce(() => { for (const ws of pending) { pending.delete(ws); void refreshLaunches(ws); } }, 100);
function refreshSoon(ws) { if (ws) { pending.add(ws); flush(); } }

bus.on('launches-changed', (e) => { if (e?.ws === app.wsId) refreshSoon(e.ws); });
bus.on('launch-pending', ({ launch, ctx, tab, batch }) => {
  if (!launch?.id) return;
  records.set(launch.id, launch);
  if (batch) batchOf.set(launch.id, batch);
  place(launch, ctx, true, tab);
});
bus.on('launch-duplicate', ({ id, message }) => {
  toast(message || '已有一个 Agent 在等这个工作树初始化', 'warn');
  if (id) revealPane('launch:' + id, { focus: true });
});
