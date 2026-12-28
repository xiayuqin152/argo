// Agent user-message rail: a compact locator beside the left edge of a
// managed Agent terminal pane.
//
// Every tick is one genuine user prompt from the native transcript
// (internal/agent/providers/userturns.go). Assistant output, skill or harness
// injections, tool results and compaction summaries never become ticks, and
// two prompts with the same text keep their separate native ids.
//
// A click locates the prompt in this terminal's own normal xterm buffer
// (scrollback included) and scrolls to the rendered line. A line is a
// candidate only when it starts with a known TUI prompt glyph (`>`, `›`, `❯`)
// and the normalized prefix of the prompt's first line follows immediately;
// assistant output, tool output and diffs are never candidates. Soft-wrapped
// rows are joined first, so `isWrapped` wrapping and CJK width do not hide the
// line. Identical prompts are bound from the bottom: the k-th mark from the
// bottom goes to the k-th match from the bottom. When the line is gone
// (trimmed scrollback, cleared buffer, alternate screen, an unknown TUI style)
// the rail says so and keeps the preview instead of guessing a row.
//
// ⌘↑/⌘↓ (prevCommand/nextCommand, FT2-04) step through the same located rows
// while the rail is available. Opening a finished, unread Agent whose last
// user message is above the viewport offers 「↑ 从本轮开头读」 (FT2-05); it
// never scrolls by itself and goes away on scrolling or input.
import { h, bus, morph } from './util.js';
import { app } from './state.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { copyText } from './clipboard.js';
import { directPayload } from './delivery-model.js';
import {
  MAX_TICKS, MATCH_MAX_LINES, normalizeUserTurns, compactWindow, previewText, logicalLines, locateTurns,
  autoLabel, stepTurn, readHintRow,
  turnReadSource, sameTurnSource, turnReadQuery, turnResponseMatches, adoptTurnSource,
} from './agentrail-model.js';
import { shortcutOf } from './commands.js';
import { count } from './perf.js';

export { MAX_TICKS, MATCH_MAX_LINES, normalizeUserTurns, compactWindow, previewText, logicalLines, locateTurns } from './agentrail-model.js';

const SLOT_PX = 12;          // fixed pitch of one tick row
const RAIL_PAD = 8;          // top/bottom breathing room
const FETCH_MS = 400;
const HIGHLIGHT_MS = 1200;   // the jumped-to line stays highlighted briefly
const NOT_FOUND = '这条用户消息已不在终端的回滚记录中';
const ALT_NOT_FOUND = '终端当前是全屏界面，无法定位这条消息';
const FIRST_TURN = '已经是第一条用户消息';
// How long after opening the Agent the transcript and replay may take to bring
// the last user message into the buffer before the read hint gives up.
const HINT_WAIT_MS = 4000;

// FT164-01: what a focused tick's keys do besides Enter.
const TICK_KEYS = '；按 C 复制全文，I 放进输入框';
const PREVIEW_LEAVE_MS = 300;

const visibleRails = new Set();

export function syncTermBodyRail(body = null) {
  const target = body || (typeof document !== 'undefined' && typeof document.querySelector === 'function' ? document.querySelector('.term-body') : null);
  if (!target) return;
  let has = false;
  for (const el of visibleRails) {
    if (!el.hidden && target.contains(el)) { has = true; break; }
  }
  target.classList.toggle('has-agent-rail', has);
}

export class AgentRail {
  constructor(pane) {
    this.pane = pane;
    this.ws = pane.ws || app.wsId;
    this.run = pane.agent?.run || '';
    this.unmanagedEngine = this.run ? '' : (pane.info?.unmanaged?.engine || '');
    this.unmanagedSession = this.run ? '' : (pane.info?.unmanaged?.session?.id || '');
    this.unmanagedState = this.run ? '' : (pane.info?.unmanaged?.state || '');
    this.terminal = pane.id;
    this.paneSource = this.readPaneSource();
    this.turnSource = this.paneSource;
    this.turns = [];
    this.turnsLoaded = false;
    this.turnsStale = true;
    this.turnsRev = '';
    this.pendingEventRev = '';
    this.loading = false;
    this.reloadAfterLoad = false;
    this.loadSeq = 0;
    this.loadTimer = null;
    this.loadCtl = null;
    this.etag = '';
    this.shown = [];             // visible turn indices in order
    this.located = new Map();    // nativeId -> found in the buffer at the last look (hover/click)
    this.cap = MAX_TICKS;
    this.windowStart = null;     // null follows the newest messages
    this.focusIndex = null;
    this.activeIndex = null;
    this.visible = false;
    this.intersecting = false;
    this.disposed = false;
    this.unsubs = [];
    this.ac = new AbortController();
    // Locating state. `rowByTurn` is valid only for `locateKey`; any write,
    // resize/reflow, buffer switch or transcript reload changes it.
    this.rowByTurn = new Map();
    this.locateKey = '';
    this.writeSeq = 0;
    this.turnsEpoch = 0;
    this.termRef = null;
    this.termHooks = [];
    this.highlight = null;
    this.nav = null;             // {index, top}: the turn the last jump landed on, the viewport it left
    this.hintUntil = 0;          // read hint armed until (ms), 0 = not armed
    this.hintCheck = 0;
    this.revealRaf = 0;
    this.revealSeq = 0;

    this.status = h('div.sr-only', { role: 'status', 'aria-live': 'polite' });
    this.preview = h('div.agent-rail-preview', { hidden: true });
    this.el = h('div.agent-rail', {
      role: 'group', tabindex: '0', 'aria-label': '用户消息', 'aria-orientation': 'vertical',
    }, this.preview, this.status);
    this.el.hidden = true;
    this.el.dataset.state = 'hidden';
    this.pane.el.append(this.el);
    this.pane.el.classList.add('has-agent-rail');
    // FT164-01: the preview has buttons now; the pointer crosses the gap
    // between a tick and its preview, so leaving closes only after a moment
    // and coming back keeps it.
    this.el.addEventListener('pointerleave', () => {
      clearTimeout(this.leaveTimer);
      this.leaveTimer = setTimeout(() => { if (!this.el.contains(document.activeElement)) this.close(); }, PREVIEW_LEAVE_MS);
    });
    this.el.addEventListener('pointerenter', () => clearTimeout(this.leaveTimer));
    this.el.addEventListener('focusout', (e) => { if (!this.el.contains(e.relatedTarget)) this.close(); });
    this.el.addEventListener('keydown', (e) => this.onKeyDown(e));
    this.el.addEventListener('wheel', (e) => this.onWheel(e), { passive: false });
    this.pane.host?.addEventListener('wheel', () => this.hideHint(), { passive: true, signal: this.ac.signal });
    this.onDocPointerDown = (e) => {
      if (!this.el.contains(e.target)) this.close();
    };
    this.onDocKeyDown = (e) => {
      if (e.key === 'Escape' && this.el.contains(document.activeElement) && !this.preview.hidden) {
        e.preventDefault();
        e.stopPropagation();
        this.close();
        this.el.focus();
      }
    };
    this.docListenersBound = false;
    document.addEventListener('visibilitychange', () => this.applyVisible(), { signal: this.ac.signal });
    this.unsubs.push(
      bus.on('workspace', () => this.applyVisible()),
      bus.on('agent-event', (m) => this.onAgentEvent(m)),
      bus.on('terminal-state', (m) => this.onTerminalState(m)),
    );
    if (typeof ResizeObserver === 'function') {
      this.ro = new ResizeObserver(() => this.resizeCap());
      this.ro.observe(this.pane.host);
    }
    this.attachObserver();
  }

