// N1: a dev machine's localhost may only be opened in the Argo browser when
// that browser really egresses through the dev machine; otherwise the port
// belongs to this Mac and must not be opened there.
// node --test web/dev/test/host-egress-model.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { EGRESS_BLOCKED_MESSAGE, devBrowserEgress, forwardTarget, isLoopbackHost, isLoopbackUrl, portOpenModel, refusalNotice } from '../../js/host-egress-model.js';

const PAGE = '11111111-1111-4111-8111-111111111111';
const DEV = '22222222-2222-4222-8222-222222222222';
const dev = (extra = {}) => ({ id: DEV, name: '远端远程', kind: 'remote', online: true, ...extra });

test('egress on: the dev machine resolves localhost, so Argo may open it', () => {
  assert.equal(devBrowserEgress(dev({ browserViaDevMachine: true })), true);
  assert.deepEqual(portOpenModel({ view: dev({ browserViaDevMachine: true }), hostID: DEV, pageHostID: PAGE, inShell: true }),
    { argo: 'allow', copy: false, system: 'shell' });
});

test('egress off: Argo must not open the local port; the shell tunnels the system browser', () => {
  assert.equal(devBrowserEgress(dev({ browserViaDevMachine: false })), false);
  assert.deepEqual(portOpenModel({ view: dev({ browserViaDevMachine: false }), hostID: DEV, pageHostID: PAGE, inShell: true }),
    { argo: 'blocked-egress', copy: false, system: 'shell' });
  assert.match(EGRESS_BLOCKED_MESSAGE, /没有经远程出网/);
  assert.match(EGRESS_BLOCKED_MESSAGE, /系统浏览器/);
});

test('an older shell that does not report the switch is not "on"', () => {
  assert.equal(devBrowserEgress(dev()), false);
  assert.equal(portOpenModel({ view: dev(), hostID: DEV, pageHostID: PAGE, inShell: true }).argo, 'blocked-egress');
});

test('a plain Web page never offers the Argo browser for a dev machine', () => {
  assert.deepEqual(portOpenModel({ view: dev({ browserViaDevMachine: true }), hostID: DEV, pageHostID: PAGE, inShell: false }),
    { argo: 'hidden', copy: false, system: 'blocked' });
});

test('the page host keeps localhost and copying; a host with no view is treated as a dev machine', () => {
  assert.deepEqual(portOpenModel({ view: { id: PAGE, kind: 'local' }, hostID: PAGE, pageHostID: PAGE, inShell: true }),
    { argo: 'allow', copy: true, system: 'shell' });
  assert.deepEqual(portOpenModel({ view: { id: PAGE, kind: 'local' }, hostID: PAGE, pageHostID: PAGE, inShell: false }),
    { argo: 'allow', copy: true, system: 'plain' });
  assert.equal(portOpenModel({ view: null, hostID: DEV, pageHostID: PAGE, inShell: true }).argo, 'blocked-egress');
});

test('loopback URL detection covers the four forms the review names', () => {
  for (const url of ['http://localhost:3000/', 'http://127.0.0.1:3000', 'http://127.8.9.10/x', 'http://[::1]:8080/',
    'http://0.0.0.0:9000/', 'https://app.localhost/path', 'HTTP://LOCALHOST:1']) {
    assert.equal(isLoopbackUrl(url), true, url);
  }
  for (const url of ['https://example.test/', 'http://203.0.113.1/', 'http://127.example.test/', 'not a url', 'http://128.0.0.1/']) {
    assert.equal(isLoopbackUrl(url), false, url);
  }
});

test('normalized loopback spellings agree with the shell pre-check (X1)', () => {
  for (const url of [
    'http://localhost.:3000/', 'http://foo.localhost.:3000/',
    'http://[::ffff:127.0.0.1]:3000/', 'http://[::ffff:7f00:1]:3000/',
    'http://[::]:3000/', 'http://[0:0:0:0:0:0:0:1]:3000/',
    'http://2130706433:3000/', 'http://0x7f.0.0.1:3000/', 'http://127.1:3000/',
  ]) assert.equal(isLoopbackUrl(url), true, url);
  for (const url of ['http://[::ffff:8.8.8.8]:3000/', 'http://example.com/', 'http://128.0.0.1/']) {
    assert.equal(isLoopbackUrl(url), false, url);
  }
});

test('a forwarded system open keeps the path, query and https scheme (X3)', () => {
  assert.deepEqual(forwardTarget('http://localhost:3000/docs?x=1#frag'), { port: 3000, path: '/docs?x=1', secure: false });
  assert.deepEqual(forwardTarget('https://localhost:3443/a%20b?q=%2F'), { port: 3443, path: '/a%20b?q=%2F', secure: true });
  assert.deepEqual(forwardTarget('http://localhost/'), { port: 80, path: '/', secure: false });
  assert.equal(forwardTarget('ftp://localhost:21/'), null);
});

test('the normalized predicate agrees for 0x, full-width and IDN spellings (N4)', () => {
  for (const url of ['http://0x:3000/', 'http://0X:3000/', 'http://ＬＯＣＡＬＨＯＳＴ:3000/',
    'http://localhost。:3000/', 'http://ⓛocalhost:3000/', 'http://127.0.0.1。:3000/',
    'http://１２７.０.０.１:3000/']) assert.equal(isLoopbackUrl(url), true, url);
  for (const host of ['ＬＯＣＡＬＨＯＳＴ', 'localhost。', 'ⓛocalhost', '127.0.0.1。', '１２７.０.０.１']) {
    assert.equal(isLoopbackHost(host), true, host);
  }
});

test('a refusal notice merges the same host+URL for 3 s and counts (N2)', () => {
  const base = { key: 'h\u0000http://localhost:3000/', text: '拒绝', count: 0, at: 1000 };
  const first = refusalNotice(base, { key: base.key, message: '拒绝', now: 2000 });
  assert.equal(first.action, 'merge');
  assert.equal(first.count, 1);
  assert.match(first.text, /另有 1 次被拒/);
  const second = refusalNotice({ ...base, count: 1 }, { key: base.key, message: '拒绝', now: 2500 });
  assert.equal(second.count, 2);
  assert.match(second.text, /另有 2 次被拒/);
  assert.equal(refusalNotice(base, { key: base.key, message: '拒绝', now: 4001 }).action, 'create', 'after 3 s');
  assert.equal(refusalNotice(base, { key: 'another', message: '拒绝', now: 1500 }).action, 'create', 'another URL');
  assert.equal(refusalNotice(base, { key: base.key, message: '拒绝', now: 1500, visible: false }).action, 'create', 'gone notice');
});
