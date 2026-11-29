// Every named import in web/js resolves to a real export. The page is plain ES
// modules with no bundler, so a wrong import name is a boot-time SyntaxError
// that no unit test notices unless it happens to import that module.
// node --test web/dev/test/module-graph.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..', 'js');

function files(dir) {
  const out = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) out.push(...files(full));
    else if (entry.name.endsWith('.js')) out.push(full);
  }
  return out;
}

const strip = (source) => source.replace(/\/\*[\s\S]*?\*\//g, '').split('\n').map((l) => l.replace(/(^|\s)\/\/.*$/, '$1')).join('\n');

const names = (list) => list.split(',').map((x) => x.trim()).filter(Boolean).map((x) => {
  const [from, to] = x.split(/\s+as\s+/);
  return { from: from.trim(), to: (to || from).trim() };
});

// The names a module exports; `export * from` follows the target.
function exportsOf(file, seen = new Set()) {
  if (seen.has(file)) return new Set();
  seen.add(file);
  const src = strip(fs.readFileSync(file, 'utf8'));
  const out = new Set();
  for (const m of src.matchAll(/^export\s+(?:async\s+)?(?:function\*?|class|const|let|var)\s+([A-Za-z_$][\w$]*)/gm)) out.add(m[1]);
  for (const m of src.matchAll(/^export\s+(?:const|let|var)\s+\{([^}]*)\}/gm)) for (const n of names(m[1])) out.add(n.to);
  for (const m of src.matchAll(/^export\s*\{([^}]*)\}(?:\s*from\s*['"][^'"]+['"])?/gm)) for (const n of names(m[1])) out.add(n.to);
  if (/^export\s+default\b/m.test(src)) out.add('default');
  for (const m of src.matchAll(/^export\s*\*\s*from\s*['"]([^'"]+)['"]/gm)) {
    for (const n of exportsOf(path.resolve(path.dirname(file), m[1]), seen)) out.add(n);
  }
  return out;
}

test('every named import in web/js is exported by the module it names', () => {
  const bad = [];
  let checked = 0;
  for (const file of files(ROOT)) {
    const src = strip(fs.readFileSync(file, 'utf8'));
    for (const m of src.matchAll(/^import\s+(?:([A-Za-z_$][\w$]*)\s*,?\s*)?(?:\{([^}]*)\})?\s*from\s*['"](\.[^'"]+)['"]/gm)) {
      const target = path.resolve(path.dirname(file), m[3]);
      const rel = `${path.relative(ROOT, file)} → ${m[3]}`;
      if (!fs.existsSync(target)) { bad.push(`${rel}: module not found`); continue; }
      const have = exportsOf(target);
      if (m[1] && !have.has('default')) bad.push(`${rel}: no default export`);
      for (const n of names(m[2] || '')) {
        checked++;
        if (!have.has(n.from)) bad.push(`${rel}: '${n.from}' is not exported`);
      }
    }
    for (const m of src.matchAll(/^import\s+\*\s+as\s+[\w$]+\s+from\s*['"](\.[^'"]+)['"]/gm)) {
      if (!fs.existsSync(path.resolve(path.dirname(file), m[1]))) bad.push(`${path.relative(ROOT, file)} → ${m[1]}: module not found`);
    }
  }
  assert.ok(checked > 500, `checked ${checked} imports`);
  assert.deepEqual(bad, []);
});

test('the import checker sees a missing export', () => {
  const dir = fs.mkdtempSync(path.join(fs.realpathSync(process.env.TMPDIR || '/tmp'), 'mod-graph-'));
  try {
    fs.writeFileSync(path.join(dir, 'a.js'), 'export const one = 1;\nexport function two() {}\nexport { three as four };\nconst three = 3;\nexport * from "./b.js";\n');
    fs.writeFileSync(path.join(dir, 'b.js'), 'export class Five {}\n');
    const have = exportsOf(path.join(dir, 'a.js'));
    assert.deepEqual([...have].sort(), ['Five', 'four', 'one', 'two']);
    assert.equal(have.has('three'), false);
  } finally { fs.rmSync(dir, { recursive: true, force: true }); }
});

// A name the multi-host layer hands out is used only where it is imported (or
// declared locally). A missing import is not a syntax error: it is a
// ReferenceError at the first call, which no unit test sees if it never runs
// that path.
const HELPERS = [
  ['api', /(?<![.\w$/'"-])api\.[A-Za-z_$]/],
  ...['apiFor', 'client', 'clientFor', 'activeClient', 'activeHostID', 'pageHostID', 'hostFocused', 'stillFocused', 'focusRef',
    'stampHost', 'storageSlot', 'activeSlot', 'resourceKey', 'workspaceKey', 'loadProfiles', 'isFocusedWs']
    .map((n) => [n, new RegExp(`(?<![.\\w$/'"-])${n}\\s*\\(`)]),
  ...['HostScopedMap', 'HostScopedSet'].map((n) => [n, new RegExp(`\\bnew\\s+${n}\\b`)]),
];
const DEFINES = {
  api: 'api.js', apiFor: 'api.js', client: 'host-client.js', clientFor: 'host-client.js', activeClient: 'host-client.js',
  activeHostID: 'host-client.js', pageHostID: 'host-client.js', resourceKey: 'host-client.js', workspaceKey: 'host-client.js',
  HostScopedMap: 'host-client.js', HostScopedSet: 'host-client.js', storageSlot: 'host-storage.js', activeSlot: 'host-storage.js',
  hostFocused: 'state.js', stillFocused: 'state.js', focusRef: 'state.js', stampHost: 'state.js', loadProfiles: 'state.js', isFocusedWs: 'state.js',
};

// Comments and string/regex-free code, one string.
const code = (source) => strip(source).replace(/'(?:[^'\\\n]|\\.)*'|"(?:[^"\\\n]|\\.)*"/g, "''");

test('a multi-host helper is used only in files that import or declare it', () => {
  const bad = [];
  for (const file of files(ROOT)) {
    const rel = path.relative(ROOT, file).split(path.sep).join('/');
    const src = fs.readFileSync(file, 'utf8');
    const body = code(src);
    const imported = new Set();
    for (const m of strip(src).matchAll(/^import\s+(?:([A-Za-z_$][\w$]*)\s*,?\s*)?(?:\{([^}]*)\})?\s*from\s*['"][^'"]+['"]/gm)) {
      if (m[1]) imported.add(m[1]);
      for (const n of names(m[2] || '')) imported.add(n.to);
    }
    for (const [name, use] of HELPERS) {
      if (DEFINES[name] === rel || !use.test(body)) continue;
      const declared = new RegExp(`\\b(?:const|let|var|function\\*?|class)\\s+${name}\\b|[(,]\\s*${name}\\s*[,)=]|\\{[^}]*\\b${name}\\b[^}]*\\}\\s*=`).test(body);
      if (!imported.has(name) && !declared) bad.push(`${rel}: ${name} is used but not imported`);
    }
  }
  assert.deepEqual(bad, []);
});

test('the helper check sees a missing import', () => {
  const body = code("const x = await api.projects();\nconst y = apiFor('a');");
  assert.ok(HELPERS[0][1].test(body));
  assert.ok(HELPERS.find(([n]) => n === 'apiFor')[1].test(body));
  assert.equal(HELPERS[0][1].test(code("fetch('/api/projects');")), false, 'a URL path is not a call on api');
});
