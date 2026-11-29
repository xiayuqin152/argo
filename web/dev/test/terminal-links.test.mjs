import test from 'node:test';
import assert from 'node:assert/strict';
import { isHttpUrl, linkDestinations, terminalLinkHint, displayUrl, requestedLinkAction } from '../../js/link-routing.js';

test('terminal links accept only raw http(s) destinations', () => {
  const kept = 'https://example.test/a%20b?q=%2F%25&x=1#frag%2F';
  assert.equal(isHttpUrl(kept), true);
  assert.equal(isHttpUrl('http://localhost:3000/a?x=1'), true);
  assert.equal(isHttpUrl('HTTPS://Example.TEST/A'), true);
  for (const bad of ['javascript:alert(1)', 'data:text/html,x', 'file:///etc/passwd', 'command:open', 'about:blank', 'https://', 'https://exa mple.test/', '', 'ftp://example.test/a']) {
    assert.equal(isHttpUrl(bad), false, bad);
  }
  // The routing layer never decodes/normalizes; the caller's raw string is
  // what reaches the bridge. These examples would change under decodeURI.
  assert.equal(displayUrl(kept), kept);
});

test('linkDestinations: native order, swap and plain Web capability', () => {
  const mac = linkDestinations({ native: true, mac: true, swap: false });
  assert.equal(mac.primary.kind, 'argo');
  assert.equal(mac.primary.hint, '⌘+点击');
  assert.equal(mac.alternate.kind, 'system');
  assert.equal(mac.alternate.hint, '⇧⌘+点击');

  const pc = linkDestinations({ native: true, mac: false, swap: false });
  assert.equal(pc.primary.kind, 'argo');
  assert.equal(pc.primary.hint, 'Ctrl+点击');
  assert.equal(pc.alternate.kind, 'system');
  assert.equal(pc.alternate.hint, 'Shift+Ctrl+点击');

  const macSwap = linkDestinations({ native: true, mac: true, swap: true });
  assert.equal(macSwap.primary.kind, 'system');
  assert.equal(macSwap.primary.hint, '⌘+点击');
  assert.equal(macSwap.alternate.kind, 'argo');
  assert.equal(macSwap.alternate.hint, '⇧⌘+点击');

  for (const swap of [false, true]) {
    const web = linkDestinations({ native: false, mac: true, swap });
    assert.equal(web.primary.kind, 'system');
    assert.equal(web.primary.label, '在新标签页打开');
    assert.equal(web.alternate, null);
  }
});

test('terminal hints use Shift, never the old Option/Alt chord', () => {
  for (const native of [false, true]) {
    for (const mac of [false, true]) {
      for (const swap of [false, true]) {
        const hint = terminalLinkHint({ native, mac, swap });
        assert.ok(!/⌥|Alt/.test(hint), hint);
        assert.ok(!/⌘⌥|Ctrl\+Alt/.test(hint), hint);
        if (native) assert.ok(/⇧|Shift/.test(hint), hint);
      }
    }
  }
});

test('a link a program asks for opens like ⌘/Ctrl+click only in the context in view (FT64-02, BG121-01)', () => {
  assert.equal(requestedLinkAction({ native: true, swap: false, foreground: true }), 'argo');
  assert.equal(requestedLinkAction({ native: true, swap: true, foreground: true }), 'system');
  // Plain Web needs a gesture; a background context (or an unknown caller)
  // must not switch the window or open anything on its own.
  for (const native of [false, true]) for (const swap of [false, true]) {
    assert.equal(requestedLinkAction({ native, swap, foreground: false }), 'offer');
    if (!native) assert.equal(requestedLinkAction({ native, swap, foreground: true }), 'offer');
  }
});

// FT66-04: in a pane that is on another machine, localhost means that
// machine; a path is only a same-named file here.
test('remote panes: loopback URLs are recognised, other hosts are not', async () => {
  const { isLoopbackUrl } = await import('../../js/link-routing.js');
  for (const u of ['http://localhost:8080/', 'http://LOCALHOST', 'http://app.localhost:3000/x', 'http://127.0.0.1:9000', 'http://127.1.2.3/', 'http://[::1]:8080/', 'http://0.0.0.0:8000/']) {
    assert.equal(isLoopbackUrl(u), true, u);
  }
  for (const u of ['https://example.test/', 'http://192.0.2.5:8080/', 'http://localhost.example.test/', 'http://127.0.0.1.nip.io/', 'javascript:alert(1)', '']) {
    assert.equal(isLoopbackUrl(u), false, u);
  }
});

test('remote panes: hints name the remote host and what the click really opens', async () => {
  const { remoteLinkHint, remotePathHint, remoteLoopbackLabels } = await import('../../js/link-routing.js');
  assert.equal(remoteLinkHint('ppe-1', { mac: true }), '这是 ppe-1 上的地址；⌘+点击先确认：远程上同一端口是另一个服务');
  assert.equal(remotePathHint('ppe-1', '/repo/conf/app.yaml', { mac: false, line: 12 }), '这是 ppe-1 上的路径；Ctrl+点击打开的是远程上的同名文件 /repo/conf/app.yaml:12');
  assert.deepEqual(remoteLoopbackLabels('ppe-1', 'http://localhost:8080/'), { header: 'ppe-1 上的地址：http://localhost:8080/', copy: '复制链接', open: '仍在远程打开' });
});
