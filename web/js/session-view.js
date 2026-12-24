// Read-only session page (sessions_ux S1/S9/S2): one native Claude/Codex
// conversation as messages and folded tool calls, read from loomd in pages
// from the end of its transcript. It opens at the last Agent answer, or at a
// full-text hit; scrolling up loads earlier records. Nothing is launched:
// 「恢复」 and 「分叉」 are explicit buttons.
import { h, cliLogo, cliLabel, bus, timeTag, soon, isMac } from './util.js';
import { api, apiFor } from './api.js';
import { app, hostFocused } from './state.js';
import { toast, toastError, confirmDialog } from './ui.js';
import { registerPaneType, addPane, revealPane, notePaneFocus, allPanes, closePane, visiblePane } from './terminals.js';
import { renderMarkdown, renderPersonaRelay } from './session-markdown.js';
export { renderMarkdown } from './session-markdown.js';
import { createPaneCloseButton } from './pane-close.js';
import { inNativeShell } from './bridge.js';
import { handleTerminalLink, terminalLinkHint } from './link-actions.js';
import { openAnswer, checkAnswerSource } from './agent-answer.js';
import { copyLater } from './clipboard.js';
import { activeHostID } from './host-client.js';
import { openLocalPath } from './file-links.js';
import { createSourceLinkProber } from './source-link-prober.js';
import { unwrapPastedContent } from './images-model.js';
import { launchNativeSession } from './sessions.js';
import { sessionCliChoice } from './sessions-model.js';
import { cachedProfiles, refreshProfiles } from './profiles-cache.js';
import {
  FOLD_LINES, lineCount, lastAnswerIndex, hitIndex, snippetHit, textRanges, queryTerms, stepsSummary, roleLabel,
} from './session-view-model.js';

// A pane opened at a search hit gets its target here, not in the saved
// layout: a page reload reopens it at the last answer.
const pendingJumps = new Map();

const NEAR = 240; // px from an edge that loads the next page

export function sessionPaneKey(s, external = false) { return `session:${external ? 'external:' : ''}${s.engine}:${s.id}${s.source ? ':' + s.source : ''}`; }

// openSessionView shows session s read-only, in the context it belongs to.
// match (a full-text snippet with its record offset) opens it at that hit.
// ws is the workspace the session belongs to (another one with 全部工作区,
// WF-20), ctx the context the pane opens in.
export function openSessionView(s, { match = null, query = '', ws = app.wsId, ctx = s?.context, external = false } = {}) {
  if (!s?.id || !ctx) { toast('这个会话不在当前工作区', 'warn'); return null; }
  const key = sessionPaneKey(s, external);
  const open = allPanes().find((p) => p.key === key);
  const jump = match && Number.isInteger(match.offset) ? { match, query } : null;
  if (open) {
    revealPane(key, { focus: true });
    if (jump) open.jump(jump);
    return open;
  }
  if (jump) pendingJumps.set(key, jump);
  const p = addPane({ k: 'session', id: key.slice('session:'.length), engine: s.engine, sid: s.id, source: s.source, title: s.title || '', ws }, { ctx, focus: true });
  pendingJumps.delete(key);
  if (p) revealPane(key, { focus: true });
  return p;
}

