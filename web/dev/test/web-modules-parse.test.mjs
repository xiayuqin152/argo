// node --test web/dev/test/ — every page module parses as an ES module.
// A merge can put two top-level declarations of one name into a file (palette_ia
// r4: tasks.js had `function currentTask` from one branch and `const
// currentTask` from another). No node test imports every module, so the page
// would only fail in a browser. One child process parses them all.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

const WEB = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../js');

test('web/js modules all parse', () => {
  const files = [];
  const walk = (d) => { for (const e of fs.readdirSync(d, { withFileTypes: true })) { const p = path.join(d, e.name); if (e.isDirectory()) walk(p); else if (p.endsWith('.js')) files.push(p); } };
  walk(WEB);
  assert.ok(files.length > 100, 'found the page modules');
  const script = `const vm = require('node:vm'), fs = require('node:fs'); const bad = [];
for (const f of JSON.parse(process.argv[1])) { try { new vm.SourceTextModule(fs.readFileSync(f, 'utf8'), { identifier: f }); } catch (e) { bad.push(f + ': ' + e.message); } }
process.stdout.write(JSON.stringify(bad));`;
  const r = spawnSync(process.execPath, ['--experimental-vm-modules', '--no-warnings', '-e', script, JSON.stringify(files)], { encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.deepEqual(JSON.parse(r.stdout), []);
});
