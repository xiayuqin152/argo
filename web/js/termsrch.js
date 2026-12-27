// Terminal search (docs/api.md 「终端」): Cmd+F / Ctrl+Shift+F searches the
// focused terminal through @xterm/addon-search, and 「在全部终端中搜索…」
// (⇧⌘F) asks loomd to search every terminal's replay buffer of the current
// workspace or of all workspaces. Server matches carry the visible line and
// the original stream offset; a click switches to that workspace and
// terminal and selects the same occurrence in its xterm buffer. A newer
// search or closing the box aborts the request, which stops ptyd's scan. Alternate-screen (full-screen TUI) output is
// previewed only, never presented as a successful jump.
// FT10-02: below the terminals, 「Agent 对话（更早）」 lists the matches in the
// native sessions of the running Agents (the history body search, running
// only): the conversation the 1 MiB replay buffer no longer holds. A click
// opens the 「本轮回答」 layer on the turn of the match, scrolled to it.
import { h, icon, cliLabel, bus, asset } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { beginNavigation } from './navigation.js';
import { toast, contextMenu, registerDialog, menuOpen } from './ui.js';
import { focusableElements } from './focus.js';
import { copyText } from './clipboard.js';
import { candidates } from './multisend-model.js';
import { stateLabel } from './agentstate.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { displayName } from './agent-name.js';
import { snippetParts, matchRoleLabel } from './sessions-model.js';
import {
  MAX_RESULTS, splitHighlights, groupResults, groupByWorkspace, countSummary, resultsText, SearchBarState,
  snapshotBuffer, mapBufferMatches, scrollToRow, convoGroups, convoNotice,
} from './termsrch-model.js';
import { currentScheme } from './term-scheme.js';
import { searchDecorations } from './terminal-themes.js';
import { SearchWorkerClient, SearchCancelled } from './termsrch-client.js';
import { observeSearchSource, sourceStamp, sameSource } from './termsrch-reader.js';

// ---------- UI ----------


let env = null;
let bar = null;      // the one open in-pane search bar
let overlay = null;  // the one open workspace search overlay

const contextLine = (match) => splitHighlights(match.text || '', match.ranges || []);

function optionButton(label, title, on, onclick) {
  return h('button.ts-opt', {
    type: 'button', title, 'aria-label': title, 'aria-pressed': String(!!on),
    onclick,
  }, label);
}

// ---------- single-terminal bar ----------

function selectionQuery(pane, regex) {
  const selected = pane.term?.hasSelection() ? pane.term.getSelection() : '';
  // 原输入是单行且没有 maxLength：长选择不截断；硬换行不能静默丢弃，保留原查询。
  if (!selected || /[\r\n]/.test(selected)) return '';
  return regex ? selected.replace(/[.*+?^${}()|[\]\\]/g, '\\$&') : selected;
}

class TerminalSearchBar {
  constructor(pane) {
    this.pane = pane;
    this.state = new SearchBarState().show();
    this.input = h('input.ts-input', {
      type: 'text', placeholder: '在终端中搜索', 'aria-label': '在终端中搜索',
      spellcheck: 'false', autocomplete: 'off',
    });
    this.ime = createImeGuard();
    this.unbindIme = bindImeGuard(this.input, this.ime);
    this.count = h('span.ts-count', { role: 'status', 'aria-live': 'polite' });
    this.caseBtn = optionButton('Aa', '区分大小写', false, () => this.toggle('caseSensitive'));
    this.regexBtn = optionButton('.*', '正则表达式', false, () => this.toggle('regex'));
    this.prevBtn = h('button.ts-nav', { type: 'button', title: '上一个 (Shift+Enter)', 'aria-label': '上一个', onclick: () => this.step(-1) }, '↑');
    this.nextBtn = h('button.ts-nav', { type: 'button', title: '下一个 (Enter)', 'aria-label': '下一个', onclick: () => this.step(1) }, '↓');
    // FT60-05: nothing here; the same words over every terminal (ptyd's replay too).
    this.allBtn = h('button.ts-all', { type: 'button', hidden: true, title: '在全部终端里搜索同样的内容（包括已滚出回看的输出）',
      onclick: () => { const q = this.state.query; this.close(false); openWorkspaceSearch(q); } }, '在全部终端里搜');
    this.el = h('div.term-search', { role: 'search', 'aria-label': '终端搜索', onmousedown: (e) => e.stopPropagation() },
      icon('search'), this.input, this.count, this.allBtn, this.caseBtn, this.regexBtn, this.prevBtn, this.nextBtn,
      h('button.ts-close', { type: 'button', title: '关闭 (Esc)', 'aria-label': '关闭搜索', onclick: () => this.close(true) }, icon('x')));
    this.onInputEvent = (e) => { if (!e.isComposing) this.onInput(); };
    this.onKeyEvent = (e) => this.onKey(e);
    this.input.addEventListener('input', this.onInputEvent);
    this.input.addEventListener('compositionend', this.onInputEvent);
    this.input.addEventListener('keydown', this.onKeyEvent);
    this.activeSelection = null;
    this.findSequence = 0;
    this.retryTimer = 0;
    this.off = pane.searchAddon?.onDidChangeResults?.(({ resultIndex, resultCount }) => {
      // Result events fire while the addon's own match is still selected, even
      // when its internal write/resize refresh bypasses TerminalSearchBar.find.
      this.clearRetry();
      this.activeSelection = this.pane.term?.getSelectionPosition() || null;
      this.state.error = '';
      this.state.setResults(resultIndex, resultCount);
      this.paint();
    });
    this.offScheme = bus.on('term-scheme', () => this.refreshTheme());
    this.offError = pane.searchAddon?.onSearchError?.((error) => {
      this.state.setError(error.message);
      this.paint();
    });
  }

