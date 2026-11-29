import { FitAddon } from '/vendor/xterm/addon-fit.mjs';

// xterm's stock FitAddon reserves 14px for a scrollbar even when the scrollbar
// is painted over the grid. Keep its measurement and rounding rules, but leave
// that width available to terminal columns so a full-width TUI reaches the
// right padding. The scrollbar and overview ruler remain absolutely positioned.
export function proposeOverlayDimensions(term, styleOf = (el) => window.getComputedStyle(el)) {
  if (!term?.element?.parentElement) return;
  const dimensions = term._core?._renderService?.dimensions;
  const cell = dimensions?.css?.cell;
  if (!cell?.width || !cell?.height) return;
  const parent = styleOf(term.element.parentElement);
  const own = styleOf(term.element);
  const height = parseInt(parent.getPropertyValue('height'));
  const width = Math.max(0, parseInt(parent.getPropertyValue('width')));
  const vertical = parseInt(own.getPropertyValue('padding-top')) + parseInt(own.getPropertyValue('padding-bottom'));
  const horizontal = parseInt(own.getPropertyValue('padding-right')) + parseInt(own.getPropertyValue('padding-left'));
  return {
    cols: Math.max(2, Math.floor((width - horizontal) / cell.width)),
    rows: Math.max(1, Math.floor((height - vertical) / cell.height)),
  };
}

export class OverlayScrollbarFitAddon extends FitAddon {
  proposeDimensions() {
    return proposeOverlayDimensions(this._terminal);
  }
}