  attachObserver() {
    if (typeof IntersectionObserver === 'function') {
      this.io = new IntersectionObserver((entries) => {
        this.intersecting = entries.some((e) => e.isIntersecting);
        this.applyVisible();
      }, { threshold: 0.01 });
      this.io.observe(this.pane.el);
    } else {
      this.intersecting = true;
      this.applyVisible();
    }
  }

  setHidden(hidden) {
    this.el.hidden = hidden;
    if (hidden) visibleRails.delete(this.el);
    else visibleRails.add(this.el);
    syncTermBodyRail();
  }

  applyVisible() {
    if (this.disposed) return;
    const v = !!this.intersecting && !document.hidden && (this.ws === app.wsId || !!this.pane.floating) && !this.pane.chat?.active;
    if (v === this.visible) return;
    this.visible = v;
    if (v) {
      this.resizeCap();
      if (this.hintUntil) this.scheduleHintCheck();
      if (!this.turnsLoaded || this.turnsStale) this.loadTurns();
      else this.renderTicks();
    } else {
      clearTimeout(this.leaveTimer);
      this.leaveTimer = 0;
      clearTimeout(this.loadTimer);
      this.loadTimer = null;
      if (this.loadCtl) {
        this.loadCtl.abort();
        this.loadCtl = null;
        this.loading = false;
        this.turnsStale = true;
      }
      this.hideHint();
      this.close();
      this.setHidden(true);
      this.el.dataset.state = 'hidden';
    }
  }

  // ---- native user turns -------------------------------------------------

  clearTurns() {
    this.turns = [];
    this.turnsLoaded = false;
    this.focusIndex = null;
    this.activeIndex = null;
    this.windowStart = null;
    this.located.clear();
    this.turnsEpoch++;
    this.nav = null;
  }

  readPaneSource() {
    return turnReadSource(this.pane);
  }

  forgetTurnSource() {
    if (!this.turnSource || (!this.turnSource.session && !this.turnSource.source)) return;
    this.turnSource = { ...this.turnSource, session: '', source: '' };
  }

  applyTurnReset(forgetSource = false) {
    this.etag = '';
    this.turnsRev = '';
    if (forgetSource) this.forgetTurnSource();
    if (this.turns.length || this.turnsLoaded) this.clearTurns();
    this.turnsStale = true;
    this.renderTicks();
  }

  commitRevision(d, eventRev) {
    const rev = typeof d?.revision === 'string' && d.revision ? d.revision : '';
    if (rev) this.turnsRev = rev;
    else if (eventRev) this.turnsRev = eventRev;
    if (this.pendingEventRev === eventRev || (rev && this.pendingEventRev === rev)) this.pendingEventRev = '';
  }