class SessionPane {
  constructor(leaf, ctx) {
    this.kind = 'session';
    this.id = leaf.id;
    this.external = leaf.id.startsWith('external:');
    this.key = 'session:' + leaf.id;
    this.ctx = ctx;
    this.engine = leaf.engine;
    this.sid = leaf.sid;
    this.source = leaf.source;
    this.ws = leaf.ws || app.wsId;
    this.title = leaf.title || '';
    this.session = null;   // the last page's session fields (context, title)
    this.start = 0;        // byte window shown: [start, end)
    this.end = 0;
    this.older = false;
    this.newer = false;
    this.loading = false;
    this.disposed = false;
    this.seq = 0;
    // Agent events carry a native revision but no session id. Invalidate this
    // pane on a new revision in its workspace; the after=end read below is what
    // proves which records actually belong here, never an optimistic message.
    this.nativeRevisions = new Map();
    this.needsNativeRead = false;
    this.intersecting = false;
    this.nativeReadSoon = soon(() => this.refreshNative(), 80);
    this.nameEl = h('span.nm', this.title || '历史会话');
    this.stEl = h('span.dir', { role: 'status' });
    // 「用…」: the library row's CLI choice (cli_gaps); filled once the
    // first page says which CLI the session belongs to.
    this.cliPicked = false;
    this.cliEl = h('select.text.session-cli', { 'aria-label': '用哪个 CLI 恢复', hidden: true, onchange: () => { this.cliPicked = true; } });
    this.answerHostID = activeHostID();
    this.resumeCopy = h('button.btn.sm.session-resume-command', { type: 'button', hidden: !this.external, onclick: () => this.copyResume() }, '复制续接命令');
    this.answerBtn = h('button.btn.sm.session-answer', { type: 'button', hidden: !this.external, onclick: () => openAnswer({ session: { engine: this.engine, id: this.sid, ...(this.source ? { source: this.source } : {}) }, ws: this.ws, ctx: this.ctx, external: this.external, hostID: this.answerHostID, title: `${this.title || '其他会话'} · ${this.engine} · ${this.sid}` }) }, '本轮回答');
    this.resumeBtn = h('button.btn.sm', { type: 'button', title: '在对应上下文继续这个原生会话（会启动 CLI）', onclick: () => this.launch('resume', this.resumeBtn) }, '恢复');
    this.forkBtn = h('button.btn.sm', { type: 'button', title: '带着上下文另开一个原生会话', onclick: () => this.launch('fork', this.forkBtn) }, '分叉');
    if (this.external) this.resumeBtn.textContent = '在 Argo 里续接';
    // The edges are buttons too: a page shorter than the pane cannot scroll.
    this.topEl = h('button.sv-edge', { type: 'button', hidden: true, onclick: () => { if (!this.loading) this.more('before'); } }, '加载更早的内容');
    this.listEl = h('div.sv-list');
    this.bottomEl = h('button.sv-edge', { type: 'button', hidden: true, onclick: () => { if (!this.loading) this.more('after'); } }, '加载后面的内容');
    this.body = h('div.sv-body', { tabindex: '-1', role: 'region', 'aria-label': '会话内容（只读）' }, this.topEl, this.listEl, this.bottomEl);
    this.el = h('div.pane.session-view-pane', { dataset: { pane: this.key } },
      h('div.pane-head', cliLogo('', this.engine), this.nameEl, h('span.ro', this.external ? '其他会话 · 只读' : '只读'), this.stEl,
        h('div.acts', this.cliEl, this.answerBtn, this.resumeCopy, this.resumeBtn, this.forkBtn), createPaneCloseButton(() => closePane(this.key))),
      this.body);
    this.el.addEventListener('focusin', () => notePaneFocus(this.key));
    this.el.addEventListener('mousedown', () => notePaneFocus(this.key));
    this.body.addEventListener('scroll', () => this.onScroll(), { passive: true });
    this.unsubNative = bus.on('agent-event', (m) => this.onAgentEvent(m));
    this.observer = new IntersectionObserver((entries) => {
      this.intersecting = entries.at(-1).isIntersecting;
      this.syncNativeRead();
    });
    this.observer.observe(this.el);
    this.onVisibility = () => this.syncNativeRead();
    document.addEventListener('visibilitychange', this.onVisibility);
    this.load(pendingJumps.get(this.key) || null);
  }
  label() { return this.title || '历史会话'; }
  logo() { return cliLogo('', this.engine); }
  status() { return null; }
  update() { this.syncNativeRead(); }
  ensureOpen() {}
  refit() {}
  focus() { this.body.focus({ preventScroll: true }); notePaneFocus(this.key); }
  dispose() {
    this.disposed = true; this.seq++;
    this.sourceProber?.dispose?.();
    this.sourceProber = null;
    this.observer.disconnect(); this.unsubNative();
    document.removeEventListener('visibilitychange', this.onVisibility);
  }

  canReadNative() { return !this.disposed && this.intersecting && this.answerHostID === activeHostID() && visiblePane(this.key); }
  onAgentEvent(m) {
    if (this.disposed || !m?.run || !m.revision || m.removed || m.ws !== this.ws) return;
    if (m.hostID && m.hostID !== this.answerHostID) return;
    if (this.nativeRevisions.get(m.run) === m.revision) return;
    this.nativeRevisions.set(m.run, m.revision);
    this.needsNativeRead = true;
    this.syncNativeRead();
  }
  syncNativeRead() { if (this.needsNativeRead && this.canReadNative()) this.nativeReadSoon(); }
  async refreshNative() {
    // The initial load owns the first window. Events during it only earn one
    // after=end catch-up, never an after=0 restart that duplicates the page.
    if (!this.needsNativeRead || !this.canReadNative() || this.loading) return;
    this.needsNativeRead = false;
    // A failed first load has no end cursor. Retry it once for this event;
    // failure leaves the flag clear, so an offline error never becomes polling.
    if (!this.session) { await this.load(null); return; }
    if (this.newer) return;
    await this.more('after', { quiet: true });
  }

