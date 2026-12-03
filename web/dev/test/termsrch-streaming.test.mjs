import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { SearchAddon } from '../../js/termsrch-addon.js';
import { SearchBufferReader, readSearchBuffer } from '../../js/termsrch-reader.js';
import { SearchCancelled } from '../../js/termsrch-client.js';
import { SearchBarState } from '../../js/termsrch-model.js';
import { NodeSearchWorker } from '../termsrch-worker-node.mjs';
import { stubSelection } from '../termsrch-selection-stub.mjs';

const WEB = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const options = { incremental: true, decorations: { matchBackground: '#ff0', activeMatchBackground: '#f00' } };
const write = (term, text) => new Promise((resolve) => term.write(text, resolve));

test('SearchAddon throttles refreshTimer so continuous 50ms streaming still refreshes matches instead of starving', { timeout: 5000 }, async (t) => {
  const term = new Terminal({ allowProposedApi: true, cols: 40, rows: 6, scrollback: 200 });
  stubSelection(term);
  const workers = [];
  const addon = new SearchAddon({
    workerFactory: () => { const w = new NodeSearchWorker(); workers.push(w); return w; },
  });
  term.loadAddon(addon);
  t.after(async () => {
    term.dispose();
    await Promise.all(workers.map((w) => w.exited));
    assert.ok(workers.every((w) => w.terminated && Number.isInteger(w.exitCode)));
  });

  await write(term, 'initial needle\r\n');
  assert.equal(await addon.findNext('needle', options), true);
  assert.equal(addon._resultTracker.searchResults.length, 1);

  const updates = [];
  const off = addon.onDidChangeResults((res) => updates.push(res));
  t.after(() => off.dispose());

  // Stream a new line every 50ms for 450ms (never pausing 200ms!).
  // Old debounce logic cleared refreshTimer on every write and starved forever.
  for (let i = 0; i < 9; i++) {
    await write(term, i === 1 ? 'stream needle hit\r\n' : `stream line ${i}\r\n`);
    await new Promise((r) => setTimeout(r, 50));
  }

  assert.ok(updates.length >= 1, `expected >= 1 throttled refresh during continuous 50ms stream, got ${updates.length}`);
  assert.ok(updates.some((u) => u.resultCount >= 2), `expected updated match count >= 2, got ${JSON.stringify(updates)}`);
});

test('SearchBufferReader caps ops at 512 and falls back cleanly to a full snapshot', async (t) => {
  const term = new Terminal({ allowProposedApi: true, cols: 20, rows: 4, scrollback: 10 });
  stubSelection(term);
  t.after(() => term.dispose());
  await write(term, Array.from({ length: 14 }, (_, i) => `seed-${i}`).join('\r\n'));

  const reader = new SearchBufferReader(term, () => {});
  t.after(() => reader.dispose());
  reader.read(true);
  assert.equal(reader.full, false);
  assert.equal(reader.ops.length, 0);

  // Write > 512 lines without calling read(), pushing > 512 trim ops while hidden.
  await write(term, '\r\n' + Array.from({ length: 600 }, (_, i) => `burst-${i}`).join('\r\n'));
  assert.equal(reader.full, true, 'ops overflow (>512) resets reader to full-snapshot mode');
  assert.equal(reader.ops.length, 0, 'ops array is cleared on reset and does not leak');
  assert.equal(reader.rows.size, 0, 'cached rows cleared on reset');

  // Additional output while full=true does not accumulate ops.
  await write(term, '\r\nafter-overflow');
  assert.equal(reader.ops.length, 0);
  assert.equal(reader.full, true);

  // Next read(false) produces a clean full snapshot matching readSearchBuffer(term) exactly.
  const out = reader.read(false);
  assert.ok(out.snapshot, 'next read emits full snapshot after ops-cap reset');
  assert.deepEqual(out.snapshot, readSearchBuffer(term));
  assert.equal(reader.full, false);
});

function loadSearchBar() {
  const noop = () => {};
  class Element {
    constructor(tag) {
      this.tag = tag;
      this.children = [];
      this.attrs = {};
      this.listeners = new Map();
      this.textContent = '';
      this.value = '';
      this.hidden = false;
      this.classes = new Set();
      this.classList = {
        add: (...xs) => xs.forEach((x) => this.classes.add(x)),
        remove: (...xs) => xs.forEach((x) => this.classes.delete(x)),
        toggle: (x, on) => (on ? this.classes.add(x) : this.classes.delete(x)),
      };
    }
    append(...xs) { this.children.push(...xs.filter(Boolean)); }
    remove() { this.removed = true; }
    focus() {}
    select() {}
    setAttribute(k, v) { this.attrs[k] = String(v); }
    addEventListener(type, fn) {
      if (!this.listeners.has(type)) this.listeners.set(type, new Set());
      this.listeners.get(type).add(fn);
    }
    removeEventListener(type, fn) { this.listeners.get(type)?.delete(fn); }
    dispatchEvent(e) { for (const fn of this.listeners.get(e.type) || []) fn(e); }
  }
  function h(spec, attrs, ...children) {
    const el = new Element(spec);
    if (attrs && typeof attrs === 'object' && !(attrs instanceof Element)) {
      for (const [k, v] of Object.entries(attrs)) {
        if (k === 'hidden') el.hidden = !!v;
        else el[k] = v;
      }
    } else if (attrs) children.unshift(attrs);
    el.append(...children);
    return el;
  }
  const source = fs.readFileSync(path.join(WEB, 'js/termsrch.js'), 'utf8');
  const start = source.indexOf('function optionButton(');
  const end = source.indexOf('// ---------- workspace-wide search');
  assert.ok(start >= 0 && end > start);
  const context = vm.createContext({
    console, setTimeout, clearTimeout, SearchBarState, h, icon: noop,
    bus: { on: () => noop },
    currentScheme: () => 'dark',
    searchDecorations: () => options.decorations,
    createImeGuard: () => ({ ownsKeyDown: () => false, reset: noop }),
    bindImeGuard: () => noop,
  });
  vm.runInContext(
    `let bar = null;\n${source.slice(start, end).replaceAll('export function ', 'function ')}\nthis.openTerminalSearch = openTerminalSearch; this.closeTerminalSearch = closeTerminalSearch;`,
    context,
  );
  return { context, Element, noop };
}