  syncSource() {
    if (this.disposed) return;
    const nextRun = this.pane.agent?.run || '';
    const nextEngine = nextRun ? '' : (this.pane.info?.unmanaged?.engine || '');
    const nextSession = nextRun ? '' : (this.pane.info?.unmanaged?.session?.id || '');
    const nextState = nextRun ? '' : (this.pane.info?.unmanaged?.state || '');
    const nextPane = this.readPaneSource();
    const nextTerminal = this.pane.id;
    const paneChanged = !sameTurnSource(nextPane, this.paneSource);
    const terminalChanged = nextTerminal !== this.terminal;
    // A response may have already taught us the new session/source (for
    // example after /clear while the terminal view still lags). Only a pane
    // identity change that disagrees with what we already follow resets it.
    const identityChanged = terminalChanged || (paneChanged && !sameTurnSource(nextPane, this.turnSource));
    if (paneChanged) this.paneSource = nextPane;
    if (terminalChanged) this.terminal = nextTerminal;
    if (identityChanged) {
      this.run = nextRun;
      this.unmanagedEngine = nextEngine;
      this.unmanagedSession = nextSession;
      this.unmanagedState = nextState;
      this.turnSource = nextPane;
      clearTimeout(this.loadTimer);
      this.loadTimer = null;
      if (this.loadCtl) {
        this.loadCtl.abort();
        this.loadCtl = null;
      }
      this.loading = false;
      this.reloadAfterLoad = false;
      this.loadSeq++;
      this.etag = '';
      this.turnsRev = '';
      this.pendingEventRev = '';
      this.turnsStale = true;
      if (this.turns.length || this.turnsLoaded) {
        this.clearTurns();
        if (this.visible) this.renderTicks();
      }
      if (this.visible && (this.run || this.unmanagedEngine)) this.scheduleLoad(0, true);
      return;
    }
    this.run = nextRun;
    this.unmanagedEngine = nextEngine;
    this.unmanagedSession = nextSession;
    if (!this.run && nextState !== this.unmanagedState) {
      this.unmanagedState = nextState;
      this.turnsStale = true;
      if (this.loading) { this.reloadAfterLoad = true; return; }
      this.scheduleLoad(FETCH_MS, true);
    } else {
      this.unmanagedState = nextState;
    }
  }

  onAgentEvent(m) {
    if (this.disposed || !m || !this.run) return;
    if (m.hostID && this.pane.hostID && m.hostID !== this.pane.hostID) return;
    if (m.ws && m.ws !== this.ws) return;
    if (m.run !== this.run) return;
    if (m.revision && this.turnsLoaded && m.revision === this.turnsRev) return;
    if (typeof m.revision === 'string' && m.revision) this.pendingEventRev = m.revision;
    this.turnsStale = true;
    if (this.loading) { this.reloadAfterLoad = true; return; }
    this.scheduleLoad(FETCH_MS, true);
  }

  onTerminalState(m) {
    if (this.disposed || this.run || !m) return;
    if (m.hostID && this.pane.hostID && m.hostID !== this.pane.hostID) return;
    if (m.ws && m.ws !== this.ws) return;
    if (m.terminal !== this.pane.id) return;
    this.turnsStale = true;
    if (this.loading) { this.reloadAfterLoad = true; return; }
    this.scheduleLoad(FETCH_MS, true);
  }

  // One coalesced read. An event during an in-flight request only marks the
  // rail dirty; after that request settles, loadTurns schedules this once so
  // the last message cannot be stranded waiting for another external event.
  scheduleLoad(ms = FETCH_MS, reset = false) {
    if (this.disposed || !this.visible || !this.turnsStale) return;
    if (reset && this.loadTimer) {
      clearTimeout(this.loadTimer);
      this.loadTimer = null;
    }
    if (this.loadTimer) return;
    this.loadTimer = setTimeout(() => {
      this.loadTimer = null;
      if (this.disposed || !this.visible) return; // hidden keeps dirty for applyVisible
      this.loadTurns();
    }, ms);
  }

  async loadTurns() {
    const run = this.run;
    const unmanaged = !run && !!this.unmanagedEngine;
    const src = this.turnSource;
    if (this.disposed || (!run && !(unmanaged && src))) return;
    if (this.loading) { this.turnsStale = true; this.reloadAfterLoad = true; return; }
    this.loading = true;
    this.turnsStale = false;
    this.reloadAfterLoad = false;
    const seq = ++this.loadSeq;
    const ctl = new AbortController();
    this.loadCtl = ctl;
    const hostID = this.pane.hostID || activeHostID();
    const terminal = this.pane.id;
    const paneStart = this.readPaneSource();
    const eventRev = this.pendingEventRev;
    const hostApi = apiFor(hostID);
    // Both managed and manual CLIs use the light sidecar (user turns and
    // labels only, no images or team detail). Opt in on the very first read:
    // the rendered turns are the cache, so a 304 never needs a full body.
    const opts = { signal: ctl.signal, conditional: { etag: this.etag } };
    let reply, changed = false;
    try {
      reply = await hostApi.terminalUserTurns(terminal, turnReadQuery(src), opts);
    } catch (e) {
      changed = e.status === 409 || e.code === 'session_changed';
    }
    if (this.loadCtl === ctl) this.loadCtl = null;
    if (this.disposed || ctl.signal.aborted || seq !== this.loadSeq) return;
    this.loading = false;
    const dirty = this.reloadAfterLoad;
    this.reloadAfterLoad = false;
    // A late reply for a pane whose host, terminal, run, session or source
    // changed must never reach the new panel.
    const hostChanged = (this.pane.hostID || activeHostID()) !== hostID;
    const terminalChanged = this.pane.id !== terminal;
    if (hostChanged || terminalChanged || !sameTurnSource(this.readPaneSource(), paneStart)) {
      this.etag = '';
      this.turnsRev = '';
      this.pendingEventRev = '';
      if (hostChanged || terminalChanged) {
        this.forgetTurnSource();
        if (this.turns.length || this.turnsLoaded) this.clearTurns();
      }
      this.turnsStale = true;
      this.syncSource();
      if (this.visible && !this.disposed) this.scheduleLoad(0, true);
      return;
    }
    const d = reply?.data ?? reply;
    const waiting = !!d?.waiting;
    const mismatch = !changed && !waiting && !reply?.notModified && Array.isArray(d?.userTurns)
      && !turnResponseMatches(src, d);
    if (changed || waiting || mismatch) {
      const hadExpected = !!(src?.session || src?.source);
      this.applyTurnReset(changed || mismatch);
      if (dirty) {
        this.turnsStale = true;
        this.scheduleLoad(0, false);
        return;
      }
      if ((changed || mismatch) && hadExpected) {
        // The sent session/source is stale (for example after /clear). One
        // bounded read without that expectation learns the current identity.
        this.turnsStale = true;
        await this.loadTurns();
      }
      return;
    }
    if (reply?.notModified) {
      this.commitRevision(d, eventRev);
      if (this.el.dataset.state === 'hidden') this.renderTicks();
    } else if (Array.isArray(d?.userTurns)) {
      this.etag = reply.etag || '';
      this.turnSource = adoptTurnSource(src, d);
      const next = normalizeUserTurns(d.userTurns);
      if (!sameTurns(this.turns, next)) {
        // The focused and the previewed tick follow their message, not its index.
        const at = (i) => { const id = this.turns[i]?.nativeId; const j = id ? next.findIndex((t) => t.nativeId === id) : -1; return j < 0 ? null : j; };
        if (this.focusIndex !== null) this.focusIndex = at(this.focusIndex);
        if (this.activeIndex !== null) this.activeIndex = at(this.activeIndex);
        this.located.clear();
        this.turns = next;
        this.turnsLoaded = true;
        this.turnsEpoch++;
        this.nav = null;
        if (this.windowStart !== null) this.windowStart = null;
      } else this.turnsLoaded = true;
      this.commitRevision(d, eventRev);
      this.renderTicks();
    } else {
      // A failed first read stays dirty for the next explicit event or a
      // re-show; the failure itself must not schedule an immediate retry.
      this.turnsStale = true;
    }
    // Only a revision observed while this request was in flight earns one
    // bounded follow-up read. It may itself fail; then the rail waits for a
    // new external trigger instead of spinning.
    if (dirty) {
      this.turnsStale = true;
      this.scheduleLoad(0, false);
    }
  }