  hostClientApi() { return typeof apiFor === 'function' ? apiFor(this.answerHostID) : api; }

  copyResume() {
    const src = { hostID: this.answerHostID, ws: this.ws };
    const pending = (async () => {
      checkAnswerSource(src);
      const v = await this.hostClientApi().sessionResumeCommand(this.sid, this.query({ profile: this.cliEl.value || undefined }));
      checkAnswerSource(src);
      return v.command;
    })();
    void copyLater(pending).catch((e) => toastError('读取续接命令失败：', e));
  }

  query(extra) { return { ws: this.ws, engine: this.engine, source: this.source, ...(this.external ? { external: '1' } : {}), ...extra }; }

  // load replaces the page: the last page, or the page around a hit.
  async load(jump) {
    const seq = ++this.seq;
    this.loading = true;
    this.stEl.textContent = '读取中…';
    try {
      const page = await this.hostClientApi().sessionTranscript(this.sid, this.query(jump ? { around: jump.match.offset } : {}));
      if (this.disposed || seq !== this.seq) return;
      this.apply(page);
      this.sourceProber?.clearPending?.();
      this.relayIds = new Set();
      const pageRelayIds = [];
      const nodes = page.items.map((it) => {
        if (it.type === 'event' && it.name === 'persona_relay' && it.id) pageRelayIds.push(it.id);
        return this.itemNode(it);
      });
      this.pages = [{ start: page.start, end: page.end, nodes, relayIds: pageRelayIds }];
      this.listEl.replaceChildren(...nodes);
      this.edges();
      this.stEl.textContent = '';
      // Layout first: scrolling needs the rendered heights.
      requestAnimationFrame(() => { if (!this.disposed && seq === this.seq) this.place(page.items, jump); });
    } catch (e) {
      if (this.disposed || seq !== this.seq) return;
      this.stEl.textContent = '读取失败：' + e.message;
      if (!this.listEl.childElementCount) this.listEl.append(h('div.sv-empty', e.status === 404 ? '这个会话已不在当前工作区的历史记录里' : '读取会话失败：' + e.message));
    } finally {
      if (seq === this.seq) { this.loading = false; this.syncNativeRead(); }
    }
  }

  jump(jump) { this.load(jump); }

  apply(page) {
    this.session = page;
    this.source = page.source;
    if (this.external) {
      this.resumeBtn.disabled = this.forkBtn.disabled = !page.context;
      if (!page.context) this.resumeBtn.title = this.forkBtn.title = '续接需要会话目录属于当前工作区';
    }
    if (page.title && page.title !== this.title) {
      this.title = page.title;
      this.nameEl.textContent = page.title;
    }
    this.start = page.start;
    this.end = page.end;
    this.older = page.older;
    this.newer = page.newer;
    this.fillCli(cachedProfiles(this.answerHostID) || []);
    refreshProfiles(this.answerHostID).then((p) => { if (p && !this.disposed) this.fillCli(p); }).catch(() => {});
  }

  fillCli(profiles) {
    const picked = this.cliEl.value;
    const choice = sessionCliChoice(profiles, { engine: this.engine, profile: this.session?.profile || '', profileMissing: this.session?.profileMissing || '' }, cliLabel);
    this.cliEl.replaceChildren(
      ...(choice.placeholder ? [h('option', { value: '', disabled: true }, choice.placeholder)] : []),
      ...choice.options.map((o) => h('option', { value: o.value, disabled: o.disabled || undefined }, o.label)));
    this.cliEl.value = picked || choice.value;
    this.cliEl.title = choice.placeholder || '恢复和分叉都用这个 CLI';
    this.cliEl.hidden = false;
  }

  // place scrolls to the hit (marked) or to the start of the last answer.
  place(items, jump) {
    const nodes = [...this.listEl.children];
    let at = jump ? hitIndex(items, jump.match) : -1;
    if (at >= 0) {
      const node = nodes[at];
      node.classList.add('sv-hit');
      this.unfold(node);
      markTerms(node.querySelector('.sv-text'), jump.query ? queryTerms(jump.query) : [snippetHit(jump.match)]);
      this.scrollTo(node, 'center');
      return;
    }
    if (jump) toast('没有在这一段里找到命中的消息，已打开附近的内容', 'warn');
    at = lastAnswerIndex(items);
    if (at >= 0 && !jump) this.scrollTo(nodes[at], 'start');
    else if (!jump) this.body.scrollTop = this.body.scrollHeight;
  }

