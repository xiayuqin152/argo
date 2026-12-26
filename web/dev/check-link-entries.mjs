// Runs the production link-actions.js with inert adapters (no browser, no
// server): the system action of a terminal or Agent-reply link for each kind
// of project (U159). Used by web/dev/test/loopback-entries.test.mjs.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { createContext, SourceTextModule, SyntheticModule } from 'node:vm';

const PAGE = '11111111-0000-4000-8000-000000000001';
const VIA = '22222222-0000-4000-8000-000000000002';
const DIRECT = '33333333-0000-4000-8000-000000000003';
const views = {
  [PAGE]: { id: PAGE, kind: 'local' },
  [VIA]: { id: VIA, kind: 'remote', browserViaDevMachine: true },
  [DIRECT]: { id: DIRECT, kind: 'remote', browserViaDevMachine: false },
};
let active = PAGE, shell = true;
const posts = [], external = [], refusals = [], argo = [];
const context = createContext({
  window: { dispatchEvent: (e) => refusals.push(e.detail) },
  CustomEvent: class { constructor(type, init) { this.type = type; this.detail = init.detail; } },
  navigator: { clipboard: { writeText: async () => {} } }, URL,
});
const synthetic = (exports) => new SyntheticModule(Object.keys(exports), function () {
  for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
}, { context });
const model = new SourceTextModule(await readFile(new URL('../js/host-egress-model.js', import.meta.url), 'utf8'), { context });
await model.link(() => assert.fail('the model imports nothing'));
await model.evaluate();
const routing = new SourceTextModule(await readFile(new URL('../js/link-routing.js', import.meta.url), 'utf8'), { context });
await routing.link((path) => (path === './host-egress-model.js' ? model : assert.fail(`unexpected import: ${path}`)));
await routing.evaluate();
let lastToast = null;
const deps = {
  './util.js': { bus: { emit: (name, ev) => argo.push({ name, ...ev }) }, isMac: true },
  './bridge.js': { inNativeShell: () => shell, openExternal: (u) => external.push(u), post: (m) => posts.push(m) },
  './host-client.js': { activeHostID: () => active, pageHostID: () => PAGE },
  './hosts.js': { hostView: (id) => views[id] || null },
  './ui.js': { contextMenu: () => assert.fail('no menu for a modifier click'), toast: (_m, _k, opts) => { lastToast = opts; } },
  './clipboard.js': { writeClipboard: async () => {} },
};
const mod = new SourceTextModule(await readFile(new URL('../js/link-actions.js', import.meta.url), 'utf8'), { context });
await mod.link((path) => (path === './host-egress-model.js' ? model : path === './link-routing.js' ? routing : (assert.ok(deps[path], path), synthetic(deps[path]))));
await mod.evaluate();
const { handleTerminalLink, openRequestedLink } = mod.namespace;

// ⇧⌘-click with the default order: the system browser.
const click = (url, hostID, inShell = true) => {
  active = hostID; shell = inShell;
  posts.length = 0; external.length = 0; refusals.length = 0;
  assert.equal(handleTerminalLink(url, { metaKey: true, shiftKey: true, button: 0, preventDefault() {}, stopPropagation() {} }, { native: inShell, mac: true }), true);
  return { posts: [...posts], external: [...external], refusals: [...refusals] };
};
for (const url of ['http://localhost:3000/a?b=1', 'http://127.0.0.1:8080/', 'http://[::1]:5173/x']) {
  // This Mac's project: this Mac's default browser.
  assert.deepEqual(click(url, PAGE).external, [url]);
  // A remote project: the tunnel of that host, nothing opened here.
  for (const host of [VIA, DIRECT]) {
    const r = click(url, host);
    assert.deepEqual(r.external, [], `${url} on ${host}: not this Mac`);
    assert.equal(r.posts.length, 1);
    assert.equal(r.posts[0].type, 'openPort');
    assert.equal(r.posts[0].hostID, host);
    assert.equal(r.posts[0].port, Number(new URL(url).port));
  }
  // Outside the shell nothing can reach the remote host: refused, never opened.
  const plain = click(url, VIA, false);
  assert.deepEqual(plain.external, []);
  assert.equal(plain.refusals.length, 1);
  assert.equal(plain.refusals[0].hostID, VIA);
}
// An ordinary URL is unaffected.
assert.deepEqual(click('https://example.test/', DIRECT).external, ['https://example.test/']);

// `loomd ui url` for an Agent with a page of its own (reuse): when Argo opens
// the link the page opens nothing and says `reused`, so loomd moves that page;
// in every other case the page does what it always did.
const same = (a, b, msg) => assert.equal(JSON.stringify(a), JSON.stringify(b), msg); // objects of the vm context
const ask = (url, opts, hostID = PAGE, inShell = true) => {
  active = hostID; shell = inShell; argo.length = 0;
  const r = openRequestedLink(url, { native: inShell, foreground: true, ...opts });
  return { r, emitted: [...argo] };
};
let got = ask('https://example.test/a', { claim: 'c1', reuse: 't3' });
same(got.r, { opened: 'argo', reused: true });
same(got.emitted.map((e) => [e.name, e.force, e.claim, e.reuse]), [['open-url', 'argo', 'c1', true]], 'the pane code still gets the link with the claim');
got = ask('https://example.test/a', { claim: 'c1' });
same(got.r, { opened: 'argo', reused: false }, 'no reuse hint: opened as before');
assert.equal(got.emitted[0].reuse, false);
got = ask('https://example.test/a', { reuse: 't3' });
same(got.r, { opened: 'argo', reused: false }, 'no claim: nothing for loomd to show, open it');
got = ask('https://example.test/a', { claim: 'c1', reuse: 't3', swap: true });
same(got.r, { opened: 'system', reused: false }, 'the user\'s link order sends it to the system browser: loomd moves nothing');
assert.equal(got.emitted.length, 0);
got = ask('https://example.test/a', { claim: 'c1', reuse: 't3', foreground: false });
same(got.r, { opened: 'offer', reused: false }, 'a background context is only offered');
got = ask('https://example.test/a', { claim: 'c1', reuse: 't3' }, PAGE, false);
same(got.r, { opened: 'offer', reused: false }, 'plain Web may not open a tab without a gesture');
// A remote project's loopback link that Argo cannot reach is not moved to either.
got = ask('http://localhost:3000/', { claim: 'c1', reuse: 't3' }, DIRECT);
assert.equal(got.r.reused, false, 'Argo cannot open it: loomd must not navigate to this Mac\'s port');
got = ask('http://localhost:3000/', { claim: 'c1', reuse: 't3' }, VIA);
assert.equal(got.r.reused, true, 'a remote host whose Argo reaches its own loopback: moved');
assert.equal(got.emitted[0].hostID, VIA, 'open-url carries target hostID');

// Cross-host background loopback offer: clicking toast after switching active host preserves originating hostID.
active = PAGE;
posts.length = 0; external.length = 0; argo.length = 0; lastToast = null;
const offered = openRequestedLink('http://127.0.0.1:4000/app', { native: true, foreground: false, hostID: VIA, where: 'remote' });
same(offered, { opened: 'offer', reused: false });
assert.ok(lastToast?.action?.run);
lastToast.action.run();
assert.deepEqual(external, [], 'remote loopback offer clicked while on PAGE never opens local Mac port');
assert.equal(posts.length, 1);
assert.equal(posts[0].hostID, VIA);
assert.equal(posts[0].port, 4000);
console.log('link entries passed');