  // ---- compact rail ------------------------------------------------------

  computeCap() {
    const height = this.pane.host?.clientHeight || 0;
    const room = Math.max(SLOT_PX, Math.floor(height / 2) - 2 * RAIL_PAD);
    return Math.max(1, Math.min(MAX_TICKS, Math.floor(room / SLOT_PX)));
  }

  resizeCap() {
    count('agentrail.resize');
    if (this.disposed || !this.visible) return;
    if ((this.pane.host?.clientHeight || 0) <= 0) return;
    const cap = this.computeCap();
    if (cap === this.cap) return;
    this.cap = cap;
    if (this.windowStart !== null) this.windowStart = Math.min(this.windowStart, Math.max(0, this.turns.length - cap));
    this.renderTicks();
  }

  renderTicks() {
    if (this.disposed || !this.visible) return;
    count('render.agentrail');
    this.cap = this.computeCap();
    this.shown = [];
    if (!this.turns.length) {
      morph(this.el, [this.preview, this.status]);
      this.close();
      this.setHidden(true);
      this.el.dataset.state = 'empty';
      this.el.setAttribute('aria-label', '没有用户消息');
      this.status.textContent = '没有用户消息';
      return;
    }
    const win = compactWindow(this.turns.length, this.cap, { start: this.windowStart, focus: this.focusIndex });
    const ticks = [];
    for (let i = win.start; i < win.end; i++) {
      const turn = this.turns[i];
      const found = this.located.get(turn.nativeId);
      ticks.push(h('button.agent-rail-tick', {
        key: turn.nativeId, type: 'button', tabindex: '-1', 'data-turn': String(i),
        'data-native-id': turn.nativeId,
        class: [turn.by === 'argo' && 'argo', found === false && 'noloc', i === this.activeIndex && 'on'].filter(Boolean).join(' ') || undefined,
        'data-locatable': found === undefined ? undefined : found ? '1' : '0',
        'aria-label': this.tickLabel(turn, found),
        title: turn.by === 'argo' ? autoLabel(turn) : (previewText(turn.text, 60) || '（无文字内容）'),
        // Keep input focus where it is: a click is a jump, not a focus move.
        onmousedown: (e) => e.preventDefault(),
        onpointerenter: () => this.hover(i, false),
        onfocus: () => this.hover(i, true),
        onclick: (e) => { e.preventDefault(); this.activate(i); },
      }, h('span.bar')));
      this.shown.push(i);
    }
    // Keyed by native id: a reload keeps the tick of every message still
    // shown, so a focused tick keeps focus and a pressed one gets its new
    // index before its click runs (util.js morph).
    morph(this.el, [this.preview, this.status, ...ticks]);
    this.setHidden(false);
    setAttr(this.el, 'data-state', 'available');
    this.el.removeAttribute('aria-disabled');
    this.el.removeAttribute('title');
    setAttr(this.el, 'tabindex', '0');
    const from = win.start + 1, to = win.end, n = this.turns.length;
    setAttr(this.el, 'aria-label', n > this.shown.length
      ? `用户消息 ${n} 条，当前显示第 ${from} 至 ${to} 条`
      : `用户消息 ${n} 条`);
    if (this.activeIndex !== null) this.renderPreview(this.activeIndex);
    if (this.hintUntil) this.scheduleHintCheck();
  }

  // Turn index -> its tick on the page, read from the rail itself: morph keeps
  // and reorders the nodes, and while a press holds the rail a dropped tick
  // stays as an inert shell (and a new one waits) until the release.
  tickEl(index) {
    if (index === null || index === undefined) return undefined;
    const tag = String(index);
    for (const el of this.el.children) {
      if (el.dataset?.turn === tag && el.classList.contains('agent-rail-tick') && !el.hasAttribute('inert')) return el;
    }
    return undefined;
  }