  // scrollTo moves only this pane's scroller (.sv-body is the offsetParent).
  scrollTo(node, where) {
    const pad = where === 'center' ? Math.max(8, (this.body.clientHeight - node.offsetHeight) / 2) : 8;
    this.body.scrollTop = Math.max(0, node.offsetTop - pad);
  }

  onScroll() {
    if (this.loading || this.disposed) return;
    if (this.older && this.body.scrollTop < NEAR) this.more('before');
    else if (this.newer && this.body.scrollHeight - this.body.scrollTop - this.body.clientHeight < NEAR) this.more('after');
  }

  // more adds the page before start (scroll up) or after end, keeping what
  // is on screen where it is.
  async more(dir, { quiet = false } = {}) {
    if (this.loading || this.disposed) return;
    const seq = this.seq;
    const cursor = dir === 'before' ? this.start : this.end;
    let continuePaging = false;
    this.loading = true;
    const edge = dir === 'before' ? this.topEl : this.bottomEl;
    if (!quiet) {
      edge.hidden = false;
      edge.textContent = dir === 'before' ? '正在加载更早的内容…' : '正在加载后面的内容…';
    }
    try {
      const page = await this.hostClientApi().sessionTranscript(this.sid, this.query(dir === 'before' ? { before: this.start } : { after: this.end }));
      if (this.disposed || seq !== this.seq) return;
      // The CLI can write the queued copy and delivery in different pages.
      // Only the relay's delivery ID is shared. Keep identical owner prompts.
      const pageRelayIds = [];
      const nodes = page.items.filter(it => !(it.type === 'event' && it.name === 'persona_relay' && this.relayIds.has(it.id)))
        .map(it => {
          if (it.type === 'event' && it.name === 'persona_relay' && it.id) pageRelayIds.push(it.id);
          return this.itemNode(it);
        });
      this.pages ||= [];
      const maxDomNodes = 240;
      const dropRelays = (dropped) => {
        if (!dropped.relayIds?.length) return;
        const kept = new Set();
        for (const p of this.pages) for (const id of p.relayIds || []) kept.add(id);
        for (const id of dropped.relayIds) if (!kept.has(id)) this.relayIds.delete(id);
      };
      if (!nodes.length) {
        if (dir === 'before') {
          this.start = page.start;
          this.older = page.older;
          if (this.pages.length && page.start < this.pages[0].start) this.pages[0].start = page.start;
        } else {
          this.end = page.end;
          this.newer = page.newer;
          if (this.pages.length && page.end > this.pages[this.pages.length - 1].end) this.pages[this.pages.length - 1].end = page.end;
        }
      } else if (dir === 'before') {
        const from = this.body.scrollHeight - this.body.scrollTop;
        this.listEl.prepend(...nodes);
        this.pages.unshift({ start: page.start, end: page.end, nodes, relayIds: pageRelayIds });
        this.start = page.start;
        this.older = page.older;
        this.body.scrollTop = this.body.scrollHeight - from;
        while (this.pages.length > 2 && this.listEl.children.length > maxDomNodes) {
          const dropped = this.pages.pop();
          for (const n of dropped.nodes) n.remove();
          dropRelays(dropped);
          this.end = this.pages[this.pages.length - 1].end;
          this.newer = true;
        }
      } else {
        this.listEl.append(...nodes);
        this.pages.push({ start: page.start, end: page.end, nodes, relayIds: pageRelayIds });
        this.end = page.end;
        this.newer = page.newer;
        while (this.pages.length > 2 && this.listEl.children.length > maxDomNodes) {
          const from = this.body.scrollHeight - this.body.scrollTop;
          const dropped = this.pages.shift();
          for (const n of dropped.nodes) n.remove();
          dropRelays(dropped);
          this.start = this.pages[0].start;
          this.older = true;
          this.body.scrollTop = Math.max(0, this.body.scrollHeight - from);
        }
      }
      continuePaging = dir === 'before' ? this.start < cursor : this.end > cursor;
    } catch (e) {
      if (this.disposed || seq !== this.seq) return;
      toastError('加载失败：', e);
    } finally {
      if (seq === this.seq) {
        this.loading = false;
        this.edges();
        this.syncNativeRead();
      }
    }
    // A page of tool output only adds little height; keep going while the
    // edge is still in view. A failure or an empty page without cursor progress
    // stops here: a new revision or a deliberate scroll/button can retry.
    if (continuePaging && seq === this.seq && !this.disposed) requestAnimationFrame(() => {
      // The response may have arrived after this pane was hidden or its host
      // changed. Automatic continuation re-checks the current owner as well.
      if (seq === this.seq && this.canReadNative()) this.onScroll();
    });
  }