  open() {
    this.pane.el.append(this.el);
    this.pane.edits?.clear();
    this.state.setOption('regex', !!this.pane.searchBarOpts?.regex);
    this.state.setOption('caseSensitive', !!this.pane.searchBarOpts?.caseSensitive);
    const value = selectionQuery(this.pane, this.state.regex) || this.pane.searchBarLast || '';
    this.input.value = value;
    this.state.setQuery(value);
    this.input.focus();
    this.input.select();
    if (value) this.find(0);
    this.paint();
  }

  close(restoreFocus = false) {
    // Layout activation can precede DOM focus while a pane switch waits for RAF.
    // Check before removing the bar: floating focus ownership still lives in it.
    const restore = restoreFocus && env?.isActivePane?.(this.pane);
    this.unbindIme();
    this.ime.reset();
    this.input.removeEventListener('input', this.onInputEvent);
    this.input.removeEventListener('compositionend', this.onInputEvent);
    this.input.removeEventListener('keydown', this.onKeyEvent);
    this.off?.dispose?.();
    this.off = null;
    this.closed = true;
    this.clearRetry();
    this.findSequence++;
    this.offError?.dispose();
    this.offScheme?.();
    this.offScheme = null;
    this.pane.searchBarLast = this.state.query;
    this.pane.searchBarOpts = { regex: this.state.regex, caseSensitive: this.state.caseSensitive };
    this.pane.searchAddon?.clearDecorations?.();
    this.el.remove();
    if (this.pane.searchUI === this) this.pane.searchUI = null;
    this.pane.edits?.schedule();
    if (bar === this) bar = null;
    if (restore && this.pane.term) {
      this.pane.focus();
      if (this.state.query) armResume(this.pane);
    }
  }

  toggle(name) {
    this.state.setOption(name, !this.state[name]);
    this.paint();
    if (this.state.query) this.find(0);
  }

  clearRetry() {
    if (this.retryTimer && typeof clearTimeout === 'function') clearTimeout(this.retryTimer);
    this.retryTimer = 0;
  }

  onInput() {
    if (!this.state.setQuery(this.input.value)) return;
    this.clearRetry();
    this.findSequence++;
    this.paint();
    if (!this.state.query) { this.activeSelection = null; this.pane.searchAddon?.clearDecorations?.(); return; }
    this.find(1);
  }

  onKey(e) {
    if (this.ime.ownsKeyDown(e)) return; // CJK candidate keys and WebKit's redispatch belong to the IME
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); this.close(true); return; }
    if (e.key === 'Enter') { e.preventDefault(); e.stopPropagation(); this.step(e.shiftKey ? -1 : 1); }
  }

  step(dir) { this.find(dir); }

  refreshTheme() {
    const { term, searchAddon } = this.pane;
    if (!term || !searchAddon || !this.state.query || !this.activeSelection) return;
    searchAddon.refreshDecorations(searchDecorations(currentScheme()));
  }

  async find(dir) {
    if (!this.state.query) return;
    this.clearRetry();
    const sequence = ++this.findSequence;
    const opts = { regex: this.state.regex, caseSensitive: this.state.caseSensitive, incremental: true, decorations: searchDecorations(currentScheme()) };
    let ok;
    try {
      ok = await (dir < 0 ? this.pane.searchAddon?.findPrevious(this.state.query, opts) : this.pane.searchAddon?.findNext(this.state.query, opts));
    } catch (e) {
      if (this.closed || sequence !== this.findSequence) return;
      if (e?.name === 'SearchCancelled') {
        if (this.state.query && this.pane.term && !this.pane.searchAddon?.client?.disposed) {
          const addon = this.pane.searchAddon;
          if (typeof addon?.refreshVisible === 'function' && addon.refreshTimer) return;
          const hidden = (typeof document !== 'undefined' && document.hidden)
            || (this.pane.term.element && this.pane.term.element.offsetParent === null);
          if (!hidden && typeof setTimeout === 'function') {
            this.clearRetry();
            this.retryTimer = setTimeout(() => {
              this.retryTimer = 0;
              if (!this.closed && sequence === this.findSequence && this.state.query) this.find(dir);
            }, 200);
          } else if (typeof addon?.refreshVisible === 'function') {
            addon.highlightsDirty = true;
            addon.refreshVisible();
          }
        }
        return;
      }
      this.pane.searchAddon?.clearDecorations();
      this.state.setError(e?.message || '搜索失败');
      this.paint();
      return;
    }
    if (this.closed || sequence !== this.findSequence) return;
    if (!ok && this.state.count === 0) this.state.setResults(-1, 0);
    this.paint();
  }

  paint() {
    this.caseBtn.setAttribute('aria-pressed', String(this.state.caseSensitive));
    this.regexBtn.setAttribute('aria-pressed', String(this.state.regex));
    this.count.textContent = this.state.status();
    this.count.classList.toggle('err', !!this.state.error);
    this.allBtn.hidden = !(this.state.query && !this.state.count && !this.state.error);
    this.el.classList.toggle('empty', !this.state.query);
  }
}