  get tickEls() {
    const out = new Map();
    for (const el of this.el.children) {
      if (el.classList.contains('agent-rail-tick') && !el.hasAttribute('inert')) out.set(Number(el.dataset.turn), el);
    }
    return out;
  }

  // A tick is locatable in principle until the current buffer is searched;
  // hover and click settle that honestly (and grey the bar when absent).
  tickLabel(turn, found) {
    return found === false ? `${turnWhat(turn)}。${this.notFoundText()}${TICK_KEYS}` : `${turnWhat(turn)}。点击跳到终端里的这条消息${TICK_KEYS}`;
  }

  setTickLocated(index, found, btn = this.tickEl(index)) {
    const turn = this.turns[index];
    if (!btn || !turn) return;
    this.located.set(turn.nativeId, found);
    btn.classList.toggle('noloc', !found);
    setAttr(btn, 'data-locatable', found ? '1' : '0');
    setAttr(btn, 'aria-label', this.tickLabel(turn, found));
  }

  tickset(index, on) {
    this.tickEl(index)?.classList.toggle('on', on);
  }

  hover(index, viaFocus = false) {
    const turn = this.turns[index];
    if (!turn) return;
    if (this.activeIndex !== null && this.activeIndex !== index) this.tickset(this.activeIndex, false);
    this.activeIndex = index;
    if (viaFocus) this.focusIndex = index;
    this.tickset(index, true);
    this.renderPreview(index);
  }

  renderPreview(index) {
    const turn = this.turns[index];
    const btn = this.tickEl(index);
    if (!turn || !btn) { this.close(); return; }
    const row = this.locateOne(index);
    const found = row !== null;
    const text = previewText(turn.text, 220) || '（这条用户消息没有文字）';
    // FT164-01: the whole message, also once it scrolled out of the terminal
    // (or was never found there): copy it, or put it in the composer to edit
    // and send again. Keys on a focused tick: C and I.
    const full = turn.text || '';
    const canDraft = !!this.pane.agent || !!this.unmanagedTarget();
    const draftTitle = !this.pane.agent && !canDraft ? '当前未托管会话尚未确认身份，无法放入输入框' : '';
    const act = (label, run, { disabled = false, title = '' } = {}) => h('button.agent-rail-act', {
      type: 'button', tabIndex: -1, disabled: !full || disabled, title: title || undefined,
      onpointerdown: (e) => e.preventDefault(), onclick: (e) => { e.stopPropagation(); run(full); },
    }, label);
    morph(this.preview, [
      turn.by === 'argo'
        ? h('div.txt', h('span.argo-tag', { title: turn.error || '' }, autoLabel(turn)))
        : h('div.txt', text),
      h('div.act', found ? '点击跳到终端里的这条消息' : this.notFoundText()),
      h('div.btns',
        act('复制全文', (t) => this.copyTurn(t)),
        act('放进输入框', (t) => this.draftTurn(t), { disabled: !canDraft, title: draftTitle }),
      ),
    ]);
    this.preview.classList.toggle('noloc', !found);
    this.preview.hidden = false;
    if (!this.docListenersBound && !this.disposed) {
      this.docListenersBound = true;
      document.addEventListener('pointerdown', this.onDocPointerDown, true);
      document.addEventListener('keydown', this.onDocKeyDown, true);
    }
    this.setTickLocated(index, found, btn);
    this.positionPreview(btn);
  }

  positionPreview(btn = this.tickEl(this.activeIndex)) {
    if (!btn || this.preview.hidden) return;
    const railHeight = this.el.clientHeight || 0;
    const y = btn.offsetTop + btn.offsetHeight / 2;
    const pw = Math.max(100, Math.min(280, (this.pane.el.clientWidth || 300) - 42));
    if (this.preview.style.width !== pw + 'px') this.preview.style.width = pw + 'px';
    const ph = this.preview.offsetHeight || 90;
    const top = Math.max(0, Math.min(Math.max(0, railHeight - ph), y - ph / 2)) + 'px';
    if (this.preview.style.top !== top) this.preview.style.top = top;
  }

  // ---- locating in the terminal -------------------------------------------

  // Rebind the event hooks when the pane's xterm object changes (an LRU
  // release/revive replaces it). Every write, reflow or buffer switch bumps
  // the locator key so a cached row can never outlive the buffer it names.
  syncTermHooks() {
    const term = this.pane.term || null;
    if (term === this.termRef) return term;
    for (const off of this.termHooks) { try { off.dispose(); } catch { /* old xterm */ } }
    this.termHooks = [];
    this.termRef = term;
    this.rowByTurn = new Map();
    this.locateKey = '';
    this.writeSeq = 0;
    if (!term) return null;
    const bump = () => { this.writeSeq++; };
    this.termHooks.push(term.onWriteParsed(() => { bump(); if (this.hintUntil) this.scheduleHintCheck(); }));
    // The user moving away from the bottom or typing ends the read hint.
    this.termHooks.push(term.onScroll(() => {
      if (!this.hintUntil && this.hintEl?.hidden !== false) return;
      const b = term.buffer.active;
      if (b.viewportY !== b.baseY) this.hideHint();
    }));
    // Typing starts over from the bottom. Focus reports (CSI I / CSI O, sent
    // when the pane gains focus) are not input.
    this.termHooks.push(term.onData((d) => { if (d !== '\x1b[I' && d !== '\x1b[O') { this.nav = null; this.hideHint(); } }));
    this.termHooks.push(term.onResize(bump));
    this.termHooks.push(term.buffer.onBufferChange(bump));
    return term;
  }

