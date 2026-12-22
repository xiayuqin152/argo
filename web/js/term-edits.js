// Fold a read-only prefix above the live CLI. PTY bytes, cursor coordinates,
// input, scrollback, search and selection remain owned by xterm.
import { h, bus } from './util.js';
import { app } from './state.js';
import { presenting } from './termmask-model.js';
import { compactHistory, scanEdits, patchBody, patchHeader } from './term-edits-model.js';

function concealed(line, cell) {
  for (let x = 0; x < line.length; x++) if (line.getCell(x, cell).isInvisible()) return true;
  return false;
}

function color(palette, rgb, index, fallback) {
  if (rgb) return '#' + index.toString(16).padStart(6, '0');
  return index < 0 ? fallback : palette.ansi[index].css;
}

// Group adjacent equal attributes. Copying xterm's DOM would lose colors
// under WebGL, and would not work for rows pulled in from scrollback.
function historyRow(term, y) {
  const b = term.buffer.active, line = b.getLine(y), cell = b.getNullCell();
  const el = h('div', { dataset: { historyRow: y } });
  const colors = term._core._themeService.colors;
  let fg, bg, span, text = '';
  for (let x = 0; x < line.length; x++) {
    line.getCell(x, cell);
    if (cell.isInvisible()) return h('div', '••••');
    if (!cell.getWidth()) continue;
    if (fg !== cell.fg || bg !== cell.bg) {
      if (span) span.textContent = text;
      fg = cell.fg;
      bg = cell.bg;
      text = '';
      const bold = cell.isBold();
      let index = cell.getFgColor();
      if (bold && term.options.drawBoldTextInBrightColors && cell.isFgPalette() && index < 8) index += 8;
      let ink = color(colors, cell.isFgRGB(), index, colors.foreground.css);
      let fill = color(colors, cell.isBgRGB(), cell.getBgColor(), colors.background.css);
      if (cell.isInverse()) [ink, fill] = [fill, ink];
      span = h('span', { style: {
        color: ink, backgroundColor: fill, fontWeight: bold ? term.options.fontWeightBold : '',
        fontStyle: cell.isItalic() ? 'italic' : '', opacity: cell.isDim() ? '.55' : '',
        textDecoration: [cell.isUnderline() && 'underline', cell.isStrikethrough() && 'line-through'].filter(Boolean).join(' '),
      } });
      el.append(span);
    }
    text += cell.getChars() || ' ';
  }
  if (span) span.textContent = text.trimEnd();
  return el;
}