test('TerminalSearchBar recovers from SearchCancelled during streaming output instead of staying stuck on 无匹配', { timeout: 10000 }, async (t) => {
  const { context, Element, noop } = loadSearchBar();
  const waitResults = (addon, predicate = () => true, timeout = 3000) => new Promise((resolve, reject) => {
    const timer = setTimeout(() => { off.dispose(); reject(new Error('timed out waiting for search results')); }, timeout);
    const off = addon.onDidChangeResults((res) => {
      if (!predicate(res)) return;
      clearTimeout(timer);
      off.dispose();
      resolve(res);
    });
  });

  // Case 1: real SearchAddon cancelled mid-query by streaming output recovers while streaming continues.
  {
    const term = new Terminal({ allowProposedApi: true, cols: 40, rows: 6, scrollback: 200 });
    stubSelection(term);
    const workers = [];
    const addon = new SearchAddon({
      workerFactory: () => { const w = new NodeSearchWorker(); workers.push(w); return w; },
    });
    term.loadAddon(addon);
    const pane = { term, searchAddon: addon, el: new Element('div'), ensureOpen: noop, searchBarLast: '' };
    t.after(async () => {
      context.closeTerminalSearch(pane);
      term.dispose();
      await Promise.all(workers.map((w) => w.exited));
    });

    await write(term, 'alpha needle\r\nbeta needle\r\n');
    // Warm up the search worker once so cold module-import latency does not dominate 50ms streaming.
    assert.equal(await addon.findNext('alpha', options), true);
    addon.clearDecorations();

    context.openTerminalSearch(pane);
    const bar = pane.searchUI;
    const recovered = waitResults(addon, (res) => res.resultCount === 2);
    bar.input.value = 'needle';
    bar.input.dispatchEvent({ type: 'input', isComposing: false });
    // Immediately write streaming output to cancel the in-flight initial search with SearchCancelled.
    await write(term, 'gamma streaming line\r\n');
    // Keep streaming faster than 200ms while recovery runs.
    for (let i = 0; i < 6; i++) {
      await new Promise((r) => setTimeout(r, 50));
      await write(term, `tick ${i}\r\n`);
    }
    await recovered;
    assert.equal(bar.state.count, 2, 'bar recovers from SearchCancelled and displays live match count');
    assert.notEqual(bar.count.textContent, '无匹配');
    assert.equal(bar.allBtn.hidden, true);
  }

  // Case 2: addon rejecting with SearchCancelled without its own refreshTimer retries via bar.retryTimer and clears on close.
  {
    const listeners = new Set();
    let calls = 0;
    const fakeAddon = {
      onDidChangeResults(fn) { listeners.add(fn); return { dispose: () => listeners.delete(fn) }; },
      onSearchError() { return { dispose: noop }; },
      clearDecorations: noop,
      async findNext() {
        calls++;
        if (calls === 1) throw new SearchCancelled();
        for (const fn of listeners) fn({ resultIndex: 0, resultCount: 3 });
        return true;
      },
      async findPrevious() { return this.findNext(); },
    };
    const fakeTerm = { hasSelection: () => false, getSelectionPosition: () => null, clearSelection: noop };
    const pane = { term: fakeTerm, searchAddon: fakeAddon, el: new Element('div'), ensureOpen: noop, searchBarLast: '' };
    t.after(() => context.closeTerminalSearch(pane));

    context.openTerminalSearch(pane);
    const bar = pane.searchUI;
    const done = waitResults(fakeAddon, (res) => res.resultCount === 3);
    bar.input.value = 'panic';
    bar.input.dispatchEvent({ type: 'input', isComposing: false });
    await done;
    assert.equal(calls, 2, 'SearchCancelled triggered scheduled retry');
    assert.equal(bar.count.textContent, '1/3', 'bar recovered from 无匹配 to 1/3');
    assert.equal(bar.retryTimer, 0);

    // Closing while a retry timer is armed cancels it cleanly.
    calls = 0;
    bar.input.value = 'again';
    bar.input.dispatchEvent({ type: 'input', isComposing: false });
    await Promise.resolve();
    await Promise.resolve();
    context.closeTerminalSearch(pane);
    assert.equal(bar.retryTimer, 0, 'close() clears pending retryTimer');
    await new Promise((r) => setTimeout(r, 250));
    assert.equal(calls, 1, 'cancelled retryTimer does not fire after close');
  }
});
