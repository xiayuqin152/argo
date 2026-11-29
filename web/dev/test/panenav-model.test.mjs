// node --test web/dev/test/ — MAC-08 tab stepping and directional pane focus.
import test from 'node:test';
import assert from 'node:assert/strict';
import { stepTab, paneToward } from '../../js/panenav-model.js';

test('相邻标签：前后切换并在两端回绕', () => {
  assert.equal(stepTab(['a', 'b', 'c'], 'a', 1), 'b');
  assert.equal(stepTab(['a', 'b', 'c'], 'c', 1), 'a');
  assert.equal(stepTab(['a', 'b', 'c'], 'a', -1), 'c');
  assert.equal(stepTab(['a'], 'a', 1), null);
  assert.equal(stepTab([], null, 1), null);
  assert.equal(stepTab(['a', 'b'], 'gone', 1), 'a');
});

const R = (key, left, top, right, bottom) => ({ key, left, top, right, bottom });

test('方向键焦点：左右上下各走到贴边的那个窗格', () => {
  // ┌───┬───┐
  // │ a │ b │
  // │   ├───┤
  // │   │ c │
  // └───┴───┘
  const rects = [R('a', 0, 0, 400, 600), R('b', 404, 0, 800, 298), R('c', 404, 302, 800, 600)];
  assert.equal(paneToward(rects, 'a', 'right'), 'b', '等距时取共享边更长的（b 和 c 一样长时取中心更近的）');
  assert.equal(paneToward(rects, 'b', 'left'), 'a');
  assert.equal(paneToward(rects, 'c', 'left'), 'a');
  assert.equal(paneToward(rects, 'b', 'down'), 'c');
  assert.equal(paneToward(rects, 'c', 'up'), 'b');
  assert.equal(paneToward(rects, 'a', 'left'), null, '边上不回绕');
  assert.equal(paneToward(rects, 'b', 'up'), null);
  assert.equal(paneToward(rects, 'missing', 'left'), null);
});

test('方向键焦点：共享边的窗格优先于更近的斜对角窗格', () => {
  // a 在左上；右边紧挨着一个只在斜下方的小窗格 d，正右方隔一点有 b。
  const rects = [R('a', 0, 0, 300, 200), R('d', 302, 210, 400, 400), R('b', 320, 0, 600, 200)];
  assert.equal(paneToward(rects, 'a', 'right'), 'b');
  // 只剩斜对角时也能走过去，而不是停住。
  assert.equal(paneToward([R('a', 0, 0, 300, 200), R('d', 302, 210, 400, 400)], 'a', 'right'), 'd');
});

test('方向键焦点：同一侧多个窗格取最近的', () => {
  const rects = [R('a', 0, 0, 200, 400), R('b', 204, 0, 400, 400), R('c', 404, 0, 600, 400)];
  assert.equal(paneToward(rects, 'a', 'right'), 'b');
  assert.equal(paneToward(rects, 'c', 'left'), 'b');
  assert.equal(paneToward(rects.concat(R('z', 700, 0, 700, 400)), 'c', 'right'), null, '零宽矩形（隐藏的窗格）不算');
});
