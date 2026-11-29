// On-demand text find in the committed member body. No transcript reads and
// no body mutation: ranges follow the same CSS Highlight path as agent-answer.
import { h, icon, bus } from './util.js';
import { app } from './state.js';
import { activeHostID, workspaceKey } from './host-client.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { captureFocusTarget, findFocusTarget } from './focus.js';

// Like the browser find bar, only the currently focused surface owns the
// transient UI. Closing releases this owner and all ranges, never a query cache.
let active = null;
for (const event of ['host', 'workspace', 'context']) bus.on(event, () => active?.close(false));

function target(pane) {
  if (pane.disposed || pane.selected === null) return null;
  const host = activeHostID(), ws = app.wsId;
  const scope = `${workspaceKey(host, ws)}\0${pane.run}`;
  const region = pane.body.querySelector('.team-selection');
  const root = region?.querySelector('[data-key="member-content"]');
  const committed = root?._member;
  if (!committed?.data || committed.scope !== scope || pane.member?.scope !== scope
    || String(committed.id) !== String(pane.selected)) return null;
  return { root: region, content: root, region, key: JSON.stringify([host, ws, pane.run, String(pane.selected), committed.data.task?.id || committed.data.id]) };
}

export function canFindTeamDetail(pane) {
  const view = target(pane), focus = document.activeElement;
  return !!view && (view.region.contains(focus) || !!pane.detailFind?.el.contains(focus));
}

export function openTeamDetailFind(pane) {
  if (!canFindTeamDetail(pane)) return false;
  if (pane.detailFind) { pane.detailFind.input.focus({ preventScroll: true }); pane.detailFind.input.select(); return true; }
  active?.close(false);
  pane.detailFind = active = new TeamDetailFind(pane, target(pane));
  return true;
}

// Keep inline spans contiguous, but separate block text and hidden/interactive
// field contents. Literal Unicode matches retain native UTF-16 Range offsets.
function textIndex(root) {
  const blocks = new Set(['div', 'section', 'article', 'p', 'pre', 'li', 'ul', 'ol', 'h1', 'h2', 'h3', 'h4', 'h5', 'h6', 'td', 'th', 'summary', 'details', 'button', 'br']);
  const skipped = new Set(['script', 'style', 'textarea', 'input', 'select']);
  const nodes = [];
  let text = '';
  const boundary = () => { if (text && !text.endsWith('\n')) text += '\n'; };
  const walk = (node) => {
    if (node.nodeType === 3) { nodes.push({ node, at: text.length, size: node.nodeValue.length }); text += node.nodeValue; return; }
    const tag = node.tagName?.toLowerCase();
    if (skipped.has(tag) || node.hasAttribute?.('hidden') || node.getAttribute?.('aria-hidden') === 'true') { boundary(); return; }
    if (blocks.has(tag)) boundary();
    for (const child of node.childNodes) walk(child);
    if (blocks.has(tag)) boundary();
  };
  walk(root);
  return { text, nodes };
}

function textRanges(index, query, previous) {
  if (!query) return { ranges: [], text: '' };
  const { text, nodes } = index;
  const escaped = query.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const matches = [...text.matchAll(new RegExp(escaped, 'giu'))];
  const ranges = [];
  let first = 0, last = 0;
  for (const match of matches) {
    const start = match.index, end = start + match[0].length;
    while (first < nodes.length && nodes[first].at + nodes[first].size <= start) first++;
    last = Math.max(last, first);
    while (last < nodes.length && nodes[last].at + nodes[last].size < end) last++;
    const a = nodes[first], b = nodes[last];
    if (!a || !b) continue;
    // The open find UI already owns these live Ranges. A 200 may replace
    // their nodes; rebind them instead of allocating every match again.
    const range = previous[ranges.length] || document.createRange();
    if (range.startContainer !== a.node || range.startOffset !== start - a.at
      || range.endContainer !== b.node || range.endOffset !== end - b.at) {
      range.setStart(a.node, start - a.at);
      range.setEnd(b.node, end - b.at);
    }
    ranges.push(range);
  }
  return { ranges, text };
}

