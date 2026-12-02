import { FitAddon } from '/vendor/xterm/addon-fit.mjs';

// xterm's stock FitAddon reserves 14px for a scrollbar even when the scrollbar
// is painted over the grid. Keep its measurement and rounding rules, but leave
// that width available to terminal columns so a full-width TUI reaches the
// right padding. The scrollbar and overview ruler remain absolutely positioned.
export function readOverlayPadding(el, styleOf = (node) => window.getComputedStyle(node)) {
  if (!el) return null;
  const own = styleOf(el);
  const top = parseInt(own.getPropertyValue('padding-top')) || 0;
  const bottom = parseInt(own.getPropertyValue('padding-bottom')) || 0;
  const left = parseInt(own.getPropertyValue('padding-left')) || 0;
  const right = parseInt(own.getPropertyValue('padding-right')) || 0;
  return { vertical: top + bottom, horizontal: left + right, left, right };
}

export function proposeOverlayDimensions(term, styleOf = (el) => window.getComputedStyle(el), { rect = null, padding = null } = {}) {
  if (!term?.element?.parentElement) return;
  const dimensions = term._core?._renderService?.dimensions;
  const cell = dimensions?.css?.cell;
  if (!cell?.width || !cell?.height) return;
  let height, width;
  if (rect && Number.isFinite(rect.width) && Number.isFinite(rect.height)) {
    height = Math.trunc(rect.height);
    width = Math.max(0, Math.trunc(rect.width));
  } else {
    const parent = styleOf(term.element.parentElement);
    height = parseInt(parent.getPropertyValue('height'));
    width = Math.max(0, parseInt(parent.getPropertyValue('width')));
  }
  let vertical, horizontal;
  if (padding && Number.isFinite(padding.vertical) && Number.isFinite(padding.horizontal)) {
    vertical = padding.vertical;
    horizontal = padding.horizontal;
  } else {
    const own = styleOf(term.element);
    vertical = parseInt(own.getPropertyValue('padding-top')) + parseInt(own.getPropertyValue('padding-bottom'));
    horizontal = parseInt(own.getPropertyValue('padding-right')) + parseInt(own.getPropertyValue('padding-left'));
  }
  return {
    cols: Math.max(2, Math.floor((width - horizontal) / cell.width)),
    rows: Math.max(1, Math.floor((height - vertical) / cell.height)),
  };
}

export class OverlayScrollbarFitAddon extends FitAddon {
  setMeasuredRect(rect) {
    this._measuredRect = rect && rect.width > 0 && rect.height > 0 ? { width: rect.width, height: rect.height } : null;
  }
  clearPaddingCache() {
    this._paddingCache = null;
  }
  padding() {
    if (!this._paddingCache && this._terminal?.element) {
      this._paddingCache = readOverlayPadding(this._terminal.element);
    }
    return this._paddingCache;
  }
  proposeDimensions() {
    const pad = this._measuredRect ? this.padding() : null;
    return proposeOverlayDimensions(this._terminal, undefined, { rect: this._measuredRect || null, padding: pad });
  }
}