  edges() {
    // A hidden edge keeps its name: every button on the page has one.
    this.topEl.hidden = !this.older;
    this.topEl.textContent = '加载更早的内容';
    this.bottomEl.hidden = !this.newer;
    this.bottomEl.textContent = '加载后面的内容';
  }

  ensureSourceProber() {
    if (this.sourceProber || typeof createSourceLinkProber !== 'function') return this.sourceProber || null;
    this.sourceProber = createSourceLinkProber({
      hostID: () => this.answerHostID,
      container: () => this.listEl,
      root: () => this.body,
    });
    return this.sourceProber;
  }

  itemNode(it) {
    if (it.type === 'event' && it.name === 'persona_relay') {
      if (it.id) this.relayIds.add(it.id);
      return renderPersonaRelay(it.text, { event: it.name });
    }
    if (it.type === 'steps') {
      const steps = it.steps || [];
      return h('details.sv-steps',
        h('summary', stepsSummary(steps)),
        h('ol', ...steps.map((s) => h('li', { title: s.Text || s.text || '' }, s.Text || s.text || ''))));
    }
    const rawText = it.text || '';
    const text = it.role === 'user' && typeof unwrapPastedContent === 'function' ? unwrapPastedContent(rawText) : rawText;
    const effectiveCwd = it.cwd || this.session?.cwd || '';
    const sameHost = typeof activeHostID !== 'function' || this.answerHostID === activeHostID();
    const effectiveCtx = this.external ? (this.session?.context || '') : (this.session?.context || this.ctx);
    const home = typeof activeHostID === 'function' && sameHost ? (app?.home || '') : '';
    const canOpenLocal = typeof openLocalPath === 'function' && !!effectiveCtx && !!this.ws && this.ws === app?.wsId && sameHost;
    const linkOpts = {
      ...(canOpenLocal ? {
        source: { hostID: this.answerHostID, ws: this.ws, ctx: effectiveCtx, cwd: effectiveCwd, home },
        openFile: openLocalPath,
        ...(this.ensureSourceProber()?.opts() || {}),
      } : {}),
      openLink: (url, ev) => handleTerminalLink(url, ev, {
        native: inNativeShell(), mac: isMac, swap: !!app.settings?.browserLinkSwap,
        ctx: this.ws === app.wsId ? this.ctx : undefined, key: this.ws === app.wsId ? this.key : undefined, hostID: this.answerHostID,
      }),
      linkHint: () => terminalLinkHint({ native: inNativeShell(), mac: isMac, swap: !!app.settings?.browserLinkSwap }),
    };
    const body = h('div.sv-text', ...renderMarkdown(text, linkOpts));
    const node = h('div.sv-msg', { dataset: { role: it.role || '' } },
      h('div.sv-meta', h('span.sv-role', roleLabel(it)), timeTag(it.at, { cls: '.sv-time' })),
      body);
    const lines = lineCount(text);
    node._lines = lines;
    if (lines > FOLD_LINES) {
      node.classList.add('folded');
      const btn = h('button.btn.sm.sv-unfold', { type: 'button', 'aria-expanded': 'false', onclick: () => (node.classList.contains('folded') ? this.unfold(node) : this.fold(node)) }, `展开全文（${lines} 行）`);
      node.append(btn);
    }
    return node;
  }

  unfold(node) {
    if (!node.classList.contains('folded')) return;
    node.classList.remove('folded');
    const btn = node.querySelector('.sv-unfold');
    if (btn) { btn.textContent = '收起'; btn.setAttribute('aria-expanded', 'true'); }
  }

  fold(node) {
    node.classList.add('folded');
    const btn = node.querySelector('.sv-unfold');
    if (btn) { btn.textContent = `展开全文（${node._lines ?? lineCount(node.querySelector('.sv-text')?.textContent || '')} 行）`; btn.setAttribute('aria-expanded', 'false'); }
    if (node.offsetTop < this.body.scrollTop) this.scrollTo(node, 'start');
  }

