// node --test web/dev/test/  — server capability gates (docs/api.md 「能力表收敛」).
// loomd embeds the page (go:embed), so a name loomd always reports is never a
// switch: the page gates only on names that really vary with the platform or
// configuration. Read statically from the sources, no browser or daemon.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
const read = (p) => fs.readFileSync(path.join(ROOT, p), 'utf8');
const walk = (dir, ext) => fs.readdirSync(path.join(ROOT, dir), { withFileTypes: true }).flatMap((e) => {
  const p = path.join(dir, e.name);
  if (e.isDirectory()) return walk(p, ext);
  return p.endsWith(ext) ? [p] : [];
});

// CAP.<key> → name, from web/js/caps.js.
function capMap(src) {
  const body = src.match(/export const CAP = \{([\s\S]*?)\};/)[1];
  return Object.fromEntries([...body.matchAll(/(\w+):\s*'([^']+)'/g)].map((m) => [m[1], m[2]]));
}
const CAP = capMap(read('web/js/caps.js'));

// Every name the page switches on: hasCap(CAP.x) / hasCap('x') in web/js.
function pageGates() {
  const names = new Set(), bad = [];
  for (const f of walk('web/js', '.js')) {
    for (const m of read(f).matchAll(/hasCap\(([^)]*)\)/g)) {
      const arg = m[1].trim();
      if (f.endsWith('caps.js') && arg === 'name') continue; // the definition
      const lit = arg.match(/^'([^']+)'$/), key = arg.match(/^CAP\.(\w+)$/);
      if (lit) names.add(lit[1]);
      else if (key && CAP[key[1]]) names.add(CAP[key[1]]);
      else bad.push(`${f}: hasCap(${arg})`);
    }
  }
  return { names, bad };
}

// Names loomd reports unconditionally: the Capabilities table and init-time
// appends to it in internal/server.
function serverConstants() {
  const out = new Set();
  const table = read('internal/server/capabilities.go').match(/var Capabilities = \[\]string\{([\s\S]*?)\n\}/)[1];
  for (const m of table.matchAll(/"([^"]+)"/g)) out.add(m[1]);
  for (const f of walk('internal/server', '.go').filter((f) => !f.endsWith('_test.go'))) {
    for (const m of read(f).matchAll(/Capabilities = append\(Capabilities, ([^)]*)\)/g)) {
      for (const n of m[1].matchAll(/"([^"]+)"/g)) out.add(n[1]);
    }
  }
  return out;
}

test('every hasCap argument is a known name the test can read', () => {
  assert.deepEqual(pageGates().bad, []);
});

test('fixed capabilities only gate features introduced across independent host upgrades', () => {
  const always = serverConstants();
  assert.ok(always.has('app.update') && always.has('files.transfer'), 'table parsed');
  const constant = [...pageGates().names].filter((n) => always.has(n));
  // The local page can be newer than the paired host. Older hosts
  // poll native chat logs, preview files and show tasks for one exact run.
  assert.deepEqual(constant.sort(), ['chat.changes', 'files.source', 'tasks.scoped-history', 'terminal.dialog', 'terminal.suggestion']);
});

test('every gated name is reported by some argo code path', () => {
  const goSrc = [...walk('internal', '.go'), ...walk('cmd', '.go')].filter((f) => !f.endsWith('_test.go')).map(read).join('\n');
  const missing = [...pageGates().names].filter((n) => !goSrc.includes(`"${n}"`));
  assert.deepEqual(missing, [], 'a gate nothing reports hides its feature forever');
});

// B2: the first paint reads the list loomd wrote into index.html; health's
// answer with the same list emits nothing, a different one emits once.
test('boot data seeds the switches; setCaps emits only on a change', async () => {
  globalThis.document = { getElementById: (id) => (id === 'loom-boot' ? { textContent: JSON.stringify({ capabilities: ['files.source', 'ext'], host: 'dev-1' }) } : null) };
  const caps = await import('../../js/caps.js');
  const { bus } = await import('../../js/util.js');
  let events = 0;
  bus.on('caps', () => { events++; });
  assert.equal(caps.hasCap('files.source'), true);
  assert.equal(caps.hasCap('ext'), true);
  assert.equal(caps.boot.host, 'dev-1');
  caps.setCaps(['ext', 'files.source']);
  assert.equal(events, 0, 'the same list in another order is no change');
  caps.setCaps(['files.source']);
  assert.equal(events, 1);
  assert.equal(caps.hasCap('ext'), false);
  caps.setCaps(['files.transfer']);
  assert.equal(caps.hasCap(caps.CAP.source), false);
  caps.setCaps(['files.transfer', 'files.source']);
  assert.equal(caps.hasCap(caps.CAP.source), true);
});

// BG45-01: with the list inline, `caps` does not fire on a normal boot; the
// ready point does, once, and also for a module that subscribes late.
test('onCapsReady runs each callback once, early or late', async () => {
  globalThis.document ??= { getElementById: () => null };
  const caps = await import('../../js/caps.js');
  const calls = [];
  caps.onCapsReady(() => calls.push('early'));
  assert.deepEqual(calls, []);
  caps.capsReady();
  caps.capsReady();
  assert.deepEqual(calls, ['early']);
  caps.onCapsReady(() => calls.push('late'));
  await Promise.resolve();
  assert.deepEqual(calls, ['early', 'late']);
});
