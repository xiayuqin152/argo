// BG391-01: every page module parses as an ES module. Two branches that each
// add the same top-level name (a `const wsURL` in api.js, or an import and an
// export of `terminalIoPath` in terminals.js) merge without a git conflict and
// leave a module the browser refuses to load, so the whole page stays blank.
// The parse runs in a child with --experimental-vm-modules: SourceTextModule
// parses a module (imports included) without linking or running it.
// node --test web/dev/test/module-parse.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const root = fileURLToPath(new URL('../../js/', import.meta.url));
const files = (dir) => fs.readdirSync(dir, { withFileTypes: true }).flatMap((d) => {
  const p = path.join(dir, d.name);
  return d.isDirectory() ? files(p) : d.name.endsWith('.js') ? [p] : [];
});

const CHILD = `
import vm from 'node:vm';
import fs from 'node:fs';
const bad = [];
for (const f of JSON.parse(process.argv[1])) {
  try { new vm.SourceTextModule(fs.readFileSync(f, 'utf8'), { identifier: f }); }
  catch (e) { bad.push(f + ': ' + e.message); }
}
process.stdout.write(JSON.stringify(bad));
`;
function parseErrors(list) {
  const r = spawnSync(process.execPath, ['--experimental-vm-modules', '--no-warnings', '--input-type=module', '-e', CHILD, JSON.stringify(list)], { encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  return JSON.parse(r.stdout);
}

test('every web/js module parses: no top-level name is declared twice', () => {
  const list = files(root);
  assert.ok(list.length > 100, `found ${list.length} modules under web/js`);
  assert.deepEqual(parseErrors(list), []);
});

test('the check sees both shapes of the merge accident', () => {
  const dir = fs.mkdtempSync(path.join(fs.realpathSync(process.env.TMPDIR || '/tmp'), 'module-parse-'));
  try {
    const twoConsts = path.join(dir, 'api.js');
    fs.writeFileSync(twoConsts, 'const wsURL = (p) => p;\nexport const a = 1;\nconst wsURL = (p) => p;\n');
    const importAndExport = path.join(dir, 'terminals.js');
    fs.writeFileSync(importAndExport, "import { terminalIoPath } from './api.js';\nexport const terminalIoPath = (id) => id;\n");
    const fine = path.join(dir, 'ok.js');
    fs.writeFileSync(fine, "import { wsURL } from './api.js';\nexport const io = (id) => wsURL(id);\n");
    const bad = parseErrors([twoConsts, importAndExport, fine]);
    assert.equal(bad.length, 2, JSON.stringify(bad));
    assert.match(bad[0], /api\.js: Identifier 'wsURL' has already been declared/);
    assert.match(bad[1], /terminals\.js: Identifier 'terminalIoPath' has already been declared/);
  } finally { fs.rmSync(dir, { recursive: true, force: true }); }
});
