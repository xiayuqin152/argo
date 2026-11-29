import test from 'node:test';
import assert from 'node:assert/strict';
import { RepoSelection, readRepoStream, repoScanSummary } from '../../js/repo-import-model.js';

test('RepoSelection: discoveries start unchecked, dedupe, and only selected paths import', () => {
  const model = new RepoSelection(), generation = model.generation;
  assert.equal(model.add(generation, { path: '/repos/一', name: '一' }), true);
  assert.equal(model.add(generation, { path: '/repos/two' }), true);
  assert.equal(model.add(generation, { path: '/repos/一' }), false);
  assert.deepEqual(model.paths(), []);
  model.check('/not-discovered', true); model.check('/repos/two', true);
  assert.deepEqual(model.paths(), ['/repos/two']);
  model.check('/repos/一', true); model.check('/repos/two', false);
  assert.deepEqual(model.paths(), ['/repos/一']);
  assert.equal(model.add(generation, { path: 'relative' }), false);
});

test('RepoSelection: changing host/path discards selected and late results', () => {
  const model = new RepoSelection(), old = model.generation;
  model.add(old, { path: '/same' }); model.check('/same', true);
  const current = model.reset();
  assert.equal(model.add(old, { path: '/late' }), false);
  assert.deepEqual(model.paths(), []);
  model.add(current, { path: '/same' });
  assert.deepEqual(model.paths(), []);
  model.check('/same', true); assert.deepEqual(model.paths(), ['/same']);
});

const streamReader = (lines, fragment = 1) => {
  const bytes = new TextEncoder().encode(lines); let offset = 0;
  return new ReadableStream({ pull(controller) {
    if (offset >= bytes.length) { controller.close(); return; }
    controller.enqueue(bytes.slice(offset, offset += fragment));
  } }).getReader();
};

test('readRepoStream: progress, discoveries and multibyte UTF-8 survive split chunks', async () => {
  const events = [], repo = { path: '/仓库/一', name: '一' };
  const result = { repositories: [repo], warnings: [], visited: 2 };
  const input = [{ type: 'progress', message: '扫描中' }, { type: 'repository', repository: repo }, { type: 'result', result }];
  assert.deepEqual(await readRepoStream(streamReader(input.map(JSON.stringify).join('\n')), (e) => events.push(e)), result);
  assert.deepEqual(events, input);
});

test('readRepoStream: clone results and empty lines', async () => {
  assert.deepEqual(await readRepoStream(streamReader('\n{"type":"result","path":"/repo"}\n', 256)), { path: '/repo' });
});

test('readRepoStream: failure and truncated stream remain errors', async () => {
  await assert.rejects(readRepoStream(streamReader('{"type":"error","message":"目标已存在"}\n')), /目标已存在/);
  await assert.rejects(readRepoStream(streamReader('{"type":"progress","message":"工作中"}\n')), /连接提前结束/);
  await assert.rejects(readRepoStream(streamReader('{invalid}\n')), SyntaxError);
});

test('repoScanSummary: reports every stop boundary and unreadable directory', () => {
  for (const [stopped, expected] of Object.entries({ limit: '数量上限', timeout: '时间上限', cancelled: '已取消', directories: '目录数量上限', entries: '条目达到上限' })) {
    const summary = repoScanSummary({ repositories: [{ path: '/a' }], visited: 2, warnings: ['/hung'], stopped });
    assert.match(summary, new RegExp(expected)); assert.match(summary, /发现 1 个仓库/); assert.match(summary, /跳过 1 个/);
  }
  assert.match(repoScanSummary({ repositories: [], visited: 1, warnings: [] }), /发现 0 个仓库/);
});