const centerOccluded = () => typeof document !== 'undefined' && (
  !!document.getElementById?.('main')?.classList?.contains?.('settings-active')
  || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)
);

export function openTerminalSearch(pane) {
  if (!pane?.term || !pane.searchAddon) return false;
  if (!pane.floating && centerOccluded()) return false;
  if (bar?.pane === pane) {
    const value = selectionQuery(pane, bar.state.regex);
    if (!value) { bar.input.focus(); return true; }
    bar.input.value = value;
    bar.state.setQuery(value);
    bar.input.focus();
    bar.input.select();
    bar.find(0);
    bar.paint();
    return true;
  }
  bar?.close(false);
  pane.ensureOpen();
  const next = new TerminalSearchBar(pane);
  pane.searchUI = next;
  bar = next;
  next.open();
  return true;
}

// TM-13: after the bar closes back into its terminal, ⌘G / ⇧⌘G go on with
// the same query until that terminal loses the keyboard (⇧⌘G is otherwise
// the git panel, which must not stay taken for good).
function armResume(pane) {
  pane.searchResumeOff?.();
  const ta = pane.term?.textarea;
  if (!ta) return;
  pane.searchResume = true;
  const off = () => {
    ta.removeEventListener('blur', off);
    pane.searchResume = false;
    pane.searchResumeOff = null;
  };
  pane.searchResumeOff = off;
  ta.addEventListener('blur', off);
}

// The focused terminal's search goes on: the open bar steps (also with the
// keyboard back in the terminal), or the closed bar's last query finds the
// next match without highlighting every one. True when handled.
export function canStepTerminalSearch(pane) {
  if (!pane?.term || !pane.searchAddon) return false;
  return bar?.pane === pane || (!!pane.searchResume && !!pane.searchBarLast);
}
export function stepTerminalSearch(pane, dir) {
  if (!canStepTerminalSearch(pane)) return false;
  if (bar?.pane === pane) { bar.step(dir); return true; }
  const opts = { ...(pane.searchBarOpts || {}), incremental: false };
  const at = () => JSON.stringify(pane.term.getSelectionPosition() || null);
  const find = () => (dir < 0 ? pane.searchAddon.findPrevious(pane.searchBarLast, opts) : pane.searchAddon.findNext(pane.searchBarLast, opts));
  void (async () => {
    // Without the bar's highlight options the addon starts a new search,
    // whose first result is the match already selected; step once more.
    const before = at();
    if (await find() && at() === before) await find();
  })().catch((error) => {
    if (error.name !== 'SearchCancelled') toast(error.message || '搜索失败', 'err');
  });
  return true;
}

// A pane that is released or disposed must not keep a bar pointing at a
// disposed xterm.
export function closeTerminalSearch(pane) {
  const target = pane || bar?.pane;
  if (bar && (!pane || bar.pane === pane)) bar.close(false);
  if (target) {
    target.searchUI = null;
    target.searchResumeOff?.();
    target.searchResume = false;
  }
}

// ---------- workspace-wide search ----------

function closeOverlay(restore = true) {
  if (!overlay) return;
  const o = overlay;
  overlay = null;
  o.clear?.();
  o.el.remove();
  if (restore) {
    const fp = env?.focusedPane?.();
    if (centerOccluded() && !fp?.floating) o.prev?.focus?.();
    else fp?.focus?.();
  }
}

// A group's full result (FT168-01 「显示全部」) is capped like any search.
const MAX_GROUP_RESULTS = 500;

// FT10-01: the scope survives closing the box for the rest of the session.
let lastScope = 'ws';

// FT10-02: Agent sessions listed at most; each lists up to three messages.
const MAX_CONVO_SESSIONS = 20;
const agentName = (run) => (app.agents.get(run) ? displayName(run) : '');