  // LRU release disposes the pane's xterm; drop every reference so the rail
  // cannot keep up to 5,000 rows of scrollback alive until the next revive.
  releaseTerm() {
    this.cancelReveal();
    for (const off of this.termHooks) off.dispose();
    this.termHooks = [];
    this.termRef = null;
    this.rowByTurn = new Map();
    this.locateKey = '';
    this.writeSeq = 0;
    this.clearHighlight();
    this.hideHint();
    this.close();
  }

  locateKeyFor(term, buf) {
    return `${this.turnsEpoch}:${this.writeSeq}:${term.cols}x${term.rows}:${buf.type}:${buf.length}:${buf.baseY}`;
  }

  // Rows for every turn in the current buffer, computed at most once per
  // buffer state. xterm's scrollback is bounded (5,000–20,000 rows, TM-10) and the
  // search itself is capped; a click or hover while output streams therefore
  // re-locates at most one bounded scan per state.
  locateAll() {
    const term = this.syncTermHooks();
    if (!term || this.disposed || !this.turns.length) { this.rowByTurn = new Map(); return this.rowByTurn; }
    const buf = term.buffer.active;
    if (!buf || buf.type !== 'normal') { this.rowByTurn = new Map(); return this.rowByTurn; }
    const key = this.locateKeyFor(term, buf);
    if (key !== this.locateKey) {
      count('agentrail.scan');
      this.rowByTurn = locateTurns(
        this.turns,
        logicalLines(buf, { maxLines: MATCH_MAX_LINES }),
        { cursorRow: buf.baseY + buf.cursorY },
      );
      this.locateKey = key;
    }
    return this.rowByTurn;
  }

  // A full-screen program covers the normal buffer; its scrollback is still
  // there but cannot be scrolled to, so say that instead of "trimmed away".
  notFoundText() {
    const buf = this.pane.term?.buffer?.active;
    return buf && buf.type !== 'normal' ? ALT_NOT_FOUND : NOT_FOUND;
  }

  // One turn's row for hover/preview. When the full map for this exact buffer
  // state is already cached, reuse it; otherwise scan the buffer once and
  // apply the same per-key rule to this turn's group only. This is what keeps
  // moving the pointer along the rail from costing one full-rail scan per tick
  // (W4).
  locateOne(index) {
    const term = this.syncTermHooks();
    if (!term || this.disposed || !this.turns.length) return null;
    const buf = term.buffer.active;
    if (!buf || buf.type !== 'normal') return null;
    const turn = this.turns[index];
    if (!turn) return null;
    if (this.locateKeyFor(term, buf) === this.locateKey) {
      return this.rowByTurn.get(turn.nativeId) ?? null;
    }
    // Populate the shared map once per buffer revision so moving the pointer
    // across all 12 ticks scans the scrollback once instead of 12 times.
    return this.locateAll().get(turn.nativeId) ?? null;
  }

  // The buffer row this turn was rendered on, or null when the honest answer
  // is "not in the scrollback". A click asks for every turn at once; hover
  // uses locateOne.
  locate(index) {
    const turn = this.turns[index];
    if (!turn) return null;
    return this.locateAll().get(turn.nativeId) ?? null;
  }

  clearHighlight() {
    if (!this.highlight) return;
    clearTimeout(this.highlight.timer);
    try { this.highlight.deco?.dispose(); } catch { /* already gone */ }
    try { this.highlight.marker?.dispose(); } catch { /* already gone */ }
    this.highlight = null;
  }

  cancelReveal() {
    this.revealSeq++;
    if (this.revealRaf) {
      if (typeof cancelAnimationFrame === 'function') cancelAnimationFrame(this.revealRaf);
      this.revealRaf = 0;
    }
  }

  // Scroll the pane's own xterm so `row` is on screen, then mark that row for
  // a moment. The marker follows the row if the buffer shifts or reflows.
  jumpTo(row) {
    const term = this.pane.term;
    if (!term || !Number.isInteger(row) || row < 0) return false;
    const buf = term.buffer.active;
    if (!buf || buf.type !== 'normal' || row >= buf.length) return false;
    this.cancelReveal();
    const seq = this.revealSeq;
    term.scrollToLine(row);
    // A reflow can leave xterm's scrollable maximum stale for a frame, so a
    // single scrollToLine may land halfway. Re-issue the same target (never a
    // different row) for a few frames until the row is actually visible.
    const reveal = (tries) => {
      this.revealRaf = 0;
      if (this.disposed || seq !== this.revealSeq || this.pane.term !== term) return;
      const b = term.buffer.active;
      if (!b || b.type !== 'normal') return;
      const top = b.viewportY;
      if (row >= top && row < Math.min(b.length, top + term.rows)) return;
      if (tries <= 0) return;
      term.scrollToLine(row);
      this.revealRaf = requestAnimationFrame(() => reveal(tries - 1));
    };
    this.revealRaf = requestAnimationFrame(() => reveal(3));
    this.clearHighlight();
    const marker = term.registerMarker(row - (buf.baseY + buf.cursorY));
    if (!marker) return true; // the scroll happened; only the flash is missing
    const deco = term.registerDecoration({ marker, x: 0, width: term.cols, layer: 'top' });
    if (!deco) { marker.dispose(); return true; }
    deco.onRender((el) => el.classList.add('xterm-decoration', 'agent-rail-hit'));
    const timer = setTimeout(() => {
      try { deco.dispose(); } catch { /* terminal disposed */ }
      try { marker.dispose(); } catch { /* terminal disposed */ }
      if (this.highlight?.deco === deco) this.highlight = null;
    }, HIGHLIGHT_MS);
    this.highlight = { deco, marker, timer };
    return true;
  }

