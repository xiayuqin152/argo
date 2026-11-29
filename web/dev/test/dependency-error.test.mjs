// OR-011: install failures become one readable Chinese line, and the repeated
// proxy advice (the panel offers network settings itself) is removed.
import test from 'node:test';
import assert from 'node:assert/strict';
import { dependencyError } from '../../js/dependency-error.js';

test('a DNS/network failure is summarized and points at network settings', () => {
  const raw = 'Get "https://github.com/cli/cli/releases/download/x": dial tcp: lookup github.com on 198.51.100.3:53: dial udp 198.51.100.3:53: connect: network is unreachable。请在远程设置 HTTPS_PROXY 或 ~/.config/loom/config.json 的 proxy 后重试';
  const e = dependencyError(raw);
  assert.equal(e.summary, '远程连不上下载地址（DNS 解析失败）');
  assert.equal(e.network, true);
  assert.doesNotMatch(e.detail, /HTTPS_PROXY|config\.json/);
  assert.match(e.detail, /network is unreachable/);
});

test('an HTTP failure keeps the familiar HTTP code', () => {
  const e = dependencyError('HTTP 503。请在远程设置 HTTPS_PROXY 或 ~/.config/loom/config.json 的 proxy 后重试 <script>unsafe</script>');
  assert.equal(e.summary, 'HTTP 503');
  assert.equal(e.network, false);
  assert.doesNotMatch(e.detail, /HTTPS_PROXY|config\.json/);
  assert.equal(e.detail, 'HTTP 503。');
});

test('unknown, checksum, timeout and refused errors each get one line', () => {
  assert.equal(dependencyError('checksum mismatch for archive').summary, '下载内容校验失败');
  assert.equal(dependencyError('dial tcp 1.2.3.4:443: i/o timeout').summary, '下载超时');
  assert.equal(dependencyError('dial tcp 1.2.3.4:443: connect: connection refused').summary, '远程连不上下载地址（连接被拒绝）');
  assert.equal(dependencyError('something odd happened').summary, 'something odd happened');
  assert.equal(dependencyError('').summary, '远程未返回失败原因');
  // A long unknown error is clipped to one line.
  const long = dependencyError('x'.repeat(400)).summary;
  assert.ok(long.length <= 120 && long.endsWith('…'));
});
