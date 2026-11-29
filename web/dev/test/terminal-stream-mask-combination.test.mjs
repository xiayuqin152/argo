// Fixed first-package intersections: real transport flow, batching, parser,
// physical edits and presentation masks. Only DOM, transport and timers used
// by the page scheduler are controlled; no browser or external CLI is started.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { harness } from './support/terminal-geometry-harness.mjs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { TermMask } from '../../js/termmask.js';
import { api } from '../../js/api.js';
import { extractText } from '../../js/termexport-model.js';
import { reflowRevision } from '../../vendor/xterm/deferred-reflow.mjs';

const encode = text => new TextEncoder().encode(text);
const parsed = p => new Promise(resolve => p.term.write('', resolve));
const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const hookStart = source.indexOf('    term.onWriteParsed(');
const hookEnd = source.indexOf('    // stream bytes go through', hookStart);
assert.ok(hookStart >= 0 && hookEnd > hookStart);

async function setup(t) {
  const previous = globalThis.window;
  globalThis.window = { loomNative: { presentation: true } };
  t.mock.method(api, 'redactSpans', async lines => ({ spans: lines.map(line => {
    const match = /TOKEN=\S+/u.exec(line);
    return match ? [[match.index + 6, match.index + match[0].length]] : [];
  }) }));
  const h = harness({ terminalFactory: p => ({
    term: new Terminal({ cols: 20, rows: 6, scrollback: 5000, allowProposedApi: true }),
    mask: new TermMask(p),
  }) });
  const p = h.pane();
  new Function('term', 'scrolledUp', 'requestAnimationFrame', 'TermMask', source.slice(hookStart, hookEnd))
    .call(p, p.term, () => false, fn => { const id = Symbol(); h.frames.set(id, fn); return id; }, TermMask);
  p.host.offsetWidth = 200; p.host.offsetHeight = 60;
  h.ready(p, { cols: 20, rows: 6 }); await parsed(p); h.frame(); await parsed(p);
  let received = 0;
  const hidden = on => {
    h.doc.hidden = on; h.doc.visibilityState = on ? 'hidden' : 'visible';
    p.host.offsetWidth = on ? 0 : p.term.cols * 10;
    if (!on) p.flushOutbox();
  };
  const data = async (bytes, { eachByte = true, flush = true } = {}) => {
    for (const part of eachByte ? [...bytes].map(byte => Uint8Array.of(byte)) : [bytes]) {
      received += part.length;
      p.sock.ws.message(part.buffer.slice(part.byteOffset, part.byteOffset + part.byteLength));
      if (flush) { if (h.doc.hidden) h.advance(100); await parsed(p); }
    }
  };
  const text = (value, options) => data(encode(value), options);
  const resize = async cols => {
    p.host.offsetWidth = cols * 10;
    p.resizeScreen(cols, 6); await parsed(p);
  };
  t.after(() => {
    p.dispose(); h.close();
    assert.equal(h.batch.pending, 0); assert.equal(h.batch.size, 0);
    assert.equal(h.timers.size, 0); assert.equal(h.frames.size, 0);
    if (previous === undefined) delete globalThis.window; else globalThis.window = previous;
  });
  return { h, p, data, text, resize, hidden, received: () => received };
}

function covered(mask, y, x) {
  return [...mask.decos].some(d => !d.marker.isDisposed && d.marker.line === y &&
    d.options.buffer === mask.term.buffer.active.type && x >= d.options.x && x < d.options.x + d.options.width);
}

for (const control of ['', '\x1b[@', '\x1b[P']) {
  test(`binary CJK flow keeps grown physical prefix, mask and hidden resume (${control || 'CUP'})`, { timeout: 5000 }, async t => {
    const { h, p, text, data, resize, hidden, received } = await setup(t);
    const prefix = 'TOKEN=abcd1234 abcde', suffix = '总态思怀XYZ';
    await text(prefix + suffix);
    assert.equal(extractText(p.term.buffer.active, p.term.cols), prefix + suffix);
    await resize(10); await resize(40);
    await text('\x1b[1;30H' + control);
    hidden(true);
    const cjk = encode('中');
    await data(cjk.subarray(0, 2)); // decoder prefix is parsed while hidden
    hidden(false);
    await data(cjk.subarray(2)); await text('!');
    assert.equal(extractText(p.term.buffer.active, 40), prefix + ' '.repeat(9) + '中!' + suffix);
    assert.equal(p.term.buffer.active.getLine(1).getCell(0).getChars(), '总');
    assert.equal(p.term.buffer.active.getLine(0).getCell(29).getWidth(), 2);
    assert.ok(Array.from({ length: 8 }, (_, x) => covered(p.mask, 0, x + 6)).every(Boolean));
    // Later tail output normalizes pending rows without a resize event.
    const revision = reflowRevision(p.term.buffer.active);
    await text('\x1b[2;12H?');
    assert.ok(reflowRevision(p.term.buffer.active) > revision);
    assert.equal(extractText(p.term.buffer.active, 40), prefix + ' '.repeat(9) + '中!' + suffix + '?');
    assert.equal(p.mask.reflow, reflowRevision(p.term.buffer.active));
    assert.ok(Array.from({ length: 8 }, (_, x) => covered(p.mask, 0, x + 6)).every(Boolean));
    assert.equal(p.flow.since(), received()); assert.equal(h.batch.pending, 0);
  });
}

for (const alternate of [false, true]) {
  test(`binary hidden redraw keeps CR/EL/CUU and current-buffer masks (${alternate ? 'alternate' : 'normal'})`, { timeout: 5000 }, async t => {
    const { h, p, text, resize, hidden, received } = await setup(t);
    await text('abcdefghijklmnopqr'); await resize(10); await resize(40);
    if (alternate) await text('\x1b[?1049h');
    hidden(true);
    await text('\r\x1b[2K总态思怀\r\nTOKEN=abcd1234');
    assert.ok(Array.from({ length: 8 }, (_, x) => covered(p.mask, 1, x + 6)).every(Boolean));
    // Queue part of a redraw, then reveal before its remaining UTF-8 bytes.
    await text('\r\nTAIL\x1b[A\r\x1b[2K', { flush: false });
    hidden(false); await parsed(p);
    await text('重画\r\nNEXT');
    assert.equal(extractText(p.term.buffer.active, 40), '总态思怀\n重画\nNEXT');
    assert.equal(p.term.buffer.active.type, alternate ? 'alternate' : 'normal');
    assert.equal(p.flow.since(), received()); assert.equal(h.batch.pending, 0);
  });
}