  async launch(mode, button) {
    if (this.external && !await confirmDialog(mode === 'resume' ? '在 Argo 里续接' : '分叉其他会话',
      `${this.cliEl.value || this.engine} · ${this.session?.cwd || ''}\n${mode === 'resume' ? '会启动 CLI。会话仍被其他进程占用时会拒绝续接，请先在原终端结束。' : '会另开一个会话。'}`, { ok: mode === 'resume' ? '续接' : '分叉' })) return;
    if (this.disposed || (this.answerHostID && (typeof hostFocused === 'function' ? !hostFocused(this.answerHostID) : this.answerHostID !== activeHostID()))) return;
    const s = { engine: this.engine, id: this.sid, source: this.source, context: this.session?.context || this.ctx };
    const profile = this.cliEl.value;
    if (!profile) {
      // loomd could not tell which CLI the session belongs to; ask instead
      // of starting the official claude/codex (cli_gaps).
      toast('先在「用…」里选择用哪个 CLI 恢复', 'warn');
      this.cliEl.focus();
      return;
    }
    const launchProfile = mode === 'fork' || this.cliPicked ? profile : '';
    const original = button.textContent;
    button.disabled = true;
    button.textContent = mode === 'resume' ? '恢复中…' : '分叉中…';
    if (this.ws !== app.wsId || (this.answerHostID && (typeof hostFocused === 'function' ? !hostFocused(this.answerHostID) : this.answerHostID !== activeHostID()))) {
      // Another workspace's session (WF-20) starts there: main.js switches
      // first so the terminal never lands in this workspace.
      bus.emit('session-launch', { ...(this.answerHostID ? { hostID: this.answerHostID } : {}), session: { ...s, ws: this.ws }, mode, profile: launchProfile });
      button.disabled = false;
      button.textContent = original;
      return;
    }
    try {
      const r = await launchNativeSession(s, mode, this.ws, { profile: launchProfile });
      if (r === 'stale') return;
      toast(r === 'running' ? '这个会话已在运行，已切到它的终端' : mode === 'resume' ? '已恢复会话' : '已从会话分叉');
    } catch (e) {
      toast(e.status === 409 && !e.body?.terminal ? e.message : `${mode === 'resume' ? '恢复' : '分叉'}失败：${e.message}`, 'err');
    } finally {
      button.disabled = false;
      button.textContent = original;
    }
  }
}
registerPaneType('session', { create: (leaf, ctx) => (leaf.engine && leaf.sid ? new SessionPane(leaf, ctx) : null) });

// ---------- Markdown → DOM (text nodes only) ----------

// markTerms wraps the query terms in <mark> inside one message.
function markTerms(root, terms) {
  if (!root || !terms?.length) return;
  const shouldSkipText = (t) => {
    for (let cur = t?.parentNode; cur && cur !== root; cur = cur.parentNode) {
      if (cur.hidden) return true;
      const tag = String(cur.tagName || cur.localName || '').toLowerCase();
      if (tag === 'svg' || tag === 'math' || tag === 'annotation' || tag === 'annotation-xml' || tag === 'style' || tag === 'script') return true;
      if (cur.classList?.contains?.('sv-mermaid-diagram')
        || cur.classList?.contains?.('sv-code-head')
        || cur.classList?.contains?.('sv-math-block')
        || cur.classList?.contains?.('sv-math-inline')
        || cur.classList?.contains?.('sv-math-inline-display')) return true;
    }
    return false;
  };
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  const texts = [];
  while (walker.nextNode()) {
    if (!shouldSkipText(walker.currentNode)) texts.push(walker.currentNode);
  }
  for (const node of texts) {
    const ranges = textRanges(node.data, terms);
    if (!ranges.length) continue;
    const frag = document.createDocumentFragment();
    let at = 0;
    for (const [s, e] of ranges) {
      if (s > at) frag.append(node.data.slice(at, s));
      frag.append(h('mark', node.data.slice(s, e)));
      at = e;
    }
    if (at < node.data.length) frag.append(node.data.slice(at));
    node.replaceWith(frag);
  }
  const cleanTerms = terms.map((t) => String(t || '').toLowerCase()).filter(Boolean);
  if (cleanTerms.length) {
    root.querySelectorAll?.('[data-tex]').forEach((el) => {
      const tex = String(el.dataset?.tex || '').toLowerCase();
      if (tex && cleanTerms.some((t) => tex.includes(t))) el.classList.add('chat-math-hit');
    });
  }
}