  activate(index) {
    const turn = this.turns[index];
    if (!turn) return false;
    this.focusIndex = null;
    const row = this.locate(index);
    if (row === null) {
      // Keep the preview; never jump to a guessed row.
      this.renderPreview(index);
      this.announce(this.notFoundText());
      return false;
    }
    this.jumpTo(row);
    this.landed(index);
    this.hideHint();
    // Enter on a focused tick: hand input back to the terminal. A pointer
    // click never moved focus in the first place.
    if (this.el.contains(document.activeElement)) this.pane.focus();
    this.announce('已跳到这条用户消息在终端里的位置');
    return true;
  }

  // ---- ⌘↑ / ⌘↓ (FT2-04) ------------------------------------------------

  navigable() { return !this.disposed && this.el.dataset.state === 'available' && this.turns.length > 0; }

  rows() {
    const map = this.locateAll();
    return this.turns.map((t) => map.get(t.nativeId) ?? null);
  }

  // The next press starts from this turn while the viewport stays where the
  // jump left it; any other scroll makes the view the reference again.
  landed(index) {
    const buf = this.pane.term?.buffer.active;
    this.nav = buf ? { index, top: buf.viewportY } : null;
  }

  // One press. From the turn the last jump landed on (see landed), else from
  // the cursor at the bottom or the top of a scrolled-up view. Returns true,
  // or the sentence to toast (the rail's own wording when the turn is not in
  // the buffer).
  step(dir) {
    const term = this.syncTermHooks();
    const buf = term?.buffer.active;
    if (!buf) return false;
    this.hideHint();
    if (buf.type !== 'normal') { this.announce(ALT_NOT_FOUND); return ALT_NOT_FOUND; }
    const rows = this.rows();
    const nav = this.nav && this.nav.top === buf.viewportY ? rows[this.nav.index] ?? null : null;
    const ref = nav ?? (buf.viewportY === buf.baseY ? buf.baseY + buf.cursorY : buf.viewportY);
    const r = stepTurn(rows, ref, dir);
    if (r.bottom) {
      this.cancelReveal();
      this.nav = null;
      term.scrollToBottom();
      this.announce('已回到底部');
      return true;
    }
    if (r.first || r.gone) {
      const text = r.first ? FIRST_TURN : NOT_FOUND;
      this.announce(text);
      return text;
    }
    this.jumpTo(rows[r.index]);
    this.landed(r.index);
    this.announce('已跳到这条用户消息在终端里的位置');
    return true;
  }

  // ---- 「↑ 从本轮开头读」 (FT2-05) -----------------------------------------

  // Called when the user opens (focuses) this Agent while it is finished
  // and unread, just before it is marked seen. The pane may not be on screen
  // yet and the transcript and replay may still be on their way, so the hint
  // is re-checked on their arrival until HINT_WAIT_MS.
  armHint() {
    this.hintUntil = Date.now() + HINT_WAIT_MS;
    if (this.visible) this.scheduleHintCheck();
  }

  scheduleHintCheck() {
    if (!this.hintUntil || this.disposed || !this.visible || this.pane.syncing) return;
    this.syncTermHooks();
    if (this.hintCheck) return;
    this.hintCheck = setTimeout(() => { this.hintCheck = 0; this.checkHint(); }, 250);
  }

  checkHint() {
    if (!this.hintUntil || this.disposed || !this.visible) return;
    if (Date.now() > this.hintUntil) { this.hintUntil = 0; return; }
    // A hidden rail does not follow the transcript: wait for the read that
    // coming on screen starts, or the newest message would be an old one.
    if (this.loading || this.turnsStale) return;
    const buf = this.syncTermHooks()?.buffer.active;
    if (!buf || buf.type !== 'normal' || !this.navigable()) return;
    const rows = this.rows();
    if (rows[rows.length - 1] === null) return; // not replayed yet
    this.hintUntil = 0;
    if (readHintRow(rows, buf) !== null) this.showHint();
  }

  showHint() {
    if (!this.hintEl) {
      const key = shortcutOf('prevCommand');
      this.hintEl = h('button.agent-read-hint', {
        type: 'button', title: '跳到这一轮你发的消息' + (key ? `（${key}）` : ''),
        onmousedown: (e) => e.preventDefault(), // keep input focus in the terminal
        onclick: (e) => { e.preventDefault(); this.readFromHint(); },
      }, '↑ 从本轮开头读');
      this.pane.el.append(this.hintEl);
    }
    this.hintEl.hidden = false;
  }

  readFromHint() {
    const rows = this.rows();
    const index = rows.length - 1;
    this.hideHint();
    if (rows[index] === null) { this.announce(this.notFoundText()); return; }
    this.jumpTo(rows[index]);
    this.landed(index);
    this.announce('已跳到这条用户消息在终端里的位置');
  }

  hideHint() {
    this.hintUntil = 0;
    if (this.hintCheck) { clearTimeout(this.hintCheck); this.hintCheck = 0; }
    if (this.hintEl && !this.hintEl.hidden) this.hintEl.hidden = true;
  }

  onWheel(e) {
    if (!this.shown.length) return;
    e.preventDefault();
    const win = compactWindow(this.turns.length, this.cap, { start: this.windowStart, focus: this.focusIndex });
    const dir = e.deltaY > 0 ? 1 : -1;
    const next = Math.max(0, Math.min(Math.max(0, this.turns.length - this.cap), win.start + dir * this.cap));
    this.windowStart = next;
    this.close();
    this.renderTicks();
    this.status.textContent = `显示第 ${next + 1} 至 ${Math.min(this.turns.length, next + this.cap)} 条用户消息`;
  }

