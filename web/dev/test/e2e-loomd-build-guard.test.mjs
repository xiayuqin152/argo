// Static guard: web/dev scripts must obtain loomd through the shared
// loomdBinary helper (e2e-args.mjs), never by running `go build ./cmd/loomd`
// themselves.
//
// run-e2e.sh builds loomd once and passes --loomd down. A script that builds
// on its own can silently ignore that binary and, worse, override GOFLAGS in a
// way that drops -buildvcs=false. A detached worktree under /tmp cannot read
// the main repository's git data, so VCS stamping then fails with
// `exit status 128` even though the product is fine.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const DEV = path.dirname(path.dirname(fileURLToPath(import.meta.url)));
const HELPER = 'e2e-args.mjs';

// An argv array that contains 'build' and later './cmd/loomd', e.g.
//   execFileSync('go', ['build', '-o', bin, './cmd/loomd'])
// The 400-char window keeps the match inside one invocation while still
// allowing the array to span lines. The second pattern catches the same build
// passed as one shell string, without flagging help text that merely mentions
// the command.
const DIRECT_BUILD = [
  /\[\s*['"]build['"][\s\S]{0,400}?['"]\.\/cmd\/loomd['"]/,
  /(?:execSync|exec|spawnSync|spawn)\(\s*(['"`])[^'"`]*\bgo\s+build\b[^'"`]*\.\/cmd\/loomd\1/,
];

test('web/dev scripts build argo only through loomdBinary', () => {
  const offenders = [];
  for (const name of fs.readdirSync(DEV).sort()) {
    if (!name.endsWith('.mjs') || name === HELPER) continue;
    const source = fs.readFileSync(path.join(DEV, name), 'utf8');
    if (DIRECT_BUILD.some((re) => re.test(source))) offenders.push(name);
  }
  assert.deepEqual(offenders, [],
    'these scripts bypass the shared loomdBinary helper: ' + offenders.join(', '));
});

test('loomdBinary keeps -buildvcs=false in its fallback build', () => {
  const source = fs.readFileSync(path.join(DEV, HELPER), 'utf8');
  assert.match(source, /GOFLAGS:\s*'[^']*-buildvcs=false/,
    'the fallback go build must keep -buildvcs=false for /tmp detached worktrees');
});
