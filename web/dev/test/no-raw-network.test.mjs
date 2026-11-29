// U133/D41 P0 guard: every network primitive and every host-routing URL goes
// through web/js/host-client.js. A new bare fetch('/api…'), bare WebSocket,
// EventSource, XMLHttpRequest or a location.host-derived address in any other
// page module fails this test, so a feature cannot quietly reconnect the
// single-host bypass. node --test web/dev/test/no-raw-network.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..', 'js');
const ALLOWED = new Set(['host-client.js']);

function files(dir) {
  const out = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) out.push(...files(full));
    else if (entry.name.endsWith('.js')) out.push(full);
  }
  return out;
}

// Source lines with comments removed (block comments across lines, `//` at a
// line start or after whitespace). Strings are kept: a hand-built URL literal
// is exactly what the rules look for.
export function codeLines(source) {
  const lines = [];
  let block = false;
  source.split('\n').forEach((raw, i) => {
    let line = raw;
    if (block) {
      const end = line.indexOf('*/');
      if (end < 0) return;
      line = line.slice(end + 2);
      block = false;
    }
    for (;;) {
      const start = line.indexOf('/*');
      if (start < 0) break;
      const end = line.indexOf('*/', start + 2);
      if (end < 0) { line = line.slice(0, start); block = true; break; }
      line = line.slice(0, start) + ' ' + line.slice(end + 2);
    }
    line = line.replace(/(^|\s)\/\/.*$/, '$1');
    if (line.trim()) lines.push({ line, no: i + 1 });
  });
  return lines;
}