class TeamDetailFind {
  constructor(pane, view) {
    this.pane = pane;
    this.key = view.key;
    this.root = null;
    this.content = null;
    this.bodyIndex = null;
    this.hits = [];
    this.query = '';
    this.text = this.searchedQuery = '';
    this.index = -1;
    this.closed = false;
    this.previous = document.activeElement;
    this.focusTarget = captureFocusTarget(this.previous);
    this.input = h('input.bw-find-input', { type: 'text', placeholder: '查找当前详情', 'aria-label': '查找当前详情', spellcheck: 'false', autocomplete: 'off' });
    this.ime = createImeGuard();
    this.unbindIme = bindImeGuard(this.input, this.ime);
    this.count = h('span.bw-find-count', { role: 'status', 'aria-live': 'polite' });
    this.prev = h('button.bw-find-nav', { type: 'button', title: '上一个 (Shift+Enter)', 'aria-label': '上一个匹配', onclick: () => this.step(-1) }, '↑');
    this.next = h('button.bw-find-nav', { type: 'button', title: '下一个 (Enter)', 'aria-label': '下一个匹配', onclick: () => this.step(1) }, '↓');
    this.el = h('div.team-detail-find.bw-find', { role: 'search', 'aria-label': '当前成员详情查找' }, icon('search'), this.input, this.count, this.prev, this.next,
      h('button.bw-find-close', { type: 'button', title: '关闭 (Esc)', 'aria-label': '关闭详情查找', onclick: () => this.close(true) }, icon('x')));
    const commit = () => { this.query = this.input.value; this.update(); };
    this.input.addEventListener('input', (e) => { if (!e.isComposing && !this.ime.composing) commit(); });
    this.input.addEventListener('compositionend', commit);
    this.el.addEventListener('keydown', (e) => {
      if (this.ime.ownsKeyDown(e)) return;
      if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); this.close(true); }
      else if (e.key === 'Enter') { e.preventDefault(); e.stopPropagation(); this.step(e.shiftKey ? -1 : 1); }
    });
    this.leave = (e) => { if (!pane.el.contains(e.relatedTarget)) this.close(false); };
    pane.el.addEventListener('focusout', this.leave);
    this.observer = new MutationObserver(() => {
      if (this.closed) return;
      this.bodyIndex = null;
      this.update();
    });
    pane.el.append(this.el);
    this.input.focus({ preventScroll: true });
    this.refresh();
  }
  refresh() {
    if (this.closed) return false;
    const view = target(this.pane);
    if (!view || view.key !== this.key) { this.close(false); return false; }
    if (this.sync(view)) this.update();
    this.position();
    return true;
  }
  sync(view) {
    const changed = this.root !== view.root || this.content !== view.content;
    // Input/Enter can run before the observer callback. Consume queued changes
    // now so neither matching nor navigation can reuse an outdated index.
    const dirty = changed || this.observer.takeRecords().length > 0;
    if (changed) {
      this.observer.disconnect();
      this.root = view.root;
      this.content = view.content;
      this.observer.observe(this.root, { childList: true, subtree: true, characterData: true,
        attributes: true, attributeFilter: ['hidden', 'aria-hidden'] });
    }
    if (dirty) this.bodyIndex = null;
    return dirty;
  }
  position() {
    const view = target(this.pane);
    if (!view || this.closed) return;
    const box = view.region.getBoundingClientRect(), pane = this.pane.el.getBoundingClientRect();
    this.el.style.top = `${box.top - pane.top + 8}px`;
    this.el.style.right = `${pane.right - box.right + 8}px`;
    this.el.style.maxWidth = `${Math.max(0, box.width - 16)}px`;
  }
  update() {
    if (this.closed) return;
    const view = target(this.pane);
    if (!view || view.key !== this.key) { this.close(false); return; }
    this.sync(view);
    if (this.query && !this.bodyIndex) this.bodyIndex = textIndex(view.root);
    const { ranges, text } = textRanges(this.bodyIndex, this.query, this.hits);
    const same = this.searchedQuery === this.query && this.text === text;
    this.hits = ranges;
    this.index = same ? Math.min(this.index, ranges.length - 1) : -1;
    this.text = text;
    this.searchedQuery = this.query;
    this.paint(); // Updating matches never reveals one or moves focus/scroll.
  }
  paint() {
    this.count.textContent = `${this.index + 1} / ${this.hits.length}`;
    this.prev.disabled = this.next.disabled = !this.hits.length;
    globalThis.CSS?.highlights?.delete('team-detail-hit');
    globalThis.CSS?.highlights?.delete('team-detail-active');
    if (globalThis.CSS?.highlights && globalThis.Highlight) {
      const all = new Highlight();
      for (const range of this.hits) all.add(range);
      if (this.hits.length) CSS.highlights.set('team-detail-hit', all);
      if (this.index >= 0) CSS.highlights.set('team-detail-active', new Highlight(this.hits[this.index]));
    }
  }
  step(direction) {
    if (!this.refresh() || this.ime.composing || !this.hits.length) return false;
    this.index = this.index < 0 ? (direction > 0 ? 0 : this.hits.length - 1)
      : (this.index + direction + this.hits.length) % this.hits.length;
    const range = this.hits[this.index];
    for (let el = range.startContainer.parentElement; el && el !== this.root; el = el.parentElement) {
      if (el.tagName.toLowerCase() === 'details') el.open = true;
    }
    const region = target(this.pane).region, rect = range.getBoundingClientRect();
    region.scrollTop += rect.top - region.getBoundingClientRect().top - region.clientHeight / 3;
    this.paint();
    return true;
  }
  close(restoreFocus = false) {
    if (this.closed) return;
    this.closed = true;
    const view = target(this.pane);
    this.observer.disconnect();
    this.unbindIme();
    this.ime.reset();
    this.pane.el.removeEventListener('focusout', this.leave);
    this.el.remove();
    globalThis.CSS?.highlights?.delete('team-detail-hit');
    globalThis.CSS?.highlights?.delete('team-detail-active');
    if (restoreFocus && view?.key === this.key) {
      const next = view.region.contains(this.previous) ? this.previous : findFocusTarget(this.focusTarget, this.pane.body) || view.region;
      next.focus({ preventScroll: true });
    }
    this.input.value = '';
    this.query = '';
    this.text = this.searchedQuery = '';
    this.hits = [];
    this.bodyIndex = null;
    this.root = this.content = this.previous = this.focusTarget = null;
    if (active === this) active = null;
    this.pane.detailFind = null;
  }
}
