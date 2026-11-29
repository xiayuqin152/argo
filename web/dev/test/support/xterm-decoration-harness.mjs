// The pinned xterm parser/markers/decoration renderer, with only its DOM and
// frame scheduler replaced. No browser, daemon, shell, or external dependency.
import fs from 'node:fs';
import { fileURLToPath, pathToFileURL } from 'node:url';

const bundle = fileURLToPath(new URL('../../../vendor/xterm/xterm.mjs', import.meta.url));
export async function loadDecorationXterm(file = bundle) {
  // A data URL has no relative module base; retain the bundle's local import.
  const source = fs.readFileSync(file, 'utf8').replace("from './deferred-reflow.mjs'",
    `from ${JSON.stringify(new URL('./deferred-reflow.mjs', pathToFileURL(file)).href)}`);
  // Gt is DecorationRenderer in our pinned xterm 6.0.0 bundle. Export it only
  // in this in-memory test module, leaving the shipped API unchanged.
  return import('data:text/javascript;base64,' + Buffer.from(source + '\nexport { Gt as DecorationRenderer };\n').toString('base64'));
}

const event = () => {
  const listeners = new Set();
  const subscribe = fn => { listeners.add(fn); return { dispose: () => listeners.delete(fn) }; };
  subscribe.fire = (...args) => { for (const fn of listeners) fn(...args); };
  return subscribe;
};

export function decorationHarness(DecorationRenderer, term) {
  const stats = { styleWrites: 0, hiddenWrites: 0, renders: 0, hiddenRenders: 0, created: 0 };
  const document = {
    createElement() {
      stats.created++;
      const classes = new Set();
      const element = {
        children: [], parent: null, dataset: {},
        classList: {
          add: (...names) => names.forEach(name => classes.add(name)),
          toggle: (name, on) => { if (on) classes.add(name); else classes.delete(name); },
        },
        style: new Proxy({}, { set(obj, key, value) {
          stats.styleWrites++;
          if (key === 'display' && value === 'none') stats.hiddenWrites++;
          obj[key] = value; return true;
        } }),
        appendChild(child) { child.parent = this; this.children.push(child); return child; },
        remove() { if (this.parent) this.parent.children.splice(this.parent.children.indexOf(this), 1); this.parent = null; },
      };
      return element;
    },
  };
  const frames = [];
  const renderService = {
    dimensions: { css: { cell: { width: 9, height: 18 } } },
    onRenderedViewportChange: event(), onDimensionsChange: event(),
    addRefreshCallback: fn => frames.push(fn),
  };
  const oldDocument = globalThis.document;
  globalThis.document = document;
  let renderer;
  const screen = document.createElement('div');
  try {
    renderer = new DecorationRenderer(screen, term._core._bufferService,
      { mainDocument: document, onDprChange: event() }, term._core._decorationService, renderService);
  } finally {
    if (oldDocument === undefined) delete globalThis.document; else globalThis.document = oldDocument;
  }
  return {
    renderer, screen, stats, renderService,
    flush() { for (const fn of frames.splice(0)) fn(); },
    refresh() { renderService.onRenderedViewportChange.fire(); },
    resetStats() { for (const key of Object.keys(stats)) stats[key] = 0; },
    decorate(row, options = {}) {
      const b = term.buffer.active;
      const marker = term.registerMarker(row - b.baseY - b.cursorY);
      const decoration = term.registerDecoration({ marker, ...options });
      const off = decoration.onRender(el => {
        stats.renders++;
        if (el.style.display === 'none') stats.hiddenRenders++;
      });
      return { marker, decoration, dispose() { off.dispose(); decoration.dispose(); marker.dispose(); } };
    },
    dispose() { frames.length = 0; renderer.dispose(); },
  };
}

export const write = (term, text) => new Promise(resolve => term.write(text, resolve));

export async function terminalFixture(xterm, { cols = 80, logicalLines = 5000, long = false } = {}) {
  const term = new xterm.Terminal({ allowProposedApi: true, cols, rows: 24, scrollback: 5000 });
  const output = Array.from({ length: logicalLines }, (_, i) =>
    `${String(i).padStart(4, '0')} ${long && i % 10 === 0 ? 'long-output-'.repeat(60) : 'terminal output'}`).join('\r\n');
  await write(term, output);
  const harness = decorationHarness(xterm.DecorationRenderer, term);
  const marks = [];
  // 1,000 is also the single-terminal search highlight limit. Use the real
  // public marker/decoration API over retained lines, including soft wraps.
  const b = term.buffer.active;
  for (let row = 0; row < b.length; row += 5) marks.push(harness.decorate(row));
  harness.flush();
  return {
    term, harness, marks, output,
    dispose() { for (const mark of marks) mark.dispose(); harness.dispose(); term.dispose(); },
  };
}