export class TerminalEdits {
  constructor(pane) { this.pane = pane; this.expanded = new WeakMap(); }
  activate(term) {
    this.term = term;
    this.off = [
      term.onRender(range => this.schedule(range)),
      term.onResize(() => this.reset()),
      term.onScroll(() => { if (term.buffer.active.viewportY !== term.buffer.active.baseY) this.clear(); }),
      term.onSelectionChange(() => this.refresh()),
      term.buffer.onBufferChange(() => this.reset()),
    ];
    this.offSettings = bus.on('settings', () => this.refresh());
    this.offTheme = bus.on('term-scheme', () => this.refresh());
    this.native = e => { if (e.detail?.type === 'presentation') this.refresh(); };
    window.addEventListener('loom:native', this.native);
    this.schedule();
  }
  dispose() {
    this.reset();
    for (const item of this.off) item.dispose();
    this.offSettings();
    this.offTheme();
    window.removeEventListener('loom:native', this.native);
    this.pane.edits = null;
  }
  clear() {
    this.view?.remove();
    this.view = null;
    this.stamp = '';
  }
  reset() {
    this.clear();
    this.checkpoint?.marker.dispose();
    this.checkpoint = null;
  }
  refresh() { this.clear(); this.schedule(); }
  schedule(range) {
    const { pane, term } = this;
    const engine = pane.agent?.engine || pane.info?.unmanaged?.engine;
    const b = term.buffer.active;
    if ((engine !== 'codex' && engine !== 'claude') || !app.settings.termFoldEdits
        || b.type !== 'normal' || b.viewportY !== b.baseY || term.options.screenReaderMode
        || presenting() || term.hasSelection() || !pane.isOnScreen() || pane.el.querySelector('.term-search')) {
      if (this.view) this.clear();
      return;
    }
    const stamp = [engine, pane.parsedVersion, b.baseY, b.cursorY, term.cols, term.rows].join(':');
    if (stamp === this.stamp) return;
    this.stamp = stamp;
    // A spinner or keystroke below the last patch usually repaints only
    // one or two rows. Never rebuild a prefix for such an update.
    if (range && this.top === b.baseY && b.cursorY === this.cursor && range.start >= this.height) {
      let candidate = false;
      for (let y = Math.max(0, range.start - 1); y <= range.end && y < b.cursorY; y++) {
        const line = b.getLine(b.baseY + y);
        const text = line.translateToString(true, 0, 32);
        if (line.isWrapped || patchBody(text) || patchHeader(text)) { candidate = true; break; }
      }
      if (!candidate) return;
    }
    this.draw(b, engine);
  }
  // Only lines above baseY are immutable. Mark the last one so xterm's
  // scrollback trimming moves the checkpoint along with the file header.
  beforeViewport(b, engine, read) {
    const top = b.baseY, last = this.checkpoint;
    let start = 0, active = null;
    if (last && last.engine === engine && !last.marker.isDisposed && last.marker.line < top) {
      start = last.marker.line + 1;
      const y = start - last.distance;
      if (last.active && y >= 0) active = { ...last.active, start: y };
      if (start === top) return active;
    }
    last?.marker.dispose();
    this.checkpoint = null;
    let first = top;
    while (first > start) {
      const line = b.getLine(first);
      if (!line.isWrapped && !patchBody(line.translateToString(true, 0, 40))) break;
      first--;
    }
    if (first === top) return null;
    const tail = scanEdits(engine, first, top, read, first === start ? active : null).active;
    const marker = this.term.registerMarker(-b.cursorY - 1);
    this.checkpoint = { engine, marker, active: tail, distance: top - (tail?.start ?? top) };
    return tail;
  }
  draw(b, engine) {
    const { term, pane } = this;
    const top = b.baseY, end = top + b.cursorY;
    this.top = top;
    this.cursor = b.cursorY;
    this.height = 0;
    const read = y => {
      const line = b.getLine(y);
      return { text: line.translateToString(true), wrapped: line.isWrapped };
    };
    const prior = top && end > top ? this.beforeViewport(b, engine, read) : null;
    const { edits } = scanEdits(engine, top, end, read, prior);
    if (!edits.length) { this.view?.remove(); this.view = null; return; }
    // Earlier patches may fit in the space freed by a fold. Parse just
    // those rows, without scanning the visible edit a second time.
    const before = Math.min(top, edits[0].start);
    if (before) edits.unshift(...scanEdits(engine, Math.max(0, before - term.rows), before, read).edits);
    const cell = b.getNullCell(), opened = new Set();
    for (const edit of edits) {
      const header = b.getLine(edit.start);
      for (let i = edit.start; i === edit.start || (i < edit.end && b.getLine(i).isWrapped); i++) {
        if (concealed(b.getLine(i), cell)) { edit.name = '••••'; edit.stats = ''; break; }
      }
      if (edit.start >= top && this.expanded.get(header._line) === edit.name) opened.add(edit.start);
    }
    const layout = compactHistory(edits, top, opened);
    this.height = layout.height;
    const screen = term.element.querySelector('.xterm-screen');
    const dimensions = term._core._renderService.dimensions.css.cell;
    const area = screen.getBoundingClientRect(), host = pane.host.getBoundingClientRect();
    const style = {
      left: area.left - host.left + 'px', top: area.top - host.top + 'px', width: area.width + 'px',
      '--row-height': dimensions.height + 'px', '--history-height': layout.height * dimensions.height + 'px',
      fontFamily: term.options.fontFamily, fontSize: term.options.fontSize + 'px', fontWeight: term.options.fontWeight,
      color: term.options.theme.foreground, backgroundColor: term.options.theme.background,
    };
    const lines = layout.lines.map(line => {
      if (typeof line === 'number') return historyRow(term, line);
      const y = line.start, key = b.getLine(y)._line;
      const open = opened.has(line.start);
      const toggle = () => {
        // A patch taller than the viewport opens at its original header in
        // scrollback, so its first lines and every following line are reachable.
        if (y < b.baseY) term.scrollToLine(y);
        else {
          if (open) this.expanded.delete(key); else this.expanded.set(key, line.name);
          this.refresh();
        }
        term.focus();
      };
      return h('button', { type: 'button', title: line.name, 'aria-expanded': String(open),
        'aria-label': (open ? '收起改动 ' : '展开改动 ') + line.name + ' ' + line.stats, onclick: toggle },
      h('span', (open ? '▾  ' : '▸  ') + line.name), h('strong', line.stats));
    });
    const view = h('div.term-edits', { class: opened.size ? 'is-expanded' : '', style, onwheel: ev => {
      if (!ev.deltaY || ev.ctrlKey) return;
      ev.preventDefault();
      term.scrollLines(Math.sign(ev.deltaY) * Math.max(1, Math.round(Math.abs(ev.deltaY) / dimensions.height)));
    } }, ...lines);
    if (this.view) this.view.replaceWith(view);
    else pane.host.append(view);
    this.view = view;
  }
}