  onKeyDown(e) {
    const n = this.turns.length;
    if (!n) return;
    const win = compactWindow(n, this.cap, { start: this.windowStart, focus: this.focusIndex });
    let next = null;
    if (e.key === 'ArrowDown') next = this.focusIndex === null ? win.start : Math.min(n - 1, this.focusIndex + 1);
    else if (e.key === 'ArrowUp') next = this.focusIndex === null ? win.end - 1 : Math.max(0, this.focusIndex - 1);
    else if (e.key === 'Home') next = 0;
    else if (e.key === 'End') next = n - 1;
    else if (e.key === 'PageDown') next = Math.min(n - 1, (this.focusIndex ?? win.start) + this.cap);
    else if (e.key === 'PageUp') next = Math.max(0, (this.focusIndex ?? win.end - 1) - this.cap);
    else if ((e.key === 'c' || e.key === 'i') && !e.metaKey && !e.ctrlKey && !e.altKey && this.focusIndex !== null && this.turns[this.focusIndex]) {
      e.preventDefault();
      const full = this.turns[this.focusIndex].text || '';
      if (e.key === 'c') this.copyTurn(full); else this.draftTurn(full);
      return;
    } else if (e.key === 'Escape') {
      if (!this.preview.hidden) {
        e.preventDefault();
        e.stopPropagation();
        this.close();
        this.el.focus();
      }
      return;
    }
    if (next === null) return;
    e.preventDefault();
    this.focusIndex = next;
    this.windowStart = Math.max(0, Math.min(Math.max(0, n - this.cap), next - Math.floor(this.cap / 2)));
    if (next === 0) this.windowStart = 0;
    if (next === n - 1) this.windowStart = Math.max(0, n - this.cap);
    this.renderTicks();
    this.tickEl(next)?.focus({ preventScroll: true });
    this.hover(next);
  }

  copyTurn(text) {
    if (text) copyText(text, '已复制这条消息的全文');
  }

  unmanagedTarget() {
    const u = this.pane.info?.unmanaged;
    const s = u?.session;
    const id = s?.identity;
    const engine = u?.engine || '';
    const session = s?.id || '';
    if (id && !id.run && engine && session && id.engine === engine && id.session === session
        && Number.isInteger(id.pid) && id.pid > 0
        && typeof id.start === 'string' && id.start !== ''
        && typeof id.started === 'string' && id.started !== ''
        && !id.started.startsWith('0001-01-01')) {
      return { ...id };
    }
    return null;
  }

  // Into this Agent's composer, not sent: the user edits it, or sends it to
  // other Agents with multi-send. For unmanaged CLIs with a verified session
  // identity, paste without submitting via guarded terminalQuick.
  async draftTurn(text) {
    if (!text) return;
    if (this.pane.agent) {
      this.close();
      import('./delivery.js').then((m) => m.draftInsert(this.pane.id, text, this.pane.hostID));
      return;
    }
    const target = this.unmanagedTarget();
    if (!target) return;
    const payload = directPayload(text, { agent: true, submit: false });
    if (!payload) return;
    this.close();
    try {
      await apiFor(this.pane.hostID || activeHostID()).terminalQuick(this.pane.id, payload, false, { target });
      this.pane.focus?.();
    } catch (e) {
      const { toastError } = await import('./ui.js');
      toastError('放进输入框失败：', e);
    }
  }

  close() {
    if (this.docListenersBound) {
      this.docListenersBound = false;
      document.removeEventListener('pointerdown', this.onDocPointerDown, true);
      document.removeEventListener('keydown', this.onDocKeyDown, true);
    }
    if (this.activeIndex === null && this.preview.hidden && !this.preview.firstChild) return;
    if (this.activeIndex !== null) this.tickset(this.activeIndex, false);
    this.activeIndex = null;
    this.preview.hidden = true;
    this.preview.textContent = '';
  }

  announce(text) { this.status.textContent = text; }

  dispose() {
    clearTimeout(this.leaveTimer);
    if (this.disposed) return;
    this.disposed = true;
    this.cancelReveal();
    clearTimeout(this.loadTimer);
    this.loadCtl?.abort();
    this.loadCtl = null;
    clearTimeout(this.hintCheck);
    this.clearHighlight();
    this.hintEl?.remove();
    for (const off of this.termHooks) { try { off.dispose(); } catch { /* terminal gone */ } }
    this.termHooks = [];
    this.termRef = null;
    for (const off of this.unsubs) off();
    this.unsubs = [];
    this.io?.disconnect();
    this.ro?.disconnect();
    if (this.docListenersBound) {
      this.docListenersBound = false;
      document.removeEventListener('pointerdown', this.onDocPointerDown, true);
      document.removeEventListener('keydown', this.onDocKeyDown, true);
    }
    this.turns = [];
    this.located.clear();
    this.rowByTurn.clear();
    this.ac.abort();
    visibleRails.delete(this.el);
    this.el.remove();
    this.pane.el.classList.remove('has-agent-rail');
    syncTermBodyRail();
  }
}

// Attribute writes are recorded (and repainted) even when the value is the
// same; a redraw that changes nothing writes nothing.
function setAttr(el, name, value) {
  if (el.getAttribute(name) !== value) el.setAttribute(name, value);
}

function sameTurns(a, b) {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i].nativeId !== b[i].nativeId || a[i].text !== b[i].text || a[i].by !== b[i].by) return false;
  }
  return true;
}

// The tick's spoken text: the user's own words, or the automatic label.
function turnWhat(turn) {
  if (turn.by === 'argo') return `${autoLabel(turn)}（不是你发的）`;
  return `用户消息：${previewText(turn.text, 60) || '（无文字内容）'}`;
}
