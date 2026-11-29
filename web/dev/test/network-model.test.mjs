import test from 'node:test';
import assert from 'node:assert/strict';
import { effectiveSourceText, terminalsHint, terminalDirectText } from '../../js/network-model.js';

test('the network page names where the proxy comes from (FT158-02)', () => {
  assert.equal(effectiveSourceText({ effectiveSource: 'env', envSource: 'shell' }), '你的登录 shell 的环境变量');
  assert.equal(effectiveSourceText({ effectiveSource: 'env', envSource: 'process' }), 'Argo 进程的环境变量（没能读取你的登录 shell 环境）');
  assert.equal(effectiveSourceText({ effectiveSource: 'config' }), 'config.json');
  assert.equal(effectiveSourceText({ effectiveSource: 'none' }), '无（直连）');
  assert.match(terminalsHint('custom'), /新开的终端和 Agent/);
  assert.match(terminalsHint('env'), /只对「自定义代理」生效/);
});

test('BG236-01: the hosts that go direct are listed only while the switch applies', () => {
  const cur = { terminalDirect: ['localhost', '127.0.0.1', '::1', 'gw.corp.test'] };
  assert.equal(terminalDirectText(cur, 'custom', true), '直连（不走这个代理）：localhost、127.0.0.1、::1、gw.corp.test');
  for (const [mode, on] of [['custom', false], ['env', true], ['off', true]]) assert.equal(terminalDirectText(cur, mode, on), '');
  assert.equal(terminalDirectText({}, 'custom', true), '');
});
