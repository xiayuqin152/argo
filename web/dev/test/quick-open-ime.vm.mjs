// Quick Open and the real modal IME guard share one event dispatch. The DOM
// facade provides propagation only; product handlers and ranking run unchanged.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './support/quick-open-dom.mjs';

const web = fileURLToPath(new URL('../../js/', import.meta.url));
const settle = () => new Promise((resolve) => setTimeout(resolve, 0));

async function page() {
  const dom = createDOM();
  const opened = [];
  const app = { ws: { id: 'w1', projectId: 'p1' }, wsId: 'w1', ui: { ctx: 'root:/repo' } };
  const context = vm.createContext({ ...dom, console, navigator: { platform: 'MacIntel' },
    localStorage: dom.storage, sessionStorage: dom.storage, AbortController,
    setTimeout, clearTimeout, requestAnimationFrame: (fn) => setTimeout(fn, 0),
    innerWidth: 1200, innerHeight: 900, URL, URLSearchParams,
  });
  const noop = () => {};
  const stub = {
    'clis.js': { cliIcon: () => null }, 'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: noop }, 'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    'time-text.js': Object.fromEntries(['whenText', 'relText', 'waitText', 'fullText', 'overnight'].map((k) => [k, String])),
    'state.js': { app },
    'host-client.js': {
      activeHostID: () => 'self',
      pageHostID: () => 'self',
      isHostID: (v) => typeof v === 'string' && /^[A-Za-z0-9_-]{1,64}$/.test(v),
      hostOf: (v) => (typeof v === 'string' ? v : v?.hostID),
    },
    'api.js': { api: {}, apiFor: () => ({ fileQuickList: async () => ({ data: { items: [
      { path: '/repo/中文.txt' }, { path: '/repo/a.txt' }, { path: '/repo/b.txt' },
    ] } }) }), failureDetails: () => [] },
    'toast-log.js': { createToastLog: () => ({ add: noop, list: () => [], take: noop, update: noop }) },
    'error-detail.js': { errorView: noop, showError: noop }, 'error-model.js': { copyText: String },
    'disk-banner-model.js': { isDiskCode: () => false },
    'draft.js': { trackFields: () => ({ dirty: () => false, changes: () => [] }), drafted: () => null, keepDraft: noop, dropDraft: noop },
    'bridge.js': { inNativeShell: () => false, shellHas: () => false, post: noop, SHELL_CAP: {} },
    'commands.js': { shortcutOf: () => '' },
    'contexts.js': { contextRoots: () => ['/repo'] },
    'file-view.js': { openFileView: (file) => opened.push(file) }, 'file-api-error.js': { fileApiErrorMessage: String },
  };
  const modules = new Map();
  function moduleFor(file) {
    if (modules.has(file)) return modules.get(file);
    let module;
    const rel = path.relative(web, file);
    if (Object.hasOwn(stub, rel)) {
      const values = stub[rel];
      module = new vm.SyntheticModule(Object.keys(values), function () {
        for (const [key, value] of Object.entries(values)) this.setExport(key, value);
      }, { context, identifier: file });
    } else module = new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file });
    modules.set(file, module);
    return module;
  }
  const entry = new vm.SourceTextModule(`
    import * as util from './util.js';
    import * as ui from './ui.js';
    import * as quick from './quick-open.js';
    export { util, ui, quick };
  `, { context, identifier: path.join(web, '__quick_open_ime_fixture__.js') });
  await entry.link((specifier, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), specifier)));
  await entry.evaluate();
  return { ...dom, ...entry.namespace, opened };
}

async function open(p) {
  assert.equal(p.quick.openQuickOpen(), true);
  await settle();
  const input = p.document.activeElement;
  assert.equal(input.getAttribute('aria-label'), '快速打开文件');
  assert.equal(p.document.querySelectorAll('.qo-row').length, 3);
  return input;
}

const enter = (p, input, init = {}) => p.dispatch(input, 'keydown', { key: 'Enter', code: 'Enter', keyCode: 13, ...init });

