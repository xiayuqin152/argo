import test from 'node:test';
import assert from 'node:assert/strict';
import { indexWarning } from '../../js/index-warning.js';

test('D-WATCH-04: a ready index visibly reports incomplete directory coverage', () => {
  const w = indexWarning([{ root: '/repo', state: 'ready', watched: 10, limit: 10, truncated: true }]);
  assert.equal(w.text, '目录监听覆盖不完整');
  assert.match(w.title, /\/repo：已监听 10 个目录，上限 10/);
  assert.match(w.title, /保存文件、Git 变更或切换上下文/);
});

test('kernel watch errors stay visible even below the configured count limit', () => {
  const w = indexWarning([{ root: '/r', watched: 2, limit: 100000, truncated: true, error: 'no space left on device' }]);
  assert.match(w.title, /no space left on device/);
});

test('file count truncation has a separate message; full coverage has no warning', () => {
  assert.equal(indexWarning([{ state: 'ready', watched: 10, limit: 10, truncated: false }]), null);
  assert.equal(indexWarning([{ filesTruncated: true }]).text, '索引文件数已达上限');
  assert.equal(indexWarning([]), null);
});

test('WF-12: the ready item names the generated code taken in from index.include', async () => {
  const { indexReady } = await import('../../js/index-warning.js');
  assert.deepEqual(indexReady([{ symbols: 5 }, { symbols: 2 }]), { text: '索引就绪', title: '7 个符号' });
  const r = indexReady([{ symbols: 5, generated: 30 }, { symbols: 2, generated: 12, generatedTruncated: true }]);
  assert.equal(r.text, '索引就绪 · 生成代码 42');
  assert.match(r.title, /其中生成代码 42 个文件（config.json 的 index.include），已达上限/);
});
