// The process name of the Mac app (Activity Monitor, crash reports, ps) is the
// executable inside the bundle, CFBundleExecutable. It is Argo; the bundle id
// stays dev.loom.Loom, because the signing requirement, the TCC grants and the
// keychain items of an installed app key on the id and the signer, not on the
// executable's name. build.sh and the CI check have to agree with the plist.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
const read = (rel) => fs.readFileSync(path.join(REPO, rel), 'utf8');
const plistValue = (src, key) => new RegExp(`<key>${key}</key>\\s*<string>([^<]*)</string>`).exec(src)?.[1];

test('the app executable is Argo everywhere it is named, the bundle id is kept', () => {
  const plist = read('mac/Resources/Info.plist');
  assert.equal(plistValue(plist, 'CFBundleExecutable'), 'Argo');
  assert.equal(plistValue(plist, 'CFBundleIdentifier'), 'dev.loom.Loom');

  const build = read('mac/build.sh');
  assert.match(build, /^app_exe=Argo$/m, 'build.sh names the bundle executable app_exe=Argo');
  assert.doesNotMatch(build, /Contents\/MacOS\/Loom/, 'build.sh still names the old executable');
  assert.match(build, /cp "\$bin_dir\/Loom" "\$app\/Contents\/MacOS\/\$app_exe"/, 'the SwiftPM product is copied to the new name');

  const ci = read('.github/workflows/mac.yml');
  assert.doesNotMatch(ci, /Contents\/MacOS\/Loom/, 'the CI check still names the old executable');
  if (ci.includes('scripts/verify-mac-bundle.py')) {
    const verify = read('scripts/verify-mac-bundle.py');
    assert.match(verify, /"Contents"\s*\/\s*"MacOS"\s*\/\s*"Argo"/, 'verify-mac-bundle.py verifies Contents/MacOS/Argo');
    assert.doesNotMatch(verify, /Contents\/MacOS\/Loom/, 'verify-mac-bundle.py still names the old executable');
  } else {
    assert.match(ci, /Contents\/MacOS\/Argo/);
  }
});
