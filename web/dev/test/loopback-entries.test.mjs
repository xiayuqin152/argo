// U159: a localhost / 127.0.0.1 / [::1] link opens on the machine of the
// project it was opened in. This Mac's project opens this Mac; a remote
// project goes to that remote host (its Argo browser when that egresses
// through it, the tunnel otherwise) and is refused when neither can reach it.
// It never falls back to this Mac. One test per page entry, each over the
// three kinds of project; the shell-side entries are pinned in
// mac_wiring_regress_test.go and BrowserHostModelTests.
// node --test web/dev/test/*.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { loopbackOpenPlan } from '../../js/host-egress-model.js';

const PAGE = '11111111-0000-4000-8000-000000000001';
const VIA = '22222222-0000-4000-8000-000000000002';    // remote, its browser egresses through it
const DIRECT = '33333333-0000-4000-8000-000000000003'; // remote, its browser uses the Mac's network
const views = {
  [PAGE]: { id: PAGE, kind: 'local' },
  [VIA]: { id: VIA, kind: 'remote', browserViaDevMachine: true },
  [DIRECT]: { id: DIRECT, kind: 'remote', browserViaDevMachine: false },
};
const LOOPBACKS = ['http://localhost:3000/a?b=1', 'http://127.0.0.1:8080/', 'http://[::1]:5173/x', 'https://app.localhost/'];
const plan = (url, want, hostID, inShell = true) => loopbackOpenPlan({ url, want, view: views[hostID], hostID, pageHostID: PAGE, inShell });

test('the Argo browser: a local project opens this Mac, a remote one its own host, never this Mac', () => {
  for (const url of LOOPBACKS) {
    assert.equal(plan(url, 'argo', PAGE), 'open', `${url} on this Mac`);
    assert.equal(plan(url, 'argo', VIA), 'argo', `${url}: the remote host's browser reaches its loopback`);
    assert.equal(plan(url, 'argo', DIRECT), 'offer-system', `${url}: not through this Mac's network`);
    assert.equal(plan(url, 'argo', VIA, false), 'refuse', `${url}: a plain page cannot reach the remote host`);
  }
  assert.equal(plan('https://example.test/', 'argo', DIRECT), 'open', 'only loopback is special');
});

test('the system browser: a remote project goes through the tunnel, a local one opens directly', () => {
  for (const url of LOOPBACKS) {
    assert.equal(plan(url, 'system', PAGE), 'open');
    assert.equal(plan(url, 'system', VIA), 'tunnel');
    assert.equal(plan(url, 'system', DIRECT), 'tunnel', 'the tunnel does not depend on the browser egress');
    assert.equal(plan(url, 'system', DIRECT, false), 'refuse', 'a plain page never opens it on this computer');
  }
});

// The real link-actions.js with inert adapters: terminal links and Agent replies
// (both are terminal output) and every other system open of the page.
const script = fileURLToPath(new URL('../check-link-entries.mjs', import.meta.url));
test('terminal and reply links: the system action follows the project host (real module)', () => {
  const out = execFileSync(process.execPath, ['--experimental-vm-modules', script], { timeout: 15000, stdio: 'pipe' }).toString();
  assert.match(out, /link entries passed/);
});

// Every page entry goes through the one plan; none opens a URL on its own.
test('each page entry uses the plan', () => {
  const read = (f) => fs.readFileSync(new URL(`../../js/${f}`, import.meta.url), 'utf8');
  const browser = read('browser.js');
  // The Argo row of a link and the bare-link click.
  assert.match(browser, /function openArgo\(url, \{ ctx, key, hostID, claim, reuse \} = \{\}\) \{\n  const targetHost = hostID \|\| activeHostID\(\);\n  const plan = linkPlan\(url, 'argo', targetHost\);/);
  // A claimed link (loomd ui url) is opened only after that plan, by openInLoom.
  assert.match(browser, /openInLoom\(url, \{ ctx, key, claim, reuse \}\);/);
  // The link's system row (open-url external).
  assert.match(browser, /if \(act === 'external'\) \{ openSystem\(url, hostID\); \}/);
  // The browser pane's address bar outside the shell, its 「系统浏览器打开」 and openInLoom outside the shell.
  assert.match(browser, /if \(!this\.native\) \{ openSystem\(url\); return true; \}/);
  assert.match(browser, /if \(M\.isWebUrl\(url\)\) openSystem\(url\);/);
  assert.match(browser, /else if \(url2\) openSystem\(url2\);/);
  assert.doesNotMatch(browser, /(?<![.\w])openExternal\(/, 'browser.js opens nothing by itself');
  const links = read('link-actions.js');
  assert.match(links, /const plan = loopbackOpenPlan\(\{ url: raw, want: 'system'/);
});
