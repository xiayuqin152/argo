// node --test web/dev/test/ — MAC-11: the xterm budget under macOS memory pressure.
import test from 'node:test';
import assert from 'node:assert/strict';
import { TermPool, pressureBudget, DEFAULT_MAX } from '../../js/termpool.js';

test('内存压力：transient warning 保持 128 不收缩，critical 降到 40，normal 恢复', () => {
  assert.equal(DEFAULT_MAX, 128);
  assert.equal(pressureBudget('normal'), 128);
  assert.equal(pressureBudget('warning'), 128, 'transient .warning 不收缩 TermPool');
  assert.equal(pressureBudget('critical'), 40);
  assert.equal(pressureBudget('bogus'), DEFAULT_MAX, '不认识的级别不降');
  assert.equal(pressureBudget('critical', { shown: 42 }), 44, '永远不低于屏幕上的窗格数 + 2');
});

test('内存压力：降预算时只释放最久没用的，warning 不释放，恢复后不再释放', () => {
  const released = [];
  const pool = new TermPool({ release: (_p, id) => released.push(id) });
  for (let i = 0; i < 60; i++) pool.add('t' + i, {});
  pool.setMax(pressureBudget('warning', { shown: 1 }));
  assert.deepEqual(released, [], 'warning 不释放已有终端');
  pool.setMax(pressureBudget('critical', { shown: 1 }));
  assert.deepEqual([...released].sort(), Array.from({ length: 20 }, (_, i) => 't' + i).sort(), '最旧的 20 个先走，最近的 40 个留下');
  pool.setMax(pressureBudget('normal'));
  pool.add('t60', {});
  assert.equal(released.length, 20);
});

test('TermPool.reserve(id) pre-evicts to max-1 only for a new entry at capacity, respecting pins', () => {
  const released = [];
  const pool = new TermPool({ max: 2, release: (_p, id) => released.push(id) });

  // Below capacity: reserve evicts nothing.
  pool.add('a', {});
  pool.reserve('b');
  assert.deepEqual(released, []);
  pool.add('b', {});
  assert.deepEqual(pool.live(), ['b', 'a']);

  // Existing id at capacity: reserve uses max, evicts nothing.
  pool.reserve('a');
  assert.deepEqual(released, []);
  assert.deepEqual(pool.live(), ['b', 'a']);

  // New id at capacity: reserve evicts the oldest unpinned entry ('a') BEFORE add.
  pool.reserve('c');
  assert.deepEqual(released, ['a']);
  assert.deepEqual(pool.live(), ['b']);
  pool.add('c', {});
  assert.deepEqual(pool.live(), ['c', 'b']);

  // Pinned oldest entry is skipped in favor of next oldest unpinned entry.
  pool.pin('b');
  pool.reserve('d');
  assert.deepEqual(released, ['a', 'c']);
  assert.deepEqual(pool.live(), ['b']);
});
