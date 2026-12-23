// BUG-15 (Web half): Quick Open keeps deduplicated recent files when a cached
// root is truncated (truncated: true), while still dropping deleted recent
// files once every root is listed in full.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './support/quick-open-dom.mjs';

const web = fileURLToPath(new URL('../../js/', import.meta.url));
const settle = () => new Promise((resolve) => setTimeout(resolve, 0));

async function createPage({ roots, listFor, recent = [] }) {
  const dom = createDOM();
  dom.storage.setItem('loom.quickOpen.recent.self|w1', JSON.stringify(recent));
  const opened = [];
  const app = { ws: { id: 'w1', projectId: 'p1' }, wsId: 'w1', ui: { ctx: 'root:/repo' } };
  const context = vm.createContext({
    ...dom, console, navigator: { platform: 'MacIntel' },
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
    'api.js': { api: {}, apiFor: () => ({ fileQuickList: async (_ws, root) => ({ data: listFor(root) }) }), failureDetails: () => [] },
    'toast-log.js': { createToastLog: () => ({ add: noop, list: () => [], take: noop, update: noop }) },
    'error-detail.js': { errorView: noop, showError: noop }, 'error-model.js': { copyText: String },
    'disk-banner-model.js': { isDiskCode: () => false },
    'draft.js': { trackFields: () => ({ dirty: () => false, changes: () => [] }), drafted: () => null, keepDraft: noop, dropDraft: noop },
    'bridge.js': { inNativeShell: () => false, shellHas: () => false, post: noop, SHELL_CAP: {} },
    'commands.js': { shortcutOf: () => '' },
    'contexts.js': { contextRoots: () => roots },
    'file-view.js': { openFileView: (file) => opened.push(file) }, 'file-api-error.js': { fileApiErrorMessage: String },
  };
  const modules = new Map();
  function moduleFor(file) {
    if (modules.has(file)) return modules.get(file);
    let mod;
    const rel = path.relative(web, file);
    if (Object.hasOwn(stub, rel)) {
      const values = stub[rel];
      mod = new vm.SyntheticModule(Object.keys(values), function () {
        for (const [k, v] of Object.entries(values)) this.setExport(k, v);
      }, { context, identifier: file });
    } else mod = new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file });
    modules.set(file, mod);
    return mod;
  }
  const entry = new vm.SourceTextModule(`
    import * as quick from './quick-open.js';
    export { quick };
  `, { context, identifier: path.join(web, '__quick_open_truncated_fixture__.js') });
  await entry.link((specifier, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), specifier)));
  await entry.evaluate();
  return { ...dom, ...entry.namespace, opened };
}

test('single-root truncated cache merges deduplicated recent files instead of dropping them', async () => {
  const p = await createPage({
    roots: ['/repo'],
    recent: ['/repo/beyond-cap.js', '/repo/a.js', '/repo/beyond-cap.js', '/outside/other.js'],
    listFor: () => ({
      truncated: true,
      items: [{ path: '/repo/a.js' }, { path: '/repo/b.js' }],
    }),
  });
  assert.equal(p.quick.openQuickOpen(), true);
  await settle();
  const paths = p.document.querySelectorAll('.qo-row').map((el) => el.getAttribute('title'));
  assert.deepEqual(paths, ['/repo/beyond-cap.js', '/repo/a.js', '/repo/b.js']);
  assert.match(p.document.querySelector('.qo-foot').textContent, /只列出了前 2 万个/);
});

test('single-root complete (non-truncated) cache still drops deleted recent files', async () => {
  const p = await createPage({
    roots: ['/repo'],
    recent: ['/repo/deleted.js', '/repo/a.js'],
    listFor: () => ({
      truncated: false,
      items: [{ path: '/repo/a.js' }, { path: '/repo/b.js' }],
    }),
  });
  assert.equal(p.quick.openQuickOpen(), true);
  await settle();
  const paths = p.document.querySelectorAll('.qo-row').map((el) => el.getAttribute('title'));
  assert.deepEqual(paths, ['/repo/a.js', '/repo/b.js']);
});

test('multi-root merges deduplicated recent files when any root is truncated', async () => {
  const p = await createPage({
    roots: ['/repo-a', '/repo-b'],
    recent: ['/repo-b/tail-only.js', '/repo-a/one.js'],
    listFor: (root) => root === '/repo-a'
      ? { truncated: false, items: [{ path: '/repo-a/one.js' }] }
      : { truncated: true, items: [{ path: '/repo-b/two.js' }] },
  });
  assert.equal(p.quick.openQuickOpen(), true);
  await settle();
  const paths = p.document.querySelectorAll('.qo-row').map((el) => el.getAttribute('title'));
  assert.deepEqual(paths, ['/repo-b/tail-only.js', '/repo-a/one.js', '/repo-b/two.js']);
});

test('more repositories than the cache limit keep distinct picker entries for identical filenames', async () => {
  const roots = Array.from({ length: 141 }, (_, i) => `/dev/service-${i}/worktrees/fix`);
  const p = await createPage({ roots, listFor: root => ({ items: [{ path: root + '/src/main.go' }] }) });
  p.quick.openQuickOpen();
  await settle();
  const list = p.document.querySelectorAll('.qo-row');
  assert.equal(list.length, 100);
  const names = list.map(el => el.getAttribute('aria-label'));
  assert.equal(new Set(names).size, list.length);
  assert.ok(names.every(name => /^service-\d+\/worktrees\/fix\/src\/main.go$/.test(name)));
  assert.match(p.document.querySelector('.qo-foot').textContent, /141/);
});
