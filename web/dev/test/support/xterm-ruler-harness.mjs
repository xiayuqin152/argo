import fs from 'node:fs';
import { Terminal } from '../../../vendor/xterm/xterm.mjs';

const url = new URL('../../../vendor/xterm/xterm.mjs', import.meta.url);
const source = fs.readFileSync(url, 'utf8').replace("from './deferred-reflow.mjs'",
  `from ${JSON.stringify(new URL('./deferred-reflow.mjs', url).href)}`);
const { OverviewRulerRenderer } = await import('data:text/javascript;base64,' +
  Buffer.from(source + '\nexport { bt as OverviewRulerRenderer };\n').toString('base64'));

function event() {
  const listeners = new Set();
  const subscribe = callback => { listeners.add(callback); return { dispose: () => listeners.delete(callback) }; };
  subscribe.fire = (...args) => { for (const callback of listeners) callback(...args); };
  subscribe.size = () => listeners.size;
  return subscribe;
}

export const write = (term, text) => new Promise(resolve => term.write(text, resolve));

export async function rulerFixture({ history = 100, rows = 24, scrollback = history, stride = 5, measureOptions = false } = {}) {
  const term = new Terminal({ allowProposedApi: true, cols: 40, rows, scrollback, overviewRuler: { width: 14 } });
  await write(term, Array.from({ length: history }, (_, index) => `row ${index}`).join('\r\n'));
  const frames = new Map(), stats = { zoneVisits: 0, clears: 0, rects: 0, heightReads: 0,
    optionReads: 0, colorReads: 0, positionReads: 0, collectionReads: 0 };
  let sequence = 0, height = rows * 18;
  const drawing = [];
  const context = {
    fillStyle: '', lineWidth: 0,
    clearRect() { stats.clears++; drawing.length = 0; },
    fillRect(...coordinates) { stats.rects++; drawing.push([this.fillStyle, ...coordinates]); },
  };
  const canvas = { style: {}, classList: { add() {} }, width: 0, height: 0, getContext: () => context, remove() {} };
  const render = { onRenderedViewportChange: event(), onRender: event() };
  const theme = { colors: { overviewRulerBorder: { css: '#333333' } }, onChangeColors: event() };
  const browser = { dpr: 1, onDprChange: event(), mainDocument: { createElement: () => canvas },
    window: { requestAnimationFrame(callback) { const id = ++sequence; frames.set(id, callback); return id; },
      cancelAnimationFrame(id) { frames.delete(id); } } };
  const screen = { get clientHeight() { stats.heightReads++; return height; } };
  const viewport = { parentElement: { insertBefore() {} } };
  const renderer = new OverviewRulerRenderer(viewport, screen, term._core._bufferService,
    term._core._decorationService, render, term._core.optionsService, theme, browser);
  if (measureOptions) {
    const service = term._core._decorationService;
    const descriptor = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(service), 'decorations');
    Object.defineProperty(service, 'decorations', { get() { stats.collectionReads++; return descriptor.get.call(this); } });
  }
  const addDecoration = renderer._colorZoneStore.addDecoration.bind(renderer._colorZoneStore);
  renderer._colorZoneStore.addDecoration = decoration => { stats.zoneVisits++; return addDecoration(decoration); };
  const marks = [];
  const add = (row, color = '#ff0000') => {
    const buffer = term.buffer.active;
    const marker = term.registerMarker(row - buffer.baseY - buffer.cursorY);
    let ruler = { color, position: 'full' };
    const options = { marker, overviewRulerOptions: ruler };
    if (measureOptions) {
      let currentColor = color, position = 'full';
      Object.defineProperties(ruler, {
        color: { enumerable: true, configurable: true,
          get() { stats.colorReads++; return currentColor; }, set(value) { currentColor = value; } },
        position: { enumerable: true, configurable: true,
          get() { stats.positionReads++; return position; }, set(value) { position = value; } },
      });
      Object.defineProperty(options, 'overviewRulerOptions', { enumerable: true, configurable: true,
        get() { stats.optionReads++; return ruler; }, set(value) { ruler = value; } });
    }
    const decoration = term.registerDecoration(options);
    const mark = { marker, decoration, dispose() { decoration.dispose(); marker.dispose(); } };
    marks.push(mark);
    return mark;
  };
  for (let row = 0; row < term.buffer.active.length; row += stride) add(row);
  const flush = () => { for (const [id, callback] of [...frames]) { frames.delete(id); callback(); } };
  render.onRender.fire(); flush();
  return {
    term, renderer, stats, canvas, render, theme, browser, marks, add, flush, frames,
    height(value) { height = value; },
    resetStats() { for (const key of Object.keys(stats)) stats[key] = 0; },
    snapshot: () => JSON.stringify(drawing),
    scroll(row) { term.scrollToLine(row); render.onRenderedViewportChange.fire(); render.onRender.fire(); flush(); },
    refresh() { render.onRenderedViewportChange.fire(); render.onRender.fire(); flush(); },
    dispose() { for (const mark of marks) mark.dispose(); renderer.dispose(); frames.clear(); term.dispose(); },
  };
}