test('Quick Open ignores the WebKit IME confirmation redispatch, then selects once', async (t) => {
  const p = await page();
  const input = await open(p);
  p.dispatch(input, 'compositionstart');
  input.value = '中文';
  p.dispatch(input, 'input', { isComposing: true });
  assert.equal(p.document.querySelectorAll('.qo-row').length, 1);
  const marked = enter(p, input, { keyCode: 229, isComposing: true });
  assert.equal(marked.defaultPrevented, false, 'the marked Enter keeps native candidate selection');
  assert.equal(p.opened.length, 0);
  assert.equal(p.ui.dialogOpen(), true);
  p.dispatch(input, 'compositionend');
  const replay = enter(p, input);
  t.diagnostic(JSON.stringify({ replayPrevented: replay.defaultPrevented, opened: p.opened, dialogStillOpen: p.ui.dialogOpen() }));
  assert.equal(replay.defaultPrevented, true, 'the real modal IME guard consumed the redispatch');
  assert.equal(p.opened.length, 0, 'the consumed redispatch does not select a file');
  assert.equal(p.ui.dialogOpen(), true, 'the consumed redispatch does not close Quick Open');
  enter(p, input);
  assert.equal(p.opened.length, 1, 'the next deliberate Enter selects exactly once');
  assert.equal(p.opened[0].path, '/repo/中文.txt');
  assert.equal(p.ui.dialogOpen(), false);
});

test('Quick Open leaves an already-consumed Enter untouched', async () => {
  const p = await page();
  const input = await open(p);
  enter(p, input, { defaultPrevented: true });
  assert.equal(p.opened.length, 0);
  assert.equal(p.ui.dialogOpen(), true);
  enter(p, input);
  assert.equal(p.opened.length, 1);
  assert.equal(p.ui.dialogOpen(), false);
});

test('Quick Open respects tracked composition when candidate Enter has no IME flags', async () => {
  const p = await page();
  const input = await open(p);
  p.dispatch(input, 'compositionstart');
  input.value = '中文';
  p.dispatch(input, 'input', { isComposing: true });
  const confirm = enter(p, input, { isComposing: false });
  assert.equal(confirm.defaultPrevented, false, 'native candidate confirmation keeps its default');
  assert.deepEqual(p.opened, [], 'the local picker cannot act on a key owned by the modal');
  assert.equal(p.ui.dialogOpen(), true);
  assert.equal(p.document.activeElement === input, true);
  assert.equal(input.value, '中文');
  p.dispatch(input, 'compositionend', { data: '中文' });
  assert.equal(enter(p, input).defaultPrevented, true, 'confirmation replay is consumed');
  assert.deepEqual(p.opened, []);
  enter(p, input);
  assert.deepEqual(p.opened.map(file => file.path), ['/repo/中文.txt']);
  assert.equal(p.ui.dialogOpen(), false);
});

test('Quick Open keeps ordinary Enter and arrow navigation', async () => {
  const p = await page();
  const input = await open(p);
  const down = p.dispatch(input, 'keydown', { key: 'ArrowDown', code: 'ArrowDown' });
  assert.equal(down.defaultPrevented, true);
  assert.equal(input.getAttribute('aria-activedescendant'), 'qo-1');
  p.dispatch(input, 'keydown', { key: 'ArrowUp', code: 'ArrowUp' });
  assert.equal(input.getAttribute('aria-activedescendant'), 'qo-0');
  p.dispatch(input, 'keydown', { key: 'ArrowDown', code: 'ArrowDown' });
  enter(p, input);
  assert.deepEqual(p.opened.map((file) => file.path), ['/repo/a.txt']);
  assert.equal(p.ui.dialogOpen(), false);
});

test('Quick Open keeps Escape cancellation', async () => {
  const p = await page();
  const input = await open(p);
  const escape = p.dispatch(input, 'keydown', { key: 'Escape', code: 'Escape' });
  await settle();
  assert.equal(escape.defaultPrevented, true);
  assert.equal(p.opened.length, 0);
  assert.equal(p.ui.dialogOpen(), false);
});
