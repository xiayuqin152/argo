// FT66-01: the 「→ host」 mark and its hover come only from terminal.remote.
import test from 'node:test';
import assert from 'node:assert/strict';
import { remoteMark, remoteSignature } from '../../js/remote-mark.js';

test('remote mark: short host tag, full target and jump on hover', () => {
  const m = remoteMark({ via: 'ssh', host: 'ppe-1', target: 'deploy@ppe-1:2222', jump: 'me@bastion' });
  assert.equal(m.short, '→ ppe-1');
  assert.equal(m.title, '此刻在别的机器上：deploy@ppe-1:2222\nssh · 跳板 me@bastion\n这里输入的命令在那台机器上执行');
  assert.equal(m.aria, '在 ppe-1 上');
  assert.match(remoteMark({ via: 'kubectl', host: 'api', target: 'deploy/api -n ads' }).title, /deploy\/api -n ads\nkubectl exec\n/);
});

test('remote mark: a local terminal has none; signature follows the target', () => {
  for (const r of [undefined, null, {}, { via: 'ssh', host: '' }]) assert.equal(remoteMark(r), null);
  assert.equal(remoteSignature(undefined), '');
  assert.notEqual(remoteSignature({ via: 'ssh', host: 'h', target: 'a@h' }), remoteSignature({ via: 'ssh', host: 'h', target: 'b@h' }));
});
