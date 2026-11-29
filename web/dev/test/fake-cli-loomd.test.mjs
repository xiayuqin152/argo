// Fake CLIs must reach the loomd under test by absolute path. A `loomd`
// looked up on PATH is, outside the sandbox, the user's live install: e2e-regress
// used to report its hooks there whenever --loomd named a binary outside BIN.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { fakeCLI } from '../e2e-args.mjs';
import { writeFakeCLIs, linkLoomd } from '../perf/fixtures.mjs';

const DEV = path.dirname(path.dirname(fileURLToPath(import.meta.url)));
const CMD = path.join(DEV, '..', '..', 'cmd', 'loomd');

// A shell `argo <sub>` (or Argo 1.0.9's `loomd <sub>`) resolved through PATH (after |, ;, &, ( or $(, or at
// the start of a line; not inside `backticks` in a comment), Node's
// spawn('loomd', …) and Python's subprocess/os calls with a bare 'loomd'
// (the perf bench's fake Agents are Python inside .mjs templates).
const BARE = [
  /(?:^|[|;&(]\s*|\$\(\s*)(?:argo|loomd)\s+(?:hook|statusline)\b/m,
  /\b(?:spawn|spawnSync|execFile|execFileSync)\(\s*['"](?:argo|loomd)['"]/,
  /\b(?:subprocess\.(?:run|call|check_call|check_output|Popen)|os\.(?:system|popen|exec\w*|spawn\w*))\(\s*\[?\s*['"](?:argo|loomd)\b/,
];

test('the PATH-loomd guard knows each language a fake is written in', () => {
  const cases = [
    ['echo {} | argo hook', true],
    ["spawn('argo', ['hook'])", true],
    ["subprocess.run(['argo', 'hook'], input=b'')", true],
    ['subprocess.Popen(["argo", "statusline"])', true],
    ["os.system('argo hook < x')", true],
    ["os.execvp('argo', ['argo', 'hook'])", true],
    ['echo {} | loomd hook', true], // the name of Argo 1.0.9 is just as wrong
    ["subprocess.run([FAKE_LOOMD, 'hook'])", false],
    ['"$LOOMD" hook', false],
  ];
  for (const [src, bare] of cases) assert.equal(BARE.some((re) => re.test(src)), bare, src);
});

test('no web/dev script or cmd/loomd test fake calls argo through PATH', () => {
  const files = [];
  const walk = (dir) => {
    for (const ent of fs.readdirSync(dir, { withFileTypes: true })) {
      const full = path.join(dir, ent.name);
      if (ent.isDirectory()) { if (ent.name !== 'node_modules') walk(full); continue; }
      if (/\.(mjs|sh|py)$/.test(ent.name) && full !== fileURLToPath(import.meta.url)) files.push(full);
    }
  };
  walk(DEV);
  for (const name of fs.readdirSync(CMD)) if (name.endsWith('_test.go')) files.push(path.join(CMD, name));
  const offenders = files.filter((f) => BARE.some((re) => re.test(fs.readFileSync(f, 'utf8'))))
    .map((f) => path.relative(path.join(DEV, '..', '..'), f));
  assert.deepEqual(offenders, [], '这些 fake CLI 经 PATH 调用 Argo（改用 fakeCLI / "$LOOMD"）：' + offenders.join(', '));
});

test('fakeCLI pins the given argo and refuses to run without it', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-fakecli-'));
  try {
    const loomd = path.join(dir, "loom'd");
    fs.writeFileSync(loomd, '#!/bin/sh\necho "pinned $*"\n', { mode: 0o755 });
    // PATH has its own `loomd`; the fake must not reach it.
    const decoy = path.join(dir, 'path');
    fs.mkdirSync(decoy);
    fs.writeFileSync(path.join(decoy, 'argo'), '#!/bin/sh\necho decoy\n', { mode: 0o755 });
    const fake = path.join(dir, 'fake');
    fs.writeFileSync(fake, fakeCLI(loomd, '#!/bin/sh\n"$LOOMD" hook\n'), { mode: 0o755 });
    const env = { PATH: `${decoy}:/usr/bin:/bin` };
    const ok = spawnSync(fake, [], { env, encoding: 'utf8' });
    assert.equal(ok.status, 0, ok.stderr);
    assert.equal(ok.stdout, 'pinned hook\n');

    fs.rmSync(loomd);
    const gone = spawnSync(fake, [], { env, encoding: 'utf8' });
    assert.equal(gone.status, 97);
    assert.match(gone.stderr, /Argo 不可执行/);
    assert.equal(gone.stdout, '', 'never falls back to the argo on PATH');

    assert.throws(() => fakeCLI('loomd', '#!/bin/sh\n'), /绝对路径/);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('the perf bench fake Agent reports to the pinned Argo, never one on PATH', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-perf-fake-'));
  try {
    const pinned = path.join(dir, "loom'd");
    const got = path.join(dir, 'pinned.out');
    fs.writeFileSync(pinned, `#!/bin/sh\n{ echo "$*"; cat; } > '${got}'\n`, { mode: 0o755 });
    const decoy = path.join(dir, 'path');
    fs.mkdirSync(decoy);
    fs.writeFileSync(path.join(decoy, 'argo'), `#!/bin/sh\ntouch '${path.join(dir, 'decoy.ran')}'\n`, { mode: 0o755 });
    const bin = path.join(dir, 'bin');
    const [agent] = writeFakeCLIs(bin, pinned);
    const env = { PATH: `${decoy}:/usr/bin:/bin` };
    // The fake streams forever after the hook; a short timeout ends it.
    spawnSync(path.join(bin, agent), ['--session-id', 's1'], { env, timeout: 2000, stdio: 'ignore' });
    const out = fs.readFileSync(got, 'utf8');
    assert.match(out, /^hook\n/);
    assert.equal(JSON.parse(out.slice('hook\n'.length)).session_id, 's1');
    assert.ok(!fs.existsSync(path.join(dir, 'decoy.ran')), 'the argo on PATH was called');

    fs.rmSync(pinned);
    const gone = spawnSync(path.join(bin, agent), ['--session-id', 's2'], { env, timeout: 2000, encoding: 'utf8' });
    assert.equal(gone.status, 97);
    assert.match(gone.stderr, /Argo 不可执行/);
    assert.ok(!fs.existsSync(path.join(dir, 'decoy.ran')), 'fell back to the argo on PATH');

    assert.throws(() => writeFakeCLIs(bin, 'loomd'), /绝对路径/);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('linkLoomd replaces whatever bin/argo was and fails loudly', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-perf-link-'));
  try {
    const want = path.join(dir, 'argo-b');
    fs.writeFileSync(want, '');
    const before = {
      absent: () => {},
      'stale link': (l) => fs.symlinkSync(path.join(dir, 'argo-a'), l),
      'regular file': (l) => fs.writeFileSync(l, 'old'),
    };
    for (const [name, make] of Object.entries(before)) {
      const bin = path.join(dir, name);
      fs.mkdirSync(bin);
      make(path.join(bin, 'argo'));
      linkLoomd(bin, want);
      assert.equal(fs.readlinkSync(path.join(bin, 'argo')), want, name);
    }
    const notDir = path.join(dir, 'file');
    fs.writeFileSync(notDir, '');
    assert.throws(() => linkLoomd(notDir, want));
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