export function openWorkspaceSearch(query = '') {
  if (!app.wsId) { toast('先选择一个工作区', 'warn'); return false; }
  // Re-entering search retires pending hit navigation, even after closing it again.
  beginNavigation();
  if (overlay && !stillFocused(overlay.focus)) closeOverlay(false);
  if (overlay) {
    if (query) { overlay.input.value = query; overlay.input.dispatchEvent(new Event('input')); }
    overlay.input.focus();
    return true;
  }
  let focus = focusRef();
  let jumpTarget = null;
  const hostApi = apiFor(focus.hostID);
  const state = new SearchBarState().show();
  let scope = lastScope;
  const input = h('input.ts-input', {
    type: 'text', placeholder: '', 'aria-label': '在全部终端中搜索',
    spellcheck: 'false', autocomplete: 'off',
  });
  const ime = createImeGuard();
  const unbindIme = bindImeGuard(input, ime);
  const count = h('span.ts-count', { role: 'status', 'aria-live': 'polite' });
  const list = h('div.ts-results', { role: 'listbox', 'aria-label': '终端搜索结果' });
  // FT171-01: the listed results to the clipboard, or into an Agent's box.
  const footText = h('span.ts-foot-text');
  const copyBtn = h('button.btn.sm.ts-act', { type: 'button', title: '按终端分组复制列出的结果与出处', onclick: () => copyResults() }, icon('copy'), '复制结果');
  const sendBtn = h('button.btn.sm.ts-act', { type: 'button', 'aria-haspopup': 'menu', 'aria-expanded': 'false', title: '把列出的结果与出处填进一个 Agent 的输入框（不发送）', onclick: () => pickAgent(sendBtn) }, icon('send'), '发给 Agent…');
  const foot = h('div.ts-foot', footText, copyBtn, sendBtn);
  const caseBtn = optionButton('Aa', '区分大小写', false, () => toggle('caseSensitive'));
  const regexBtn = optionButton('.*', '正则表达式', false, () => toggle('regex'));
  const scopeBtn = (value, label) => h('button.ts-scope-opt', { type: 'button', dataset: { scope: value }, onclick: () => setScope(value) }, label);
  const scopes = h('div.ts-scope', { role: 'group', 'aria-label': '搜索范围' }, scopeBtn('ws', '当前工作区'), scopeBtn('all', '全部工作区'));
  const box = h('div.ts-global', { role: 'dialog', 'aria-modal': 'true', 'aria-label': '在全部终端中搜索' },
    h('div.ts-global-head', icon('search'), input, count, scopes, caseBtn, regexBtn,
      h('button.ts-close', { type: 'button', title: '关闭 (Esc)', 'aria-label': '关闭搜索', onclick: () => closeOverlay(true) }, icon('x'))),
    list, foot);
  const back = h('div.backdrop.ts-global-backdrop', { 'data-native-overlay': true, onmousedown: (e) => { if (e.target === back) closeOverlay(true); } }, box);
  document.getElementById('overlays').append(back);
  const atSource = () => overlay?.el === back && stillFocused(focus);

  let rows = [];       // flattened {group, match}
  let rowEls = [];
  let sel = 0;
  let markedSel = -1;
  let seq = 0;
  let timer = null;
  let inflight = null; // AbortController of the search in flight
  let jumpSearch = null;
  let loading = false;
  let clear = null;
  let groups = [];
  let shown = null;    // the query and options the listed results answer
  let payloadTruncated = false;
  let convo = null;    // FT10-02 {loading, groups, note} answering `shown`

  // Copy and 发给 Agent take the terminal results only.
  const setFoot = (text) => {
    footText.textContent = text;
    copyBtn.disabled = sendBtn.disabled = !groups.length;
  };
  const asText = () => resultsText({ ...shown, groups, workspaces: app.workspaces });
  const copyResults = () => { if (atSource() && rows.length) void copyText(asText(), '已复制搜索结果'); };
  function pickAgent(anchor) {
    if (!atSource() || !rows.length) return;
    const c = candidates({ ws: app.ws, agents: app.agents.values(), terms: app.terms, run: null });
    const list = [...c.sameTask, ...c.others];
    if (!list.length) { toast('当前工作区没有 Agent 终端，先在 ＋ 里新建一个 Agent', 'warn'); return; }
    const text = asText();
    const used = new Map();
    const items = list.map((a) => {
      const base = a.title || cliLabel(a.profile) || 'Agent';
      const k = (used.get(base) || 0) + 1;
      used.set(base, k);
      return { label: k > 1 ? `${base} #${k}` : base, sub: `${cliLabel(a.profile)} · ${stateLabel(a)}`, onClick: () => sendTo(a, text) };
    });
    const r = anchor.getBoundingClientRect();
    contextMenu(r.left, r.bottom, [{ header: '填进哪个 Agent 的输入框' }, ...items], { anchor, label: '选择 Agent', wide: true });
  }
  // The one delivery path (D69): written into the box without Enter, queued
  // while the Agent works; the user adds a sentence and sends.
  function sendTo(agent, text) {
    if (!atSource()) return;
    closeOverlay(false);
    void import('./delivery.js').then((m) => m.deliver({ run: agent.run, text, source: 'terminal-search' }))
      .then((res) => { if (res?.delivered) toast(`已填进 ${res.name} 的输入框（未发送）`); });
  }
  // FT168-01: a group that lists fewer than it has asks for that terminal's
  // full result (id=) and is replaced in place.
  async function expand(group) {
    const ask = shown;
    const my = seq;
    const current = () => my === seq && shown === ask && atSource();
    if (!ask || group.loading || !current()) return;
    group.loading = true;
    try {
      const res = await hostApi.searchTerminals(group.ws || focus.wsID, ask.query, { regex: ask.regex, caseSensitive: ask.caseSensitive, limit: MAX_GROUP_RESULTS, id: group.id });
      if (!current()) return;
      const full = groupResults(res).find((g) => g.id === group.id);
      if (!full) return;
      groups = groups.map((g) => (g === group ? { ...full, ws: group.ws } : g));
      paint();
    } catch (e) {
      if (current()) toast('读取这个终端的全部结果失败：' + (e?.message || '未知错误'), 'err');
    } finally { if (current()) group.loading = false; }
  }
  const mark = ({ scroll = true } = {}) => {
    if (markedSel !== sel) {
      rowEls[markedSel]?.setAttribute('aria-selected', 'false');
      rowEls[sel]?.setAttribute('aria-selected', 'true');
      markedSel = sel >= 0 && sel < rowEls.length ? sel : -1;
    }
    if (scroll) rowEls[sel]?.scrollIntoView({ block: 'nearest' });
  };
  // FT60-04: jump first and close only when the occurrence was selected.
  // Otherwise the search stays open and the row opens into its preview (the
  // whole matched line from ptyd) with the reason, instead of a toast over a
  // terminal that cannot show it.
  let previewed = null; // {i, el, match, reason}
  const showPreview = (i, reason) => {
    previewed?.el.remove();
    const row = rows[i], rowEl = rowEls[i];
    if (!row || !rowEl) { previewed = null; return; }
    const el = h('div.ts-preview', { role: 'note' },
      h('div.ts-preview-why', reason),
      h('div.ts-preview-text', ...contextLine(row.match).map((s) => (s.hit ? h('mark', s.text) : document.createTextNode(s.text)))));
    rowEl.after(el);
    previewed = { i, el, match: row.match, reason };
    el.scrollIntoView({ block: 'nearest' });
    input.focus();
  };
  const choose = async (i) => {
    const row = rows[i];
    const ask = shown;
    if (!row || !ask || !atSource()) return;
    const intent = beginNavigation();
    // FT10-02: a conversation match opens its own view.
    if (row.convo) { closeOverlay(false); void openConvoMatch(row.convo, row.match, ask, { focus, intent }); return; }
    const my = overlay;
    const mySeq = seq;
    const valid = () => overlay === my && shown === ask && mySeq === seq;
    const target = { hostID: focus.hostID, wsID: row.group.ws || focus.wsID };
    jumpSearch?.abort();
    const jump = jumpSearch = new AbortController();
    jumpTarget = target;
    const res = await jumpToMatch(row.group, row.match, ask, { focus, intent, valid, signal: jump.signal });
    if (jumpSearch === jump) { jumpSearch = null; jumpTarget = null; }
    // Preview-only results stay at the source; a jump may have moved to target.
    if (!intent() || !valid() || (!stillFocused(target) && !stillFocused(focus))) return;
    if (res.ok) closeOverlay(false);
    else {
      if (stillFocused(target) && !stillFocused(focus)) {
        focus = target;
        overlay.focus = focus;
      }
      showPreview(i, res.reason);
    }
  };
  const paintScope = () => {
    for (const b of scopes.children) b.setAttribute('aria-pressed', String(b.dataset.scope === scope));
    input.placeholder = scope === 'all' ? '搜索全部工作区的所有终端' : '搜索当前工作区所有终端';
  };
  const paintGroup = (group) => {
    const head = [
      icon(group.alive ? 'terminal' : 'dot'),
      h('span.ts-group-title', group.title),
      group.alive ? null : h('span.ts-tag.exit', '已退出'),
      group.previewOnly ? h('span.ts-tag.alt', '全屏界面') : null,
      h('span.ts-group-count', group.countLabel)];
    list.append(group.more
      ? h('button.ts-group.ts-group-more', { type: 'button', title: '显示这个终端的全部结果', 'aria-label': `${group.title}：${group.countLabel}，显示全部`, onclick: () => expand(group) }, ...head)
      : h('div.ts-group', { role: 'presentation' }, ...head));
    for (const match of group.matches) {
      const i = rows.length;
      rows.push({ group, match });
      const row = h('button.ts-row', {
        type: 'button', role: 'option', 'aria-selected': 'false', 'aria-label': `${group.title} ${match.lineLabel} ${match.text}`,
        onclick: () => { sel = i; choose(i); },
        onmousemove: () => { if (sel !== i) { sel = i; mark({ scroll: false }); } },
        oncontextmenu: (e) => {
          e.preventDefault();
          sel = i; mark();
          contextMenu(e.clientX, e.clientY, [
            { label: '定位', icon: 'search', onClick: () => choose(i) },
            { label: '复制结果', icon: 'copy', onClick: copyResults },
            { label: '发给 Agent…', icon: 'send', onClick: () => pickAgent(row) },
          ], { label: '搜索结果' });
        },
      },
      h('span.ts-line', match.lineLabel),
      h('span.ts-text', ...contextLine(match).map((s) => (s.hit ? h('mark', s.text) : document.createTextNode(s.text)))),
      match.previewOnly ? h('span.ts-tag.alt', '仅供预览') : null);
      rowEls.push(row);
      list.append(row);
    }
  };
  // Nothing is drawn while it is on its way: a keystroke must not flash a
  // group header for a search that usually finds nothing.
  const convoShown = () => !!convo && !convo.loading && (!!convo.note || convo.groups.length > 0);
  const names = () => new Map((app.workspaces || []).map((w) => [w.id, w.name || w.id]));
  const paintConvo = () => {
    if (!convoShown()) return;
    list.append(h('div.ts-convo', { role: 'presentation', title: '运行中 Agent 的原生会话，包括终端缓冲里已经没有的内容' },
      icon('agents'), h('span.ts-convo-name', 'Agent 对话（更早）')));
    if (convo.note) { list.append(h('div.ts-note.ts-convo-note' + (convo.note.error ? '.err' : ''), convo.note.text)); return; }
    const ws = names();
    for (const g of convo.groups) {
      list.append(h('div.ts-group', { role: 'presentation' }, icon('agents'), h('span.ts-group-title', g.title),
        shown?.scope === 'all' && g.ws && g.ws !== app.wsId ? h('span.ts-tag', ws.get(g.ws) || g.ws) : null,
        h('span.ts-group-count', `${g.matches.length} 条`)));
      for (const match of g.matches) {
        const i = rows.length;
        rows.push({ convo: g, match });
        const parts = snippetParts(match.snippet, match.ranges);
        const row = h('button.ts-row.ts-convo-row', {
          type: 'button', role: 'option', 'aria-selected': 'false', 'aria-label': `${g.title} ${matchRoleLabel(match.role)} ${match.snippet}`,
          title: match.prompt ? '打开这一轮的回答，滚到这条消息' : '这一轮已不在 Agent 的回合列表里，只读打开会话到这条消息',
          onclick: () => { sel = i; choose(i); },
          onmousemove: () => { if (sel !== i) { sel = i; mark({ scroll: false }); } },
        },
        h('span.ts-line', matchRoleLabel(match.role)),
        h('span.ts-text', ...parts.map((p) => (p.hit ? h('mark', p.text) : document.createTextNode(p.text)))));
        rowEls.push(row);
        list.append(row);
      }
    }
  };
  const paint = () => {
    list.setAttribute('aria-busy', String(loading));
    // A follow-up search keeps the previous answer on screen until its own
    // arrives: no blank 「正在搜索…」 flash on every keystroke (U154).
    if (loading && shown) return;
    list.textContent = '';
    rows = [];
    rowEls = [];
    markedSel = -1;
    // A repaint that still lists the previewed result (FT10-02's
    // conversation answer arriving after the click) keeps its preview.
    const kept = previewed;
    previewed = null;
    setFoot('');
    if (loading) { list.append(h('div.ts-note', '正在搜索…')); return; }
    if (state.error) { list.append(h('div.ts-note.err', state.error)); return; }
    if (!state.query.trim()) { list.append(h('div.ts-note', scope === 'all' ? '输入关键词搜索全部工作区的终端，包含已退出的终端' : '输入关键词搜索全部终端，包含已退出的终端')); return; }
    if (!groups.length && !convoShown()) { list.append(h('div.ts-note', '没有找到匹配内容')); return; }
    if (!groups.length) list.append(h('div.ts-note.ts-convo-note', '终端里没有匹配'));
    else if (shown?.scope === 'all') {
      for (const ws of groupByWorkspace(groups, app.workspaces)) {
        list.append(h('div.ts-ws', { role: 'presentation' }, icon('folder'), h('span.ts-ws-name', ws.name),
          ws.id === app.wsId ? h('span.ts-tag', '当前') : null));
        ws.groups.forEach(paintGroup);
      }
    } else {
      groups.forEach(paintGroup);
    }
    const terminalRows = rows.length;
    paintConvo();
    const convoRows = rows.length - terminalRows;
    if (!groups.length && convoRows) count.textContent = `Agent 对话 ${convoRows} 条`;
    if (sel >= rows.length) sel = Math.max(0, rows.length - 1);
    const again = kept ? rows.findIndex((r) => r.match === kept.match) : -1;
    if (again >= 0) showPreview(again, kept.reason);
    setFoot([`${terminalRows} 条结果`, convoRows ? `Agent 对话 ${convoRows} 条` : '', payloadTruncated ? '已截断，继续输入以缩小范围' : '', '↑↓ 选择 · ↵ 定位 · Esc 关闭'].filter(Boolean).join(' · '));
    mark();
  };
  const reset = () => { groups = []; shown = null; payloadTruncated = false; convo = null; };

  const run = async () => {
    if (!atSource()) return;
    const q = input.value;
    state.setQuery(q);
    if (!q.trim()) { loading = false; reset(); count.textContent = ''; paint(); return; }
    if (!shown) count.textContent = ''; // a kept answer keeps its count until the next one lands
    const my = ++seq;
    const current = () => my === seq && atSource();
    const ask = { query: q, regex: state.regex, caseSensitive: state.caseSensitive, scope };
    const ctl = new AbortController();
    inflight = ctl;
    loading = true;
    paint();
    // FT10-02: the running Agents' conversations, searched alongside; its
    // answer is shown with the terminal answer or, when later, added to it.
    // loomd answers at once when no live Agent is in scope.
    let nextConvo = null;
    if ([...q.trim()].length >= 2) {
      nextConvo = { loading: true, groups: [], note: null };
      hostApi.searchSessionBodies(q.trim(), { ws: scope === 'all' ? undefined : focus.wsID, running: true, limit: MAX_CONVO_SESSIONS, regex: ask.regex, caseSensitive: ask.caseSensitive, signal: ctl.signal })
        .then((res) => current() ? { loading: false, groups: convoGroups(res, agentName), note: null } : null,
          (e) => current() ? { loading: false, groups: [], note: e?.name === 'AbortError' ? null : convoNotice(e) } : null)
        .then((v) => {
          if (!current()) return;
          nextConvo = v;
          if (shown === ask) { convo = v; paint(); }
        });
    }
    try {
      const res = await hostApi.searchTerminals(focus.wsID, q, { regex: ask.regex, caseSensitive: ask.caseSensitive, limit: MAX_RESULTS, scope, signal: ctl.signal });
      if (!current()) return;
      groups = groupResults(res);
      convo = nextConvo;
      shown = ask;
      payloadTruncated = !!res?.truncated;
      state.error = '';
      loading = false;
      sel = 0;
      count.textContent = countSummary(res, groups);
      paint();
    } catch (e) {
      if (!current()) return; // superseded, moved or closed: aborted on purpose
      loading = false;
      reset();
      state.setError('搜索失败：' + (e?.message || '未知错误'));
      count.textContent = state.status();
      paint();
    } finally {
      if (inflight === ctl) inflight = null;
    }
  };
  // A new keystroke makes the search in flight stale: drop it now rather
  // than let it finish scanning while the debounce waits.
  const schedule = () => { ++seq; clearTimeout(timer); inflight?.abort(); inflight = null; jumpSearch?.abort(); jumpSearch = null; timer = setTimeout(run, 180); };
  function toggle(name) {
    state.setOption(name, !state[name]);
    caseBtn.setAttribute('aria-pressed', String(state.caseSensitive));
    regexBtn.setAttribute('aria-pressed', String(state.regex));
    if (input.value.trim()) schedule(); else paint();
  }
  function setScope(value) {
    if (scope === value) return;
    scope = lastScope = value;
    paintScope();
    if (input.value.trim()) schedule(); else paint();
    input.focus();
  }
  const dialog = registerDialog({
    close: () => closeOverlay(false),
    onShortcut: (id, event) => {
      if (id === 'closeTab') closeOverlay(true);
      else if (event) onKey(event);
    },
  });
  const onKey = (e) => {
    if (!dialog.isTop() || menuOpen()) return;
    if (ime.ownsKeyDown(e)) return;
    if (e.target.closest?.('.menu')) return; // an open menu keeps its own keys
    if (e.key === 'Tab') {
      const items = focusableElements(box);
      if (items.length) {
        const idx = items.indexOf(document.activeElement);
        if (e.shiftKey ? idx <= 0 : idx === items.length - 1 || idx < 0) {
          e.preventDefault();
          items[e.shiftKey ? items.length - 1 : 0]?.focus();
        }
      }
      return;
    }
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); closeOverlay(true); return; }
    if (e.key === 'ArrowDown') { e.preventDefault(); if (!rows.length) return; sel = Math.min(sel + 1, rows.length - 1); mark(); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); if (!rows.length) return; sel = Math.max(sel - 1, 0); mark(); }
    else if (e.key === 'Enter' && !e.target.closest?.('.ts-scope, .ts-foot, .ts-group-more')) { e.preventDefault(); e.stopPropagation(); choose(sel); }
  };
  const onInput = (e) => { if (!e.isComposing) schedule(); };
  const offHost = bus.on('host', () => closeOverlay(false));
  const offWorkspace = bus.on('workspace', () => {
    if (stillFocused(focus)) return;
    if (jumpTarget && stillFocused(jumpTarget)) return;
    closeOverlay(false);
  });
  input.addEventListener('input', onInput);
  input.addEventListener('compositionend', onInput);
  document.addEventListener('keydown', onKey, true);
  let cleared = false;
  clear = () => {
    if (cleared) return;
    cleared = true;
    clearTimeout(timer); inflight?.abort(); inflight = null; jumpSearch?.abort(); jumpSearch = null; jumpTarget = null;
    dialog.remove();
    offHost?.();
    offWorkspace?.();
    input.removeEventListener('input', onInput);
    input.removeEventListener('compositionend', onInput);
    document.removeEventListener('keydown', onKey, true);
    unbindIme();
  };
  const prev = typeof document !== 'undefined' ? document.activeElement : null;
  overlay = { el: back, input, clear, state, focus, prev };
  paintScope();
  input.focus();
  paint();
  if (query) { input.value = query; schedule(); }
  return true;
}

