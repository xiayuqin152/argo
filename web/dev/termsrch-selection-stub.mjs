// 与 web/dev/test/termsrch-theme.test.mjs 相同的选择服务，仅替代未打开 DOM 的部分。
export function stubSelection(term) {
  term._core._selectionService = {
    selectionStart: undefined, selectionEnd: undefined,
    get hasSelection() { return !!(this.selectionStart && this.selectionEnd); },
    get selectionText() {
      if (!this.hasSelection) return '';
      const [sx, sy] = this.selectionStart, [ex, ey] = this.selectionEnd;
      const buffer = term.buffer.active;
      const text = (y, start, end) => buffer.getLine(y)?.translateToString(true, start, end) || '';
      if (sy === ey) return text(sy, sx, ex);
      const lines = [text(sy, sx)];
      for (let y = sy + 1; y < ey; y++) {
        const value = text(y, 0);
        if (buffer.getLine(y)?.isWrapped) lines[lines.length - 1] += value; else lines.push(value);
      }
      const value = text(ey, 0, ex);
      if (buffer.getLine(ey)?.isWrapped) lines[lines.length - 1] += value; else lines.push(value);
      return lines.join('\n');
    },
    setSelection(x, y, length) {
      const end = x + length;
      this.selectionStart = [x, y];
      this.selectionEnd = [end % term.cols, y + Math.floor(end / term.cols)];
    },
    clearSelection() { this.selectionStart = this.selectionEnd = undefined; },
    reset() { this.clearSelection(); },
  };
}
