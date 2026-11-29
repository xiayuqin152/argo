#!/usr/bin/env node
// What one layout save costs the page: publishNativeLayout() against 5, 20 and 60
// workspaces (perf_audit M6). Pure V8 over a Map-backed localStorage, no DOM, no
// shell; the shell's side is measured in the Swift tests.
//
//   node web/dev/bench-layout-publish.mjs [--js DIR] [--legacy] [--runs N] [--depth N] [--leaf P]
//
// --js DIR   the web/js tree to measure (default: this checkout); point it at an
//            extract of an older commit to get the "before" numbers.
// --legacy   report as a shell without `layout.patch`: every save is complete.
//
// The synthetic layout follows the audit's: 3–8 contexts per workspace, 2–4 tabs per
// context, a split tree in some tabs. Sizes are printed next to the timings.
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const JS = path.resolve(opt('--js', path.join(DIR, '..', 'js')));
const LEGACY = argv.includes('--legacy');
const RUNS = Number(opt('--runs', 300));
// Split-tree depth and the chance that a node is a leaf: the defaults give about 9 KB per
// workspace (530 KB for 60), the size of the audit's synthetic layout.
const DEPTH = Number(opt('--depth', 4));
const LEAF = Number(opt('--leaf', 0.35));
const SIZES = [5, 20, 60];

let seed = 12345;
const rnd = () => { seed = (seed * 1664525 + 1013904223) >>> 0; return seed / 2 ** 32; };
const pick = (a, b) => a + Math.floor(rnd() * (b - a + 1));
const id = (n) => Array.from({ length: n }, () => 'abcdef0123456789'[pick(0, 15)]).join('');

function tree(depth) {
  if (depth <= 0 || rnd() < LEAF) return { k: 'terminal', id: 'term-' + id(12) };
  return { d: rnd() < 0.5 ? 'h' : 'v', r: 0.3 + rnd() * 0.4, a: tree(depth - 1), b: tree(depth - 1) };
}
function workspaceUi(n) {
  const contexts = {};
  for (let c = 0; c < pick(3, 8); c++) {
    const tabs = Array.from({ length: pick(2, 4) }, () => { const t = tree(DEPTH); return { id: 'tab-' + id(10), tree: t, focus: 'terminal:' + id(12) }; });
    contexts[`root:/home/dev/repos/project-${n}/pkg-${c}`] = { tabs, active: tabs[0].id, lastRoot: `/home/dev/repos/project-${n}/pkg-${c}` };
  }
  const keys = Object.keys(contexts);
  return {
    ctx: keys[0], contexts, sizes: { sidebar: 260, code: 0.42 }, codeHidden: false, sidebarHidden: false,
    selected: keys.slice(0, 2), collapsed: [], follow: Object.fromEntries(keys.map((k) => [k, true])),
    browser: {}, editorState: 1, editorTabs: { tabs: [], active: null, manual: true },
  };
}

const sorted = (a) => [...a].sort((x, y) => x - y);
const q = (a, p) => sorted(a)[Math.min(a.length - 1, Math.floor(a.length * p))];

async function measure(workspaces) {
  const data = new Map();
  const uis = {};
  for (let i = 0; i < workspaces; i++) {
    const wsId = 'ws-' + String(i).padStart(3, '0');
    uis[wsId] = workspaceUi(i);
    data.set('loom.ws.' + wsId, JSON.stringify(uis[wsId]));
    data.set('loom.layout.savedAt.' + wsId, String(1000 + i));
  }
  data.set('loom.lastWs', JSON.stringify('ws-000'));
  data.set('loom.layout.owner', 'host-a');
  data.set('loom.settings', JSON.stringify({ termFont: 13 }));
  const posts = [];
  const localStorage = {
    get length() { return data.size; },
    key: (i) => [...data.keys()][i] ?? null,
    getItem: (k) => (data.has(k) ? data.get(k) : null),
    setItem: (k, v) => { data.set(k, String(v)); },
    removeItem: (k) => { data.delete(k); },
  };
  const keys = [...data.keys()];
  localStorage.key = (i) => keys[i] ?? null;
  const caps = LEGACY ? ['browser.find'] : ['browser.find', 'layout.patch'];
  globalThis.window = {
    localStorage, loomNative: { hostID: 'host-a' }, loom: { shell: { build: 1, caps } },
    webkit: { messageHandlers: { loom: { postMessage: (m) => { posts.push(m); } } } },
  };
  const load = () => import(pathToFileURL(path.join(JS, 'native-layout.js')).href + `?n=${workspaces}-${Math.random()}`);
  const wsId = 'ws-000';
  const ui = uis[wsId];
  // The first save of a page session, on a fresh module instance each time.
  const seeds = [];
  for (let i = 0; i < 9; i++) {
    const fresh = await load();
    const t0 = process.hrtime.bigint();
    fresh.publishNativeLayout({ wsId, ui, savedAt: 5000 });
    seeds.push(Number(process.hrtime.bigint() - t0) / 1e6);
  }
  const seedMs = q(seeds, 0.5);
  const mod = await load();
  mod.publishNativeLayout({ wsId, ui, savedAt: 5000 });
  for (let i = 0; i < 50; i++) mod.publishNativeLayout({ wsId, ui, savedAt: 6000 + i });
  const times = [];
  for (let i = 0; i < RUNS; i++) {
    const s = process.hrtime.bigint();
    mod.publishNativeLayout({ wsId, ui, savedAt: 7000 + i });
    times.push(Number(process.hrtime.bigint() - s) / 1e6);
  }
  const last = posts.at(-1);
  const bytes = (m) => new TextEncoder().encode(JSON.stringify(m)).length;
  return {
    workspaces, storeKB: Math.round([...data.values()].reduce((n, v) => n + v.length, 0) / 1024),
    seedMs, medianMs: q(times, 0.5), p95Ms: q(times, 0.95),
    steadyBytes: bytes(last), steadyWorkspaces: Object.keys(last.snapshot.workspaces).length, merge: !!last.merge,
  };
}

console.log(`# publishNativeLayout, ${LEGACY ? 'shell without layout.patch' : 'shell with layout.patch'}, js=${JS}, ${RUNS} saves each`);
console.log('| workspaces | localStorage | first save, median of 9 (ms) | steady save median (ms) | p95 (ms) | message (KB) | records in message | merge |');
console.log('|-|-|-|-|-|-|-|-|');
for (const n of SIZES) {
  const r = await measure(n);
  console.log(`| ${r.workspaces} | ${r.storeKB} KB | ${r.seedMs.toFixed(2)} | ${r.medianMs.toFixed(3)} | ${r.p95Ms.toFixed(3)} | ${(r.steadyBytes / 1024).toFixed(1)} | ${r.steadyWorkspaces} | ${r.merge} |`);
}
