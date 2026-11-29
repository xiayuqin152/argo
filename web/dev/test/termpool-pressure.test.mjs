// node --test web/dev/test/ — MAC-11: the xterm budget under macOS memory pressure.
import test from 'node:test';
import assert from 'node:assert/strict';
import { TermPool, pressureBudget, DEFAULT_MAX } from '../../js/termpool.js';

test('内存压力：warning 降到一半，critical 降到四分之一，normal 恢复', () => {
  assert.equal(pressureBudget('normal'), DEFAULT_MAX);
  assert.equal(pressureBudget('warning'), 20);
  assert.equal(pressureBudget('critical'), 10);
  assert.equal(pressureBudget('bogus'), DEFAULT_MAX, '不认识的级别不降');
  assert.equal(pressureBudget('critical', { shown: 12 }), 14, '永远不低于屏幕上的窗格数 + 2');
});

test('内存压力：降预算时只释放最久没用的，恢复后不再释放', () => {
  const released = [];
  const pool = new TermPool({ release: (_p, id) => released.push(id) });
  for (let i = 0; i < 30; i++) pool.add('t' + i, {});
  pool.setMax(pressureBudget('critical', { shown: 1 }));
  assert.deepEqual([...released].sort(), Array.from({ length: 20 }, (_, i) => 't' + i).sort(), '最旧的 20 个先走，最近的 10 个留下');
  pool.setMax(pressureBudget('normal'));
  pool.add('t30', {});
  assert.equal(released.length, 20);
});