// Switch to the terminal (and its workspace) and select the reported
// occurrence → {ok: true}, or {ok: false, reason} for a result the terminal
// cannot show (the caller previews it). Never claims a jump for full-screen
// output.
async function jumpToMatch(group, match, state, { focus, intent, valid, signal }) {
  const no = (reason) => ({ ok: false, reason });
  const target = { hostID: focus.hostID, wsID: group?.ws || focus.wsID };
  const atOrigin = () => intent() && valid() && stillFocused(focus);
  const current = () => intent() && valid() && stillFocused(target);
  const CANCELLED = '已切到别处，没有定位';
  if (!atOrigin()) return no(CANCELLED);
  if (!group || !match) return no('这条结果已失效');
  if (match.previewOnly || match.alt) return no('该终端处于全屏界面，结果只能在这里预览');
  const CLOSED = '这个终端已经关闭，无法定位，只能在这里预览';
  const other = target.wsID !== focus.wsID;
  let pane = env?.paneOf?.(group.id, focus.hostID);
  if (!pane && !other) return no(CLOSED);
  const GONE = '这条结果已不在终端缓冲里（终端只保留最近的回看行数），只能在这里预览';
  const client = new SearchWorkerClient();
  let watch = null;
  let watchedTerm = null;
  let generation = 0;
  const cancel = () => { generation++; client.cancel(); };
  signal.addEventListener('abort', cancel, { once: true });
  const find = async (validSource) => {
    const term = pane.term;
    if (watchedTerm !== term) {
      watch?.dispose();
      watchedTerm = term;
      watch = observeSearchSource(term, cancel);
    }
    if (signal.aborted || !validSource()) throw new SearchCancelled();
    const at = generation;
    const stamp = sourceStamp(term);
    const snapshot = snapshotBuffer(term);
    const { range } = await client.run({ kind: 'buffer', modelURL: asset('/js/termsrch-model.js'),
      text: snapshot.text, lineStarts: snapshot.lines.map(line => line.start),
      hint: { text: match.text, occurrence: match.occurrence },
      query: state.query, regex: state.regex, caseSensitive: state.caseSensitive });
    if (at !== generation || !validSource() || pane.term !== term || !sameSource(term, stamp)) throw new SearchCancelled();
    return { hit: range ? mapBufferMatches(snapshot, [range])[0] || null : null, term, stamp, generation: at };
  };
  try {
    // A live xterm (hidden panes keep parsing output) is searched before the
    // pane is switched to, so a result it cannot show changes nothing behind
    // the search.
    const live = () => pane.opened && !pane.syncing && !!pane.term;
    const first = pane && live() ? await find(atOrigin) : null;
    if (first && !first.hit) return no(GONE);
    if (other) {
      // Carry this click's intent through its expected workspace change, then
      // check the target rather than cancelling it for leaving the source.
      const main = await import('./main.js');
      if (!atOrigin()) return no(CANCELLED);
      await main._debug.focusHost(target.hostID, { ws: target.wsID, intent, valid: atOrigin });
      if (!current()) return no(CANCELLED);
      pane = env?.paneOf?.(group.id, focus.hostID);
      if (!pane) return no(CLOSED);
    }
    if (!current()) return no(CANCELLED);
    if (typeof centerOccluded === 'function' && centerOccluded()) {
      const [{ settingsOpen, closeSettings }, { overviewOpen, closeOverview }] = await Promise.all([
        import('./settings.js'),
        import('./overview.js'),
      ]);
      if (!current()) return no(CANCELLED);
      if (settingsOpen()) closeSettings({ focus: false });
      if (overviewOpen()) closeOverview();
    }
    if (!env.revealPane(pane.key, { focus: true, intent, valid: current })) return no(CLOSED);
    if (!(await waitFor(() => !current() || live(), 4000))) return no('终端回放还没完成，稍后再试');
    if (!current()) return no(CANCELLED);
    // A pane just shown (a workspace switch, a resize) may have its refit
    // queued for the next frame; that fit resizes xterm and drops a selection
    // made on the old grid. Find and select after it.
    await new Promise((resolve) => requestAnimationFrame(resolve));
    if (!current()) return no(CANCELLED);
    const hit = first && !signal.aborted && pane.term === first.term && generation === first.generation && sameSource(pane.term, first.stamp)
      ? first.hit
      : (await find(current)).hit;
    if (!hit) return no(GONE);
    if (hit.pendingLayout) return no('匹配位于待重排的终端行，调整宽度或等待后续输出后可定位；当前可预览');
    scrollToRow(pane.term, hit.row);
    pane.term.select(hit.x, hit.row, Math.max(1, hit.size));
    pane.focus();
    return { ok: true };
  } catch (error) {
    return no(error.name === 'SearchCancelled' ? CANCELLED : (error.message || '搜索失败'));
  } finally {
    watch?.dispose();
    signal.removeEventListener('abort', cancel);
    client.dispose();
  }
}

