// Static files are requested at content-hashed URLs (internal/server/static.go):
// index.html carries an import map for every file, modules keep plain paths in
// `import`, and scripts that add stylesheets or icons go through asset().
// The network side (no unhashed request, no 404) is web/dev/e2e-assets.mjs.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const WEB = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..', '..', 'web');
const UTIL = path.join(WEB, 'js/util.js');

// util.js keeps the import map it read on the first call; a fresh copy per case
// reads the document set up for it (removed again when the test ends).
async function freshAsset(t, document) {
  globalThis.document = document;
  t.after(() => { delete globalThis.document; });
  return (await import(`${UTIL}?case=${Math.random()}`)).asset;
}

test('asset: a page with an import map gets the hashed URL, an unknown path stays as it is', async (t) => {
  const map = { imports: { '/css/race.css': '/css/race.css?v=abc', '/vendor/icons/codex-color.svg': '/vendor/icons/codex-color.svg?v=def' } };
  const asset = await freshAsset(t, { querySelector: (sel) => (sel === 'script[type="importmap"]' ? { textContent: JSON.stringify(map) } : null) });
  assert.equal(asset('/css/race.css'), '/css/race.css?v=abc');
  assert.equal(asset('/vendor/icons/codex-color.svg'), '/vendor/icons/codex-color.svg?v=def');
  assert.equal(asset('/css/unlisted.css'), '/css/unlisted.css');
  assert.equal(asset('/constructor'), '/constructor');
});

test('asset: without an import map (the dev mocks) the path is the URL', async (t) => {
  const asset = await freshAsset(t, { querySelector: () => null });
  assert.equal(asset('/css/race.css'), '/css/race.css');
  const bare = await freshAsset(t, undefined);
  assert.equal(bare('/css/race.css'), '/css/race.css');
});

function* sources(dir) {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const p = path.join(dir, entry.name);
    if (entry.isDirectory()) yield* sources(p);
    else if (entry.name.endsWith('.js')) yield p;
  }
}

const rel = (p) => path.relative(WEB, p);

// Every module specifier the page can reach names a file that is shipped, so the
// import map (one entry per shipped file) resolves it: a typo here would be a 404 at run time.
test('every import specifier in web/js resolves to a shipped file', () => {
  const spec = /(?:\bfrom\s*|\bimport\s*\(\s*|^\s*import\s+)(['"])([^'"\n]+)\1/gm;
  let checked = 0;
  for (const file of sources(path.join(WEB, 'js'))) {
    const text = fs.readFileSync(file, 'utf8');
    for (const m of text.matchAll(spec)) {
      const s = m[2];
      if (!s.startsWith('.') && !s.startsWith('/')) assert.fail(`${rel(file)}: bare specifier ${s} cannot be resolved without a map entry`);
      const target = s.startsWith('/') ? path.join(WEB, s) : path.resolve(path.dirname(file), s);
      assert.ok(fs.existsSync(target), `${rel(file)}: ${s} is not a shipped file`);
      assert.match(path.relative(WEB, target), /^(js|vendor)\//, `${rel(file)}: ${s} is outside js/ and vendor/`);
      checked++;
    }
  }
  assert.ok(checked > 200, `only ${checked} specifiers found`);
});

// A plain /css, /vendor or /js path in a string would be asked for at a URL the server refuses.
// Module specifiers are mapped by the browser; everything else goes through asset().
test('no script names a shipped file by plain path except in an import', () => {
  const literal = /(['"`])(\/(?:js|css|vendor)\/[^'"`\n]*|\/favicon\.svg)\1?/g;
  let viaAsset = 0;
  for (const file of sources(path.join(WEB, 'js'))) {
    const text = fs.readFileSync(file, 'utf8');
    for (const m of text.matchAll(literal)) {
      const before = text.slice(Math.max(0, m.index - 12), m.index);
      if (/asset\(\s*$/.test(before)) { viaAsset++; continue; }
      if (/(?:\bfrom\s*|\bimport\s*\(\s*|^\s*import\s+)$/m.test(before)) continue;
      const line = text.slice(0, m.index).split('\n').length;
      assert.fail(`${rel(file)}:${line}: ${m[0]} is a shipped file named by plain path; wrap it in asset()`);
    }
  }
  assert.ok(viaAsset >= 11, `only ${viaAsset} asset() uses found`);
});
