import test from 'node:test';
import assert from 'node:assert/strict';
import { envDiffLines } from '../../js/env-diff-model.js';

test('environment difference lines: missing, changed with detail, inherited (FT64-04)', () => {
  assert.deepEqual(envDiffLines(null), []);
  assert.deepEqual(envDiffLines({ missing: ['GOPATH'], changed: [{ key: 'PATH', detail: '少了 /home/u/go/bin' }, { key: 'EDITOR' }], inherited: ['CODEX_CI'] }), [
    '少了 GOPATH（登录 shell 里有，这个 Agent 没有）',
    '不同 PATH：少了 /home/u/go/bin',
    '不同 EDITOR',
    '继承自启动它的终端或会话 CODEX_CI',
  ]);
});
