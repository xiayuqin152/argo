import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const source = fs.readFileSync(new URL('../../js/page-identity.js', import.meta.url), 'utf8');
const hash = '1234567890abcdef12345678';
const plain = (value) => JSON.parse(JSON.stringify(value));

async function fixture({ boot = {}, mapped = true, href = 'https://user:secret@page.example/?t=PRIVATE#PRIVATE' } = {}) {
  let active = 'remote-a';
  const context = vm.createContext({ URL, location: { href } });
  const stubs = {
    './util.js': { asset: (path) => mapped ? `${path}?v=${hash}&t=PRIVATE#PRIVATE` : path },
    './caps.js': { boot },
    './host-client.js': { pageHostID: () => 'page-host', activeHostID: () => active, pageOrigin: () => new URL(href).origin },
    './bridge.js': { shellInfo: () => ({ build: 4438 }) },
  };
  const module = new vm.SourceTextModule(source, { context });
  await module.link((name) => {
    const values = stubs[name];
    assert.ok(values, name);
    return new vm.SyntheticModule(Object.keys(values), function () {
      for (const [key, value] of Object.entries(values)) this.setExport(key, value);
    }, { context });
  });
  await module.evaluate();
  return { api: module.namespace, switchHost: () => { active = 'remote-b'; } };
}

test('page identity separates served boot, executed main and active host without URL secrets', async () => {
  const boot = { version: '1.0.37', commit: 'old', build: 4438, host: 'page-host' };
  const page = await fixture({ boot });
  assert.equal(page.api.pageIdentity().main.matchesDeclaration, null);
  page.api.recordPageMain(`https://user:secret@page.example/js/main.js?v=${hash}&t=PRIVATE#PRIVATE`);
  boot.build = 4599;
  page.switchHost();
  const report = plain(page.api.pageIdentity());
  assert.equal(report.served.build, 4438);
  assert.equal(report.activeHostID, 'remote-b');
  assert.equal(report.pageHostID, 'page-host');
  assert.equal(report.main.matchesDeclaration, true);
  assert.equal(report.main.executed.origin, 'https://page.example');
  assert.equal(report.declaredResources.length, 6);
  assert.doesNotMatch(JSON.stringify(report), /PRIVATE|secret|user:/);
  report.served.build = 0;
  report.main.executed.hash = 'changed';
  report.declaredResources[0].hash = 'changed';
  assert.equal(page.api.pageIdentity().served.build, 4438);
  assert.equal(page.api.pageIdentity().main.matchesDeclaration, true);
});

test('a different executed module is a mismatch, not a refreshed boot version', async () => {
  const page = await fixture();
  page.api.recordPageMain(`https://other.example/js/main.js?v=${hash}`);
  assert.equal(page.api.pageIdentity().main.matchesDeclaration, false);
  assert.equal(page.api.pageIdentity().served.build, null);
  const changed = await fixture();
  changed.api.recordPageMain('https://page.example/js/main.js?v=000000000000000000000000');
  assert.equal(changed.api.pageIdentity().main.matchesDeclaration, false);
});

test('unversioned development pages and unsupported schemes remain unknown', async () => {
  const page = await fixture({ mapped: false });
  page.api.recordPageMain('https://page.example/js/main.js?v=PRIVATE');
  assert.equal(page.api.pageIdentity().main.matchesDeclaration, null);
  assert.equal(page.api.pageIdentity().main.executed.hash, null);
  const local = await fixture({ href: 'file:///PRIVATE/index.html' });
  local.api.recordPageMain('file:///PRIVATE/js/main.js');
  assert.equal(local.api.pageIdentity().main.executed, null);
  assert.doesNotMatch(JSON.stringify(local.api.pageIdentity()), /PRIVATE/);
});