// FT10-02: a conversation match opens the 「本轮回答」 layer on its turn,
// scrolled to it; one older than the run's turn list opens the read-only
// session page at its record instead. Both are imported on use: they import
// terminals.js, which imports this module.
async function openConvoMatch(group, match, state, { focus, intent }) {
  const current = () => intent() && stillFocused(focus);
  const card = app.agents.get(group.run);
  if (match.prompt) {
    const { openAnswer } = await import('./agent-answer.js');
    if (!current()) return;
    await openAnswer({ run: group.run, hostID: focus.hostID, ws: group.ws || focus.wsID || app.wsId, crossWorkspace: state.scope === 'all', terminal: group.terminal, ctx: card?.context || '' },
      { prompt: match.prompt, hit: match, caseSensitive: !!state.caseSensitive });
    return;
  }
  const { openSessionView } = await import('./session-view.js');
  if (!current()) return;
  openSessionView(group.session, { match, query: state.query || '', ws: group.ws || app.wsId, ctx: card?.context || app.ui.ctx });
}

function waitFor(fn, timeout) {
  return new Promise((resolve) => {
    const deadline = Date.now() + timeout;
    const tick = () => {
      let ok = false;
      try { ok = !!fn(); } catch { ok = false; }
      if (ok) return resolve(true);
      if (Date.now() >= deadline) return resolve(false);
      setTimeout(tick, 40);
    };
    tick();
  });
}

// ---------- wiring ----------

export function installTermSearch(e) {
  env = e;
  const { register, isMac } = e;
  // ⌘F is registered once as `find` (browser.js): a browser pane opens its
  // in-page find bar, anything else comes here. This palette entry is the
  // terminal-only wording of the same search.
  register('terminalSearch', {
    title: '在当前终端中搜索', icon: 'search', category: '终端',
    enabled: () => { const p = e.focusedPane?.(); return !!p?.term && !!p?.searchAddon && (p.floating ? (e.isActivePane ? e.isActivePane(p) : true) : !centerOccluded()); },
    run: () => {
      const pane = e.focusedPane?.();
      return pane ? openTerminalSearch(pane) : false;
    },
  });
  // FT10-01: id `search` is the Mac menu's 「在全部终端中搜索…」 (⇧⌘F); with the
  // editor focused the key stays VS Code's own search. Elsewhere Ctrl+Shift+F
  // is `find`, so the key is Ctrl+Alt+Shift+F.
  register('search', {
    title: '在全部终端中搜索…', icon: 'search', category: '终端', key: isMac ? 'Mod+Shift+F' : 'Mod+Ctrl+Shift+F',
    enabled: () => !!app.wsId,
    run: () => openWorkspaceSearch(),
  });
}