// `literal` rules read string contents (a hand-built URL); the others look at
// code only, so a message that mentions fetch( is not a call.
const RULES = [
  ['bare fetch', /(?<![.\w$])fetch\s*\(/],
  ['global fetch', /\b(?:globalThis|window|self)\s*\.\s*fetch\b/],
  // `const f = fetch; f('/api/x')`, `const { fetch: f } = globalThis` (L10)
  ['fetch alias', /(?:\b(?:const|let|var)\s+[A-Za-z_$][\w$]*\s*=\s*fetch\b(?!\s*\()|\{\s*fetch(?:\s*:\s*[A-Za-z_$][\w$]*)?\s*\}\s*=)/],
  // `fetch.call(window, '/api/x')`, `.apply`, `.bind` (L10)
  ['fetch call/apply/bind', /(?<![.\w$])fetch\s*\.\s*(?:call|apply|bind)\s*\(/],
  ['new WebSocket', /\bnew\s+(?:(?:globalThis|window|self)\s*\.\s*)?WebSocket\b/],
  ['new EventSource', /\bnew\s+(?:(?:globalThis|window|self)\s*\.\s*)?EventSource\b/],
  ['new XMLHttpRequest', /\bnew\s+(?:(?:globalThis|window|self)\s*\.\s*)?XMLHttpRequest\b/],
  ['new Request', /\bnew\s+(?:(?:globalThis|window|self)\s*\.\s*)?Request\b/],
  ['new Worker', /\bnew\s+(?:(?:globalThis|window|self)\s*\.\s*)?Worker\b/],
  // `import('/api/x.js')`; importing a page module is not a network primitive (L10).
  ['dynamic import', /(?<![.\w$])import\s*\(\s*[`'"]\/api\//, 'literal'],
  ['sendBeacon', /\bsendBeacon\s*\(/],
  ['location-derived address', /\b(?:window\s*\.\s*|document\s*\.\s*|globalThis\s*\.\s*)?location\s*\.\s*(?:host|hostname|origin|protocol|port|href)\b/],
  ['host registry route', /['"`]\/api\/hosts\b/, 'literal'],
  // A DOM sink naming an `/api/` URL, directly or after `base + '…'` (L10).
  ['/api URL in a DOM sink',
    /(?:\.(?:src|href)\s*=[^;]*[`'"]\/api\/|\b(?:src|href)\s*:[^;,}]*[`'"]\/api\/|\bwindow\s*\.\s*open\s*\([^)]*[`'"]\/api\/|\blocation\s*\.\s*(?:assign|replace)\s*\([^)]*[`'"]\/api\/)/,
    'literal'],
];
const blankStrings = (line) => line.replace(/'(?:[^'\\]|\\.)*'|"(?:[^"\\]|\\.)*"/g, "''");

// `const u = '/api/image…'` followed by `img.src = u` is the same hand-built
// URL as the direct form; collect the variables first (L10).
const API_VAR = /\b(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=\s*[`'"](\/api\/[^`'"]*)/;
const SINK_VAR = /(?:\.(?:src|href)\s*=|\b(?:src|href|action)\s*:|\bwindow\s*\.\s*open\s*\(|\blocation\s*\.\s*(?:assign|replace)\s*\()\s*([A-Za-z_$][\w$]*)\s*[),;]?/;

export function scanSource(source) {
  const hits = [];
  const lines = codeLines(source);
  const apiVars = new Set();
  for (const { line } of lines) { const m = API_VAR.exec(line); if (m) apiVars.add(m[1]); }
  for (const { line, no } of lines) {
    const code = blankStrings(line);
    for (const [rule, re, kind] of RULES) if (re.test(kind === 'literal' ? line : code)) hits.push({ no, rule });
    const v = SINK_VAR.exec(code);
    if (v && apiVars.has(v[1])) hits.push({ no, rule: '/api URL in a DOM sink' });
  }
  return hits;
}

const rulesOf = (source) => scanSource(source).map((h) => h.rule);

test('the scanner flags each raw network primitive and nothing else', () => {
  assert.deepEqual(rulesOf("await fetch('/api/projects');"), ['bare fetch']);
  assert.deepEqual(rulesOf("const r = await fetch(`/api/x?${q}`, init);"), ['bare fetch']);
  assert.deepEqual(rulesOf('const f = globalThis.fetch;'), ['global fetch']);
  assert.deepEqual(rulesOf('const f = window.fetch.bind(window);'), ['global fetch']);
  assert.deepEqual(rulesOf('const ws = new WebSocket(url);'), ['new WebSocket']);
  assert.deepEqual(rulesOf('const ws = new globalThis.WebSocket(url);'), ['new WebSocket']);
  assert.deepEqual(rulesOf("const es = new EventSource('/api/x');"), ['new EventSource']);
  assert.deepEqual(rulesOf('const x = new XMLHttpRequest();'), ['new XMLHttpRequest']);
  assert.deepEqual(rulesOf("navigator.sendBeacon('/api/x', body);"), ['sendBeacon']);
  for (const addr of ['`${location.protocol}//${location.host}/x`', 'new URL(p, location.href)', 'window.location.origin', 'document.location.hostname']) {
    assert.deepEqual(rulesOf(addr), ['location-derived address'], addr);
  }
  assert.deepEqual(rulesOf("const u = '/api/hosts/' + id;"), ['host registry route']);
  assert.deepEqual(rulesOf("img.src = '/api/image?ws=w';"), ['/api URL in a DOM sink']);
  assert.deepEqual(rulesOf("h('a', { href: `/api/artifact?${q}` })"), ['/api URL in a DOM sink']);
  assert.deepEqual(rulesOf("window.open('/api/download?x=1');"), ['/api URL in a DOM sink']);
  assert.deepEqual(rulesOf("location.assign('/api/x');"), ['/api URL in a DOM sink']);
  // L10: the aliases, indirect calls and indirectly built URLs the old rules missed.
  assert.deepEqual(rulesOf('const f = fetch;'), ['fetch alias']);
  assert.deepEqual(rulesOf('const { fetch: f } = globalThis;'), ['fetch alias']);
  assert.deepEqual(rulesOf("fetch.call(window, '/api/x');"), ['fetch call/apply/bind']);
  assert.deepEqual(rulesOf("new Request('/api/x');"), ['new Request']);
  assert.deepEqual(rulesOf('new Worker(url);'), ['new Worker']);
  assert.deepEqual(rulesOf("import('/api/x.js');"), ['dynamic import']);
  assert.deepEqual(rulesOf("a.href = base + '/api/artifact';"), ['/api URL in a DOM sink']);
  assert.deepEqual(scanSource("const u = '/api/image?ws=w';\nimg.src = u;").map((h) => [h.no, h.rule]), [[2, '/api URL in a DOM sink']]);
  assert.deepEqual(scanSource("const u = `/api/image?${q}`;\nwindow.open(u);").map((h) => h.no), [2]);
});

test('the scanner allows bound clients, comments, and unrelated location use', () => {
  const ok = [
    "client.fetch('/api/projects');",
    "await this.client.fetch(path, { method });",
    'return hostClient.fetch(url, init);',
    "// fetch('/api/comment') is documentation",
    "/* new WebSocket(url) in a block comment */",
    "const t = 'fetch(' + 'x'; // trailing note about fetch(",
    "if (location.search.includes('ws=')) {}",
    'location.reload();',
    "h('link', { rel: 'stylesheet', href: '/css/app.css' })",
    "const name = 'prefetch(';",
    'const f = fetchImpl || (() => {});',
    "const s = x.refetch('/api/y');",
  ];
  for (const line of ok) assert.deepEqual(scanSource(line), [], line);
  assert.deepEqual(scanSource('/*\n fetch(\n*/\nawait fetch("/api/x");'), [{ no: 4, rule: 'bare fetch' }], 'multi-line comments are skipped, code after them is not');
});

test('the scan covers every page module, and only host-client.js is exempt', () => {
  const all = files(ROOT).map((f) => path.relative(ROOT, f).split(path.sep).join('/'));
  for (const must of ['main.js', 'api.js', 'terminals.js', 'browser-client.js', 'ext-api.js', 'host-client.js']) {
    assert.ok(all.includes(must), `${must} is scanned`);
  }
  assert.ok(all.length > 60, `scanned ${all.length} files`);
  const bad = [];
  for (const rel of all) {
    if (ALLOWED.has(rel)) continue;
    for (const hit of scanSource(fs.readFileSync(path.join(ROOT, rel), 'utf8'))) bad.push(`${rel}:${hit.no} ${hit.rule}`);
  }
  assert.deepEqual(bad, []);
});

test('host-client.js is the one place a raw primitive lives', () => {
  // If these stop matching, the scanner no longer sees what the exemption is for.
  const rules = new Set(rulesOf(fs.readFileSync(path.join(ROOT, 'host-client.js'), 'utf8')));
  for (const rule of ['global fetch', 'new EventSource', 'new XMLHttpRequest', 'location-derived address', 'host registry route']) assert.ok(rules.has(rule), rule);
});
